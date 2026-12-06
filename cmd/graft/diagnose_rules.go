package main

import (
	"fmt"
	"sort"
	"strings"
	"time"
)

// The rules of graft diagnose. Each reads the two readings and returns
// findings; rate rules need traffic in the window (minEvents) so that one
// failure out of two requests does not read as a 50% error rate.

const minEvents = 20

var diagRules = []func(diagInput) []Finding{
	ruleReadiness,
	ruleMigrations,
	ruleHTTPErrors,
	ruleHTTPLatency,
	ruleShedding,
	ruleRPC,
	ruleDBPool,
	ruleNamedQueries,
	ruleSlowSQL,
	ruleJobs,
	ruleMessaging,
	ruleOutbox,
	ruleResilience,
	ruleHTTPClients,
	ruleCache,
	ruleRuntime,
	ruleNoTraffic,
}

func pct(part, whole float64) float64 {
	if whole == 0 {
		return 0
	}
	return 100 * part / whole
}

func secs(s float64) string {
	return time.Duration(s * float64(time.Second)).Round(time.Millisecond).String()
}

func sortedMapKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func ruleReadiness(in diagInput) []Finding {
	if in.ready == nil || in.ready.Status == "UP" {
		return nil
	}
	var out []Finding
	for _, name := range sortedMapKeys(in.ready.Components) {
		c := in.ready.Components[name]
		if c.Status == "UP" {
			continue
		}
		f := Finding{Severity: "critical", Area: "health", Title: "readiness check " + name + " is " + c.Status,
			Suggestion: "the instance is taken out of load balancing until it recovers"}
		if c.Error != "" {
			f.Evidence = c.Error
		}
		out = append(out, f)
	}
	if len(out) == 0 {
		out = append(out, Finding{Severity: "critical", Area: "health", Title: "the instance is not ready (" + in.ready.Status + ")",
			Suggestion: "set actuator.health.details (or use the token) to see which check fails"})
	}
	return out
}

func ruleMigrations(in diagInput) []Finding {
	var out []Finding
	if v, ok := in.cur.total("db_migrations_dirty"); ok && v > 0 {
		out = append(out, Finding{Severity: "critical", Area: "database", Title: fmt.Sprintf("%.0f migration(s) left dirty by a failed run", v),
			Suggestion: "graft migrate status, fix the schema, then graft migrate resolve"})
	}
	if v, ok := in.cur.total("db_migrations_pending"); ok && v > 0 {
		out = append(out, Finding{Severity: "warning", Area: "database", Title: fmt.Sprintf("%.0f migration(s) shipped but not applied", v),
			Suggestion: "graft migrate up, or check database.migrate for this environment"})
	}
	return out
}

// httpRoutes sums http_server_requests_total increases per "METHOD route",
// with the 5xx and 429 parts.
func httpRoutes(in diagInput) (total, server, limited map[string]float64) {
	total, server, limited = map[string]float64{}, map[string]float64{}, map[string]float64{}
	if in.old == nil {
		return
	}
	d := delta(in.old.series("http_server_requests_total", "method", "route", "status"), in.cur.series("http_server_requests_total", "method", "route", "status"))
	for k, v := range d {
		i := strings.LastIndexByte(k, ' ')
		route, status := k[:i], k[i+1:]
		if strings.HasSuffix(route, " unmatched") {
			continue
		}
		total[route] += v
		if strings.HasPrefix(status, "5") {
			server[route] += v
		}
		if status == "429" {
			limited[route] += v
		}
	}
	return
}

func ruleHTTPErrors(in diagInput) []Finding {
	total, server, limited := httpRoutes(in)
	var out []Finding
	for _, r := range sortedMapKeys(total) {
		n := total[r]
		if n < minEvents {
			continue
		}
		if rate := pct(server[r], n); rate >= 1 {
			sev := "warning"
			if rate >= 5 {
				sev = "critical"
			}
			out = append(out, Finding{Severity: sev, Area: "http", Title: fmt.Sprintf("%s fails %.1f%% of requests (5xx)", r, rate),
				Evidence:   fmt.Sprintf("%.0f of %.0f requests in the window", server[r], n),
				Suggestion: "look at its errors in the logs (level error, route " + r + ") and its dependencies below"})
		}
		if rate := pct(limited[r], n); rate >= 10 {
			out = append(out, Finding{Severity: "warning", Area: "http", Title: fmt.Sprintf("%s rate-limits %.0f%% of requests (429)", r, rate),
				Evidence:   fmt.Sprintf("%.0f of %.0f requests in the window", limited[r], n),
				Suggestion: "if this is legitimate traffic, raise the endpoint's RateLimit"})
		}
	}
	return out
}

