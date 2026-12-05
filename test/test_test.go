package test_test

import (
	"context"
	"fmt"
	"github.com/Octophyn/graft/web/ws"
	"net/http"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/errs"
	"github.com/Octophyn/graft/test"
	"github.com/Octophyn/graft/web"
)

// ---- a small application

var ErrNoUser = errs.NotFound("USER_NOT_FOUND", "user not found")

type User struct {
	ID    int    `json:"id"`
	Name  string `json:"name"`
	Email string `json:"email,omitempty"`
}

type Users interface{ Find(id int) (User, bool) }

type realUsers struct{}

func (realUsers) Find(id int) (User, bool) { return User{ID: id, Name: "real"}, true }

type fakeUsers struct{ calls int }

func (f *fakeUsers) Find(id int) (User, bool) {
	f.calls++
	return User{ID: id, Name: "fake"}, id != 404
}

type GetUser struct{ ID web.Path[int] }

func (r *GetUser) Fields() []web.Decl { return []web.Decl{web.PathParam(&r.ID).Min(1)} }

type Created struct{ Body web.Body[User] }

func appModule() graft.Module {
	return graft.NewModule("app",
		graft.ProvideAs[Users](func() realUsers { return realUsers{} }),
		graft.Invoke(func(r *web.Router, u Users) {
			web.Get(r, "/users/{id}", web.Endpoint[GetUser, User]{
				Name: "users.get", Fails: []*errs.Error{ErrNoUser},
				Run: func(_ context.Context, in GetUser) (User, error) {
					v, ok := u.Find(in.ID.Value)
					if !ok {
						return User{}, ErrNoUser
					}
					return v, nil
				},
			})
			web.Post(r, "/users", web.Endpoint[Created, User]{
				Name: "users.create", Status: http.StatusCreated,
				Run: func(_ context.Context, in Created) (User, error) { return in.Body.Value, nil },
			})
		}),
	)
}

func TestRequestsRunInProcessWithoutAPort(t *testing.T) {
	app := test.Start(t, web.Module(), appModule())
	if addr := test.Get[*web.Server](t, app).Addr(); addr != "" {
		t.Fatalf("no port must be opened by default, got %s", addr)
	}
	var u User
	app.GET("/users/7").ExpectStatus(200).ExpectHeader("Content-Type", "application/json").JSON(&u)
	if u.ID != 7 || u.Name != "real" {
		t.Fatalf("%+v", u)
	}
	app.GET("/users/0").ExpectStatus(422).ExpectError("VALIDATION_FAILED")
	app.GET("/users/abc").ExpectStatus(400)
	app.GET("/nope").ExpectStatus(404)
	app.POST("/users").JSON(User{ID: 1, Name: "ada"}).ExpectStatus(201).JSON(&u)
	if u.Name != "ada" {
		t.Fatalf("%+v", u)
	}
	app.GET("/users/3").Query("verbose", "1").Header("X-Trace", "t").Bearer("x").Cookie("a", "b").ExpectStatus(200)
}

func TestOverrideReplacesAComponentBehindItsInterface(t *testing.T) {
	fake := &fakeUsers{}
	app := test.Start(t, web.Module(), appModule(), graft.OverrideAs[Users](func() *fakeUsers { return fake }))
	var u User
	app.GET("/users/5").ExpectStatus(200).JSON(&u)
	if u.Name != "fake" || fake.calls != 1 {
		t.Fatalf("the fake must serve the request: %+v calls=%d", u, fake.calls)
	}
	app.GET("/users/404").ExpectStatus(404).ExpectError("USER_NOT_FOUND")
}

func TestOverrideValueAndConfig(t *testing.T) {
	fake := &fakeUsers{}
	app := test.Start(t, web.Module(), appModule(), graft.OverrideValueAs[Users](fake),
		test.Config(map[string]any{"feature": map[string]any{"on": true}}))
	if v, _, ok := app.Config().Lookup("feature.on"); !ok || v != true {
		t.Fatalf("test.Config must reach the application: %v %v", v, ok)
	}
	if _, _, ok := app.Config().Lookup("server.disabled"); !ok {
		t.Fatal("the harness defaults must be visible")
	}
	app.GET("/users/1").ExpectStatus(200)
	if fake.calls != 1 {
		t.Fatal("the supplied fake must be the one injected")
	}
}

func TestListenOpensARealPort(t *testing.T) {
	app := test.Start(t, web.Module(), appModule(), test.Listen())
	addr := test.Get[*web.Server](t, app).Addr()
	if addr == "" {
		t.Fatal("test.Listen must bind a port")
	}
	res, err := http.Get("http://" + addr + "/users/1")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatal(res.StatusCode)
	}
}

