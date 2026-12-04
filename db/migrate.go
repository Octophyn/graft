package db

import (
	"context"
	"crypto/sha256"
	stdsql "database/sql"
	"database/sql/driver"
	"encoding/hex"
	"fmt"
	"io/fs"
	"math"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// MigrationSet is where embedded migrations live. Files are named
//
//	001_create_users.up.sql      applied in version order
//	001_create_users.down.sql    optional, used by Down
//
// and are typically embedded:
//
//	//go:embed migrations/*.sql
//	var migrations embed.FS
//	db.Module(db.WithMigrations(migrations, "migrations"))
//
// A file may start with comment lines holding directives. The one that exists
// today is
//
//	-- graft:no-transaction
//
// which runs the file outside a transaction (needed for statements such as
// Postgres's CREATE INDEX CONCURRENTLY). On a database whose DDL is not
// transactional anyway (MySQL) every migration runs that way; either way the
// migration is first recorded as dirty and cleared when it finishes, so a crash
// or failure part-way is visible and blocks further migrations until a human
// resolves it (Migrator.Resolve, `graft migrate resolve`).
type MigrationSet struct {
	FS  fs.FS
	Dir string
}

// Migration is one versioned change.
type Migration struct {
	Version  int64
	Name     string
	Up, Down string
	Checksum string
	// DownChecksum is the checksum of the .down.sql file ("" when there is none).
	DownChecksum string
	// NoTransaction is true when the up file carries the graft:no-transaction directive.
	NoTransaction bool
}

// MigrationStatus describes a migration's state.
type MigrationStatus struct {
	Version   int64
	Name      string
	Applied   bool
	AppliedAt time.Time
	Drift     bool // applied, but the file changed since
	// DownDrift is true when the .down.sql changed since the migration was applied.
	DownDrift bool
	// Dirty is true when a run of this migration (or its revert) did not finish.
	Dirty bool
	// Missing is true when the migration is recorded as applied but its file is gone.
	Missing bool
}

// ProblemKind classifies a Problem.
type ProblemKind string

// The kinds of Problem a Report can hold.
const (
	ProblemMissingFile  ProblemKind = "missing_file"
	ProblemChecksum     ProblemKind = "checksum_mismatch"
	ProblemOutOfOrder   ProblemKind = "out_of_order"
	ProblemDirty        ProblemKind = "dirty"
	ProblemDownChecksum ProblemKind = "down_checksum_mismatch"
	ProblemSchemaDrift  ProblemKind = "schema_drift"
)

// Problem is one thing wrong with the migration history or the schema.
// Errors stop Up and Down; warnings are reported (and fail only a strict check).
type Problem struct {
	Kind    ProblemKind `json:"kind"`
	Version int64       `json:"version,omitempty"`
	Name    string      `json:"name,omitempty"`
	Detail  string      `json:"detail"`
	Warning bool        `json:"warning,omitempty"`
}

// Error formats the problem the way Up and Down report it.
func (p Problem) Error() string {
	if p.Version == 0 && p.Name == "" {
		return "db: " + p.Detail
	}
	return fmt.Sprintf("db: migration %d_%s %s", p.Version, p.Name, p.Detail)
}

// SchemaDiff is one database object whose live definition no longer matches
// what the migrations produced.
type SchemaDiff struct {
	Object string `json:"object"`
	Change string `json:"change"` // "changed" or "dropped"
}

// Report is the result of Migrator.Check: everything known about the history
// and the schema, read without changing the database.
type Report struct {
	Migrations []MigrationStatus `json:"-"`
	// Pending is how many known migrations are not applied yet.
	Pending     int          `json:"pending"`
	Problems    []Problem    `json:"problems,omitempty"`
	SchemaDrift []SchemaDiff `json:"schema_drift,omitempty"`
	// Note explains a degraded result, for example a history table that could
	// not be read (usually because it does not exist yet).
	Note string `json:"note,omitempty"`
}

// Failed reports whether the report should fail a check: any error-level
// problem, or pending migrations; with strict also warnings.
func (r Report) Failed(strict bool) bool {
	if r.Pending > 0 {
		return true
	}
	for _, p := range r.Problems {
		if !p.Warning || strict {
			return true
		}
	}
	return false
}

// Err is Failed(false) as an error describing what is wrong, or nil.
func (r Report) Err() error {
	var parts []string
	for _, p := range r.Problems {
		if !p.Warning {
			parts = append(parts, p.Error())
		}
	}
	if r.Pending > 0 {
		parts = append(parts, fmt.Sprintf("db: %d migration(s) pending: run them (graft migrate up) before starting this version", r.Pending))
	}
	if len(parts) == 0 {
		return nil
	}
	return fmt.Errorf("%s", strings.Join(parts, "; "))
}

const migrationsTable = "graft_migrations"
const migrationLockKey = 0x67726166 // "graf"

var migrationFile = regexp.MustCompile(`^(\d+)_([A-Za-z0-9_\-]+)\.(up|down)\.sql$`)

// Migrator applies and reverts migrations. Safe to run from many instances at
// once on databases with advisory locks (Postgres, MySQL).
type Migrator struct {
	db    *DB
	migs  []Migration
	state atomic.Pointer[migState]
}

// migState is the last observed state, kept for metrics.
type migState struct{ pending, errors, warnings, dirty int }

func newMigrator(d *DB, set MigrationSet) (*Migrator, error) {
	m := &Migrator{db: d}
	if set.FS == nil {
		return m, nil
	}
	entries, err := fs.ReadDir(set.FS, set.Dir)
	if err != nil {
		return nil, fmt.Errorf("db: reading migrations in %q: %w", set.Dir, err)
	}
	byVersion := map[int64]*Migration{}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		sub := migrationFile.FindStringSubmatch(e.Name())
		if sub == nil {
			return nil, fmt.Errorf("db: migration file %q must be named <version>_<name>.up.sql or .down.sql", e.Name())
		}
		v, err := strconv.ParseInt(sub[1], 10, 64)
		if err != nil {
			return nil, fmt.Errorf("db: migration file %q: version is too large", e.Name())
		}
		body, err := fs.ReadFile(set.FS, path.Join(set.Dir, e.Name())) // path.Join, so Dir "." (files at the root of the FS) works
		if err != nil {
			return nil, err
		}
		mig := byVersion[v]
		if mig == nil {
			mig = &Migration{Version: v, Name: sub[2]}
			byVersion[v] = mig
		} else if mig.Name != sub[2] {
			return nil, fmt.Errorf("db: version %d has two names: %q and %q", v, mig.Name, sub[2])
		}
		if sub[3] == "up" {
			mig.Up = string(body)
		} else {
			mig.Down = string(body)
		}
	}
	for _, mig := range byVersion {
		if strings.TrimSpace(mig.Up) == "" {
			return nil, fmt.Errorf("db: migration %d_%s has no .up.sql", mig.Version, mig.Name)
		}
		mig.Checksum = sum(mig.Up)
		if strings.TrimSpace(mig.Down) != "" {
			mig.DownChecksum = sum(mig.Down)
		}
		mig.NoTransaction = hasDirective(mig.Up, "no-transaction")
		m.migs = append(m.migs, *mig)
	}
	sort.Slice(m.migs, func(i, j int) bool { return m.migs[i].Version < m.migs[j].Version })
	return m, nil
}