func ruleHTTPLatency(in diagInput) []Finding {
	if in.old == nil {
		return nil
	}
	total, _, _ := httpRoutes(in)
	p95 := quantile(in.old, in.cur, "http_server_request_duration_seconds", 0.95, "method", "route")
	p99 := quantile(in.old, in.cur, "http_server_request_duration_seconds", 0.99, "method", "route")
	slow := in.slow.Seconds()
	var out []Finding
	for _, r := range sortedMapKeys(p95) {
		if total[r] < minEvents || p95[r] <= slow {
			continue
		}
		sev := "warning"
		if p95[r] > 5*slow {
			sev = "critical"
		}
		out = append(out, Finding{Severity: sev, Area: "http", Title: fmt.Sprintf("%s is slow: p95 ~%s", r, secs(p95[r])),
			Evidence:   fmt.Sprintf("p95 ~%s, p99 ~%s over %.0f requests (--slow %s; estimated from the histogram buckets)", secs(p95[r]), secs(p99[r]), total[r], in.slow),
			Suggestion: "the slow queries and calls below are the usual cause; the dev UI (/_graft/) shows one request's spans"})
	}
	return out
}

func ruleShedding(in diagInput) []Finding {
	var out []Finding
	shed := delta(in.old.series("graft_concurrency_shed_total", "name"), in.cur.series("graft_concurrency_shed_total", "name"))
	inflight, limit := in.cur.series("graft_concurrency_in_flight", "name"), in.cur.series("graft_concurrency_limit", "name")
	for _, n := range sortedMapKeys(limit) {
		if in.old != nil && shed[n] > 0 {
			out = append(out, Finding{Severity: "critical", Area: "saturation", Title: fmt.Sprintf("concurrency limit %s shed %.0f request(s)", n, shed[n]),
				Evidence:   fmt.Sprintf("in flight %.0f of %.0f", inflight[n], limit[n]),
				Suggestion: "the instance is at capacity: scale out, or raise the limit if the CPU and database have room"})
		} else if limit[n] > 0 && inflight[n] >= limit[n] {
			out = append(out, Finding{Severity: "warning", Area: "saturation", Title: "concurrency limit " + n + " is full",
				Evidence: fmt.Sprintf("in flight %.0f of %.0f", inflight[n], limit[n])})
		}
	}
	return out
}

// rpcServerCodes are the gRPC codes that mean the server failed.
var rpcServerCodes = map[string]bool{"Unknown": true, "Internal": true, "Unavailable": true, "DeadlineExceeded": true, "DataLoss": true, "Unimplemented": true}

func ruleRPC(in diagInput) []Finding {
	if in.old == nil {
		return nil
	}
	d := delta(in.old.series("rpc_server_handled_total", "service", "method", "code"), in.cur.series("rpc_server_handled_total", "service", "method", "code"))
	total, failed := map[string]float64{}, map[string]float64{}
	for k, v := range d {
		i := strings.LastIndexByte(k, ' ')
		m := strings.Replace(k[:i], " ", "/", 1)
		total[m] += v
		if rpcServerCodes[k[i+1:]] {
			failed[m] += v
		}
	}
	var out []Finding
	for _, m := range sortedMapKeys(total) {
		if total[m] < minEvents {
			continue
		}
		if rate := pct(failed[m], total[m]); rate >= 1 {
			sev := "warning"
			if rate >= 5 {
				sev = "critical"
			}
			out = append(out, Finding{Severity: sev, Area: "grpc", Title: fmt.Sprintf("%s fails %.1f%% of calls", m, rate),
				Evidence: fmt.Sprintf("%.0f of %.0f calls ended Internal, Unknown, Unavailable, DeadlineExceeded, DataLoss or Unimplemented", failed[m], total[m])})
		}
	}
	p95 := quantile(in.old, in.cur, "rpc_server_handling_seconds", 0.95, "service", "method")
	for _, k := range sortedMapKeys(p95) {
		m := strings.Replace(k, " ", "/", 1)
		if total[m] >= minEvents && p95[k] > in.slow.Seconds() {
			out = append(out, Finding{Severity: "warning", Area: "grpc", Title: fmt.Sprintf("%s is slow: p95 ~%s", m, secs(p95[k]))})
		}
	}
	return out
}

