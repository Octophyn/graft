package doccheck

import (
	"flag"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
	"unicode"
)

var update = flag.Bool("update", false, "rewrite the generated reference pages in DevDocs/reference")

// generated are the pages written from the source, and their renderers.
var generated = map[string]func(*testing.T) string{
	"DevDocs/reference/configuration.md": renderConfigReference,
	"DevDocs/reference/error-codes.md":   renderErrorCodes,
}

// TestGeneratedReference fails when a generated page differs from what the
// source produces; go test -run TestGeneratedReference -update rewrites them.
func TestGeneratedReference(t *testing.T) {
	for file, render := range generated {
		want := render(t)
		p := filepath.Join(root(t), file)
		if *update {
			if err := os.WriteFile(p, []byte(want), 0o644); err != nil {
				t.Fatal(err)
			}
			continue
		}
		got, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("%s: %v (run make docs-update)", file, err)
		}
		if string(got) != want {
			t.Errorf("%s is out of date with the source: run make docs-update and review the diff", file)
		}
	}
}

// doc is one Markdown page, split into prose (code blocks and inline code
// removed) and its inline code spans.
type doc struct {
	path  string // relative to the root
	text  string
	prose []line
	spans []span
	code  []line // lines of fenced code blocks
}

type line struct {
	n    int
	text string
}

type span struct {
	n    int
	text string
}

var inlineCode = regexp.MustCompile("`+[^`]+`+")

func readDoc(t *testing.T, rel string) *doc {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root(t), rel))
	if err != nil {
		t.Fatal(err)
	}
	d := &doc{path: rel, text: string(b)}
	fence := ""
	for i, l := range strings.Split(d.text, "\n") {
		trim := strings.TrimSpace(l)
		if strings.HasPrefix(trim, "```") || strings.HasPrefix(trim, "~~~") {
			marker := trim[:3]
			if fence == "" {
				fence = marker
			} else if strings.HasPrefix(trim, fence) {
				fence = ""
			}
			continue
		}
		if fence != "" {
			d.code = append(d.code, line{n: i + 1, text: l})
			continue
		}
		for _, s := range inlineCode.FindAllString(l, -1) {
			d.spans = append(d.spans, span{n: i + 1, text: strings.Trim(strings.TrimSpace(strings.Trim(s, "`")), " ")})
		}
		d.prose = append(d.prose, line{n: i + 1, text: inlineCode.ReplaceAllString(l, "code")})
	}
	return d
}

// docs returns every page under DevDocs/ and the Markdown files at the root.
func docs(t *testing.T) []*doc {
	t.Helper()
	base := root(t)
	var out []*doc
	err := filepath.WalkDir(filepath.Join(base, "DevDocs"), func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() && strings.HasSuffix(p, ".md") {
			rel, _ := filepath.Rel(base, p)
			out = append(out, readDoc(t, filepath.ToSlash(rel)))
		}
		return nil
	})
	if err != nil {
		t.Fatalf("DevDocs: %v", err)
	}
	for _, f := range []string{"README.md", "CHANGELOG.md", "SECURITY.md", "api/README.md"} {
		out = append(out, readDoc(t, f))
	}
	return out
}

// TestPagesHaveATitleAndSummary: the website takes each page's title from its
// first heading and its description from the first paragraph.
func TestPagesHaveATitleAndSummary(t *testing.T) {
	for _, d := range docs(t) {
		if !strings.HasPrefix(d.path, "DevDocs/") {
			continue
		}
		var first, second string
		for _, l := range strings.Split(d.text, "\n") {
			if strings.TrimSpace(l) == "" {
				continue
			}
			if first == "" {
				first = l
				continue
			}
			second = l
			break
		}
		if !strings.HasPrefix(first, "# ") {
			t.Errorf("%s: must start with a level-1 heading (# Title)", d.path)
			continue
		}
		if second == "" || strings.HasPrefix(second, "#") || strings.HasPrefix(second, "|") || strings.HasPrefix(second, "```") || strings.HasPrefix(second, "<") || strings.HasPrefix(second, "-") {
			t.Errorf("%s: the title must be followed by a one-paragraph summary (the website's page description)", d.path)
		}
		if n := countH1(d.text) - 1; n > 0 {
			t.Errorf("%s: has %d more level-1 headings; use ## for sections", d.path, n)
		}
	}
}

// countH1 counts level-1 headings outside code blocks.
func countH1(text string) int {
	n, fence := 0, false
	for _, l := range strings.Split(text, "\n") {
		if strings.HasPrefix(strings.TrimSpace(l), "```") {
			fence = !fence
		}
		if !fence && strings.HasPrefix(l, "# ") {
			n++
		}
	}
	return n
}

var mdLink = regexp.MustCompile(`\]\(([^)\s]+)(?:\s+"[^"]*")?\)`)

