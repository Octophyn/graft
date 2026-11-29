package e2e

// Background jobs and the scheduler (graft/jobs).
//
//   - A job is declared once with a typed payload: jobs.Define[NoteCreated].
//   - Enqueueing inside db.Tx joins the transaction: the job exists only if the
//     note was committed. A rolled-back batch enqueues nothing.
//   - Handlers run on a worker with retries (here a deliberately flaky title
//     fails once, then succeeds), exponential backoff, and a timeout. A job
//     that keeps failing ends up "dead" and can be retried by an admin.
//   - The request id of whoever enqueued the job is available in the handler's
//     context, so logs correlate across the async boundary.
//   - jobs.Add schedules a job on a cron expression. Running the scheduler on
//     every instance is safe: each tick fires once cluster-wide.

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/jobs"
	"github.com/Octophyn/graft/web"
)

// NoteCreated is the typed payload of the job.
type NoteCreated struct {
	NoteID int64  `json:"note_id"`
	Title  string `json:"title"`
}

// Declared once; used to enqueue, to handle, and to schedule.
var (
	NoteCreatedJob = jobs.Define[NoteCreated]("notes.created", jobs.DefaultMaxAttempts(4))
	NotesDigestJob = jobs.Define[struct{}]("notes.digest")
)

// NoteEvent is what the handler recorded.
type NoteEvent struct {
	NoteID    int64     `json:"note_id"`
	Title     string    `json:"title"`
	Attempts  int       `json:"attempts"`
	RequestID string    `json:"request_id"`
	At        time.Time `json:"at"`
}

// NoteEvents is the handler's side effect, kept in memory for the sample.
type NoteEvents struct {
	mu       sync.Mutex
	attempts map[int64]int
	events   []NoteEvent
	subs     map[chan NoteEvent]struct{} // live listeners (see streaming.go)
}

func NewNoteEvents() *NoteEvents {
	return &NoteEvents{attempts: map[int64]int{}, subs: map[chan NoteEvent]struct{}{}}
}

// subscribe returns a channel of events as they are recorded, until cancel is
// called. A listener that falls behind loses events rather than blocking the job.
func (e *NoteEvents) subscribe() (events <-chan NoteEvent, cancel func()) {
	ch := make(chan NoteEvent, 32)
	e.mu.Lock()
	e.subs[ch] = struct{}{}
	e.mu.Unlock()
	return ch, func() {
		e.mu.Lock()
		delete(e.subs, ch)
		e.mu.Unlock()
	}
}

func (e *NoteEvents) handle(ctx context.Context, m NoteCreated) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.attempts[m.NoteID]++
	if strings.HasPrefix(m.Title, "flaky:") && e.attempts[m.NoteID] < 2 {
		return errors.New("downstream service unavailable") // fails once; the worker retries after the backoff
	}
	ev := NoteEvent{NoteID: m.NoteID, Title: m.Title, Attempts: e.attempts[m.NoteID], RequestID: graft.RequestID(ctx), At: time.Now().UTC()}
	e.events = append(e.events, ev)
	if len(e.events) > sampleCap { // a sample app: keep the most recent
		e.events = append(e.events[:0], e.events[len(e.events)-sampleCap:]...)
	}
	delete(e.attempts, m.NoteID) // delivered: forget the retry count
	for ch := range e.subs {
		select {
		case ch <- ev:
		default:
		}
	}
	return nil
}

func (e *NoteEvents) list() []NoteEvent {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]NoteEvent{}, e.events...)
}

type JobStats struct {
	Pending int `json:"pending"`
	Running int `json:"running"`
	Done    int `json:"done"`
	Dead    int `json:"dead"`
}

func JobsSampleModule() graft.Module {
	return graft.NewModule("samples-jobs",
		graft.Provide(NewNoteEvents),
		graft.Invoke(func(w *jobs.Worker, s *jobs.Scheduler, ev *NoteEvents) error {
			NoteCreatedJob.Handle(w, ev.handle,
				jobs.Timeout(10*time.Second),
				jobs.Backoff(func(attempt int) time.Duration { return time.Duration(attempt) * 150 * time.Millisecond })) // short, for the demo
			NotesDigestJob.Handle(w, func(context.Context, struct{}) error { return nil })
			// Every hour, on the hour. Safe on every instance; missed ticks are skipped.
			cron, err := jobs.Cron("@hourly", nil)
			if err != nil {
				return err
			}
			return jobs.Add(s, "notes-digest", cron, NotesDigestJob, struct{}{})
		}),
		graft.Invoke(func(r *web.Router, ev *NoteEvents, q *jobs.Queue) {
			api := r.Group("/api/v1/samples")
			web.Get(api, "/note-events", web.Endpoint[web.Empty, []NoteEvent]{
				Name: "samples.note_events", Summary: "What the background job has processed so far", Tags: []string{"jobs"},
				Run: func(context.Context, web.Empty) ([]NoteEvent, error) { return ev.list(), nil },
			})
			web.Get(api, "/job-stats", web.Endpoint[web.Empty, JobStats]{
				Name: "samples.job_stats", Summary: "Jobs in the queue by state (also in /metrics)", Tags: []string{"jobs"},
				Run: func(ctx context.Context, _ web.Empty) (JobStats, error) {
					st, err := q.Stats(ctx)
					return JobStats{Pending: st[jobs.StatePending], Running: st[jobs.StateRunning], Done: st[jobs.StateDone], Dead: st[jobs.StateDead]}, err
				},
			})
		}),
	)
}