func ruleDBPool(in diagInput) []Finding {
	var out []Finding
	maxOpen, inUse := in.cur.series("db_pool_max_open_connections", "driver"), in.cur.series("db_pool_in_use_connections", "driver")
	waits := delta(in.old.series("db_pool_wait_total", "driver"), in.cur.series("db_pool_wait_total", "driver"))
	waited := delta(in.old.series("db_pool_wait_seconds_total", "driver"), in.cur.series("db_pool_wait_seconds_total", "driver"))
	for _, k := range sortedMapKeys(maxOpen) {
		label := "database pool"
		if k != "" {
			label = k + " pool"
		}
		full := maxOpen[k] > 0 && inUse[k] >= maxOpen[k]
		if in.old == nil || waits[k] == 0 {
			if full {
				out = append(out, Finding{Severity: "warning", Area: "database", Title: label + " is fully in use",
					Evidence: fmt.Sprintf("%.0f of %.0f connections in use", inUse[k], maxOpen[k])})
			}
			continue
		}
		avg := waited[k] / waits[k]
		sev := "warning"
		if full || avg > in.slow.Seconds() {
			sev = "critical"
		}
		out = append(out, Finding{Severity: sev, Area: "database", Title: fmt.Sprintf("%s: callers waited for a connection %.0f time(s)", label, waits[k]),
			Evidence:   fmt.Sprintf("average wait %s; %.0f of %.0f connections in use now", secs(avg), inUse[k], maxOpen[k]),
			Suggestion: fmt.Sprintf("raise database.max_open_conns (now %.0f) if the database has room, or shorten the transactions and queries holding connections", maxOpen[k])})
	}
	return out
}

func ruleNamedQueries(in diagInput) []Finding {
	if in.old == nil {
		return nil
	}
	calls := delta(in.old.series("db_query_duration_seconds_count", "query"), in.cur.series("db_query_duration_seconds_count", "query"))
	errs := delta(in.old.series("db_query_errors_total", "query"), in.cur.series("db_query_errors_total", "query"))
	p95 := quantile(in.old, in.cur, "db_query_duration_seconds", 0.95, "query")
	var out []Finding
	for _, q := range sortedMapKeys(calls) {
		n := calls[q]
		if n == 0 {
			continue
		}
		if errs[q] > 0 && (n >= minEvents || errs[q] >= 5) {
			rate := pct(errs[q], n)
			sev := "warning"
			if rate >= 5 {
				sev = "critical"
			}
			out = append(out, Finding{Severity: sev, Area: "queries", Title: fmt.Sprintf("named query %s fails %.1f%% of runs", q, rate),
				Evidence: fmt.Sprintf("%.0f of %.0f runs", errs[q], n), Suggestion: "graft db check, and the query's spans (named after it) in your traces"})
		}
		if p, ok := p95[q]; ok && n >= 5 && p > in.slow.Seconds() {
			out = append(out, Finding{Severity: "warning", Area: "queries", Title: fmt.Sprintf("named query %s is slow: p95 ~%s", q, secs(p)),
				Evidence:   fmt.Sprintf("%.0f runs in the window", n),
				Suggestion: "EXPLAIN it (graft db query 'EXPLAIN ...') and check its indexes"})
		}
	}
	return out
}

