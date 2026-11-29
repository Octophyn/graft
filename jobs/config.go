package jobs

import "time"

// Config is the "jobs" configuration section.
type Config struct {
	// Concurrency is how many jobs this process runs at once. 0 disables
	// processing here (an API-only instance can still enqueue).
	Concurrency int `default:"4" validate:"min=0,max=1000"`
	// Queues lists the queues this worker serves.
	Queues []string `default:"default"`
	// PollInterval is how long an idle worker waits before asking for work.
	PollInterval time.Duration `config:"poll_interval" default:"1s" validate:"min=1ms"`
	// VisibilityTimeout is the lease a worker takes on a job. It is extended
	// automatically while the job runs; if the worker dies, the job becomes
	// available to others after this long.
	VisibilityTimeout time.Duration `config:"visibility_timeout" default:"5m" validate:"min=1s"`
	// MaxAttempts is the default number of tries before a job is moved to the
	// dead state (a job definition or enqueue call can override it).
	MaxAttempts int `config:"max_attempts" default:"5" validate:"min=1"`
	// AutoMigrate creates the jobs tables at startup if missing.
	AutoMigrate bool `config:"auto_migrate" default:"true"`
	// DoneRetention and DeadRetention bound how long finished and dead jobs
	// are kept for inspection.
	DoneRetention time.Duration `config:"done_retention" default:"24h" validate:"min=1m"`
	DeadRetention time.Duration `config:"dead_retention" default:"168h" validate:"min=1m"`
	// Scheduler turns on the cron/interval scheduler in this process. Running
	// it on every instance is safe: each tick fires once cluster-wide.
	Scheduler bool `default:"true"`
}
