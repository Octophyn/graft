package actuator

import (
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Octophyn/graft/web"
)

// HTTP returns middleware recording request metrics:
//
//	http_server_requests_total{method,route,status}
//	http_server_request_duration_seconds{method,route,status}   (histogram)
//	http_server_active_requests                                  (gauge)
//	http_server_deprecated_requests_total{method,route}          (calls to deprecated endpoints)
//
// route is the matched route pattern ("/users/{id}"), never the raw path, so
// label cardinality is bounded by the number of routes. Steady-state updates
// allocate nothing per request.
func (m *Metrics) HTTP() web.Middleware {
	total := m.Counter("http_server_requests_total", "HTTP requests handled.", "method", "route", "status")
	dur := m.Histogram("http_server_request_duration_seconds", "HTTP request latency in seconds.", nil, "method", "route", "status")
	deprecated := m.Counter("http_server_deprecated_requests_total", "HTTP requests to deprecated endpoints (those answering with a Deprecation header).", "method", "route")
	active := m.Gauge("http_server_active_requests", "HTTP requests currently being handled.").With()

	type key struct {
		method, route string
		status        int
	}
	type pair struct {
		c *Counter
		h *Histogram
	}
	var mu sync.RWMutex // a plain map: struct keys do not allocate, unlike sync.Map's interface keys
	cache := map[key]pair{}
	depCache := map[[2]string]*Counter{}

	record := func(r *http.Request, pattern string, status int, d time.Duration, dep bool) {
		route := "unmatched"
		if pattern == "" {
			pattern = r.Pattern
		}
		if p := pattern; p != "" && p != "/" { // "/" is the framework's 404/405 fallback
			if _, path, ok := strings.Cut(p, " "); ok {
				route = path
			} else {
				route = p
			}
		}
		k := key{r.Method, route, status}
		mu.RLock()
		p, ok := cache[k]
		mu.RUnlock()
		if !ok {
			s := strconv.Itoa(status)
			p = pair{total.With(r.Method, route, s), dur.With(r.Method, route, s)}
			mu.Lock()
			cache[k] = p
			mu.Unlock()
		}
		p.c.Inc()
		p.h.Observe(d.Seconds())
		if dep {
			dk := [2]string{r.Method, route}
			mu.RLock()
			c, ok := depCache[dk]
			mu.RUnlock()
			if !ok {
				c = deprecated.With(r.Method, route)
				mu.Lock()
				depCache[dk] = c
				mu.Unlock()
			}
			c.Inc()
		}
	}

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start := time.Now()
			rec := recorderPool.Get().(*statusRecorder)
			*rec = statusRecorder{ResponseWriter: w}
			active.Inc()
			finished := false
			defer func() {
				active.Dec()
				status := rec.status
				switch {
				case !finished: // the handler panicked; an outer Recover turns it into a 500
					status = http.StatusInternalServerError
				case status == 0:
					status = http.StatusOK
				}
				record(r, rec.route, status, time.Since(start), rec.ResponseWriter.Header().Get("Deprecation") != "")
				rec.ResponseWriter = nil
				recorderPool.Put(rec)
			}()
			next.ServeHTTP(rec, r)
			finished = true
		})
	}
}

var recorderPool = sync.Pool{New: func() any { return new(statusRecorder) }}

type statusRecorder struct {
	http.ResponseWriter
	status int
	route  string // recorded by the router (web.RouteRecorder)
}

// RecordRoute implements web.RouteRecorder.
func (s *statusRecorder) RecordRoute(pattern string) { s.route = pattern }

func (s *statusRecorder) WriteHeader(code int) {
	if s.status == 0 {
		s.status = code
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusRecorder) Write(b []byte) (int, error) {
	if s.status == 0 {
		s.status = http.StatusOK
	}
	return s.ResponseWriter.Write(b)
}

func (s *statusRecorder) Flush() {
	if f, ok := s.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (s *statusRecorder) Unwrap() http.ResponseWriter { return s.ResponseWriter }
