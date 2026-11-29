package codegentest

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/Octophyn/graft/web"
)

// These tests are the contract of `graft generate`: for every request the
// generated binders and validators must produce exactly the response the
// reflective path produces: same status, same JSON, same violations in the
// same order. The two routers below differ only in whether codecs are used.

func echo[T any](r *web.Router, method, path string) {
	e := web.Endpoint[T, T]{Run: func(_ context.Context, in T) (T, error) { return in, nil }, Status: 200}
	switch method {
	case "GET":
		web.Get(r, path, e)
	default:
		web.Post(r, path, e)
	}
}

func build(strictBodies bool) *web.Router {
	r := web.NewRouter()
	echo[ParamsReq](r, "GET", "/p/{id}")
	echo[CreateReq](r, "POST", "/c")
	echo[ListBodyReq](r, "POST", "/l")
	echo[NoRulesReq](r, "POST", "/n")
	echo[WeirdReq](r, "GET", "/weird")
	echo[ForeignReq](r, "POST", "/foreign")
	echo[TreeReq](r, "POST", "/tree")
	web.Post(r, "/form/{id}", web.Endpoint[FormReq, formSummary]{Status: 200, Run: summariseForm})
	web.Post(r, "/stream/{id}", web.Endpoint[StreamReq, []partSummary]{Status: 200, Run: summariseStream})
	if strictBodies {
		web.Post(r, "/strict", web.Endpoint[NoRulesReq, NoRulesReq]{StrictJSON: true, Status: 200,
			Run: func(_ context.Context, in NoRulesReq) (NoRulesReq, error) { return in, nil }})
	}
	return r
}

func routers(t *testing.T) (gen, refl *web.Router) {
	t.Helper()
	web.SetCodegen(true)
	gen = build(true)
	web.SetCodegen(false)
	refl = build(true)
	web.SetCodegen(true)
	t.Cleanup(func() { web.SetCodegen(true) })
	return gen, refl
}

type reqSpec struct {
	method, target, body string
	headers              map[string]string
}

func (s reqSpec) String() string {
	return fmt.Sprintf("%s %s %q %v", s.method, s.target, s.body, s.headers)
}

