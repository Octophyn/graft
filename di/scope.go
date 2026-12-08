package di

import (
	"context"
	"errors"
	"fmt"
	"io"
	"reflect"
	"sync"
)

// ErrNoScope is returned by Scoped when the context carries no scope (see
// WithScope; web.RequestScope opens one per request).
//
// Experimental: transient and scoped components may change in a minor release.
var ErrNoScope = errors.New("di: no scope in the context (open one with di.WithScope, or web.RequestScope for requests)")

type scopeKey struct{}

// scope holds one value per type for its lifetime.
type scope struct {
	mu      sync.Mutex
	entries map[reflect.Type]*scopeEntry
	order   []*scopeEntry // creation order, closed in reverse
	ended   bool
}

type scopeEntry struct {
	once sync.Once
	v    any
	err  error
}

// WithScope returns a context carrying a new scope and the function that ends
// it. Scoped values created in it are shared by everything using that
// context; end closes those that implement io.Closer, newest first, and
// returns their errors. web.RequestScope opens one for each request; open
// one yourself for a job, a message, or a unit of work of your own.
//
//	ctx, end := di.WithScope(ctx)
//	defer end()
//
// Experimental: transient and scoped components may change in a minor release.
func WithScope(ctx context.Context) (context.Context, func() error) {
	s := &scope{entries: map[reflect.Type]*scopeEntry{}}
	return context.WithValue(ctx, scopeKey{}, s), s.end
}

// Scoped returns the scope's T, building it with f on first use: one T per
// scope, whatever the number of callers or goroutines. Make T's provider
// Transient so each scope gets its own. Without a scope in ctx it returns
// ErrNoScope; after the scope ended, an error.
//
//	uow, err := di.Scoped(ctx, h.uow)   // h.uow is a di.Factory[*UnitOfWork]
//
// Experimental: transient and scoped components may change in a minor release.
func Scoped[T any](ctx context.Context, f Factory[T]) (T, error) {
	var zero T
	s, _ := ctx.Value(scopeKey{}).(*scope)
	if s == nil {
		return zero, ErrNoScope
	}
	t := reflect.TypeFor[T]()
	s.mu.Lock()
	if s.ended {
		s.mu.Unlock()
		return zero, fmt.Errorf("di: the scope has ended; %s cannot be created in it", t)
	}
	e, ok := s.entries[t]
	if !ok {
		e = &scopeEntry{}
		s.entries[t] = e
	}
	s.mu.Unlock()
	// Built outside the lock, so building T may itself use other scoped values.
	e.once.Do(func() {
		var v T
		v, e.err = f.New()
		e.v = v
		if e.err == nil {
			s.mu.Lock()
			s.order = append(s.order, e)
			s.mu.Unlock()
		}
	})
	if e.err != nil {
		return zero, e.err
	}
	v, _ := e.v.(T) // a nil interface value is a valid, nil T
	return v, nil
}

func (s *scope) end() error {
	s.mu.Lock()
	if s.ended {
		s.mu.Unlock()
		return nil
	}
	s.ended = true
	order := s.order
	s.mu.Unlock()
	var errs []error
	for i := len(order) - 1; i >= 0; i-- {
		if c, ok := order[i].v.(io.Closer); ok {
			if err := c.Close(); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}