func TestContractPassesForDeclaredBehaviour(t *testing.T) {
	app := test.Start(t, web.Module(), appModule())
	app.GET("/users/7").ExpectStatus(200).ExpectContract()
	app.GET("/users/0").ExpectStatus(422).ExpectContract()
	app.POST("/users").JSON(User{ID: 1, Name: "x"}).ExpectStatus(201).ExpectContract()
	app.GET("/missing").ExpectStatus(404).ExpectContract()
	app.GET("/users/7").Do().ExpectContract()
}

func TestContractCatchesUndeclaredStatusAndEndpoint(t *testing.T) {
	app := test.Start(t, web.Module(), appModule())
	res := app.GET("/users/7").Do()
	res.Status = 418
	if p := res.Contract(); len(p) != 1 || !strings.Contains(p[0], "declares no 418 response") {
		t.Fatalf("%v", p)
	}
	res = app.GET("/users/7").Do()
	res.Method, res.Path = "DELETE", "/users/7"
	res.Status = 200
	if p := res.Contract(); len(p) != 1 || !strings.Contains(p[0], "no declared endpoint") {
		t.Fatalf("%v", p)
	}
}

func TestContractCatchesBodyDrift(t *testing.T) {
	app := test.Start(t, web.Module(), appModule())
	cases := map[string]string{
		`{"id":1,"name":"a","surprise":true}`:  "$.data.surprise is not a declared field of User",
		`{"id":"one","name":"a"}`:              "$.data.id should be an integer",
		`{"id":1.5,"name":"a"}`:                "$.data.id should be an integer",
		`{"id":1,"name":null}`:                 "$.data.name is null but string is not nullable",
		`["not","an","object"]`:                "$.data should be an object (User)",
		`{"id":1,"name":"a","email":"e@x.io"}`: "",
	}
	for body, want := range cases {
		res := app.GET("/users/7").Do()
		res.Body = []byte(`{"status":"success","msg":"","code":"OK","request_id":"r","trace_id":"","data":` + body + `}`)
		p := strings.Join(res.Contract(), "; ")
		if want == "" && p != "" || want != "" && !strings.Contains(p, want) {
			t.Errorf("body %s: want %q, got %q", body, want, p)
		}
	}
	res := app.GET("/users/0").Do()
	res.Body = []byte(`{"status":"failure","msg":"x","code":"MADE_UP","request_id":"r","trace_id":"","data":null}`)
	if p := strings.Join(res.Contract(), ";"); !strings.Contains(p, `"MADE_UP" is not in the error catalog`) {
		t.Fatalf("%q", p)
	}
	// every response is the envelope: a bare body or a missing field is a violation
	res = app.GET("/users/7").Do()
	res.Body = []byte(`{"id":1,"name":"a"}`)
	if p := strings.Join(res.Contract(), ";"); !strings.Contains(p, `the envelope has no "status" field`) {
		t.Fatalf("%q", p)
	}
	res = app.GET("/users/7").Do()
	res.Body = []byte(`{"status":"failure","msg":"","code":"OK","request_id":"","trace_id":"","data":null}`)
	if p := strings.Join(res.Contract(), ";"); !strings.Contains(p, "must be a success envelope") {
		t.Fatalf("%q", p)
	}
}

// ---- cleanup and leak detection, observed through a fake test

type fakeT struct {
	testing.TB
	mu       sync.Mutex
	cleanups []func()
	errors   []string
	fatal    string
}

func (f *fakeT) Helper()             {}
func (f *fakeT) Log(...any)          {}
func (f *fakeT) Logf(string, ...any) {}
func (f *fakeT) Cleanup(fn func())   { f.cleanups = append(f.cleanups, fn) }
func (f *fakeT) Errorf(format string, a ...any) {
	f.mu.Lock()
	f.errors = append(f.errors, sprintf(format, a...))
	f.mu.Unlock()
}
func (f *fakeT) Fatalf(format string, a ...any) {
	f.fatal = sprintf(format, a...)
	runtime.Goexit()
}
func (f *fakeT) Fatal(a ...any) { f.Fatalf("%v", a...) }
func (f *fakeT) runCleanups() {
	for i := len(f.cleanups) - 1; i >= 0; i-- {
		f.cleanups[i]()
	}
}

// run executes fn like a test body (so Fatalf can stop it) and then the cleanups.
func (f *fakeT) run(fn func()) {
	done := make(chan struct{})
	go func() { defer close(done); fn() }()
	<-done
	f.runCleanups()
}

type leaky struct{ stop chan struct{} }

func (l *leaky) Start(context.Context) error {
	l.stop = make(chan struct{})
	go func() { <-l.stop }() // never released: a leak
	return nil
}

