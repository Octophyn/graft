package di

import (
	"fmt"
	"reflect"
	"sort"
)

// Parameter wrappers. A constructor (or an Invoke function) asks for more than
// "the one provider of T" by taking one of these types as a parameter. They are
// recognised from the function signature once, at startup; nothing here runs
// per request.
//
//	func NewReports(primary *DB, replicas di.Named[*DB], plugins di.All[Plugin], mail di.Optional[Mailer]) *Reports

// Optional is a dependency that may be absent. The constructor runs whether or
// not a provider of T exists.
type Optional[T any] struct {
	v  T
	ok bool
}

// Get returns the dependency and whether a provider exists.
func (o Optional[T]) Get() (T, bool) { return o.v, o.ok }

// Or returns the dependency, or def when there is no provider.
func (o Optional[T]) Or(def T) T {
	if o.ok {
		return o.v
	}
	return def
}

// Present reports whether a provider of T exists.
func (o Optional[T]) Present() bool { return o.ok }

// All is every provider registered with Multi for T (directly or through As),
// in registration order. It is empty, not an error, when there are none.
type All[T any] struct{ items []T }

// Items returns the collected values. The slice must not be modified.
func (a All[T]) Items() []T { return a.items }

// Len returns how many providers were collected.
func (a All[T]) Len() int { return len(a.items) }

// Named is every provider of T registered with Name, by name.
type Named[T any] struct{ m map[string]T }

// Get returns the provider registered under name.
func (n Named[T]) Get(name string) (T, bool) { v, ok := n.m[name]; return v, ok }

// Must returns the provider registered under name and panics when there is
// none; the panic message lists the names that exist. Call it from a
// constructor, so a wrong name fails at startup.
func (n Named[T]) Must(name string) T {
	v, ok := n.m[name]
	if !ok {
		panic(fmt.Sprintf("di: no %s provider named %q (have %v)", reflect.TypeFor[T](), name, n.Names()))
	}
	return v
}

// Names returns the registered names, sorted.
func (n Named[T]) Names() []string {
	out := make([]string, 0, len(n.m))
	for k := range n.m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Lazy defers resolving a dependency until Get is called. It breaks what would
// otherwise be a cycle, and avoids constructing something that is rarely used
// before it is needed. Every provider is still built at startup, so Get never
// constructs anything after Build and is safe for concurrent use.
type Lazy[T any] struct{ c *Container }

// Get returns the dependency.
func (l Lazy[T]) Get() (T, error) { return Get[T](l.c) }

// Must returns the dependency and panics on error.
func (l Lazy[T]) Must() T {
	v, err := l.Get()
	if err != nil {
		panic(err)
	}
	return v
}

type paramKind int

const (
	plain paramKind = iota
	optional
	all
	named
	lazy
	factory
)

// injectable is implemented (on the pointer) by the wrapper types.
type injectable interface {
	kind() paramKind
	elem() reflect.Type
	fill(c *Container) error
}

func (*Optional[T]) kind() paramKind    { return optional }
func (*Optional[T]) elem() reflect.Type { return reflect.TypeFor[T]() }
func (o *Optional[T]) fill(c *Container) error {
	p, ok := c.providers[reflect.TypeFor[T]()]
	if !ok {
		return nil
	}
	v, err := c.build(p)
	if err != nil {
		return err
	}
	o.v, _ = v.Interface().(T)
	o.ok = true
	return nil
}

func (*All[T]) kind() paramKind    { return all }
func (*All[T]) elem() reflect.Type { return reflect.TypeFor[T]() }
func (a *All[T]) fill(c *Container) error {
	for _, p := range c.multi[reflect.TypeFor[T]()] {
		v, err := c.build(p)
		if err != nil {
			return err
		}
		x, _ := v.Interface().(T)
		a.items = append(a.items, x)
	}
	return nil
}

func (*Named[T]) kind() paramKind    { return named }
func (*Named[T]) elem() reflect.Type { return reflect.TypeFor[T]() }
func (n *Named[T]) fill(c *Container) error {
	n.m = map[string]T{}
	for name, p := range c.named[reflect.TypeFor[T]()] {
		v, err := c.build(p)
		if err != nil {
			return err
		}
		n.m[name], _ = v.Interface().(T)
	}
	return nil
}

func (*Lazy[T]) kind() paramKind    { return lazy }
func (*Lazy[T]) elem() reflect.Type { return reflect.TypeFor[T]() }
func (l *Lazy[T]) fill(c *Container) error {
	l.c = c
	return nil
}

// Factory builds values of T on demand: a fresh one at every New when T's
// provider is Transient, the singleton otherwise. Declare it as a constructor
// parameter:
//
//	func NewHandlers(uow di.Factory[*UnitOfWork]) *Handlers
//
// Experimental: transient and scoped components may change in a minor release.
type Factory[T any] struct{ c *Container }

// New builds (or, for a singleton, returns) a T.
func (f Factory[T]) New() (T, error) {
	var zero T
	if f.c == nil {
		return zero, fmt.Errorf("di: Factory[%s] was not injected by a container", reflect.TypeFor[T]())
	}
	return Get[T](f.c)
}

// Must is New for when an error is a programming error: it panics.
func (f Factory[T]) Must() T {
	v, err := f.New()
	if err != nil {
		panic(err)
	}
	return v
}

func (*Factory[T]) kind() paramKind    { return factory }
func (*Factory[T]) elem() reflect.Type { return reflect.TypeFor[T]() }
func (f *Factory[T]) fill(c *Container) error {
	f.c = c
	return nil
}

var injectableType = reflect.TypeFor[injectable]()

// wrapper returns the marker for a parameter type, or nil for a plain one.
func wrapper(t reflect.Type) injectable {
	if t.Kind() != reflect.Struct || !reflect.PointerTo(t).Implements(injectableType) {
		return nil
	}
	return reflect.New(t).Interface().(injectable)
}

// paramValue resolves one parameter of a constructor or Invoke function.
func (c *Container) paramValue(t reflect.Type) (reflect.Value, error) {
	if w := wrapper(t); w != nil {
		ptr := reflect.New(t)
		if err := ptr.Interface().(injectable).fill(c); err != nil {
			return reflect.Value{}, err
		}
		return ptr.Elem(), nil
	}
	p, ok := c.providers[t]
	if !ok {
		return reflect.Value{}, fmt.Errorf("di: no provider for %s", t)
	}
	return c.build(p)
}

// deps returns the providers a parameter depends on, and an error when a
// required one is missing.
func (c *Container) deps(t reflect.Type) ([]*provider, error) {
	w := wrapper(t)
	if w == nil {
		p, ok := c.providers[t]
		if !ok {
			return nil, fmt.Errorf("%s, which has no provider", t)
		}
		return []*provider{p}, nil
	}
	e := w.elem()
	switch w.kind() {
	case optional:
		if p, ok := c.providers[e]; ok {
			return []*provider{p}, nil
		}
	case all:
		return c.multi[e], nil
	case named:
		out := make([]*provider, 0, len(c.named[e]))
		for _, p := range c.named[e] {
			out = append(out, p)
		}
		sort.Slice(out, func(i, j int) bool { return out[i].name < out[j].name })
		return out, nil
	case lazy, factory:
		if _, ok := c.providers[e]; !ok {
			return nil, fmt.Errorf("%s (inside %s), which has no provider", e, t)
		}
	}
	return nil, nil
}

// Has reports whether a default provider of T is registered.
func Has[T any](c *Container) bool {
	_, ok := c.providers[reflect.TypeFor[T]()]
	return ok
}
