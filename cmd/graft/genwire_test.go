package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// wirePackages parses every package under dir and returns the wiring errors,
// warnings and the generated file of the package in sub.
func wirePackages(t *testing.T, dir string, subs ...string) (errs, warns []string, gen map[string]string) {
	t.Helper()
	var pkgs []*genPkg
	subOf := map[*genPkg]string{}
	g := &wireGraph{pkgs: map[string]*genPkg{}}
	for _, sub := range subs {
		d := filepath.Join(dir, sub)
		ip, err := importPathFor(d)
		if err != nil {
			t.Fatal(err)
		}
		p, err := parsePackage(d, ip)
		if err != nil {
			t.Fatal(err)
		}
		if p != nil {
			pkgs = append(pkgs, p)
			subOf[p] = sub
			g.pkgs[p.importPath] = p
		}
	}
	errs, warns = g.check(pkgs)
	gen = map[string]string{}
	for _, p := range pkgs {
		res, err := generateFrom(p, g)
		if err != nil {
			t.Fatal(err)
		}
		gen[subOf[p]] = string(res.content)
	}
	return errs, warns, gen
}

const wireHeader = `package app

import (
	"log/slog"

	"github.com/Octophyn/graft"
)

var _ *slog.Logger
`

func TestTypedAdaptersAreEmittedForNamedConstructors(t *testing.T) {
	dir := writeModule(t, map[string]string{"app.go": wireHeader + `
type Repo struct{}
type Svc struct{}
type Clock interface{ Now() int }
type realClock struct{}

func (realClock) Now() int { return 1 }

func NewRepo(log *slog.Logger) *Repo                { return &Repo{} }
func NewSvc(r *Repo, c Clock, l *slog.Logger) (*Svc, error) { return &Svc{}, nil }
func newClock() realClock                           { return realClock{} }
func NewVariadic(parts ...string) *Repo             { return &Repo{} }
func NewGeneric[T any]() *Repo                      { return &Repo{} }

func Module() graft.Module {
	return graft.NewModule("app",
		graft.Provide(NewRepo, NewSvc, NewVariadic, NewGeneric[int]),
		graft.ProvideAs[Clock](newClock),
		graft.Provide(func(r *Repo) *Svc { return &Svc{} }),
	)
}
`})
	errs, _, gen := wirePackages(t, dir, ".")
	if len(errs) > 0 {
		t.Fatal(errs)
	}
	out := gen["."]
	for _, want := range []string{
		"di.RegisterCtor(NewRepo, func(a []any) (any, error) {",
		"p0, _ := a[0].(*slog.Logger)",
		"p1, _ := a[1].(Clock)",
		"return NewSvc(p0, p1, p2)\n",
		"return NewRepo(p0), nil",
		"di.RegisterCtor(newClock,",
		`"log/slog"`,
		`"github.com/Octophyn/graft/di"`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("generated file lacks %q:\n%s", want, out)
		}
	}
	for _, not := range []string{"NewVariadic", "NewGeneric", "func literal", "web."} {
		if strings.Contains(out, not) {
			t.Errorf("must not be generated (%s):\n%s", not, out)
		}
	}
}

func TestGeneratedWiringIsDeterministic(t *testing.T) {
	src := wireHeader + `
type A struct{}
type B struct{}
func NewA() *A { return &A{} }
func NewB(a *A) *B { return &B{} }
func Module() graft.Module { return graft.NewModule("m", graft.Provide(NewB, NewA)) }
`
	dir := writeModule(t, map[string]string{"app.go": src})
	_, _, a := wirePackages(t, dir, ".")
	_, _, b := wirePackages(t, dir, ".")
	if a["."] != b["."] || !strings.Contains(a["."], "NewA") {
		t.Fatal("generation must be stable between runs")
	}
}

