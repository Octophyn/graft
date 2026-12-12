// Command graft is the Graft developer CLI.
//
//	graft new <name> [--template t] scaffold a service (rest, grpc, worker, full; graft new --list)
//	graft docs diff old new        compare two descriptors; fail CI on breaking changes
//	graft docs account <username>  print a username:hash entry for server.docs.secure.accounts
//	graft doctor [pkg] [--profile prod]  static report: wiring, config provenance, API and production-readiness checks
//	graft generate [dir...]        generate binders, validators, docs and typed constructors; check wiring
//	graft dev [pkg]                run the app, rebuilding and restarting on change, with the dev UI
//	graft run|build|check|test|fmt|vet|lint|vuln  run, release build and the CI quality gate
//	graft config|routes|health|version             configuration, endpoints, probes, versions
//	graft console|call|services|bench              interactive operator console, HTTP calls, dev containers, benchmark baselines
//	graft security check|secret|password|sbom|licenses  security gate, secrets, password hashes, supply chain
//	graft api snapshot|check|diff  record the exported API, and check that a change keeps it compatible
//	graft migrate ...              create, lint, run and check database migrations
//	graft upgrade [dir...]         find (and with --fix, rewrite) what an upgrade of Graft breaks in your app
package main

import (
	"fmt"
	"os"
)

