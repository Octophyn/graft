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
	Enabled      bool
	Algorithm    string        `default:"gradient" validate:"oneof=gradient aimd fixed"`
	InitialLimit int           `config:"initial_limit" default:"100" validate:"min=1"`
	MinLimit     int           `config:"min_limit" default:"10" validate:"min=1"`
	MaxLimit     int           `config:"max_limit" default:"1000" validate:"min=1"`
	Status       int           `default:"503" validate:"oneof=503 429"`
	RetryAfter   time.Duration `config:"retry_after" default:"1s" validate:"min=1s"`
}
