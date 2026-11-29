package graft

import (
	"context"
	"io"
	"log/slog"
	"strconv"
	"strings"
	"sync"
)

// prettyHandler writes one readable line per record for a developer's
// terminal:
//
//	15:04:05.123 INFO  http request  method=GET path=/users status=200 duration=1.2ms
type prettyHandler struct {
	w      io.Writer
	mu     *sync.Mutex
	level  slog.Leveler
	color  bool
	groups []string
	attrs  string // attributes added with WithAttrs, already formatted
}

func newPrettyHandler(w io.Writer, level slog.Leveler, color bool) *prettyHandler {
	if level == nil {
		level = slog.LevelInfo
	}
	return &prettyHandler{w: w, mu: &sync.Mutex{}, level: level, color: color}
}

func (h *prettyHandler) Enabled(_ context.Context, l slog.Level) bool { return l >= h.level.Level() }

const (
	ansiReset = "\x1b[0m"
	ansiDim   = "\x1b[2m"
	ansiBold  = "\x1b[1m"
	ansiRed   = "\x1b[31m"
	ansiGreen = "\x1b[32m"
	ansiYel   = "\x1b[33m"
	ansiCyan  = "\x1b[36m"
)

func (h *prettyHandler) paint(code, s string) string {
	if !h.color {
		return s
	}
	return code + s + ansiReset
}

func (h *prettyHandler) Handle(_ context.Context, r slog.Record) error {
	var b strings.Builder
	if !r.Time.IsZero() {
		b.WriteString(h.paint(ansiDim, r.Time.Format("15:04:05.000")))
		b.WriteByte(' ')
	}
	label, code := "INFO ", ansiGreen
	switch {
	case r.Level >= slog.LevelError:
		label, code = "ERROR", ansiRed+ansiBold
	case r.Level >= slog.LevelWarn:
		label, code = "WARN ", ansiYel
	case r.Level < slog.LevelInfo:
		label, code = "DEBUG", ansiDim
	}
	b.WriteString(h.paint(code, label))
	b.WriteByte(' ')
	if r.Level >= slog.LevelWarn {
		b.WriteString(h.paint(ansiBold, r.Message))
	} else {
		b.WriteString(r.Message)
	}
	b.WriteString(h.attrs)
	r.Attrs(func(a slog.Attr) bool {
		h.format(&b, h.groups, a)
		return true
	})
	b.WriteByte('\n')
	h.mu.Lock()
	defer h.mu.Unlock()
	_, err := io.WriteString(h.w, b.String())
	return err
}

func (h *prettyHandler) format(b *strings.Builder, groups []string, a slog.Attr) {
	a.Value = a.Value.Resolve()
	if a.Equal(slog.Attr{}) {
		return
	}
	if a.Value.Kind() == slog.KindGroup {
		sub := groups
		if a.Key != "" {
			sub = append(append([]string{}, groups...), a.Key)
		}
		for _, g := range a.Value.Group() {
			h.format(b, sub, g)
		}
		return
	}
	key := strings.Join(append(append([]string{}, groups...), a.Key), ".")
	val := a.Value.String()
	if val == "" || strings.ContainsAny(val, " \t\n\"=") {
		val = strconv.Quote(val)
	}
	b.WriteString("  ")
	b.WriteString(h.paint(ansiCyan+ansiDim, key+"="))
	if key == "error" || strings.HasSuffix(key, ".error") {
		val = h.paint(ansiRed, val)
	}
	b.WriteString(val)
}

func (h *prettyHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	var b strings.Builder
	for _, a := range attrs {
		h.format(&b, h.groups, a)
	}
	c := *h
	c.attrs = h.attrs + b.String()
	return &c
}

func (h *prettyHandler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	c := *h
	c.groups = append(append([]string{}, h.groups...), name)
	return &c
}
