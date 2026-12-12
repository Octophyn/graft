# Benchmarks

How Graft performs against `net/http`, chi, Gin, Echo and Fiber, in process and over the network, with the method and every limit stated. Every number can be reproduced with the suite in the repository.

Measured 2026-12-05 with the suite in [`bench/`](../../bench). Every number here
can be reproduced with the commands at the end. The design behind the numbers
is in [Architecture](../concepts/architecture.md).

## In short

- **Graft is the fastest `net/http` framework in the comparison.**
  - In process, a typed endpoint takes **2.2–2.8× less time than hand-written
    `net/http`**, and 2.2–3.5× less than chi, Gin and Echo.
  - It makes the **fewest allocations** in every scenario except one: a JSON
    request body, where hand-written code and chi make fewer.
- **Over real sockets the network dominates.** The `net/http` frameworks land
  within about 10% of each other, and Graft is first among them in the
  requests without a body. **Fiber is 20–30% faster than all of them**: it runs
  on fasthttp, a different HTTP stack, not `net/http`.
- **Graft does more per request** than the others: one response envelope,
  error codes, validation of every parameter. The other frameworks were made
  to do the same work for the comparison, and a test checks they all give the
  same answers.

## The machine, and how to read the numbers

Intel Core i7-8665U (4 cores, 8 threads), 31 GB RAM, Linux 7.3, Go 1.27.3.
**The laptop was on battery in power-saving mode (CPU at 1.1–1.6 GHz) with a
browser running.** That makes every absolute time slower than on a desk
machine, so:

- **Allocations and bytes per request** do not depend on the CPU: those
  comparisons are exact.
- **Speed is compared as ratios.** Frameworks were measured side by side,
  taking turns in each of 6 rounds, so background load hit all of them alike.
  The spread between a framework's fastest and slowest round was mostly under
  10%.
- **Absolute times** are what this machine did under these conditions. An
  earlier run on the same laptop, unthrottled, measured Graft's hello at
  445 ns and hand-written `net/http` at 1,407 ns: twice as fast in absolute
  terms, with the same ratio.

## What is compared

Six `net/http` handlers serve the same four endpoints; Fiber (fasthttp) is in
the over-the-network runs only:

| Scenario | Request | Work |
|---|---|---|
| hello | `GET /hello` | a small JSON envelope |
| param | `GET /p/7` | a path parameter, checked (`id ≥ 1`) |
| typed | `GET /users/7?limit=10` + header | path, query and header parameters, validated |
| order | `POST /users/7/orders` with a JSON body | body decoded and validated (lengths, e-mail, ranges, list size) |

- **The same answers:** `TestFrameworksAgree` sends every scenario to every
  framework and requires the same JSON. Nine invalid requests (a bad id, a
  limit too big, a malformed body, ...) must be refused by all of them.
- **Each framework is used idiomatically:**
  - plain `net/http` and chi parse and validate by hand;
  - Gin, Echo and Fiber use their binding and `go-playground/validator`;
  - Graft uses typed endpoints with `graft generate`.
- **`graft`** has no middleware, like the others. **`graft+defaults`** adds the
  production set: request id, tracing hook, panic recovery, security headers
  and body limit. None of the others carry middleware in this comparison.

## In process (no network)

Median of 6 rounds, one CPU (`-cpu 1`). A ratio of 2.0× means half the time.

| Scenario | Framework | ns/op | B/op | allocs | Graft is |
|---|---|---|---|---|---|
| hello | **graft** | **923** | **48** | **3** | |
| | net/http (hand-written) | 2,570 | 240 | 5 | 2.8× faster |
| | gin | 2,682 | 352 | 6 | 2.9× faster |
| | echo | 2,758 | 288 | 6 | 3.0× faster |
| | chi | 3,252 | 608 | 7 | 3.5× faster |
| | graft+defaults | 2,344 | 432 | 7 | |
| param | **graft** | **1,423** | **168** | **5** | |
| | gin | 3,122 | 464 | 7 | 2.2× faster |
| | net/http | 3,206 | 368 | 7 | 2.3× faster |
| | echo | 3,312 | 400 | 7 | 2.3× faster |
| | chi | 4,508 | 1,056 | 10 | 3.2× faster |
| | graft+defaults | 2,838 | 552 | 9 | |
| typed | **graft** | **1,753** | **224** | **6** | |
| | net/http | 4,283 | 784 | 10 | 2.4× faster |
| | gin | 4,312 | 896 | 10 | 2.5× faster |
| | echo | 4,319 | 768 | 9 | 2.5× faster |
| | chi | 5,366 | 1,472 | 13 | 3.1× faster |
| | graft+defaults | 3,227 | 608 | 10 | |
| order | net/http | **6,708** | 1,056 | **12** | |
| | **graft** | 7,244 | **992** | 18 | 8% slower than hand-written |
| | chi | 7,536 | 1,744 | 15 | 1.04× faster |
| | gin | 11,716 | 1,329 | 24 | 1.6× faster |
| | echo | 13,290 | 1,248 | 25 | 1.8× faster |
| | graft+defaults | 9,168 | 1,472 | 24 | |

