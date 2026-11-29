package httpclient

import "time"

// Config is the "httpclient" configuration section: the defaults every client
// created by the Factory starts from (each client can override them in code).
type Config struct {
	// Timeout bounds a whole call including its retries (0 = none).
	Timeout time.Duration `default:"15s" validate:"min=0s"`
	// AttemptTimeout bounds each try (0 = none), so one hung connection cannot
	// eat the whole Timeout.
	AttemptTimeout time.Duration `config:"attempt_timeout" default:"5s" validate:"min=0s"`
	// Retries is how many times a failed call is retried (idempotent requests only).
	Retries int `default:"2" validate:"min=0,max=10"`
	// BackoffBase and BackoffMax shape the wait between tries: exponential with jitter.
	BackoffBase time.Duration `config:"backoff_base" default:"100ms" validate:"min=1ms"`
	BackoffMax  time.Duration `config:"backoff_max" default:"5s" validate:"min=1ms"`
	// RetryBudget caps retries to this fraction of recent calls (plus a small
	// floor), so a failing dependency is not hit with 3x the traffic.
	RetryBudget float64 `config:"retry_budget" default:"0.2" validate:"min=0,max=1"`
	// BreakerFailures is how many consecutive failures open an endpoint's
	// circuit; BreakerCooldown is how long it stays open before one probe.
	BreakerFailures int           `config:"breaker_failures" default:"5" validate:"min=0"`
	BreakerCooldown time.Duration `config:"breaker_cooldown" default:"30s" validate:"min=1s"`
	// MaxResponseBytes bounds how much of a response the typed helpers read.
	MaxResponseBytes int64 `config:"max_response_bytes" default:"10485760" validate:"min=1"`
	// BlockPrivateNetworks refuses to connect to loopback, private, link-local
	// (cloud metadata!) and similar addresses: turn it on for clients whose
	// destination comes from users (webhooks, URL fetchers).
	BlockPrivateNetworks bool `config:"block_private_networks"`
}
