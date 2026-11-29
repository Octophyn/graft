// Package httpclient is Graft's outbound HTTP client: net/http with the things
// every service ends up writing by hand and getting subtly wrong.
//
//   - Retries, for idempotent requests only, with exponential backoff and
//     jitter, honouring Retry-After, bounded by a retry budget so a failing
//     dependency is not hit with extra traffic, and only when the request body
//     can be replayed.
//   - A circuit breaker per endpoint, so a dead dependency fails fast.
//   - Per-attempt and overall timeouts.
//   - Several base URLs with round-robin load balancing and failover.
//   - Tracing: a client span per attempt, with the W3C trace context and the
//     inbound request id forwarded to the callee.
//   - Metrics, typed JSON helpers, a response size limit, and an optional guard
//     against connecting to private addresses.
//
// A Client is safe for concurrent use. Create one per dependency and keep it.
package httpclient

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/Octophyn/graft/resilience"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/errs"
)

// ErrCircuitOpen is returned when every endpoint's circuit is open: the call
// was not attempted. It is an *errs.Error, so returning it from an endpoint
// handler produces a 503 failure envelope.
var ErrCircuitOpen = errs.Unavailable("UPSTREAM_UNAVAILABLE", "a dependency is unavailable; the call was not attempted")

// Option customises a client.
type Option func(*options)

type options struct {
	cfg            Config
	baseURLs       []string
	headers        http.Header
	userAgent      string
	retryUnsafe    bool
	transport      http.RoundTripper
	disableBreaker bool
	tenantHeader   string // forward the tenant of the calling context under this header
}

// ForwardTenant sends the tenant of the calling context to the callee in the
// named header (the one its tenancy module reads, "X-Tenant" by default), unless
// the request already sets it. It is opt-in per client because a tenant id is
// information: forward it only to services you run, never to third parties.
func ForwardTenant(header string) Option { return func(o *options) { o.tenantHeader = header } }

// BaseURL sets the endpoint(s) relative request paths are resolved against.
// With several, requests are spread round-robin, and a retry goes to the next
// endpoint.
func BaseURL(urls ...string) Option { return func(o *options) { o.baseURLs = urls } }

// Timeout bounds a whole call including retries.
func Timeout(d time.Duration) Option { return func(o *options) { o.cfg.Timeout = d } }

// AttemptTimeout bounds each try.
func AttemptTimeout(d time.Duration) Option { return func(o *options) { o.cfg.AttemptTimeout = d } }

// Retries sets how many times a failed idempotent call is retried (0 disables).
func Retries(n int) Option { return func(o *options) { o.cfg.Retries = n } }

// Backoff sets the retry backoff bounds.
func Backoff(base, max time.Duration) Option {
	return func(o *options) { o.cfg.BackoffBase, o.cfg.BackoffMax = base, max }
}

// RetryBudget sets the fraction of calls that may be retries (0 disables retries
// beyond the small floor).
func RetryBudget(ratio float64) Option { return func(o *options) { o.cfg.RetryBudget = ratio } }

// RetryUnsafe also retries POST/PATCH requests that carry no Idempotency-Key.
// Only enable it when the receiving API deduplicates by other means.
func RetryUnsafe() Option { return func(o *options) { o.retryUnsafe = true } }

// Breaker sets the breaker: failures consecutive failures open the circuit for
// cooldown. 0 failures disables it.
func Breaker(failures int, cooldown time.Duration) Option {
	return func(o *options) { o.cfg.BreakerFailures, o.cfg.BreakerCooldown = failures, cooldown }
}

// Header adds a header sent on every request (unless the request sets it).
func Header(k, v string) Option {
	return func(o *options) {
		if o.headers == nil {
			o.headers = http.Header{}
		}
		o.headers.Set(k, v)
	}
}

// UserAgent sets the User-Agent (default "graft-httpclient/<name>").
func UserAgent(ua string) Option { return func(o *options) { o.userAgent = ua } }

// MaxResponseBytes bounds what the typed helpers will read.
func MaxResponseBytes(n int64) Option { return func(o *options) { o.cfg.MaxResponseBytes = n } }

// BlockPrivateNetworks refuses connections to private and local addresses.
func BlockPrivateNetworks() Option { return func(o *options) { o.cfg.BlockPrivateNetworks = true } }

// Transport replaces the default pooled transport (tests, custom TLS, proxies).
func Transport(rt http.RoundTripper) Option { return func(o *options) { o.transport = rt } }

