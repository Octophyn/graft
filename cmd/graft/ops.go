package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"time"
)

const opsUsage = `Operator commands, run by the application's own binary in tool mode (it
is built and wired, nothing is started), so they use its configuration,
database and broker. Each takes --profile p (the configuration to use, the
application's default otherwise) and --pkg dir (the main package, default .).
Commands that change data need --yes.

  graft tool <name> [args...]        a command your application registers (a
                                     component implementing graft.ToolRunner)
  graft jobs stats | dead [--limit N] | get <id> | retry <id>...|--all-dead --yes
             delete <id>... --yes | batches [--status s] | batch <id>
             cancel-batch <id> --yes | retry-batch <id> --yes
  graft outbox status | parked [--limit N] | replay <id>...|--all --yes | delete <id>... --yes
  graft messaging dlq list <topic> [--limit N] [--wait 5s]
  graft messaging dlq replay <topic> [--limit N] [--wait 5s] --yes
  graft cache invalidate <cache> <key>... [--instance n] --yes
  graft cache delete-key <store-key>... [--instance n] --yes
  graft tenants migrate <id>... --yes | tenants status <id>...
  graft db seed <file.sql>... --yes | db schema [--json] | db shell
  graft db query <sql> [--limit N] [--json] [--yes]   (anything but a read needs --yes)
  graft db check [--json]                             check the named queries against the database (CI)
  graft db gen --out <file.go> [--package p] [--check] Go types and declarations for the named queries
  graft console                      all of the above at an interactive prompt, in one process
  graft logs level [debug|info|warn|error] [--url http://localhost:8080] [--token t]
        (against a running application: its /_graft/loggers endpoint)`

// splitToolArgs takes the CLI's own flags (--profile, --pkg) out of args and
// returns the rest for the application.
func splitToolArgs(args []string) (pkg, profile string, rest []string, err error) {
	pkg = "."
	for i := 0; i < len(args); i++ {
		a := args[i]
		key, val, has := strings.Cut(strings.TrimPrefix(a, "--"), "=")
		if !strings.HasPrefix(a, "--") || (key != "profile" && key != "pkg") {
			rest = append(rest, a)
			continue
		}
		if !has {
			if i+1 >= len(args) {
				return "", "", nil, fmt.Errorf("--%s needs a value", key)
			}
			i++
			val = args[i]
		}
		if key == "pkg" {
			pkg = val
		} else {
			profile = val
		}
	}
	return pkg, profile, rest, nil
}

// runToolCommand runs "<name> <args>" in the application's tool mode.
func runToolCommand(name string, args []string) error {
	pkg, profile, rest, err := splitToolArgs(args)
	if err != nil {
		return err
	}
	env := []string{"GRAFT_TOOL=" + strings.Join(append([]string{name}, rest...), " ")}
	if profile != "" {
		env = append(env, "GRAFT_PROFILE="+profile)
	}
	if os.Getenv("GRAFT_LOG_LEVEL") == "" {
		env = append(env, "GRAFT_LOG_LEVEL=error") // a one-off command: startup warnings are noise here
	}
	if err := runApp(pkg, env...); err != nil {
		return exitError(1) // the application has printed why
	}
	return nil
}

// cmdTool is graft tool <name> [args]: an application-defined command.
func cmdTool(args []string) error {
	if len(args) == 0 || strings.HasPrefix(args[0], "--") {
		return fmt.Errorf("usage: graft tool <name> [args...] [--profile p] [--pkg dir]\n\n%s", opsUsage)
	}
	return runToolCommand(args[0], args[1:])
}

