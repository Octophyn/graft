package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
)

// graft diagnose: a live analysis of one running instance, from what its
// management endpoints already expose. /metrics is read twice, --window
// apart, so rates, latency percentiles and trends come from the difference;
// /readyz and /_graft/info give the state, /_graft/queries (dev tools) the
// slowest SQL. Rules turn that into findings with evidence and a suggestion.
// Only GET requests are sent, to the given URL; the token is a header only.

const diagnoseUsage = `graft diagnose [--url http://localhost:8080] [--token t] [--window 30s]
               [--slow 250ms] [--json] [--fail-on critical|warning]
  Analyse a running instance: readiness, HTTP and gRPC error rates and
  latency, saturation (load shedding, the database pool), slow and failing
  named queries, job and consumer backlogs, the outbox, open circuit breakers,
  cache hit ratios and runtime trends, each with a suggestion. /metrics is
  read twice, --window apart (0: one reading, current state only). The token
  is --token or GRAFT_ACTUATOR_TOKEN. --fail-on exits 1 when a finding of that
  severity (or worse) is found: a post-deploy or canary gate.`

// Finding is one result of graft diagnose.
type Finding struct {
	Severity   string `json:"severity"` // critical | warning | info
	Area       string `json:"area"`
	Title      string `json:"title"`
	Evidence   string `json:"evidence,omitempty"`
	Suggestion string `json:"suggestion,omitempty"`
}

func severityRank(s string) int {
	switch s {
	case "critical":
		return 0
	case "warning":
		return 1
	}
	return 2
}

// sample is one line of the Prometheus text exposition.
type sample struct {
	name   string
	labels map[string]string
	value  float64
}

// snapshot is one reading of /metrics.
type snapshot struct {
	at     time.Time
	byName map[string][]sample
}

// parseMetrics reads the Prometheus text exposition format (comments,
// labels with escapes, +Inf/NaN values; timestamps are ignored).
func parseMetrics(r io.Reader, at time.Time) (*snapshot, error) {
	s := &snapshot{at: at, byName: map[string][]sample{}}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 4<<20)
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || line[0] == '#' {
			continue
		}
		smp, err := parseSampleLine(line)
		if err != nil {
			return nil, fmt.Errorf("metrics line %d: %w", n, err)
		}
		s.byName[smp.name] = append(s.byName[smp.name], smp)
	}
	return s, sc.Err()
}

func parseSampleLine(line string) (sample, error) {
	smp := sample{labels: map[string]string{}}
	i := strings.IndexAny(line, "{ ")
	if i < 0 {
		return smp, errors.New("no value")
	}
	if i == 0 {
		return smp, errors.New("no metric name")
	}
	smp.name = line[:i]
	rest := line[i:]
	if rest[0] == '{' {
		j := 1
		for {
			for j < len(rest) && (rest[j] == ' ' || rest[j] == ',') {
				j++
			}
			if j >= len(rest) {
				return smp, errors.New("unterminated labels")
			}
			if rest[j] == '}' {
				j++
				break
			}
			eq := strings.IndexByte(rest[j:], '=')
			if eq < 0 || j+eq+1 >= len(rest) || rest[j+eq+1] != '"' {
				return smp, errors.New("malformed label")
			}
			key := rest[j : j+eq]
			k := j + eq + 2
			var b strings.Builder
			for ; k < len(rest) && rest[k] != '"'; k++ {
				if rest[k] == '\\' && k+1 < len(rest) {
					k++
					switch rest[k] {
					case 'n':
						b.WriteByte('\n')
					default:
						b.WriteByte(rest[k])
					}
					continue
				}
				b.WriteByte(rest[k])
			}
			if k >= len(rest) {
				return smp, errors.New("unterminated label value")
			}
			smp.labels[key] = b.String()
			j = k + 1
		}
		rest = rest[j:]
	}
	f := strings.Fields(rest)
	if len(f) == 0 {
		return smp, errors.New("no value")
	}
	v, err := parsePromFloat(f[0])
	if err != nil {
		return smp, err
	}
	smp.value = v
	return smp, nil
}

func parsePromFloat(s string) (float64, error) {
	switch s {
	case "+Inf", "Inf":
		return math.Inf(1), nil
	case "-Inf":
		return math.Inf(-1), nil
	case "NaN":
		return math.NaN(), nil
	}
	return strconv.ParseFloat(s, 64)
}

// series sums a metric by the labels in by (the others are added together).
func (s *snapshot) series(name string, by ...string) map[string]float64 {
	out := map[string]float64{}
	if s == nil {
		return out
	}
	for _, smp := range s.byName[name] {
		out[pick(smp.labels, by...)] += smp.value
	}
	return out
}

// pick renders the labels in by as a key ("GET /users/{id}").
func pick(l map[string]string, by ...string) string {
	parts := make([]string, len(by))
	for i, k := range by {
		parts[i] = l[k]
	}
	return strings.Join(parts, " ")
}