// TestLinksResolve: every relative link points at a file in the repository,
// and every #anchor at a heading of that page.
func TestLinksResolve(t *testing.T) {
	base := root(t)
	anchors := map[string]map[string]bool{}
	anchorsOf := func(rel string) map[string]bool {
		if a, ok := anchors[rel]; ok {
			return a
		}
		a := map[string]bool{}
		b, err := os.ReadFile(filepath.Join(base, rel))
		if err == nil {
			counts := map[string]int{}
			fence := false
			for _, l := range strings.Split(string(b), "\n") {
				if strings.HasPrefix(strings.TrimSpace(l), "```") {
					fence = !fence
				}
				if fence || !strings.HasPrefix(l, "#") {
					continue
				}
				h := strings.TrimSpace(strings.TrimLeft(l, "#"))
				s := slug(h)
				if counts[s] > 0 {
					a[fmt.Sprintf("%s-%d", s, counts[s])] = true
				} else {
					a[s] = true
				}
				counts[s]++
			}
		}
		anchors[rel] = a
		return a
	}
	for _, d := range docs(t) {
		for _, l := range d.prose {
			if strings.Contains(l.text, "]()") {
				t.Errorf("%s:%d: a link with no target", d.path, l.n)
			}
			for _, m := range mdLink.FindAllStringSubmatch(l.text, -1) {
				target := m[1]
				if strings.HasPrefix(target, "http://") || strings.HasPrefix(target, "https://") || strings.HasPrefix(target, "mailto:") {
					continue
				}
				file, anchor, _ := strings.Cut(target, "#")
				rel := d.path
				if file != "" {
					if strings.HasPrefix(file, "/") {
						t.Errorf("%s:%d: %s: use a relative link", d.path, l.n, target)
						continue
					}
					rel = path.Clean(path.Join(path.Dir(d.path), file))
					if strings.HasPrefix(rel, "..") {
						t.Errorf("%s:%d: %s points outside the repository", d.path, l.n, target)
						continue
					}
					if _, err := os.Stat(filepath.Join(base, rel)); err != nil {
						t.Errorf("%s:%d: %s: no such file", d.path, l.n, target)
						continue
					}
				}
				if anchor != "" && strings.HasSuffix(rel, ".md") && !anchorsOf(rel)[anchor] {
					t.Errorf("%s:%d: %s: no heading with anchor #%s in %s", d.path, l.n, target, anchor, rel)
				}
			}
		}
	}
}

// slug is the anchor GitHub and the website give a heading.
func slug(h string) string {
	h = regexp.MustCompile("`([^`]*)`").ReplaceAllString(h, "$1")
	h = regexp.MustCompile(`\[([^\]]*)\]\([^)]*\)`).ReplaceAllString(h, "$1")
	var b strings.Builder
	for _, r := range strings.ToLower(h) {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '-':
			b.WriteRune(r)
		case r == ' ':
			b.WriteRune('-')
		}
	}
	return b.String()
}

// TestNoInternalReferences: the documentation is for users of Graft; it does
// not point at the maintainer's notes, which are not in the repository.
func TestNoInternalReferences(t *testing.T) {
	bad := regexp.MustCompile(`(^|[^A-Za-z])(Dev/[A-Za-z]|Plan_v2|GAPS\.md|API_REVIEW|SECURITY_AUDIT|RELEASING\.md|PERFORMANCE\.md)`)
	for _, d := range docs(t) {
		for i, l := range strings.Split(d.text, "\n") {
			if m := bad.FindString(l); m != "" {
				t.Errorf("%s:%d: refers to the maintainer's notes (%s)", d.path, i+1, strings.TrimSpace(m))
			}
		}
	}
}

// graftNames maps each Graft package name to the names it exports
// ("Name" and "Type.Member").
func graftNames(t *testing.T) map[string]map[string]bool {
	t.Helper()
	out := map[string]map[string]bool{}
	for _, p := range packages(t) {
		if out[p.name] == nil {
			out[p.name] = map[string]bool{}
		}
		for n := range p.exported() {
			out[p.name][n] = true
		}
	}
	return out
}

var qualified = regexp.MustCompile(`(^|[^\w.])([a-z][a-z0-9]*)\.([A-Z]\w*)(?:\.([A-Z]\w*))?(\*)?`)

// notGraftInCode are package names Graft shares with libraries that code
// samples also use (the AWS SDK's aws package next to secrets/aws).
var notGraftInCode = map[string]bool{"aws": true}