func sum(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

// hasDirective reports whether the leading comment block of a migration file
// holds "-- graft:<name>".
func hasDirective(body, name string) bool {
	for _, line := range strings.Split(body, "\n") {
		l := strings.TrimSpace(line)
		if l == "" {
			continue
		}
		if !strings.HasPrefix(l, "--") {
			return false
		}
		if strings.EqualFold(strings.TrimSpace(strings.TrimPrefix(l, "--")), "graft:"+name) {
			return true
		}
	}
	return false
}

func (m *Migrator) count() int { return len(m.migs) }

// Migrations returns the known migrations in version order.
func (m *Migrator) Migrations() []Migration { return append([]Migration(nil), m.migs...) }

func (m *Migrator) file(version int64) (Migration, bool) {
	for _, mg := range m.migs {
		if mg.Version == version {
			return mg, true
		}
	}
	return Migration{}, false
}

type appliedRow struct {
	version      int64
	name         string
	checksum     string
	downChecksum string
	appliedAt    time.Time
	dirty        bool
	snapshot     string
}

// historyColumns are the columns added after the first release of the table;
// ensureTable adds any that are missing to an existing table.
var historyColumns = []struct{ name, ddl string }{
	{"down_checksum", "down_checksum VARCHAR(64) NOT NULL DEFAULT ''"},
	{"dirty", "dirty SMALLINT NOT NULL DEFAULT 0"},
	{"schema_snapshot", ""}, // type depends on the dialect
}

func (m *Migrator) snapshotType() string {
	if m.db.dialect.Name() == "mysql" {
		return "LONGTEXT"
	}
	return "TEXT"
}

func (m *Migrator) ensureTable(ctx context.Context, c Conn) error {
	_, err := c.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS `+migrationsTable+` (
		version BIGINT PRIMARY KEY, name VARCHAR(255) NOT NULL,
		checksum VARCHAR(64) NOT NULL, applied_at TIMESTAMP NOT NULL,
		down_checksum VARCHAR(64) NOT NULL DEFAULT '', dirty SMALLINT NOT NULL DEFAULT 0,
		schema_snapshot `+m.snapshotType()+` NULL)`)
	if err != nil {
		return err
	}
	// A table created by an earlier version lacks the newer columns.
	for _, col := range historyColumns {
		if _, perr := c.ExecContext(ctx, "SELECT "+col.name+" FROM "+migrationsTable+" WHERE 1 = 0"); perr == nil {
			continue
		}
		ddl := col.ddl
		if ddl == "" {
			ddl = col.name + " " + m.snapshotType() + " NULL"
		}
		if _, aerr := c.ExecContext(ctx, "ALTER TABLE "+migrationsTable+" ADD COLUMN "+ddl); aerr != nil {
			// another instance may have added it between the probe and the ALTER
			if _, perr := c.ExecContext(ctx, "SELECT "+col.name+" FROM "+migrationsTable+" WHERE 1 = 0"); perr != nil {
				return fmt.Errorf("upgrading %s (adding %s): %w", migrationsTable, col.name, aerr)
			}
		}
	}
	return nil
}

// applied reads the history. It does not create the table; a table that
// predates the newer columns is read through the legacy column set.
func (m *Migrator) applied(ctx context.Context, c Conn) ([]appliedRow, error) {
	rows, err := c.QueryContext(ctx, "SELECT version, name, checksum, down_checksum, applied_at, dirty, schema_snapshot FROM "+migrationsTable+" ORDER BY version")
	if err != nil {
		return m.appliedLegacy(ctx, c, err)
	}
	defer rows.Close()
	var out []appliedRow
	for rows.Next() {
		var r appliedRow
		var dirty int
		var snap stdsql.NullString
		if err := rows.Scan(&r.version, &r.name, &r.checksum, &r.downChecksum, &r.appliedAt, &dirty, &snap); err != nil {
			return nil, err
		}
		r.dirty, r.snapshot = dirty != 0, snap.String
		out = append(out, r)
	}
	return out, rows.Err()
}

func (m *Migrator) appliedLegacy(ctx context.Context, c Conn, first error) ([]appliedRow, error) {
	rows, err := c.QueryContext(ctx, "SELECT version, name, checksum, applied_at FROM "+migrationsTable+" ORDER BY version")
	if err != nil {
		return nil, first
	}
	defer rows.Close()
	var out []appliedRow
	for rows.Next() {
		var r appliedRow
		if err := rows.Scan(&r.version, &r.name, &r.checksum, &r.appliedAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// lock takes the cluster-wide migration lock, giving up after the configured
// timeout instead of waiting for ever behind a stuck or crashed holder.
func (m *Migrator) lock(ctx context.Context, conn Conn) (func() error, error) {
	if l, ok := m.db.dialect.(AdvisoryLocker); ok {
		return l.AdvisoryLock(ctx, conn, migrationLockKey, m.db.cfg.MigrateLockTimeout)
	}
	return func() error { return nil }, nil
}

// withLock runs fn on one dedicated connection holding the advisory lock.
func (m *Migrator) withLock(ctx context.Context, fn func(c Conn) error) error {
	if _, ok := m.db.dialect.(AdvisoryLocker); !ok {
		return fn(m.db.pool)
	}
	conn, err := m.db.pool.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	release, err := m.lock(ctx, conn)
	if err != nil {
		return fmt.Errorf("db: migration lock: %w", err)
	}
	defer func() {
		if err := release(); err != nil {
			// A lock we could not release must not go back into the pool still held.
			m.db.log.Warn("could not release the migration lock; discarding its connection", "error", err)
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		}
	}()
	return fn(conn)
}

// analyse checks the applied history against the files.
func (m *Migrator) analyse(applied []appliedRow) []Problem {
	var out []Problem
	var latest int64
	done := map[int64]bool{}
	for _, a := range applied {
		f, ok := m.file(a.version)
		switch {
		case a.dirty:
			out = append(out, Problem{Kind: ProblemDirty, Version: a.version, Name: a.name, Detail: "is marked dirty: a run of it was interrupted or failed part-way. Inspect the schema by hand, then record the outcome with `graft migrate resolve " +
				strconv.FormatInt(a.version, 10) + " --applied` (the change is in place) or `--rolled-back` (it is not)"})
		case !ok:
			out = append(out, Problem{Kind: ProblemMissingFile, Version: a.version, Name: a.name, Detail: "is applied but its file is missing: was it deleted?"})
		case f.Checksum != a.checksum:
			out = append(out, Problem{Kind: ProblemChecksum, Version: a.version, Name: a.name, Detail: "was edited after it was applied (checksum mismatch); add a new migration instead"})
		case a.downChecksum != "" && f.DownChecksum != a.downChecksum:
			out = append(out, Problem{Kind: ProblemDownChecksum, Version: a.version, Name: a.name, Warning: true,
				Detail: "has a .down.sql that changed since it was applied: a rollback would not run what was reviewed with it"})
		}
		done[a.version] = true
		latest = max(latest, a.version)
	}
	for _, mg := range m.migs {
		if !done[mg.Version] && mg.Version < latest {
			out = append(out, Problem{Kind: ProblemOutOfOrder, Version: mg.Version, Name: mg.Name,
				Detail: fmt.Sprintf("is new but older than the latest applied version %d; renumber it", latest)})
		}
	}
	return out
}

