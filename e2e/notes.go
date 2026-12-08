package e2e

// The data layer (graft/db).
//
//   - Migrations are embedded SQL (migrations/001_*.up.sql) applied at startup
//     in dev, with checksum and drift protection.
//   - db.Repository[T, ID] gives CRUD for a struct; columns are the snake_case
//     field names.
//   - db.Tx runs a function in a transaction carried by the context: every
//     repository call made with that context joins it. An error or panic rolls
//     everything back.
//   - db.Nested() makes a savepoint: a failing part can be undone while the
//     rest of the transaction continues.
//   - db.AfterCommit runs a side effect only once the data is durable.
//   - db.QueryAll maps any SQL to structs for queries beyond CRUD.
//   - a cache.Typed cache (memory by default, Redis by config) caches note lookups: GetOrLoad shares one database read
//     among concurrent callers, and delete invalidates the entry from a
//     db.AfterCommit hook, so the cache only changes once the delete is durable.
//
// Module order matters: db.Module() comes before web.Module(), so the database
// is connected and migrated before the server accepts traffic.

import (
	"context"
	"embed"
	"log/slog"
	"os"
	"strconv"
	"time"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/cache"
	"github.com/Octophyn/graft/db"
	"github.com/Octophyn/graft/errs"
	"github.com/Octophyn/graft/jobs"
	"github.com/Octophyn/graft/messaging"
	"github.com/Octophyn/graft/outbox"
	"github.com/Octophyn/graft/web"
)

//go:embed migrations/*.sql
var migrationFiles embed.FS

// migrationspg is the same schema in Postgres syntax (BIGSERIAL, TIMESTAMPTZ);
// SQLite and Postgres share no spelling of an auto-increment key.
//
//go:embed migrationspg/*.sql
var migrationFilesPG embed.FS

var ErrNoteNotFound = errs.NotFound("NOTE_NOT_FOUND", "note not found")

// Note maps to the notes table: ID, Title, Body, CreatedAt -> id, title, body, created_at.
type Note struct {
	ID        int64     `json:"id"`
	Title     string    `json:"title"`
	Body      *string   `json:"body,omitempty"` // pointer: the column is nullable
	CreatedAt time.Time `json:"created_at"`
}

func (n *Note) Fields() []web.Decl {
	return []web.Decl{
		web.Field(&n.Title).Doc("Short title").Example("Buy milk"),
		web.Field(&n.Body).Doc("Optional free text"),
	}
}

// AuditEntry maps to audit_log.
type AuditEntry struct {
	ID        int64
	Action    string
	NoteID    int64
	CreatedAt time.Time
}

type NoteBody struct {
	Title string  `json:"title"`
	Body  *string `json:"body"`
}

func (b *NoteBody) Fields() []web.Decl {
	return []web.Decl{web.Field(&b.Title).Required().MinLen(1).MaxLen(100), web.Field(&b.Body).MaxLen(2000)}
}

type CreateNoteReq struct{ Body web.Body[NoteBody] }

type BulkNotesBody struct {
	Titles []string `json:"titles"`
}

func (b *BulkNotesBody) Fields() []web.Decl {
	return []web.Decl{web.Field(&b.Titles).MinLen(1).MaxLen(50).Doc(`All-or-nothing; a title "fail" aborts the whole batch`)}
}

type BulkNotesReq struct{ Body web.Body[BulkNotesBody] }

type NoteIDReq struct{ ID web.Path[int64] }

func (r *NoteIDReq) Fields() []web.Decl { return []web.Decl{web.PathParam(&r.ID).Min(1)} }

type ListNotesReq struct {
	Limit  web.Query[int]
	Offset web.Query[int]
}

func (r *ListNotesReq) Fields() []web.Decl {
	return []web.Decl{
		web.QueryParam(&r.Limit).Default(20).Range(1, 100),
		web.QueryParam(&r.Offset).Default(0).Min(0),
	}
}

type NoteStats struct {
	Notes     int64 `json:"notes"`
	AuditRows int64 `json:"audit_rows"`
}

// NotesService holds the business logic: transactions live here, not in handlers.
type NotesService struct {
	d     *db.DB
	notes *db.Repository[Note, int64]
	audit *db.Repository[AuditEntry, int64]
	cache cache.Cache[int64, Note]
	jobs  *jobs.Queue
	out   *outbox.Outbox
	log   *slog.Logger
}

