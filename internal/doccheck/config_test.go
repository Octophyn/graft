package doccheck

import (
	"fmt"
	"go/ast"
	"go/printer"
	"go/token"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"testing"
	"unicode"
)

// section is one configuration section and the struct it binds into.
type section struct {
	key  string // "server"; <name> marks a segment the application chooses
	dir  string // package directory, relative to the root
	typ  string // struct type in that package
	page string // the guide that explains it, relative to DevDocs/reference/
	note string // one line shown under the heading
}

// sections lists every configuration section of every module.
// TestConfigSectionsComplete fails when a module binds a struct that is
// missing here.
var sections = []section{
	{key: "secrets", dir: ".", typ: "secretsConfig", page: "../concepts/configuration.md#secrets", note: "How referenced secrets are fetched and refreshed (core)."},
	{key: "server", dir: "web", typ: "Config", page: "../web/overview.md#configuration", note: "The HTTP server (`web`)."},
	{key: "database", dir: "db", typ: "Config", page: "../data/database.md#configuration", note: "The main database (`db`). A named datasource `database.datasources.<name>` has the same keys."},
	{key: "lock", dir: "db/lock", typ: "Config", page: "../data/locks.md", note: "Distributed locks and leader election (`db/lock`)."},
	{key: "security", dir: "security", typ: "Config", page: "../security/overview.md#configuration", note: "Authentication, authorization, CORS, CSRF, sessions and rate limits (`security`)."},
	{key: "actuator", dir: "actuator", typ: "Config", page: "../operations/actuator.md#configuration", note: "Health, metrics and management endpoints (`actuator`)."},
	{key: "cache", dir: "cache", typ: "Config", page: "../data/cache.md#configuration", note: "The cache manager (`cache`)."},
	{key: "cache.caches.<name>", dir: "cache", typ: "CacheConfig", page: "../data/cache.md#configuration", note: "Settings of one named cache."},
	{key: "cache.instances.<name>", dir: "cache", typ: "InstanceConfig", page: "../data/backends.md", note: "A named cache backend."},
	{key: "cache.redis", dir: "cache/redis", typ: "Config", page: "../data/cache.md#choosing-the-backend-by-configuration", note: "The Redis backend (`cache/redis`); a named instance `cache.instances.<name>` takes the same keys."},
	{key: "events", dir: "events", typ: "Config", page: "../async/events.md#configuration", note: "In-process events (`events`)."},
	{key: "jobs", dir: "jobs", typ: "Config", page: "../async/jobs.md#configuration", note: "Background jobs and the scheduler (`jobs`)."},
	{key: "messaging", dir: "messaging", typ: "Config", page: "../async/messaging.md#configuration", note: "Topics, consumers, retries and dead letters (`messaging`)."},
	{key: "messaging.memory", dir: "messaging", typ: "memoryConfig", page: "../async/messaging.md#configuration", note: "The in-memory broker (the default driver)."},
	{key: "messaging.brokers.<name>", dir: "messaging", typ: "brokerConfig", page: "../data/backends.md", note: "A named broker; its driver's keys go under the same prefix."},
	{key: "messaging.kafka", dir: "messaging/kafka", typ: "Config", page: "../async/messaging-drivers.md#kafka", note: "The Kafka driver (`messaging/kafka`)."},
	{key: "messaging.nats", dir: "messaging/nats", typ: "Config", page: "../async/messaging-drivers.md#nats-jetstream", note: "The NATS JetStream driver (`messaging/nats`)."},
	{key: "messaging.rabbitmq", dir: "messaging/rabbitmq", typ: "Config", page: "../async/messaging-drivers.md#rabbitmq", note: "The RabbitMQ driver (`messaging/rabbitmq`)."},
	{key: "messaging.sqs", dir: "messaging/sqs", typ: "Config", page: "../async/messaging-drivers.md#amazon-sns-and-sqs", note: "The Amazon SNS and SQS driver (`messaging/sqs`)."},
	{key: "messaging.schema_registry", dir: "messaging/avro", typ: "RegistryConfig", page: "../async/messaging.md#payload-formats", note: "The Avro schema registry (`messaging/avro`), when read with `avro.RegistryFromSection`."},
	{key: "outbox", dir: "outbox", typ: "Config", page: "../async/outbox.md#configuration", note: "The transactional outbox and inbox (`outbox`)."},
	{key: "telemetry", dir: "otel", typ: "Config", page: "../operations/observability.md#configuration", note: "OpenTelemetry traces, metrics and logs (`otel`)."},
	{key: "httpclient", dir: "httpclient", typ: "Config", page: "../operations/http-client.md#configuration", note: "Outbound HTTP clients (`httpclient`)."},
	{key: "resilience.shed", dir: "resilience/shed", typ: "Config", page: "../operations/resilience.md#load-shedding", note: "Adaptive load shedding of incoming requests (`resilience/shed`)."},
	{key: "grpc", dir: "rpc", typ: "Config", page: "../operations/grpc.md#configuration", note: "The gRPC server (`rpc`)."},
	{key: "tenancy", dir: "tenancy", typ: "Config", page: "../data/tenancy.md", note: "Tenant resolution and enforcement (`tenancy`)."},
	{key: "secrets.aws", dir: "secrets/aws", typ: "Config", page: "../security/secrets.md#aws-secrets-manager", note: "AWS Secrets Manager (`secrets/aws`)."},
	{key: "secrets.gcp", dir: "secrets/gcp", typ: "Config", page: "../security/secrets.md#gcp-secret-manager", note: "GCP Secret Manager (`secrets/gcp`)."},
	{key: "secrets.azure", dir: "secrets/azure", typ: "Config", page: "../security/secrets.md#azure-key-vault", note: "Azure Key Vault (`secrets/azure`)."},
	{key: "secrets.vault", dir: "secrets/vault", typ: "Config", page: "../security/secrets.md#hashicorp-vault", note: "HashiCorp Vault (`secrets/vault`)."},
}