func serve(h http.Handler, s reqSpec) (int, string) {
	req := httptest.NewRequest(s.method, s.target, strings.NewReader(s.body))
	for k, v := range s.headers {
		if k == "Cookie" {
			req.Header.Add("Cookie", v)
		} else {
			req.Header.Set(k, v)
		}
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w.Code, w.Body.String()
}

func mustMatch(t *testing.T, gen, refl http.Handler, s reqSpec) {
	t.Helper()
	gc, gb := serve(gen, s)
	rc, rb := serve(refl, s)
	if gc != rc || gb != rb {
		t.Fatalf("generated and reflective paths disagree for %s\n  generated  %d %s\n  reflective %d %s", s, gc, gb, rc, rb)
	}
}

func TestWhichTypesAreGenerated(t *testing.T) {
	gen, refl := routers(t)
	want := map[string]bool{"/p/{id}": true, "/c": true, "/l": true, "/n": true, "/weird": false, "/foreign": false, "/tree": false, "/strict": true, "/form/{id}": true, "/stream/{id}": true}
	for _, rt := range gen.Routes() {
		if w, ok := want[rt.Pattern]; ok && rt.Generated != w {
			t.Errorf("%s: Generated=%v, want %v (types the generator cannot translate must stay reflective)", rt.Pattern, rt.Generated, w)
		}
	}
	for _, rt := range refl.Routes() {
		if rt.Generated {
			t.Errorf("%s: SetCodegen(false) must force the reflective path", rt.Pattern)
		}
	}
}

func TestParamsHandWritten(t *testing.T) {
	gen, refl := routers(t)
	h := map[string]string{"X-Trace-Id": "abc"}
	for _, s := range []reqSpec{
		{"GET", "/p/7", "", h},
		{"GET", "/p/7?limit=50&kind=b&labels=a,b&since=2026-01-02T03:04:05Z&timeout=1500ms&verbose=true&port=8080&ratio=0.5&small=100&level=low&named=x,y&ints=1,2&optional=a@b.co", "", h},
		{"GET", "/p/7?labels=a&labels=b&labels=c&labels=d", "", h}, // too many
		{"GET", "/p/abc", "", h},                                   // bad path int
		{"GET", "/p/0", "", h},                                     // Min(1)
		{"GET", "/p/7", "", nil},                                   // missing required header
		{"GET", "/p/7", "", map[string]string{"X-Trace-Id": "ab"}}, // MinLen(3)
		{"GET", "/p/7?limit=500&kind=z&timeout=2h&port=80&ratio=2&small=250&level=mid&named=&ints=1,2,3", "", h},
		{"GET", "/p/7?limit=x&timeout=forever&verbose=maybe&since=yesterday&ratio=NaNo&small=-1&ints=a", "", h},
		{"GET", "/p/7?limit=&kind=", "", h}, // empty query values count as unsent
		{"GET", "/p/7", "", map[string]string{"X-Trace-Id": "abc", "Cookie": "session=averyveryverylongsession"}},
		{"GET", "/p/7?optional=not-an-email", "", h},
		{"GET", "/p/7?page=12", "", h},
		{"GET", "/p/7?page=x", "", h},
		{"GET", "/p/9999999999999999999999", "", h},
		{"GET", "/weird?q=a", "", nil},
		{"GET", "/weird?q=abc", "", nil},
	} {
		mustMatch(t, gen, refl, s)
	}
}

func TestBodiesHandWritten(t *testing.T) {
	gen, refl := routers(t)
	json := map[string]string{"Content-Type": "application/json"}
	good := `{"customer":{"name":"Ada","email":"ada@example.com"},"items":[{"sku":"a","qty":2}],"home":{"city":"X"},"count":1,"extra":3,"when":"2026-01-01T00:00:00Z","meta":{"a":"b"}}`
	for _, s := range []reqSpec{
		{"POST", "/c", good, json},
		{"POST", "/c?org=acme", good, map[string]string{"Content-Type": "application/json", "X-Tenant": "t1"}},
		{"POST", "/c", ``, json},
		{"POST", "/c", `{}`, json},
		{"POST", "/c", `{"customer":`, json},
		{"POST", "/c", `{"count":"x"}`, json},
		{"POST", "/c", `{} {}`, json},
		{"POST", "/c", good, map[string]string{"Content-Type": "text/plain"}},
		{"POST", "/c", good, map[string]string{"Content-Type": "application/vnd.api+json"}},
		{"POST", "/c", good, nil},
		{"POST", "/c", `{"items":[],"website":"nope","ref":"x","nick":"ab","role":"root","count":0,"tags":["a","b","c"],"meta":{},"level":"mid","home":{"city":"","zip":"123456"},"customer":{"name":"A","email":"bad"}}`, json},
		{"POST", "/c", `{"items":[{"sku":"","qty":99},{"sku":"b","qty":0},{"sku":"c","qty":1},{"sku":"d","qty":1}],"item_ptrs":[null,{"sku":"","qty":0}]}`, json},
		{"POST", "/c", `{"website":"https://example.com","ref":"123e4567-e89b-12d3-a456-426614174000","role":"admin","level":"high"}`, json},
		{"POST", "/c", good, map[string]string{"Content-Type": "application/json", "X-Tenant": "waytoolongtenant"}},
		{"POST", "/l", `[{"sku":"a","qty":1},{"sku":"","qty":50}]`, json},
		{"POST", "/l", `[]`, json},
		{"POST", "/l", `{"not":"a list"}`, json},
		{"POST", "/n", `{"note":"hi","n":5}`, json},
		{"POST", "/n?q=1", `{"note":"hi"}`, json},
		{"POST", "/strict", `{"note":"hi","extra":1}`, json},
		{"POST", "/strict", `{"note":"hi"}`, json},
		{"POST", "/tree", `{"name":"root","child":{"name":""}}`, json},
		{"POST", "/foreign", `{"addr":"10.0.0.1"}`, json},
		{"POST", "/foreign", `{"addr":"not an ip"}`, json},
	} {
		mustMatch(t, gen, refl, s)
	}
}

// ---- randomised comparison

func pick[T any](r *rand.Rand, xs ...T) T { return xs[r.IntN(len(xs))] }

func randomQuery(r *rand.Rand) reqSpec {
	q := url.Values{}
	add := func(k string, vals ...string) {
		if r.IntN(3) > 0 { // present two thirds of the time
			for _, v := range vals {
				q.Add(k, v)
			}
		}
	}
	add("limit", pick(r, "1", "50", "100", "0", "101", "-3", "x", "", "9999999999999999999"))
	add("kind", pick(r, "a", "b", "c", "d", "", "A"))
	add("labels", pick(r, "a", "a,b", "a,b,c,d", " a , b ", "", ",", "a,,b"))
	if r.IntN(2) == 0 {
		add("labels", pick(r, "x", "y"))
	}
	add("since", pick(r, "2026-01-02T03:04:05Z", "2026-01-02", "now", "", "2026-13-40T00:00:00Z"))
	add("timeout", pick(r, "1s", "90s", "2h", "100ms", "x", "-5s", "1.5", ""))
	add("verbose", pick(r, "true", "false", "1", "0", "t", "yes", "TRUE", ""))
	add("page", pick(r, "1", "-1", "z", "0"))
	add("port", pick(r, "8080", "80", "70000", "x", "1024", "65535", "65536"))
	add("ratio", pick(r, "0", "1", "0.5", "1.5", "-0.1", "x", "1e-3", "NaN", "Inf"))
	add("small", pick(r, "0", "200", "201", "255", "256", "-1", "x"))
	add("level", pick(r, "low", "high", "mid", "", "LOW"))
	add("named", pick(r, "a", "a,b", "", "x,y,z"))
	add("ints", pick(r, "1", "1,2", "1,2,3", "a", "1,,2", ""))
	add("optional", pick(r, "a@b.co", "bad", "", "Name <a@b.co>"))
	h := map[string]string{}
	if r.IntN(5) > 0 {
		h["X-Trace-Id"] = pick(r, "abc", "ab", "abcdef", "", " ")
	}
	if r.IntN(3) == 0 {
		h["Cookie"] = "session=" + pick(r, "short", "averyveryverylongvalue", "")
	}
	id := pick(r, "1", "7", "0", "-1", "abc", "99999999999999999999", "%20")
	return reqSpec{"GET", "/p/" + id + "?" + q.Encode(), "", h}
}

func randomBody(r *rand.Rand) reqSpec {
	m := map[string]any{}
	maybe := func(k string, v any) {
		if r.IntN(3) > 0 {
			m[k] = v
		}
	}
	cust := func() any {
		c := map[string]any{}
		if r.IntN(4) > 0 {
			c["name"] = pick(r, "Ada", "A", "", "Grace Hopper", "日本")
		}
		if r.IntN(4) > 0 {
			c["email"] = pick(r, "a@b.co", "bad", "", "x@y")
		}
		return c
	}
	item := func() any {
		i := map[string]any{}
		if r.IntN(4) > 0 {
			i["sku"] = pick(r, "a", "", "sku-1")
		}
		if r.IntN(4) > 0 {
			i["qty"] = pick(r, 0, 1, 5, 10, 11, -1)
		}
		return i
	}
	maybe("customer", cust())
	items := make([]any, r.IntN(6))
	for i := range items {
		items[i] = item()
	}
	maybe("items", items)
	ptrs := make([]any, r.IntN(3))
	for i := range ptrs {
		ptrs[i] = pick[any](r, nil, item())
	}
	maybe("item_ptrs", ptrs)
	if r.IntN(3) > 0 {
		m["home"] = pick[any](r, nil, map[string]any{"city": pick(r, "X", ""), "zip": pick(r, "12345", "123456", "")})
	}
	maybe("website", pick(r, "https://x.io", "nope", "", "ftp://h/p", "//x"))
	maybe("ref", pick(r, "123e4567-e89b-12d3-a456-426614174000", "x", "", "123E4567-E89B-12D3-A456-426614174000"))
	maybe("nick", pick(r, "ab", "abc", "", "日本語"))
	maybe("role", pick(r, "admin", "user", "root", ""))
	maybe("count", pick(r, 0, 1, 5, -2))
	maybe("extra", pick[any](r, nil, 0, 5))
	maybe("active", pick(r, true, false))
	maybe("tags", pick[any](r, []string{}, []string{"a"}, []string{"a", "b", "c"}, nil))
	maybe("meta", pick[any](r, map[string]string{}, map[string]string{"a": "b"}, nil))
	maybe("when", pick[any](r, "2026-01-01T00:00:00Z", "0001-01-01T00:00:00Z", "nope", nil))
	maybe("level", pick(r, "low", "high", "mid", ""))
	if r.IntN(10) == 0 {
		m["count"] = pick[any](r, "x", true, []int{1})
	}
	body, _ := jsonMarshal(m)
	switch r.IntN(12) {
	case 0:
		body = body[:len(body)/2]
	case 1:
		body = ""
	case 2:
		body += " {}"
	}
	h := map[string]string{"Content-Type": pick(r, "application/json", "application/json", "application/json", "text/plain", "")}
	if r.IntN(4) == 0 {
		h["X-Tenant"] = pick(r, "t", "waytoolongtenantid", "")
	}
	target := "/c"
	if r.IntN(3) == 0 {
		target += "?org=" + pick(r, "acme", "", "a%20b")
	}
	return reqSpec{"POST", target, body, h}
}

func jsonMarshal(v any) (string, error) {
	b, err := json.Marshal(v)
	return string(b), err
}

func TestRandomisedParamsAgree(t *testing.T) {
	gen, refl := routers(t)
	for seed := uint64(1); seed <= 5; seed++ {
		r := rand.New(rand.NewPCG(seed, seed*7919))
		for range 1500 {
			mustMatch(t, gen, refl, randomQuery(r))
		}
	}
}

// Raw query strings with escapes, plus signs, semicolons, empty pairs and bad
// percent sequences: where scanning the query could diverge from net/url.
func TestRandomRawQueriesAgree(t *testing.T) {
	gen, refl := routers(t)
	pieces := []string{"limit", "kind", "labels", "optional", "named", "level", "=", "&", "&&", "1", "50", "a", "b", "a,b", "%2C", "%41", "%zz", "%", "%4",
		"+", "%20", ";", "limit=", "=x", "kind=b", "label%73=q", "labels=a%26b", "optional=a%40b.co", "日本", "%E6%97%A5", "?", "#", " "}
	r := rand.New(rand.NewPCG(9, 9))
	for range 6000 {
		var sb strings.Builder
		for range 1 + r.IntN(8) {
			sb.WriteString(pieces[r.IntN(len(pieces))])
		}
		// build the request by hand: httptest.NewRequest rejects some of these targets
		raw := sb.String()
		spec := reqSpec{"GET", "/p/7", "", map[string]string{"X-Trace-Id": "abc"}}
		for _, h := range []http.Handler{gen, refl} {
			_ = h
		}
		mustMatchRaw(t, gen, refl, spec, raw)
	}
}

func mustMatchRaw(t *testing.T, gen, refl http.Handler, s reqSpec, raw string) {
	t.Helper()
	run := func(h http.Handler) (int, string) {
		req := httptest.NewRequest(s.method, s.target, strings.NewReader(s.body))
		req.URL.RawQuery = raw
		for k, v := range s.headers {
			req.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w.Code, w.Body.String()
	}
	gc, gb := run(gen)
	rc, rb := run(refl)
	if gc != rc || gb != rb {
		t.Fatalf("paths disagree for raw query %q\n  generated  %d %s\n  reflective %d %s", raw, gc, gb, rc, rb)
	}
}

func TestRandomisedBodiesAgree(t *testing.T) {
	gen, refl := routers(t)
	for seed := uint64(1); seed <= 5; seed++ {
		r := rand.New(rand.NewPCG(seed+100, seed*104729))
		for range 2500 {
			mustMatch(t, gen, refl, randomBody(r))
		}
	}
}

// ---- forms and streamed bodies

// formSummary echoes a bound form, with what each upload carried (an Upload
// has no JSON form of its own).
type formSummary struct {
	ID    int
	Form  FormBody
	Doc   string
	Maybe string
	Pages []string
}

func describeUpload(u web.Upload) string {
	if !u.Present() {
		return "-"
	}
	rc, err := u.Open()
	if err != nil {
		return "error: " + err.Error()
	}
	defer rc.Close()
	b, _ := io.ReadAll(rc)
	ct, _ := u.DetectedContentType()
	return fmt.Sprintf("%s|%d|%s|%s|%s", u.Name(), u.Size(), u.ContentType(), ct, b)
}

func summariseForm(_ context.Context, in FormReq) (formSummary, error) {
	f := in.Form.Value
	out := formSummary{ID: in.ID.Value, Form: f, Doc: describeUpload(f.Doc), Maybe: "nil"}
	if f.Maybe != nil {
		out.Maybe = describeUpload(*f.Maybe)
	}
	for _, p := range f.Pages {
		out.Pages = append(out.Pages, describeUpload(p))
	}
	return out, nil
}

type partSummary struct {
	Name, File, Type, Detected, Content string
	IsFile                              bool
}

func summariseStream(_ context.Context, in StreamReq) ([]partSummary, error) {
	var out []partSummary
	for {
		p, err := in.Body.Next()
		if err == io.EOF {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		det, err := p.DetectedContentType()
		if err != nil {
			return nil, err
		}
		b, err := io.ReadAll(p)
		if err != nil {
			return nil, err
		}
		out = append(out, partSummary{p.FormName(), p.FileName(), p.ContentType(), det, string(b), p.IsFile()})
	}
}

type formPart struct{ name, file, ctype, body string }

// multipartSpec builds a multipart request by hand, so tests can also send
// broken ones.
func multipartSpec(target string, parts ...formPart) reqSpec {
	var b strings.Builder
	for _, p := range parts {
		b.WriteString("--BOUNDARY\r\nContent-Disposition: form-data; name=\"" + p.name + "\"")
		if p.file != "" {
			b.WriteString("; filename=\"" + p.file + "\"")
		}
		b.WriteString("\r\n")
		if p.ctype != "" {
			b.WriteString("Content-Type: " + p.ctype + "\r\n")
		}
		b.WriteString("\r\n" + p.body + "\r\n")
	}
	b.WriteString("--BOUNDARY--\r\n")
	return reqSpec{"POST", target, b.String(), map[string]string{"Content-Type": "multipart/form-data; boundary=BOUNDARY"}}
}

func TestFormsHandWritten(t *testing.T) {
	gen, refl := routers(t)
	doc := formPart{"doc", "../x/report.pdf", "application/pdf", "%PDF-1.4 body"}
	urlenc := map[string]string{"Content-Type": "application/x-www-form-urlencoded"}
	for _, s := range []reqSpec{
		multipartSpec("/form/7", formPart{name: "name", body: "Ada"}, doc),
		multipartSpec("/form/7", formPart{name: "name", body: "Ada"}, formPart{name: "count", body: "3"}, formPart{name: "ratio", body: "0.5"},
			formPart{name: "tags", body: "a,b"}, formPart{name: "ints", body: "1"}, formPart{name: "ints", body: "2"}, formPart{name: "wait", body: "2s"},
			formPart{name: "display_label", body: "L"}, formPart{name: "skipped", body: "S"}, formPart{name: "Label", body: "wrong name"},
			doc, formPart{"maybe", "m.txt", "text/plain", "maybe"}, formPart{"pages", "p1.png", "image/png", "\x89PNG\r\n\x1a\nzz"}, formPart{"pages", `C:\\d\\p2`, "", "two"}),
		multipartSpec("/form/7", formPart{name: "name", body: "Ada"}), // missing required file
		multipartSpec("/form/7", doc),                                 // missing required field
		multipartSpec("/form/7", formPart{name: "name", body: "toolongname"}, formPart{name: "count", body: "99"}, doc), // rules
		multipartSpec("/form/7", formPart{name: "name", body: "Ada"}, formPart{name: "count", body: "x"}, formPart{name: "ratio", body: "y"},
			formPart{name: "ints", body: "1,z"}, formPart{name: "wait", body: "forever"}, doc, doc), // type errors, two files for one
		multipartSpec("/form/7", formPart{name: "name", body: "Ada"}, formPart{name: "tags", body: "a,b,c"}, doc,
			formPart{"pages", "1", "", "1"}, formPart{"pages", "2", "", "2"}, formPart{"pages", "3", "", "3"}), // MaxLen on lists
		multipartSpec("/form/x", formPart{name: "name", body: "Ada"}, doc),   // bad path parameter
		multipartSpec("/form/x", formPart{name: "count", body: "nope"}, doc), // form errors come first
		multipartSpec("/form/7", formPart{name: "name", body: ""}, formPart{name: "count", body: ""}, doc),
		{"POST", "/form/7", "name=Ada&count=2&tags=a&tags=b", urlenc},
		{"POST", "/form/7", "name=Ada&count=%zz", urlenc},
		{"POST", "/form/7", "", urlenc},
		{"POST", "/form/7", `{"name":"Ada"}`, map[string]string{"Content-Type": "application/json"}},
		{"POST", "/form/7", "garbage", map[string]string{"Content-Type": "multipart/form-data; boundary=BOUNDARY"}},
		{"POST", "/form/7", "garbage", map[string]string{"Content-Type": "multipart/form-data"}},
		{"POST", "/form/7", "x", nil},
	} {
		mustMatch(t, gen, refl, s)
	}
}

func TestStreamsHandWritten(t *testing.T) {
	gen, refl := routers(t)
	for _, s := range []reqSpec{
		multipartSpec("/stream/7", formPart{name: "title", body: "hi"}, formPart{"file", "../../a.png", "image/png", "\x89PNG\r\n\x1a\nrest"},
			formPart{"other", `C:\\x\\b.txt`, "text/plain", "plain text"}),
		multipartSpec("/stream/7"),
		multipartSpec("/stream/x", formPart{name: "title", body: "hi"}), // path errors before the body is read
		{"POST", "/stream/7", "", nil},
		{"POST", "/stream/7", "--BOUNDARY\r\nContent-Disposition: form-data; name=\"a\"\r\n\r\ntruncated", map[string]string{"Content-Type": "multipart/form-data; boundary=BOUNDARY"}},
		{"POST", "/stream/7", "x", map[string]string{"Content-Type": "multipart/form-data"}},
		{"POST", "/stream/7", "a=b", map[string]string{"Content-Type": "application/x-www-form-urlencoded"}},
	} {
		mustMatch(t, gen, refl, s)
	}
}

func TestRandomisedFormsAgree(t *testing.T) {
	gen, refl := routers(t)
	names := []string{"name", "count", "ratio", "tags", "ints", "wait", "display_label", "skipped", "doc", "maybe", "pages", "Name", "other"}
	values := []string{"", "Ada", "toolong!", "0", "3", "11", "-1", "x", "1.5", "NaN", "a,b", "a,b,c", "1,2", "1, 2", "2s", "1h", "nope", " ", "日本"}
	r := rand.New(rand.NewPCG(3, 33))
	for range 3000 {
		var parts []formPart
		for range r.IntN(8) {
			p := formPart{name: names[r.IntN(len(names))], body: values[r.IntN(len(values))]}
			if r.IntN(3) == 0 {
				p.file = []string{"a.txt", "../b.pdf", "", "c"}[r.IntN(4)]
				p.ctype = []string{"", "text/plain", "image/png"}[r.IntN(3)]
			}
			parts = append(parts, p)
		}
		mustMatch(t, gen, refl, multipartSpec("/form/"+[]string{"1", "x"}[r.IntN(2)], parts...))
	}
}

// ---- speed: the point of generating
//
// The benchmarks return web.Empty, so they time routing + binding + validation
// and not the encoding of a large response.

func benchRouter(codegen bool) http.Handler {
	web.SetCodegen(codegen)
	defer web.SetCodegen(true)
	r := web.NewRouter()
	web.Get(r, "/p/{id}", web.Endpoint[ParamsReq, web.Empty]{Run: func(context.Context, ParamsReq) (web.Empty, error) { return web.Empty{}, nil }})
	web.Post(r, "/c", web.Endpoint[CreateReq, web.Empty]{Run: func(context.Context, CreateReq) (web.Empty, error) { return web.Empty{}, nil }})
	web.Get(r, "/n/{id}", web.Endpoint[SmallReq, web.Empty]{Run: func(context.Context, SmallReq) (web.Empty, error) { return web.Empty{}, nil }})
	return r
}

type nopWriter struct{ h http.Header }

func (w *nopWriter) Header() http.Header         { return w.h }
func (w *nopWriter) Write(b []byte) (int, error) { return len(b), nil }
func (w *nopWriter) WriteHeader(int)             {}

func bench(b *testing.B, h http.Handler, s reqSpec) {
	req := httptest.NewRequest(s.method, s.target, strings.NewReader(s.body))
	for k, v := range s.headers {
		req.Header.Set(k, v)
	}
	w := &nopWriter{h: http.Header{}}
	b.ReportAllocs()
	for b.Loop() {
		clear(w.h)
		h.ServeHTTP(w, req)
	}
}

var (
	paramsSpec = reqSpec{"GET", "/p/7?limit=10&kind=b&labels=a,b&timeout=2s&port=8080&ratio=0.5", "", map[string]string{"X-Trace-Id": "abc"}}
	smallSpec  = reqSpec{"GET", "/n/7?limit=10", "", nil}
	bodySpec   = reqSpec{"POST", "/c", `{"customer":{"name":"Ada","email":"ada@example.com"},"items":[{"sku":"a","qty":2}],"home":{"city":"X"},"count":1,"extra":3,"when":"2026-01-01T00:00:00Z","meta":{"a":"b"}}`,
		map[string]string{"Content-Type": "application/json"}}
)

func BenchmarkSmallGenerated(b *testing.B)   { bench(b, benchRouter(true), smallSpec) }
func BenchmarkSmallReflective(b *testing.B)  { bench(b, benchRouter(false), smallSpec) }
func BenchmarkParamsGenerated(b *testing.B)  { bench(b, benchRouter(true), paramsSpec) }
func BenchmarkParamsReflective(b *testing.B) { bench(b, benchRouter(false), paramsSpec) }
func BenchmarkBodyGenerated(b *testing.B)    { bench(b, benchRouter(true), bodySpec) }
func BenchmarkBodyReflective(b *testing.B)   { bench(b, benchRouter(false), bodySpec) }
