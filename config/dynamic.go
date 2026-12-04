package config

import (
	"errors"
	"fmt"
	"reflect"
	"sort"
	"sync"
	"sync/atomic"
)

// Dynamic is a configuration section that can change while the application
// runs. Only values wrapped in Dynamic are ever reloaded; everything bound the
// ordinary way when the application starts stays fixed for the life of the
// process, so there is never a question of which components saw the new value.
// (A Bind that runs later, such as a per-tenant Overlay bound on demand, reads
// the files as they are at that moment.) No built-in Graft module reads its
// settings through a Dynamic: a reload changes only the sections you wrap.
//
//	type Limits struct {
//	    MaxBatch int           `default:"100" validate:"min=1"`
//	    Timeout  time.Duration `default:"5s"`
//	}
//	limits, err := config.NewDynamic[Limits](cfg, "limits")
//	...
//	n := limits.Get().MaxBatch    // lock-free; call it each time, do not cache the struct
//
// Get is a single atomic load and safe for concurrent use.
//
// A reload (Config.Reload, which the application triggers on SIGHUP or on a
// file change) is all or nothing: it re-reads the config files, binds and
// validates every Dynamic against them, and only if all of them succeed
// installs the new values and then calls the OnChange callbacks. If a file
// does not parse or any section fails validation, nothing changes (no Dynamic,
// and not the files that later Binds and Explain see) and the error is
// returned. Values set by environment variables or flags do not change at
// runtime; a file value that one of them overrides keeps losing.
type Dynamic[T any] struct {
	cfg     *Config
	section string
	cur     atomic.Pointer[T]

	mu   sync.Mutex
	subs map[int]func(old, new T)
	next int
}

// NewDynamic binds section into a T now (validation errors are returned, as for
// Bind) and arranges for it to be rebound on every Config.Reload.
func NewDynamic[T any](c *Config, section string) (*Dynamic[T], error) {
	v, err := Bind[T](c, section)
	if err != nil {
		return nil, err
	}
	d := &Dynamic[T]{cfg: c, section: section, subs: map[int]func(T, T){}}
	d.cur.Store(&v)
	if c.shared != nil {
		c.shared.mu.Lock()
		c.shared.dyn = append(c.shared.dyn, d)
		c.shared.mu.Unlock()
	}
	return d, nil
}

// Get returns the current value.
func (d *Dynamic[T]) Get() T { return *d.cur.Load() }

// OnChange registers fn to be called each time a reload changes the value,
// after every Dynamic of that reload is installed (so fn sees the new value of
// the others too). Callbacks run in the goroutine that reloads, in
// registration order; keep them quick. A callback that panics is recovered and
// reported in the reload's error. The returned function unregisters fn.
func (d *Dynamic[T]) OnChange(fn func(old, new T)) (stop func()) {
	d.mu.Lock()
	id := d.next
	d.next++
	d.subs[id] = fn
	d.mu.Unlock()
	return func() {
		d.mu.Lock()
		delete(d.subs, id)
		d.mu.Unlock()
	}
}

// prepare implements dynamic: bind now, install later.
func (d *Dynamic[T]) prepare() (func() []func(), error) {
	nv, err := Bind[T](d.cfg, d.section)
	if err != nil {
		return nil, fmt.Errorf("dynamic section %q: %w", d.section, err)
	}
	return func() []func() {
		old := d.cur.Load()
		if reflect.DeepEqual(*old, nv) {
			return nil
		}
		d.cur.Store(&nv)
		d.mu.Lock()
		ids := make([]int, 0, len(d.subs))
		for id := range d.subs {
			ids = append(ids, id)
		}
		d.mu.Unlock()
		sort.Ints(ids)
		var calls []func()
		for _, id := range ids {
			d.mu.Lock()
			fn := d.subs[id]
			d.mu.Unlock()
			if fn != nil {
				o, n := *old, nv
				calls = append(calls, func() { fn(o, n) })
			}
		}
		return calls
	}, nil
}

