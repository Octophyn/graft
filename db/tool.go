package db

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/Octophyn/graft"
)

// The operator side of migrations: `GRAFT_TOOL="migrate <command>" ./app`, which
// is what `graft migrate` runs. Because it is the application binary that runs
// them, the files, the drivers and the configuration are exactly the ones this
// build ships and runs with, so there is no second copy of any of them to keep
// in step.
//
//	migrate up [--to V] [--dry-run]
//	migrate down [N | --to V] [--dry-run] [--yes]
//	migrate status [--json]
//	migrate check [--strict] [--json]
//	migrate resolve V --applied|--rolled-back [--yes]
//	migrate accept-schema [--yes]
//	migrate redo [--yes]           roll back the newest migration and apply it again
//
// Add --datasource NAME (or "all") to act on a datasource declared with
// WithDatasource instead of the default database. In the prod profiles the
// commands that rewrite history (down, resolve, accept-schema) need --yes.

type toolArgs struct {
	cmd                                          string
	pos                                          []string
	datasource                                   string
	to                                           *int64
	dryRun, yes, asJSON, strict, applied, rolled bool
}

func parseToolArgs(args []string) (toolArgs, error) {
	var t toolArgs
	if len(args) == 0 {
		return t, fmt.Errorf("migrate: missing command (up, down, redo, status, check, resolve, accept-schema)")
	}
	t.cmd = args[0]
	for i := 1; i < len(args); i++ {
		a := args[i]
		if !strings.HasPrefix(a, "--") {
			t.pos = append(t.pos, a)
			continue
		}
		key, val, has := strings.Cut(a[2:], "=")
		value := func() (string, error) {
			if has {
				return val, nil
			}
			if i+1 >= len(args) {
				return "", fmt.Errorf("migrate: --%s needs a value", key)
			}
			i++
			return args[i], nil
		}
		var err error
		switch key {
		case "datasource":
			t.datasource, err = value()
		case "to":
			var v string
			if v, err = value(); err == nil {
				n, perr := strconv.ParseInt(v, 10, 64)
				if perr != nil {
					return t, fmt.Errorf("migrate: --to wants a version number, got %q", v)
				}
				t.to = &n
			}
		case "dry-run":
			t.dryRun = true
		case "yes":
			t.yes = true
		case "json":
			t.asJSON = true
		case "strict":
			t.strict = true
		case "applied":
			t.applied = true
		case "rolled-back":
			t.rolled = true
		default:
			return t, fmt.Errorf("migrate: unknown flag --%s", key)
		}
		if err != nil {
			return t, err
		}
	}
	return t, nil
}

func (d *DB) prod() bool { return d.profile == "prod" || d.profile == "production" }

// RunTool implements graft.ToolRunner for the default database.
//
// Internal: part of the protocol between the graft CLI and applications.
func (d *DB) RunTool(ctx context.Context, name string, args []string, out io.Writer) (bool, error) {
	if name == "db" {
		return true, d.runDBTool(ctx, args, out)
	}
	if name != "migrate" {
		return false, nil
	}
	t, err := parseToolArgs(args)
	if err != nil {
		return true, err
	}
	if t.datasource != "" && t.datasource != DefaultDatasource {
		return false, nil // the Datasources component handles named databases
	}
	return true, d.runMigrate(ctx, DefaultDatasource, t, out)
}

// RunTool implements graft.ToolRunner for the declared datasources.
//
// Internal: part of the protocol between the graft CLI and applications.
func (ds *Datasources) RunTool(ctx context.Context, name string, args []string, out io.Writer) (bool, error) {
	if name != "migrate" {
		return false, nil
	}
	t, err := parseToolArgs(args)
	if err != nil {
		return false, nil // the default database reports the usage error
	}
	switch t.datasource {
	case "", DefaultDatasource:
		return false, nil
	case "all":
		var errs []error
		for _, n := range ds.Names() {
			d, _ := ds.Get(n)
			fmt.Fprintf(out, "== datasource %s\n", n)
			if err := d.runMigrate(ctx, n, t, out); err != nil {
				errs = append(errs, fmt.Errorf("datasource %s: %w", n, err))
			}
		}
		return true, joinErrs(errs)
	}
	d, err := ds.Get(t.datasource)
	if err != nil {
		return true, err
	}
	return true, d.runMigrate(ctx, t.datasource, t, out)
}

