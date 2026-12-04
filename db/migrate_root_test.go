package db

import (
	"context"
	"testing"
	"testing/fstest"
)

// Migrations embedded at the root of a package (//go:embed *.sql) are found
// with Dir ".".
func TestMigrationsAtTheRootOfTheFS(t *testing.T) {
	d := newDB(t, MigrationSet{Dir: ".", FS: fstest.MapFS{
		"001_t.up.sql":   {Data: []byte("CREATE TABLE root_t (id INTEGER);")},
		"001_t.down.sql": {Data: []byte("DROP TABLE root_t;")},
	}})
	if _, err := d.Exec(context.Background(), "INSERT INTO root_t (id) VALUES (1)"); err != nil {
		t.Fatalf("the migration at the root was not applied: %v", err)
	}
}
