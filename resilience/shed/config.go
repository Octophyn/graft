package shed

import "time"

// Config is the "resilience.shed" configuration section: load shedding of
// incoming HTTP requests. It is off by default, because the limit has to suit
// your service: turn it on deliberately and watch graft_concurrency_limit.
//
//	resilience:
//	  shed:
//	    enabled: true
//	    algorithm: gradient    # gradient | aimd | fixed
//	    initial_limit: 100
//	    max_limit: 2000
type Config struct {
	// Enabled turns load shedding on. It is off by default: the limits must suit
	// the service.
	Enabled bool
	// Algorithm adapts the concurrency limit: gradient (follows latency against
	// its baseline), aimd (additive increase, multiplicative decrease on failures
	// and timeouts) or fixed (initial_limit, never changed).
	Algorithm string `default:"gradient" validate:"oneof=gradient aimd fixed"`
	// InitialLimit is the concurrency limit at startup, and the fixed limit with
	// algorithm: fixed.
	InitialLimit int `config:"initial_limit" default:"100" validate:"min=1"`
	// MinLimit is the lowest the adaptive limit may fall.
	MinLimit int `config:"min_limit" default:"10" validate:"min=1"`
	// MaxLimit is the highest the adaptive limit may rise.
	MaxLimit   int           `config:"max_limit" default:"1000" validate:"min=1"`
	Status     int           `default:"503" validate:"oneof=503 429"`
	RetryAfter time.Duration `config:"retry_after" default:"1s" validate:"min=1s"`
}