// configKey is one leaf of a section.
type configKey struct {
	key, typ, def, rules, doc string
	secret                    bool
}

// keysOf walks a section's struct the way config.Bind does: exported fields,
// the `config` tag or the snake_case field name, nested structs as
// sub-sections (time.Time is a value).
func keysOf(t *testing.T, s section) []configKey {
	t.Helper()
	p := parseDir(t, s.dir)
	if p == nil {
		t.Fatalf("%s: no Go package in %s", s.key, s.dir)
	}
	ts, f := p.typeSpec(s.typ)
	if ts == nil {
		t.Fatalf("%s: type %s not found in %s", s.key, s.typ, s.dir)
	}
	var out []configKey
	walkStruct(t, p, f, ts.Type, s.key, &out, 0)
	return out
}

func walkStruct(t *testing.T, p *pkg, f *ast.File, e ast.Expr, prefix string, out *[]configKey, depth int) {
	t.Helper()
	if depth > 8 {
		t.Fatalf("%s: configuration structs nest too deep", prefix)
	}
	st, ok := e.(*ast.StructType)
	if !ok {
		t.Fatalf("%s: not a struct", prefix)
	}
	// A comment on the first field of a block often describes the fields that
	// follow it without a blank line ("Title, Description and Servers
	// describe..."); such a field takes the block's comment when it names it.
	groupDoc, prevEnd := "", 0
	for _, fld := range st.Fields.List {
		start, end := p.fset.Position(fld.Pos()).Line, p.fset.Position(fld.End()).Line
		if fld.Doc != nil {
			start = p.fset.Position(fld.Doc.Pos()).Line
		}
		if start > prevEnd+1 {
			groupDoc = ""
		}
		prevEnd = end
		if d := fieldDoc(fld); d != "" && fld.Doc != nil {
			groupDoc = d
		}
		var tag reflect.StructTag
		if fld.Tag != nil {
			s, _ := strconv.Unquote(fld.Tag.Value)
			tag = reflect.StructTag(s)
		}
		names := fld.Names
		if len(names) == 0 { // embedded: bound as a sub-section named after the type
			names = []*ast.Ident{ast.NewIdent(recvName(fld.Type))}
		}
		for _, n := range names {
			if !ast.IsExported(n.Name) {
				continue
			}
			name := tag.Get("config")
			if name == "-" {
				continue
			}
			if name == "" {
				name = snake(n.Name)
			}
			key := prefix + "." + name
			if sp, sf, sub := resolveStruct(t, p, f, fld.Type); sub != nil {
				walkStruct(t, sp, sf, sub, key, out, depth+1)
				continue
			}
			def, hasDef := tag.Lookup("default")
			if !hasDef {
				def = ""
			}
			*out = append(*out, configKey{
				key:    key,
				typ:    typeString(p.fset, fld.Type),
				def:    def,
				rules:  tag.Get("validate"),
				secret: tag.Get("secret") == "true",
				doc:    describe(n.Name, firstNonEmpty(docOrGroup(fieldDoc(fld), groupDoc, n.Name, name), p.fieldDocs()[n.Name])),
			})
		}
	}
}