func NewNotesService(d *db.DB, log *slog.Logger, caches *cache.Manager, q *jobs.Queue, ob *outbox.Outbox) (*NotesService, error) {
	notes, err := db.NewRepository[Note, int64](d, "notes")
	if err != nil {
		return nil, err
	}
	audit, err := db.NewRepository[AuditEntry, int64](d, "audit_log")
	if err != nil {
		return nil, err
	}
	// Served by whichever backend config selects (cache.driver, cache.caches.notes.*).
	notesCache, err := cache.Typed[int64, Note](caches, "notes", cache.TTL(time.Minute), cache.MaxEntries(1000), cache.Jitter(0.1))
	if err != nil {
		return nil, err
	}
	return &NotesService{d: d, notes: notes, audit: audit, cache: notesCache, jobs: q, out: ob, log: log}, nil
}

// create inserts the note and its audit row atomically.
func (s *NotesService) create(ctx context.Context, title string, body *string) (Note, error) {
	return db.Tx(ctx, s.d, func(ctx context.Context) (Note, error) {
		n := Note{Title: title, Body: body, CreatedAt: time.Now().UTC()}
		if err := s.notes.Insert(ctx, &n); err != nil {
			return Note{}, err
		}
		if err := s.audit.Insert(ctx, &AuditEntry{Action: "created", NoteID: n.ID, CreatedAt: n.CreatedAt}); err != nil {
			return Note{}, err
		}
		// Enqueued in the same transaction: the job exists only if the note does.
		if _, err := NoteCreatedJob.Enqueue(ctx, s.jobs, NoteCreated{NoteID: n.ID, Title: n.Title}); err != nil {
			return Note{}, err
		}
		// The event is stored in the same transaction too; the outbox relay publishes it
		// once this commits, so subscribers see it if and only if the note exists.
		if err := outbox.Publish(ctx, s.out, NoteCreatedTopic, NoteCreatedEvent{NoteID: n.ID, Title: n.Title}, messaging.Key(strconv.FormatInt(n.ID, 10))); err != nil {
			return Note{}, err
		}
		// Only runs if the transaction commits; a rollback never emits it.
		db.AfterCommit(ctx, func(ctx context.Context) { s.log.InfoContext(ctx, "note created", "id", n.ID, "title", n.Title) })
		return n, nil
	})
}

// createMany is all-or-nothing, with a savepoint around each item so we can
// tell exactly which one broke the batch.
func (s *NotesService) createMany(ctx context.Context, titles []string) ([]Note, error) {
	return db.Tx(ctx, s.d, func(ctx context.Context) ([]Note, error) {
		var out []Note
		for i, t := range titles {
			n, err := db.Tx(ctx, s.d, func(ctx context.Context) (Note, error) {
				if t == "fail" {
					return Note{}, errs.Unprocessable("BAD_TITLE", "title \"fail\" is not allowed").With("index", i)
				}
				return s.create(ctx, t, nil)
			}, db.Nested())
			if err != nil {
				return nil, err // rolls back the whole batch, including earlier items
			}
			out = append(out, n)
		}
		return out, nil
	})
}

// get reads through the cache: concurrent lookups of one id share a single query.
func (s *NotesService) get(ctx context.Context, id int64) (Note, error) {
	return s.cache.GetOrLoad(ctx, id, func(ctx context.Context) (Note, error) {
		n, err := s.notes.FindByID(ctx, id)
		if db.IsNotFound(err) {
			return Note{}, ErrNoteNotFound.With("id", id) // errors are never cached
		}
		return n, err
	})
}

func (s *NotesService) delete(ctx context.Context, id int64) error {
	return s.d.Tx(ctx, func(ctx context.Context) error {
		if err := s.notes.Delete(ctx, id); err != nil {
			if db.IsNotFound(err) {
				return ErrNoteNotFound.With("id", id)
			}
			return err
		}
		// Invalidate only once the delete has committed: a rolled-back delete must not evict.
		db.AfterCommit(ctx, func(ctx context.Context) { _ = s.cache.Delete(ctx, id) })
		return s.audit.Insert(ctx, &AuditEntry{Action: "deleted", NoteID: id, CreatedAt: time.Now().UTC()})
	})
}