// total is the sum of every series of a metric, and whether it exists.
func (s *snapshot) total(name string) (float64, bool) {
	if s == nil {
		return 0, false
	}
	smps, ok := s.byName[name]
	var t float64
	for _, x := range smps {
		t += x.value
	}
	return t, ok
}

// delta is a counter's increase between two readings, per series key; a
// counter that went down was reset (a restart): its new value is the increase.
func delta(old, cur map[string]float64) map[string]float64 {
	out := map[string]float64{}
	for k, v := range cur {
		d := v - old[k]
		if d < 0 {
			d = v
		}
		out[k] = d
	}
	return out
}

// quantile estimates the q-quantile of a histogram's observations between
// two readings, per series (grouped by the labels in by), from the bucket
// increases, interpolating linearly inside the bucket.
func quantile(old, cur *snapshot, name string, q float64, by ...string) map[string]float64 {
	type bkt struct{ le, n float64 }
	group := func(s *snapshot) map[string]map[float64]float64 {
		out := map[string]map[float64]float64{}
		if s == nil {
			return out
		}
		for _, smp := range s.byName[name+"_bucket"] {
			le, err := parsePromFloat(smp.labels["le"])
			if err != nil {
				continue
			}
			k := pick(smp.labels, by...)
			if out[k] == nil {
				out[k] = map[float64]float64{}
			}
			out[k][le] += smp.value
		}
		return out
	}
	o, c := group(old), group(cur)
	res := map[string]float64{}
	for k, bs := range c {
		var list []bkt
		for le, n := range bs {
			d := n - o[k][le]
			if d < 0 {
				d = n
			}
			list = append(list, bkt{le, d})
		}
		sort.Slice(list, func(i, j int) bool { return list[i].le < list[j].le })
		if len(list) == 0 {
			continue
		}
		total := list[len(list)-1].n
		if total <= 0 {
			continue
		}
		rank := q * total
		prevLe, prevN := 0.0, 0.0
		for _, b := range list {
			if b.n >= rank {
				if math.IsInf(b.le, 1) {
					res[k] = prevLe // beyond the last bound: report it
				} else if b.n == prevN {
					res[k] = b.le
				} else {
					res[k] = prevLe + (b.le-prevLe)*(rank-prevN)/(b.n-prevN)
				}
				break
			}
			prevLe, prevN = b.le, b.n
		}
	}
	return res
}

// diagTarget reads the instance's management endpoints.
type diagTarget struct {
	base   *url.URL
	token  string
	client *http.Client
}

func (t *diagTarget) get(ctx context.Context, path string, limit int64) (int, []byte, error) {
	u := *t.base
	u.Path = strings.TrimRight(u.Path, "/") + path
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return 0, nil, err
	}
	if t.token != "" {
		req.Header.Set("Authorization", "Bearer "+t.token)
	}
	res, err := t.client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(io.LimitReader(res.Body, limit))
	return res.StatusCode, b, err
}

func (t *diagTarget) metrics(ctx context.Context) (*snapshot, error) {
	code, b, err := t.get(ctx, "/metrics", 64<<20)
	if err != nil {
		return nil, err
	}
	if code != http.StatusOK {
		return nil, fmt.Errorf("GET /metrics: %d (is the actuator module installed?)", code)
	}
	return parseMetrics(strings.NewReader(string(b)), time.Now())
}

// envelopeData returns the data of a Graft response envelope, or the body
// itself when it is not one.
func envelopeData(b []byte) json.RawMessage {
	var env struct {
		Status string          `json:"status"`
		Data   json.RawMessage `json:"data"`
	}
	if json.Unmarshal(b, &env) == nil && env.Data != nil && (env.Status == "success" || env.Status == "failure") {
		return env.Data
	}
	return b
}

type readiness struct {
	Status     string                    `json:"status"`
	Components map[string]readyComponent `json:"components"`
}

type readyComponent struct {
	Status string `json:"status"`
	Error  string `json:"error"`
}

type diagSpan struct {
	Name       string  `json:"name"`
	Kind       string  `json:"kind"`
	Query      string  `json:"query"`
	DurationMs float64 `json:"duration_ms"`
	Error      string  `json:"error"`
}

// diagInput is everything the rules look at.
type diagInput struct {
	old, cur *snapshot
	window   time.Duration
	slow     time.Duration
	ready    *readiness
	queries  []diagSpan
}

