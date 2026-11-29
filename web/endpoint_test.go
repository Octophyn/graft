package web

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Octophyn/graft/errs"
)

// ---- parameters: every wrapper kind, with typed declarations

type getReq struct {
	ID      Path[int]
	Limit   Query[int]
	Expand  Query[[]string]
	Since   Query[*time.Time]
	Wait    Query[time.Duration]
	Kind    Query[string]
	TraceID Header[string]
	Sess    Cookie[string]
}

func (r *getReq) Fields() []Decl {
	return []Decl{
		PathParam(&r.ID).Min(1).Doc("User id").Example(7),
		QueryParam(&r.Limit).Default(20).Range(1, 100).Doc("Page size"),
		QueryParam(&r.Kind).Default("a").OneOf("a", "b"),
		HeaderParam(&r.TraceID).Required().Name("X-Trace"),
	}
}

type getRes struct {
	ID       int      `json:"id"`
	Limit    int      `json:"limit"`
	Expand   []string `json:"expand"`
	Since    string   `json:"since"`
	Wait     string   `json:"wait"`
	Trace    string   `json:"trace"`
	Sess     string   `json:"sess"`
	Kind     string   `json:"kind"`
	LimitSet bool     `json:"limit_set"`
}

// ---- bodies: nested types declare their own rules

type item struct {
	SKU string `json:"sku"`
	Qty int    `json:"qty"`
}

func (i *item) Fields() []Decl {
	return []Decl{Field(&i.SKU).Required(), Field(&i.Qty).Min(1)}
}

type createBody struct {
	Name  string   `json:"name"`
	Email string   `json:"email"`
	Role  string   `json:"role"`
	Nick  string   `json:"nick"`
	Items []item   `json:"items"`
	Tags  []string `json:"tags"`
}

func (c *createBody) Fields() []Decl {
	return []Decl{
		Field(&c.Name).Required().MinLen(2),
		Field(&c.Email).Required().Email(),
		Field(&c.Role).OneOf("admin", "user"),
		Field(&c.Nick).MinLen(3),
		Field(&c.Items).MinLen(1),
		Field(&c.Tags).MaxLen(2),
	}
}

type createReq struct {
	Body   Body[createBody]
	Org    Query[*string]
	Tenant Header[string]
}

func (r *createReq) Fields() []Decl {
	return []Decl{HeaderParam(&r.Tenant).Name("X-Tenant"), QueryParam(&r.Org).Doc("Optional organisation")}
}

type created struct {
	Name   string `json:"name"`
	Org    string `json:"org"`
	Tenant string `json:"tenant"`
}

func apiRouter() *Router {
	r := defaultRouter(Config{MaxBodyBytes: 1 << 10}, quietLog)
	Get(r, "/users/{id}", Endpoint[getReq, getRes]{
		Name: "users.get", Summary: "Fetch a user", Tags: []string{"users"},
		Run: func(_ context.Context, q getReq) (getRes, error) {
			res := getRes{ID: q.ID.Value, Limit: q.Limit.Value, Expand: q.Expand.Value, Trace: q.TraceID.Value,
				Sess: q.Sess.Value, Wait: q.Wait.Value.String(), Kind: q.Kind.Value, LimitSet: q.Limit.Set}
			if q.Since.Value != nil {
				res.Since = q.Since.Value.UTC().Format(time.RFC3339)
			}
			if q.ID.Value == 404 {
				return res, errs.NotFound("USER_NOT_FOUND", "no such user")
			}
			return res, nil
		},
	})
	Post(r, "/users", Endpoint[createReq, created]{
		Status: http.StatusCreated,
		Run: func(_ context.Context, in createReq) (created, error) {
			c := created{Name: in.Body.Value.Name, Tenant: in.Tenant.Value}
			if in.Org.Value != nil {
				c.Org = *in.Org.Value
			}
			return c, nil
		},
	})
	Delete(r, "/users/{id}", Endpoint[delReq, Empty]{
		Run: func(context.Context, delReq) (Empty, error) { return Empty{}, nil },
	})
	Get(r, "/ping", Endpoint[Empty, map[string]string]{
		Run: func(context.Context, Empty) (map[string]string, error) { return map[string]string{"pong": "<ok>"}, nil },
	})
	return r
}