// validate is analyse reduced to its first error-level problem.
func (m *Migrator) validate(applied []appliedRow) error {
	for _, p := range m.analyse(applied) {
		if !p.Warning {
			return p
		}
	}
	return nil
}

func (m *Migrator) statuses(applied []appliedRow) []MigrationStatus {
	by := map[int64]appliedRow{}
	for _, a := range applied {
		by[a.version] = a
	}
	var out []MigrationStatus
	for _, mg := range m.migs {
		st := MigrationStatus{Version: mg.Version, Name: mg.Name}
		if a, ok := by[mg.Version]; ok {
			st.Applied, st.AppliedAt, st.Dirty = true, a.appliedAt, a.dirty
			st.Drift = a.checksum != mg.Checksum
			st.DownDrift = a.downChecksum != "" && a.downChecksum != mg.DownChecksum
		}
		out = append(out, st)
	}
	for _, a := range applied {
		if _, ok := m.file(a.version); !ok {
			out = append(out, MigrationStatus{Version: a.version, Name: a.name, Applied: true, AppliedAt: a.appliedAt, Dirty: a.dirty, Missing: true})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Version < out[j].Version })
	return out
}

// backfill records the down checksum of rows written before it existed, so
// edits to those .down.sql files are detected from now on.
func (m *Migrator) backfill(ctx context.Context, c Conn, applied []appliedRow) {
	for _, a := range applied {
		f, ok := m.file(a.version)
		if !ok || a.downChecksum != "" || f.DownChecksum == "" || a.checksum != f.Checksum {
			continue
		}
		_, _ = c.ExecContext(ctx, "UPDATE "+migrationsTable+" SET down_checksum = "+m.db.dialect.Placeholder(1)+" WHERE version = "+m.db.dialect.Placeholder(2), f.DownChecksum, a.version)
	}
}