// Client is a resilient HTTP client for one dependency.
type Client struct {
	name   string
	o      options
	eps    []*endpoint
	rr     atomic.Uint64
	hosts  sync.Map // host -> *resilience.Breaker, for requests with absolute URLs
	hc     *http.Client
	budget *resilience.RetryBudget
	m      *clientMetrics

	now   func() time.Time
	sleep func(ctx context.Context, d time.Duration) error
	rnd   func() float64
}

type endpoint struct {
	base *url.URL
	br   *resilience.Breaker
}

// New builds a client. cfg supplies the defaults; options override them.
func New(name string, cfg Config, opts ...Option) (*Client, error) {
	o := options{cfg: cfg}
	for _, opt := range opts {
		opt(&o)
	}
	c := &Client{name: name, o: o, now: time.Now, sleep: sleepCtx, rnd: rand.Float64, m: newClientMetrics()}
	for _, raw := range o.baseURLs {
		u, err := url.Parse(raw)
		if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
			return nil, fmt.Errorf("httpclient %q: base URL %q must be an absolute http(s) URL", name, raw)
		}
		c.eps = append(c.eps, &endpoint{base: u, br: c.newBreaker()})
	}
	if o.cfg.RetryBudget > 0 || o.cfg.Retries > 0 {
		c.budget = &resilience.RetryBudget{Ratio: o.cfg.RetryBudget, MinPerSec: 1, Clock: func() time.Time { return c.now() }}
	}
	rt := o.transport
	if rt == nil {
		rt = defaultTransport(o.cfg.BlockPrivateNetworks)
	}
	c.hc = &http.Client{Transport: rt, CheckRedirect: func(_ *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return errors.New("httpclient: stopped after 10 redirects")
		}
		return nil
	}}
	return c, nil
}

func (c *Client) newBreaker() *resilience.Breaker {
	return resilience.NewBreaker(resilience.BreakerConfig{Failures: c.o.cfg.BreakerFailures, Cooldown: c.o.cfg.BreakerCooldown,
		Clock: func() time.Time { return c.now() }})
}

func defaultTransport(blockPrivate bool) *http.Transport {
	dialer := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
	proxy := http.ProxyFromEnvironment
	if blockPrivate {
		dialer = guardedDialer()
		// The guard checks the address this process connects to. Through a proxy that
		// is the proxy's address, and the destination is resolved and reached by the
		// proxy where the guard cannot see it: HTTP_PROXY would switch the protection
		// off. A client that must not reach private networks does not use one.
		proxy = nil
	}
	return &http.Transport{
		Proxy:                 proxy,
		DialContext:           dialer.DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		MaxIdleConnsPerHost:   20, // net/http's default of 2 forces constant reconnects under any real load
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: time.Second,
	}
}

// HTTPClient returns a standard *http.Client whose requests get the same
// retries, breaker, tracing and metrics: hand it to libraries that want one.
// (Requests must carry absolute URLs.)
func (c *Client) HTTPClient() *http.Client {
	return &http.Client{Transport: roundTripper{c}, CheckRedirect: c.hc.CheckRedirect}
}

type roundTripper struct{ c *Client }

func (r roundTripper) RoundTrip(req *http.Request) (*http.Response, error) { return r.c.doOnce(req) }

// doOnce is Do without redirect following (the std client above handles redirects).
func (c *Client) doOnce(req *http.Request) (*http.Response, error) { return c.send(req, false) }

// NewRequest builds a request for a path relative to the client's base URL
// (or an absolute URL). body may be nil, an io.Reader, []byte, string, or any
// value, which is sent as JSON.
func (c *Client) NewRequest(ctx context.Context, method, target string, body any) (*http.Request, error) {
	var rd io.Reader
	contentType := ""
	switch b := body.(type) {
	case nil:
	case io.Reader:
		rd = b
	case []byte:
		rd = bytes.NewReader(b)
	case string:
		rd = strings.NewReader(b)
	default:
		enc, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("httpclient: encoding request body: %w", err)
		}
		rd, contentType = bytes.NewReader(enc), "application/json"
	}
	u, err := url.Parse(target)
	if err != nil {
		return nil, err
	}
	// NewRequest validates and sets GetBody (which makes the body replayable for
	// retries); swap in the possibly relative URL afterwards.
	req, err := http.NewRequestWithContext(ctx, method, "http://placeholder.invalid/", rd)
	if err != nil {
		return nil, err
	}
	req.URL, req.Host = u, ""
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	return req, nil
}

// Do sends the request with retries, circuit breaking, tracing and metrics.
// The caller must close the response body. Redirects are followed.
func (c *Client) Do(req *http.Request) (*http.Response, error) { return c.send(req, true) }