func joinErrs(errs []error) error {
	switch len(errs) {
	case 0:
		return nil
	case 1:
		return errs[0]
	}
	var parts []string
	for _, e := range errs {
		parts = append(parts, e.Error())
	}
	return fmt.Errorf("%s", strings.Join(parts, "; "))
}

func (d *DB) runMigrate(ctx context.Context, ds string, t toolArgs, out io.Writer) error {
	m := d.migrator
	if m.count() == 0 {
		fmt.Fprintf(out, "datasource %s: no migrations are configured\n", ds)
		return nil
	}
	pctx, cancel := context.WithTimeout(ctx, d.cfg.PingTimeout)
	defer cancel()
	if err := d.pool.PingContext(pctx); err != nil {
		return fmt.Errorf("cannot reach the %s database: %w", d.dialect.Name(), err)
	}
	guard := func() error {
		if d.prod() && !t.yes {
			return fmt.Errorf("migrate %s rewrites migration history and the profile is %q: add --yes to confirm", t.cmd, d.profile)
		}
		return nil
	}
	switch t.cmd {
	case "up":
		return d.toolUp(ctx, t, out)
	case "down":
		if err := guard(); err != nil {
			return err
		}
		return d.toolDown(ctx, t, out)
	case "redo":
		if err := guard(); err != nil {
			return err
		}
		down := t
		down.pos, down.to = []string{"1"}, nil
		if err := d.toolDown(ctx, down, out); err != nil {
			return err
		}
		up := t
		up.to = nil
		return d.toolUp(ctx, up, out)
	case "status":
		sts, err := m.Status(ctx)
		if err != nil {
			return err
		}
		if t.asJSON {
			return writeJSON(out, statusJSON(sts))
		}
		printStatus(out, sts)
		return nil
	case "check":
		rep, err := m.Check(ctx)
		if err != nil {
			return err
		}
		if t.asJSON {
			if err := writeJSON(out, map[string]any{"pending": rep.Pending, "problems": rep.Problems, "schema_drift": rep.SchemaDrift,
				"note": rep.Note, "migrations": statusJSON(rep.Migrations)}); err != nil {
				return err
			}
		} else {
			printStatus(out, rep.Migrations)
			for _, p := range rep.Problems {
				level := "ERROR"
				if p.Warning {
					level = "warning"
				}
				fmt.Fprintf(out, "%s: %s\n", level, p.Error())
			}
			if rep.Note != "" {
				fmt.Fprintln(out, "note:", rep.Note)
			}
		}
		if rep.Failed(t.strict) {
			if rep.Pending > 0 {
				return fmt.Errorf("check failed: %d migration(s) pending", rep.Pending)
			}
			return fmt.Errorf("check failed: %d problem(s)", len(rep.Problems))
		}
		if !t.asJSON {
			fmt.Fprintln(out, "ok: the database matches the migrations")
		}
		return nil
	case "resolve":
		if err := guard(); err != nil {
			return err
		}
		if len(t.pos) != 1 || t.applied == t.rolled {
			return fmt.Errorf("usage: migrate resolve <version> --applied | --rolled-back")
		}
		v, err := strconv.ParseInt(t.pos[0], 10, 64)
		if err != nil {
			return fmt.Errorf("migrate resolve: %q is not a version number", t.pos[0])
		}
		if err := m.Resolve(ctx, v, t.applied); err != nil {
			return err
		}
		fmt.Fprintf(out, "migration %d resolved (%s)\n", v, map[bool]string{true: "recorded as applied", false: "record removed; it will run again"}[t.applied])
		return nil
	case "accept-schema":
		if err := guard(); err != nil {
			return err
		}
		if err := m.AcceptSchema(ctx); err != nil {
			return err
		}
		fmt.Fprintln(out, "the live schema is now recorded as the expected one")
		return nil
	}
	return fmt.Errorf("migrate: unknown command %q (up, down, redo, status, check, resolve, accept-schema)", t.cmd)
}

