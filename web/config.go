package web

import "time"

// Config is the "server" configuration section. Defaults are production-safe:
// every timeout and size limit is on.
//
// WriteTimeout also bounds streaming responses; handlers that stream (SSE,
// downloads) should extend it with http.NewResponseController(w).SetWriteDeadline.
type Config struct {
	Host              string        `default:""`
	Port              int           `default:"8080" validate:"min=0,max=65535"` // 0 = random free port
	ReadHeaderTimeout time.Duration `default:"5s" validate:"min=1ms"`
	ReadTimeout       time.Duration `default:"30s" validate:"min=1ms"`
	WriteTimeout      time.Duration `default:"30s" validate:"min=1ms"`
	IdleTimeout       time.Duration `default:"120s" validate:"min=1ms"`
	MaxHeaderBytes    int           `default:"1048576" validate:"min=1024"`
	MaxBodyBytes      int64         `default:"1048576" validate:"min=1"`
	ShutdownDelay     time.Duration `default:"0s"` // wait after going unready, before closing listeners (load balancer drain)
	AccessLog         bool          `default:"true"`
	// ContextPath (server.context_path) is prepended to every application route,
	// e.g. "/myapp" turns GET /orders into GET /myapp/orders, in the API
	// descriptor and Graft Docs too. A leading "/" is added and a trailing one
	// dropped. Framework routes (/healthz, /readyz, /startupz, /metrics and
	// everything under /_graft, Graft Docs included) are not prefixed, so probes
	// and tooling keep their well-known paths. Empty (the default) adds nothing.
	ContextPath string
	Disabled    bool `default:"false"` // build the router but do not listen (tests call the handler in-process)
	// DocsSite configures Graft Docs (section "server.docs"): whether they are
	// served, the try-it console, the API collection download, descriptive
	// metadata and the login that can protect them.
	DocsSite DocsConfig `config:"docs"`
	// Compression gzips text-like responses of at least 1 KiB for clients that
	// accept it (see Compress). Off by default: a reverse proxy usually does it.
	Compression bool `default:"false"`
	// RequestTimeout is the handler deadline applied to every typed endpoint that
	// sets no Endpoint.Timeout of its own: past it the context ends and the caller
	// gets a 504, so a stalled dependency cannot hold requests open indefinitely.
	// 0 disables it. SSE and WebSocket endpoints are not affected.
	RequestTimeout time.Duration `default:"30s" validate:"min=0"`
}

// DefaultConfig returns the production-safe defaults used when no "server"
// section overrides them. Framework modules that run their own server (the
// actuator's management port) start from it.
func DefaultConfig() Config {
	return Config{
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 30 * time.Second, WriteTimeout: 30 * time.Second,
		IdleTimeout: 120 * time.Second, MaxHeaderBytes: 1 << 20, MaxBodyBytes: 1 << 20, AccessLog: true, DocsSite: DocsConfig{Collection: true, Secure: DocsSecure{SessionTTL: 8 * time.Hour}}, RequestTimeout: 30 * time.Second,
	}
}