// stats is a custom query: any SQL, mapped onto a struct by column name.
func (s *NotesService) stats(ctx context.Context) (NoteStats, error) {
	return db.QueryOne[NoteStats](ctx, s.d, `SELECT
		(SELECT COUNT(*) FROM notes) AS notes,
		(SELECT COUNT(*) FROM audit_log) AS audit_rows`)
}

func NotesModule() graft.Module {
	return graft.NewModule("samples-notes",
		graft.Provide(NewNotesService),
		graft.Invoke(func(r *web.Router, s *NotesService, reg *cache.Registry) {
			api := r.Group("/api/v1/samples")
			tags := []string{"notes"}

			web.Post(api, "/notes", web.Endpoint[CreateNoteReq, Note]{
				Name: "notes.create", Summary: "Insert a note and its audit row in one transaction", Tags: tags, Status: 201,
				Run: func(ctx context.Context, in CreateNoteReq) (Note, error) {
					return s.create(ctx, in.Body.Value.Title, in.Body.Value.Body)
				},
			})

			web.Post(api, "/notes/bulk", web.Endpoint[BulkNotesReq, []Note]{
				Name: "notes.bulk_create", Summary: "All-or-nothing batch with a savepoint per item", Tags: tags, Status: 201,
				Fails: []*errs.Error{errs.Unprocessable("BAD_TITLE", "title \"fail\" is not allowed")},
				Run: func(ctx context.Context, in BulkNotesReq) ([]Note, error) {
					return s.createMany(ctx, in.Body.Value.Titles)
				},
			})

			web.Get(api, "/notes/{id}", web.Endpoint[NoteIDReq, Note]{
				Name: "notes.get", Summary: "Repository FindByID; db.ErrNotFound becomes a typed 404", Tags: tags,
				Fails: []*errs.Error{ErrNoteNotFound},
				Run:   func(ctx context.Context, in NoteIDReq) (Note, error) { return s.get(ctx, in.ID.Value) },
			})

			web.Get(api, "/notes", web.Endpoint[ListNotesReq, []Note]{
				Name: "notes.list", Summary: "Repository paging", Tags: tags,
				Run: func(ctx context.Context, in ListNotesReq) ([]Note, error) {
					return s.notes.Find(ctx, db.Page{Limit: in.Limit.Value, Offset: in.Offset.Value})
				},
			})

			web.Delete(api, "/notes/{id}", web.Endpoint[NoteIDReq, web.Empty]{
				Name: "notes.delete", Summary: "Delete a note and write an audit row, atomically", Tags: tags,
				Fails: []*errs.Error{ErrNoteNotFound}, Auth: web.Authenticated(),
				Run: func(ctx context.Context, in NoteIDReq) (web.Empty, error) {
					return web.Empty{}, s.delete(ctx, in.ID.Value)
				},
			})

			web.Get(api, "/cache-stats", web.Endpoint[web.Empty, map[string]cache.Stats]{
				Name: "samples.cache_stats", Summary: "Hit/miss/load counters of every cache (also in /metrics)", Tags: []string{"notes"},
				Run: func(context.Context, web.Empty) (map[string]cache.Stats, error) { return reg.Stats(), nil },
			})

			web.Get(api, "/notes-stats", web.Endpoint[web.Empty, NoteStats]{
				Name: "notes.stats", Summary: "A custom SQL query mapped to a struct", Tags: tags,
				Run: func(ctx context.Context, _ web.Empty) (NoteStats, error) { return s.stats(ctx) },
			})
		}),
	)
}

func dbModule() graft.Module {
	// E2E_DATABASE_DRIVER=pgx selects Postgres.
	if d := os.Getenv("E2E_DATABASE_DRIVER"); d == "pgx" || d == "postgres" {
		return db.Module(db.WithMigrations(migrationFilesPG, "migrationspg"), db.WithQueries(queryFiles, "queries"), reportingDatasource())
	}
	return db.Module(db.WithMigrations(migrationFiles, "migrations"), db.WithQueries(queryFiles, "queries"), reportingDatasource())
}