func (c *Client) send(req *http.Request, followRedirects bool) (*http.Response, error) {
	ctx := req.Context()
	var cancelTotal context.CancelFunc
	if c.o.cfg.Timeout > 0 {
		ctx, cancelTotal = context.WithTimeout(ctx, c.o.cfg.Timeout)
	}
	resp, err := c.run(ctx, req, followRedirects)
	if err != nil {
		if cancelTotal != nil {
			cancelTotal()
		}
		return nil, err
	}
	if cancelTotal != nil {
		resp.Body = &cancelBody{resp.Body, cancelTotal}
	}
	return resp, nil
}

// cancelBody releases a timeout's context when the caller closes the body: the
// context must outlive Do, because the body is still being read.
type cancelBody struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (b *cancelBody) Close() error { err := b.ReadCloser.Close(); b.cancel(); return err }

func (c *Client) run(ctx context.Context, req *http.Request, follow bool) (*http.Response, error) {
	relative := req.URL.Host == ""
	if relative && len(c.eps) == 0 {
		return nil, fmt.Errorf("httpclient %q: relative URL %q but no base URL is configured", c.name, req.URL)
	}
	replayable := req.Body == nil || req.Body == http.NoBody || req.GetBody != nil
	canRetry := c.o.cfg.Retries > 0 && replayable && c.idempotent(req)
	maxAttempts := 1
	if canRetry {
		maxAttempts += c.o.cfg.Retries
	}
	c.budget.Deposit()

	for attempt := 0; ; attempt++ {
		ep, permit, ok := c.pick(req, relative)
		if !ok {
			c.m.circuitRejected()
			return nil, ErrCircuitOpen
		}
		resp, err := c.attempt(ctx, req, ep, permit, attempt, follow)

		retry := canRetry && attempt+1 < maxAttempts && c.worthRetrying(ctx, resp, err)
		if retry && !c.budget.Withdraw() {
			c.m.retryDenied()
			retry = false
		}
		var delay time.Duration
		if retry {
			delay = c.backoff(attempt)
			if resp != nil {
				if ra := retryAfter(resp, c.now()); ra > delay {
					delay = min(ra, 30*time.Second)
				}
			}
			if dl, has := ctx.Deadline(); has && time.Until(dl) < delay {
				retry = false // waiting would outlast the caller's deadline
			}
		}
		if !retry {
			return resp, err
		}
		if resp != nil {
			io.CopyN(io.Discard, resp.Body, 4096) // let the connection be reused
			resp.Body.Close()
		}
		c.m.retried()
		if err := c.sleep(ctx, delay); err != nil {
			return nil, err
		}
	}
}

// pick chooses the endpoint for an attempt: round-robin over endpoints whose
// circuit allows a call. Requests with absolute URLs use a per-host breaker.
func (c *Client) pick(req *http.Request, relative bool) (*endpoint, resilience.Permit, bool) {
	if !relative {
		v, _ := c.hosts.LoadOrStore(req.URL.Host, c.newBreaker())
		p, ok := v.(*resilience.Breaker).Allow()
		return nil, p, ok
	}
	n := len(c.eps)
	start := int(c.rr.Add(1)-1) % n
	for i := 0; i < n; i++ {
		ep := c.eps[(start+i)%n]
		if p, ok := ep.br.Allow(); ok {
			return ep, p, true
		}
	}
	return nil, resilience.Permit{}, false
}

