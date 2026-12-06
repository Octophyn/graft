package db

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
	"testing/fstest"
)

type ckRow struct {
	ID       int64
	Customer string
	Extra    string
}

var (
	ckWide   = Many[NoParams, ckRow]("CkWide")
	ckNarrow = Many[NoParams, ckRow]("CkNarrow")
	ckScalar = One[NoParams, int]("CkScalar")
	ckMissed = One[NoParams, int]("CkNeverDefined")
)

func TestCheckQueries(t *testing.T) {
	d := newDB(t, MigrationSet{})
	exec(t, d, nqSchema)
	if err := d.LoadQueries(fstest.MapFS{"q/ck.sql": {Data: []byte(`
-- name: CkWide :many
SELECT id, customer, total FROM orders WHERE tenant_id = :tenant;

-- name: CkNarrow :many
SELECT id FROM orders WHERE tenant_id = :tenant;

-- name: CkScalar :one
SELECT id, total FROM orders WHERE tenant_id = :tenant;

-- name: CkStar :many
-- graft: tenant=off
SELECT * FROM orders;

-- name: CkWipe :exec
-- graft: tenant=off
DELETE FROM orders;
`)}}, "q"); err != nil {
		t.Fatal(err)
	}
	fs, err := d.CheckQueries(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	has := func(query, sev, substr string) bool {
		for _, f := range fs {
			if f.Query == query && f.Severity == sev && strings.Contains(f.Message, substr) {
				return true
			}
		}
		return false
	}
	for _, c := range []struct{ query, sev, substr string }{
		{"CkWide", "error", `column "total" has no field in db.ckRow`},
		{"CkWide", "warning", "fields the query does not return, left at their zero value: Extra"},
		{"CkNarrow", "warning", "Customer, Extra"},
		{"CkScalar", "error", "returns 2 columns, but its row type int holds one value"},
		{"CkStar", "warning", "SELECT *"},
		{"CkStar", "warning", "no declaration uses this query"},
		{"CkWipe", "warning", "DELETE without WHERE"},
		{"CkNeverDefined", "error", "no query file defines it"},
	} {
		if !has(c.query, c.sev, c.substr) {
			t.Errorf("missing %s %s: %q", c.sev, c.query, c.substr)
		}
	}
	if t.Failed() {
		for _, f := range fs {
			t.Logf("%+v", f)
		}
	}

	var out bytes.Buffer
	if err := d.toolCheck(context.Background(), nil, &out); err == nil || !strings.Contains(out.String(), "named queries checked") {
		t.Fatalf("the tool reports and fails on errors: %v\n%s", err, out.String())
	}
	out.Reset()
	_ = d.toolCheck(context.Background(), []string{"--json"}, &out)
	var doc struct {
		Queries  int            `json:"queries"`
		Findings []QueryFinding `json:"findings"`
	}
	if err := json.Unmarshal(out.Bytes(), &doc); err != nil || doc.Queries != 5 || len(doc.Findings) == 0 {
		t.Fatalf("json: %v %s", err, out.String())
	}
	_, _, _, _ = ckWide, ckNarrow, ckScalar, ckMissed
}