// TestIdentifiersExist: every pkg.Name a page uses, in inline code or a code
// sample, for a Graft package, exists in that package (renamed or removed
// API makes the page wrong).
func TestIdentifiersExist(t *testing.T) {
	names := graftNames(t)
	check := func(d *doc, n int, text string, inCode bool) {
		for _, m := range qualified.FindAllStringSubmatch(text, -1) {
			pkgName, name, member := m[2], m[3], m[4]
			exported, ok := names[pkgName]
			if !ok || m[5] != "" || inCode && notGraftInCode[pkgName] { // m[5]: a wildcard (web.Parse*)
				continue
			}
			if !exported[name] {
				t.Errorf("%s:%d: %s.%s does not exist", d.path, n, pkgName, name)
				continue
			}
			if member != "" && !exported[name+"."+member] {
				t.Errorf("%s:%d: %s.%s has no member %s", d.path, n, pkgName, name, member)
			}
		}
	}
	for _, d := range docs(t) {
		if d.path == "CHANGELOG.md" { // history names what existed then
			continue
		}
		for _, s := range d.spans {
			check(d, s.n, s.text, false)
		}
		for _, l := range d.code {
			check(d, l.n, l.text, true)
		}
	}
}

// keyAliases maps prefixes whose keys mirror another section: a named
// datasource has the database's keys, a named cache instance or broker its
// driver's.
var keyAliases = []struct {
	re *regexp.Regexp
	to string
}{
	{regexp.MustCompile(`^database\.datasources\.[^.]+`), "database"},
	{regexp.MustCompile(`^cache\.instances\.[^.]+\.redis`), "cache.redis"},
	{regexp.MustCompile(`^messaging\.brokers\.[^.]+\.(kafka|nats|rabbitmq|sqs|memory)`), "messaging.$1"},
}

// foreignKeys are keys of other software that the pages quote.
var foreignKeys = map[string]bool{
	"security.protocol": true, // a Kafka client property, in the Spring migration guide
}

var keyLike = regexp.MustCompile(`^([a-z][a-z0-9_]*)((?:\.(?:[a-z0-9_]+|<[a-z]+>))+)(?:\s*[:=].*)?$`)

// TestConfigKeysExist: every configuration key a page names in inline code
// is a key, or a section, of the reference.
func TestConfigKeysExist(t *testing.T) {
	keys := allKeys(t)
	roots := map[string]bool{}
	for _, s := range sections {
		roots[strings.Split(s.key, ".")[0]] = true
	}
	known := func(k string) bool {
		segs := strings.Split(k, ".")
		for _, ck := range keys {
			want := strings.Split(ck.key, ".")
			if len(want) < len(segs) {
				continue
			}
			match := true
			for i, s := range segs {
				if want[i] != s && want[i] != "<name>" && s != "<name>" {
					match = false
					break
				}
			}
			if match {
				return true
			}
		}
		return false
	}
	for _, d := range docs(t) {
		if d.path == "CHANGELOG.md" {
			continue
		}
		for _, s := range d.spans {
			m := keyLike.FindStringSubmatch(s.text)
			if m == nil || !roots[m[1]] {
				continue
			}
			k := m[1] + m[2]
			if foreignKeys[k] {
				continue
			}
			for _, a := range keyAliases {
				k = a.re.ReplaceAllString(k, a.to)
			}
			if regexp.MustCompile(`\.(md|go|yaml|yml|txt|json|proto|sql|toml|env|mod|sum)$`).MatchString(k) {
				continue
			}
			if !known(k) {
				t.Errorf("%s:%d: `%s`: no configuration key %s", d.path, s.n, s.text, k)
			}
		}
	}
}

// TestModulesDocumented: the module catalog lists every published module.
func TestModulesDocumented(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(root(t), "DevDocs/reference/modules.md"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(b)
	for _, m := range modules(t) {
		want := "`" + modulePath + "`"
		if m != "." {
			want = "`" + m + "`"
		}
		if !strings.Contains(text, want) {
			t.Errorf("DevDocs/reference/modules.md does not list the module %s", want)
		}
	}
}

// TestCLICommandsDocumented: the CLI reference covers every command.
func TestCLICommandsDocumented(t *testing.T) {
	src, err := os.ReadFile(filepath.Join(root(t), "cmd/graft/main.go"))
	if err != nil {
		t.Fatal(err)
	}
	ref, err := os.ReadFile(filepath.Join(root(t), "DevDocs/reference/cli.md"))
	if err != nil {
		t.Fatal(err)
	}
	cases := regexp.MustCompile(`case ("[a-z-]+"(?:, "[a-z-]+")*):`).FindAllStringSubmatch(string(src), -1)
	var missing []string
	for _, c := range cases {
		for _, q := range strings.Split(c[1], ", ") {
			cmd := strings.Trim(q, `"`)
			if strings.HasPrefix(cmd, "-") || cmd == "help" {
				continue
			}
			if !strings.Contains(string(ref), "graft "+cmd) {
				missing = append(missing, cmd)
			}
		}
	}
	sort.Strings(missing)
	if len(missing) > 0 {
		t.Errorf("DevDocs/reference/cli.md does not document: graft %s", strings.Join(missing, ", graft "))
	}
}
