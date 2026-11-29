package graft

import (
	"fmt"
	"reflect"
	"strings"

	"github.com/Octophyn/graft/config"
	"github.com/Octophyn/graft/di"
)

// Condition decides whether the items of a When apply. Conditions are
// evaluated once, while the application is wired, after every unconditional
// provider of every module is registered; conditional groups are then
// evaluated in module and declaration order, and a group that applies is
// visible to the ones after it. The outcome of each is shown by
// `graft doctor`. Conditions come from the constructors below (Property,
// Profiles, Missing, Present, Not, AllOf, AnyOf); more may be added.
type Condition struct {
	desc string
	test func(env condEnv) bool
}

type condEnv struct {
	cfg *config.Config
	c   *di.Container
}

// String describes the condition, for reports.
func (c Condition) String() string { return c.desc }

// Property is true when the configuration key has the given value (compared as
// text, so true, 8080 and "prod" all work). An empty want is true when the key
// is set to anything.
//
//	graft.When(graft.Property("cache.enabled", "true"), cache.Module())
func Property(key, want string) Condition {
	desc := fmt.Sprintf("property %s=%s", key, want)
	if want == "" {
		desc = fmt.Sprintf("property %s is set", key)
	}
	return Condition{desc: desc, test: func(e condEnv) bool {
		v, _, ok := e.cfg.Lookup(key)
		if !ok {
			return false
		}
		s := fmt.Sprint(v)
		return want == "" && s != "" || s == want
	}}
}

// Profiles is true when the active profile is one of names.
func Profiles(names ...string) Condition {
	return Condition{desc: "profile in " + strings.Join(names, ","), test: func(e condEnv) bool {
		for _, n := range names {
			if e.cfg.Profile() == n {
				return true
			}
		}
		return false
	}}
}

// Missing is true when no provider of T is registered yet. A library module
// uses it to offer a default that the application replaces by providing its
// own:
//
//	graft.When(graft.Missing[Mailer](), graft.ProvideAs[Mailer](NewSMTPMailer))
func Missing[T any]() Condition {
	return Condition{desc: "missing " + reflect.TypeFor[T]().String(), test: func(e condEnv) bool { return !di.Has[T](e.c) }}
}

// Present is true when a provider of T is registered.
func Present[T any]() Condition {
	return Condition{desc: "present " + reflect.TypeFor[T]().String(), test: func(e condEnv) bool { return di.Has[T](e.c) }}
}

// Not negates a condition.
func Not(c Condition) Condition {
	return Condition{desc: "not (" + c.desc + ")", test: func(e condEnv) bool { return !c.test(e) }}
}

// AllOf is true when every condition is.
func AllOf(cs ...Condition) Condition { return combine("all of", true, cs) }

// AnyOf is true when at least one condition is.
func AnyOf(cs ...Condition) Condition { return combine("any of", false, cs) }

func combine(word string, and bool, cs []Condition) Condition {
	parts := make([]string, len(cs))
	for i, c := range cs {
		parts[i] = c.desc
	}
	return Condition{desc: word + " (" + strings.Join(parts, "; ") + ")", test: func(e condEnv) bool {
		for _, c := range cs {
			if c.test(e) != and {
				return !and
			}
		}
		return and
	}}
}

// When includes items only if the condition holds when the application is
// wired. Items may be anything a module accepts: providers, values, invokes,
// hooks, and further When groups.
//
// It panics on a zero Condition: build one with a constructor.
func When(cond Condition, items ...Item) Item {
	if cond.test == nil {
		panic("graft.When: the condition is empty; build it with graft.Property, Profiles, Missing, Present, Not, AllOf or AnyOf")
	}
	return func(s *moduleSpec) {
		var inner moduleSpec
		for _, it := range items {
			it(&inner)
		}
		s.conditionals = append(s.conditionals, conditional{cond: cond, spec: inner})
	}
}

type conditional struct {
	cond Condition
	spec moduleSpec
}

// ConditionReport is the outcome of one When group, as `graft doctor` reports
// it. Fields may be added.
type ConditionReport struct {
	Module    string `json:"module"`
	Condition string `json:"condition"`
	Applied   bool   `json:"applied"`
}

// applyConditionals evaluates every When group in order and registers the ones
// that hold.
func (a *App) applyConditionals(c *di.Container) error {
	type pending struct {
		module int
		conditional
	}
	var work []pending
	for i, m := range a.modules {
		for _, cd := range m.spec.conditionals {
			work = append(work, pending{i, cd})
		}
		a.modules[i].spec.conditionals = nil
	}
	env := condEnv{cfg: a.cfg, c: c}
	for len(work) > 0 {
		w := work[0]
		work = work[1:]
		m := &a.modules[w.module]
		ok := w.cond.test(env)
		a.conditions = append(a.conditions, ConditionReport{Module: m.name, Condition: w.cond.desc, Applied: ok})
		if !ok {
			continue
		}
		for _, s := range w.spec.supplies {
			if err := c.Supply(s.value, s.opts...); err != nil {
				return fmt.Errorf("module %q (when %s): %w", m.name, w.cond.desc, err)
			}
		}
		for _, p := range w.spec.provides {
			if err := c.Provide(p.ctor, p.opts...); err != nil {
				return fmt.Errorf("module %q (when %s): %w", m.name, w.cond.desc, err)
			}
		}
		m.spec.invokes = append(m.spec.invokes, w.spec.invokes...)
		m.spec.onStart = append(m.spec.onStart, w.spec.onStart...)
		m.spec.onStop = append(m.spec.onStop, w.spec.onStop...)
		for _, cd := range w.spec.conditionals {
			work = append(work, pending{w.module, cd})
		}
	}
	return nil
}
