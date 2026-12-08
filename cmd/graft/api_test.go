package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const apiV1 = `package lib

import "context"

// Max is documented.
const Max = 10

const (
	ModeA Mode = iota
	ModeB
)

type Mode int

var ErrBad = errors.New("bad")
var Default Config

type Config struct {
	Name    string ` + "`json:\"name\"`" + `
	Timeout int
	hidden  int
	Base
	*Extra
}

type Base struct{}
type Extra struct{}

type Store interface {
	Get(ctx context.Context, id int) (string, error)
	Put(id int, v string) error
	internal()
}

type Alias = Config

type Handler func(ctx context.Context) error

func New[T any](opts ...Option) (*Thing[T], error) { return nil, nil }

type Thing[T any] struct{ V T }

func (t *Thing[T]) Do(x int) error { return nil }
func (t Thing[T]) Value() T        { return t.V }

type unexported struct{}

func (u unexported) Method() {}
func helper()                {}
func (t *Thing[T]) private() {}

type Option func(*Config)
`

func writeLib(t *testing.T, src string) string {
	t.Helper()
	dir := writeModule(t, map[string]string{
		"lib.go":               src,
		"main_ignored/main.go": "package main\nfunc Exported() {}\nfunc main() {}\n",
		"internal/secret/s.go": "package secret\nfunc Hidden() {}\n",
		"nested/go.mod":        "module example.com/nested\n",
		"nested/n.go":          "package nested\nfunc N() {}\n",
		"sub/sub.go":           "package sub\nfunc Sub() {}\n",
		"testdata/x/x.go":      "package x\nfunc X() {}\n",
		"lib_test.go":          "package lib\nfunc TestOnly() {}\n",
	})
	return dir
}

func TestSnapshotListsTheExportedSurfaceOnly(t *testing.T) {
	snap, err := apiSnapshot(writeLib(t, apiV1))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"pkg example.com/app\n",
		"pkg example.com/app/sub\n",
		"const Max = 10",
		"const ModeA Mode",
		"const ModeB Mode", // the implicit repetition keeps its type
		"var ErrBad",
		"var Default Config",
		"type Mode int",
		"type Config struct",
		"field Config.Name string `json:\"name\"`",
		"field Config.Timeout int",
		"embed Config Base",
		"embed Config *Extra",
		"type Store interface",
		"imethod Store.Get(ctx context.Context, id int) (string, error)",
		"imethod Store.Put(id int, v string) error",
		"iunexported Store",
		"type Alias = Config",
		"type Handler func(ctx context.Context) error",
		"func New[T any](opts ...Option) (*Thing[T], error)",
		"type Thing[T any] struct",
		"field Thing.V T",
		"method (*Thing[T]) Do(x int) error",
		"method (Thing[T]) Value() T",
		"func Sub()",
	} {
		if !strings.Contains(snap, want) {
			t.Errorf("snapshot lacks %q:\n%s", want, snap)
		}
	}
	for _, not := range []string{"hidden", "helper", "private", "type unexported", "Method()", "Exported", "Hidden", "TestOnly", "func N()", "func X()", "ignored"} {
		if strings.Contains(snap, not) {
			t.Errorf("snapshot must not contain %q:\n%s", not, snap)
		}
	}
	again, _ := apiSnapshot(writeLib(t, apiV1))
	if again != snap {
		t.Fatal("snapshots are deterministic")
	}
}

func apiDiffOf(t *testing.T, change func(string) string) apiDiff {
	t.Helper()
	old, err := apiSnapshot(writeLib(t, apiV1))
	if err != nil {
		t.Fatal(err)
	}
	cur, err := apiSnapshot(writeLib(t, change(apiV1)))
	if err != nil {
		t.Fatal(err)
	}
	return diffAPI(old, cur)
}

func replace(from, to string) func(string) string {
	return func(s string) string {
		if !strings.Contains(s, from) {
			panic("test setup: " + from)
		}
		return strings.Replace(s, from, to, 1)
	}
}

func TestAdditionsAreCompatible(t *testing.T) {
	d := apiDiffOf(t, func(s string) string {
		s = strings.Replace(s, "Timeout int\n", "Timeout int\n\tRetries int\n", 1) // a struct field
		return s + "\nfunc Extra2() {}\ntype NewType struct{}\nconst Min = 1\nfunc (t *Thing[T]) More() {}\nvar V2 int\n"
	})
	if len(d.breaking) != 0 {
		t.Fatalf("adding declarations breaks nobody: %v", d.breaking)
	}
	if len(d.compatible) != 6 {
		t.Fatalf("%v", d.compatible)
	}
	// unexported changes are invisible
	if d := apiDiffOf(t, replace("func helper()                {}", "func helper(x int)           {}")); len(d.breaking)+len(d.compatible) != 0 {
		t.Fatalf("%+v", d)
	}
}

