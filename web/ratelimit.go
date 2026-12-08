package web

import (
	"math"
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/Octophyn/graft/errs"
)

// RateLimitSpec is a per-endpoint request limit, declared with PerSecond,
// PerMinute or PerHour:
//
//	web.Post(r, "/login", web.Endpoint[LoginReq, Token]{Public: true,
//	    RateLimit: web.PerMinute(5), ...})
//
// It is a token bucket per caller: Rate requests per second on average, up to
// Burst at once. A caller is the authenticated identity when there is one,
// otherwise the client IP (ByIP counts by IP always). Past the limit the
// answer is 429 RATE_LIMITED with Retry-After. The security module enforces
// it, with its client-IP rules (security.rate_limit.trust_proxy_header and
// proxy_hops); without it, web enforces it by the connection's address. The
// limit is per instance: N replicas allow N times as much.
type RateLimitSpec struct {
	Rate  float64 // requests per second, on average
	Burst int     // requests allowed at once
	ByIP  bool    // count by client IP even for authenticated callers
	label string
}

// PerSecond allows n requests per second per caller, n at once.
func PerSecond(n int) *RateLimitSpec { return perPeriod(n, time.Second, "second") }

// PerMinute allows n requests per minute per caller, n at once.
func PerMinute(n int) *RateLimitSpec { return perPeriod(n, time.Minute, "minute") }

// PerHour allows n requests per hour per caller, n at once.
func PerHour(n int) *RateLimitSpec { return perPeriod(n, time.Hour, "hour") }

func perPeriod(n int, d time.Duration, unit string) *RateLimitSpec {
	if n < 1 {
		panic("web: a rate limit needs at least 1 request per " + unit)
	}
	return &RateLimitSpec{Rate: float64(n) / d.Seconds(), Burst: n, label: strconv.Itoa(n) + " per " + unit}
}

// WithBurst returns a copy allowing b requests at once (the average rate is
// unchanged).
func (s *RateLimitSpec) WithBurst(b int) *RateLimitSpec {
	if b < 1 {
		panic("web: a rate limit burst must be at least 1")
	}
	c := *s
	c.Burst = b
	return &c
}

// CountByIP returns a copy that counts by client IP even when the caller is
// authenticated (for endpoints where one account must not lock out others,
// or where identities are cheap to create).
func (s *RateLimitSpec) CountByIP() *RateLimitSpec { c := *s; c.ByIP = true; return &c }

// String describes the limit for the docs, e.g. "5 per minute, burst 5, per caller".
func (s *RateLimitSpec) String() string {
	label := s.label
	if label == "" {
		label = strconv.FormatFloat(s.Rate, 'g', 4, 64) + " per second"
	}
	by := "per caller"
	if s.ByIP {
		by = "per client IP"
	}
	return label + ", burst " + strconv.Itoa(s.Burst) + ", " + by
}

// RateLimit is Endpoint.RateLimit for Handle.
func RateLimit(s *RateLimitSpec) EndpointOption { return func(m *endpointMeta) { m.rateLimit = s } }

// ErrRateLimited is the refusal past a rate limit (429, retryable).
var ErrRateLimited = errs.TooManyRequests("RATE_LIMITED", "too many requests; slow down")

// RateLimitedError is ErrRateLimited with a Retry-After header, for guards
// that enforce Endpoint.RateLimit.
//
// Internal: for the security module; not part of the stable API.
func RateLimitedError(wait time.Duration) error {
	secs := max(1, int(math.Ceil(wait.Seconds())))
	return headeredError{ErrRateLimited, http.Header{"Retry-After": {strconv.Itoa(secs)}}}
}

// headeredError is an *errs.Error that also sets response headers; WriteError
// honours Headers().
type headeredError struct {
	err *errs.Error
	h   http.Header
}

func (e headeredError) Error() string        { return e.err.Error() }
func (e headeredError) Unwrap() error        { return e.err }
func (e headeredError) Headers() http.Header { return e.h }

// localLimiter enforces an endpoint's RateLimit when no guard is installed,
// by the connection's address (no proxy headers are trusted without the
// security module's configuration).
type localLimiter struct {
	spec *RateLimitSpec
	mu   sync.Mutex
	b    map[string]*tokenBucket
	ops  int
}

type tokenBucket struct {
	tokens float64
	last   time.Time
}

func (l *localLimiter) allow(r *http.Request) (bool, time.Duration) {
	key, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		key = r.RemoteAddr
	}
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.b == nil {
		l.b = map[string]*tokenBucket{}
	}
	burst := float64(l.spec.Burst)
	if l.ops++; l.ops%1024 == 0 {
		for k, b := range l.b {
			if b.tokens+now.Sub(b.last).Seconds()*l.spec.Rate >= burst {
				delete(l.b, k) // refilled: an idle client
			}
		}
	}
	b := l.b[key]
	if b == nil {
		if len(l.b) >= 100_000 {
			key = "\x00overflow" // bounded memory under a flood of addresses
			b = l.b[key]
		}
		if b == nil {
			b = &tokenBucket{tokens: burst, last: now}
			l.b[key] = b
		}
	}
	b.tokens = math.Min(burst, b.tokens+now.Sub(b.last).Seconds()*l.spec.Rate)
	b.last = now
	if b.tokens >= 1 {
		b.tokens--
		return true, 0
	}
	return false, time.Duration((1 - b.tokens) / l.spec.Rate * float64(time.Second))
}
