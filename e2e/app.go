// Package e2e is Graft's end-to-end test suite: one application that wires
// every module together, as a user would, and the tests that drive it. It is
// not published and not an example to copy. Each file declares one feature;
// main_test.go, harness_test.go and the other tests exercise them together, and
// golden_test.go records the v1 wire behaviour.
package e2e

import (
	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/actuator"
	"github.com/Octophyn/graft/cache"
	"github.com/Octophyn/graft/cache/redis"
	"github.com/Octophyn/graft/db"
	"github.com/Octophyn/graft/events"
	"github.com/Octophyn/graft/httpclient"
	"github.com/Octophyn/graft/jobs"
	"github.com/Octophyn/graft/messaging"
	"github.com/Octophyn/graft/messaging/kafka"
	"github.com/Octophyn/graft/messaging/nats"
	"github.com/Octophyn/graft/messaging/rabbitmq"
	"github.com/Octophyn/graft/messaging/sqs"
	"github.com/Octophyn/graft/otel"
	"github.com/Octophyn/graft/outbox"
	"github.com/Octophyn/graft/resilience"
	"github.com/Octophyn/graft/resilience/shed"
	"github.com/Octophyn/graft/rpc"
	"github.com/Octophyn/graft/security"
	"github.com/Octophyn/graft/tenancy"
	"github.com/Octophyn/graft/web"

	_ "github.com/jackc/pgx/v5/stdlib" // Postgres: E2E_DATABASE_DRIVER=pgx
	_ "modernc.org/sqlite"             // the default database/sql driver
)

// telemetryOptions lets tests capture spans; production leaves it empty.
var telemetryOptions []otel.Option

func appOptions() []graft.Option {
	return []graft.Option{
		graft.Name("e2e"),
		graft.Version("0.0.1"),
		graft.ConfigDir("config"),
		otel.Module(telemetryOptions...), // first: tracing is on before the first request, job or message
		dbModule(),                       // before web.Module(): connected and migrated before serving
		sqliteCheckpointModule(),         // keeps SQLite's write-ahead log from growing without bound (sqlitewal.go)
		resilience.Module(),              // breakers, bulkheads, limiters; one registry, all on /metrics
		httpclient.Module(),              // resilient outbound HTTP: retries, circuit breaker, tracing
		cache.Module(redis.Driver()),     // typed in-process/remote caches with stampede protection
		jobs.Module(),                    // durable background jobs + scheduler on the same database
		events.Module(events.WithAfterCommit(db.AfterCommit)),                            // in-process typed events, optionally after commit
		messaging.Module(kafka.Driver(), nats.Driver(), rabbitmq.Driver(), sqs.Driver()), // typed topics, consumers, retries + DLQ; messaging.driver picks memory (default), kafka, nats, rabbitmq or sqs
		outbox.Module(), // publish events atomically with database writes; inbox for exactly-once effects
		web.Module(),
		rpc.Module(),                          // gRPC server, health and (in dev) reflection; guarded by security.Module() like HTTP
		shed.Module(),                         // load shedding of incoming requests (resilience.shed.enabled, off by default)
		actuator.Module(),                     // /healthz /readyz /metrics and /_graft/* operations endpoints
		security.Module(securityOptions()...), // JWT/API-key auth, enforces endpoint Auth, CORS, rate limits
		tenancy.Module(),                      // tenant resolution and enforcement for HTTP and gRPC
		GreeterModule(),
		UsersModule(),
		ParamsModule(),
		OrdersModule(),
		ResponsesModule(),
		BuiltinResponsesModule(),
		UploadsSampleModule(),
		SecurityModule(),
		BrowserLoginModule(),
		LimitsSampleModule(),
		NotesModule(),
		JobsSampleModule(),
		UpstreamSampleModule(),
		ResilienceSampleModule(),
		GrpcSampleModule(),
		StreamingSampleModule(),
		TenantSampleModule(),
		MessagingSampleModule(),
		BackendsSampleModule(),
		IntrospectionModule(),
	}
}