**Why:**
- **Speed:** `graft generate` writes the request binders, the validators and
  the JSON response encoder for each endpoint as plain Go, so nothing is
  reflected at run time. The hand-written handlers use `encoding/json` for
  the response, and Gin, Echo and Fiber use reflection-based binding and
  validation.
- **The order scenario:** its cost is decoding the JSON body, which every
  framework does with `encoding/json`. The hand-written version decodes into
  a struct with no further bookkeeping, so it makes fewer allocations.
- **`graft+defaults`, with five production middlewares, is still faster than
  Gin and Echo without any.**

## Over the network

Real loopback sockets, 64 concurrent connections, a closed-loop client, 3
seconds per cell, median of 3 rounds (`GOMAXPROCS=8`). The client runs on the
same machine and cores as the server, so the comparison between frameworks is
what counts. Errors: 0 everywhere.

| Framework | hello req/s | p99 | typed req/s | p99 | order req/s | p99 |
|---|---|---|---|---|---|---|
| fiber (fasthttp) | 51,958 | 5.5 ms | 46,216 | 6.2 ms | 39,268 | 6.8 ms |
| **graft** | **42,640** | **6.2 ms** | **37,551** | 7.2 ms | 30,819 | 9.3 ms |
| echo | 41,277 | 6.5 ms | 36,464 | 7.2 ms | 29,067 | 9.0 ms |
| net/http | 40,276 | 6.7 ms | 37,243 | 7.0 ms | 30,282 | 9.4 ms |
| gin | 39,110 | 6.9 ms | 35,652 | 7.7 ms | 31,408 | 7.9 ms |
| graft+defaults | 38,843 | 6.9 ms | 34,562 | 7.9 ms | 29,344 | 9.1 ms |
| chi | 36,642 | 7.7 ms | 35,956 | 7.2 ms | 32,161 | 8.1 ms |

**Reading it:**
- **The network dominates.** Once the kernel's network stack and the HTTP
  parsing are in the loop, the framework is a small share of a request. The
  `net/http` frameworks are within about 10% of each other, and run-to-run
  noise is about 5%.
- **Fiber's lead is the HTTP stack.** fasthttp reuses request objects and
  skips parts of the HTTP semantics `net/http` implements. That is a different
  trade-off, not a framework difference.
- **Graft keeps the full `net/http` compatibility:** HTTP/2, `context`
  cancellation, every standard middleware and library.

## Inside Graft

| What | Result | Where |
|---|---|---|
| Generated response encoders vs `encoding/json` | about a third off a whole request (hello 676 → 445 ns, typed 1,189 → 785 ns), same bytes | `web/internal/codegentest` |
| Generated binders vs reflection | about 40% off a typed request (2,043 → 1,189 ns; `GRAFT_NO_CODEGEN=1` to compare) | `make generate-check` |
| An unsampled tracing span | 11 ns, 0 allocations, with attributes | `bench/budget_test.go` |
| Ten pass-through middlewares | 133 ns, against 126 ns for the same ten around a plain `net/http` handler | `bench/timing_test.go` |
| Startup, 50 providers wired | about 0.25 ms | `bench/startup_test.go` |
| A minimal service (web, actuator, one endpoint) | ready in 16 ms, 13 MB idle memory | `bench/minimal` |
| The `full` project template (SQLite, migrations, gRPC, jobs, messaging, outbox) | ready in 119 ms, 25 MB idle memory | `graft new --template full` |
| Allocation budgets | enforced on every CI run | `make test` |
| Timing budgets (hello, middleware) | checked weekly as ratios, so a slower runner does not fail them | `make perf-check` |

## Under load, for longer

A 110-minute soak against Postgres 17 (16 workers, about 270 requests per
second, with SSE streams and WebSocket sessions alongside) served 1.77 million
requests, 288,000 SSE streams and 353,000 WebSocket sessions, with flat memory
and goroutine counts. A 24-hour run is still to do.

## What these numbers do not say

- They are from one laptop, on battery. A server CPU is faster in absolute
  terms; the ratios are what carry over.
- Real applications spend most of a request in the database or other
  services, which this comparison deliberately leaves out to isolate the
  framework.
- In-process numbers exclude the network; over-the-network numbers include
  a load generator competing for the same CPU.

## Reproduce

```bash
cd bench
go test -run TestFrameworksAgree -v .                       # same answers everywhere first
go test -run '^$' -bench BenchmarkMicro -benchmem -cpu 1 -count 6 .
GRAFT_E2E=1 E2E_SECONDS=3 E2E_ROUNDS=3 go test -run TestEndToEnd -v -timeout 40m .
go test -run 'TestBudget|TestStartup' -v .                  # allocation budgets, startup
make perf-check                                              # (repository root) timing budgets as ratios
```

For publication-grade absolute numbers, use a machine on mains power in its
performance profile with nothing else running, and compare runs with
`benchstat`.
