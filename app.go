// Package graft is a modular, production-grade application framework.
//
//	graft.Run(
//	    graft.Name("orders"),
//	    web.Module(),
//	    orders.Module(),
//	)
package graft

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/Octophyn/graft/config"
	"github.com/Octophyn/graft/di"
)

// Starter is implemented by components that need startup work. Start must
// return once the component is running (launch goroutines, do not block).
type Starter interface {
	Start(ctx context.Context) error
}

// Stopper is implemented by components that need graceful shutdown.
type Stopper interface {
	Stop(ctx context.Context) error
}

// Runner is implemented by components with a blocking run loop (workers,
// consumers). Run must return when ctx is cancelled. A non-nil error stops
// the application.
//
// At shutdown, components stop in reverse dependency order, and each one
// stops completely before the components it depends on: its Stop is called,
// then its Run context is cancelled and Run is waited for. So a run loop never
// sees its dependencies (a database, a broker) already stopped.
type Runner interface {
	Run(ctx context.Context) error
}

// Info describes the running application. It is injectable.
type Info struct {
	Name    string `json:"name"`
	Version string `json:"version"`
	Profile string `json:"profile"`
}

// State is the application lifecycle state.
type State int32

// The lifecycle states of an App.
const (
	StateNew State = iota
	StateStarting
	StateReady
	StateStopping
	StateStopped
)

func (s State) String() string {
	return [...]string{"new", "starting", "ready", "stopping", "stopped"}[s]
}

// App is a built application.
type App struct {
	info            Info
	profileSet      bool // Profile was given: it wins over a WithConfig configuration's profile
	log             *slog.Logger
	shutdownTimeout time.Duration
	modules         []Module
	overrides       []override
	conditions      []ConditionReport
	watchConfig     time.Duration
	cfgDefaults     []map[string]any
	cfgOverrides    []map[string]any
	configDir       string
	secretRefresh   time.Duration // secrets.refresh_interval
	args            []string
	cfg             *config.Config
	logLevel        *slog.LevelVar
	sinks           logSinks // added with AddLogHandler

	container *di.Container
	steps     []step
	started   int // number of steps successfully started

	state  atomic.Int32
	failed chan error
}

type step struct {
	name  string
	start func(context.Context) error
	stop  func(context.Context) error
	run   func(context.Context) error

	// While the run loop is going: cancel ends it, done closes when it returns.
	cancel context.CancelFunc
	done   chan struct{}
}

// Name sets the application name.
func Name(n string) Option { return optionFunc(func(a *App) { a.info.Name = n }) }

// Version sets the application version.
func Version(v string) Option { return optionFunc(func(a *App) { a.info.Version = v }) }

// Profile sets the profile (default: $GRAFT_PROFILE, else "prod"; graft dev sets
// GRAFT_PROFILE=dev).
func Profile(p string) Option {
	return optionFunc(func(a *App) { a.info.Profile, a.profileSet = p, true })
}

// ConfigDir sets where config.yaml, config-{profile}.yaml and .env are read
// (default: $GRAFT_CONFIG_DIR, then the working directory).
func ConfigDir(dir string) Option { return optionFunc(func(a *App) { a.configDir = dir }) }

// Args sets the CLI arguments parsed as --section.key=value overrides
// (default: os.Args[1:]).
func Args(args ...string) Option { return optionFunc(func(a *App) { a.args = args }) }

// WithConfig supplies a prebuilt configuration instead of loading files
// (mainly for tests). Unless Profile is also given, the application takes the
// configuration's profile.
func WithConfig(c *config.Config) Option { return optionFunc(func(a *App) { a.cfg = c }) }

// WithLogger replaces the default logger.
func WithLogger(l *slog.Logger) Option { return optionFunc(func(a *App) { a.log = l }) }

// ShutdownTimeout bounds graceful shutdown (default 30s).
func ShutdownTimeout(d time.Duration) Option {
	return optionFunc(func(a *App) { a.shutdownTimeout = d })
}

