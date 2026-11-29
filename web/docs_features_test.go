package web

import (
	"context"
	"crypto/pbkdf2"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/config"
)

type docsTestIn struct {
	ID   Path[int]
	Name Query[string]
}
type docsTestBody struct {
	Title string `json:"title"`
}
type docsTestPost struct{ Body Body[docsTestBody] }

func docsRouter(t *testing.T, site DocsConfig) (*Router, *Docs) {
	t.Helper()
	r := NewRouter()
	Get(r, "/items/{id}", Endpoint[docsTestIn, docsTestBody]{Name: "items.get", Summary: "Get an item", Tags: []string{"items"},
		Run: func(context.Context, docsTestIn) (docsTestBody, error) { return docsTestBody{}, nil }})
	Post(r, "/items", Endpoint[docsTestPost, docsTestBody]{Name: "items.create",
		Run: func(context.Context, docsTestPost) (docsTestBody, error) { return docsTestBody{}, nil }})
	cfg := Config{DocsSite: site}
	d := NewDocs(r, cfg, graft.Info{Name: "demo", Version: "1"}, nil)
	if err := d.mount(r, nil); err != nil {
		t.Fatal(err)
	}
	return r, d
}

func req(h http.Handler, method, path string, body url.Values, cookies []*http.Cookie, hdr map[string]string) *httptest.ResponseRecorder {
	var rd *strings.Reader
	if body != nil {
		rd = strings.NewReader(body.Encode())
	} else {
		rd = strings.NewReader("")
	}
	rq := httptest.NewRequest(method, path, rd)
	if body != nil {
		rq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	for _, c := range cookies {
		rq.AddCookie(c)
	}
	for k, v := range hdr {
		rq.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, rq)
	return w
}

func TestDocsOpenAPICollection(t *testing.T) {
	r, _ := docsRouter(t, DocsConfig{Enabled: true, Collection: true, Servers: []string{"https://api.example.com"}, Title: "Demo API"})
	w := req(r, "GET", DocsPath+"/openapi.json", nil, nil, nil)
	if w.Code != 200 {
		t.Fatalf("%d", w.Code)
	}
	var doc map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	if doc["openapi"] != OpenAPIVersion || doc["info"].(map[string]any)["title"] != "Demo API" {
		t.Fatalf("%v", doc["info"])
	}
	if doc["servers"].([]any)[0].(map[string]any)["url"] != "https://api.example.com" {
		t.Fatalf("servers: %v", doc["servers"])
	}
	paths := doc["paths"].(map[string]any)
	get := paths["/items/{id}"].(map[string]any)["get"].(map[string]any)
	if get["operationId"] != "items.get" || get["summary"] != "Get an item" {
		t.Fatalf("%v", get)
	}
	params := get["parameters"].([]any)
	if len(params) != 2 || params[0].(map[string]any)["in"] == nil {
		t.Fatalf("params: %v", params)
	}
	post := paths["/items"].(map[string]any)["post"].(map[string]any)
	if post["requestBody"] == nil {
		t.Fatal("request body missing")
	}
	if doc["components"].(map[string]any)["schemas"].(map[string]any)["docsTestBody"] == nil {
		t.Fatalf("schemas: %v", doc["components"])
	}
}

func TestDocsCollectionOffByConfig(t *testing.T) {
	r, _ := docsRouter(t, DocsConfig{Enabled: true})
	w := req(r, "GET", DocsPath+"/openapi.json", nil, nil, nil)
	if strings.Contains(w.Body.String(), `"openapi"`) {
		t.Fatal("collection must not be served when server.docs.collection is off")
	}
	var ui map[string]any
	ui = uiConfig(req(r, "GET", DocsPath+"/ui-config.json", nil, nil, nil))
	if ui["collection"] != false || ui["try_it"] != false || ui["secure"] != false {
		t.Fatalf("defaults must be off: %v", ui)
	}
}

func TestDocsTryItFlag(t *testing.T) {
	r, _ := docsRouter(t, DocsConfig{Enabled: true, TryIt: true})
	var ui map[string]any
	ui = uiConfig(req(r, "GET", DocsPath+"/ui-config.json", nil, nil, nil))
	if ui["try_it"] != true {
		t.Fatalf("%v", ui)
	}
}

func TestDocsMetaFromCodeAndConfig(t *testing.T) {
	r := NewRouter()
	Get(r, "/a", Endpoint[Empty, Empty]{Name: "a", Summary: "code summary", Run: func(context.Context, Empty) (Empty, error) { return Empty{}, nil }})
	Get(r, "/b", Endpoint[Empty, Empty]{Name: "b", Run: func(context.Context, Empty) (Empty, error) { return Empty{}, nil }})
	c := config.FromMap(map[string]any{"server": map[string]any{"docs": map[string]any{
		"endpoints": []any{map[string]any{"name": "a", "summary": "config summary", "deprecated": true, "tags": []any{"x"}}, map[string]any{"name": "b", "hidden": true}},
		"tags":      []any{map[string]any{"name": "x", "description": "the x tag"}},
	}}})
	d := NewDocs(r, Config{DocsSite: DocsConfig{Title: "From config"}}, graft.Info{Name: "n"}, c)
	d.Meta(DocsMeta{Title: "From code", Description: "from code"})
	desc := d.Descriptor()
	if desc.App.Title != "From config" || desc.App.Description != "from code" {
		t.Fatalf("config must win over code: %+v", desc.App)
	}
	if len(desc.Endpoints) != 1 || desc.Endpoints[0].Summary != "config summary" || desc.Endpoints[0].Deprecated == nil || desc.Endpoints[0].Tags[0] != "x" {
		t.Fatalf("%+v", desc.Endpoints)
	}
	if len(desc.Tags) != 1 || desc.Tags[0].Description != "the x tag" {
		t.Fatalf("%+v", desc.Tags)
	}
}

func TestDocsRegeneratedAtStartReplacesPrebuilt(t *testing.T) {
	t.Cleanup(func() { RegisterPrebuiltDocs(nil) })
	RegisterPrebuiltDocs(map[string]string{"graft.api.json": `{"schema":"prebuilt-and-old"}`})
	r, d := docsRouter(t, DocsConfig{Enabled: true})
	if err := d.Start(context.Background()); err != nil { // what the application does at every start
		t.Fatal(err)
	}
	body := req(r, "GET", DocsPath+"/api.json", nil, nil, nil).Body.String()
	if strings.Contains(body, "prebuilt-and-old") || !strings.Contains(body, SchemaVersion) || !strings.Contains(body, "items.get") {
		t.Fatalf("start-up must generate the docs from the running application, not serve an old copy: %s", body)
	}
}

func TestDocsCollectionFileName(t *testing.T) {
	for name, c := range map[string]struct {
		app, cfg, want string
	}{
		"application name": {"orders", "", "orders.json"},
		"configured":       {"orders", "my collection", "my-collection.json"},
		"default":          {"", "", "apicollection.json"},
		"unsafe chars":     {"../etc/pass wd", "", "etc-pass-wd.json"},
		"suffix kept once": {"x", "y.json", "y.json"},
	} {
		d := &Docs{app: AppDoc{Name: c.app}, cfg: Config{DocsSite: DocsConfig{CollectionName: c.cfg}}}
		if got := d.collectionFile(); got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
	r, _ := docsRouter(t, DocsConfig{Enabled: true, Collection: true})
	w := req(r, "GET", DocsPath+"/openapi.json", nil, nil, nil)
	if cd := w.Header().Get("Content-Disposition"); cd != `attachment; filename="demo.json"` {
		t.Fatalf("the download is named after the application: %q", cd)
	}
}

func docsHash(t *testing.T, pw string) string {
	t.Helper()
	salt := []byte("0123456789abcdef")
	key, err := pbkdf2.Key(sha256.New, pw, salt, 100_000, 32)
	if err != nil {
		t.Fatal(err)
	}
	e := base64.RawStdEncoding
	return docsHashPrefix + "i=100000$" + e.EncodeToString(salt) + "$" + e.EncodeToString(key)
}

func TestDocsSecureLogin(t *testing.T) {
	r, _ := docsRouter(t, DocsConfig{Enabled: true, Collection: true, TryIt: true,
		Secure: DocsSecure{Enabled: true, SessionSecret: "test-secret", Accounts: []string{"dev:" + docsHash(t, "s3cret")}}})
	html := map[string]string{"Accept": "text/html"}

	// Nothing is readable without a session.
	if w := req(r, "GET", DocsPath+"/", nil, nil, html); w.Code != http.StatusSeeOther || w.Header().Get("Location") != DocsPath+"/login" {
		t.Fatalf("page: %d %v", w.Code, w.Header())
	}
	for _, p := range []string{"/api.json", "/openapi.json", "/ui-config.json", "/app.js"} {
		if w := req(r, "GET", DocsPath+p, nil, nil, nil); w.Code != 401 {
			t.Fatalf("%s must need login: %d", p, w.Code)
		}
	}

	login := func(user, pw string) *httptest.ResponseRecorder {
		page := req(r, "GET", DocsPath+"/login", nil, nil, nil)
		if page.Code != 200 || !strings.Contains(page.Body.String(), `type="password"`) {
			t.Fatalf("login page: %d", page.Code)
		}
		m := strings.Index(page.Body.String(), `name="csrf" value="`)
		tok := page.Body.String()[m+len(`name="csrf" value="`):]
		tok = tok[:strings.Index(tok, `"`)]
		return req(r, "POST", DocsPath+"/login", url.Values{"csrf": {tok}, "username": {user}, "password": {pw}}, page.Result().Cookies(), nil)
	}

	if w := login("dev", "wrong"); w.Code != 401 || len(w.Result().Cookies()) > 1 {
		t.Fatalf("bad password: %d", w.Code)
	}
	if w := login("nobody", "s3cret"); w.Code != 401 {
		t.Fatalf("unknown user: %d", w.Code)
	}
	// Forged form without the CSRF cookie/token pair is refused even with the right password.
	if w := req(r, "POST", DocsPath+"/login", url.Values{"csrf": {"x"}, "username": {"dev"}, "password": {"s3cret"}}, nil, nil); w.Code != 403 {
		t.Fatalf("csrf: %d", w.Code)
	}

	ok := login("dev", "s3cret")
	if ok.Code != http.StatusSeeOther {
		t.Fatalf("login: %d", ok.Code)
	}
	var sess *http.Cookie
	for _, c := range ok.Result().Cookies() {
		if c.Name == docsSessionCookie {
			sess = c
		}
	}
	if sess == nil || !sess.HttpOnly || sess.SameSite != http.SameSiteStrictMode {
		t.Fatalf("session cookie: %+v", sess)
	}
	if w := req(r, "GET", DocsPath+"/api.json", nil, []*http.Cookie{sess}, nil); w.Code != 200 {
		t.Fatalf("api.json with session: %d", w.Code)
	}
	if w := req(r, "GET", DocsPath+"/openapi.json", nil, []*http.Cookie{sess}, nil); w.Code != 200 {
		t.Fatalf("collection with session: %d", w.Code)
	}
	tampered := *sess
	tampered.Value = "x" + sess.Value
	if w := req(r, "GET", DocsPath+"/api.json", nil, []*http.Cookie{&tampered}, nil); w.Code != 401 {
		t.Fatalf("tampered session: %d", w.Code)
	}

	var ui map[string]any
	ui = uiConfig(req(r, "GET", DocsPath+"/ui-config.json", nil, []*http.Cookie{sess}, nil))
	csrf, _ := ui["csrf"].(string)
	if csrf == "" || ui["secure"] != true {
		t.Fatalf("%v", ui)
	}
	if w := req(r, "POST", DocsPath+"/logout", nil, []*http.Cookie{sess}, nil); w.Code != 403 {
		t.Fatalf("logout without csrf: %d", w.Code)
	}
	if w := req(r, "POST", DocsPath+"/logout", nil, []*http.Cookie{sess}, map[string]string{"X-CSRF-Token": csrf}); w.Code != 200 {
		t.Fatalf("logout: %d", w.Code)
	}
}

func TestDocsSecureLockout(t *testing.T) {
	r, _ := docsRouter(t, DocsConfig{Enabled: true, Secure: DocsSecure{Enabled: true, Accounts: []string{"dev:" + docsHash(t, "pw")}}})
	var last int
	for range docsMaxFails + 1 {
		page := req(r, "GET", DocsPath+"/login", nil, nil, nil)
		m := strings.Index(page.Body.String(), `name="csrf" value="`) + len(`name="csrf" value="`)
		tok := page.Body.String()[m:]
		tok = tok[:strings.Index(tok, `"`)]
		last = req(r, "POST", DocsPath+"/login", url.Values{"csrf": {tok}, "username": {"dev"}, "password": {"no"}}, page.Result().Cookies(), nil).Code
	}
	if last != http.StatusTooManyRequests {
		t.Fatalf("repeated failures must lock the address out: %d", last)
	}
}

func TestDocsSecureAccountValidation(t *testing.T) {
	for name, accts := range map[string][]string{
		"none":      nil,
		"plaintext": {"dev:hunter2"},
		"no colon":  {"dev"},
		"duplicate": {"a:" + docsHashPrefix + "x", "a:" + docsHashPrefix + "y"},
	} {
		if _, err := parseDocsAccounts(accts); err == nil {
			t.Errorf("%s must be rejected", name)
		}
	}
	r := NewRouter()
	d := NewDocs(r, Config{DocsSite: DocsConfig{Secure: DocsSecure{Enabled: true}}}, graft.Info{}, nil)
	if err := d.mount(r, nil); err == nil {
		t.Fatal("secure docs with no accounts must fail at startup")
	}
}

// The UI has no JS test harness; this guards the pieces whose absence broke it
// before: add() must take several children (it once dropped every table passed
// after a heading), and the copy actions must be present.
func TestDocsUIHasCopyActionsAndVariadicAdd(t *testing.T) {
	b, err := docsFS.ReadFile("docsui/app.js")
	if err != nil {
		t.Fatal(err)
	}
	js := string(b)
	for _, want := range []string{"function add(el) {", "arguments.length", "Copy cURL", "Copy schema", "Copy example", "function curlFor(", "function schemaText("} {
		if !strings.Contains(js, want) {
			t.Errorf("docs UI is missing %q", want)
		}
	}
}

// uiConfig decodes the data of the ui-config.json envelope.
func uiConfig(w *httptest.ResponseRecorder) map[string]any {
	var env Envelope[map[string]any]
	_ = json.Unmarshal(w.Body.Bytes(), &env)
	return env.Data
}
