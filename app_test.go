package graft

import (
	"context"
	"errors"
	"github.com/Octophyn/graft/config"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"
)

type recorder struct {
	mu  sync.Mutex
	log []string
}

func (r *recorder) add(s string) { r.mu.Lock(); r.log = append(r.log, s); r.mu.Unlock() }
func (r *recorder) String() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return strings.Join(r.log, ",")
}

type dbc struct{ r *recorder }

func (d *dbc) Start(context.Context) error { d.r.add("db+"); return nil }
func (d *dbc) Stop(context.Context) error  { d.r.add("db-"); return nil }

type srv struct {
	r  *recorder
	db *dbc
}

func (s *srv) Start(context.Context) error { s.r.add("srv+"); return nil }
func (s *srv) Stop(context.Context) error  { s.r.add("srv-"); return nil }

type bad struct{ db *dbc }

func (*bad) Start(context.Context) error { return errors.New("boom") }

var quiet = WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil)))

func TestStartStopOrder(t *testing.T) {
	r := &recorder{}
	m := NewModule("m",
		Supply(r),
		// registered dependents-first on purpose; order must come from the graph
		Provide(func(r *recorder, d *dbc) *srv { return &srv{r, d} }),
		Provide(func(r *recorder) *dbc { return &dbc{r} }),
		OnStart(func(context.Context) error { r.add("hook+"); return nil }),
		OnStop(func(context.Context) error { r.add("hook-"); return nil }),
	)
	a, err := New(quiet, m)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !a.Ready() {
		t.Fatal("want ready")
	}
	if err := a.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	if want := "db+,srv+,hook+,hook-,srv-,db-"; r.String() != want {
		t.Fatalf("got %s want %s", r, want)
	}
	if a.State() != StateStopped {
		t.Fatal(a.State())
	}
}

func TestStartFailureRollsBack(t *testing.T) {
	r := &recorder{}
	a, err := New(quiet, NewModule("m",
		Supply(r),
		Provide(func(r *recorder) *dbc { return &dbc{r} }),
		Provide(func(d *dbc) *bad { return &bad{d} }),
	))
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Start(context.Background()); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("got %v", err)
	}
	if r.String() != "db+,db-" {
		t.Fatalf("db must be stopped after later failure: %s", r)
	}
}

func TestGraphErrorsFailNew(t *testing.T) {
	_, err := New(quiet, NewModule("m", Provide(func(*dbc) *srv { return nil })))
	if err == nil || !strings.Contains(err.Error(), "no provider") {
		t.Fatalf("got %v", err)
	}
}

type worker struct {
	ran chan struct{}
	err error
}

func (w *worker) Run(ctx context.Context) error {
	close(w.ran)
	if w.err != nil {
		return w.err
	}
	<-ctx.Done()
	return ctx.Err()
}

func TestRunnerFailureStopsApp(t *testing.T) {
	w := &worker{ran: make(chan struct{}), err: errors.New("crash")}
	// Provide (not Supply): only constructed components are lifecycle-managed.
	a, err := New(quiet, NewModule("m", Provide(func() *worker { return w })))
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- a.Run(context.Background()) }()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "crash") {
			t.Fatalf("got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("app did not stop")
	}
}

func TestInvokeAndInfo(t *testing.T) {
	var got Info
	_, err := New(quiet, Name("x"), Version("1.2"), NewModule("m", Invoke(func(i Info) { got = i })))
	if err != nil {
		t.Fatal(err)
	}
	if got.Name != "x" || got.Version != "1.2" {
		t.Fatalf("%+v", got)
	}
}

type srvCfg struct {
	Port int `default:"8080" validate:"min=1"`
	Name string
}

func TestProvideConfig(t *testing.T) {
	cfg := config.FromMap(map[string]any{"server": map[string]any{"name": "x"}})
	var got srvCfg
	_, err := New(quiet, WithConfig(cfg), NewModule("m",
		ProvideConfig[srvCfg]("server"),
		Invoke(func(c srvCfg) { got = c }),
	))
	if err != nil {
		t.Fatal(err)
	}
	if got.Port != 8080 || got.Name != "x" {
		t.Fatalf("%+v", got)
	}
	bad := config.FromMap(map[string]any{"server": map[string]any{"port": 0}})
	if _, err := New(quiet, WithConfig(bad), NewModule("m", ProvideConfig[srvCfg]("server"))); err == nil ||
		!strings.Contains(err.Error(), "server.port") {
		t.Fatalf("want validation failure, got %v", err)
	}
}

type mailer interface{ Send() string }
type smtpMailer struct{}
type fakeMailer struct{ sent int }

func (smtpMailer) Send() string    { return "smtp" }
func (f *fakeMailer) Send() string { f.sent++; return "fake" }

type notifier struct{ m mailer }

