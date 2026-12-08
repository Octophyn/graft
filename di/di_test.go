package di

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

type (
	db    struct{}
	repo  struct{ db *db }
	svc   struct{ repo *repo }
	iface interface{ Hi() string }
	impl  struct{}
)

func (*impl) Hi() string { return "hi" }

func TestBuildOrderAndGet(t *testing.T) {
	c := New()
	// registered out of order on purpose
	must(t, c.Provide(func(r *repo) *svc { return &svc{r} }))
	must(t, c.Provide(func(d *db) *repo { return &repo{d} }))
	must(t, c.Provide(func() *db { return &db{} }))
	must(t, c.Build())
	s, err := Get[*svc](c)
	must(t, err)
	if s.repo == nil || s.repo.db == nil {
		t.Fatal("not wired")
	}
	inst := c.Instances()
	if _, ok := inst[0].(*db); !ok || len(inst) != 3 {
		t.Fatalf("dependencies must be built first: %#v", inst)
	}
}

func TestInterfaceBinding(t *testing.T) {
	c := New()
	must(t, c.Provide(func() *impl { return &impl{} }, As[iface]()))
	must(t, c.Build())
	i, err := Get[iface](c)
	must(t, err)
	if i.Hi() != "hi" {
		t.Fatal()
	}
}

func TestMissingAndCycle(t *testing.T) {
	c := New()
	must(t, c.Provide(func(*db) *repo { return nil }))
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "no provider") {
		t.Fatalf("got %v", err)
	}
	c = New()
	must(t, c.Provide(func(*svc) *repo { return nil }))
	must(t, c.Provide(func(*repo) *svc { return nil }))
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "cycle") {
		t.Fatalf("got %v", err)
	}
}