// prepared runs fn with the lock held, the table in place and the history
// validated.
func (m *Migrator) prepared(ctx context.Context, fn func(c Conn, applied []appliedRow) error) error {
	return m.withLock(ctx, func(c Conn) error {
		if err := m.ensureTable(ctx, c); err != nil {
			return fmt.Errorf("db: creating %s: %w", migrationsTable, err)
		}
		applied, err := m.applied(ctx, c)
		if err != nil {
			return err
		}
		if err := m.validate(applied); err != nil {
			return err
		}
		m.backfill(ctx, c, applied)
		return fn(c, applied)
	})
}

// Up applies every pending migration, each in its own transaction, and
// returns the ones applied.
func (m *Migrator) Up(ctx context.Context) ([]Migration, error) { return m.UpTo(ctx, math.MaxInt64) }

// UpTo applies the pending migrations up to and including version.
func (m *Migrator) UpTo(ctx context.Context, version int64) ([]Migration, error) {
	var done []Migration
	err := m.prepared(ctx, func(c Conn, applied []appliedRow) error {
		m.warnSchemaDrift(ctx, applied)
		have := map[int64]bool{}
		for _, a := range applied {
			have[a.version] = true
		}
		for _, mg := range m.migs {
			if have[mg.Version] || mg.Version > version {
				continue
			}
			if err := m.apply(ctx, mg, true); err != nil {
				return fmt.Errorf("db: migration %d_%s failed: %w", mg.Version, mg.Name, err)
			}
			done = append(done, mg)
		}
		return nil
	})
	if len(done) > 0 {
		m.recordSchema(ctx)
	}
	m.refreshState(ctx)
	return done, err
}

