package outbox

import (
	"bytes"
	"strings"
	"testing"
	"time"
)

func TestOutboxToolListsAndReplaysParkedMessages(t *testing.T) {
	d := newDB(t)
	cfg := testCfg()
	cfg.MaxAttempts = 2
	o, err := New(d, cfg, quiet)
	if err != nil {
		t.Fatal(err)
	}
	if err := o.Start(ctx); err != nil {
		t.Fatal(err)
	}
	ph := d.Dialect().Placeholder
	if _, err := d.Exec(ctx, "INSERT INTO graft_outbox (id, topic, msg_key, headers, body, created_at, attempts, last_error) VALUES ("+
		ph(1)+", "+ph(2)+", "+ph(3)+", "+ph(4)+", "+ph(5)+", "+ph(6)+", "+ph(7)+", "+ph(8)+")",
		"msg-1", "orders.created", "42", "{}", "{}", time.Now().UTC(), 2, "broker said no"); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) (string, error) {
		var out bytes.Buffer
		handled, err := o.RunTool(ctx, "outbox", args, &out)
		if !handled {
			t.Fatalf("outbox %v not handled", args)
		}
		return out.String(), err
	}
	if out, err := run("status"); err != nil || !strings.Contains(out, "parked   1") {
		t.Fatalf("status: %v\n%s", err, out)
	}
	if out, err := run("parked"); err != nil || !strings.Contains(out, "msg-1") || !strings.Contains(out, "broker said no") {
		t.Fatalf("parked: %v\n%s", err, out)
	}
	if _, err := run("replay", "msg-1"); err == nil || !strings.Contains(err.Error(), "--yes") {
		t.Fatalf("a replay without --yes must be refused: %v", err)
	}
	if out, err := run("replay", "msg-1", "--yes"); err != nil || !strings.Contains(out, "1 parked message(s) replayed") {
		t.Fatalf("replay: %v\n%s", err, out)
	}
	if n, err := o.Parked(ctx); err != nil || n != 0 {
		t.Fatalf("still parked after the replay: %d %v", n, err)
	}
	if _, err := run("delete", "msg-1", "--yes"); err == nil || !strings.Contains(err.Error(), "no parked message") {
		t.Fatalf("a message that is no longer parked cannot be deleted as one: %v", err)
	}
}
