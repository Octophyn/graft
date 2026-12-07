package db

import (
	"errors"
	"fmt"
	"io/fs"
	"path"
	"sort"
	"strings"
	"time"
)

// A query file holds named queries, each introduced by a header:
//
//	-- Orders of a customer, newest first.
//	-- name: ListOrders :many
//	-- graft: readonly, timeout=2s
//	SELECT id, status, total FROM orders
//	WHERE customer_id = :customer AND tenant_id = :tenant
//	ORDER BY created_at DESC LIMIT :limit;
//
// Comment lines just above a header are the query's documentation. The kind
// after the name says what running it returns (see QueryKind). Parameters
// are named, :name, and bound from the fields of the parameter struct (or
// the single value, for a query with one parameter); :tenant is the
// request's tenant.

// QueryKind is what a named query returns.
//
// Experimental: named queries may change in a minor release.
type QueryKind string

// The kinds of named queries. The batch kinds of other tools are accepted in
// query files as their plain counterparts: every declared query can be run
// as a batch (see the Batch methods).
//
// Experimental: named queries may change in a minor release.
const (
	KindOne        QueryKind = "one"        // one row; ErrNotFound when there is none
	KindMany       QueryKind = "many"       // every row
	KindExec       QueryKind = "exec"       // a statement; nothing returned
	KindExecRows   QueryKind = "execrows"   // a statement; the number of rows it affected
	KindExecResult QueryKind = "execresult" // a statement; rows affected and the last insert id
	KindExecLastID QueryKind = "execlastid" // an insert; the id it generated (not on Postgres: use RETURNING with :one)
	KindCopyFrom   QueryKind = "copyfrom"   // a single-row INSERT, run for many rows at once
)

var kindAliases = map[string]QueryKind{
	"one": KindOne, "many": KindMany, "exec": KindExec, "execrows": KindExecRows, "execresult": KindExecResult,
	"execlastid": KindExecLastID, "copyfrom": KindCopyFrom,
	"batchone": KindOne, "batchmany": KindMany, "batchexec": KindExec,
}

// QueryParam is a named parameter of a query, in order of first use.
//
// Experimental: named queries may change in a minor release.
type QueryParam struct {
	Name string
	Uses int // how many times the query uses it
}

// QueryInfo describes a named query as loaded from its file.
//
// Experimental: named queries may change in a minor release.
type QueryInfo struct {
	Name     string
	Kind     QueryKind
	Doc      string
	File     string
	Line     int
	SQL      string // as written, with :name parameters
	Params   []QueryParam
	ReadOnly bool          // -- graft: readonly
	Timeout  time.Duration // -- graft: timeout=2s
	// NoTenant is "-- graft: tenant=off": a query on tenant-scoped tables
	// that deliberately spans tenants (an operator report).
	NoTenant bool
	// For graft db gen: result columns that are never NULL, or may be
	// ("-- graft: notnull(a, b), nullable(c)"), and Go types of parameters it
	// cannot infer ("-- graft: types(since=time.Time, ids=[]int64)").
	NotNull, Nullable []string
	ParamTypes        map[string]string
}

// UsesTenant reports whether the query takes the request's tenant (:tenant).
func (q QueryInfo) UsesTenant() bool {
	for _, p := range q.Params {
		if p.Name == TenantParam {
			return true
		}
	}
	return false
}

// TenantParam is the parameter filled with the request's tenant.
//
// Experimental: named queries may change in a minor release.
const TenantParam = "tenant"

// sqlPart is literal SQL, or a parameter reference when param is set.
type sqlPart struct {
	text  string
	param string
}

// parsedQuery is a loaded query: its description and its SQL split around
// parameter references.
type parsedQuery struct {
	QueryInfo
	parts     []sqlPart
	question  bool     // a literal ? outside strings: a parameter on MySQL and SQLite, an operator on Postgres
	words     []string // identifiers outside literals and comments, lower-cased (quoted ones unquoted)
	backslash bool     // string literals take backslash escapes (MySQL)
}