func cmdDiagnose(args []string) error {
	asJSON := hasBool(args, "json")
	pos, flags, err := parseArgs(stripBool(args, "json"), "url", "token", "window", "slow", "fail-on", "timeout")
	if err != nil || len(pos) > 0 {
		return fmt.Errorf("usage: %s", diagnoseUsage)
	}
	base, err := url.Parse(valueOr(flags["url"], "http://localhost:8080"))
	if err != nil || (base.Scheme != "http" && base.Scheme != "https") || base.Host == "" {
		return fmt.Errorf("--url must be an http(s) URL")
	}
	window, err := time.ParseDuration(valueOr(flags["window"], "30s"))
	if err != nil || window < 0 || window > time.Hour {
		return fmt.Errorf("--window is a duration up to 1h, e.g. 30s (0: one reading)")
	}
	slow, err := time.ParseDuration(valueOr(flags["slow"], "250ms"))
	if err != nil || slow <= 0 {
		return fmt.Errorf("--slow is a positive duration, e.g. 250ms")
	}
	failOn := flags["fail-on"]
	if failOn != "" && failOn != "critical" && failOn != "warning" {
		return fmt.Errorf("--fail-on is critical or warning")
	}
	timeout, err := time.ParseDuration(valueOr(flags["timeout"], "10s"))
	if err != nil || timeout <= 0 {
		return fmt.Errorf("--timeout is a positive duration")
	}
	token := flags["token"]
	if token == "" {
		token = os.Getenv("GRAFT_ACTUATOR_TOKEN")
	}
	if token != "" && base.Scheme == "http" && !loopbackHost(base.Hostname()) {
		return fmt.Errorf("refusing to send the actuator token in clear text to %s: use https, or a loopback address (an SSH tunnel or kubectl port-forward)", base.Redacted())
	}
	t := &diagTarget{base: base, token: token, client: &http.Client{Timeout: timeout,
		// Never follow a redirect: it could carry the token to another scheme or host.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
	ctx := context.Background()

	in := diagInput{window: window, slow: slow}
	var appLine string
	if code, b, err := t.get(ctx, "/_graft/info", 1<<20); err == nil && code == http.StatusOK {
		var info struct {
			App struct {
				Name, Version, Profile string
			} `json:"app"`
			UptimeSeconds float64 `json:"uptime_seconds"`
		}
		if json.Unmarshal(envelopeData(b), &info) == nil {
			appLine = fmt.Sprintf("%s %s (profile %s, up %s)", info.App.Name, info.App.Version, info.App.Profile,
				(time.Duration(info.UptimeSeconds) * time.Second).String())
		}
	} else if err == nil && (code == http.StatusUnauthorized || code == http.StatusForbidden) {
		fmt.Fprintln(os.Stderr, "note: /_graft/info refused the request: set --token or GRAFT_ACTUATOR_TOKEN for the full picture")
	}
	if _, b, err := t.get(ctx, "/readyz", 1<<20); err == nil {
		var r readiness
		if json.Unmarshal(envelopeData(b), &r) == nil && r.Status != "" {
			in.ready = &r
		}
	} else {
		return fmt.Errorf("%s does not answer: %w", base.Redacted(), err)
	}
	if window > 0 {
		if in.old, err = t.metrics(ctx); err != nil {
			return err
		}
		if !asJSON {
			fmt.Fprintf(os.Stderr, "reading %s for %s...\n", base.Redacted(), window)
		}
		time.Sleep(window)
	}
	if in.cur, err = t.metrics(ctx); err != nil {
		return err
	}
	if code, b, err := t.get(ctx, "/_graft/queries", 8<<20); err == nil && code == http.StatusOK {
		_ = json.Unmarshal(envelopeData(b), &in.queries)
	}

	findings := diagnose(in)
	if asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(map[string]any{"target": base.Redacted(), "app": appLine, "window": window.String(), "findings": findings}); err != nil {
			return err
		}
	} else {
		printFindings(os.Stdout, base.Redacted(), appLine, window, findings)
	}
	if failOn != "" {
		for _, f := range findings {
			if severityRank(f.Severity) <= severityRank(failOn) {
				return exitError(1)
			}
		}
	}
	return nil
}

// loopbackHost reports a host that is this machine.
func loopbackHost(h string) bool {
	if h == "localhost" {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

// printable removes control characters (terminal escape sequences included)
// from text that came from the target.
func printable(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '\t' {
			return ' '
		}
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0) {
			return -1
		}
		return r
	}, s)
}

func printFindings(w io.Writer, target, app string, window time.Duration, fs []Finding) {
	head := "graft diagnose " + target
	if app != "" {
		head += ": " + printable(app)
	}
	if window > 0 {
		head += ", over " + window.String()
	}
	fmt.Fprintln(w, head)
	counts := map[string]int{}
	for _, f := range fs {
		counts[f.Severity]++
		fmt.Fprintf(w, "\n%-8s  %-10s  %s\n", strings.ToUpper(f.Severity), f.Area, printable(f.Title))
		if f.Evidence != "" {
			fmt.Fprintf(w, "%22s%s\n", "", printable(f.Evidence))
		}
		if f.Suggestion != "" {
			fmt.Fprintf(w, "%22s-> %s\n", "", printable(f.Suggestion))
		}
	}
	if len(fs) == 0 {
		fmt.Fprintln(w, "\nNothing found: no errors, saturation or backlog in what the instance reports.")
	}
	fmt.Fprintf(w, "\n%d critical, %d warning(s), %d info\n", counts["critical"], counts["warning"], counts["info"])
}

// diagnose runs every rule.
func diagnose(in diagInput) []Finding {
	var out []Finding
	for _, rule := range diagRules {
		out = append(out, rule(in)...)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if a, b := severityRank(out[i].Severity), severityRank(out[j].Severity); a != b {
			return a < b
		}
		return out[i].Area < out[j].Area
	})
	return out
}
