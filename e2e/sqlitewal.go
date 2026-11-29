package e2e

// Keeping a busy SQLite database's write-ahead log small.
//
// In WAL mode SQLite appends every commit to the -wal file and copies it back
// into the database at a checkpoint. It can only start the file over once no
// reader still uses it, and the automatic checkpoints never wait for that. A
// server that always has a request reading therefore never resets the log: in
// a 2-hour soak at about 160 writes a second it reached 2.4 GB and every
// commit and read slowed down with it (pool timeouts, "database is locked").
//
// WALCheckpointer runs PRAGMA wal_checkpoint(TRUNCATE) on a timer. TRUNCATE
// waits (up to busy_timeout) for the readers to finish, copies the whole log
// back and truncates the file to zero bytes. With journal_size_limit in the
// DSN as well, the log stays bounded. Postgres and MySQL need none of this;
// the component does nothing unless the database is SQLite.

import (
	"context"
	"log/slog"
	"time"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/db"
)

// WALCheckpointConfig is the "sqlite_checkpoint" config section.
type WALCheckpointConfig struct {
	// Interval between checkpoints; 0 turns them off.
	Interval time.Duration `default:"10s" validate:"min=0"`
	// Timeout bounds one checkpoint, including its wait for readers.
	Timeout time.Duration `default:"10s" validate:"min=100ms"`
}

// WALCheckpointer truncates the SQLite write-ahead log periodically.
type WALCheckpointer struct {
	d   *db.DB
	cfg WALCheckpointConfig
	log *slog.Logger
}

func NewWALCheckpointer(d *db.DB, cfg WALCheckpointConfig, log *slog.Logger) *WALCheckpointer {
	return &WALCheckpointer{d, cfg, log.With("component", "sqlite-checkpoint")}
}

func (c *WALCheckpointer) Run(ctx context.Context) error {
	if c.cfg.Interval <= 0 || c.d.Dialect().Name() != "sqlite" {
		return nil
	}
	t := time.NewTicker(c.cfg.Interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
			c.checkpoint(ctx)
		}
	}
}

func (c *WALCheckpointer) checkpoint(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, c.cfg.Timeout)
	defer cancel()
	start := time.Now()
	// busy is 1 when readers or a writer kept it from finishing; frames are
	// the log's size before and the frames copied back (-1 when not in WAL
	// mode, e.g. an in-memory database).
	var busy, frames, copied, tries int
	var err error
	for {
		tries++
		err = c.d.Pool().QueryRowContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &frames, &copied)
		// SQLite's automatic checkpoint, run by whichever connection just
		// committed, holds the checkpoint lock for a moment, and SQLite never
		// waits for that lock: it answers busy at once. Try again shortly.
		if err != nil || busy == 0 || !sleepCtx(ctx, 50*time.Millisecond) {
			break
		}
	}
	switch {
	case ctx.Err() != nil && err != nil:
		if context.Cause(ctx) == context.DeadlineExceeded {
			c.log.Warn("sqlite checkpoint timed out", "timeout", c.cfg.Timeout)
		}
	case err != nil:
		c.log.Warn("sqlite checkpoint failed", "error", err)
	case busy != 0:
		c.log.Info("sqlite checkpoint could not finish; retrying next interval",
			"wal_frames", frames, "copied", copied, "tries", tries, "took", time.Since(start))
	default:
		// A slow checkpoint holds up writers for as long as it takes.
		level := slog.LevelDebug
		if took := time.Since(start); took > time.Second {
			level = slog.LevelInfo
		}
		c.log.Log(ctx, level, "sqlite checkpoint", "wal_frames", frames, "tries", tries, "took", time.Since(start))
	}
}

// sleepCtx waits d, or reports false if ctx ends first.
func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func sqliteCheckpointModule() graft.Module {
	return graft.NewModule("sqlite-checkpoint",
		graft.ProvideConfig[WALCheckpointConfig]("sqlite_checkpoint"),
		graft.Provide(NewWALCheckpointer),
	)
}