// Pending lists the migrations that Up would apply, without changing anything.
func (m *Migrator) Pending(ctx context.Context) ([]Migration, error) {
	applied, err := m.applied(ctx, m.db.pool)
	if err != nil {
		applied = nil // no history yet: everything is pending
	}
	have := map[int64]bool{}
	for _, a := range applied {
		have[a.version] = true
	}
	var out []Migration
	for _, mg := range m.migs {
		if !have[mg.Version] {
			out = append(out, mg)
		}
	}
	return out, nil
}

// Down reverts the latest n applied migrations (each needs a .down.sql).
func (m *Migrator) Down(ctx context.Context, n int) ([]Migration, error) {
	return m.down(ctx, func(_ appliedRow, reverted int) bool { return reverted < n })
}

// DownTo reverts every applied migration newer than version, newest first.
func (m *Migrator) DownTo(ctx context.Context, version int64) ([]Migration, error) {
	return m.down(ctx, func(a appliedRow, _ int) bool { return a.version > version })
}

func (m *Migrator) down(ctx context.Context, more func(a appliedRow, reverted int) bool) ([]Migration, error) {
	var reverted []Migration
	err := m.prepared(ctx, func(c Conn, applied []appliedRow) error {
		for i := len(applied) - 1; i >= 0 && more(applied[i], len(reverted)); i-- {
			mg, _ := m.file(applied[i].version)
			if strings.TrimSpace(mg.Down) == "" {
				return fmt.Errorf("db: migration %d_%s has no .down.sql", mg.Version, mg.Name)
			}
			if err := m.apply(ctx, mg, false); err != nil {
				return fmt.Errorf("db: reverting %d_%s failed: %w", mg.Version, mg.Name, err)
			}
			reverted = append(reverted, mg)
		}
		return nil
	})
	if len(reverted) > 0 {
		m.recordSchema(ctx)
	}
	m.refreshState(ctx)
	return reverted, err
}