// resolveStruct returns the struct a field's type names, when it is one
// declared in Graft's source (time.Time and other packages' types are values).
func resolveStruct(t *testing.T, p *pkg, f *ast.File, e ast.Expr) (*pkg, *ast.File, ast.Expr) {
	t.Helper()
	switch e := e.(type) {
	case *ast.StructType:
		return p, f, e
	case *ast.Ident:
		if ts, tf := p.typeSpec(e.Name); ts != nil {
			if _, ok := ts.Type.(*ast.StructType); ok {
				return p, tf, ts.Type
			}
			if id, ok := ts.Type.(*ast.Ident); ok && id.Name != e.Name {
				return resolveStruct(t, p, tf, id)
			}
		}
	case *ast.SelectorExpr:
		x, ok := e.X.(*ast.Ident)
		if !ok {
			return nil, nil, nil
		}
		dir := dirOfImport(imports(f)[x.Name])
		if dir == "" {
			return nil, nil, nil
		}
		op := parseDir(t, dir)
		if op == nil {
			return nil, nil, nil
		}
		if ts, tf := op.typeSpec(e.Sel.Name); ts != nil {
			if _, ok := ts.Type.(*ast.StructType); ok {
				return op, tf, ts.Type
			}
		}
	}
	return nil, nil, nil
}

func typeString(fset *token.FileSet, e ast.Expr) string {
	var b strings.Builder
	_ = printer.Fprint(&b, fset, e)
	return b.String()
}

