package db

import "time"

// Config is the "database" configuration section.
//
//	database:
//	  driver: pgx                      # any registered database/sql driver
//	  dsn: postgres://user:pw@host/db  # set via DATABASE env in prod: APP_DATABASE_DSN
type Config struct {
	// Driver is the database/sql driver name: pgx, postgres, mysql, sqlite... The
	// driver package must be imported by the application.
	Driver string `validate:"required"`
	// DSN is the driver's connection string. TLS is set here (sslmode=verify-full
	// for Postgres, tls=... for MySQL). Read it from a secret manager or the
	// environment rather than a file.
	DSN string `secret:"true" validate:"required"`
	// MaxOpenConns caps the pool's open connections.
	MaxOpenConns int `default:"25" validate:"min=1"`
	// MaxIdleConns is how many idle connections the pool keeps.
	MaxIdleConns int `default:"5" validate:"min=0"`
	// ConnMaxLifetime closes a connection after this age, so rotated credentials
	// and failovers are picked up.
	ConnMaxLifetime time.Duration `default:"30m"`
	// ConnMaxIdleTime closes a connection left idle this long.
	ConnMaxIdleTime time.Duration `default:"5m"`
	// PingTimeout bounds the connection check at startup and in readiness probes.
	PingTimeout time.Duration `default:"5s" validate:"min=1ms"`
	// AcquireTimeout bounds how long a statement or transaction waits for a free
	// pooled connection when every one is in use. Past it the call fails fast with
	// a retryable 503 (DB_POOL_TIMEOUT) instead of hanging until the request ends.
	// Time spent running a statement is not limited by it.
	AcquireTimeout time.Duration `default:"3s" validate:"min=1ms"`
	// Migrate controls what happens to the embedded migrations at startup:
	//
	//	on     apply pending migrations
	//	off    do nothing (a deploy step migrates; see `graft migrate`)
	//	check  apply nothing, and refuse to start unless the database is exactly
	//	       at the migrations this build ships: nothing pending, no edited,
	//	       missing or dirty migration, no schema drift. The safe setting for
	//	       production replicas
	//	auto   on, except in the prod/production profiles, where it is off
	Migrate string `default:"auto" validate:"oneof=auto on off check"`
	// MigrateLockTimeout bounds the wait for the cluster-wide migration lock
	// (Postgres, MySQL), so a stuck holder fails a deploy instead of hanging it.
	MigrateLockTimeout time.Duration `default:"60s" validate:"min=1s"`
}