type delReq struct{ ID Path[int] }

func TestTypedParamBinding(t *testing.T) {
	r := apiRouter()
	w := do(r, "GET", "/users/7?expand=a,b&since=2026-01-02T03:04:05Z&wait=1500ms", "", "X-Trace", "t1", "Cookie", "sess=abc")
	var got getRes
	if err := json.Unmarshal(dataOf(w.Body.Bytes()), &got); err != nil || w.Code != 200 {
		t.Fatalf("%d %s %v", w.Code, w.Body, err)
	}
	if got.ID != 7 || got.Limit != 20 || got.LimitSet || got.Kind != "a" || strings.Join(got.Expand, "|") != "a|b" ||
		got.Since != "2026-01-02T03:04:05Z" || got.Wait != "1.5s" || got.Trace != "t1" || got.Sess != "abc" {
		t.Fatalf("%+v", got)
	}
	w = do(r, "GET", "/users/7?limit=50&expand=x&expand=y", "", "X-Trace", "t")
	json.Unmarshal(dataOf(w.Body.Bytes()), &got)
	if strings.Join(got.Expand, "|") != "x|y" || got.Limit != 50 || !got.LimitSet {
		t.Fatalf("%+v", got)
	}
	if h := w.Header().Get("Content-Type"); h != "application/json" {
		t.Fatalf("%v", w.Header())
	}
}

