package graft_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/config"
	"github.com/Octophyn/graft/di"
)

type greeter interface{ Hi() string }
type english struct{}
type french struct{}

func (english) Hi() string { return "hello" }
func (french) Hi() string  { return "bonjour" }

func newApp(t *testing.T, cfg map[string]any, items ...any) (*graft.App, error) {
	t.Helper()
	opts := []graft.Option{graft.WithConfig(config.FromMap(cfg))}
	for _, it := range items {
		switch v := it.(type) {
		case graft.Module:
			opts = append(opts, v)
		case graft.Option:
			opts = append(opts, v)
		}
	}
	return graft.New(opts...)
}

func TestWhenPropertyAppliesItems(t *testing.T) {
	var ran bool
	mod := graft.NewModule("m", graft.When(graft.Property("feature.on", "true"),
		graft.Provide(func() english { return english{} }),
		graft.Invoke(func(english) { ran = true })))
	if _, err := newApp(t, map[string]any{"feature": map[string]any{"on": true}}, mod); err != nil || !ran {
		t.Fatalf("applies when the property matches: %v ran=%v", err, ran)
	}
	ran = false
	if _, err := newApp(t, map[string]any{"feature": map[string]any{"on": false}}, mod); err != nil || ran {
		t.Fatalf("does not apply otherwise: %v ran=%v", err, ran)
	}
}

func TestMissingOffersADefaultTheApplicationCanReplace(t *testing.T) {
	library := graft.NewModule("lib", graft.When(graft.Missing[greeter](), graft.ProvideAs[greeter](func() english { return english{} })))
	app := graft.NewModule("app", graft.ProvideAs[greeter](func() french { return french{} }))

	got := func(mods ...graft.Module) string {
		var hi string
		items := []any{}
		for _, m := range mods {
			items = append(items, m)
		}
		items = append(items, graft.NewModule("use", graft.Invoke(func(g greeter) { hi = g.Hi() })))
		if _, err := newApp(t, map[string]any{}, items...); err != nil {
			t.Fatal(err)
		}
		return hi
	}
	if g := got(library); g != "hello" {
		t.Fatalf("the default is used when nothing else is provided: %q", g)
	}
	if g := got(library, app); g != "bonjour" {
		t.Fatalf("the application's provider wins, wherever the modules are listed: %q", g)
	}
	if g := got(app, library); g != "bonjour" {
		t.Fatalf("order of modules must not matter: %q", g)
	}
}

func TestConditionCombinatorsAndProfiles(t *testing.T) {
	var n int
	count := graft.Invoke(func() { n++ })
	mod := graft.NewModule("m",
		graft.When(graft.AllOf(graft.Property("a", "1"), graft.Not(graft.Property("b", "1"))), count),
		graft.When(graft.AnyOf(graft.Property("x", "1"), graft.Property("a", "1")), count),
		graft.When(graft.Property("a", ""), count), // is set
		graft.When(graft.Property("missing", ""), count),
		graft.When(graft.Profiles("prod", "staging"), count),
	)
	if _, err := newApp(t, map[string]any{"a": 1}, mod); err != nil || n != 3 {
		t.Fatalf("want 3 applied, got %d (%v)", n, err)
	}
}

func TestNestedWhenAndOrdering(t *testing.T) {
	var order []string
	mod := graft.NewModule("m",
		graft.When(graft.Property("a", "1"),
			graft.Provide(func() english { return english{} }),
			graft.When(graft.Present[english](), graft.Invoke(func() { order = append(order, "inner") }))),
		graft.When(graft.Present[english](), graft.Invoke(func() { order = append(order, "later") })),
	)
	if _, err := newApp(t, map[string]any{"a": 1}, mod); err != nil || strings.Join(order, ",") != "later,inner" && strings.Join(order, ",") != "inner,later" || len(order) != 2 {
		t.Fatalf("%v %v", err, order)
	}
}

func TestConditionsAreReported(t *testing.T) {
	mod := graft.NewModule("m",
		graft.When(graft.Property("on", "true"), graft.Provide(func() english { return english{} })),
		graft.When(graft.Property("off", "true"), graft.Provide(func() french { return french{} })))
	app, err := newApp(t, map[string]any{"on": true, "off": false}, mod)
	if err != nil {
		t.Fatal(err)
	}
	rep := app.Inspect()
	if len(rep.Conditions) != 2 || !rep.Conditions[0].Applied || rep.Conditions[1].Applied ||
		rep.Conditions[0].Module != "m" || !strings.Contains(rep.Conditions[1].Condition, "off=true") {
		t.Fatalf("%+v", rep.Conditions)
	}
}

func TestConditionalProviderConflictNamesTheModule(t *testing.T) {
	mod := graft.NewModule("lib",
		graft.Provide(func() english { return english{} }),
		graft.When(graft.Property("a", "1"), graft.Provide(func() english { return english{} })))
	if _, err := newApp(t, map[string]any{"a": 1}, mod); err == nil || !strings.Contains(err.Error(), `module "lib"`) || !strings.Contains(err.Error(), "a=1") {
		t.Fatalf("%v", err)
	}
}

type db struct{ name string }
type plugin interface{ Name() string }
type p1 struct{}
type p2 struct{}

func (p1) Name() string { return "p1" }
func (p2) Name() string { return "p2" }

func TestNamedMultiAndOptionalThroughTheApp(t *testing.T) {
	var got string
	app := graft.NewModule("m",
		graft.Provide(func() *db { return &db{"primary"} }),
		graft.ProvideNamed("replica", func() *db { return &db{"replica"} }),
		graft.SupplyNamed("audit", &db{"audit"}),
		graft.ProvideMulti[plugin](func() p1 { return p1{} }),
		graft.ProvideMulti[plugin](func() p2 { return p2{} }),
		graft.Invoke(func(def *db, dbs di.Named[*db], ps di.All[plugin], m di.Optional[*english]) {
			var names []string
			for _, p := range ps.Items() {
				names = append(names, p.Name())
			}
			got = def.name + "|" + strings.Join(dbs.Names(), ",") + "|" + strings.Join(names, ",") + "|" + boolStr(m.Present())
		}))
	if _, err := newApp(t, map[string]any{}, app); err != nil || got != "primary|audit,replica|p1,p2|false" {
		t.Fatalf("%v %q", err, got)
	}
}

func boolStr(b bool) string {
	if b {
		return "true"
	}
	return "false"
}

func TestWhenRefusesAZeroCondition(t *testing.T) {
	defer func() {
		if p := recover(); p == nil || !strings.Contains(fmt.Sprint(p), "condition is empty") {
			t.Fatalf("want a clear panic, got %v", p)
		}
	}()
	graft.When(graft.Condition{})
}
