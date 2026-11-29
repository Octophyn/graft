package web

import (
	"context"
	"encoding/json"
	"github.com/Octophyn/graft"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Octophyn/graft/config"
	"github.com/Octophyn/graft/errs"
)

var errTaken = errs.Conflict("EMAIL_TAKEN", "email already registered")

type Address struct {
	City string `json:"city"`
	Zip  string `json:"zip,omitempty"`
}

func (a *Address) Fields() []Decl {
	return []Decl{Field(&a.City).Required().Doc("City name"), Field(&a.Zip).MaxLen(10)}
}

type Account struct {
	ID      int       `json:"id"`
	Email   string    `json:"email"`
	Home    *Address  `json:"home"`
	Others  []Address `json:"others"`
	Created time.Time `json:"created"`
	Meta    map[string]Address
	secret  string
	Hidden  string `json:"-"`
}

func (a *Account) Fields() []Decl {
	return []Decl{
		Field(&a.ID).Example(42),
		Field(&a.Email).Doc("Unique, lowercase").Example("ada@example.com"),
	}
}

type Page[T any] struct {
	Items []T `json:"items"`
	Next  *string
}

type signupBody struct {
	Email string  `json:"email"`
	Role  string  `json:"role"`
	Home  Address `json:"home"`
}

func (s *signupBody) Fields() []Decl {
	return []Decl{Field(&s.Email).Required().Email(), Field(&s.Role).OneOf("admin", "user")}
}

type signup struct {
	Org  Header[string]
	Body Body[signupBody]
}

func (s *signup) Fields() []Decl {
	return []Decl{HeaderParam(&s.Org).Required().Doc("Tenant").Name("X-Org")}
}

type listReq struct{ Limit Query[int] }

func (r *listReq) Fields() []Decl { return []Decl{QueryParam(&r.Limit).Default(20).Range(1, 100)} }

type accID struct{ ID Path[int] }

func describeFixture() *Descriptor {
	r := NewRouter()
	Post(r, "/accounts", Endpoint[signup, Account]{
		Name: "accounts.create", Summary: "Create an account", Tags: []string{"accounts"}, Status: 201,
		Run:       func(context.Context, signup) (Account, error) { return Account{}, nil },
		Fails:     []*errs.Error{errTaken},
		Responses: []Response{Resp[Account](202, "pending review")},
		Auth:      Scopes("accounts:write"), Timeout: 2 * time.Second, Idempotent: true, Since: "1.2",
	})
	Get(r, "/accounts", Endpoint[listReq, Page[Account]]{
		Name: "accounts.list", Tags: []string{"accounts"},
		Run:        func(context.Context, listReq) (Page[Account], error) { return Page[Account]{}, nil },
		Deprecated: &Deprecation{Sunset: "2027-01-01", Replacement: "accounts.search"},
	})
	Delete(r, "/accounts/{id}", Endpoint[accID, Empty]{
		Name: "accounts.delete", Run: func(context.Context, accID) (Empty, error) { return Empty{}, nil },
	})
	return r.Describe(AppDoc{Name: "t", Version: "1"}, Config{MaxBodyBytes: 1024})
}

func ep(d *Descriptor, name string) EndpointDoc {
	for _, e := range d.Endpoints {
		if e.Name == name {
			return e
		}
	}
	return EndpointDoc{}
}

func TestDescriptorEndpoint(t *testing.T) {
	d := describeFixture()
	if d.Schema != "graft.api/v1" || len(d.Endpoints) != 3 {
		t.Fatalf("%s %d", d.Schema, len(d.Endpoints))
	}
	c := ep(d, "accounts.create")
	if c.Method != "POST" || c.Path != "/accounts" || c.Summary == "" || c.Since != "1.2" || c.Auth == nil ||
		c.Auth.Scopes[0] != "accounts:write" || c.Behaviour.Timeout != "2s" || !c.Behaviour.Idempotent {
		t.Fatalf("%+v", c)
	}
	if len(c.Params) != 1 || c.Params[0].Name != "X-Org" || c.Params[0].In != "header" || !c.Params[0].Required || c.Params[0].Doc != "Tenant" {
		t.Fatalf("%+v", c.Params)
	}
	if c.Body == nil || c.Body.Type != "signupBody" || len(c.Body.Fields) != 3 {
		t.Fatalf("%+v", c.Body)
	}
	var role, email FieldDoc
	for _, f := range c.Body.Fields {
		switch f.Name {
		case "role":
			role = f
		case "email":
			email = f
		}
	}
	if strings.Join(role.Enum, ",") != "admin,user" || !email.Required || strings.Join(email.Rules, ",") != "email" {
		t.Fatalf("role=%+v email=%+v", role, email)
	}
	if len(c.Responses) != 2 || c.Responses[0].Status != 201 || c.Responses[0].Type != "Account" ||
		c.Responses[1].Status != 202 || c.Responses[1].Type != "Account" {
		t.Fatalf("%+v", c.Responses)
	}
	want := "EMAIL_TAKEN FORBIDDEN INTERNAL INVALID_BODY INVALID_PARAMETER MALFORMED_JSON PAYLOAD_TOO_LARGE TIMEOUT UNAUTHENTICATED UNSUPPORTED_MEDIA_TYPE VALIDATION_FAILED"
	if strings.Join(c.Errors, " ") != want {
		t.Fatalf("errors:\n%s\nwant:\n%s", strings.Join(c.Errors, " "), want)
	}
}