func TestWiringCheckReportsMissingProviders(t *testing.T) {
	dir := writeModule(t, map[string]string{"app.go": wireHeader + `
type Repo struct{}
type Svc struct{}
type Handler struct{}

func NewSvc(r *Repo, l *slog.Logger) *Svc { return &Svc{} }
func NewHandler(s *Svc) *Handler          { return &Handler{} }

func Module() graft.Module {
	return graft.NewModule("m",
		graft.Provide(NewSvc, NewHandler),
		graft.Invoke(func(h *Handler, r *Repo) {}),
	)
}
`})
	errs, _, _ := wirePackages(t, dir, ".")
	if len(errs) != 2 {
		t.Fatalf("want two errors (constructor and invoke), got %v", errs)
	}
	joined := strings.Join(errs, "\n")
	for _, want := range []string{"app.go:", "constructor NewSvc needs *app.Repo, which no module provides", "invoked function func literal needs *app.Repo"} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing %q in:\n%s", want, joined)
		}
	}
	if strings.Contains(joined, "slog") {
		t.Error("framework and library types are not checked: only the startup validation knows them")
	}
}

func TestWiringCheckAcceptsEveryWayOfProviding(t *testing.T) {
	dir := writeModule(t, map[string]string{"app.go": wireHeader + `
type Cfg struct{}
type Store interface{ Get() }
type memStore struct{}
func (*memStore) Get() {}
type Repo struct{}
type Svc struct{}
type Legacy struct{}

func newMem() *memStore                     { return &memStore{} }
func NewRepo(s Store, c Cfg) *Repo          { return &Repo{} }
func NewSvc(r *Repo, l *Legacy) *Svc        { return &Svc{} }

func Module() graft.Module {
	return graft.NewModule("m",
		graft.ProvideConfig[Cfg]("cfg"),
		graft.ProvideAs[Store](newMem),
		graft.Supply(&Legacy{}),
		graft.Provide(NewRepo, NewSvc),
	)
}
`})
	if errs, _, _ := wirePackages(t, dir, "."); len(errs) > 0 {
		t.Fatalf("ProvideConfig, ProvideAs and Supply all count as providers: %v", errs)
	}
}

func TestWiringCheckFindsCycles(t *testing.T) {
	dir := writeModule(t, map[string]string{"app.go": wireHeader + `
type A struct{}
type B struct{}
type C struct{}
func NewA(b *B) *A { return &A{} }
func NewB(c *C) *B { return &B{} }
func NewC(a *A) *C { return &C{} }
func Module() graft.Module { return graft.NewModule("m", graft.Provide(NewA, NewB, NewC)) }
`})
	errs, _, _ := wirePackages(t, dir, ".")
	if len(errs) != 1 || !strings.Contains(errs[0], "dependency cycle: ") || !strings.Contains(errs[0], "*app.A") || !strings.Contains(errs[0], "*app.B") || !strings.Contains(errs[0], "*app.C") {
		t.Fatalf("one cycle error naming all three types: %v", errs)
	}
}

func TestWiringCheckWarnsOnDuplicatesButAllowsAlternatives(t *testing.T) {
	dir := writeModule(t, map[string]string{"app.go": wireHeader + `
type Store interface{ Get() }
type mem struct{}
type sql struct{}
func (*mem) Get() {}
func (*sql) Get() {}
func newMem() *mem { return &mem{} }
func newSQL() *sql { return &sql{} }
func Module(dev bool) graft.Module {
	if dev {
		return graft.NewModule("dev", graft.ProvideAs[Store](newMem))
	}
	return graft.NewModule("prod", graft.ProvideAs[Store](newSQL))
}
`})
	errs, warns, _ := wirePackages(t, dir, ".")
	if len(errs) > 0 {
		t.Fatalf("alternative providers are not an error: %v", errs)
	}
	if len(warns) != 1 || !strings.Contains(warns[0], "app.Store is provided 2 times") {
		t.Fatalf("a warning names the duplicate: %v", warns)
	}
}

func TestWiringCheckIsLenientWhenItCannotSeeAProvider(t *testing.T) {
	dir := writeModule(t, map[string]string{"app.go": wireHeader + `
type Repo struct{}
type Svc struct{}
func NewSvc(r *Repo) *Svc { return &Svc{} }
func build() any { return nil }
func Module() graft.Module {
	return graft.NewModule("m", graft.Provide(NewSvc), graft.Supply(build()))
}
`})
	if errs, _, _ := wirePackages(t, dir, "."); len(errs) > 0 {
		t.Fatalf("a Supply of unknown type might provide anything, so nothing is reported: %v", errs)
	}
}