func (d *DB) toolUp(ctx context.Context, t toolArgs, out io.Writer) error {
	m := d.migrator
	target := int64(math.MaxInt64)
	if t.to != nil {
		target = *t.to
	}
	if t.dryRun {
		pend, err := m.Pending(ctx)
		if err != nil {
			return err
		}
		n := 0
		for _, mg := range pend {
			if mg.Version <= target {
				fmt.Fprintf(out, "would apply %d_%s\n", mg.Version, mg.Name)
				n++
			}
		}
		fmt.Fprintf(out, "%d migration(s) would be applied\n", n)
		return nil
	}
	done, err := m.UpTo(ctx, target)
	for _, mg := range done {
		fmt.Fprintf(out, "applied %d_%s\n", mg.Version, mg.Name)
	}
	if err == nil {
		fmt.Fprintf(out, "%d migration(s) applied\n", len(done))
	}
	return err
}

func (d *DB) toolDown(ctx context.Context, t toolArgs, out io.Writer) error {
	m := d.migrator
	n := 1
	if len(t.pos) > 0 {
		v, err := strconv.Atoi(t.pos[0])
		if err != nil || v < 1 {
			return fmt.Errorf("migrate down: %q is not a positive count", t.pos[0])
		}
		n = v
	}
	if t.dryRun {
		sts, err := m.Status(ctx)
		if err != nil {
			return err
		}
		count := 0
		for i := len(sts) - 1; i >= 0; i-- {
			if !sts[i].Applied || (t.to != nil && sts[i].Version <= *t.to) || (t.to == nil && count >= n) {
				continue
			}
			fmt.Fprintf(out, "would revert %d_%s\n", sts[i].Version, sts[i].Name)
			count++
		}
		fmt.Fprintf(out, "%d migration(s) would be reverted\n", count)
		return nil
	}
	var done []Migration
	var err error
	if t.to != nil {
		done, err = m.DownTo(ctx, *t.to)
	} else {
		done, err = m.Down(ctx, n)
	}
	for _, mg := range done {
		fmt.Fprintf(out, "reverted %d_%s\n", mg.Version, mg.Name)
	}
	if err == nil {
		fmt.Fprintf(out, "%d migration(s) reverted\n", len(done))
	}
	return err
}

func printStatus(out io.Writer, sts []MigrationStatus) {
	w := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "VERSION\tNAME\tSTATE")
	for _, s := range sts {
		state := "pending"
		switch {
		case s.Dirty:
			state = "DIRTY (interrupted or failed part-way)"
		case s.Missing:
			state = "applied, FILE MISSING"
		case s.Applied:
			state = "applied " + s.AppliedAt.Local().Format("2006-01-02 15:04:05")
			if s.Drift {
				state += " (EDITED since)"
			}
			if s.DownDrift {
				state += " (down file edited)"
			}
		}
		fmt.Fprintf(w, "%d\t%s\t%s\n", s.Version, s.Name, state)
	}
	_ = w.Flush()
}

type statusEntry struct {
	Version   int64      `json:"version"`
	Name      string     `json:"name"`
	Applied   bool       `json:"applied"`
	AppliedAt *time.Time `json:"applied_at,omitempty"`
	Drift     bool       `json:"drift,omitempty"`
	DownDrift bool       `json:"down_drift,omitempty"`
	Dirty     bool       `json:"dirty,omitempty"`
	Missing   bool       `json:"missing,omitempty"`
}