// New builds the application: registers providers, validates the graph,
// constructs every component and runs Invoke functions. Nothing is started.
func New(opts ...Option) (*App, error) {
	a := &App{
		info:            Info{Name: "app", Version: "dev", Profile: profileFromEnv()},
		shutdownTimeout: 30 * time.Second,
		failed:          make(chan error, 1),
		configDir:       os.Getenv("GRAFT_CONFIG_DIR"),
		args:            os.Args[1:],
	}
	for _, o := range opts {
		o.apply(a)
	}
	if a.cfg != nil && !a.profileSet && a.cfg.Profile() != "" {
		// A configuration supplied with WithConfig was loaded for a profile: the
		// application runs as that profile, so its files and its behaviour agree.
		a.info.Profile = a.cfg.Profile()
	}
	if a.cfg == nil {
		cfg, err := config.Load(config.Options{
			Dir:       a.configDir,
			Profile:   a.info.Profile,
			Args:      a.args,
			EnvPrefix: strings.ToUpper(strings.NewReplacer("-", "_", ".", "_").Replace(a.info.Name)),
		})
		if err != nil {
			return nil, err
		}
		a.cfg = cfg
	}
	for _, d := range a.cfgDefaults {
		a.cfg = a.cfg.Defaults(d, "defaults")
	}
	for _, o := range a.cfgOverrides {
		a.cfg = a.cfg.Override(o, "override")
	}
	if a.log == nil {
		a.logLevel = new(slog.LevelVar)
		if lvl := os.Getenv("GRAFT_LOG_LEVEL"); lvl != "" {
			_ = a.logLevel.UnmarshalText([]byte(lvl)) // invalid values keep the default (info)
		}
		a.log = NewLogger(os.Stderr, a.info.Profile, a.logLevel)
	}
	a.log = slog.New(newFanout(a.log.Handler(), &a.sinks)).With("app", a.info.Name)
	if err := a.installSecretSources(); err != nil {
		return nil, err
	}

	c := di.New()
	a.container = c
	if err := errors.Join(c.Supply(a.log), c.Supply(a.info), c.Supply(a, di.Unlisted()), c.Supply(a.cfg)); err != nil {
		return nil, err
	}
	for _, m := range a.modules {
		for _, s := range m.spec.supplies {
			if err := c.Supply(s.value, s.opts...); err != nil {
				return nil, fmt.Errorf("module %q: %w", m.name, err)
			}
		}
		for _, p := range m.spec.provides {
			if err := c.Provide(p.ctor, p.opts...); err != nil {
				return nil, fmt.Errorf("module %q: %w", m.name, err)
			}
		}
	}
	if err := a.applyConditionals(c); err != nil {
		return nil, err
	}
	for _, o := range a.overrides {
		var err error
		if o.isValue {
			err = c.OverrideValue(o.value, o.opts...)
		} else {
			err = c.Override(o.ctor, o.opts...)
		}
		if err != nil {
			return nil, fmt.Errorf("override: %w", err)
		}
	}
	if err := c.Build(); err != nil {
		a.release()
		return nil, err
	}
	for _, m := range a.modules {
		for _, fn := range m.spec.invokes {
			if err := c.Invoke(fn); err != nil {
				a.release()
				return nil, fmt.Errorf("module %q: invoke: %w", m.name, err)
			}
		}
	}
	a.buildSteps()
	if len(a.cfg.SecretRefs()) > 0 {
		a.steps = append(a.steps, a.secretsStep())
	}
	return a, nil
}

// release closes what the container constructed, newest first, after a New
// or Start that failed: a component that holds resources from its
// constructor (a database's connection pools) implements io.Closer, so a
// failed startup does not leave them open. Supplied values are not closed:
// they belong to whoever supplied them. Close must be safe to call after
// Stop, and more than once. Errors are logged, the startup error is the one
// returned.
func (a *App) release() {
	if a.container == nil {
		return
	}
	built := a.container.Constructed()
	for i := len(built) - 1; i >= 0; i-- {
		c, ok := built[i].(io.Closer)
		if !ok {
			continue
		}
		if err := c.Close(); err != nil {
			a.log.Warn("closing after a failed startup", "component", fmt.Sprintf("%T", built[i]), "error", err)
		}
	}
}

func (a *App) buildSteps() {
	for _, inst := range a.container.Instances() {
		s := step{name: fmt.Sprintf("%T", inst)}
		if v, ok := inst.(Starter); ok {
			s.start = v.Start
		}
		if v, ok := inst.(Stopper); ok {
			s.stop = v.Stop
		}
		if v, ok := inst.(Runner); ok {
			s.run = v.Run
		}
		if s.start != nil || s.stop != nil || s.run != nil {
			a.steps = append(a.steps, s)
		}
	}
	for _, m := range a.modules {
		for i, fn := range m.spec.onStart {
			a.steps = append(a.steps, step{name: fmt.Sprintf("%s.OnStart[%d]", m.name, i), start: fn})
		}
		for i, fn := range m.spec.onStop {
			a.steps = append(a.steps, step{name: fmt.Sprintf("%s.OnStop[%d]", m.name, i), stop: fn})
		}
	}
}

// Info returns application metadata.
func (a *App) Info() Info { return a.info }

