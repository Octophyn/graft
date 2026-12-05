package di

import (
	"strings"
	"testing"
)

type conn struct{ name string }
type plugin interface{ ID() string }
type pa struct{}
type pb struct{}

func (pa) ID() string { return "a" }
func (pb) ID() string { return "b" }

type mailer struct{}

func TestNamedProvidersOfTheSameType(t *testing.T) {
	c := New()
	_ = c.Provide(func() *conn { return &conn{"primary"} })
	_ = c.Provide(func() *conn { return &conn{"replica"} }, Name("replica"))
	_ = c.Provide(func() *conn { return &conn{"analytics"} }, Name("analytics"))
	var got string
	err := c.Invoke(func(def *conn, n Named[*conn]) {
		got = def.name + "," + strings.Join(n.Names(), ",") + "," + n.Must("replica").name
	})
	if err != nil || got != "primary,analytics,replica,replica" {
		t.Fatalf("%v %q", err, got)
	}
	if err := c.Provide(func() *conn { return &conn{} }, Name("replica")); err == nil || !strings.Contains(err.Error(), `named "replica"`) {
		t.Fatalf("a duplicate name must be rejected: %v", err)
	}
}

func TestNamedMustPanicsListingTheNames(t *testing.T) {
	c := New()
	_ = c.Provide(func() *conn { return &conn{} }, Name("a"))
	defer func() {
		if r := recover(); r == nil || !strings.Contains(r.(string), `"nope"`) || !strings.Contains(r.(string), "[a]") {
			t.Fatalf("%v", r)
		}
	}()
	_ = c.Invoke(func(n Named[*conn]) { n.Must("nope") })
}

func TestMultiCollectsInOrderAndNeverConflicts(t *testing.T) {
	c := New()
	_ = c.Provide(func() pa { return pa{} }, As[plugin](), Multi())
	_ = c.Provide(func() pb { return pb{} }, As[plugin](), Multi())
	var ids []string
	if err := c.Invoke(func(all All[plugin]) {
		for _, p := range all.Items() {
			ids = append(ids, p.ID())
		}
	}); err != nil || strings.Join(ids, "") != "ab" {
		t.Fatalf("%v %v", err, ids)
	}
	// without Multi two providers of one interface still conflict
	d := New()
	_ = d.Provide(func() pa { return pa{} }, As[plugin]())
	if err := d.Provide(func() pb { return pb{} }, As[plugin]()); err == nil {
		t.Fatal("the duplicate check must stay for ordinary providers")
	}
}

func TestAllIsEmptyNotAnError(t *testing.T) {
	c := New()
	n := -1
	if err := c.Invoke(func(all All[plugin]) { n = all.Len() }); err != nil || n != 0 {
		t.Fatalf("%v %d", err, n)
	}
}

func TestOptional(t *testing.T) {
	c := New()
	var present bool
	var fallback *mailer
	def := &mailer{}
	if err := c.Invoke(func(o Optional[*mailer]) { present = o.Present(); fallback = o.Or(def) }); err != nil || present || fallback != def {
		t.Fatalf("absent: %v %v", err, present)
	}
	m := &mailer{}
	_ = c.Supply(m)
	var got *mailer
	if err := c.Invoke(func(o Optional[*mailer]) { got, _ = o.Get() }); err != nil || got != m {
		t.Fatalf("present: %v", err)
	}
}

func TestOptionalDoesNotHideAFailingProvider(t *testing.T) {
	c := New()
	_ = c.Provide(func() (*mailer, error) { return nil, errTest })
	if err := c.Invoke(func(Optional[*mailer]) {}); err == nil {
		t.Fatal("a provider that exists but fails is an error, not 'absent'")
	}
}

var errTest = &testErr{}

type testErr struct{}

func (*testErr) Error() string { return "boom" }

type cycA struct{ b Lazy[*cycB] }
type cycB struct{ a *cycA }