// cmdDB handles graft db: shell locally, the rest in tool mode.
func cmdDB(args []string) error {
	if len(args) == 0 || args[0] != "shell" {
		return runToolCommand("db", args)
	}
	pkg, profile, _, err := splitToolArgs(args[1:])
	if err != nil {
		return err
	}
	env := []string{"GRAFT_TOOL=db dsn"}
	if profile != "" {
		env = append(env, "GRAFT_PROFILE="+profile)
	}
	cmd := exec.Command("go", "run", pkg)
	cmd.Env = append(os.Environ(), env...)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("reading the database settings: %w", err)
	}
	lines := strings.SplitN(strings.TrimSpace(out.String()), "\n", 2)
	if len(lines) != 2 {
		return fmt.Errorf("the application did not report its database settings")
	}
	client, cargs, cenv, err := shellCommand(lines[0], lines[1])
	if err != nil {
		return err
	}
	if _, err := exec.LookPath(client); err != nil {
		return fmt.Errorf("graft db shell needs %s on PATH", client)
	}
	sh := exec.Command(client, cargs...)
	sh.Env = append(os.Environ(), cenv...)
	sh.Stdin, sh.Stdout, sh.Stderr = os.Stdin, os.Stdout, os.Stderr
	return sh.Run()
}

// shellCommand maps a database/sql driver and DSN to the database's own
// client. Passwords travel in the environment, never on the command line
// (which other users can read in the process list).
func shellCommand(driver, dsn string) (client string, args, env []string, err error) {
	switch driver {
	case "pgx", "postgres", "pgx/v5":
		return "psql", []string{dsn}, nil, nil
	case "sqlite", "sqlite3":
		path := strings.TrimPrefix(dsn, "file:")
		if i := strings.IndexByte(path, '?'); i >= 0 {
			path = path[:i]
		}
		return "sqlite3", []string{path}, nil, nil
	case "mysql":
		// user:password@tcp(host:port)/dbname?params
		creds, rest, ok := strings.Cut(dsn, "@")
		if !ok {
			return "", nil, nil, fmt.Errorf("cannot read the MySQL DSN")
		}
		user, pass, _ := strings.Cut(creds, ":")
		addr, path, _ := strings.Cut(rest, "/")
		dbname, _, _ := strings.Cut(path, "?")
		host, port := "127.0.0.1", "3306"
		if strings.HasPrefix(addr, "tcp(") {
			h, p, _ := strings.Cut(strings.TrimSuffix(strings.TrimPrefix(addr, "tcp("), ")"), ":")
			if h != "" {
				host = h
			}
			if p != "" {
				port = p
			}
		}
		args = []string{"-h", host, "-P", port, "-u", user}
		if dbname != "" {
			args = append(args, dbname)
		}
		if pass != "" {
			env = []string{"MYSQL_PWD=" + pass}
		}
		return "mysql", args, env, nil
	}
	return "", nil, nil, fmt.Errorf("graft db shell does not know a client for driver %q", driver)
}

// cmdLogs is graft logs level: read or change a running application's log level.
func cmdLogs(args []string) error {
	if len(args) == 0 || args[0] != "level" {
		return fmt.Errorf("usage: graft logs level [debug|info|warn|error] [--url u] [--token t]")
	}
	pos, flags, err := parseArgs(args[1:], "url", "token")
	if err != nil {
		return err
	}
	base := flags["url"]
	if base == "" {
		base = "http://localhost:8080"
	}
	token := flags["token"]
	if token == "" {
		token = os.Getenv("GRAFT_ACTUATOR_TOKEN")
	}
	method, body := http.MethodGet, io.Reader(nil)
	if len(pos) > 0 {
		b, _ := json.Marshal(map[string]string{"level": pos[0]})
		method, body = http.MethodPut, bytes.NewReader(b)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	u, err := url.JoinPath(base, "/_graft/loggers")
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	out, _ := io.ReadAll(io.LimitReader(res.Body, 1<<16))
	fmt.Println(strings.TrimSpace(string(out)))
	if res.StatusCode >= 300 {
		return fmt.Errorf("%s %s: %d (management endpoints need GRAFT_ACTUATOR_TOKEN or --token outside dev)", method, u, res.StatusCode)
	}
	return nil
}
