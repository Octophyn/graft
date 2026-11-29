package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

type fuzzNested struct {
	Street string `json:"street"`
	Zip    int    `json:"zip"`
}

func (n *fuzzNested) Fields() []Decl {
	return []Decl{Field(&n.Street).MinLen(1).MaxLen(20), Field(&n.Zip).Range(1, 99999)}
}

type fuzzBody struct {
	Name   string             `json:"name"`
	Age    int                `json:"age"`
	Email  string             `json:"email"`
	Tags   []string           `json:"tags"`
	Nested *fuzzNested        `json:"nested"`
	Scores map[string]float64 `json:"scores"`
}

func (b *fuzzBody) Fields() []Decl {
	return []Decl{
		Field(&b.Name).Required().MinLen(2).MaxLen(30),
		Field(&b.Age).Range(0, 150),
		Field(&b.Email).Email(),
		Field(&b.Tags).MaxLen(5),
	}
}

type fuzzReq struct {
	ID      Path[int]
	Limit   Query[int]
	Tags    Query[[]string]
	Active  Query[bool]
	Wait    Query[time.Duration]
	Since   Query[time.Time]
	Ratio   Query[float64]
	Mode    Query[string]
	Trace   Header[string]
	Session Cookie[string]
	Body    Body[fuzzBody]
}

func (r *fuzzReq) Fields() []Decl {
	return []Decl{
		PathParam(&r.ID).Min(1),
		QueryParam(&r.Limit).Default(10).Range(1, 100),
		QueryParam(&r.Tags).MaxLen(3),
		QueryParam(&r.Mode).OneOf("a", "b", "c"),
		HeaderParam(&r.Trace).Name("X-Trace").MaxLen(40),
	}
}

// FuzzBindingNeverAnswersWithAServerError throws arbitrary query strings, path
// segments, headers, cookies and bodies at an endpoint that binds every kind of
// parameter. Whatever arrives, the answer is either success or a client error with
// a well-formed problem body: never a panic and never a 5xx.
func FuzzBindingNeverAnswersWithAServerError(f *testing.F) {
	r := NewRouter()
	Post(r, "/items/{id}", Endpoint[fuzzReq, map[string]any]{Name: "fuzz", StrictJSON: true,
		Run: func(ctx context.Context, in fuzzReq) (map[string]any, error) {
			return map[string]any{"id": in.ID.Value, "name": in.Body.Value.Name}, nil
		}})
	for _, seed := range []struct{ id, query, header, cookie, body string }{
		{"7", "limit=5&tags=a,b&active=true&wait=2s&since=2030-01-01T00:00:00Z&ratio=0.5&mode=a", "abc", "s=1", `{"name":"ada","age":36,"email":"a@b.co","tags":["x"],"nested":{"street":"Main","zip":123}}`},
		{"0", "limit=1000&mode=z", "", "", `{"name":"x"}`},
		{"abc", "limit=%ZZ&tags=" + strings.Repeat("a,", 50), strings.Repeat("h", 100), "=;;", `{"name":"ada","age":"old"}`},
		{"-1", "a=1&a=2&&=&;", "x", "k=v; k=w", `[1,2,3]`},
		{"9999999999999999999999", "wait=99999h&since=not-a-date&ratio=NaN&active=maybe", "ok", "a", strings.Repeat("{", 5000)},
		{"1", "", "", "", `{"name":"ada","unknown":true}`},
		{"1", "limit=", "", "", ``},
	} {
		f.Add(seed.id, seed.query, seed.header, seed.cookie, seed.body)
	}
	f.Fuzz(func(t *testing.T, id, query, header, cookie, body string) {
		target := "/items/" + url.PathEscape(id)
		if query != "" {
			target += "?" + query
		}
		req, err := http.NewRequest("POST", "http://example.com"+target, strings.NewReader(body))
		if err != nil {
			t.Skip() // not a request a server could receive
		}
		req.Header.Set("Content-Type", "application/json")
		if header != "" && !strings.ContainsAny(header, "\r\n\x00") {
			req.Header.Set("X-Trace", header)
		}
		if cookie != "" && !strings.ContainsAny(cookie, "\r\n\x00") {
			req.Header.Set("Cookie", cookie)
		}
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		if rec.Code >= 500 {
			t.Fatalf("a request must never cause a server error: %d %s\nrequest: %s\nbody: %q", rec.Code, rec.Body.String(), target, body)
		}
		if rec.Code >= 400 {
			var p Envelope[any]
			if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil || p.Code == "" || p.Status != StatusFailure {
				t.Fatalf("a client error must be a well-formed failure envelope: %d %q (%v)", rec.Code, rec.Body.String(), err)
			}
		}
	})
}