func TestLazyBreaksACycle(t *testing.T) {
	c := New()
	_ = c.Provide(func(b Lazy[*cycB]) *cycA { return &cycA{b} })
	_ = c.Provide(func(a *cycA) *cycB { return &cycB{a} })
	if err := c.Build(); err != nil {
		t.Fatal(err)
	}
	a, _ := Get[*cycA](c)
	if b := a.b.Must(); b.a != a {
		t.Fatal("the lazy dependency resolves to the real singleton")
	}
	// the same graph without Lazy is a cycle
	d := New()
	_ = d.Provide(func(b *cycB) *cycA { return &cycA{} })
	_ = d.Provide(func(a *cycA) *cycB { return &cycB{a} })
	if err := d.Validate(); err == nil || !strings.Contains(err.Error(), "cycle") {
		t.Fatalf("%v", err)
	}
}

func TestLazyResolvedDuringConstructionIsAnError(t *testing.T) {
	c := New()
	_ = c.Provide(func(b Lazy[*cycB]) *cycA { b.Must(); return &cycA{} })
	_ = c.Provide(func(a *cycA) *cycB { return &cycB{a} })
	defer func() {
		if r := recover(); r == nil {
			t.Fatal("resolving a lazy dependency inside its own cycle must fail loudly")
		}
	}()
	if err := c.Build(); err != nil {
		panic(err)
	}
}

func TestLazyNeedsAProvider(t *testing.T) {
	c := New()
	_ = c.Provide(func(Lazy[*mailer]) *conn { return &conn{} })
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "no provider") {
		t.Fatalf("%v", err)
	}
}

func TestMissingRequiredDependencyStillReported(t *testing.T) {
	c := New()
	_ = c.Provide(func(*mailer) *conn { return &conn{} })
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "which has no provider") {
		t.Fatalf("%v", err)
	}
}

func TestNamedOverrideAndHas(t *testing.T) {
	c := New()
	_ = c.Provide(func() *conn { return &conn{"real"} }, Name("x"))
	if Has[*conn](c) {
		t.Fatal("a named provider is not the default provider")
	}
	if err := c.Override(func() *conn { return &conn{"fake"} }, Name("x")); err != nil {
		t.Fatal(err)
	}
	var got string
	_ = c.Invoke(func(n Named[*conn]) { got = n.Must("x").name })
	if got != "fake" {
		t.Fatalf("%q", got)
	}
	_ = c.Supply(&mailer{})
	if !Has[*mailer](c) {
		t.Fatal("Has")
	}
}

func TestNameAndMultiCannotBeCombined(t *testing.T) {
	if err := New().Provide(func() *conn { return &conn{} }, Name("a"), Multi()); err == nil {
		t.Fatal("expected an error")
	}
}

func TestWrappersWorkWithGeneratedAdaptersToo(t *testing.T) {
	c := New()
	_ = c.Supply(&conn{"x"}, Name("n"))
	var seen string
	ctor := func(n Named[*conn]) *mailer { seen = n.Must("n").name; return &mailer{} }
	RegisterCtor(ctor, func(a []any) (any, error) { p0, _ := a[0].(Named[*conn]); return ctor(p0), nil })
	if err := c.Provide(ctor); err != nil {
		t.Fatal(err)
	}
	if err := c.Build(); err != nil || seen != "x" {
		t.Fatalf("%v %q", err, seen)
	}
}

func TestNamedGet(t *testing.T) {
	c := New()
	primary := &mailer{}
	_ = c.Provide(func() *mailer { return primary }, Name("primary"))
	var hit, miss bool
	var got *mailer
	if err := c.Invoke(func(n Named[*mailer]) {
		got, hit = n.Get("primary")
		_, miss = n.Get("nope")
	}); err != nil || !hit || miss || got != primary {
		t.Fatalf("%v hit=%v miss=%v", err, hit, miss)
	}
}
