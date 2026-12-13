# Graft development tasks. Every module is checked the same way CI does.

MODULES := $(shell go list -m -f '{{.Dir}}')
V1      := . web db actuator security test   # modules that carry the v1 API promise (see DevDocs/reference/stability.md)
GRAFT   := bin/graft

.PHONY: all ci ci-slow tidy-check test template-check perf-check integration integration-versions autobahn vet fmt generate-check api-check api-update unpromised upgrade-check docs-lint docs-check docs-update bin fuzz vuln

all: ci

# What CI runs.
ci: fmt vet tidy-check test generate-check api-check upgrade-check docs-lint docs-check template-check

bin:
	@mkdir -p bin && go build -o $(GRAFT) ./cmd/graft

# The unpublished modules (bench, e2e, integration) reach every Graft module
# through a replace to its directory, so they test the code in the tree, never a
# released version; and their go.mod must be tidy on their own (GOWORK=off),
# as Dependabot reads them. A release raises the Graft modules' versions:
# rerun `GOWORK=off go mod tidy` in each of them when this fails.
INTERNAL := bench e2e integration
tidy-check:
	@for d in $(INTERNAL); do \
	  missing=$$(cd $$d && GOWORK=off go list -m -f '{{if and (not .Main) (not .Replace)}}{{.Path}}{{end}}' all | grep '^github.com/Octophyn/graft' || true); \
	  if [ -n "$$missing" ]; then echo "$$d: these Graft modules need a replace => ../<dir> in $$d/go.mod:"; echo "$$missing"; exit 1; fi; \
	  (cd $$d && GOWORK=off go mod tidy -diff >/dev/null) || { echo "$$d/go.mod is not tidy on its own: run (cd $$d && GOWORK=off go mod tidy)"; exit 1; }; \
	done

fmt:
	@test -z "$$(gofmt -l .)" || (gofmt -l . && echo "gofmt: the files above need formatting" && exit 1)

vet:
	@for d in $(MODULES); do (cd $$d && go vet ./...) || exit 1; done

test:
	@for d in $(MODULES); do echo "== $$d"; (cd $$d && go test -race -count=1 ./...) || exit 1; done
	@echo "== bench (allocation budgets, no race detector)"; cd bench && go test -count=1 -run 'TestBudget|TestStartup' .

# The tests as GitHub runs them: two CPUs (its runners have two) and the
# race detector. Timing bugs (a leak, a race) that a fast machine hides show
# here; run it before pushing a change to shutdown or concurrency code.
ci-slow:
	@command -v taskset >/dev/null || { echo "ci-slow needs taskset (util-linux)"; exit 1; }
	taskset -c 0,1 $(MAKE) test

# Real services (Postgres, MySQL, Redis, Kafka, NATS) under podman, then the integration module.
# Not part of `make ci`: it needs podman and a few GB of images. A missing service fails, not skips.
integration:
	scripts/services.sh up
	@eval "$$(scripts/services.sh env)"; cd integration && GRAFT_IT_REQUIRED=1 go test -race -count=1 -timeout 15m ./...
	@eval "$$(scripts/services.sh env)"; cd outbox && GRAFT_OUTBOX_MYSQL_DSN="$$GRAFT_IT_MYSQL_DSN" go test -race -count=1 .
	@eval "$$(scripts/services.sh env)"; cd messaging/rabbitmq && GRAFT_IT_REQUIRED=1 go test -race -count=1 .
	@eval "$$(scripts/services.sh env)"; cd messaging/sqs && GRAFT_IT_REQUIRED=1 go test -race -count=1 .

# Every graft new template, rendered against this checkout, builds, vets and
# passes its tests.
template-check:
	cd cmd/graft && GRAFT_TEMPLATE_TEST=1 go test -count=1 -run TestTemplatesBuildAndPass .

# The timing budgets (hello within 3% of net/http, middleware no dearer than on
# net/http), as ratios measured in one process; not in make ci (timings are noisy).
perf-check:
	cd bench && GRAFT_BENCH_TIMING=1 go test -count=1 -run TestBudgetTimingRatios -v .

# The database-facing integration tests on other Postgres and MySQL versions
# (15 with 8.0, 16 with 9, 18 with 8.4), each pair in containers of its own.
integration-versions:
	scripts/db-versions.sh

# The Autobahn WebSocket conformance suite against web/ws, server and client
# side (podman and the crossbario/autobahn-testsuite image; not part of make ci).
autobahn:
	cd web/ws && GRAFT_AUTOBAHN=1 go test -count=1 -timeout 30m -run Autobahn -v .