const usage = `graft - Graft developer CLI

Usage:
  graft new <name> [--template rest|grpc|worker|full] [--module path] [--replace path]
        Create a new service from a template (default rest; graft new --list
        describes them). --replace points the generated go.mod at a local
        checkout of Graft.
  graft run [pkg] [--profile p] [-- app args]
        Run the application once (graft dev watches and restarts instead).
  graft build [pkg] [--out file] [--os goos] [--arch goarch] [--skip-check] [--offline] [--image] [--tag t] [--push]
        graft check, then a reproducible static release binary (bin/<name>);
        --image builds the Dockerfile with podman or docker, --push pushes it.
  graft check [pkg] [--profile prod] [--skip step,...] [--offline] [--fail-fast]
        The CI quality gate: fmt, vet, lint, generate, test, vuln, doctor, upgrade.
  graft test [packages] [--no-race] [--cover] [--min-coverage N]
  graft fmt [--check] | graft vet [packages] | graft lint | graft vuln [packages]
        The gate's steps one at a time. lint: queries built from values, and
        context.Background() where a ctx is in scope.
  graft config validate|show|explain [key] [pkg] [--profile p] [--prefix s] [--json]
        The configuration as a profile binds it, with the source of every value.
  graft routes [pkg] [--profile dev] [--json]
        Every HTTP endpoint with who may call it and the errors it declares.
  graft health [--url u] [--path /readyz] [--timeout 3s]
        Probe a running application; exits non-zero unless it answers 2xx.
  graft arch check [--json] [--update-baseline] | arch graph [--format mermaid|dot] | arch init
        Architecture rules from graft.arch.yaml: features kept apart, layers
        importing downwards, denied and allowed imports.
  graft diagnose [--url u] [--token t] [--window 30s] [--slow 250ms] [--json] [--fail-on critical|warning]
        Analyse a running instance: errors, latency, saturation, slow queries,
        backlogs, open circuits, with a suggestion for each finding.
  graft version
        The CLI's version and the Graft modules the current project uses.

  graft tool <name> | jobs | outbox | messaging dlq | cache | tenants | db | logs level
        Operator commands, run by the application itself in tool mode (its
        configuration, database and broker): inspect and repair jobs, parked
        outbox messages and dead letters; invalidate shared cache entries;
        migrate tenant databases; seed, describe or open the database; change
        a running app's log level. graft ops lists every form.
  graft console [--profile p] [--pkg dir]
        An interactive prompt in one wired application: each line is an
        operator command (db query SELECT ..., jobs stats, migrate status).
  graft call <METHOD> <path> [--url u] [--data json|@file|-] [-H "K: v"] [--token t]
        Send one HTTP request to a running application (gRPC: use grpcurl).
  graft services up [service...] | down [service...] | status
        Development dependencies in containers: postgres, mysql, redis, nats,
        kafka, jaeger (with no names, what go.mod uses).
  graft bench save|compare [packages] [--name base] [--threshold 10]
        Save a benchmark baseline, then compare a later run against it.

  graft security check [pkg] [--profile prod] [--offline]
        Security findings in the configuration and endpoints, secrets written
        into configuration files, and govulncheck.
  graft secret new [--bytes 32] [--format base64url|base64|hex]
        A random secret for signing keys, session secrets and tokens.
  graft password hash | graft password verify <hash>
        A PBKDF2 password hash (security.DefaultHasher's format), from stdin.
  graft sbom [binary] [--out file]
        A CycloneDX SBOM of the modules linked into the binary.
  graft licenses [check] [--deny list] [--json]
        The license of every linked module; check fails on denied or unknown ones.
  graft completion bash|zsh|fish
        Shell completion for graft.

  graft docs build [pkg] [--out docs] [--profile dev]
        Write the API docs as files: graft.api.json, a self-contained
        index.html, openapi.json and, with topics, asyncapi.json.
  graft export openapi [pkg] [--out openapi.json] [--version 3.0|3.1] [--check]
  graft export asyncapi [pkg] [--out asyncapi.json] [--check]
        Write the OpenAPI document the docs serve, or the AsyncAPI 3.0
        document of the topics; --check fails CI when the committed file is
        stale.
  graft docs account <username>
        Print a "username:hash" entry for server.docs.secure.accounts. The
        password is read from standard input.
  graft docs diff <old.json> <new.json> [--fail-on breaking|warning|none] [--format text|json]
        Compare two API descriptors. Exits 1 when changes at or above --fail-on
        exist (default: breaking).
  graft mock [pkg] [--descriptor graft.api.json] [--addr 127.0.0.1:8081] [--latency 50ms-300ms] [--fault-rate 0.1] [--cors]
        Serve the API from its description, with example responses and declared
        errors (X-Mock-Error: CODE), for front-end work before the backend.
  graft graph [pkg] [--format text|dot|mermaid|json] [--focus Type] [--out file]
        The dependency graph of the app's components, as wired at startup;
        dot for Graphviz, mermaid for Markdown.
  graft doctor [pkg] [--profile prod] [--fail-on warning|error|none]
        Build the app without starting it and report its wiring, configuration
        (with the source of every value) and API health checks.

  graft dev [pkg] [--env K=V] [--watch dir] [--no-generate] [--poll d] [--debounce d] [--grace d] [-- app args]
        Run the app and restart it when its source changes. It watches the
        module (every module of a go.work workspace, and local replace targets),
        runs graft generate when the project uses it, rebuilds with go build and
        swaps the running process only if the build succeeds: a compile error is
        printed and the previous version keeps serving. The app runs with
        GRAFT_DEV=1: readable logs, and the dev UI at /_graft/ (requests, SQL
        queries with timings, outbound calls, routes, beans, config provenance).
        Press Enter or r to restart by hand, q to quit.

  graft api snapshot [dir] [--out file]
  graft api check [dir] --baseline file
  graft api diff old.txt new.txt
        The exported API of a module, and a check that a change keeps it
        compatible. Removing or changing an exported declaration is breaking;
        adding one is compatible, except a method added to an interface (it breaks
        every implementer). Commit a snapshot as the baseline and run check in CI.

  graft api unpromised [dir ...] [--out file | --check file]
        What the modules export without promising it: declarations whose doc
        comment has an "Experimental:" or "Internal:" paragraph, one per line
        with the reason. graft upgrade warns about the ones an application uses.

  graft generate [dir ...] [--check] [--no-wire-check]
        Write graft_gen.go in every package that uses the web or graft modules:
        request binders and validators (no reflection), API docs taken from your
        Go doc comments, and typed constructor adapters so named constructors are
        called directly instead of through reflection. It also checks the wiring
        visible in your source (a type your app defines that nothing provides, a
        dependency cycle) and fails with file:line errors. --check fails if a
        file is missing or stale (CI). Run it on the whole app: the wiring check
        needs to see every package, or pass --no-wire-check.

  graft migrate new|lint|up|down|status|check|resolve|accept-schema
        Database migrations: scaffold and lint the files, and run them (or check the
        database against them) through the application. See "graft migrate help".

  graft upgrade [dir ...] [--fix] [--format text|json|github] [--fail-on error|warning|none]
        Check an application written against an earlier Graft: uses of renamed,
        removed or reshaped API, of API that is exported but not promised
        (Internal/Experimental), pre-1.0 modules in use, the Graft versions in
        go.mod, and generated files that are out of date. It reads source and
        does not build. --fix applies the safe rewrites (renames and reshaped
        calls) and regenerates generated files; everything else is reported with
        what to do instead.
        Exits 1 on errors (--fail-on warning to include warnings). Safe to rerun.

[pkg] is a Go package path to run (default ".").
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	args := os.Args[2:]
	var err error
	switch os.Args[1] {
	case "new":
		err = cmdNew(args)
	case "docs":
		err = cmdDocs(args)
	case "doctor":
		err = cmdDoctor(args)
	case "generate":
		err = cmdGenerate(args)
	case "dev":
		err = cmdDev(args)
	case "api":
		err = cmdAPI(args)
	case "upgrade":
		err = cmdUpgrade(args)
	case "migrate":
		err = cmdMigrate(args)
	case "run":
		err = cmdRun(args)
	case "build":
		err = cmdBuild(args)
	case "check":
		err = cmdCheck(args)
	case "test":
		err = cmdTest(args)
	case "fmt":
		err = cmdFmt(args)
	case "vet":
		err = cmdVet(args)
	case "lint":
		err = cmdLint(args)
	case "vuln":
		err = cmdVuln(args)
	case "config":
		err = cmdConfig(args)
	case "routes":
		err = cmdRoutes(args)
	case "health":
		err = cmdHealth(args)
	case "version", "--version":
		err = cmdVersion(args)
	case "tool":
		err = cmdTool(args)
	case "jobs", "outbox", "messaging", "cache", "tenants":
		err = runToolCommand(os.Args[1], args)
	case "db":
		err = cmdDB(args)
	case "logs":
		err = cmdLogs(args)
	case "diagnose":
		err = cmdDiagnose(args)
	case "arch":
		err = cmdArch(args)
	case "console":
		err = runToolCommand("console", args)
	case "ops":
		fmt.Println(opsUsage)
	case "call":
		err = cmdCall(args)
	case "export":
		err = cmdExport(args)
	case "graph":
		err = cmdGraph(args)
	case "mock":
		err = cmdMock(args)
	case "secret":
		err = cmdSecret(args)
	case "password":
		err = cmdPassword(args)
	case "security":
		err = cmdSecurity(args)
	case "services":
		err = cmdServices(args)
	case "sbom":
		err = cmdSBOM(args)
	case "licenses":
		err = cmdLicenses(args)
	case "bench":
		err = cmdBench(args)
	case "completion":
		err = cmdCompletion(args)
	case "help", "-h", "--help":
		fmt.Print(usage)
	default:
		fmt.Fprintf(os.Stderr, "graft: unknown command %q\n\n%s", os.Args[1], usage)
		os.Exit(2)
	}
	if err != nil {
		if e, ok := err.(exitError); ok {
			os.Exit(int(e))
		}
		fmt.Fprintln(os.Stderr, "graft:", err)
		os.Exit(1)
	}
}

// exitError asks main to exit with a code without printing anything more
// (the command already printed its report).
type exitError int

func (e exitError) Error() string { return fmt.Sprintf("exit status %d", int(e)) }