func TestParamErrors(t *testing.T) {
	r := apiRouter()
	w := do(r, "GET", "/users/abc?limit=x&wait=forever", "", "X-Trace", "t")
	p := problem(t, w)
	if w.Code != 400 || p.Code != "INVALID_PARAMETER" {
		t.Fatalf("%d %+v", w.Code, p)
	}
	raw := toJSON(p.Details["violations"])
	for _, s := range []string{`"field":"id"`, `"field":"limit"`, `"field":"wait"`} {
		if !strings.Contains(raw, s) {
			t.Errorf("missing %s in %s", s, raw)
		}
	}
	// declared Required header, with its overridden wire name
	if p := problem(t, do(r, "GET", "/users/1", "")); p.Code != "INVALID_PARAMETER" || !strings.Contains(toJSON(p.Details), "X-Trace") {
		t.Fatalf("%+v", p)
	}
	// rules: range, enum, min on path -> 422
	w = do(r, "GET", "/users/0?limit=500&kind=z", "", "X-Trace", "t")
	p = problem(t, w)
	if w.Code != 422 || p.Code != "VALIDATION_FAILED" {
		t.Fatalf("%d %+v", w.Code, p)
	}
	for _, s := range []string{"at most 100", "one of [a, b]", "at least 1"} {
		if !strings.Contains(toJSON(p.Details), s) {
			t.Errorf("missing %q in %s", s, toJSON(p.Details))
		}
	}
	if w := do(r, "GET", "/users/404", "", "X-Trace", "t"); w.Code != 404 || problem(t, w).Code != "USER_NOT_FOUND" {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
}

func toJSON(v any) string { b, _ := json.Marshal(v); return string(b) }

func TestBodyBindingValidationAndResponse(t *testing.T) {
	r := apiRouter()
	ok := `{"name":"Ada","email":"ada@example.com","role":"admin","items":[{"sku":"a","qty":2}]}`
	w := do(r, "POST", "/users?org=acme", ok, "Content-Type", "application/json", "X-Tenant", "t9")
	var c created
	json.Unmarshal(dataOf(w.Body.Bytes()), &c)
	if w.Code != 201 || c.Name != "Ada" || c.Org != "acme" || c.Tenant != "t9" {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	bad := `{"name":"A","email":"nope","role":"root","nick":"ab","tags":["a","b","c"],"items":[{"sku":"","qty":0}]}`
	w = do(r, "POST", "/users", bad, "Content-Type", "application/json")
	p := problem(t, w)
	if w.Code != 422 || p.Code != "VALIDATION_FAILED" {
		t.Fatalf("%d %+v", w.Code, p)
	}
	raw := toJSON(p.Details)
	for _, s := range []string{`"field":"name"`, `"field":"email"`, `"field":"role"`, `"field":"nick"`, `"field":"tags"`,
		`"field":"items[0].sku"`, `"field":"items[0].qty"`, `"in":"body"`} {
		if !strings.Contains(raw, s) {
			t.Errorf("missing %s in %s", s, raw)
		}
	}
	good := `{"name":"Ada","email":"ada@example.com","role":"user","items":[{"sku":"a","qty":1}]}`
	if w := do(r, "POST", "/users", good, "Content-Type", "application/json"); w.Code != 201 {
		t.Fatalf("absent optional nick must pass: %d %s", w.Code, w.Body)
	}
	if w := do(r, "POST", "/users", "", "Content-Type", "application/json"); w.Code != 422 {
		t.Fatalf("empty body reports required fields: %d %s", w.Code, w.Body)
	}
}

func TestBodyProtocolErrors(t *testing.T) {
	r := apiRouter()
	cases := []struct {
		body, ct string
		code     int
		errCode  string
	}{
		{`{"name":`, "application/json", 400, "MALFORMED_JSON"},
		{`{"name":1}`, "application/json", 400, "INVALID_BODY"},
		{`{} {}`, "application/json", 400, "MALFORMED_JSON"},
		{`name=x`, "application/x-www-form-urlencoded", 415, "UNSUPPORTED_MEDIA_TYPE"},
		{`{"name":"` + strings.Repeat("x", 2000) + `"}`, "application/json", 413, "PAYLOAD_TOO_LARGE"},
	}
	for _, c := range cases {
		w := do(r, "POST", "/users", c.body, "Content-Type", c.ct)
		if p := problem(t, w); w.Code != c.code || p.Code != c.errCode {
			t.Errorf("%q: %d %+v", c.body[:min(12, len(c.body))], w.Code, p)
		}
	}
}

func TestEmptyResponseAndNoEscape(t *testing.T) {
	r := apiRouter()
	if w := do(r, "DELETE", "/users/3", ""); w.Code != 200 || !strings.Contains(w.Body.String(), `"status":"success"`) || !strings.Contains(w.Body.String(), `"data":null`) {
		t.Fatalf("%d %q", w.Code, w.Body)
	}
	if w := do(r, "GET", "/ping", ""); !strings.Contains(w.Body.String(), "<ok>") {
		t.Fatalf("html must not be escaped in JSON APIs: %s", w.Body)
	}
}

func TestRouteMetadata(t *testing.T) {
	var found *Route
	for _, rt := range apiRouter().Routes() {
		if rt.Name == "users.get" {
			rt := rt
			found = &rt
		}
	}
	if found == nil || found.Method != "GET" || found.Pattern != "/users/{id}" || found.Status != 200 ||
		found.Req.Name() != "getReq" || found.Res.Name() != "getRes" || found.Tags[0] != "users" {
		t.Fatalf("%+v", found)
	}
}

// ---- self validation, responders

type selfBody struct {
	A int `json:"a"`
	B int `json:"b"`
}
type selfReq struct{ Body Body[selfBody] }

func (s *selfReq) Validate() error {
	if s.Body.Value.A > s.Body.Value.B {
		return errs.Unprocessable("A_GT_B", "a must not exceed b")
	}
	return nil
}

type redirect struct{}

func (redirect) Respond(w http.ResponseWriter, r *http.Request) error {
	http.Redirect(w, r, "/elsewhere", http.StatusFound)
	return nil
}

func TestSelfValidatorAndResponder(t *testing.T) {
	r := NewRouter()
	Post(r, "/c", Endpoint[selfReq, Empty]{Run: func(context.Context, selfReq) (Empty, error) { return Empty{}, nil }})
	Get(r, "/go", Endpoint[Empty, redirect]{Run: func(context.Context, Empty) (redirect, error) { return redirect{}, nil }})
	w := do(r, "POST", "/c", `{"a":2,"b":1}`, "Content-Type", "application/json")
	if p := problem(t, w); w.Code != 422 || p.Code != "A_GT_B" {
		t.Fatalf("%d %+v", w.Code, p)
	}
	if w := do(r, "GET", "/go", ""); w.Code != 302 || w.Header().Get("Location") != "/elsewhere" {
		t.Fatalf("%d %v", w.Code, w.Header())
	}
}

func TestStrictJSONAndSetFlag(t *testing.T) {
	r := NewRouter()
	Post(r, "/s", Endpoint[selfReq, Empty]{StrictJSON: true, Run: func(context.Context, selfReq) (Empty, error) { return Empty{}, nil }})
	w := do(r, "POST", "/s", `{"a":1,"b":2,"zzz":3}`, "Content-Type", "application/json")
	if p := problem(t, w); w.Code != 400 || p.Code != "INVALID_BODY" {
		t.Fatalf("%d %+v", w.Code, p)
	}
}

// ---- bad declarations fail at startup, with a message that names the problem

type pathMissing struct{ Nope Path[int] }
type notWrapper struct{ ID int }
type twoBodies struct {
	A Body[selfBody]
	B Body[selfBody]
}
type badRuleReq struct{ Name Query[string] }

func (r *badRuleReq) Fields() []Decl { return []Decl{QueryParam(&r.Name).Min("x")} }

type wrongKindReq struct{ ID Query[int] }

func (r *wrongKindReq) Fields() []Decl {
	return []Decl{PathParam(&Path[int]{}).Min(1)} // not a field of r
}

type valueRecvReq struct{ Q Query[int] }

type foreignReq struct{ Q Query[int] }

func (r *foreignReq) Fields() []Decl { var other foreignReq; return []Decl{QueryParam(&other.Q)} }

type mismatchKind struct{ Q Query[int] }

type defaultOnBody struct{ X int }

func (d *defaultOnBody) Fields() []Decl { return []Decl{Field(&d.X).Default(1)} }

type defaultBodyReq struct{ Body Body[defaultOnBody] }
type missingWild struct{ ID Path[int] }
type unsupportedParam struct{ M Query[map[string]int] }

func TestBadDeclarationsPanicAtStartup(t *testing.T) {
	run := func(string, Empty) {}
	_ = run
	empty := func(context.Context, Empty) (Empty, error) { return Empty{}, nil }
	cases := map[string]struct {
		f    func()
		want string
	}{
		"path field not in pattern": {func() {
			Get(NewRouter(), "/a/{id}", Endpoint[pathMissing, Empty]{Run: func(context.Context, pathMissing) (Empty, error) { return Empty{}, nil }})
		}, "path parameter {nope}"},
		"pattern wildcard without a Path field": {func() {
			Get(NewRouter(), "/a/{id}/{other}", Endpoint[missingWild, Empty]{Run: func(context.Context, missingWild) (Empty, error) { return Empty{}, nil }})
		}, "has {other}"},
		"untyped field": {func() {
			Get(NewRouter(), "/a", Endpoint[notWrapper, Empty]{Run: func(context.Context, notWrapper) (Empty, error) { return Empty{}, nil }})
		}, "must be web.Path"},
		"two bodies": {func() {
			Post(NewRouter(), "/a", Endpoint[twoBodies, Empty]{Run: func(context.Context, twoBodies) (Empty, error) { return Empty{}, nil }})
		}, "more than one body field"},
		"rule on wrong type": {func() {
			Get(NewRouter(), "/a", Endpoint[badRuleReq, Empty]{Run: func(context.Context, badRuleReq) (Empty, error) { return Empty{}, nil }})
		}, "min"},
		"declaration for a foreign field": {func() {
			Get(NewRouter(), "/a", Endpoint[foreignReq, Empty]{Run: func(context.Context, foreignReq) (Empty, error) { return Empty{}, nil }})
		}, "direct field"},
		"default on body field": {func() {
			Post(NewRouter(), "/a", Endpoint[defaultBodyReq, Empty]{Run: func(context.Context, defaultBodyReq) (Empty, error) { return Empty{}, nil }})
		}, "Default is only valid"},
		"unsupported parameter type": {func() {
			Get(NewRouter(), "/a", Endpoint[unsupportedParam, Empty]{Run: func(context.Context, unsupportedParam) (Empty, error) { return Empty{}, nil }})
		}, "unsupported parameter type"},
		"nil Run":            {func() { Get(NewRouter(), "/a", Endpoint[Empty, Empty]{}) }, "Run is nil"},
		"path without slash": {func() { Get(NewRouter(), "a", Endpoint[Empty, Empty]{Run: empty}) }, "start with /"},
		"non-struct request": {func() {
			Get(NewRouter(), "/a", Endpoint[int, Empty]{Run: func(context.Context, int) (Empty, error) { return Empty{}, nil }})
		}, "must be a struct"},
	}
	for name, c := range cases {
		func() {
			defer func() {
				v := recover()
				if v == nil {
					t.Errorf("%s: expected panic", name)
					return
				}
				if !strings.Contains(toJSON(toString(v)), c.want) {
					t.Errorf("%s: panic %q does not mention %q", name, v, c.want)
				}
			}()
			c.f()
		}()
	}
}

func toString(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func TestPerEndpointMiddlewareAndGroups(t *testing.T) {
	r := NewRouter()
	api := r.Group("/api")
	Get(api, "/x", Endpoint[Empty, Empty]{
		Run: func(context.Context, Empty) (Empty, error) { return Empty{}, nil },
		Middleware: []Middleware{func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				w.Header().Set("X-Ep", "1")
				next.ServeHTTP(w, req)
			})
		}},
	})
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest("GET", "/api/x", nil))
	if w.Code != 200 || w.Header().Get("X-Ep") != "1" {
		t.Fatalf("%d %v", w.Code, w.Header())
	}
}