func statusJSON(sts []MigrationStatus) []statusEntry {
	out := make([]statusEntry, 0, len(sts))
	for _, s := range sts {
		e := statusEntry{Version: s.Version, Name: s.Name, Applied: s.Applied, Drift: s.Drift, DownDrift: s.DownDrift, Dirty: s.Dirty, Missing: s.Missing}
		if s.Applied && !s.AppliedAt.IsZero() {
			at := s.AppliedAt.UTC()
			e.AppliedAt = &at
		}
		out = append(out, e)
	}
	return out
}

func writeJSON(out io.Writer, v any) error {
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

// migrationsInfo is what the actuator serves at /_graft/migrations.
type migrationsInfo struct {
	Datasource  string        `json:"datasource"`
	Driver      string        `json:"driver"`
	Mode        string        `json:"mode"`
	Pending     int           `json:"pending"`
	Problems    []Problem     `json:"problems"`
	SchemaDrift []SchemaDiff  `json:"schema_drift"`
	Migrations  []statusEntry `json:"migrations"`
	Note        string        `json:"note,omitempty"`
}

// MigrationReports describes the migration state of this database for the
// actuator's /_graft/migrations endpoint.
//
// Internal: part of the protocol between the actuator and this module.
func (d *DB) MigrationReports(ctx context.Context) []any {
	return []any{d.migrationInfo(ctx, DefaultDatasource)}
}

// MigrationReports describes the migration state of each declared datasource.
//
// Internal: part of the protocol between the actuator and this module.
func (ds *Datasources) MigrationReports(ctx context.Context) []any {
	var out []any
	for _, n := range sortedKeys(ds.dbs) {
		out = append(out, ds.dbs[n].migrationInfo(ctx, n))
	}
	return out
}

func (d *DB) migrationInfo(ctx context.Context, name string) migrationsInfo {
	info := migrationsInfo{Datasource: name, Driver: d.cfg.Driver, Mode: d.mode, Problems: []Problem{}, SchemaDrift: []SchemaDiff{}, Migrations: []statusEntry{}}
	if d.migrator.count() == 0 {
		info.Note = "no migrations are configured"
		return info
	}
	rep, err := d.migrator.Check(ctx)
	if err != nil {
		info.Note = err.Error()
		return info
	}
	info.Pending, info.Note = rep.Pending, rep.Note
	info.Problems = append(info.Problems, rep.Problems...)
	info.SchemaDrift = append(info.SchemaDrift, rep.SchemaDrift...)
	info.Migrations = statusJSON(rep.Migrations)
	return info
}

// The "db" operator commands, through the application binary (graft db ...,
// or GRAFT_TOOL="db ..." ./app):
//
//	db seed <file.sql>... --yes   run each file in a transaction of its own
//	db schema [--json]            the live schema, as the drift check sees it
//	db dsn                        the driver and DSN (for graft db shell)
//	db query <sql> [--limit N] [--json] [--yes]
//	                              run one statement; anything but a read needs --yes
//	db check [--json]             check the named queries against the database (graft db check)
//	db gen --out <file.go> [--package name] [--check]
//	                              Go types and declarations for the named queries (graft db gen)
const dbToolUsage = "db seed <file.sql>... --yes | db schema [--json] | db dsn | db query <sql> [--limit N] [--json] [--yes] | db check [--json] | db gen --out <file.go> [--package name] [--check]"

func (d *DB) runDBTool(ctx context.Context, args []string, out io.Writer) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: %s", dbToolUsage)
	}
	if args[0] == "query" {
		return d.toolQuery(ctx, args[1:], out)
	}
	if args[0] == "check" {
		return d.toolCheck(ctx, args[1:], out)
	}
	if args[0] == "gen" {
		return d.toolGen(ctx, args[1:], out)
	}
	var files []string
	yes, asJSON := false, false
	for _, a := range args[1:] {
		switch a {
		case "--yes":
			yes = true
		case "--json":
			asJSON = true
		default:
			if strings.HasPrefix(a, "--") {
				return fmt.Errorf("unknown flag %s; usage: %s", a, dbToolUsage)
			}
			files = append(files, a)
		}
	}
	switch args[0] {
	case "dsn":
		dsn := d.cfg.DSN
		if d.rotator != nil {
			dsn = d.rotator.current()
		}
		fmt.Fprintf(out, "%s\n%s\n", d.cfg.Driver, dsn)
		return nil
	case "schema":
		in := d.migrator.introspector()
		if in == nil {
			return fmt.Errorf("the %s dialect does not describe its schema", d.dialect.Name())
		}
		objs, err := in.SchemaObjects(ctx, d.pool)
		if err != nil {
			return err
		}
		if asJSON {
			return writeJSON(out, objs)
		}
		names := make([]string, 0, len(objs))
		for n := range objs {
			names = append(names, n)
		}
		sort.Strings(names)
		for _, n := range names {
			def := strings.TrimPrefix(objs[n], n+"|") // the introspection keeps the name in front of the definition
			fmt.Fprintf(out, "%s\n  %s\n", n, strings.ReplaceAll(def, "\n", "\n  "))
		}
		return nil
	case "seed":
		if !yes {
			return fmt.Errorf("db seed writes to the %s database (profile %q): add --yes to confirm", d.dialect.Name(), d.profile)
		}
		if len(files) == 0 {
			return fmt.Errorf("db seed needs at least one .sql file")
		}
		for _, f := range files {
			body, err := os.ReadFile(f)
			if err != nil {
				return err
			}
			if err := d.Tx(ctx, func(ctx context.Context) error {
				_, err := d.Exec(ctx, string(body))
				return err
			}); err != nil {
				return fmt.Errorf("%s: %w (several statements in one file need multiStatements=true on MySQL)", f, err)
			}
			fmt.Fprintf(out, "seeded %s\n", f)
		}
		return nil
	}
	return fmt.Errorf("unknown db command %q; usage: %s", args[0], dbToolUsage)
}

