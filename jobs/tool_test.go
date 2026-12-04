package jobs

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

func TestJobsToolInspectsAndRetries(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	job := Define[string]("tool.demo")
	id, err := job.Enqueue(ctx, r.q, "x")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.d.Exec(ctx, "UPDATE graft_jobs SET status = 'dead', attempts = max_attempts WHERE id = "+r.d.Dialect().Placeholder(1), id); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) (string, error) {
		var out bytes.Buffer
		handled, err := r.q.RunTool(ctx, "jobs", args, &out)
		if !handled {
			t.Fatalf("jobs %v not handled", args)
		}
		return out.String(), err
	}
	if out, err := run("dead"); err != nil || !strings.Contains(out, id) || !strings.Contains(out, "tool.demo") {
		t.Fatalf("dead: %v\n%s", err, out)
	}
	if _, err := run("retry", id); err == nil || !strings.Contains(err.Error(), "--yes") {
		t.Fatalf("a retry without --yes must be refused: %v", err)
	}
	if out, err := run("retry", "--all-dead", "--yes"); err != nil || !strings.Contains(out, "retried "+id) {
		t.Fatalf("retry: %v\n%s", err, out)
	}
	if out, err := run("stats"); err != nil || !strings.Contains(out, "dead      0") || !strings.Contains(out, "pending   1") {
		t.Fatalf("stats after the retry:\n%s %v", out, err)
	}
	if _, err := run("explode"); err == nil || !strings.Contains(err.Error(), "unknown jobs command") {
		t.Fatalf("%v", err)
	}
	if handled, _ := r.q.RunTool(ctx, "outbox", nil, &bytes.Buffer{}); handled {
		t.Fatal("other commands are not the queue's")
	}
}
