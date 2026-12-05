package web

import (
	"log/slog"
	"net/http"

	"github.com/Octophyn/graft/di"
)

// RequestScope opens a di scope for each request, so di.Scoped gives every
// part of one request the same instance of a component (a unit of work, a
// per-request cache) and closes it (io.Closer) when the handler returns:
//
//	r.Use(web.RequestScope(log))
//	...
//	uow, err := di.Scoped(ctx, h.uow)   // h.uow is a di.Factory[*UnitOfWork]
//
// Requests that use no scoped component pay one small allocation. log (nil:
// slog.Default) records errors from closing scoped values.
//
// Experimental: transient and scoped components may change in a minor release.
func RequestScope(log *slog.Logger) Middleware {
	if log == nil {
		log = slog.Default()
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx, end := di.WithScope(r.Context())
			defer func() {
				if err := end(); err != nil {
					log.ErrorContext(ctx, "closing request-scoped components failed", "error", err)
				}
			}()
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}
