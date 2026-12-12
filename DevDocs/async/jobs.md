# Background jobs and scheduling

Durable background jobs, batches and a distributed scheduler, stored in your database, with retries, priorities, dead letters and exactly-once scheduling across instances. **Pre-1.0.**

`jobs.Module()` provides `*jobs.Queue`, `*jobs.Worker` and `*jobs.Scheduler`;
it needs `db.Module()` on **Postgres**, **MySQL 8.0.1 or later**, or SQLite (one
instance). Workers on Postgres and MySQL claim jobs with `FOR UPDATE SKIP LOCKED`, so
any number of instances can share a queue; on MySQL the claim, batches and the
scheduler run at READ COMMITTED and the tables use `DATETIME(6)` (microsecond lease
times) and `LONGTEXT` payloads. MariaDB is not supported.

```go
graft.Run(db.Module(...), jobs.Module(), web.Module(), NotesModule())
```

## Declare once, use twice

A job is a name bound to a payload type:

```go
type NoteCreated struct {
	NoteID int64  `json:"note_id"`
	Title  string `json:"title"`
}

var NoteCreatedJob = jobs.Define[NoteCreated]("note.created",
	jobs.DefaultMaxAttempts(5), jobs.DefaultQueue("default"))
```

### Enqueue: inside the transaction

```go
db.Tx(ctx, d, func(ctx context.Context) error {
	if err := notes.Insert(ctx, &n); err != nil { return err }
	_, err := NoteCreatedJob.Enqueue(ctx, q, NoteCreated{NoteID: n.ID, Title: n.Title})
	return err                       // roll back => the job never existed
})
```

Enqueue options: `jobs.Delay(d)`, `jobs.RunAt(t)`, `jobs.OnQueue("mail")`,
`jobs.MaxAttempts(n)`, `jobs.Unique(key)` (a second enqueue returns
`jobs.ErrDuplicate` while the first is queued), `jobs.Priority(n)`.

### Priorities

Among the jobs that are due on a queue, workers claim the highest priority
first, then the earliest due. The default is 0; `jobs.DefaultPriority(n)` on
`Define` sets a job's default, `jobs.Priority(n)` one enqueue's (batch members
too); negative values run after everything else.

```go
var Receipt = jobs.Define[Order]("order.receipt", jobs.DefaultPriority(10)) // a user is waiting
var Reindex = jobs.Define[Shard]("search.reindex", jobs.DefaultPriority(-5)) // bulk, when idle
```

A priority orders the backlog: it does not pre-empt running jobs, and a steady
stream of high-priority work can starve lower priorities. When that matters,
put the bulk work on its own queue with its own workers (`jobs.OnQueue`,
`jobs.queues`). Tables from an earlier version gain the column at startup
(`auto_migrate`); existing jobs get priority 0.

### Handle: on a worker

```go
graft.Invoke(func(w *jobs.Worker, h *Handlers) {
	NoteCreatedJob.Handle(w, h.OnNoteCreated,
		jobs.Timeout(10*time.Second),
		jobs.Backoff(func(attempt int) time.Duration { return time.Duration(attempt) * time.Second }))
})

func (h *Handlers) OnNoteCreated(ctx context.Context, p NoteCreated) error {
	if invalid(p) { return jobs.Permanent(errors.New("bad payload")) } // straight to dead, no retries
	return h.send(ctx, p)                                              // any other error: retry with backoff
}
```

The request id and trace of whoever enqueued the job are in the handler's
context, so logs and traces cross the async boundary (`traceparent` is stored in
the job row).

## Scheduling

```go
graft.Invoke(func(s *jobs.Scheduler) error {
	cron, err := jobs.Cron("@hourly", nil)          // 5-field cron or @hourly/@daily/@weekly/@monthly/@yearly; nil = UTC
	if err != nil { return err }
	return jobs.Add(s, "digest", cron, DigestJob, struct{}{})
	// or: jobs.Add(s, "poll", jobs.Every(30*time.Second), PollJob, payload, jobs.AllowOverlap())
})
```

The scheduler is safe on every instance: each tick fires once cluster-wide.
The name must be stable and unique.

`jobs.Every(d)` and cron are a fixed rate: ticks come at set instants whatever
the previous run did. For a pause *between* runs, use a fixed delay:

```go
jobs.Add(s, "poll-upstream", jobs.FixedDelay(5*time.Minute), PollJob, payload)
```

The next run is enqueued 5 minutes after the previous one finished (done, or
dead after its retries), however long it took, and never while it is queued or
running; the first run is at startup. It is coordinated across instances like
the other schedules. `FixedDelay` is for `Add` only, without `CatchUp`,
`CatchUpAll` or `AllowOverlap`; do not also enqueue that job by hand (the
previous run is found by job name).