func TestOverrideReplacesProvidersForTests(t *testing.T) {
	mod := NewModule("m",
		ProvideAs[mailer](func() smtpMailer { return smtpMailer{} }),
		Provide(func(m mailer) *notifier { return &notifier{m} }),
	)
	build := func(opts ...Option) *notifier {
		t.Helper()
		var n *notifier
		app, err := New(append([]Option{WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))), WithConfig(config.FromMap(nil)), mod,
			NewModule("probe", Invoke(func(x *notifier) { n = x }))}, opts...)...)
		if err != nil {
			t.Fatal(err)
		}
		_ = app
		return n
	}
	if got := build().m.Send(); got != "smtp" {
		t.Fatalf("baseline: %s", got)
	}
	f := &fakeMailer{}
	if n := build(OverrideValueAs[mailer](f)); n.m.Send() != "fake" || f.sent != 1 {
		t.Fatal("OverrideValueAs must replace the provider behind the interface")
	}
	if got := build(OverrideAs[mailer](func() *fakeMailer { return &fakeMailer{} })).m.Send(); got != "fake" {
		t.Fatalf("OverrideAs: %s", got)
	}
	// Overriding the concrete type directly also rewires the interface it served.
	if got := build(Override(func() smtpMailer { return smtpMailer{} })).m.Send(); got != "smtp" {
		t.Fatalf("Override of the same type keeps working: %s", got)
	}

	// An override that cannot be satisfied is a startup error, not a surprise later.
	_, err := New(WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))), WithConfig(config.FromMap(nil)), mod,
		OverrideAs[mailer](func() *notifier { return nil }))
	if err == nil || !strings.Contains(err.Error(), "does not implement") {
		t.Fatalf("%v", err)
	}
	// Overrides may also add what no module provides.
	app, err := New(WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))), WithConfig(config.FromMap(nil)),
		OverrideValue(&fakeMailer{}), NewModule("probe", Invoke(func(*fakeMailer) {})))
	if err != nil || app == nil {
		t.Fatalf("%v", err)
	}
}

func TestConfigOptionsLayerOverFiles(t *testing.T) {
	var got string
	var src string
	_, err := New(WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))),
		WithConfig(config.FromMap(map[string]any{"k": "file"})),
		ConfigDefaults(map[string]any{"k": "default", "only": "default"}),
		ConfigOverride(map[string]any{"k": "forced"}),
		ConfigOverride(map[string]any{"k": "forced-last"}),
		NewModule("probe", Invoke(func(c *config.Config) {
			v, s, _ := c.Lookup("k")
			got, src = v.(string), s
		})))
	if err != nil || got != "forced-last" || src != "override" {
		t.Fatalf("%q from %q (%v)", got, src, err)
	}
}

