package e2e

// Named queries: SQL in queries/*.sql, typed declarations here. graft
// generate emits their row codecs into graft_gen.go (no reflection), and the
// database checks them at startup (SQL, declarations, tenant filters).

import (
	"embed"
	"time"

	"github.com/Octophyn/graft/db"
)

//go:embed queries/*.sql
var queryFiles embed.FS

// NoteSearch are the parameters of SearchNotes.
type NoteSearch struct {
	Pattern string
	IDs     []int64 `db:"ids"`
	Limit   int
}

// NoteImport is one row of ImportNotes.
type NoteImport struct {
	Title     string
	Body      *string
	CreatedAt time.Time
}

// NoteRename are the parameters of RenameNote.
type NoteRename struct {
	ID    int64
	Title string
}

// The named queries of the e2e app.
var (
	SearchNotes     = db.Many[NoteSearch, Note]("SearchNotes")
	NoteTitles      = db.Many[int, string]("NoteTitles")
	TenantNoteCount = db.One[db.NoParams, int]("TenantNoteCount")
	ImportNotes     = db.CopyFrom[NoteImport]("ImportNotes")
	RenameNote      = db.Exec[NoteRename]("RenameNote")
)
