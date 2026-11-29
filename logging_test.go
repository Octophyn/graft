package graft

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
)

// A log line written under an identity carries its subject once, whether or
// not the line names the subject itself.
func TestLogLinesCarryTheSubjectOnce(t *testing.T) {
	var buf bytes.Buffer
	log := NewLogger(&buf, "prod", slog.LevelInfo)
	ctx := WithIdentity(context.Background(), Identity{Subject: "ada"})
	log.InfoContext(ctx, "plain")
	log.InfoContext(ctx, "audit", slog.String("subject", "ada"))
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	for _, l := range lines {
		if n := strings.Count(l, `"subject":"ada"`); n != 1 {
			t.Errorf("want the subject exactly once: %s", l)
		}
		if strings.Contains(l, `"user"`) {
			t.Errorf("the attribute is subject, not user: %s", l)
		}
	}
}