type tidy struct{ stop chan struct{} }

func (l *tidy) Start(context.Context) error {
	l.stop = make(chan struct{})
	go func() { <-l.stop }()
	return nil
}
func (l *tidy) Stop(context.Context) error { close(l.stop); return nil }

func TestLeakedGoroutinesFailTheTest(t *testing.T) {
	ft := &fakeT{TB: t}
	ft.run(func() { test.Start(ft, graft.NewModule("leaky", graft.Provide(func() *leaky { return &leaky{} }))) })
	if len(ft.errors) != 1 || !strings.Contains(ft.errors[0], "left 1 goroutine(s) running") || !strings.Contains(ft.errors[0], "leaky") {
		t.Fatalf("a leaked goroutine must be reported with its stack: %q", ft.errors)
	}
	// ...unless the app opts out.
	ft2 := &fakeT{TB: t}
	var l *leaky
	ft2.run(func() {
		a := test.Start(ft2, graft.NewModule("leaky", graft.Provide(func() *leaky { l = &leaky{}; return l })))
		a.AllowLeaks()
	})
	if len(ft2.errors) != 0 {
		t.Fatalf("AllowLeaks: %q", ft2.errors)
	}
	close(l.stop)
}

func TestCleanComponentsPassTheLeakCheck(t *testing.T) {
	ft := &fakeT{TB: t}
	ft.run(func() { test.Start(ft, graft.NewModule("tidy", graft.Provide(func() *tidy { return &tidy{} }))) })
	if len(ft.errors) != 0 || ft.fatal != "" {
		t.Fatalf("%q %q", ft.errors, ft.fatal)
	}
}

func TestStartFailuresFailTheTestImmediately(t *testing.T) {
	ft := &fakeT{TB: t}
	ft.run(func() {
		test.Start(ft, graft.NewModule("bad", graft.Provide(func(missing *strings.Builder) *tidy { return nil })))
	})
	if !strings.Contains(ft.fatal, "building the application") || !strings.Contains(ft.fatal, "no provider") {
		t.Fatalf("%q", ft.fatal)
	}
}

func TestHelpers(t *testing.T) {
	clk := test.NewClock(time.Time{})
	start := clk.Now()
	clk.Advance(90 * time.Second)
	if clk.Now().Sub(start) != 90*time.Second {
		t.Fatal("advance")
	}
	clk.Set(start)
	if !clk.Now().Equal(start) {
		t.Fatal("set")
	}

	type item struct {
		ID   int
		Name string
	}
	f := test.NewFactory(func(n int) item { return item{ID: n, Name: "item"} })
	a, b := f.Build(), f.Build(func(i *item) { i.Name = "custom" })
	if a.ID != 1 || b.ID != 2 || b.Name != "custom" {
		t.Fatalf("%+v %+v", a, b)
	}
	many := f.BuildN(3, func(i int, v *item) { v.Name = string(rune('a' + i)) })
	if len(many) != 3 || many[2].Name != "c" || many[2].ID != 5 {
		t.Fatalf("%+v", many)
	}

	// With: a variant that shares the sequence; mutators run after its traits.
	special := f.With(func(i *item) { i.Name = "special" })
	sp, own := special.Build(), special.Build(func(i *item) { i.Name = "own" })
	if sp.ID != 6 || sp.Name != "special" || own.Name != "own" || f.Build().ID != 8 {
		t.Fatalf("%+v %+v", sp, own)
	}
	twice := special.With(func(i *item) { i.Name += "+more" })
	if v := twice.Build(); v.Name != "special+more" || special.Build().Name != "special" {
		t.Fatalf("traits stack, and the parent is unchanged: %+v", v)
	}

	n := 0
	test.Eventually(t, time.Second, func() bool { n++; return n >= 3 }, "never")
	ft := &fakeT{TB: t}
	ft.run(func() { test.Eventually(ft, 30*time.Millisecond, func() bool { return false }, "the job %s", "ran") })
	if !strings.Contains(ft.fatal, "not satisfied within 30ms: the job ran") {
		t.Fatalf("%q", ft.fatal)
	}
}

func sprintf(format string, a ...any) string {
	return strings.TrimSpace(strings.TrimRight(fmtS(format, a...), "\n"))
}

// ---- streaming

type Tick struct {
	N int `json:"n"`
}

