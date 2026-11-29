package security

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/Octophyn/graft/web"
)

// CORS answers preflight requests and adds the Access-Control headers to
// actual cross-origin requests from allowed origins. It runs before routing,
// so OPTIONS preflights need no route. An empty AllowedOrigins disables CORS.
func CORS(c CORSConfig) (web.Middleware, error) {
	if len(c.AllowedOrigins) == 0 {
		return nil, nil
	}
	any := false
	allowed := map[string]bool{}
	for _, o := range c.AllowedOrigins {
		if o == "*" {
			any = true
		}
		allowed[strings.TrimRight(o, "/")] = true
	}
	if any && c.AllowCredentials {
		return nil, fmt.Errorf("security.cors: allowed_origins \"*\" cannot be combined with allow_credentials (browsers refuse it, and it would expose authenticated responses to every site)")
	}
	methods := strings.Join(c.AllowedMethods, ", ")
	headers := strings.Join(c.AllowedHeaders, ", ")
	exposed := strings.Join(c.ExposedHeaders, ", ")
	maxAge := strconv.Itoa(int(c.MaxAge.Seconds()))
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			h := w.Header()
			h.Add("Vary", "Origin") // always: a cache must not serve one origin's answer to another
			origin := r.Header.Get("Origin")
			if origin == "" {
				next.ServeHTTP(w, r)
				return
			}
			if !any && !allowed[origin] {
				next.ServeHTTP(w, r) // not allowed: no CORS headers, the browser blocks it
				return
			}
			if any {
				h.Set("Access-Control-Allow-Origin", "*")
			} else {
				h.Set("Access-Control-Allow-Origin", origin)
			}
			if c.AllowCredentials {
				h.Set("Access-Control-Allow-Credentials", "true")
			}
			if r.Method == http.MethodOptions && r.Header.Get("Access-Control-Request-Method") != "" {
				h.Add("Vary", "Access-Control-Request-Method")
				h.Set("Access-Control-Allow-Methods", methods)
				h.Set("Access-Control-Allow-Headers", headers)
				h.Set("Access-Control-Max-Age", maxAge)
				w.WriteHeader(http.StatusNoContent)
				return
			}
			if exposed != "" {
				h.Set("Access-Control-Expose-Headers", exposed)
			}
			next.ServeHTTP(w, r)
		})
	}, nil
}