func TestPrettyHandlerFormatsReadableLines(t *testing.T) {
	var buf strings.Builder
	log := slog.New(newPrettyHandler(&buf, slog.LevelDebug, false)).With("app", "demo")
	log.Info("http request", "method", "GET", "path", "/users", "status", 200)
	log.WithGroup("db").Warn("slow query", "query", "SELECT 1", slog.Group("pool", "open", 3))
	log.Error("failed", "error", errors.New("connection refused"))
	log.Debug("quiet", "note", "")
	out := buf.String()
	for _, want := range []string{
		"INFO  http request  app=demo  method=GET  path=/users  status=200",
		`WARN  slow query  app=demo  db.query="SELECT 1"  db.pool.open=3`,
		`ERROR failed  app=demo  error="connection refused"`,
		`DEBUG quiet  app=demo  note=""`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	if strings.Contains(out, "\x1b[") {
		t.Fatal("no escape codes without color")
	}
	if n := strings.Count(out, "\n"); n != 4 {
		t.Fatalf("one line per record: %d", n)
	}

	var colored strings.Builder
	slog.New(newPrettyHandler(&colored, slog.LevelInfo, true)).Error("boom", "error", "x")
	if !strings.Contains(colored.String(), "\x1b[31m") {
		t.Fatalf("errors are red: %q", colored.String())
	}
	quiet := slog.New(newPrettyHandler(&buf, slog.LevelError, false))
	buf.Reset()
	quiet.Info("hidden")
	if buf.Len() != 0 {
		t.Fatal("the level filters")
	}
}

func TestNewLoggerUsesPlainTextWhenNotATerminal(t *testing.T) {
	var buf strings.Builder
	NewLogger(&buf, "dev", slog.LevelInfo).Info("hello", "k", "v")
	if !strings.Contains(buf.String(), "msg=hello") || strings.Contains(buf.String(), "\x1b[") {
		t.Fatalf("a pipe gets key=value text: %q", buf.String())
	}
	t.Setenv(EnvDev, "")
	if DevMode() {
		t.Fatal("empty means off")
	}
	t.Setenv(EnvDev, "1")
	if !DevMode() {
		t.Fatal("graft dev sets it")
	}
}

// An application given a configuration runs as the profile it was loaded for,
// unless Profile says otherwise.
func TestWithConfigSetsTheProfile(t *testing.T) {
	cfg, err := config.Load(config.Options{Dir: t.TempDir(), Profile: "staging", LookupEnv: func(string) (string, bool) { return "", false }})
	if err != nil {
		t.Fatal(err)
	}
	a, err := New(WithConfig(cfg))
	if err != nil {
		t.Fatal(err)
	}
	if a.info.Profile != "staging" {
		t.Fatalf("profile %q, want the configuration's", a.info.Profile)
	}
	b, _ := New(WithConfig(cfg), Profile("qa"))
	if b.info.Profile != "qa" {
		t.Fatalf("an explicit Profile wins: %q", b.info.Profile)
	}
}

func TestTheDefaultProfileIsProd(t *testing.T) {
	t.Setenv("GRAFT_PROFILE", "")
	a, err := New(ConfigDir(t.TempDir()), Args())
	if err != nil {
		t.Fatal(err)
	}
	if a.info.Profile != "prod" {
		t.Fatalf("an application that names no profile runs as prod, got %q", a.info.Profile)
	}
	t.Setenv("GRAFT_PROFILE", "dev")
	if b, _ := New(ConfigDir(t.TempDir()), Args()); b.info.Profile != "dev" {
		t.Fatalf("GRAFT_PROFILE selects it: %q", b.info.Profile)
	}
}

type suppliedComponent struct{ started, stopped *bool }

func (s suppliedComponent) Start(context.Context) error { *s.started = true; return nil }
func (s suppliedComponent) Stop(context.Context) error  { *s.stopped = true; return nil }
func (suppliedComponent) Metrics() []MetricSample {
	return []MetricSample{{Name: "supplied_total", Kind: Counter, Value: 1}}
}

// A value given with Supply takes part in the lifecycle and in observation like
// a constructed one; an overridden supplied value no longer does; the
// application itself is not one of its own components.
func TestSuppliedValuesAreComponents(t *testing.T) {
	var started, stopped bool
	a, err := New(ConfigDir(t.TempDir()), Args(), Profile("test"),
		NewModule("m", Supply(suppliedComponent{&started, &stopped})))
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := a.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !started || !stopped {
		t.Fatalf("a supplied Starter/Stopper must be started and stopped: started=%v stopped=%v", started, stopped)
	}
	found := false
	for _, inst := range a.Container().Instances() {
		if inst == any(a) {
			t.Fatal("the application must not list itself")
		}
		if src, ok := inst.(MetricsSource); ok && len(src.Metrics()) > 0 && src.Metrics()[0].Name == "supplied_total" {
			found = true
		}
	}
	if !found {
		t.Fatal("a supplied MetricsSource must be visible to metrics")
	}

	var s2, x2 bool
	b, err := New(ConfigDir(t.TempDir()), Args(), Profile("test"),
		NewModule("m", Supply(suppliedComponent{&started, &stopped})),
		OverrideValue(suppliedComponent{&s2, &x2}))
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, inst := range b.Container().Instances() {
		if _, ok := inst.(suppliedComponent); ok {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("an overridden supplied value must be replaced, not listed twice: %d", n)
	}
}

// poller is a run loop over a dependency, like the jobs worker or the outbox
// relay over the database.
type poller struct {
	r  *recorder
	db *dbc
}

func (p *poller) Stop(context.Context) error { p.r.add("poller-"); return nil }
func (p *poller) Run(ctx context.Context) error {
	<-ctx.Done()
	time.Sleep(20 * time.Millisecond) // a last query on the way out
	p.r.add("poller.run returned")
	return nil
}

func TestARunLoopEndsBeforeItsDependenciesStop(t *testing.T) {
	r := &recorder{}
	a, err := New(quiet, NewModule("m",
		Supply(r),
		Provide(func(r *recorder, d *dbc) *poller { return &poller{r, d} }),
		Provide(func(r *recorder) *dbc { return &dbc{r} }),
	))
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := a.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	// Its own Stop first (so it can drain), then its loop, then the database.
	if want := "db+,poller-,poller.run returned,db-"; r.String() != want {
		t.Fatalf("got %s want %s", r, want)
	}
}

type stuck struct{}

func (stuck) Run(context.Context) error { select {} }

func TestAStuckRunLoopDoesNotHangShutdown(t *testing.T) {
	r := &recorder{}
	a, err := New(quiet, NewModule("m",
		Supply(r),
		Provide(func(r *recorder) *dbc { return &dbc{r} }),
		Provide(func(*dbc) *stuck { return &stuck{} }),
	))
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	err = a.Stop(ctx)
	if err == nil || !strings.Contains(err.Error(), "timed out waiting for *graft.stuck") {
		t.Fatalf("the stuck loop is named: %v", err)
	}
	if !strings.HasSuffix(r.String(), "db-") || a.State() != StateStopped {
		t.Fatalf("the rest still stops: %s %v", r, a.State())
	}
}
