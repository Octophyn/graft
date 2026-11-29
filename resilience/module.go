package resilience

import (
	"log/slog"

	"github.com/Octophyn/graft"
)

// Module provides the *Registry, which owns the application's named breakers,
// bulkheads and limiters and exposes them on /metrics. Share one breaker per
// dependency through it:
//
//	func NewUsers(reg *resilience.Registry) *Users {
//	    return &Users{policy: resilience.New[User]().
//	        Retry(resilience.RetryConfig{MaxRetries: 2}).
//	        Breaker(reg.Breaker(resilience.BreakerConfig{Name: "users", Failures: 5})).
//	        Policy()}
//	}
//
// To shed load on incoming HTTP requests, add the shed module (shed.Module()).
func Module() graft.Module {
	return graft.NewModule("resilience",
		graft.Provide(func(log *slog.Logger) *Registry { return NewRegistry(log) }),
	)
}