// ruleSlowSQL lists the slowest statements the dev tools recorded.
func ruleSlowSQL(in diagInput) []Finding {
	type agg struct {
		n, max, sum float64
	}
	by := map[string]*agg{}
	for _, s := range in.queries {
		if s.Query == "" || s.DurationMs < float64(in.slow.Milliseconds()) {
			continue
		}
		q := strings.Join(strings.Fields(s.Query), " ")
		if len(q) > 160 {
			q = q[:157] + "..."
		}
		a := by[q]
		if a == nil {
			a = &agg{}
			by[q] = a
		}
		a.n++
		a.sum += s.DurationMs
		a.max = max(a.max, s.DurationMs)
	}
	keys := sortedMapKeys(by)
	sort.SliceStable(keys, func(i, j int) bool { return by[keys[i]].max > by[keys[j]].max })
	var out []Finding
	for i, q := range keys {
		if i == 5 {
			break
		}
		a := by[q]
		out = append(out, Finding{Severity: "info", Area: "queries", Title: "slow SQL: " + q,
			Evidence: fmt.Sprintf("%.0f run(s) over %s, slowest %.0fms, average %.0fms (recent queries, dev tools)", a.n, in.slow, a.max, a.sum/a.n)})
	}
	return out
}

func ruleJobs(in diagInput) []Finding {
	var out []Finding
	depth := in.cur.series("jobs_queue_depth", "state")
	if in.old != nil {
		before := in.old.series("jobs_queue_depth", "state")
		if grew := depth["pending"] - before["pending"]; grew > 0 && depth["pending"] >= minEvents {
			out = append(out, Finding{Severity: "warning", Area: "jobs", Title: fmt.Sprintf("the job queue is growing: %.0f pending (+%.0f)", depth["pending"], grew),
				Suggestion: "workers do not keep up: raise jobs.concurrency or run more instances"})
		}
		if grew := depth["dead"] - before["dead"]; grew > 0 {
			out = append(out, Finding{Severity: "warning", Area: "jobs", Title: fmt.Sprintf("%.0f job(s) went dead in the window (%.0f dead in total)", grew, depth["dead"]),
				Suggestion: "graft jobs dead, then graft jobs retry <id> (or --all-dead) once the cause is fixed"})
		}
		processed := delta(in.old.series("jobs_processed_total", "job", "outcome"), in.cur.series("jobs_processed_total", "job", "outcome"))
		total, retried := map[string]float64{}, map[string]float64{}
		for k, v := range processed {
			i := strings.LastIndexByte(k, ' ')
			total[k[:i]] += v
			if k[i+1:] == "retried" {
				retried[k[:i]] += v
			}
		}
		for _, j := range sortedMapKeys(total) {
			if total[j] >= minEvents && pct(retried[j], total[j]) >= 10 {
				out = append(out, Finding{Severity: "warning", Area: "jobs", Title: fmt.Sprintf("job %s fails and retries %.0f%% of attempts", j, pct(retried[j], total[j]))})
			}
		}
	}
	if depth["pending"] >= 1000 && len(out) == 0 {
		out = append(out, Finding{Severity: "info", Area: "jobs", Title: fmt.Sprintf("%.0f jobs pending", depth["pending"])})
	}
	return out
}