func TestDescriptorParamsFromTypedDeclarations(t *testing.T) {
	d := describeFixture()
	list := ep(d, "accounts.list")
	if len(list.Params) != 1 {
		t.Fatalf("%+v", list.Params)
	}
	l := list.Params[0]
	if l.Name != "limit" || l.In != "query" || l.Type != "int" || l.Default != "20" || l.Required ||
		strings.Join(l.Rules, ",") != "min=1,max=100" {
		t.Fatalf("%+v", l)
	}
	del := ep(d, "accounts.delete")
	if del.Responses[0].Status != 200 || del.Responses[0].Type != "" || del.Params[0].In != "path" ||
		del.Params[0].Name != "id" || !del.Params[0].Required {
		t.Fatalf("%+v", del)
	}
	if len(del.Errors) != 2 { // INTERNAL + INVALID_PARAMETER (no rules -> no VALIDATION_FAILED)
		t.Fatalf("%v", del.Errors)
	}
}

func TestDescriptorTypes(t *testing.T) {
	d := describeFixture()
	acc := d.Types["Account"]
	if acc == nil {
		t.Fatalf("%v", d.Types)
	}
	got := map[string]FieldDoc{}
	for _, f := range acc.Fields {
		got[f.Name] = f
	}
	if _, leaked := got["secret"]; leaked {
		t.Error("unexported field leaked")
	}
	if _, leaked := got["Hidden"]; leaked {
		t.Error("json:- field leaked")
	}
	if got["home"].Type != "Address" || !got["home"].Nullable || got["others"].Type != "[]Address" ||
		got["created"].Type != "time" || got["Meta"].Type != "map[string]Address" ||
		got["email"].Doc != "Unique, lowercase" || got["email"].Example != "ada@example.com" || got["id"].Example != "42" {
		t.Fatalf("%+v", got)
	}
	if a := d.Types["Address"]; a == nil || !a.Fields[0].Required || a.Fields[0].Doc != "City name" ||
		strings.Join(a.Fields[1].Rules, ",") != "maxlen=10" {
		t.Fatalf("%+v", d.Types["Address"])
	}
	if ep(d, "accounts.list").Responses[0].Type != "Page<Account>" || d.Types["Page<Account>"] == nil {
		t.Fatalf("%+v", ep(d, "accounts.list").Responses)
	}
}

func TestDescriptorCatalogAndMisc(t *testing.T) {
	d := describeFixture()
	var taken, valid *ErrorDoc
	for i := range d.Errors {
		switch d.Errors[i].Code {
		case "EMAIL_TAKEN":
			taken = &d.Errors[i]
		case "VALIDATION_FAILED":
			valid = &d.Errors[i]
		}
	}
	if taken == nil || taken.Status != 409 || taken.Standard || len(taken.Endpoints) != 1 || taken.Endpoints[0] != "accounts.create" {
		t.Fatalf("%+v", taken)
	}
	if valid == nil || !valid.Standard || valid.Status != 422 {
		t.Fatalf("%+v", valid)
	}
	if dep := ep(d, "accounts.list").Deprecated; dep == nil || dep.Replacement != "accounts.search" {
		t.Fatalf("%+v", dep)
	}
	if _, err := json.Marshal(d); err != nil {
		t.Fatal(err)
	}
}