// loadQueryFiles reads every .sql file under dir (sorted, recursively), with
// standard SQL string literals (no backslash escapes).
func loadQueryFiles(fsys fs.FS, dir string) ([]*parsedQuery, error) {
	return loadQueryFilesFor(fsys, dir, false)
}

// loadQueryFilesFor is loadQueryFiles for a dialect whose string literals
// take backslash escapes (MySQL) or not.
func loadQueryFilesFor(fsys fs.FS, dir string, backslash bool) ([]*parsedQuery, error) {
	var files []string
	err := fs.WalkDir(fsys, dir, func(p string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !e.IsDir() && strings.HasSuffix(p, ".sql") {
			files = append(files, p)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("db: reading query files in %s: %w", dir, err)
	}
	sort.Strings(files)
	var out []*parsedQuery
	seen := map[string]string{}
	for _, f := range files {
		b, err := fs.ReadFile(fsys, f)
		if err != nil {
			return nil, err
		}
		qs, err := parseQueryFileFor(path.Base(f), string(b), backslash)
		if err != nil {
			return nil, err
		}
		for _, q := range qs {
			if prev, dup := seen[q.Name]; dup {
				return nil, fmt.Errorf("db: query %s is defined in %s and in %s:%d", q.Name, prev, q.File, q.Line)
			}
			seen[q.Name] = fmt.Sprintf("%s:%d", q.File, q.Line)
			out = append(out, q)
		}
	}
	return out, nil
}

// parseQueryFile splits a file into its named queries (standard SQL strings).
func parseQueryFile(file, src string) ([]*parsedQuery, error) {
	return parseQueryFileFor(file, src, false)
}

func parseQueryFileFor(file, src string, backslash bool) ([]*parsedQuery, error) {
	lines := strings.Split(strings.ReplaceAll(src, "\r\n", "\n"), "\n")
	var out []*parsedQuery
	var cur *parsedQuery
	var body []string
	var doc []string
	flush := func() error {
		if cur == nil {
			return nil
		}
		sql := trimSQLTail(strings.Join(body, "\n"), backslash)
		if sql == "" {
			return fmt.Errorf("db: %s:%d: query %s has no SQL", file, cur.Line, cur.Name)
		}
		sc, err := scanSQL(sql, backslash)
		if err != nil {
			return fmt.Errorf("db: %s:%d: query %s: %w", file, cur.Line, cur.Name, err)
		}
		cur.SQL, cur.parts, cur.Params, cur.question, cur.words, cur.backslash = sql, sc.parts, sc.params, sc.question, sc.words, backslash
		out = append(out, cur)
		cur, body = nil, nil
		return nil
	}
	for i, raw := range lines {
		line := strings.TrimSpace(raw)
		if rest, ok := strings.CutPrefix(line, "-- name:"); ok {
			// Comment lines right above the header (no blank line between) are
			// this query's doc, as before the first query; trailing blank and
			// comment lines are not part of the previous query's SQL.
			if cur != nil {
				end := len(body)
				for end > 0 && strings.HasPrefix(strings.TrimSpace(body[end-1]), "--") {
					end--
				}
				for _, l := range body[end:] {
					doc = append(doc, strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(l), "--")))
				}
				body = body[:end]
				for len(body) > 0 && (strings.TrimSpace(body[len(body)-1]) == "" || strings.HasPrefix(strings.TrimSpace(body[len(body)-1]), "--")) {
					body = body[:len(body)-1]
				}
			}
			if err := flush(); err != nil {
				return nil, err
			}
			f := strings.Fields(rest)
			if len(f) != 2 || !strings.HasPrefix(f[1], ":") {
				return nil, fmt.Errorf("db: %s:%d: a header is \"-- name: QueryName :kind\"", file, i+1)
			}
			if !validQueryName(f[0]) {
				return nil, fmt.Errorf("db: %s:%d: query name %q must be a Go identifier (letters, digits, _)", file, i+1, f[0])
			}
			kind, ok := kindAliases[strings.ToLower(strings.TrimPrefix(f[1], ":"))]
			if !ok {
				return nil, fmt.Errorf("db: %s:%d: unknown kind %s (one, many, exec, execrows, execresult, execlastid, copyfrom)", file, i+1, f[1])
			}
			cur = &parsedQuery{QueryInfo: QueryInfo{Name: f[0], Kind: kind, File: file, Line: i + 1, Doc: strings.Join(doc, "\n")}}
			doc = nil
			continue
		}
		if cur == nil {
			// Outside a query: comment lines collect as the next query's doc.
			if c, ok := strings.CutPrefix(line, "--"); ok {
				doc = append(doc, strings.TrimSpace(c))
			} else if line != "" {
				return nil, fmt.Errorf("db: %s:%d: SQL before the first \"-- name:\" header", file, i+1)
			} else {
				doc = nil // a blank line ends a doc comment
			}
			continue
		}
		if rest, ok := strings.CutPrefix(line, "-- graft:"); ok && len(body) == 0 {
			if err := applyAnnotations(&cur.QueryInfo, rest); err != nil {
				return nil, fmt.Errorf("db: %s:%d: %w", file, i+1, err)
			}
			continue
		}
		body = append(body, raw)
	}
	if err := flush(); err != nil {
		return nil, err
	}
	return out, nil
}

