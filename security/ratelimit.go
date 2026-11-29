package security

import (
	"math"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Octophyn/graft/errs"
	"github.com/Octophyn/graft/web"
)

// Limiter is an in-memory token bucket per key. It is per instance: with N
// replicas the effective limit is N times higher; use it to blunt abuse, and
// a shared store (Redis) for exact global quotas.
type Limiter struct {
	rate  float64 // tokens per second
	burst float64
	now   func() time.Time

	mu      sync.Mutex
	buckets map[string]*bucket
	ops     int
}

type bucket struct {
	tokens float64
	last   time.Time
}

const maxBuckets = 100_000

// NewLimiter returns a limiter allowing rate requests per second per key with
// bursts up to burst.
func NewLimiter(rate float64, burst int) *Limiter {
	return &Limiter{rate: rate, burst: float64(burst), now: time.Now, buckets: map[string]*bucket{}}
}

// Allow spends a token for key. When it refuses, retryAfter says when to retry.
func (l *Limiter) Allow(key string) (ok bool, retryAfter time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	if l.ops++; l.ops%1024 == 0 {
		l.sweep(now)
	}
	b := l.buckets[key]
	if b == nil {
		if len(l.buckets) >= maxBuckets {
			// Memory is bounded: under a flood of distinct keys, unknown keys
			// share one bucket instead of growing the map without limit.
			key = "\x00overflow"
			b = l.buckets[key]
		}
		if b == nil {
			b = &bucket{tokens: l.burst, last: now}
			l.buckets[key] = b
		}
	}
	b.tokens = math.Min(l.burst, b.tokens+now.Sub(b.last).Seconds()*l.rate)
	b.last = now
	if b.tokens >= 1 {
		b.tokens--
		return true, 0
	}
	return false, time.Duration((1 - b.tokens) / l.rate * float64(time.Second))
}

// sweep drops buckets that have refilled completely (idle clients).
func (l *Limiter) sweep(now time.Time) {
	for k, b := range l.buckets {
		if b.tokens+now.Sub(b.last).Seconds()*l.rate >= l.burst {
			delete(l.buckets, k)
		}
	}
}

// headerError is an *errs.Error that also sets response headers
// (Retry-After, WWW-Authenticate); web.WriteError honours Headers().
type headerError struct {
	err *errs.Error
	h   http.Header
}

func (e headerError) Error() string        { return e.err.Error() }
func (e headerError) Unwrap() error        { return e.err }
func (e headerError) Headers() http.Header { return e.h }

var errRateLimited = errs.TooManyRequests("RATE_LIMITED", "too many requests; slow down")

// RateLimit returns middleware applying the limiter per client IP.
func RateLimit(c RateLimitConfig) web.Middleware {
	l := NewLimiter(c.RequestsPerSecond, c.Burst)
	hops := max(c.ProxyHops, 1) // a RateLimitConfig built in code, not loaded, has no default
	exempt := map[string]bool{}
	for _, p := range c.ExemptPaths {
		exempt[p] = true
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if exempt[r.URL.Path] {
				next.ServeHTTP(w, r)
				return
			}
			if ok, wait := l.Allow(rateKey(clientIP(r, c.TrustProxyHeader, hops))); !ok {
				secs := max(1, int(math.Ceil(wait.Seconds())))
				web.WriteError(w, r, headerError{errRateLimited, http.Header{"Retry-After": {strconv.Itoa(secs)}}})
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// clientIP is the address requests are rate limited and audited by.
//
// With trustProxy it reads X-Forwarded-For, but not the way that is easy and
// wrong: the leftmost entry is whatever the client sent (a proxy appends to the
// header, it does not replace it), so trusting it lets anyone pick their own
// identity. The entry to trust is the one the nearest trusted proxy added, which
// is hops entries from the right (1 behind a single proxy). An entry that is not
// an IP address, or a header with too few entries, falls back to the connection's
// own address.
func clientIP(r *http.Request, trustProxy bool, hops int) string {
	if trustProxy {
		if parts := strings.Split(strings.Join(r.Header.Values("X-Forwarded-For"), ","), ","); hops >= 1 && len(parts) >= hops {
			if ip, err := netip.ParseAddr(strings.TrimSpace(parts[len(parts)-hops])); err == nil {
				return ip.Unmap().String()
			}
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		return ip.Unmap().String()
	}
	return host
}

// rateKey is what a client is counted as. An IPv6 client usually controls a whole
// /64, so counting each address separately would let it dodge the limit by
// rotating addresses: all of a /64 is one client.
func rateKey(ip string) string {
	addr, err := netip.ParseAddr(ip)
	if err != nil || addr.Is4() {
		return ip
	}
	p, err := addr.Prefix(64)
	if err != nil {
		return ip
	}
	return p.String()
}