func TestBreakingChangesAreDetected(t *testing.T) {
	cases := map[string]struct {
		change func(string) string
		want   string
	}{
		"a removed function":          {replace("func New[T any](opts ...Option) (*Thing[T], error) { return nil, nil }", ""), "removed: func New"},
		"a changed parameter":         {replace("Do(x int) error", "Do(x string) error"), "changed:"},
		"a new result":                {replace("Value() T ", "Value() (T, bool) "), "changed:"},
		"a receiver made a pointer":   {replace("func (t Thing[T]) Value() T        { return t.V }", "func (t *Thing[T]) Value() T { return t.V }"), "removed: method (Thing[T]) Value"},
		"a removed method":            {replace("func (t *Thing[T]) Do(x int) error { return nil }", ""), "removed: method (*Thing[T]) Do"},
		"a removed field":             {replace("Timeout int\n", ""), "removed: field Config.Timeout"},
		"a changed field type":        {replace("Timeout int\n", "Timeout string\n"), "changed:"},
		"a changed struct tag":        {replace("`json:\"name\"`", "`json:\"title\"`"), "changed:"},
		"a removed embedded type":     {replace("\t*Extra\n", ""), "removed: embed Config *Extra"},
		"a removed constant":          {replace("const Max = 10", ""), "removed: const Max"},
		"a changed constant":          {replace("const Max = 10", "const Max = 20"), "changed:"},
		"a retyped variable":          {replace("var Default Config", "var Default *Config"), "changed:"},
		"a removed type":              {replace("type Mode int", ""), "removed: type Mode"},
		"a type changing kind":        {replace("type Handler func(ctx context.Context) error", "type Handler interface{ Run() }"), "changed:"},
		"a changed type parameter":    {replace("type Thing[T any] struct", "type Thing[T comparable] struct"), "changed:"},
		"a method added to interface": {replace("Put(id int, v string) error\n", "Put(id int, v string) error\n\tDelete(id int) error\n"), "(breaks its implementers): imethod Store.Delete"},
		"an interface method removed": {replace("Put(id int, v string) error\n", ""), "removed: imethod Store.Put"},
		"an alias retargeted":         {replace("type Alias = Config", "type Alias = Base"), "changed:"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			d := apiDiffOf(t, tc.change)
			joined := strings.Join(d.breaking, "\n")
			if len(d.breaking) == 0 || !strings.Contains(joined, tc.want) {
				t.Fatalf("want a breaking change containing %q, got %v (compatible %v)", tc.want, d.breaking, d.compatible)
			}
		})
	}
}

func TestChangedSignaturesReadAsChangesNotRemovals(t *testing.T) {
	d := apiDiffOf(t, replace("Do(x int) error", "Do(x string) error"))
	if len(d.breaking) != 1 || !strings.Contains(d.breaking[0], "was: method (*Thing[T]) Do(x int) error") || !strings.Contains(d.breaking[0], "now: method (*Thing[T]) Do(x string) error") {
		t.Fatalf("%v", d.breaking)
	}
	if len(d.compatible) != 0 {
		t.Fatalf("a changed signature is not also an addition: %v", d.compatible)
	}
}

func TestAPICheckAgainstABaselineFile(t *testing.T) {
	dir := writeLib(t, apiV1)
	baseline := filepath.Join(t.TempDir(), "api", "lib.txt")
	if err := cmdAPI([]string{"snapshot", dir, "--out", baseline}); err != nil {
		t.Fatal(err)
	}
	if err := cmdAPI([]string{"check", dir, "--baseline", baseline}); err != nil {
		t.Fatalf("an unchanged module is compatible with its own baseline: %v", err)
	}
	// an addition passes, a removal fails with exit status 1
	if err := os.WriteFile(filepath.Join(dir, "more.go"), []byte("package lib\nfunc More() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := cmdAPI([]string{"check", dir, "--baseline", baseline}); err != nil {
		t.Fatalf("%v", err)
	}
	src, _ := os.ReadFile(filepath.Join(dir, "lib.go"))
	_ = os.WriteFile(filepath.Join(dir, "lib.go"), []byte(strings.Replace(string(src), "const Max = 10", "", 1)), 0o644)
	if err := cmdAPI([]string{"check", dir, "--baseline", baseline}); err != exitError(1) {
		t.Fatalf("a removed declaration must fail the check: %v", err)
	}
	if err := cmdAPI([]string{"check", dir}); err == nil {
		t.Fatal("--baseline is required")
	}
	if err := cmdAPI([]string{"nope"}); err == nil {
		t.Fatal("unknown subcommand")
	}
}

const apiMarked = `package lib

// Stable is part of the promise.
func Stable() {}

// Helper is exported only for generated code.
//
// Internal: used by code from graft generate; not part of the stable API.
func Helper() {}

// Route is not settled.
//
// Experimental: its fields may change.
type Route struct{ A int }

// Name is a method of an experimental type, so it is not promised either.
func (r Route) Name() string { return "" }

// Kept is a normal type.
type Kept struct{ A int }

// Make is a function with an experimental marker on one line only.
// Experimental: the options will grow.
func Make() {}

// Modes are documented as a group.
//
// Internal: for generated code.
const (
	ModeA = 1
	ModeB = 2
)

// Level is stable.
const Level = 3
`

func TestInternalAndExperimentalAreOutsideThePromise(t *testing.T) {
	snap, err := apiSnapshot(writeLib(t, apiMarked))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"func Stable()", "type Kept struct", "field Kept.A int", "const Level = 3"} {
		if !strings.Contains(snap, want) {
			t.Errorf("missing %q:\n%s", want, snap)
		}
	}
	for _, not := range []string{"Helper", "Route", "Name()", "Make", "ModeA", "ModeB"} {
		if strings.Contains(snap, not) {
			t.Errorf("%q is marked Internal or Experimental and must be left out:\n%s", not, snap)
		}
	}
	// so changing or removing them is not a breaking change
	old := snap
	withHelper, _ := apiSnapshot(writeLib(t, strings.Replace(apiMarked, "func Helper() {}", "func Helper(x int) {}", 1)))
	if d := diffAPI(old, withHelper); len(d.breaking) != 0 || len(d.compatible) != 0 {
		t.Fatalf("%+v", d)
	}
}