func validQueryName(s string) bool {
	if s == "" {
		return false
	}
	for i, c := range s {
		if !(c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || i > 0 && c >= '0' && c <= '9') {
			return false
		}
	}
	return true
}

// applyAnnotations reads "-- graft: readonly, timeout=2s, tenant=off,
// notnull(a, b), nullable(c), types(p=int64)".
func applyAnnotations(q *QueryInfo, s string) error {
	for _, a := range splitAnnotations(s) {
		a = strings.TrimSpace(a)
		if a == "" {
			continue
		}
		if name, list, ok := listAnnotation(a); ok {
			switch name {
			case "notnull":
				q.NotNull = append(q.NotNull, list...)
			case "nullable":
				q.Nullable = append(q.Nullable, list...)
			case "types":
				if q.ParamTypes == nil {
					q.ParamTypes = map[string]string{}
				}
				for _, kv := range list {
					k, v, ok := strings.Cut(kv, "=")
					if !ok || strings.TrimSpace(k) == "" || strings.TrimSpace(v) == "" {
						return fmt.Errorf("query %s: types(%s): write param=GoType", q.Name, kv)
					}
					q.ParamTypes[strings.ToLower(strings.TrimSpace(k))] = strings.TrimSpace(v)
				}
			default:
				return fmt.Errorf("query %s: unknown annotation %q (notnull(...), nullable(...), types(...))", q.Name, name)
			}
			continue
		}
		k, v, _ := strings.Cut(a, "=")
		switch strings.TrimSpace(k) {
		case "readonly":
			q.ReadOnly = true
		case "timeout":
			d, err := time.ParseDuration(strings.TrimSpace(v))
			if err != nil || d <= 0 {
				return fmt.Errorf("query %s: timeout=%q is not a positive duration", q.Name, v)
			}
			q.Timeout = d
		case "tenant":
			if strings.TrimSpace(v) != "off" {
				return fmt.Errorf("query %s: the only tenant annotation is tenant=off", q.Name)
			}
			q.NoTenant = true
		default:
			return fmt.Errorf("query %s: unknown annotation %q (readonly, timeout=<duration>, tenant=off, notnull(...), nullable(...), types(...))", q.Name, k)
		}
	}
	return nil
}