func TestWiringCheckSpansPackages(t *testing.T) {
	files := map[string]string{
		"store/store.go": `package store

type Store struct{}
type Cache struct{}

func New() *Store { return &Store{} }
func NewCache(s *Store) *Cache { return &Cache{} }
`,
		"app.go": `package app

import (
	"example.com/app/store"
	"github.com/Octophyn/graft"
)

type Handler struct{}

func NewHandler(s *store.Store, c *store.Cache) *Handler { return &Handler{} }

func Module() graft.Module {
	return graft.NewModule("m", graft.Provide(store.New, NewHandler))
}
`}
	dir := writeModule(t, files)
	errs, _, gen := wirePackages(t, dir, ".", "store")
	if len(errs) != 1 || !strings.Contains(errs[0], "NewHandler needs *store.Cache") {
		t.Fatalf("the provider of *store.Cache is missing, *store.Store is found across packages: %v", errs)
	}
	if !strings.Contains(gen["."], `example.com/app/store`) || !strings.Contains(gen["."], "a[0].(*store.Store)") {
		t.Errorf("adapters name types of other packages through their imports:\n%s", gen["."])
	}
	// Registering the missing provider fixes it.
	files["app.go"] = strings.Replace(files["app.go"], "store.New, NewHandler", "store.New, store.NewCache, NewHandler", 1)
	dir = writeModule(t, files)
	if errs, _, _ := wirePackages(t, dir, ".", "store"); len(errs) > 0 {
		t.Fatal(errs)
	}
}