func (c *Client) attempt(ctx context.Context, req *http.Request, ep *endpoint, br resilience.Permit, attempt int, follow bool) (*http.Response, error) {
	actx, cancel := ctx, context.CancelFunc(func() {})
	if c.o.cfg.AttemptTimeout > 0 {
		actx, cancel = context.WithTimeout(ctx, c.o.cfg.AttemptTimeout)
	}
	r := req.Clone(actx)
	if ep != nil {
		r.URL = resolve(ep.base, req.URL)
		r.Host = ""
	}
	if attempt > 0 && req.GetBody != nil {
		body, err := req.GetBody()
		if err != nil {
			cancel()
			br.Release()
			return nil, fmt.Errorf("httpclient: replaying the request body: %w", err)
		}
		r.Body = body
	}

	host := r.URL.Host
	sctx, span := graft.StartSpan(actx, graft.SpanClient, r.Method+" "+host,
		graft.StringAttr("http.request.method", r.Method), graft.StringAttr("server.address", host),
		graft.StringAttr("url.full", redact(r.URL)), graft.IntAttr("http.request.resend_count", attempt))
	r = r.WithContext(sctx)
	for k, v := range graft.InjectContext(sctx) { // W3C trace context to the callee
		r.Header.Set(k, v)
	}
	if rid := graft.RequestID(ctx); rid != "" && r.Header.Get("X-Request-Id") == "" {
		r.Header.Set("X-Request-Id", rid) // the callee's logs correlate with ours
	}
	if c.o.tenantHeader != "" && r.Header.Get(c.o.tenantHeader) == "" {
		if t := graft.TenantFrom(ctx); t != "" {
			r.Header.Set(c.o.tenantHeader, t)
		}
	}
	for k, vs := range c.o.headers {
		if r.Header.Get(k) == "" {
			r.Header[k] = vs
		}
	}
	if r.Header.Get("User-Agent") == "" {
		ua := c.o.userAgent
		if ua == "" {
			ua = "graft-httpclient/" + c.name
		}
		r.Header.Set("User-Agent", ua)
	}

	start := c.now()
	var resp *http.Response
	var err error
	if follow {
		resp, err = c.hc.Do(r)
	} else {
		resp, err = c.hc.Transport.RoundTrip(r)
	}
	elapsed := c.now().Sub(start)

	status := 0
	if resp != nil {
		status = resp.StatusCode
		resp.Body = &cancelBody{resp.Body, cancel}
	} else {
		cancel()
	}
	// Judge the dependency, not the caller: a call the caller cancelled says nothing about it.
	switch {
	case err != nil && ctx.Err() != nil:
		br.Release()
	case err != nil || isServerFailure(status):
		br.Record(false)
	default:
		br.Record(true)
	}
	c.m.record(r.Method, host, status, err, elapsed)
	span.SetAttrs(graft.IntAttr("http.response.status_code", status))
	switch {
	case err != nil:
		span.End(err)
	case status >= 500:
		span.End(fmt.Errorf("HTTP %d", status))
	default:
		span.End(nil)
	}
	return resp, err
}

func isServerFailure(status int) bool {
	return status == 500 || status == 502 || status == 503 || status == 504
}

func (c *Client) idempotent(req *http.Request) bool {
	switch req.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions, http.MethodPut, http.MethodDelete, http.MethodTrace:
		return true
	}
	return c.o.retryUnsafe || req.Header.Get("Idempotency-Key") != ""
}

// worthRetrying decides from the outcome of an attempt.
func (c *Client) worthRetrying(ctx context.Context, resp *http.Response, err error) bool {
	if err != nil {
		if ctx.Err() != nil {
			return false // the caller gave up (or its deadline passed)
		}
		var blocked *blockedError
		var unknownAuth x509.UnknownAuthorityError
		var certInvalid x509.CertificateInvalidError
		var hostErr x509.HostnameError
		if errors.As(err, &blocked) || errors.As(err, &unknownAuth) || errors.As(err, &certInvalid) || errors.As(err, &hostErr) {
			return false // retrying cannot fix a policy or certificate problem
		}
		return true // connection refused, reset, timeout...
	}
	switch resp.StatusCode {
	case http.StatusTooManyRequests, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	}
	return false
}

// backoff: base * 2^attempt, capped, with ±20% jitter.
func (c *Client) backoff(attempt int) time.Duration {
	return resilience.BackoffConfig{Base: c.o.cfg.BackoffBase, Max: c.o.cfg.BackoffMax, Jitter: 0.2, Rand: c.rnd}.Delay(attempt)
}

// retryAfter reads Retry-After (seconds or an HTTP date).
func retryAfter(resp *http.Response, now time.Time) time.Duration {
	v := resp.Header.Get("Retry-After")
	if v == "" {
		return 0
	}
	if secs, err := strconv.Atoi(v); err == nil && secs >= 0 {
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil {
		return max(0, t.Sub(now))
	}
	return 0
}

// resolve joins a request path onto an endpoint's base URL.
func resolve(base, rel *url.URL) *url.URL {
	u := *base
	u.Path = path.Join(base.Path, rel.Path)
	if strings.HasSuffix(rel.Path, "/") && !strings.HasSuffix(u.Path, "/") {
		u.Path += "/"
	}
	u.RawPath, u.RawQuery, u.Fragment = "", rel.RawQuery, ""
	return &u
}

// redact drops credentials and query strings from a URL before it goes into a
// span: query strings often hold tokens.
func redact(u *url.URL) string {
	c := *u
	c.User, c.RawQuery, c.Fragment = nil, "", ""
	return c.String()
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// blockedError is returned by the guarded dialer.
type blockedError struct{ ip string }

func (e *blockedError) Error() string {
	return fmt.Sprintf("httpclient: %s is a private or local address and this client blocks them", e.ip)
}

func parseAddr(s string) (netip.Addr, error) { return netip.ParseAddr(s) }