// apply runs one migration and records (or removes) it. A migration that runs
// in a transaction does both atomically; one that cannot (graft:no-transaction,
// or a database without transactional DDL) is recorded as dirty first and
// cleared when it finishes, so an interruption cannot go unnoticed.
func (m *Migrator) apply(ctx context.Context, mg Migration, up bool) error {
	d := m.db
	body := mg.Up
	if !up {
		body = mg.Down
	}
	start := time.Now()
	noTx := hasDirective(body, "no-transaction") || !transactionalDDL(d.dialect)
	var err error
	if noTx {
		err = m.applyDirty(ctx, mg, up, body)
	} else {
		err = d.Tx(ctx, func(ctx context.Context) error {
			if _, err := d.Exec(ctx, body); err != nil {
				return err
			}
			if up {
				return m.insertRow(ctx, mg, false)
			}
			_, err := d.Exec(ctx, "DELETE FROM "+migrationsTable+" WHERE version = "+d.dialect.Placeholder(1), mg.Version)
			return err
		})
	}
	if err != nil {
		return m.hint(err)
	}
	verb := "migration applied"
	if !up {
		verb = "migration reverted"
	}
	d.log.Info(verb, "version", mg.Version, "name", mg.Name, "took", time.Since(start).Round(time.Millisecond), "transactional", !noTx)
	return nil
}

func (m *Migrator) insertRow(ctx context.Context, mg Migration, dirty bool) error {
	d := m.db
	p := d.dialect.Placeholder
	flag := 0
	if dirty {
		flag = 1
	}
	_, err := d.Exec(ctx, "INSERT INTO "+migrationsTable+" (version, name, checksum, applied_at, down_checksum, dirty) VALUES ("+
		p(1)+", "+p(2)+", "+p(3)+", "+p(4)+", "+p(5)+", "+strconv.Itoa(flag)+")",
		mg.Version, mg.Name, mg.Checksum, time.Now().UTC(), mg.DownChecksum)
	return err
}

func (m *Migrator) applyDirty(ctx context.Context, mg Migration, up bool, body string) error {
	d := m.db
	p := d.dialect.Placeholder
	if up {
		if err := m.insertRow(ctx, mg, true); err != nil {
			return err
		}
	} else if _, err := d.Exec(ctx, "UPDATE "+migrationsTable+" SET dirty = 1 WHERE version = "+p(1), mg.Version); err != nil {
		return err
	}
	if _, err := d.Exec(ctx, body); err != nil {
		return fmt.Errorf("%w (the migration is left marked dirty because it ran outside a transaction: check what was applied, then `graft migrate resolve %d --applied|--rolled-back`)", err, mg.Version)
	}
	if up {
		_, err := d.Exec(ctx, "UPDATE "+migrationsTable+" SET dirty = 0 WHERE version = "+p(1), mg.Version)
		return err
	}
	_, err := d.Exec(ctx, "DELETE FROM "+migrationsTable+" WHERE version = "+p(1), mg.Version)
	return err
}

// hint adds advice to the one MySQL failure that has a well-known cause.
func (m *Migrator) hint(err error) error {
	if m.db.dialect.Name() == "mysql" && strings.Contains(err.Error(), "1064") && !strings.Contains(strings.ToLower(m.db.cfg.DSN), "multistatements=true") {
		return fmt.Errorf("%w (a migration file with several statements needs multiStatements=true in the MySQL DSN)", err)
	}
	return err
}