func TestGenerateCommandFailsOnWiringErrorsAndCanSkipTheCheck(t *testing.T) {
	dir := writeModule(t, map[string]string{"app.go": wireHeader + `
type Repo struct{}
type Svc struct{}
func NewSvc(r *Repo) *Svc { return &Svc{} }
func Module() graft.Module { return graft.NewModule("m", graft.Provide(NewSvc)) }
`})
	err := cmdGenerate([]string{dir})
	if err == nil || !strings.Contains(err.Error(), "wiring errors") || !strings.Contains(err.Error(), "*app.Repo") {
		t.Fatalf("graft generate must fail with the wiring error: %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(dir, genFileName)); statErr == nil {
		t.Fatal("nothing is written when the wiring is wrong")
	}
	if err := cmdGenerate([]string{"--no-wire-check", dir}); err != nil {
		t.Fatal(err)
	}
	if _, statErr := os.Stat(filepath.Join(dir, genFileName)); statErr != nil {
		t.Fatal("--no-wire-check still generates")
	}
	if err := cmdGenerate([]string{"--check", "--no-wire-check", dir}); err != nil {
		t.Fatalf("a fresh file passes --check: %v", err)
	}
}

func TestWiringCheckUnderstandsInjectionWrappers(t *testing.T) {
	dir := writeModule(t, map[string]string{"app.go": `package app

import (
	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/di"
)

type Repo struct{}
type Plugin interface{ ID() string }
type Cache struct{}
type Svc struct{}
type Missing struct{}

func NewSvc(r *Repo, opt di.Optional[*Cache], ps di.All[Plugin], n di.Named[*Repo], l di.Lazy[*Cache]) *Svc {
	return &Svc{}
}
func NewNeedy(m *Missing) *Svc { return &Svc{} }

func Module() graft.Module {
	return graft.NewModule("app",
		graft.Provide(func() *Repo { return &Repo{} }, NewSvc),
		graft.Invoke(func(s *Svc, opt di.Optional[*Missing]) {}),
	)
}
`})
	errs, _, gen := wirePackages(t, dir, ".")
	if len(errs) != 0 {
		t.Fatalf("wrapper parameters never need a provider of exactly one: %v", errs)
	}
	for _, want := range []string{"di.RegisterCtor(NewSvc,", "a[1].(di.Optional[*Cache])", "a[2].(di.All[Plugin])", "a[3].(di.Named[*Repo])", "a[4].(di.Lazy[*Cache])"} {
		if !strings.Contains(gen["."], want) {
			t.Errorf("generated file lacks %q:\n%s", want, gen["."])
		}
	}
	// a plain missing dependency is still reported next to wrappers: the check was not made lenient
	dir = writeModule(t, map[string]string{"app.go": `package app

import (
	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/di"
)

type Repo struct{}
type Svc struct{}

func NewSvc(r *Repo, opt di.Optional[*Repo]) *Svc { return &Svc{} }

func Module() graft.Module { return graft.NewModule("app", graft.Provide(NewSvc)) }
`})
	errs, _, _ = wirePackages(t, dir, ".")
	if len(errs) != 1 || !strings.Contains(errs[0], "NewSvc needs *app.Repo") {
		t.Fatalf("%v", errs)
	}
}

// A transient provider (graft.ProvideTransient) satisfies dependencies like
// graft.Provide and gets a typed adapter; a di.Factory parameter is a wrapper.
func TestWiringCheckUnderstandsTransientAndFactory(t *testing.T) {
	dir := writeModule(t, map[string]string{"app.go": `package app

import (
	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/di"
)

type UnitOfWork struct{}
type Handlers struct{}
type Report struct{}

func NewUnitOfWork() *UnitOfWork                         { return &UnitOfWork{} }
func NewHandlers(f di.Factory[*UnitOfWork]) *Handlers    { return &Handlers{} }
func NewReport(u *UnitOfWork) *Report                    { return &Report{} }

func Module() graft.Module {
	return graft.NewModule("app",
		graft.ProvideTransient(NewUnitOfWork),
		graft.Provide(NewHandlers, NewReport),
	)
}
`})
	errs, _, gen := wirePackages(t, dir, ".")
	if len(errs) != 0 {
		t.Fatalf("%v", errs)
	}
	for _, want := range []string{"di.RegisterCtor(NewUnitOfWork,", "a[0].(di.Factory[*UnitOfWork])"} {
		if !strings.Contains(gen["."], want) {
			t.Errorf("generated file lacks %q:\n%s", want, gen["."])
		}
	}
}

// Named-query types get generated row codecs: columns as db maps them
// (snake_case, db tags, db:"-" and unexported fields left out), list fields
// for IN, and a build guard; a type db would refuse stays reflective.
func TestRowCodecsForNamedQueries(t *testing.T) {
	dir := writeModule(t, map[string]string{"app.go": `package app

import "github.com/Octophyn/graft/db"

type IDs []int64

type Base struct{ Version int }

type Find struct {
	Base
	CustomerID int64
	IDs        IDs ` + "`db:\"ids\"`" + `
	Tags       []string
	Raw        []byte
	Secret     string ` + "`db:\"-\"`" + `
	hidden     int
}

type Clash struct {
	UserID int64
	UserId int64
}

var (
	FindQ  = db.Many[Find, Find]("Find")
	ClashQ = db.Exec[Clash]("Clash")
)
`})
	_, _, gen := wirePackages(t, dir, ".")
	code := gen["."]
	p, err := parsePackage(dir, "example.com/app")
	if err != nil {
		t.Fatal(err)
	}
	res, err := generateFrom(p, &wireGraph{pkgs: map[string]*genPkg{p.importPath: p}})
	if err != nil {
		t.Fatal(err)
	}
	warnings := res.warnings
	for _, want := range []string{
		"const _ = db.GeneratedCodeV1",
		`"github.com/Octophyn/graft/db"`,
		"func graftRowFieldFind(v *Find, name string) any",
		`case "base":` + "\n\t\treturn &v.Base",
		`case "customer_id":` + "\n\t\treturn &v.CustomerID",
		`case "ids":` + "\n\t\tout := make([]any, len(v.IDs))",
		`case "tags":` + "\n\t\tout := make([]any, len(v.Tags))",
		"db.RegisterRowCodec(db.RowCodec[Find]{Field: graftRowFieldFind, Value: graftRowValueFind, List: graftRowListFind})",
	} {
		if !strings.Contains(code, want) {
			t.Errorf("generated file lacks %q:\n%s", want, code)
		}
	}
	for _, not := range []string{`"secret"`, `"hidden"`, "len(v.Raw)", "RowCodec[Clash]"} {
		if strings.Contains(code, not) {
			t.Errorf("generated file should not have %q", not)
		}
	}
	if !strings.Contains(strings.Join(warnings, "\n"), "Clash stays on the reflective path for named queries") {
		t.Fatalf("warnings: %v", warnings)
	}
}