// fieldDoc is a field's doc comment (or trailing comment) as one line.
func fieldDoc(f *ast.Field) string {
	text := ""
	if f.Doc != nil {
		text = f.Doc.Text()
	}
	if text == "" && f.Comment != nil {
		text = f.Comment.Text()
	}
	return strings.Join(strings.Fields(text), " ")
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// fieldDocs maps field names to the doc comment of the documented field of
// that name in the package's Options structs: a driver's Options usually
// documents the same settings its Config binds.
func (p *pkg) fieldDocs() map[string]string {
	if p.docs != nil {
		return p.docs
	}
	p.docs = map[string]string{}
	for _, f := range p.files {
		ast.Inspect(f, func(n ast.Node) bool {
			ts, ok := n.(*ast.TypeSpec)
			if !ok || !strings.HasSuffix(ts.Name.Name, "Options") {
				return true
			}
			st, ok := ts.Type.(*ast.StructType)
			if !ok {
				return true
			}
			for _, fld := range st.Fields.List {
				if fld.Doc == nil {
					continue
				}
				for _, name := range fld.Names {
					if _, seen := p.docs[name.Name]; !seen {
						p.docs[name.Name] = fieldDoc(fld)
					}
				}
			}
			return true
		})
	}
	return p.docs
}

// docOrGroup is a field's own doc, else its block's comment when that
// comment names the field (by Go name, key, or a key pattern like tls_*).
func docOrGroup(own, group, field, key string) string {
	if own != "" || group == "" {
		return own
	}
	for _, w := range strings.FieldsFunc(group, func(r rune) bool {
		return !(unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '*')
	}) {
		if w == field || w == key || strings.HasSuffix(w, "*") && strings.HasPrefix(key, strings.TrimSuffix(w, "*")) {
			return group
		}
	}
	return ""
}

// describe turns a field's doc comment into a description: "MaxConns is
// the most connections" becomes "The most connections".
func describe(field, doc string) string {
	rest, ok := strings.CutPrefix(doc, field+" ")
	if !ok {
		return capitalize(doc)
	}
	switch strings.ToLower(strings.SplitN(rest, " ", 2)[0]) {
	case "of", "for", "and", "or", "to", "in", "on", "with", "the", "a", "an", "per", "by", "at", "from", "as", "=":
		return capitalize(doc) // "URL of the registry", "Partitions per topic": keep the name
	}
	if strings.HasPrefix(rest, "(") {
		return capitalize(doc)
	}
	for _, verb := range []string{"is ", "are ", "sets "} {
		if r, ok := strings.CutPrefix(rest, verb); ok && verb != "sets " {
			rest = r
			break
		}
	}
	if rest == "" {
		return doc
	}
	r := []rune(rest)
	r[0] = unicode.ToUpper(r[0])
	return string(r)
}

// capitalize upper-cases the first letter (trailing comments often start lower case).
func capitalize(s string) string {
	r := []rune(s)
	if len(r) > 0 && unicode.IsLower(r[0]) {
		r[0] = unicode.ToUpper(r[0])
	}
	return string(r)
}

// snake is config's key derivation: GracefulShutdown -> graceful_shutdown,
// HTTPPort -> http_port.
func snake(s string) string {
	r := []rune(s)
	var b strings.Builder
	for i, c := range r {
		if unicode.IsUpper(c) {
			if i > 0 && (unicode.IsLower(r[i-1]) || i+1 < len(r) && unicode.IsLower(r[i+1])) {
				b.WriteByte('_')
			}
			c = unicode.ToLower(c)
		}
		b.WriteRune(c)
	}
	return b.String()
}

// allKeys is every key of every section, with <name> placeholders.
func allKeys(t *testing.T) []configKey {
	t.Helper()
	var out []configKey
	for _, s := range sections {
		out = append(out, keysOf(t, s)...)
	}
	return out
}

// renderConfigReference writes DevDocs/reference/configuration.md.
func renderConfigReference(t *testing.T) string {
	t.Helper()
	var b strings.Builder
	b.WriteString(`# Configuration reference

Every configuration key of every Graft module, with its type, default and validation rules. This page is generated from the source; the guide linked under each section explains how the keys work together.

<!-- Generated by internal/doccheck from the configuration structs. Do not edit: run make docs-update. -->

A key can be set in ` + "`config.yaml`" + `, in ` + "`config-<profile>.yaml`" + `, in ` + "`.env`" + `, as an environment variable (` + "`<APP>_<SECTION>_<KEY>`" + `: ` + "`SHOP_SERVER_PORT`" + ` for ` + "`server.port`" + ` in an application named ` + "`shop`" + `) or as a flag (` + "`--server.port=9090`" + `); later sources win. See [Configuration](../concepts/configuration.md).

- **Default** is the value used when no source sets the key; an empty cell means the type's zero value.
- **Rules** are checked at startup: ` + "`required`" + `, ` + "`min=`" + `, ` + "`max=`" + `, ` + "`oneof=`" + `. A value that breaks one stops the application with every problem listed.
- **Secret** values are never printed (errors, ` + "`graft config show`" + `, the actuator) and can be read from a secret manager: ` + "`${vault://...}`" + `, ` + "`${awssm://...}`" + `, ` + "`${file://...}`" + `.
- ` + "`<name>`" + ` in a key is a name you choose (a named cache, broker or datasource).
- Durations are Go durations (` + "`500ms`" + `, ` + "`30s`" + `, ` + "`5m`" + `); sizes in bytes are plain integers.

## Sections

`)
	for _, s := range sections {
		fmt.Fprintf(&b, "- [`%s`](#%s): %s\n", s.key, slug(s.key), strings.TrimSuffix(s.note, "."))
	}
	for _, s := range sections {
		fmt.Fprintf(&b, "\n## %s\n\n%s Guide: [%s](%s).\n\n", s.key, s.note, guideTitle(s.page), s.page)
		b.WriteString("| Key | Type | Default | Rules | Description |\n|---|---|---|---|---|\n")
		for _, k := range keysOf(t, s) {
			rules := k.rules
			if k.secret {
				rules = strings.TrimPrefix(rules+", secret", ", ")
			}
			fmt.Fprintf(&b, "| `%s` | %s | %s | %s | %s |\n", k.key, cell(k.typ, true), cell(k.def, true), cell(rules, true), cell(k.doc, false))
		}
	}
	return b.String()
}

// guideTitle names the guide a section links to.
func guideTitle(page string) string {
	p := strings.TrimPrefix(page, "../")
	if i := strings.Index(p, "#"); i >= 0 {
		p = p[:i]
	}
	return strings.TrimSuffix(p, ".md")
}

// cell escapes a value for a table cell; code values are wrapped in backticks.
func cell(s string, code bool) string {
	if s == "" {
		return ""
	}
	s = strings.ReplaceAll(s, "|", `\|`)
	if code {
		if strings.Contains(s, "`") {
			return "`` " + s + " ``"
		}
		return "`" + s + "`"
	}
	return s
}

// TestConfigSectionsComplete fails when a module binds a configuration struct
// that the reference does not list.
func TestConfigSectionsComplete(t *testing.T) {
	listed := map[string]bool{}
	for _, s := range sections {
		listed[s.dir+"."+s.typ] = true
	}
	var missing []string
	for _, p := range packages(t) {
		for _, f := range p.files {
			ast.Inspect(f, func(n ast.Node) bool {
				ix, ok := n.(*ast.IndexExpr)
				if !ok {
					return true
				}
				name := ""
				switch fn := ix.X.(type) {
				case *ast.SelectorExpr:
					if x, ok := fn.X.(*ast.Ident); ok && x.Name == "config" && fn.Sel.Name == "Bind" {
						name = "Bind"
					}
					if x, ok := fn.X.(*ast.Ident); ok && x.Name == "graft" && (fn.Sel.Name == "ProvideConfig" || fn.Sel.Name == "ProvideDynamicConfig") {
						name = fn.Sel.Name
					}
				case *ast.Ident:
					if p.dir == "." && (fn.Name == "Bind" || fn.Name == "ProvideConfig") {
						name = fn.Name
					}
				}
				if name == "" {
					return true
				}
				id, ok := ix.Index.(*ast.Ident)
				if !ok || len(id.Name) == 1 { // a type parameter: the caller's own struct
					return true
				}
				k := p.dir + "." + id.Name
				if !listed[k] {
					missing = append(missing, fmt.Sprintf("%s binds %s.%s", p.fset.Position(ix.Pos()), p.dir, id.Name))
				}
				return true
			})
		}
	}
	sort.Strings(missing)
	if len(missing) > 0 {
		t.Errorf("configuration structs not in the reference (add them to sections in internal/doccheck/config_test.go):\n  %s", strings.Join(missing, "\n  "))
	}
}