func TestRegisterDocsFillsMissingText(t *testing.T) {
	pkg := reflect.TypeFor[Account]().PkgPath()
	RegisterDocs(map[string]string{pkg + ".Account": "An account.", pkg + ".Account.Created": "Creation time."})
	d := describeFixture()
	var created FieldDoc
	for _, f := range d.Types["Account"].Fields {
		if f.Name == "created" {
			created = f
		}
	}
	if d.Types["Account"].Doc != "An account." || created.Doc != "Creation time." {
		t.Fatalf("%+v", d.Types["Account"])
	}
}

func TestDescriptorIsDeterministic(t *testing.T) {
	a, _ := json.Marshal(describeFixture())
	b, _ := json.Marshal(describeFixture())
	if string(a) != string(b) {
		t.Fatal("descriptor output must be stable for diffing")
	}
}

func TestDocsEndpoints(t *testing.T) {
	r := NewRouter()
	Get(r, "/ping", Endpoint[Empty, map[string]string]{Name: "ping",
		Run: func(context.Context, Empty) (map[string]string, error) { return nil, nil }})
	MountDocs(r, AppDoc{Name: "demo", Version: "9"}, Config{})
	w := do(r, "GET", DocsPath+"/api.json", "")
	var d Descriptor
	if err := json.Unmarshal(w.Body.Bytes(), &d); err != nil || w.Code != 200 {
		t.Fatalf("%d %v", w.Code, err)
	}
	if d.App.Name != "demo" || len(d.Endpoints) != 1 || d.Endpoints[0].Name != "ping" {
		t.Fatalf("docs routes must be excluded from the descriptor: %+v", d.Endpoints)
	}
	idx := do(r, "GET", DocsPath+"/", "")
	if idx.Code != 200 || !strings.Contains(idx.Body.String(), "Graft Docs") ||
		!strings.Contains(idx.Header().Get("Content-Security-Policy"), "default-src 'self'") {
		t.Fatalf("%d %v", idx.Code, idx.Header())
	}
	if js := do(r, "GET", DocsPath+"/app.js", ""); js.Code != 200 || js.Body.Len() < 1000 {
		t.Fatalf("%d", js.Code)
	}
	if rd := do(r, "GET", DocsPath, ""); rd.Code != http.StatusMovedPermanently {
		t.Fatalf("%d", rd.Code)
	}
}

func TestDocsMode(t *testing.T) {
	if docsEnabled(Config{}, "dev") || !docsEnabled(Config{DocsSite: DocsConfig{Enabled: true}}, "prod") {
		t.Fatal("server.docs.enabled alone decides")
	}
	// The removed scalar switch is refused, not silently ignored.
	c := config.FromMap(map[string]any{"server": map[string]any{"docs": "on"}})
	if _, err := config.Bind[Config](c, "server"); err == nil || !strings.Contains(err.Error(), "server.docs: is a section") {
		t.Fatalf("server.docs: on must be an error: %v", err)
	}
}

func TestStaticDocsHTMLIsSelfContained(t *testing.T) {
	raw := []byte(`{"schema":"graft.api/v1","note":"</script><b>x</b>"}`)
	html, err := StaticDocsHTML(raw)
	if err != nil {
		t.Fatal(err)
	}
	s := string(html)
	if !strings.Contains(s, "window.__GRAFT_API__ =") || !strings.Contains(s, "<style>") {
		t.Fatal("assets/descriptor not inlined")
	}
	if strings.Contains(s, `href="style.css"`) || strings.Contains(s, `src="app.js"`) {
		t.Fatal("external references remain: not self-contained")
	}
	if strings.Contains(s, `"note":"</script>`) {
		t.Fatal("descriptor text must not be able to close the script block")
	}
}

func TestDocsComponentArtifacts(t *testing.T) {
	r := NewRouter()
	Get(r, "/ping", Endpoint[Empty, Empty]{Name: "ping", Run: func(context.Context, Empty) (Empty, error) { return Empty{}, nil }})
	arts, err := NewDocs(r, Config{}, graft.Info{Name: "demo", Version: "1"}, nil).Artifacts()
	if err != nil {
		t.Fatal(err)
	}
	var d Descriptor
	if err := json.Unmarshal(arts["graft.api.json"], &d); err != nil || len(d.Endpoints) != 1 || d.App.Name != "demo" {
		t.Fatalf("%v %+v", err, d)
	}
	if !strings.Contains(string(arts["index.html"]), "Graft Docs") {
		t.Fatal("static site missing")
	}
}
