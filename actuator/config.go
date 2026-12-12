package actuator

import "time"

// Config is the "actuator" configuration section.
//
//	actuator:
//	  port: 9090          # serve management endpoints on their own port (0: the main server)
//	  token: ...          # bearer token required for /_graft/* endpoints
type Config struct {
	// Port serves health, metrics and the /_graft endpoints on a separate
	// listener, so they never share exposure with the public API. 0 serves them
	// on the main server.
	Port int `default:"0" validate:"min=0,max=65535"`
	// Host is the address of the management listener when Port is set; empty
	// listens on every interface. Without a token, sensitive endpoints are served
	// only on a loopback address.
	Host string `default:""`

	// Token, when set, is required (as "Authorization: Bearer <token>") for
	// the /_graft/* endpoints. Health probes and /metrics stay open so that
	// orchestrators and scrapers work; keep them on a private port in prod.
	Token string `secret:"true" validate:"min=16"`

	// Sensitive controls the endpoints that reveal internals or can change
	// behaviour (beans, config, routes, loggers, pprof): "on", "off", or
	// "auto" = on in dev/test, and in other profiles only when Token is set.
	Sensitive string `default:"auto" validate:"oneof=auto on off"`

	// Details includes failure messages in health responses: "on", "off", or
	// "auto" = on in dev/test only (messages can leak internals).
	Details string `default:"auto" validate:"oneof=auto on off"`

	// DevTools serves the dev UI at /_graft/ with recent requests, SQL queries
	// and outbound calls: "on", "off", or "auto" = on when started by `graft
	// dev`. "on" is refused in the prod profile.
	DevTools string `config:"devtools" default:"auto" validate:"oneof=auto on off"`

	CheckTimeout time.Duration `default:"2s" validate:"min=1ms"` // per health check
	CacheTTL     time.Duration `default:"1s" validate:"min=0s"`  // reuse health results this long, so probes cannot hammer dependencies
	Metrics      bool          `default:"true"`                  // /metrics and HTTP request metrics
}