func ruleMessaging(in diagInput) []Finding {
	var out []Finding
	lag := in.cur.series("messaging_consumer_lag", "topic", "group")
	before := in.old.series("messaging_consumer_lag", "topic", "group")
	for _, k := range sortedMapKeys(lag) {
		growing := in.old != nil && lag[k] > before[k] && lag[k] >= minEvents
		if growing || lag[k] >= 1000 {
			out = append(out, Finding{Severity: "warning", Area: "messaging", Title: fmt.Sprintf("consumer %s is behind by %.0f message(s)", k, lag[k]),
				Evidence:   map[bool]string{true: fmt.Sprintf("+%.0f in the window", lag[k]-before[k]), false: ""}[growing],
				Suggestion: "raise its Concurrency(n) (or messaging.concurrency), or speed up the handler"})
		}
	}
	if in.old == nil {
		return out
	}
	d := delta(in.old.series("messaging_consumed_total", "topic", "group", "outcome"), in.cur.series("messaging_consumed_total", "topic", "group", "outcome"))
	total, retried, dead := map[string]float64{}, map[string]float64{}, map[string]float64{}
	for k, v := range d {
		i := strings.LastIndexByte(k, ' ')
		total[k[:i]] += v
		switch k[i+1:] {
		case "retried":
			retried[k[:i]] += v
		case "dead":
			dead[k[:i]] += v
		}
	}
	for _, k := range sortedMapKeys(total) {
		if dead[k] > 0 {
			out = append(out, Finding{Severity: "warning", Area: "messaging", Title: fmt.Sprintf("consumer %s dead-lettered %.0f message(s)", k, dead[k]),
				Suggestion: "graft messaging dlq list <topic>, then graft messaging dlq replay <topic> once fixed"})
		}
		if total[k] >= minEvents && pct(retried[k], total[k]) >= 10 {
			out = append(out, Finding{Severity: "warning", Area: "messaging", Title: fmt.Sprintf("consumer %s retries %.0f%% of messages", k, pct(retried[k], total[k]))})
		}
	}
	return out
}

func ruleOutbox(in diagInput) []Finding {
	var out []Finding
	if age, ok := in.cur.total("outbox_oldest_pending_seconds"); ok && age > 60 {
		sev := "warning"
		if age > 600 {
			sev = "critical"
		}
		pending, _ := in.cur.total("outbox_pending")
		out = append(out, Finding{Severity: sev, Area: "outbox", Title: "the outbox is behind: oldest message waiting " + secs(age),
			Evidence:   fmt.Sprintf("%.0f pending", pending),
			Suggestion: "check the broker and the relay's errors (outbox_publish_failures_total); only one instance relays at a time"})
	}
	if parked, ok := in.cur.total("outbox_parked"); ok && parked > 0 {
		out = append(out, Finding{Severity: "warning", Area: "outbox", Title: fmt.Sprintf("%.0f outbox message(s) parked after outbox.max_attempts", parked),
			Suggestion: "graft outbox parked, then graft outbox replay <id> once the cause is fixed"})
	}
	if in.old != nil {
		if f := delta(in.old.series("outbox_publish_failures_total"), in.cur.series("outbox_publish_failures_total"))[""]; f > 0 {
			out = append(out, Finding{Severity: "warning", Area: "outbox", Title: fmt.Sprintf("the outbox relay failed %.0f cycle(s)", f)})
		}
	}
	return out
}

func ruleResilience(in diagInput) []Finding {
	var out []Finding
	state := in.cur.series("graft_breaker_state", "name")
	for _, n := range sortedMapKeys(state) {
		switch state[n] {
		case 2:
			out = append(out, Finding{Severity: "critical", Area: "resilience", Title: "circuit breaker " + n + " is open",
				Suggestion: "calls through it fail fast: the dependency behind it is failing"})
		case 1:
			out = append(out, Finding{Severity: "warning", Area: "resilience", Title: "circuit breaker " + n + " is half-open (probing)"})
		}
	}
	if in.old != nil {
		rej := delta(in.old.series("graft_bulkhead_rejected_total", "name"), in.cur.series("graft_bulkhead_rejected_total", "name"))
		for _, n := range sortedMapKeys(rej) {
			if rej[n] > 0 {
				out = append(out, Finding{Severity: "warning", Area: "resilience", Title: fmt.Sprintf("bulkhead %s rejected %.0f call(s)", n, rej[n]),
					Suggestion: "it is full: the dependency is slow, or its limit too low"})
			}
		}
	}
	return out
}

