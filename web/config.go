package web

import "time"

// Config is the "server" configuration section. Defaults are production-safe:
// every timeout and size limit is on.
//
// WriteTimeout also bounds streaming responses; handlers that stream (SSE,
// downloads) should extend it with http.NewResponseController(w).SetWriteDeadline.
type Config struct {
	// Host is the address to listen on; empty listens on every interface.
	Host string `default:""`
	Port int    `default:"8080" validate:"min=0,max=65535"` // 0 = random free port
	// ReadHeaderTimeout bounds reading a request's headers (slow-client
	// protection).
	ReadHeaderTimeout time.Duration `default:"5s" validate:"min=1ms"`
	// ReadTimeout bounds reading a whole request, body included. While a streamed
	// upload (web.Multipart) is read it acts as an idle timeout instead.
	ReadTimeout time.Duration `default:"30s" validate:"min=1ms"`
	// WriteTimeout bounds writing a response, streaming ones included; a
	// handler that streams extends it with
	// http.NewResponseController(w).SetWriteDeadline.
	WriteTimeout time.Duration `default:"30s" validate:"min=1ms"`
	// IdleTimeout is how long a keep-alive connection may wait for its next
	// request.
	IdleTimeout time.Duration `default:"120s" validate:"min=1ms"`
	// MaxHeaderBytes caps the size of a request's headers.
	MaxHeaderBytes int `default:"1048576" validate:"min=1024"`
	// MaxBodyBytes caps a request body; an endpoint's MaxBodyBytes replaces it for
	// that endpoint. Past it the request is answered 413 PAYLOAD_TOO_LARGE.
	MaxBodyBytes  int64         `default:"1048576" validate:"min=1"`
	ShutdownDelay time.Duration `default:"0s"` // wait after going unready, before closing listeners (load balancer drain)
	// AccessLog writes one log line per request (method, path without the query,
	// status, duration).
	AccessLog bool `default:"true"`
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
	// MaxConnections caps the TCP connections the server holds open at once,
	// across every endpoint. Past it, new connections wait in the kernel's
	// accept queue until one closes, so a flood slows the server down instead
	// of exhausting its file descriptors and memory. 0 means unlimited. (SSE
	// and WebSocket endpoints also have their own MaxConnections.)
	MaxConnections int `config:"max_connections" default:"10000" validate:"min=0"`
	// HSTS sends Strict-Transport-Security on responses to HTTPS requests
	// (TLS in the application, or X-Forwarded-Proto: https from a proxy).
	HSTS HSTSConfig `config:"hsts"`
}

// HSTSConfig is the "server.hsts" section. Off by default: once a browser has
// seen the header it refuses plain HTTP to the host for max_age, so turn it
// on only when every page (and, with include_subdomains, every subdomain) is
// served over HTTPS.
type HSTSConfig struct {
	// Enabled sends Strict-Transport-Security on HTTPS responses. Turn it on only
	// when the whole site is served over HTTPS: browsers remember it for max_age.
	Enabled bool `default:"false"`
	// MaxAge is how long browsers remember to use HTTPS only (default one year).
	MaxAge time.Duration `config:"max_age" default:"8760h" validate:"min=0"`
	// IncludeSubdomains applies the policy to every subdomain too.
	IncludeSubdomains bool `config:"include_subdomains" default:"false"`
	// Preload asks to be in the browsers' built-in HTTPS-only list (submit
	// the domain at hstspreload.org; it needs a max age of at least a year and
	// include_subdomains).
	Preload bool `default:"false"`
}

// DefaultConfig returns the production-safe defaults used when no "server"
// section overrides them. Framework modules that run their own server (the
// actuator's management port) start from it.
func DefaultConfig() Config {
	return Config{
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 30 * time.Second, WriteTimeout: 30 * time.Second,
		IdleTimeout: 120 * time.Second, MaxHeaderBytes: 1 << 20, MaxBodyBytes: 1 << 20, AccessLog: true, MaxConnections: 10000, HSTS: HSTSConfig{MaxAge: 8760 * time.Hour}, DocsSite: DocsConfig{Collection: true, Secure: DocsSecure{SessionTTL: 8 * time.Hour}}, RequestTimeout: 30 * time.Second,
	}
}