// Resolve settles a migration left dirty by an interrupted or failed run, once
// you have looked at the schema. With applied=true the migration is recorded
// as applied (its change is in place); with applied=false its record is
// removed (the change is not in place, so Up will run it again).
func (m *Migrator) Resolve(ctx context.Context, version int64, applied bool) error {
	err := m.withLock(ctx, func(c Conn) error {
		if err := m.ensureTable(ctx, c); err != nil {
			return err
		}
		rows, err := m.applied(ctx, c)
		if err != nil {
			return err
		}
		var row *appliedRow
		for i := range rows {
			if rows[i].version == version {
				row = &rows[i]
			}
		}
		if row == nil || !row.dirty {
			return fmt.Errorf("db: migration %d is not marked dirty: nothing to resolve", version)
		}
		ph := m.db.dialect.Placeholder
		if !applied {
			_, err = c.ExecContext(ctx, "DELETE FROM "+migrationsTable+" WHERE version = "+ph(1), version)
			return err
		}
		mg, ok := m.file(version)
		if !ok {
			return fmt.Errorf("db: migration %d has no file to record as applied", version)
		}
		_, err = c.ExecContext(ctx, "UPDATE "+migrationsTable+" SET dirty = 0, checksum = "+ph(1)+", down_checksum = "+ph(2)+" WHERE version = "+ph(3),
			mg.Checksum, mg.DownChecksum, version)
		return err
	})
	if err == nil {
		m.recordSchema(ctx)
	}
	m.refreshState(ctx)
	return err
}

// Status lists every known migration and whether it is applied. It only
// reads: a database without a history table reports everything as pending.
func (m *Migrator) Status(ctx context.Context) ([]MigrationStatus, error) {
	rep, err := m.inspect(ctx, false)
	return rep.Migrations, err
}

// Check reads the history and the live schema and reports everything wrong:
// pending migrations, edited, missing, out-of-order or dirty migrations, and
// schema drift (objects changed outside the migrations). It changes nothing,
// so it is safe with a read-only database account.
func (m *Migrator) Check(ctx context.Context) (Report, error) { return m.inspect(ctx, true) }

func (m *Migrator) inspect(ctx context.Context, schema bool) (Report, error) {
	var rep Report
	applied, err := m.applied(ctx, m.db.pool)
	if err != nil {
		// Most likely the table does not exist yet. Say what was seen, and carry on
		// as if nothing were applied: running Up would surface a real failure.
		rep.Note = "migration history not readable (" + err.Error() + "): treating every migration as pending"
		applied = nil
	}
	rep.Migrations = m.statuses(applied)
	for _, st := range rep.Migrations {
		if !st.Applied {
			rep.Pending++
		}
	}
	rep.Problems = m.analyse(applied)
	if schema {
		for _, diff := range m.schemaDiff(ctx, applied) {
			rep.SchemaDrift = append(rep.SchemaDrift, diff)
			rep.Problems = append(rep.Problems, Problem{Kind: ProblemSchemaDrift, Detail: fmt.Sprintf("%s %s outside the migrations (a manual change?): record it in a migration, or accept it with `graft migrate accept-schema`", diff.Object, diff.Change)})
		}
	}
	m.setState(rep)
	return rep, nil
}

func (m *Migrator) setState(rep Report) {
	s := &migState{pending: rep.Pending}
	for _, p := range rep.Problems {
		if p.Kind == ProblemDirty {
			s.dirty++
		}
		if p.Warning || p.Kind == ProblemSchemaDrift {
			s.warnings++
		} else {
			s.errors++
		}
	}
	m.state.Store(s)
}

// refreshState re-reads the history after a run so the metrics reflect it.
func (m *Migrator) refreshState(ctx context.Context) {
	if m.count() > 0 {
		_, _ = m.inspect(ctx, false)
	}
}