# Generated files are current, and reflection and generated code agree.
generate-check: bin
	$(GRAFT) generate --check web/internal/codegentest e2e
	GRAFT_NO_CODEGEN=1 go test -count=1 ./e2e

# The exported API of the v1 modules still matches the frozen baselines, and the
# inventory of what is exported but not promised (Experimental/Internal) is current.
api-check: bin
	@for m in $(V1); do n=$$([ "$$m" = . ] && echo core || echo $$m); echo "== api $$n"; $(GRAFT) api check $$m --baseline api/$$n.txt || exit 1; done
	@echo "== unpromised"; $(GRAFT) api unpromised $(V1) --check cmd/graft/unpromised.txt

# The sample apps use no renamed or removed API (what graft upgrade would flag).
upgrade-check: bin
	$(GRAFT) upgrade e2e bench --fail-on error

# Record the current API as the baseline: only for a reviewed, intentional change.
api-update: bin
	@for m in $(V1); do n=$$([ "$$m" = . ] && echo core || echo $$m); $(GRAFT) api snapshot $$m --out api/$$n.txt; done
	@$(GRAFT) api unpromised $(V1) --out cmd/graft/unpromised.txt
	@echo "baselines updated: review the diff of api/ and cmd/graft/unpromised.txt before committing"

# List what the v1 modules export without promising it (Experimental/Internal), with the reason.
unpromised: bin
	@$(GRAFT) api unpromised $(V1)

# Every exported declaration of the v1 modules has a doc comment.
docs-lint: bin
	@for m in $(V1); do echo "== docs $$m"; $(GRAFT) api lint $$m || exit 1; done

# The documentation in DevDocs/ against the code: links and anchors resolve,
# every Graft identifier and configuration key a page names exists, every
# module and CLI command is documented, and the generated reference pages
# (configuration keys, error codes) are current. Also part of make test.
docs-check:
	go test -count=1 ./internal/doccheck

# Rewrite the generated reference pages from the source; review the diff.
docs-update:
	go test -count=1 -run TestGeneratedReference ./internal/doccheck -args -update

# Coarse fuzzing of the parsers that face untrusted input (FUZZTIME=2m for a longer run).
FUZZTIME ?= 20s
fuzz:
	cd web && go test -run='^$$' -fuzz=FuzzBindingNeverAnswersWithAServerError -fuzztime=$(FUZZTIME) .
	cd web && go test -run='^$$' -fuzz=FuzzNextQuery -fuzztime=$(FUZZTIME) .
	cd web && go test -run='^$$' -fuzz=FuzzFormBinding -fuzztime=$(FUZZTIME) .
	cd web && go test -run='^$$' -fuzz=FuzzMultipartStream -fuzztime=$(FUZZTIME) .
	cd web && go test -run='^$$' -fuzz=FuzzCursorDecode -fuzztime=$(FUZZTIME) .
	cd web && go test -run='^$$' -fuzz=FuzzSortKeys -fuzztime=$(FUZZTIME) .
	cd web/ws && go test -run='^$$' -fuzz=FuzzReadMessage -fuzztime=$(FUZZTIME) .
	cd web/msgpack && go test -run='^$$' -fuzz=FuzzToJSON -fuzztime=$(FUZZTIME) .
	cd security && go test -run='^$$' -fuzz=FuzzJWTVerify -fuzztime=$(FUZZTIME) .
	cd config && go test -run='^$$' -fuzz=FuzzBind -fuzztime=$(FUZZTIME) .
	cd messaging/avro && go test -run='^$$' -fuzz=FuzzDecode -fuzztime=$(FUZZTIME) .
	cd db && go test -run='^$$' -fuzz=FuzzParseQueryFile -fuzztime=$(FUZZTIME) .
	cd cmd/graft && go test -run='^$$' -fuzz=FuzzParseMetrics -fuzztime=$(FUZZTIME) .

# Known vulnerabilities in dependencies and the standard library (needs network).
vuln:
	@command -v govulncheck >/dev/null || go install golang.org/x/vuln/cmd/govulncheck@latest
	@# Every module is scanned (a failure does not hide the rest). bench is informational: it
	@# only pulls in competing frameworks for comparison and is never published.
	@fail=0; for d in $(MODULES); do echo "== $$d"; if ! (cd $$d && govulncheck ./...); then \
	  case $$d in */bench) echo "(bench is not published: informational)";; *) fail=1;; esac; fi; done; exit $$fail