func TestTimeoutEnforced(t *testing.T) {
	r := NewRouter()
	Get(r, "/slow", Endpoint[Empty, Empty]{
		Timeout: 20 * time.Millisecond,
		Run: func(ctx context.Context, _ Empty) (Empty, error) {
			<-ctx.Done()
			return Empty{}, ctx.Err()
		},
	})
	w := do(r, "GET", "/slow", "")
	if p := problem(t, w); w.Code != 504 || p.Code != "TIMEOUT" {
		t.Fatalf("%d %+v", w.Code, p)
	}
}

func waitForCtx(ctx context.Context, _ Empty) (Empty, error) {
	<-ctx.Done()
	return Empty{}, fmt.Errorf("query failed: %w", ctx.Err())
}

func TestDefaultRequestTimeoutApplies(t *testing.T) {
	r := NewRouter()
	r.core.requestTimeout = 20 * time.Millisecond
	Get(r, "/slow", Endpoint[Empty, Empty]{Run: waitForCtx})
	Get(r, "/own", Endpoint[Empty, Empty]{Timeout: time.Hour, Run: func(ctx context.Context, _ Empty) (Empty, error) {
		if dl, ok := ctx.Deadline(); !ok || time.Until(dl) < time.Minute {
			t.Errorf("an endpoint's own Timeout must win over the default")
		}
		return Empty{}, nil
	}})
	if w := do(r, "GET", "/slow", ""); w.Code != 504 {
		t.Fatalf("want 504 from the default timeout, got %d", w.Code)
	}
	do(r, "GET", "/own", "")
}

func TestClientGoneIsNot500(t *testing.T) {
	r := NewRouter()
	Get(r, "/slow", Endpoint[Empty, Empty]{Run: func(ctx context.Context, _ Empty) (Empty, error) {
		<-ctx.Done()
		return Empty{}, fmt.Errorf("query failed: %w", ctx.Err())
	}})
	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest("GET", "/slow", nil).WithContext(ctx)
	w := httptest.NewRecorder()
	go func() { time.Sleep(20 * time.Millisecond); cancel() }()
	r.ServeHTTP(w, req)
	if w.Code != 499 {
		t.Fatalf("want 499 when the client cancels, got %d", w.Code)
	}
}

func TestWireNames(t *testing.T) {
	for _, c := range []struct {
		kind inputKind
		in   string
		want string
	}{{inPath, "UserID", "user_id"}, {inQuery, "PageSize", "page_size"}, {inHeader, "TraceID", "Trace-Id"},
		{inHeader, "XRequestID", "X-Request-Id"}, {inCookie, "Session", "session"}} {
		if got := wireName(c.kind, c.in); got != c.want {
			t.Errorf("%s: %s != %s", c.in, got, c.want)
		}
	}
}
