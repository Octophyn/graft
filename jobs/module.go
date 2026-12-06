package jobs

import (
	"log/slog"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/db"
)

// Module provides Config (section "jobs"), *Queue, *Worker and *Scheduler.
//
// Register db.Module() first (components start in registration order, so the
// database is ready before the worker polls it), then jobs.Module(), then the
// modules that register handlers and schedules.
func Module() graft.Module {
	cat := &catalog{}
	return graft.NewModule("jobs",
		graft.ProvideConfig[Config]("jobs"),
		graft.Supply(cat),
		graft.Provide(
			NewMetrics,
			func(d *db.DB, cfg Config, log *slog.Logger, m *Metrics) (*Queue, error) {
				q, err := NewQueue(d, cfg, log)
				if err == nil {
					m.q, q.m = q, m
				}
				return q, err
			},
			func(q *Queue, cfg Config, log *slog.Logger, m *Metrics) *Worker {
				w := NewWorker(q, cfg, log, m)
				cat.set(w, nil)
				return w
			},
			func(q *Queue, cfg Config, log *slog.Logger) *Scheduler {
				s := NewScheduler(q, cfg, log)
				cat.set(nil, s)
				return s
			},
		),
	)
}