func TestDuplicateAndCtorError(t *testing.T) {
	c := New()
	must(t, c.Provide(func() *db { return nil }))
	if err := c.Provide(func() *db { return nil }); err == nil {
		t.Fatal("want duplicate error")
	}
	c = New()
	boom := errors.New("boom")
	must(t, c.Provide(func() (*db, error) { return nil, boom }))
	if err := c.Build(); !errors.Is(err, boom) {
		t.Fatalf("got %v", err)
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// ---- generated adapters

type (
	cfgT   struct{ n int }
	maybe  interface{ M() }
	failer struct{}
)

var constructed []string

func newCfg() *cfgT { constructed = append(constructed, "cfg"); return &cfgT{7} }
func newRepoT(c *cfgT, d iface) (*repo, error) {
	constructed = append(constructed, "repo")
	return &repo{}, nil
}
func newIface() iface             { constructed = append(constructed, "iface"); return &impl{} }
func newNilMaybe() maybe          { return nil }
func newFailer() (*failer, error) { return nil, errors.New("boom") }

func init() {
	RegisterCtor(newCfg, func([]any) (any, error) { return newCfg(), nil })
	RegisterCtor(newRepoT, func(a []any) (any, error) {
		p0, _ := a[0].(*cfgT)
		p1, _ := a[1].(iface)
		return newRepoT(p0, p1)
	})
	RegisterCtor(newIface, func([]any) (any, error) { return newIface(), nil })
	RegisterCtor(newNilMaybe, func([]any) (any, error) { return newNilMaybe(), nil })
	RegisterCtor(newFailer, func([]any) (any, error) { return newFailer() })
}

func buildAdapted(t *testing.T) (*Container, []string) {
	t.Helper()
	constructed = nil
	c := New()
	must(t, c.Provide(newRepoT)) // out of order on purpose
	must(t, c.Provide(newIface))
	must(t, c.Provide(newCfg))
	must(t, c.Build())
	return c, constructed
}

func TestAdaptersMatchReflection(t *testing.T) {
	typed, typedOrder := buildAdapted(t)
	if typed.TypedProviders() != 3 {
		t.Fatalf("all three constructors have adapters: %d", typed.TypedProviders())
	}
	t.Setenv("GRAFT_NO_CODEGEN", "1")
	refl, reflOrder := buildAdapted(t)
	if refl.TypedProviders() != 0 {
		t.Fatal("GRAFT_NO_CODEGEN must force reflection")
	}
	if strings.Join(typedOrder, ",") != strings.Join(reflOrder, ",") {
		t.Fatalf("construction order differs: %v vs %v", typedOrder, reflOrder)
	}
	ti, ri := typed.Instances(), refl.Instances()
	if len(ti) != len(ri) {
		t.Fatal("different instance counts")
	}
	for i := range ti {
		if reflectType(ti[i]) != reflectType(ri[i]) {
			t.Fatalf("instance %d: %T vs %T", i, ti[i], ri[i])
		}
	}
	if !strings.EqualFold(strings.Join(typed.Graph(), "|"), strings.Join(refl.Graph(), "|")) {
		t.Fatal("graphs differ")
	}
}

func reflectType(v any) string {
	return strings.TrimPrefix(strings.TrimPrefix(typeName(v), "*"), "di.")
}

func typeName(v any) string { return fmt.Sprintf("%T", v) }

func TestAdapterErrorAndNilInterface(t *testing.T) {
	for _, off := range []string{"", "1"} {
		t.Run("off="+off, func(t *testing.T) {
			t.Setenv("GRAFT_NO_CODEGEN", off)
			c := New()
			must(t, c.Provide(newFailer))
			err := c.Build()
			if err == nil || !strings.Contains(err.Error(), "boom") || !strings.Contains(err.Error(), "constructing") {
				t.Fatalf("constructor errors keep their wording: %v", err)
			}
			c = New()
			must(t, c.Provide(newNilMaybe))
			must(t, c.Build())
			m, err := Get[maybe](c)
			if err != nil || m != nil {
				t.Fatalf("a nil interface result stays nil: %v %v", m, err)
			}
		})
	}
}

func TestStaleAdapterIsIgnored(t *testing.T) {
	// Same function pointer, different signature than the one registered.
	fn := func(int) *cfgT { return nil }
	RegisterCtor(fn, func([]any) (any, error) { return &cfgT{99}, nil })
	c := New()
	must(t, c.Provide(func(int) *cfgT { return &cfgT{1} }))
	if c.TypedProviders() != 0 {
		t.Fatal("closures never match a registered adapter")
	}
}

type other struct{}

func (*other) Hi() string { return "other" }

// OverrideValue replaces a provider with a ready value, keeps serving the
// interfaces the replaced provider served, and refuses nil and a value that
// does not implement the interface it is bound to.
func TestOverrideValue(t *testing.T) {
	c := New()
	must(t, c.Provide(func() *impl { return &impl{} }, As[iface]()))
	must(t, c.OverrideValue(&impl{}))
	must(t, c.Build())
	if v, err := Get[iface](c); err != nil || v.Hi() != "hi" {
		t.Fatalf("the interface still resolves after the override: %v %v", v, err)
	}
	if err := c.OverrideValue(nil); err == nil {
		t.Fatal("nil accepted")
	}
	c2 := New()
	if err := c2.OverrideValue(&db{}, As[iface]()); err == nil || !strings.Contains(err.Error(), "does not implement") {
		t.Fatalf("a value that does not implement the interface: %v", err)
	}
	// A named override replaces the provider of that name only.
	c3 := New()
	must(t, c3.Provide(func() *other { return &other{} }, Name("primary")))
	must(t, c3.OverrideValue(&other{}, Name("primary")))
	must(t, c3.Build())
}

// Unlisted values are injectable but not among the instances lifecycle,
// health and metrics walk.
func TestUnlistedStaysOutOfInstances(t *testing.T) {
	c := New()
	must(t, c.Supply(&db{}, Unlisted()))
	must(t, c.Provide(func(d *db) *repo { return &repo{d} }))
	must(t, c.Build())
	if r, err := Get[*repo](c); err != nil || r.db == nil {
		t.Fatalf("an unlisted value is still injected: %v", err)
	}
	for _, i := range c.Instances() {
		if _, ok := i.(*db); ok {
			t.Fatal("an unlisted value is listed")
		}
	}
}
