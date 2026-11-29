package test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/Octophyn/graft/di"
	"github.com/Octophyn/graft/web"
	"github.com/Octophyn/graft/web/ws"
)

// SSEEvent is one Server-Sent Event, as a client sees it.
type SSEEvent struct {
	ID   string
	Name string // the "event:" field; empty for the default "message" event
	Data string // the data lines joined with \n
}

// Events parses a text/event-stream body into its events (comments and
// reconnection hints are skipped). It fails the test if the response is not an
// event stream.
func (r *Response) Events() []SSEEvent {
	r.a.t.Helper()
	if ct := r.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		r.a.t.Fatalf("test: content type %q, want text/event-stream\n%s", ct, r.Text())
	}
	return parseEvents(r.Text())
}

func parseEvents(body string) []SSEEvent {
	var out []SSEEvent
	var cur SSEEvent
	var data []string
	flush := func() {
		if len(data) > 0 || cur.Name != "" || cur.ID != "" {
			cur.Data = strings.Join(data, "\n")
			out = append(out, cur)
		}
		cur, data = SSEEvent{}, nil
	}
	for _, line := range strings.Split(strings.ReplaceAll(body, "\r\n", "\n"), "\n") {
		switch {
		case line == "":
			flush()
		case strings.HasPrefix(line, ":"), strings.HasPrefix(line, "retry:"):
		case strings.HasPrefix(line, "id:"):
			cur.ID = strings.TrimSpace(strings.TrimPrefix(line, "id:"))
		case strings.HasPrefix(line, "event:"):
			cur.Name = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		case strings.HasPrefix(line, "data:"):
			data = append(data, strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
		}
	}
	flush()
	return out
}

// URL is the base URL of the running HTTP server. WebSockets and endless
// streams need a real connection: start the app with test.Listen().
func (a *App) URL() string {
	a.t.Helper()
	srv, err := di.Get[*web.Server](a.Container())
	if err != nil || srv.Addr() == "" {
		a.t.Fatal("test: the HTTP server is not listening; pass test.Listen() to Start")
	}
	return "http://" + srv.Addr()
}

// Dial opens a WebSocket to path on the application (see URL), closed when the
// test ends. It fails the test if the upgrade is refused, showing why.
func (a *App) Dial(path string, opts ...ws.DialOptions) *ws.Conn {
	a.t.Helper()
	var o ws.DialOptions
	if len(opts) > 0 {
		o = opts[0]
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, res, err := ws.Dial(ctx, "ws"+strings.TrimPrefix(a.URL(), "http")+path, o)
	if err != nil {
		status := ""
		if res != nil {
			status = " (" + res.Status + ")"
		}
		a.t.Fatalf("test: websocket %s: %v%s", path, err, status)
	}
	a.t.Cleanup(c.CloseNow)
	return c
}

// Header builds headers for DialOptions: test.Header("Authorization", "Bearer x").
func Header(kv ...string) http.Header {
	h := http.Header{}
	for i := 0; i+1 < len(kv); i += 2 {
		h.Add(kv[i], kv[i+1])
	}
	return h
}

// JSON decodes the data of the event's envelope (see web.Envelope) into v,
// returning the decoding error.
func (e SSEEvent) JSON(v any) error {
	var env web.Envelope[json.RawMessage]
	if err := json.Unmarshal([]byte(e.Data), &env); err != nil {
		return err
	}
	return json.Unmarshal(env.Data, v)
}

// ReadJSON reads the next message of a WebSocket opened with Dial and decodes
// the data of its envelope (see web.Envelope) into v, returning the envelope
// so the caller can check its status and code. It fails the test if no message
// arrives within five seconds or the message is not an envelope.
func (a *App) ReadJSON(c *ws.Conn, v any) web.Envelope[json.RawMessage] {
	a.t.Helper()
	msg := a.ReadText(c)
	var env web.Envelope[json.RawMessage]
	if err := json.Unmarshal([]byte(msg), &env); err != nil {
		a.t.Fatalf("test: the websocket message is not a response envelope: %v\n%s", err, msg)
	}
	if v != nil {
		if err := json.Unmarshal(env.Data, v); err != nil {
			a.t.Fatalf("test: decoding the message data into %T: %v\n%s", v, err, msg)
		}
	}
	return env
}

// ReadText reads the next message of a WebSocket opened with Dial as text,
// failing the test if none arrives within five seconds.
func (a *App) ReadText(c *ws.Conn) string {
	a.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, msg, err := c.ReadMessage(ctx)
	if err != nil {
		a.t.Fatalf("test: reading a websocket message: %v", err)
	}
	return string(msg)
}