func TestLintFindsUndocumentedExports(t *testing.T) {
	src := `package lib

func NoDoc() {}

// Documented has one.
func Documented() {}

type Bare struct{}

// Fine is documented.
type Fine struct{}

func (f Fine) Method() {}

func (f Fine) Error() string { return "" } // an interface method needs no comment of its own

// Internal helper.
//
// Internal: for generated code.
func Hidden() {}

const Loose = 1

// Grouped constants share a comment.
const (
	GroupA = 1
	GroupB = 2
)

var Naked int

var (
	// Described has its own.
	Described int
	Other     int
)

func private() {}
`
	missing, err := apiLint(writeLib(t, src))
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(missing, "\n")
	for _, want := range []string{"function NoDoc", "type Bare", "method Fine.Method", "const Loose", "var Naked", "var Other"} {
		if !strings.Contains(joined, want) {
			t.Errorf("should report %q:\n%s", want, joined)
		}
	}
	for _, not := range []string{"Documented", "Fine.Error", "Hidden", "GroupA", "GroupB", "Described", "private", "type Fine"} {
		if strings.Contains(joined, not) {
			t.Errorf("must not report %q:\n%s", not, joined)
		}
	}
	n := 0
	for _, m := range missing {
		if strings.HasPrefix(m, "lib.go:") { // sub/sub.go belongs to the shared fixture
			n++
		}
	}
	if n != 6 {
		t.Fatalf("%d: %v", n, missing)
	}
	clean := writeModule(t, map[string]string{"lib.go": "package lib\n// F is fine.\nfunc F() {}\n"})
	if err := cmdAPI([]string{"lint", clean}); err != nil {
		t.Fatal(err)
	}
	dirty := writeModule(t, map[string]string{"lib.go": "package lib\nfunc F() {}\n"})
	if err := cmdAPI([]string{"lint", dirty}); err != exitError(1) {
		t.Fatalf("%v", err)
	}
}

func TestAPackageMarkedExperimentalIsLeftOut(t *testing.T) {
	dir := writeModule(t, map[string]string{
		"lib.go":     "// Package lib is stable.\npackage lib\n\n// F is fine.\nfunc F() {}\n",
		"wip/wip.go": "// Package wip is new.\n//\n// Experimental: the API will change.\npackage wip\n\nfunc Undocumented() {}\n",
	})
	snap, err := apiSnapshot(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(snap, "func F()") || strings.Contains(snap, "wip") || strings.Contains(snap, "Undocumented") {
		t.Fatalf("%s", snap)
	}
	if missing, _ := apiLint(dir); len(missing) != 0 {
		t.Fatalf("an experimental package is not held to the documentation rule yet: %v", missing)
	}
}

// A field marked Experimental on its own is left out of the snapshot (and
// listed in the unpromised table), while the rest of its type stays promised.
func TestAFieldMarkedExperimentalIsOutsideThePromise(t *testing.T) {
	src := `package lib

// Endpoint is promised.
type Endpoint struct {
	// Name is promised.
	Name string
	// Cache is new.
	//
	// Experimental: may change.
	Cache *int
}
`
	dir := writeLib(t, src)
	snap, err := apiSnapshot(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(snap, "field Endpoint.Name string") || strings.Contains(snap, "Endpoint.Cache") {
		t.Fatalf("%s", snap)
	}
	us, err := scanUnpromised(dir)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, u := range us {
		found = found || (u.Name == "Endpoint.Cache" && u.Kind == kindExperimental)
	}
	if !found {
		t.Fatalf("the field is listed as unpromised: %+v", us)
	}
}
