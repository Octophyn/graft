package graft

import (
	"context"
	"io"
	"log/slog"
	"os"
)

// EnvDev is set (to any value) by `graft dev`. It switches on developer
// conveniences: the dev UI at /_graft/ and, in a terminal, readable logs.
const EnvDev = "GRAFT_DEV"

// DevMode reports whether the process was started by `graft dev`.
func DevMode() bool { return os.Getenv(EnvDev) != "" }

// NewLogger builds the default logger: JSON in non-dev profiles, in dev colored
// single-line text when w is a terminal (and NO_COLOR is unset) and plain
// key=value text otherwise. It adds request_id, trace_id and tenant from the
// context to every record.
func NewLogger(w io.Writer, profile string, level slog.Leveler) *slog.Logger {
	opts := &slog.HandlerOptions{Level: level}
	var h slog.Handler
	if profile == "dev" {
		if isColorTerminal(w) {
			h = newPrettyHandler(w, level, true)
		} else {
			h = slog.NewTextHandler(w, opts)
		}
	} else {
		h = slog.NewJSONHandler(w, opts)
	}
	return slog.New(contextHandler{h})
}

// isColorTerminal reports whether w is a terminal that should get colors.
func isColorTerminal(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok || os.Getenv("NO_COLOR") != "" || os.Getenv("TERM") == "dumb" {
		return false
	}
	fi, err := f.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}

type contextHandler struct{ slog.Handler }

func (h contextHandler) Handle(ctx context.Context, r slog.Record) error {
	if v := RequestID(ctx); v != "" {
		r.AddAttrs(slog.String("request_id", v))
	}
	if v := TraceID(ctx); v != "" {
		r.AddAttrs(slog.String("trace_id", v))
	}
	if v := SpanID(ctx); v != "" {
		r.AddAttrs(slog.String("span_id", v))
	}
	if v := TenantFrom(ctx); v != "" {
		r.AddAttrs(slog.String("tenant", v))
	}
	if id, ok := IdentityFrom(ctx); ok && !hasAttr(r, "subject") {
		r.AddAttrs(slog.String("subject", id.Subject))
	}
	return h.Handler.Handle(ctx, r)
}

// hasAttr reports whether r already carries key (an audit line that names its
// subject itself), so the context's copy is not added twice.
func hasAttr(r slog.Record, key string) bool {
	found := false
	r.Attrs(func(a slog.Attr) bool {
		found = a.Key == key
		return !found
	})
	return found
}

func (h contextHandler) WithAttrs(a []slog.Attr) slog.Handler {
	return contextHandler{h.Handler.WithAttrs(a)}
}

func (h contextHandler) WithGroup(n string) slog.Handler {
	return contextHandler{h.Handler.WithGroup(n)}
}

func defaultLogger() *slog.Logger {
	return NewLogger(os.Stderr, profileFromEnv(), slog.LevelInfo)
}

// profileFromEnv is $GRAFT_PROFILE, or "prod": an application that says
// nothing runs with the production settings (no dev tools, no open management
// endpoints, JSON logs), and development opts in with GRAFT_PROFILE=dev, which
// graft dev sets.
func profileFromEnv() string {
	if p := os.Getenv("GRAFT_PROFILE"); p != "" {
		return p
	}
	return "prod"
}
