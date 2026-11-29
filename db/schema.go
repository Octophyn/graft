package db

import (
	"context"
	"encoding/json"
	"regexp"
	"sort"
	"strings"
)

// Schema drift detection.
//
// After every Up, Down or Resolve the migrator records a fingerprint of the
// live schema (a hash per table and index, written to the newest row of
// graft_migrations). Check later compares the live schema with it: a table or
// index that changed or vanished since is drift, typically a manual ALTER
// made in production. Objects that did not exist at recording time are not
// reported (other tools may legitimately add tables), and tables whose name
// starts with graft_ (the framework's own) are left out.

// transactionalDDL reports whether the dialect can roll back schema changes.
// Dialects that do not say are assumed to.
func transactionalDDL(d Dialect) bool {
	if t, ok := d.(TransactionalDDL); ok {
		return t.TransactionalDDL()
	}
	return true
}

func (m *Migrator) introspector() SchemaIntrospector {
	s, _ := m.db.dialect.(SchemaIntrospector)
	return s
}

func hashObjects(objs map[string]string) map[string]string {
	out := make(map[string]string, len(objs))
	for k, v := range objs {
		out[k] = sum(v)[:16]
	}
	return out
}

// recordSchema stores the fingerprint of the live schema on the newest applied
// migration (and clears it from the older rows). Failures are logged, never
// fatal: the migration itself already succeeded.
func (m *Migrator) recordSchema(ctx context.Context) {
	if err := m.storeSchema(ctx); err != nil {
		m.db.log.Warn("could not record the schema fingerprint; schema drift will not be checked until the next migration", "error", err)
	}
}

func (m *Migrator) storeSchema(ctx context.Context) error {
	in := m.introspector()
	if in == nil {
		return nil
	}
	pool := m.db.pool
	rows, err := m.applied(ctx, pool)
	if err != nil || len(rows) == 0 {
		return err
	}
	latest := rows[len(rows)-1]
	if latest.dirty {
		return nil
	}
	objs, err := in.SchemaObjects(ctx, pool)
	if err != nil {
		return err
	}
	data, err := json.Marshal(hashObjects(objs))
	if err != nil {
		return err
	}
	p := m.db.dialect.Placeholder
	if _, err := pool.ExecContext(ctx, "UPDATE "+migrationsTable+" SET schema_snapshot = NULL WHERE version <> "+p(1), latest.version); err != nil {
		return err
	}
	_, err = pool.ExecContext(ctx, "UPDATE "+migrationsTable+" SET schema_snapshot = "+p(1)+" WHERE version = "+p(2), string(data), latest.version)
	return err
}

// AcceptSchema records the live schema as the expected one, for after a manual
// change has been reviewed and deliberately kept.
func (m *Migrator) AcceptSchema(ctx context.Context) error {
	if m.introspector() == nil {
		return errNoIntrospection(m.db.dialect.Name())
	}
	if err := m.withLock(ctx, func(Conn) error { return m.storeSchema(ctx) }); err != nil {
		return err
	}
	m.refreshState(ctx)
	return nil
}

type errNoIntrospection string

func (e errNoIntrospection) Error() string {
	return "db: the " + string(e) + " dialect cannot describe its schema, so schema drift is not checked"
}

// schemaDiff compares the live schema with the recorded fingerprint.
func (m *Migrator) schemaDiff(ctx context.Context, applied []appliedRow) []SchemaDiff {
	in := m.introspector()
	if in == nil || len(applied) == 0 {
		return nil
	}
	latest := applied[len(applied)-1]
	if latest.snapshot == "" || latest.dirty {
		return nil
	}
	var want map[string]string
	if json.Unmarshal([]byte(latest.snapshot), &want) != nil {
		return nil
	}
	objs, err := in.SchemaObjects(ctx, m.db.pool)
	if err != nil {
		m.db.log.Warn("could not read the live schema to check for drift", "error", err)
		return nil
	}
	got := hashObjects(objs)
	var out []SchemaDiff
	for k, h := range want {
		switch g, ok := got[k]; {
		case !ok:
			out = append(out, SchemaDiff{Object: k, Change: "dropped"})
		case g != h:
			out = append(out, SchemaDiff{Object: k, Change: "changed"})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Object < out[j].Object })
	return out
}

// warnSchemaDrift logs drift found before a migration run, without stopping it.
func (m *Migrator) warnSchemaDrift(ctx context.Context, applied []appliedRow) {
	for _, d := range m.schemaDiff(ctx, applied) {
		m.db.log.Warn("schema drift: the live schema differs from what the migrations produced", "object", d.Object, "change", d.Change)
	}
}

// ---- per-dialect introspection

func internalTable(name string) bool { return strings.HasPrefix(strings.ToLower(name), "graft_") }