// splitAnnotations splits at the commas outside parentheses.
func splitAnnotations(s string) []string {
	var out []string
	depth, start := 0, 0
	for i, c := range s {
		switch c {
		case '(':
			depth++
		case ')':
			depth--
		case ',':
			if depth == 0 {
				out = append(out, s[start:i])
				start = i + 1
			}
		}
	}
	return append(out, s[start:])
}

// listAnnotation reads "name(a, b)".
func listAnnotation(a string) (string, []string, bool) {
	open := strings.IndexByte(a, '(')
	if open < 0 || !strings.HasSuffix(a, ")") {
		return "", nil, false
	}
	var list []string
	for _, x := range strings.Split(a[open+1:len(a)-1], ",") {
		if x = strings.TrimSpace(x); x != "" {
			list = append(list, x)
		}
	}
	return strings.TrimSpace(a[:open]), list, true
}

var errPositional = errors.New("use named parameters (:name), not positional ones ($1)")

// trimSQLTail removes what follows a query's last token (whitespace and
// comments) and its final ;, so the SQL can be wrapped (graft db check runs a
// read inside SELECT * FROM (...)) and checked for a second statement.
// Literals are read as scanSQL reads them.
func trimSQLTail(sql string, backslash bool) string {
	end := 0 // just after the last byte that is not whitespace or a comment
	for i, n := 0, len(sql); i < n; {
		c := sql[i]
		switch {
		case c == '-' && i+1 < n && sql[i+1] == '-':
			for i < n && sql[i] != '\n' {
				i++
			}
		case c == '/' && i+1 < n && sql[i+1] == '*':
			k := strings.Index(sql[i+2:], "*/")
			if k < 0 {
				return strings.TrimSpace(sql) // unterminated: scanSQL reports it
			}
			i += k + 4
		case c == '\'' || c == '"' || c == '`':
			escapes := c == '\'' && (backslash || (i > 0 && (sql[i-1] == 'E' || sql[i-1] == 'e') && (i < 2 || !isIdentPart(sql[i-2]))))
			j := i + 1
			for j < n && !(sql[j] == c && (j+1 >= n || sql[j+1] != c)) {
				if sql[j] == c || (escapes && sql[j] == '\\') {
					j++ // a doubled quote or an escaped byte
				}
				j++
			}
			i = min(j+1, n)
			end = i
		case c == '$' && i+1 < n && (sql[i+1] == '$' || isIdentStart(sql[i+1])):
			j := i + 1
			for j < n && sql[j] != '$' && isIdentPart(sql[j]) {
				j++
			}
			if j < n && sql[j] == '$' {
				tag := sql[i : j+1]
				if k := strings.Index(sql[j+1:], tag); k >= 0 {
					i = j + 1 + k + len(tag)
					end = i
					continue
				}
			}
			i = j
			end = i
		case c == ' ' || c == '\t' || c == '\r' || c == '\n':
			i++
		default:
			i++
			end = i
		}
	}
	sql = strings.TrimSpace(sql[:end])
	if strings.HasSuffix(sql, ";") {
		return trimSQLTail(sql[:len(sql)-1], backslash)
	}
	return sql
}

// splitParams scans sql as standard SQL (see scanSQL).
func splitParams(sql string) (parts []sqlPart, params []QueryParam, question bool, err error) {
	sc, err := scanSQL(sql, false)
	if err != nil {
		return nil, nil, false, err
	}
	return sc.parts, sc.params, sc.question, nil
}

// scanned is what scanSQL finds in a query.
type scanned struct {
	parts    []sqlPart
	params   []QueryParam
	question bool
	words    []string
}