Ticks missed while the application was down (misfire policy):

| Option | On startup |
|---|---|
| (default) | skipped; the next tick runs on time |
| `jobs.CatchUp()` | the most recent missed tick runs once |
| `jobs.CatchUpAll(max)` with `jobs.AllowOverlap()` | up to `max` of the most recent missed ticks run, oldest first (each tick is a period of work, such as an hourly export) |

`CatchUpAll` needs `AllowOverlap`: otherwise each replayed tick would be
skipped while the previous one is still queued, so `Add` refuses the
combination. A tick is skipped while the previous run is still queued or
running unless `AllowOverlap` is set, so a schedule never piles up behind a slow
job.

## Batches: single or batch, sequential or parallel

A **single** job is the normal flow above. A **batch** is a group of jobs
created together (atomically, joining your `db.Tx`) and tracked as one unit.

```go
b := jobs.NewBatch("import-42", jobs.Sequential())   // or jobs.Parallel() (default), jobs.MaxParallel(5)
ImportRow.AddEach(b, rows)                           // or ImportRow.AddTo(b, row, jobs.Delay(...))
Notify.OnBatchComplete(b, Done{Import: 42})          // enqueued once, when every member succeeded
Alert.OnBatchFailure(b, Failed{Import: 42})          // enqueued once, when it ends failed or canceled
id, err := b.Enqueue(ctx, q)
```

| Mode | Behaviour |
| --- | --- |
| `Parallel()` (default) | every member is available at once; any worker runs any member, in no order |
| `MaxParallel(n)` | like parallel, but at most `n` members in flight, started in the order added |
| `Sequential()` | one member at a time, in the order added (`MaxParallel(1)`); the next is released in the same transaction that records the previous outcome, so it never starts early, even with many workers |

**Failure policy** (`jobs.OnFailure`): what happens when a member runs out of
attempts. `HaltOnFailure` (default for `Sequential`) cancels members that have
not started; running ones finish. `ContinueOnFailure` (default otherwise) runs
the rest and ends the batch as `failed`. A member waiting to retry keeps its
place, so the next sequential member waits for it.

Inspect and operate:

```go
bi, _ := q.GetBatch(ctx, id)        // Status running|done|failed|canceled, Total/Succeeded/Dead/Canceled, Remaining()
list, _ := q.Batches(ctx, jobs.BatchRunning, 50)
members, _ := q.BatchJobs(ctx, id, 0)
_ = q.CancelBatch(ctx, id)          // not-started members are cancelled; running ones finish
_ = q.RetryBatch(ctx, id)           // dead + cancelled members run again; callbacks fire again
_ = q.DeleteBatch(ctx, id)
```

Rules: a member cannot be `Retry`d or `Delete`d alone (`ErrBatchMember`); use the
batch operations. `jobs.BatchID(ctx)` returns the batch id inside a member or
callback handler. `jobs.BatchKey("k")` makes creation idempotent while the batch
runs (`ErrDuplicate`), and `jobs.AddBatch(scheduler, name, schedule, build)`
schedules a batch with the same skip-while-running rule as `jobs.Add`. Members
do not pass results to each other: put what the next step needs in its payload
or your own tables. Retention follows `done_retention` / `dead_retention`.
Metric: `jobs_batches_finished_total{status}`. A batch holds at most
`jobs.MaxBatchSize` (100,000) members.

## Operating

```go
st, _ := q.Stats(ctx)            // map by state: pending, running, done, dead, waiting, canceled
dead, _ := q.Dead(ctx, 50)       // inspect
_ = q.Retry(ctx, id)             // re-queue a dead job
_ = q.Delete(ctx, id)
```

A worker takes a lease (`visibility_timeout`) on a job and extends it while it
runs; if the worker dies, another instance picks the job up after the lease
expires. Delivery is **at-least-once**: make handlers idempotent.

Every database step of the worker and the scheduler has a deadline: a poll or
cleanup at most the visibility timeout (capped at 30s), a lease renewal a third
of it. A database that stops answering (a host that dies mid-query, a network
partition) makes the worker log `claiming jobs failed` and try again, instead
of waiting until TCP gives up (about 15 minutes); the chaos tests check it.

## Configuration

```yaml
jobs:
  concurrency: 4            # 0 = this instance only enqueues (API-only)
  queues: [default]         # queues this worker serves
  poll_interval: 1s
  visibility_timeout: 5m
  max_attempts: 5
  auto_migrate: true        # create tables at startup if missing
  done_retention: 24h
  dead_retention: 168h
  scheduler: true
```

Queue depth by state is on `/metrics`.

## Jobs vs messaging

Jobs: "do this later, once, with retries", owned by this service. Events other
services react to belong in [messaging](messaging.md) via the [outbox](outbox.md).
