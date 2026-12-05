package graft

import (
	"context"

	"github.com/Octophyn/graft/config"
	"github.com/Octophyn/graft/di"
)

// Option configures the application. Module is also an Option, so modules and
// settings can be mixed in graft.Run(...).
type Option interface{ apply(*App) }

type optionFunc func(*App)

func (f optionFunc) apply(a *App) { f(a) }

// Item is one declaration inside a module.
type Item func(*moduleSpec)

type moduleSpec struct {
	provides []providerSpec
	supplies []supplySpec
	invokes  []any
	onStart  []func(context.Context) error
	onStop   []func(context.Context) error

	conditionals []conditional

	secretSources []secretSourceSpec
}

type providerSpec struct {
	ctor any
	opts []di.Option
}

type supplySpec struct {
	value any
	opts  []di.Option
}

// Module is the unit of composition: a named bundle of providers, startup
// wiring and lifecycle hooks.
type Module struct {
	name string
	spec moduleSpec
}

// NewModule declares a module.
func NewModule(name string, items ...Item) Module {
	m := Module{name: name}
	for _, it := range items {
		it(&m.spec)
	}
	return m
}

// Name returns the module name.
func (m Module) Name() string { return m.name }

func (m Module) apply(a *App) { a.modules = append(a.modules, m) }

// Provide registers constructors: func(deps...) T or func(deps...) (T, error).
func Provide(ctors ...any) Item {
	return func(s *moduleSpec) {
		for _, c := range ctors {
			s.provides = append(s.provides, providerSpec{ctor: c})
		}
	}
}

// ProvideAs registers a constructor that is also resolvable as interface I.
func ProvideAs[I any](ctor any) Item {
	return func(s *moduleSpec) {
		s.provides = append(s.provides, providerSpec{ctor: ctor, opts: []di.Option{di.As[I]()}})
	}
}

// ProvideNamed registers a constructor under a name, for when a type is
// provided more than once (a primary and a replica database). It is not the
// default provider of its type: consumers take a di.Named[T] parameter and
// ask for it by name.
//
//	graft.ProvideNamed("replica", NewReplicaDB)
//	func NewReports(dbs di.Named[*sql.DB]) *Reports { return &Reports{db: dbs.Must("replica")} }
func ProvideNamed(name string, ctor any) Item {
	return func(s *moduleSpec) {
		s.provides = append(s.provides, providerSpec{ctor: ctor, opts: []di.Option{di.Name(name)}})
	}
}

// SupplyNamed is ProvideNamed for a ready-made value.
func SupplyNamed(name string, value any) Item {
	return func(s *moduleSpec) {
		s.supplies = append(s.supplies, supplySpec{value: value, opts: []di.Option{di.Name(name)}})
	}
}

// ProvideMulti registers constructors as members of the collection of I: any
// number of modules may add to it, and a consumer takes a di.All[I] parameter
// to receive them all, in registration order.
//
//	graft.ProvideMulti[Plugin](NewAuditPlugin, NewMetricsPlugin)
func ProvideMulti[I any](ctors ...any) Item {
	return func(s *moduleSpec) {
		for _, c := range ctors {
			s.provides = append(s.provides, providerSpec{ctor: c, opts: []di.Option{di.As[I](), di.Multi()}})
		}
	}
}

// ProvideTransient registers constructors whose values are not singletons: a
// new one is built for every constructor that depends on it, and for every
// di.Factory.New call. With di.Scoped (web.RequestScope) it gives one value
// per request, closed at its end.
//
//	graft.ProvideTransient(NewUnitOfWork)
//
// Experimental: transient and scoped components may change in a minor release.
func ProvideTransient(ctors ...any) Item {
	return func(s *moduleSpec) {
		for _, c := range ctors {
			s.provides = append(s.provides, providerSpec{ctor: c, opts: []di.Option{di.Transient()}})
		}
	}
}

// Supply registers a ready-made value.
func Supply(values ...any) Item {
	return func(s *moduleSpec) {
		for _, v := range values {
			s.supplies = append(s.supplies, supplySpec{value: v})
		}
	}
}

// Invoke runs fn after the whole graph is built, with dependencies injected.
// Use it to register routes, subscribe handlers, etc.
func Invoke(fns ...any) Item {
	return func(s *moduleSpec) { s.invokes = append(s.invokes, fns...) }
}

// OnStart adds a startup hook, run after components are started.
func OnStart(fn func(context.Context) error) Item {
	return func(s *moduleSpec) { s.onStart = append(s.onStart, fn) }
}

// OnStop adds a shutdown hook, run before components are stopped.
func OnStop(fn func(context.Context) error) Item {
	return func(s *moduleSpec) { s.onStop = append(s.onStop, fn) }
}

// ProvideConfig binds a typed configuration struct T from a config section and
// makes it injectable. Binding or validation errors fail startup, listing
// every problem.
//
//	graft.ProvideConfig[ServerConfig]("server")
func ProvideConfig[T any](section string) Item {
	return Provide(func(c *config.Config) (T, error) { return config.Bind[T](c, section) })
}

// Override replaces the provider of each constructor's result type, whatever
// module registered it, so tests can swap a real component for a fake without
// touching the modules:
//
//	graft.New(modules..., graft.Override(NewFakeMailer))
//
// A constructor whose result is not provided yet is simply added.
func Override(ctors ...any) Option {
	return optionFunc(func(a *App) {
		for _, c := range ctors {
			a.overrides = append(a.overrides, override{ctor: c})
		}
	})
}

// OverrideAs is Override for a component other code depends on through
// interface I: the constructor's result replaces the provider of I.
//
//	graft.OverrideAs[Mailer](NewFakeMailer)
func OverrideAs[I any](ctor any) Option {
	return optionFunc(func(a *App) {
		a.overrides = append(a.overrides, override{ctor: ctor, opts: []di.Option{di.As[I]()}})
	})
}

// OverrideValue is Override for ready-made values.
func OverrideValue(values ...any) Option {
	return optionFunc(func(a *App) {
		for _, v := range values {
			a.overrides = append(a.overrides, override{value: v, isValue: true})
		}
	})
}

// OverrideValueAs is OverrideValue for a component other code depends on
// through interface I:
//
//	graft.OverrideValueAs[Mailer](&FakeMailer{})
func OverrideValueAs[I any](value any) Option {
	return optionFunc(func(a *App) {
		a.overrides = append(a.overrides, override{value: value, isValue: true, opts: []di.Option{di.As[I]()}})
	})
}

type override struct {
	ctor    any
	value   any
	isValue bool
	opts    []di.Option
}

// ConfigDefaults supplies configuration values used only where no other source
// (files, environment, flags) sets the key. Nested maps are flattened to dotted
// keys.
func ConfigDefaults(values map[string]any) Option {
	return optionFunc(func(a *App) { a.cfgDefaults = append(a.cfgDefaults, values) })
}

// ConfigOverride supplies configuration values that win over every other
// source, flags included. Later calls win over earlier ones.
func ConfigOverride(values map[string]any) Option {
	return optionFunc(func(a *App) { a.cfgOverrides = append(a.cfgOverrides, values) })
}