// RunTool implements graft.ToolRunner for database-per-tenant: the
// "tenants" operator commands, through the application binary (graft
// tenants ..., or GRAFT_TOOL="tenants ..." ./app):
//
//	tenants migrate <id>... --yes   apply pending migrations to each tenant's database
//	tenants status <id>...          each tenant's migration status
//
// The databases themselves are provisioned outside (CREATE DATABASE).
//
// Internal: part of the protocol between the graft CLI and applications.
func (t *TenantDBs) RunTool(ctx context.Context, name string, args []string, out io.Writer) (bool, error) {
	if name != "tenants" {
		return false, nil
	}
	const usage = "tenants migrate <id>... --yes | tenants status <id>..."
	if len(args) == 0 || (args[0] != "migrate" && args[0] != "status") {
		return true, fmt.Errorf("usage: %s", usage)
	}
	var ids []string
	yes := false
	for _, a := range args[1:] {
		if a == "--yes" {
			yes = true
			continue
		}
		if strings.HasPrefix(a, "--") {
			return true, fmt.Errorf("unknown flag %s; usage: %s", a, usage)
		}
		ids = append(ids, a)
	}
	if len(ids) == 0 {
		return true, fmt.Errorf("tenants %s needs at least one tenant id", args[0])
	}
	if args[0] == "migrate" && !yes {
		return true, fmt.Errorf("tenants migrate changes %d database(s): add --yes to confirm", len(ids))
	}
	var errs []error
	for _, id := range ids {
		fmt.Fprintf(out, "== tenant %s\n", id)
		if err := t.toolTenant(ctx, id, args[0], out); err != nil {
			fmt.Fprintf(out, "error: %v\n", err)
			errs = append(errs, fmt.Errorf("tenant %s: %w", id, err))
		}
	}
	return true, joinErrs(errs)
}