// Refresh rebinds this section from the files as they are now (it does not
// re-read them) and installs the result if it differs. On a binding or
// validation error the current value is kept and the error returned.
func (d *Dynamic[T]) Refresh() error {
	if d.cfg.shared != nil {
		d.cfg.shared.reloading.Lock()
		defer d.cfg.shared.reloading.Unlock()
	}
	commit, err := d.prepare()
	if err != nil {
		return fmt.Errorf("config: keeping the previous value: %w", err)
	}
	return runCallbacks(commit())
}

// runCallbacks runs OnChange callbacks, recovering panics into the error.
func runCallbacks(calls []func()) error {
	var errs []error
	for _, call := range calls {
		func() {
			defer func() {
				if p := recover(); p != nil {
					errs = append(errs, fmt.Errorf("config: an OnChange callback panicked: %v", p))
				}
			}()
			call()
		}()
	}
	return errors.Join(errs...)
}

// Reload re-reads config.yaml, config-{profile}.yaml and .env and applies them
// to every Dynamic value, all or nothing (see Dynamic). Reloads are serialised:
// two at once run one after the other. The error says why nothing changed (a
// file that does not parse, a section that fails validation) or which OnChange
// callbacks panicked (the values are installed either way).
//
// A Config built with FromMap has no files: Reload only rebinds its Dynamic
// values (which re-read the same literals, so nothing changes).
func (c *Config) Reload() error {
	if c.shared == nil {
		return nil
	}
	return c.reloadWith(c.shared.reload)
}

// reloadWith installs new values with swap (re-read files, rotated secrets),
// rebinds every Dynamic against them and commits, or puts the previous values
// back if any fails.
func (c *Config) reloadWith(swap func() (rollback func(), err error)) error {
	c.shared.reloading.Lock()
	defer c.shared.reloading.Unlock()
	rollback := func() {}
	if swap != nil {
		rb, err := swap()
		if err != nil {
			return fmt.Errorf("config: reload failed, nothing changed: %w", err)
		}
		rollback = rb
	}
	c.shared.mu.Lock()
	dyn := append([]dynamic(nil), c.shared.dyn...)
	c.shared.mu.Unlock()
	commits := make([]func() []func(), 0, len(dyn))
	var errs []error
	for _, d := range dyn {
		commit, err := d.prepare()
		if err != nil {
			errs = append(errs, err)
			continue
		}
		commits = append(commits, commit)
	}
	if len(errs) > 0 {
		rollback()
		// Rebind against the restored files, so Explain shows the values in
		// force and not the rejected ones the failed attempt recorded.
		for _, d := range dyn {
			_, _ = d.prepare()
		}
		return fmt.Errorf("config: reload rejected, nothing changed: %w", errors.Join(errs...))
	}
	var calls []func()
	for _, commit := range commits {
		calls = append(calls, commit()...)
	}
	c.shared.mu.Lock()
	ids := make([]int, 0, len(c.shared.hooks))
	for id := range c.shared.hooks {
		ids = append(ids, id)
	}
	sort.Ints(ids)
	for _, id := range ids {
		calls = append(calls, c.shared.hooks[id])
	}
	c.shared.mu.Unlock()
	return runCallbacks(calls)
}

// OnReload registers fn to run after every reload that applied (after the
// Dynamic values and their OnChange callbacks), for a component that caches
// what it bound lazily and must drop it so it reads the new files. It runs in
// the reloading goroutine; a panic is recovered and reported in the reload's
// error. The returned function unregisters fn.
func (c *Config) OnReload(fn func()) (stop func()) {
	if c.shared == nil || fn == nil {
		return func() {}
	}
	c.shared.mu.Lock()
	if c.shared.hooks == nil {
		c.shared.hooks = map[int]func(){}
	}
	id := c.shared.nextHook
	c.shared.nextHook++
	c.shared.hooks[id] = fn
	c.shared.mu.Unlock()
	return func() {
		c.shared.mu.Lock()
		delete(c.shared.hooks, id)
		c.shared.mu.Unlock()
	}
}
