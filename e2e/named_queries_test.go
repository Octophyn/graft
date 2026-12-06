package e2e

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/db"
	"github.com/Octophyn/graft/test"
)

// The named queries through the real app: loaded and checked at startup,
// run with generated row codecs (and, under GRAFT_NO_CODEGEN, by reflection:
// make generate-check runs this test both ways).
func TestNamedQueriesInTheApp(t *testing.T) {
	app := startHarness(t)
	d := test.Get[*db.DB](t, app)
	ctx := context.Background()

	if len(d.Queries()) != 5 {
		t.Fatalf("loaded: %+v", d.Queries())
	}
	at := time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC)
	body := "with a body"
	rows := []NoteImport{{Title: "alpha", Body: &body, CreatedAt: at}, {Title: "beta", CreatedAt: at}, {Title: "gamma", CreatedAt: at}}
	n, err := ImportNotes.Run(ctx, d, rows)
	if err != nil || n != 3 {
		t.Fatalf("import: %d %v", n, err)
	}
	titles, err := NoteTitles.Run(ctx, d, 100)
	if err != nil || len(titles) < 3 {
		t.Fatalf("titles: %v %v", titles, err)
	}
	found, err := SearchNotes.Run(ctx, d, NoteSearch{Pattern: "al%", Limit: 10})
	if err != nil || len(found) != 1 || found[0].Title != "alpha" || found[0].Body == nil || *found[0].Body != body {
		t.Fatalf("search by pattern: %+v %v", found, err)
	}
	ids := []int64{found[0].ID + 1, found[0].ID + 2}
	found, err = SearchNotes.Run(ctx, d, NoteSearch{Pattern: "none", IDs: ids, Limit: 10})
	if err != nil || len(found) != 2 || found[0].Title != "beta" || found[1].Body != nil {
		t.Fatalf("search by ids: %+v %v", found, err)
	}
	if r, err := RenameNote.Run(ctx, d, NoteRename{ID: ids[0], Title: "beta2"}); err != nil || r.RowsAffected != 1 {
		t.Fatalf("rename: %+v %v", r, err)
	}
	if _, err := TenantNoteCount.Run(ctx, d, db.NoParams{}); !errors.Is(err, db.ErrNoTenant) {
		t.Fatalf("a tenant query needs a tenant: %v", err)
	}
	if c, err := TenantNoteCount.Run(graft.WithTenant(ctx, "nobody"), d, db.NoParams{}); err != nil || c != 0 {
		t.Fatalf("count: %d %v", c, err)
	}
}
