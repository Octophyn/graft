package shed

import (
	"github.com/Octophyn/graft/resilience"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Octophyn/graft/errs"
	"github.com/Octophyn/graft/web"
)

// Options tunes the load-shedding middleware.
type Options struct {
	// Status is the response when work is shed: 503 (default) or 429.
	Status int
	// RetryAfter is sent as the Retry-After header (default 1s).
	RetryAfter time.Duration
	// Exempt reports requests that must never be shed. The default exempts the
	// health, readiness and startup probes, /metrics and /_graft: a probe that
	// is shed makes the orchestrator kill an instance that is merely busy.
	Exempt func(*http.Request) bool
}

// DefaultExempt is the default Options.Exempt.
func DefaultExempt(r *http.Request) bool {
	p := r.URL.Path
	switch p {
	case "/healthz", "/readyz", "/startupz", "/metrics":
		return true
	}
	return strings.HasPrefix(p, "/_graft")
}

// Middleware protects the process from overload. Each request must take a token from
// the adaptive limiter; when the limit is reached the request is rejected at
// once with 503 (or 429) and a Retry-After header, before it can queue up and
// make every other request slow too. Install it with Router.Use so it sits
// inside request-id, tracing and logging (rejections are then visible there),
// or enable it from configuration (resilience.shed.enabled) with shed.Module.
func Middleware(l *resilience.AdaptiveLimiter, opts Options) web.Middleware {
	if opts.Status != http.StatusTooManyRequests {
		opts.Status = http.StatusServiceUnavailable
	}
	if opts.RetryAfter <= 0 {
		opts.RetryAfter = time.Second
	}
	if opts.Exempt == nil {
		opts.Exempt = DefaultExempt
	}
	retryAfter := strconv.Itoa(max(1, int(opts.RetryAfter.Round(time.Second)/time.Second)))
	shed := resilience.ErrOverloaded
	if opts.Status == http.StatusTooManyRequests {
		shed = errs.TooManyRequests(resilience.ErrOverloaded.Code, resilience.ErrOverloaded.Message)
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if opts.Exempt(r) {
				next.ServeHTTP(w, r)
				return
			}
			tok, ok := l.Acquire()
			if !ok {
				w.Header().Set("Retry-After", retryAfter)
				web.WriteError(w, r, shed.With("limit", l.Limit()))
				return
			}
			rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
			defer func() {
				// 429/503/504 from inside the handler mean something downstream is struggling.
				tok.Release(rec.status == http.StatusTooManyRequests || rec.status == http.StatusServiceUnavailable || rec.status == http.StatusGatewayTimeout)
			}()
			next.ServeHTTP(rec, r)
		})
	}
}

// Isolate is a bulkhead for a group of routes: at most MaxConcurrent requests
// run at once; the rest wait up to MaxWait and are then rejected with 503.
//
//	api.Use(resilience.Isolate(reportsBulkhead)) // heavy reports cannot starve the rest
func Isolate(b *resilience.Bulkhead) web.Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			release, err := b.Acquire(r.Context())
			if err != nil {
				w.Header().Set("Retry-After", "1")
				web.WriteError(w, r, err)
				return
			}
			defer release()
			next.ServeHTTP(w, r)
		})
	}
}

// statusRecorder remembers the status for the limiter. Unwrap keeps
// http.ResponseController (flush, deadlines) working.
type statusRecorder struct {
	http.ResponseWriter
	status int
	wrote  bool
}

func (s *statusRecorder) WriteHeader(code int) {
	if !s.wrote {
		s.status, s.wrote = code, true
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusRecorder) Write(b []byte) (int, error) {
	s.wrote = true
	return s.ResponseWriter.Write(b)
}

func (s *statusRecorder) Unwrap() http.ResponseWriter { return s.ResponseWriter }