// FuzzNextQuery checks the raw query scanner the generated code relies on: it
// always makes progress, so no input can make a request spin.
func FuzzNextQuery(f *testing.F) {
	for _, s := range []string{"", "a=1&b=2", "a&b=&=c", "%zz=1", "a=%", "a=1;b=2", "&&&", strings.Repeat("a=1&", 1000)} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		rest, steps := raw, 0
		for rest != "" {
			_, _, next, _ := NextQuery(rest)
			if len(next) >= len(rest) {
				t.Fatalf("NextQuery made no progress on %q (rest %q)", rest, next)
			}
			rest = next
			if steps++; steps > len(raw)+1 {
				t.Fatalf("more steps than input bytes for %q", raw)
			}
		}
	})
}

// TestAdversarialInputsAreNotSlow: megabyte-sized hostile inputs are answered in
// milliseconds. A quadratic path anywhere in parsing, binding or validation would
// show up here as a request that takes seconds.
func TestAdversarialInputsAreNotSlow(t *testing.T) {
	r := NewRouter()
	r.Use(BodyLimit(1 << 20))
	Post(r, "/items/{id}", Endpoint[fuzzReq, map[string]any]{Name: "slow", StrictJSON: true,
		Run: func(ctx context.Context, in fuzzReq) (map[string]any, error) { return map[string]any{}, nil }})
	big := func(n int, s string) string { return strings.Repeat(s, n) }
	cases := map[string]struct{ query, body string }{
		"1 MiB of commas as a list": {"tags=" + big(1<<20, ","), `{"name":"ada"}`},
		"250k query pairs":          {big(250000, "a=1&"), `{"name":"ada"}`},
		"1 MiB email":               {"", `{"name":"ada","email":"` + big(1<<20-60, "a") + `"}`},
		"deeply nested array":       {"", big(1<<19, "[")},
		"deeply nested object":      {"", big(1<<18, `{"a":`)},
		"100k tags":                 {"", `{"name":"ada","tags":[` + big(100000, `"x",`) + `"x"]}`},
		"100k map keys":             {"", `{"name":"ada","scores":{` + strings.TrimSuffix(big(60000, `"k1":1,`), ",") + `}}`},
		"1 MiB string":              {"", `{"name":"` + big(1<<20-30, "a") + `"}`},
		"many escapes":              {"", `{"name":"` + big(1<<17, `A\n`) + `"}`},
		"huge numbers":              {"limit=" + big(100000, "9"), `{"name":"ada","age":` + big(500000, "9") + `}`},
	}
	for name, c := range cases {
		target := "http://example.com/items/1"
		if c.query != "" {
			target += "?" + c.query
		}
		req, err := http.NewRequest("POST", target, strings.NewReader(c.body))
		if err != nil {
			t.Fatal(name, err)
		}
		req.Header.Set("Content-Type", "application/json")
		start := time.Now()
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		if d := time.Since(start); d > 2*time.Second { // generous for slow CI; observed: under 70ms
			t.Errorf("%s took %v (status %d)", name, d, rec.Code)
		}
		if rec.Code >= 500 {
			t.Errorf("%s: status %d", name, rec.Code)
		}
	}
}