func (t *TenantDBs) toolTenant(ctx context.Context, id, cmd string, out io.Writer) error {
	if !tenantID.MatchString(id) {
		return fmt.Errorf("%q is not a valid tenant id", id)
	}
	cfg := t.cfg
	cfg.DSN = strings.ReplaceAll(cfg.DSN, "{tenant}", id)
	cfg.Migrate = "off" // the command decides what runs
	conn, err := connectorFor(t.connector, ConnectInput{Datasource: "tenant", Tenant: id, Config: cfg})
	if err != nil {
		return err
	}
	d, err := openDB(cfg, t.log.With("tenant", id), t.profile, t.migrations, conn)
	if err != nil {
		return err
	}
	defer d.Stop(context.WithoutCancel(ctx))
	if err := d.Start(graft.Untraced(ctx)); err != nil {
		return err
	}
	if cmd == "migrate" {
		return d.toolUp(ctx, toolArgs{cmd: "up"}, out)
	}
	sts, err := d.migrator.Status(ctx)
	if err != nil {
		return err
	}
	printStatus(out, sts)
	return nil
}

// readOnlyStatement reports whether a statement only reads, by its first
// keyword. A read still runs in a transaction that is rolled back, which
// also undoes a data-modifying CTE (WITH ... DELETE) where the database
// supports it.
func readOnlyStatement(q string) bool {
	f := strings.Fields(strings.ToUpper(q))
	if len(f) == 0 {
		return false
	}
	switch strings.TrimLeft(f[0], "(") {
	case "SELECT", "WITH", "SHOW", "EXPLAIN", "DESCRIBE", "DESC", "VALUES", "TABLE", "PRAGMA":
		return true
	}
	return false
}

// toolQuery is db query: one statement, its rows as a table (or JSON).
func (d *DB) toolQuery(ctx context.Context, args []string, out io.Writer) error {
	limit, yes, asJSON := 100, false, false
	var words []string
	for i := 0; i < len(args); i++ {
		switch a := args[i]; a {
		case "--yes":
			yes = true
		case "--json":
			asJSON = true
		case "--limit":
			if i+1 >= len(args) {
				return fmt.Errorf("--limit needs a value")
			}
			i++
			n, err := strconv.Atoi(args[i])
			if err != nil || n < 1 {
				return fmt.Errorf("--limit wants a positive number")
			}
			limit = n
		default:
			words = append(words, a)
		}
	}
	q := strings.TrimSuffix(strings.TrimSpace(strings.Join(words, " ")), ";")
	if q == "" {
		return fmt.Errorf("usage: db query <sql> [--limit N] [--json] [--yes]")
	}
	read := readOnlyStatement(q)
	if !read && !yes {
		return fmt.Errorf("db query changes the %s database (profile %q): add --yes to confirm", d.dialect.Name(), d.profile)
	}
	tx, err := d.pool.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck // after Commit it is a no-op
	if !read {
		res, err := tx.ExecContext(ctx, q)
		if err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		fmt.Fprintf(out, "%d row(s) affected\n", n)
		return nil
	}
	rows, err := tx.QueryContext(ctx, q)
	if err != nil {
		return err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return err
	}
	var all [][]any
	more := false
	for rows.Next() {
		if len(all) == limit {
			more = true
			break
		}
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return err
		}
		for i, v := range vals {
			if b, ok := v.([]byte); ok {
				vals[i] = string(b)
			}
		}
		all = append(all, vals)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if asJSON {
		objs := make([]map[string]any, len(all))
		for i, r := range all {
			objs[i] = map[string]any{}
			for j, c := range cols {
				objs[i][c] = r[j]
			}
		}
		return writeJSON(out, objs)
	}
	tw := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, strings.Join(cols, "\t"))
	for _, r := range all {
		cells := make([]string, len(r))
		for i, v := range r {
			switch t := v.(type) {
			case nil:
				cells[i] = "NULL"
			case time.Time:
				cells[i] = t.Format(time.RFC3339Nano)
			default:
				cells[i] = strings.Join(strings.Fields(fmt.Sprint(t)), " ")
			}
		}
		fmt.Fprintln(tw, strings.Join(cells, "\t"))
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	if more {
		fmt.Fprintf(out, "(first %d rows; --limit N for more)\n", limit)
	} else {
		fmt.Fprintf(out, "(%d row(s))\n", len(all))
	}
	return nil
}