func streamModule() graft.Module {
	return graft.NewModule("stream", graft.Invoke(func(r *web.Router) {
		web.SSE(r, "/ticks", web.SSEEndpoint[web.Empty, Tick]{
			Name: "ticks", EventName: func(Tick) string { return "tick" }, EventID: func(t Tick) string { return fmt.Sprint(t.N) },
			Run: func(ctx context.Context, _ web.Empty, send func(Tick) error) error {
				for i := 1; i <= 3; i++ {
					if err := send(Tick{N: i}); err != nil {
						return err
					}
				}
				return nil
			}})
		web.WebSocket(r, "/echo", web.WSEndpoint[web.Empty, string, string]{Name: "echo",
			Run: func(ctx context.Context, _ web.Empty, c *web.WSConn[string, string]) error {
				for {
					m, err := c.Recv(ctx)
					if err != nil {
						return err
					}
					if err := c.Send(ctx, "echo "+m); err != nil {
						return err
					}
				}
			}})
	}))
}

func TestServerSentEventsInProcess(t *testing.T) {
	app := test.Start(t, web.Module(), streamModule())
	res := app.GET("/ticks").ExpectStatus(200).ExpectContract()
	ev := res.Events()
	var third struct{ N int }
	if len(ev) != 3 || ev[0].Name != "tick" || ev[0].ID != "1" || ev[2].JSON(&third) != nil || third.N != 3 ||
		!strings.Contains(ev[2].Data, `"status":"success"`) {
		t.Fatalf("%+v", ev)
	}
	// the contract checks events against the declared event type
	bad := app.GET("/ticks").Do()
	bad.Body = []byte("event: tick\ndata: {\"status\":\"success\",\"data\":{\"n\":\"three\"}}\n\nevent: tick\ndata: {\"status\":\"success\",\"data\":{\"n\":1,\"extra\":true}}\n\n")
	p := strings.Join(bad.Contract(), "; ")
	if !strings.Contains(p, "$.events[0].data.n should be an integer") || !strings.Contains(p, "$.events[1].data.extra is not a declared field") {
		t.Fatalf("%q", p)
	}
}

func TestWebSocketThroughTheHarness(t *testing.T) {
	app := test.Start(t, web.Module(), streamModule(), test.Listen())
	c := app.Dial("/echo")
	if err := c.WriteMessage(context.Background(), ws.Text, []byte("hi")); err != nil {
		t.Fatal(err)
	}
	var got string
	if env := app.ReadJSON(c, &got); got != "echo hi" || env.Status != web.StatusSuccess {
		t.Fatal(got)
	}
	if !strings.HasPrefix(app.URL(), "http://") {
		t.Fatal(app.URL())
	}
	// the harness without a listener says what to do instead of failing obscurely
	ft := &fakeT{TB: t}
	var quiet *test.App
	ft.run(func() { quiet = test.Start(ft, web.Module(), streamModule()) })
	ft.fatal = ""
	ft.run(func() { quiet.Dial("/echo") })
	if !strings.Contains(ft.fatal, "test.Listen()") {
		t.Fatalf("%q", ft.fatal)
	}
}

// Every request builder and assertion users call, on one app.
func TestEveryRequestHelper(t *testing.T) {
	app := test.Start(t, web.Module(), appModule(), graft.NewModule("echo", graft.Invoke(func(r *web.Router) {
		for _, m := range []func(*web.Router, string, web.Endpoint[echo, string]){web.Put[echo, string], web.Patch[echo, string], web.Delete[echo, string]} {
			m(r, "/echo", web.Endpoint[echo, string]{Run: func(_ context.Context, in echo) (string, error) { return "tenant=" + in.Tenant.Value, nil }})
		}
	})))
	for _, req := range []*test.Request{app.PUT("/echo"), app.PATCH("/echo"), app.DELETE("/echo")} {
		res := req.Tenant("acme").Body("text/plain", "ignored").ExpectStatus(200).ExpectBodyContains("tenant=acme")
		if !strings.Contains(res.String(), "/echo -> 200") {
			t.Fatalf("String(): %s", res)
		}
	}
	app.GET("/users/0").ExpectStatus(422).ExpectProblem("VALIDATION_FAILED")
	if env := app.GET("/users/5").ExpectStatus(200).Envelope(); env.Status != web.StatusSuccess || env.Code != "OK" {
		t.Fatalf("%+v", env)
	}
	var n atomicCounter
	go func() {
		for range 3 {
			time.Sleep(5 * time.Millisecond)
			n.inc()
		}
	}()
	app.Eventually(func() bool { return n.get() >= 3 }, "the counter reaches %d", 3)
}

type echo struct{ Tenant web.Header[string] }

func (e *echo) Fields() []web.Decl { return []web.Decl{web.HeaderParam(&e.Tenant).Name("X-Tenant")} }

type atomicCounter struct {
	mu sync.Mutex
	n  int
}

func (c *atomicCounter) inc() { c.mu.Lock(); c.n++; c.mu.Unlock() }
func (c *atomicCounter) get() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.n
}