// Logger returns the application logger.
func (a *App) Logger() *slog.Logger { return a.log }

// Config returns the loaded configuration.
func (a *App) Config() *config.Config { return a.cfg }

// Container exposes the DI container (diagnostics, tests).
func (a *App) Container() *di.Container { return a.container }

// State returns the lifecycle state. Readiness probes use it.
func (a *App) State() State { return State(a.state.Load()) }

// Ready reports whether the app is started and not shutting down.
func (a *App) Ready() bool { return a.State() == StateReady }

// Start starts components in dependency order. If one fails, the ones already
// started are stopped in reverse order and the error is returned.
func (a *App) Start(ctx context.Context) error {
	if !a.state.CompareAndSwap(int32(StateNew), int32(StateStarting)) {
		return fmt.Errorf("graft: cannot start from state %s", a.State())
	}
	runBase := context.WithoutCancel(ctx)
	t0 := time.Now()
	for i, s := range a.steps {
		if s.start != nil {
			if err := s.start(ctx); err != nil {
				a.started = i
				err = fmt.Errorf("start %s: %w", s.name, err)
				a.log.Error("startup failed", "error", err)
				stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), a.shutdownTimeout)
				defer cancel()
				err = errors.Join(err, a.stop(stopCtx))
				// The component that failed, and those never started, may hold
				// resources from their constructors (a database's pools).
				a.release()
				return err
			}
		}
		if s.run != nil {
			runCtx, cancel := context.WithCancel(runBase)
			done := make(chan struct{})
			a.steps[i].cancel, a.steps[i].done = cancel, done
			go func() {
				defer close(done)
				if err := s.run(runCtx); err != nil && !errors.Is(err, context.Canceled) {
					select {
					case a.failed <- fmt.Errorf("run %s: %w", s.name, err):
					default:
					}
				}
			}()
		}
		a.started = i + 1
	}
	a.state.Store(int32(StateReady))
	a.log.Info("application started", "version", a.info.Version, "profile", a.info.Profile,
		"components", len(a.steps), "took", time.Since(t0).Round(time.Millisecond))
	return nil
}

// Stop stops everything in reverse order within ctx's deadline.
func (a *App) Stop(ctx context.Context) error {
	switch a.State() {
	case StateStopped, StateStopping, StateNew:
		return nil
	}
	return a.stop(ctx)
}

func (a *App) stop(ctx context.Context) error {
	a.state.Store(int32(StateStopping))
	a.log.Info("shutting down")
	var errs []error
	timedOut := false
	// In reverse order, each component is stopped completely, run loop
	// included, before the components it depends on: a worker's loop must not
	// outlive the database it polls. A component's Stop comes before its own
	// loop is cancelled, so Stop can drain gracefully.
	for i := a.started - 1; i >= 0; i-- {
		s := a.steps[i]
		if s.stop != nil {
			if err := s.stop(ctx); err != nil {
				errs = append(errs, fmt.Errorf("stop %s: %w", s.name, err))
			}
		}
		if s.cancel == nil {
			continue
		}
		s.cancel()
		if timedOut {
			continue // the deadline has passed: cancel the rest, wait for none
		}
		select {
		case <-s.done:
		case <-ctx.Done():
			timedOut = true
			errs = append(errs, fmt.Errorf("shutdown timed out waiting for %s to return from Run", s.name))
		}
	}
	a.state.Store(int32(StateStopped))
	a.log.Info("stopped")
	return errors.Join(errs...)
}

// Run starts the app, blocks until ctx is cancelled, a component fails, or
// SIGINT/SIGTERM arrives, then shuts down gracefully.
func (a *App) Run(ctx context.Context) error {
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := a.Start(ctx); err != nil {
		return err
	}
	go a.watchReloads(ctx)
	var cause error
	select {
	case <-ctx.Done():
		a.log.Info("signal received")
	case cause = <-a.failed:
		a.log.Error("component failed", "error", cause)
	}
	stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), a.shutdownTimeout)
	defer cancel()
	return errors.Join(cause, a.Stop(stopCtx))
}

// Run builds and runs the application, exiting the process with status 1 on
// failure. It is the usual main().
func Run(opts ...Option) {
	app, err := New(opts...)
	if err != nil {
		fmt.Fprintln(os.Stderr, "graft: startup failed:", err)
		os.Exit(1)
	}
	if done, err := app.toolMode(); done {
		if err != nil {
			fmt.Fprintln(os.Stderr, "graft:", err)
			os.Exit(1)
		}
		return
	}
	if err := app.Run(context.Background()); err != nil {
		app.log.Error("application exited with error", "error", err)
		os.Exit(1)
	}
}
