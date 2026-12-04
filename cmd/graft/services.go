package main

import (
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strings"
)

// devService is a container graft services runs for local development.
type devService struct {
	image string
	ports []string // host:container, bound to 127.0.0.1
	env   []string
	args  []string
	hint  string // how the application reaches it
}

// devServices are throwaway development dependencies: fixed, well-known
// ports on the loopback interface, password "graft", no volumes (down
// deletes the data). They are not a production setup.
var devServices = map[string]devService{
	"postgres": {image: "docker.io/library/postgres:17-alpine", ports: []string{"5432:5432"},
		env:  []string{"POSTGRES_USER=graft", "POSTGRES_PASSWORD=graft", "POSTGRES_DB=graft"},
		hint: "database.driver: pgx, database.dsn: postgres://graft:graft@127.0.0.1:5432/graft?sslmode=disable"},
	"mysql": {image: "docker.io/library/mysql:8.4", ports: []string{"3306:3306"},
		env:  []string{"MYSQL_ROOT_PASSWORD=graft", "MYSQL_DATABASE=graft"},
		hint: "database.driver: mysql, database.dsn: root:graft@tcp(127.0.0.1:3306)/graft?parseTime=true"},
	"redis": {image: "docker.io/library/redis:7-alpine", ports: []string{"6379:6379"},
		hint: "cache.driver: redis, cache.redis.addrs: [127.0.0.1:6379]"},
	"nats": {image: "docker.io/library/nats:2.10-alpine", ports: []string{"4222:4222"}, args: []string{"-js"},
		hint: "messaging.nats.url: nats://127.0.0.1:4222"},
	"kafka": {image: "docker.io/apache/kafka:3.9.0", ports: []string{"9092:9092"},
		hint: "messaging.kafka.brokers: [127.0.0.1:9092]"},
	"jaeger": {image: "docker.io/jaegertracing/jaeger:2.1.0", ports: []string{"4317:4317", "4318:4318", "16686:16686"},
		hint: "telemetry.exporter: otlp, telemetry.endpoint: http://127.0.0.1:4318, telemetry.insecure: true (traces at http://127.0.0.1:16686)"},
}

// serviceDeps maps a go.mod requirement to the service it needs.
var serviceDeps = []struct{ dep, service string }{
	{"github.com/jackc/pgx", "postgres"},
	{"github.com/lib/pq", "postgres"},
	{"github.com/go-sql-driver/mysql", "mysql"},
	{"github.com/redis/go-redis", "redis"},
	{"github.com/Octophyn/graft/messaging/nats", "nats"},
	{"github.com/Octophyn/graft/messaging/kafka", "kafka"},
	{"github.com/Octophyn/graft/otel", "jaeger"},
}

const servicesUsage = `graft services up [service...] | down [service...] | status
  Run the development dependencies in containers (podman, else docker), named
  graft-dev-<service>, on 127.0.0.1 with their usual ports and the password
  "graft". Services: postgres, mysql, redis, nats, kafka, jaeger. With no
  names, up starts what go.mod uses (pgx: postgres, go-redis: redis, ...).
  down removes the containers and their data. For development only.`

func cmdServices(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: %s", servicesUsage)
	}
	engine := ""
	for _, e := range []string{"podman", "docker"} {
		if _, err := exec.LookPath(e); err == nil {
			engine = e
			break
		}
	}
	if engine == "" {
		return fmt.Errorf("graft services needs podman or docker on PATH")
	}
	names := args[1:]
	for _, n := range names {
		if _, ok := devServices[n]; !ok {
			return fmt.Errorf("unknown service %q\n%s", n, servicesUsage)
		}
	}
	switch args[0] {
	case "up":
		if len(names) == 0 {
			names = servicesFromGoMod("go.mod")
			if len(names) == 0 {
				return fmt.Errorf("nothing in go.mod needs a service; name them: graft services up postgres redis")
			}
		}
		for _, n := range names {
			if err := serviceUp(engine, n); err != nil {
				return err
			}
		}
		return nil
	case "down":
		if len(names) == 0 {
			for n := range devServices {
				names = append(names, n)
			}
			sort.Strings(names)
		}
		for _, n := range names {
			c := exec.Command(engine, "rm", "-f", "graft-dev-"+n)
			if out, err := c.CombinedOutput(); err == nil && strings.TrimSpace(string(out)) != "" {
				fmt.Printf("removed graft-dev-%s\n", n)
			}
		}
		return nil
	case "status":
		c := exec.Command(engine, "ps", "-a", "--filter", "label=graft.dev=1", "--format", "{{.Names}}\t{{.Status}}\t{{.Ports}}")
		c.Stdout, c.Stderr = os.Stdout, os.Stderr
		return c.Run()
	}
	return fmt.Errorf("usage: %s", servicesUsage)
}

func serviceUp(engine, name string) error {
	s := devServices[name]
	cname := "graft-dev-" + name
	if out, err := exec.Command(engine, "inspect", "-f", "{{.State.Running}}", cname).Output(); err == nil {
		if strings.TrimSpace(string(out)) != "true" {
			if err := exec.Command(engine, "start", cname).Run(); err != nil {
				return fmt.Errorf("starting %s: %w", cname, err)
			}
		}
		fmt.Printf("%-9s running   %s\n", name, s.hint)
		return nil
	}
	a := []string{"run", "-d", "--name", cname, "--label", "graft.dev=1"}
	for _, p := range s.ports {
		a = append(a, "-p", "127.0.0.1:"+p)
	}
	for _, e := range s.env {
		a = append(a, "-e", e)
	}
	a = append(a, s.image)
	a = append(a, s.args...)
	c := exec.Command(engine, a...)
	c.Stderr = os.Stderr
	if err := c.Run(); err != nil {
		return fmt.Errorf("starting %s: %w", cname, err)
	}
	fmt.Printf("%-9s started   %s\n", name, s.hint)
	return nil
}

func servicesFromGoMod(path string) []string {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	for _, d := range serviceDeps {
		if strings.Contains(string(data), d.dep) && !seen[d.service] {
			seen[d.service] = true
			out = append(out, d.service)
		}
	}
	return out
}