// scanSQL finds the :name parameters of sql, outside string literals,
// quoted identifiers, comments and dollar-quoted bodies, and not the ::type
// casts of Postgres; it also lists the identifiers the statement uses, for
// the checks that look for tables, from the same reading of the text.
// backslash says whether string literals take backslash escapes (MySQL);
// Postgres's E'...' strings always do. It reports a bare ? (Postgres's JSON
// operators; on other dialects it would be taken for a parameter), and
// refuses a second statement: one name is one statement.
func scanSQL(sql string, backslash bool) (scanned, error) {
	var sc scanned
	index := map[string]int{}
	start := 0
	i := 0
	n := len(sql)
	emitParam := func(name string, at, end int) {
		sc.parts = append(sc.parts, sqlPart{text: sql[start:at]}, sqlPart{param: name})
		start = end
		if j, ok := index[name]; ok {
			sc.params[j].Uses++
		} else {
			index[name] = len(sc.params)
			sc.params = append(sc.params, QueryParam{Name: name, Uses: 1})
		}
	}
	for i < n {
		c := sql[i]
		switch {
		case c == '\'' || c == '"' || c == '`':
			escapes := c == '\'' && (backslash ||
				(i > 0 && (sql[i-1] == 'E' || sql[i-1] == 'e') && (i < 2 || !isIdentPart(sql[i-2])))) // E'...'
			j := i + 1
			for j < n {
				if sql[j] == c {
					if j+1 < n && sql[j+1] == c { // doubled quote: an escaped one
						j += 2
						continue
					}
					break
				}
				if escapes && sql[j] == '\\' && j+1 < n {
					j += 2
					continue
				}
				j++
			}
			if j >= n {
				return scanned{}, fmt.Errorf("an unterminated %c quote", c)
			}
			if c != '\'' { // a quoted identifier
				sc.words = append(sc.words, strings.ToLower(sql[i+1:j]))
			}
			i = j + 1
		case c == '-' && i+1 < n && sql[i+1] == '-':
			for i < n && sql[i] != '\n' {
				i++
			}
		case c == '/' && i+1 < n && sql[i+1] == '*':
			end := strings.Index(sql[i+2:], "*/")
			if end < 0 {
				return scanned{}, errors.New("an unterminated /* comment")
			}
			i += end + 4
		case c == '$' && i+1 < n && (sql[i+1] == '$' || isIdentStart(sql[i+1])):
			// A dollar-quoted body ($$...$$ or $tag$...$tag$).
			j := i + 1
			for j < n && sql[j] != '$' && isIdentPart(sql[j]) {
				j++
			}
			if j < n && sql[j] == '$' {
				tag := sql[i : j+1]
				end := strings.Index(sql[j+1:], tag)
				if end < 0 {
					return scanned{}, fmt.Errorf("an unterminated %s body", tag)
				}
				i = j + 1 + end + len(tag)
			} else {
				i = j
			}
		case c == '$' && i+1 < n && sql[i+1] >= '0' && sql[i+1] <= '9':
			return scanned{}, errPositional
		case c == '?':
			sc.question = true
			i++
		case c == ';':
			return scanned{}, errors.New("a ; inside the query: one name is one statement")
		case c == ':' && i+1 < n && sql[i+1] == ':':
			i += 2 // a ::type cast
			for i < n && isIdentPart(sql[i]) {
				i++
			}
		case c == ':' && i+1 < n && sql[i+1] == '=':
			i += 2 // := assignment
		case c == ':' && i+1 < n && isIdentStart(sql[i+1]):
			j := i + 1
			for j < n && isIdentPart(sql[j]) {
				j++
			}
			emitParam(strings.ToLower(sql[i+1:j]), i, j)
			i = j
		case isIdentStart(c):
			j := i + 1
			for j < n && (isIdentPart(sql[j]) || sql[j] == '$') {
				j++
			}
			sc.words = append(sc.words, strings.ToLower(sql[i:j]))
			i = j
		default:
			i++
		}
	}
	sc.parts = append(sc.parts, sqlPart{text: sql[start:]})
	return sc, nil
}

func isIdentStart(c byte) bool { return c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' }
func isIdentPart(c byte) bool  { return isIdentStart(c) || c >= '0' && c <= '9' }