// collect runs a query whose first column names the owning table and joins the
// remaining columns of each row into one line, grouped by key.
func collect(ctx context.Context, c Conn, out map[string][]string, keyPrefix, query string, ncols int, keyOf func(cols []string) string) error {
	rows, err := c.QueryContext(ctx, query)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		cols := make([]string, ncols)
		dest := make([]any, ncols)
		for i := range cols {
			dest[i] = &cols[i]
		}
		if err := rows.Scan(dest...); err != nil {
			return err
		}
		if internalTable(cols[0]) {
			continue
		}
		k := keyPrefix + keyOf(cols)
		out[k] = append(out[k], strings.Join(cols[1:], "|"))
	}
	return rows.Err()
}

func joined(m map[string][]string) map[string]string {
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = strings.Join(v, "\n")
	}
	return out
}

func (postgres) SchemaObjects(ctx context.Context, c Conn) (map[string]string, error) {
	acc := map[string][]string{}
	byTable := func(cols []string) string { return cols[0] }
	if err := collect(ctx, c, acc, "table:", `SELECT table_name, column_name, data_type,
			COALESCE(character_maximum_length::text, ''), COALESCE(numeric_precision::text, ''), COALESCE(numeric_scale::text, ''),
			is_nullable, COALESCE(column_default, '')
		FROM information_schema.columns WHERE table_schema = current_schema() ORDER BY table_name, ordinal_position`, 8, byTable); err != nil {
		return nil, err
	}
	if err := collect(ctx, c, acc, "index:", `SELECT tablename, indexname, indexdef FROM pg_indexes
		WHERE schemaname = current_schema() ORDER BY indexname`, 3, func(cols []string) string { return cols[1] }); err != nil {
		return nil, err
	}
	if err := collect(ctx, c, acc, "constraint:", `SELECT c.relname, k.conname, pg_get_constraintdef(k.oid)
		FROM pg_constraint k JOIN pg_class c ON c.oid = k.conrelid
		WHERE k.connamespace = current_schema()::regnamespace ORDER BY k.conname`, 3, func(cols []string) string { return cols[0] + "." + cols[1] }); err != nil {
		return nil, err
	}
	return joined(acc), nil
}

func (mysql) TransactionalDDL() bool { return false }

func (mysql) SchemaObjects(ctx context.Context, c Conn) (map[string]string, error) {
	acc := map[string][]string{}
	if err := collect(ctx, c, acc, "table:", `SELECT TABLE_NAME, COLUMN_NAME, COLUMN_TYPE, IS_NULLABLE,
			COALESCE(COLUMN_DEFAULT, '<null>'), EXTRA, COALESCE(COLLATION_NAME, '')
		FROM information_schema.COLUMNS WHERE TABLE_SCHEMA = DATABASE() ORDER BY TABLE_NAME, ORDINAL_POSITION`, 7,
		func(cols []string) string { return cols[0] }); err != nil {
		return nil, err
	}
	if err := collect(ctx, c, acc, "index:", `SELECT TABLE_NAME, INDEX_NAME, CAST(NON_UNIQUE AS CHAR), COLUMN_NAME
		FROM information_schema.STATISTICS WHERE TABLE_SCHEMA = DATABASE() ORDER BY TABLE_NAME, INDEX_NAME, SEQ_IN_INDEX`, 4,
		func(cols []string) string { return cols[0] + "." + cols[1] }); err != nil {
		return nil, err
	}
	if err := collect(ctx, c, acc, "constraint:", `SELECT TABLE_NAME, CONSTRAINT_NAME, COLUMN_NAME, REFERENCED_TABLE_NAME, REFERENCED_COLUMN_NAME
		FROM information_schema.KEY_COLUMN_USAGE WHERE TABLE_SCHEMA = DATABASE() AND REFERENCED_TABLE_NAME IS NOT NULL
		ORDER BY TABLE_NAME, CONSTRAINT_NAME, ORDINAL_POSITION`, 5,
		func(cols []string) string { return cols[0] + "." + cols[1] }); err != nil {
		return nil, err
	}
	return joined(acc), nil
}

var spaces = regexp.MustCompile(`\s+`)

func (sqlite) SchemaObjects(ctx context.Context, c Conn) (map[string]string, error) {
	acc := map[string][]string{}
	if err := collect(ctx, c, acc, "", `SELECT tbl_name, type || ':' || name, COALESCE(sql, '') FROM sqlite_master
		WHERE name NOT LIKE 'sqlite\_%' ESCAPE '\' ORDER BY name`, 3, func(cols []string) string { return cols[1] }); err != nil {
		return nil, err
	}
	out := joined(acc)
	for k, v := range out {
		out[k] = spaces.ReplaceAllString(v, " ")
	}
	return out, nil
}