func ruleHTTPClients(in diagInput) []Finding {
	var out []Finding
	open := in.cur.series("http_client_circuit_open", "client", "host")
	for _, k := range sortedMapKeys(open) {
		if open[k] > 0 {
			out = append(out, Finding{Severity: "critical", Area: "upstream", Title: "the circuit to " + k + " is open",
				Suggestion: "calls to it fail fast until it recovers"})
		}
	}
	if in.old == nil {
		return out
	}
	d := delta(in.old.series("http_client_requests_total", "client", "host", "status"), in.cur.series("http_client_requests_total", "client", "host", "status"))
	total, failed := map[string]float64{}, map[string]float64{}
	for k, v := range d {
		i := strings.LastIndexByte(k, ' ')
		total[k[:i]] += v
		if st := k[i+1:]; st == "error" || strings.HasPrefix(st, "5") {
			failed[k[:i]] += v
		}
	}
	for _, k := range sortedMapKeys(total) {
		if total[k] >= minEvents && pct(failed[k], total[k]) >= 5 {
			out = append(out, Finding{Severity: "warning", Area: "upstream", Title: fmt.Sprintf("calls to %s fail %.0f%% of the time", k, pct(failed[k], total[k])),
				Evidence: fmt.Sprintf("%.0f of %.0f attempts were 5xx or had no response", failed[k], total[k])})
		}
	}
	return out
}

func ruleCache(in diagInput) []Finding {
	var out []Finding
	if v, ok := in.cur.total("cache_backend_unavailable"); ok && v > 0 {
		out = append(out, Finding{Severity: "critical", Area: "cache", Title: "the cache backend is being skipped after repeated failures",
			Suggestion: "every lookup goes to the source meanwhile: check the cache server"})
	}
	if in.old == nil {
		return out
	}
	hits := delta(in.old.series("cache_hits_total", "cache"), in.cur.series("cache_hits_total", "cache"))
	misses := delta(in.old.series("cache_misses_total", "cache"), in.cur.series("cache_misses_total", "cache"))
	loadErr := delta(in.old.series("cache_load_errors_total", "cache"), in.cur.series("cache_load_errors_total", "cache"))
	for _, c := range sortedMapKeys(hits) {
		n := hits[c] + misses[c]
		if n >= 50 && pct(hits[c], n) < 50 {
			out = append(out, Finding{Severity: "info", Area: "cache", Title: fmt.Sprintf("cache %s hits only %.0f%% of lookups", c, pct(hits[c], n)),
				Suggestion: "a longer TTL or a larger size, if the data allows; otherwise the cache costs more than it saves"})
		}
		if loadErr[c] > 0 {
			out = append(out, Finding{Severity: "warning", Area: "cache", Title: fmt.Sprintf("cache %s: %.0f loader failure(s)", c, loadErr[c])})
		}
	}
	return out
}

func ruleRuntime(in diagInput) []Finding {
	if in.old == nil {
		return nil
	}
	var out []Finding
	g0, _ := in.old.total("go_goroutines")
	g1, ok := in.cur.total("go_goroutines")
	if ok && g1-g0 >= 200 && g1 > 1.2*g0 {
		out = append(out, Finding{Severity: "warning", Area: "runtime", Title: fmt.Sprintf("goroutines grew from %.0f to %.0f in %s", g0, g1, in.window),
			Suggestion: "if it keeps growing under steady load, something leaks: go tool pprof <url>/_graft/pprof/goroutine"})
	}
	if gc := delta(in.old.series("go_gc_cycles_total"), in.cur.series("go_gc_cycles_total"))[""]; in.window > 0 && gc/in.window.Seconds() > 5 {
		out = append(out, Finding{Severity: "warning", Area: "runtime", Title: fmt.Sprintf("%.1f garbage collections per second", gc/in.window.Seconds()),
			Suggestion: "allocation pressure: go tool pprof <url>/_graft/pprof/allocs; GOMEMLIMIT if memory allows"})
	}
	return out
}

func ruleNoTraffic(in diagInput) []Finding {
	if in.old == nil {
		return []Finding{{Severity: "info", Area: "diagnose", Title: "one reading only (--window 0): rates and trends were not measured"}}
	}
	total, _, _ := httpRoutes(in)
	var n float64
	for _, v := range total {
		n += v
	}
	rpcs := delta(in.old.series("rpc_server_handled_total"), in.cur.series("rpc_server_handled_total"))[""]
	if n+rpcs < minEvents {
		return []Finding{{Severity: "info", Area: "diagnose", Title: fmt.Sprintf("little traffic in the window (%.0f requests): rates need load to mean anything", n+rpcs),
			Suggestion: "run it during real traffic, or with a longer --window"}}
	}
	return nil
}
