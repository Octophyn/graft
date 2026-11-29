package web

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Octophyn/graft/errs"
	"github.com/Octophyn/graft/web/ws"
)

type Tick struct {
	N    int    `json:"n"`
	Text string `json:"text"`
}

type watchReq struct {
	ID   Path[int]
	Last Header[string]
}

func (r *watchReq) Fields() []Decl {
	return []Decl{PathParam(&r.ID).Min(1), HeaderParam(&r.Last).Name("Last-Event-ID")}
}

// sseServer serves an SSE router on a real connection.
func sseServer(t *testing.T, setup func(*Router)) (*Router, *httptest.Server) {
	t.Helper()
	r := NewRouter()
	r.core.log = quietLog
	setup(r)
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)
	return r, srv
}

// events reads an SSE response into raw blocks (split on blank lines).
func events(t *testing.T, res *http.Response, n int) []string {
	t.Helper()
	var out []string
	var cur strings.Builder
	sc := bufio.NewScanner(res.Body)
	for sc.Scan() && len(out) < n {
		line := sc.Text()
		if line == "" {
			if cur.Len() > 0 {
				out = append(out, cur.String())
			}
			cur.Reset()
			continue
		}
		cur.WriteString(line + "\n")
	}
	return out
}

func TestSSEStreamsTypedEvents(t *testing.T) {
	_, srv := sseServer(t, func(r *Router) {
		SSE(r, "/orders/{id}/events", SSEEndpoint[watchReq, Tick]{
			Name: "orders.watch", Retry: 3 * time.Second,
			EventName: func(e Tick) string { return "tick" },
			EventID:   func(e Tick) string { return "id-" + string(rune('0'+e.N)) },
			Run: func(ctx context.Context, in watchReq, send func(Tick) error) error {
				for i := 1; i <= 3; i++ {
					if err := send(Tick{N: i, Text: "order " + string(rune('0'+in.ID.Value)) + " last=" + in.Last.Value}); err != nil {
						return err
					}
				}
				return nil
			},
		})
	})
	req, _ := http.NewRequest("GET", srv.URL+"/orders/7/events", nil)
	req.Header.Set("Last-Event-ID", "id-0")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != 200 || !strings.HasPrefix(res.Header.Get("Content-Type"), "text/event-stream") ||
		res.Header.Get("Cache-Control") != "no-cache, no-transform" || res.Header.Get("X-Accel-Buffering") != "no" {
		t.Fatalf("%d %v", res.StatusCode, res.Header)
	}
	body, _ := io.ReadAll(res.Body)
	got := string(body)
	if !strings.HasPrefix(got, "retry: 3000\n\n: stream open\n\n") {
		t.Fatalf("retry hint, then an opening comment so clients see the headers at once:\n%s", got)
	}
	for i, want := range []string{
		"id: id-1\nevent: tick\ndata: {\"status\":\"success\",\"msg\":\"\",\"code\":\"OK\",",
		"\"data\":{\"n\":1,\"text\":\"order 7 last=id-0\"}}\n\n",
		"id: id-2\nevent: tick\ndata: {\"status\":\"success\"",
		"\"data\":{\"n\":2,\"text\":\"order 7 last=id-0\"}}\n\n",
		"id: id-3\nevent: tick\ndata: {\"status\":\"success\"",
		"\"data\":{\"n\":3,\"text\":\"order 7 last=id-0\"}}\n\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("event %d: want %q in\n%s", i+1, want, got)
		}
	}
}

func TestSSETextEventsAndFieldSafety(t *testing.T) {
	_, srv := sseServer(t, func(r *Router) {
		SSE(r, "/log", SSEEndpoint[Empty, string]{
			Name:      "log",
			EventName: func(s string) string { return "line\r\ninjected: header" },
			Run: func(ctx context.Context, _ Empty, send func(string) error) error {
				return send("first\nsecond\r\nthird")
			},
		})
	})
	res, gerr := http.Get(srv.URL + "/log")
	if gerr != nil {
		t.Fatal(gerr)
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	if !strings.Contains(string(body), "event: lineinjected: header\ndata: {\"status\":\"success\"") ||
		!strings.Contains(string(body), `"data":"first\nsecond\r\nthird"}`+"\n\n") {
		t.Fatalf("newlines cannot break out of a field or an event, and text is one JSON string in the envelope:\n%q", body)
	}
}

func TestSSEBindsAndAuthenticatesBeforeStreaming(t *testing.T) {
	r, srv := sseServer(t, func(r *Router) {
		SSE(r, "/orders/{id}/events", SSEEndpoint[watchReq, Tick]{
			Name: "orders.watch", Auth: Authenticated(),
			Open: func(ctx context.Context, in watchReq) error {
				if in.ID.Value == 404 {
					return errs.NotFound("ORDER_NOT_FOUND", "no such order")
				}
				return nil
			},
			Run: func(ctx context.Context, in watchReq, send func(Tick) error) error { return send(Tick{N: 1}) },
		})
	})
	r.SetGuard(guardFunc(func(req *http.Request, a Access) (*http.Request, error) {
		if a.Auth != nil && req.Header.Get("Authorization") != "Bearer ok" {
			return req, errs.Unauthorized("UNAUTHENTICATED", "sign in")
		}
		return req, nil
	}))
	get := func(path, token string) (*http.Response, string) {
		req, _ := http.NewRequest("GET", srv.URL+path, nil)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return res, string(b)
	}
	if res, body := get("/orders/1/events", ""); res.StatusCode != 401 || !strings.Contains(body, "UNAUTHENTICATED") {
		t.Fatalf("unauthenticated is a normal 401, not a stream: %d %s", res.StatusCode, body)
	}
	if res, body := get("/orders/0/events", "ok"); res.StatusCode != 422 || !strings.Contains(body, "VALIDATION_FAILED") {
		t.Fatalf("a bad path parameter is a normal 422: %d %s", res.StatusCode, body)
	}
	if res, body := get("/orders/404/events", "ok"); res.StatusCode != 404 || !strings.Contains(body, "ORDER_NOT_FOUND") || strings.Contains(res.Header.Get("Content-Type"), "event-stream") {
		t.Fatalf("Open answers with a real status before any stream: %d %s", res.StatusCode, body)
	}
	if res, body := get("/orders/1/events", "ok"); res.StatusCode != 200 || !strings.Contains(body, `"n":1`) {
		t.Fatalf("%d %s", res.StatusCode, body)
	}
}

type guardFunc func(*http.Request, Access) (*http.Request, error)

func (g guardFunc) Authorize(r *http.Request, a Access) (*http.Request, error) { return g(r, a) }

func TestSSEClientDisconnectAndHeartbeat(t *testing.T) {
	ended := make(chan error, 1)
	_, srv := sseServer(t, func(r *Router) {
		SSE(r, "/idle", SSEEndpoint[Empty, Tick]{
			Name: "idle", Heartbeat: 30 * time.Millisecond,
			Run: func(ctx context.Context, _ Empty, send func(Tick) error) error {
				<-ctx.Done()
				ended <- ctx.Err()
				return ctx.Err()
			},
		})
	})
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, "GET", srv.URL+"/idle", nil)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	sc := bufio.NewScanner(res.Body)
	pings := 0
	deadline := time.After(3 * time.Second)
	for pings < 3 {
		lines := make(chan string, 1)
		go func() {
			if sc.Scan() {
				lines <- sc.Text()
			} else {
				lines <- "EOF"
			}
		}()
		select {
		case l := <-lines:
			if l == ": ping" {
				pings++
			}
		case <-deadline:
			t.Fatalf("an idle stream is kept alive with comment lines: %d", pings)
		}
	}
	cancel() // the client goes away
	select {
	case err := <-ended:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("%v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("a disconnected client must cancel the handler's context")
	}
}

func TestSSEErrorAfterStartIsInBand(t *testing.T) {
	_, srv := sseServer(t, func(r *Router) {
		SSE(r, "/fail", SSEEndpoint[Empty, Tick]{Name: "fail", Run: func(ctx context.Context, _ Empty, send func(Tick) error) error {
			_ = send(Tick{N: 1})
			return errs.Unavailable("SOURCE_DOWN", "the upstream feed stopped")
		}})
		SSE(r, "/leak", SSEEndpoint[Empty, Tick]{Name: "leak", Run: func(ctx context.Context, _ Empty, send func(Tick) error) error {
			return errors.New("password is hunter2")
		}})
	})
	res, gerr := http.Get(srv.URL + "/fail")
	if gerr != nil {
		t.Fatal(gerr)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if !strings.Contains(string(body), `"data":{"n":1,"text":""}}`) ||
		!strings.Contains(string(body), "event: error\ndata: {\"status\":\"failure\",\"msg\":\"the upstream feed stopped\",\"code\":\"SOURCE_DOWN\",") ||
		!strings.Contains(string(body), "\"data\":null}\n\n") {
		t.Fatalf("%s", body)
	}
	res, gerr = http.Get(srv.URL + "/leak")
	if gerr != nil {
		t.Fatal(gerr)
	}
	body, _ = io.ReadAll(res.Body)
	res.Body.Close()
	if strings.Contains(string(body), "hunter2") || !strings.Contains(string(body), `"code":"INTERNAL"`) {
		t.Fatalf("unexpected errors never leak: %s", body)
	}
}

// ---- WebSocket

type ChatIn struct {
	Text string `json:"text"`
}

func (m *ChatIn) Fields() []Decl { return []Decl{Field(&m.Text).Required().MaxLen(10)} }

type ChatOut struct {
	From string `json:"from"`
	Text string `json:"text"`
}

type RoomReq struct {
	Room Path[string]
	As   Query[string]
}

func (r *RoomReq) Fields() []Decl {
	return []Decl{PathParam(&r.Room).MinLen(2), QueryParam(&r.As).Default("anon")}
}

func wsURL(srv *httptest.Server, path string) string {
	return "ws" + strings.TrimPrefix(srv.URL, "http") + path
}

func dialWS(t *testing.T, srv *httptest.Server, path string, o ws.DialOptions) *ws.Conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	c, res, err := ws.Dial(ctx, wsURL(srv, path), o)
	if err != nil {
		body := ""
		if res != nil {
			b, _ := io.ReadAll(res.Body)
			body = res.Status + " " + string(b)
		}
		t.Fatalf("%v %s", err, body)
	}
	t.Cleanup(c.CloseNow)
	return c
}

// recvText reads the next message, which must be a success envelope, and
// returns its data as raw JSON.
func recvText(t *testing.T, c *ws.Conn) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, msg, err := c.ReadMessage(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var env Envelope[json.RawMessage]
	if err := json.Unmarshal(msg, &env); err != nil || env.Status != StatusSuccess || env.Code != CodeOK {
		t.Fatalf("not a success envelope: %s (%v)", msg, err)
	}
	return string(env.Data)
}

func chatRoute(r *Router, run func(ctx context.Context, in RoomReq, c *WSConn[ChatIn, ChatOut]) error) {
	WebSocket(r, "/rooms/{room}/chat", WSEndpoint[RoomReq, ChatIn, ChatOut]{Name: "rooms.chat", Run: run, MaxMessageBytes: 4096})
}

func echoRun(ctx context.Context, in RoomReq, c *WSConn[ChatIn, ChatOut]) error {
	for {
		m, err := c.Recv(ctx)
		if err != nil {
			return err
		}
		if err := c.Send(ctx, ChatOut{From: in.As.Value + "@" + in.Room.Value, Text: m.Text}); err != nil {
			return err
		}
	}
}

func TestWebSocketTypedMessagesAndBinding(t *testing.T) {
	_, srv := sseServer(t, func(r *Router) { chatRoute(r, echoRun) })
	c := dialWS(t, srv, "/rooms/lobby/chat?as=ada", ws.DialOptions{})
	ctx := context.Background()
	_ = c.WriteMessage(ctx, ws.Text, []byte(`{"text":"hi"}`))
	if got := recvText(t, c); got != `{"from":"ada@lobby","text":"hi"}` {
		t.Fatalf("path and query were bound before the upgrade: %s", got)
	}
	_ = c.WriteMessage(ctx, ws.Text, []byte(`{"text":"again"}`))
	if got := recvText(t, c); got != `{"from":"ada@lobby","text":"again"}` {
		t.Fatal(got)
	}
	// the default for an optional parameter applies
	c2 := dialWS(t, srv, "/rooms/lobby/chat", ws.DialOptions{})
	_ = c2.WriteMessage(ctx, ws.Text, []byte(`{"text":"x"}`))
	if got := recvText(t, c2); !strings.HasPrefix(got, `{"from":"anon@lobby"`) {
		t.Fatal(got)
	}
	// a normal close from the client ends the handler cleanly
	_ = c.Close(ws.CloseNormal, "bye")
}

func TestWebSocketPreUpgradeErrorsAreNormalHTTPProblems(t *testing.T) {
	r, srv := sseServer(t, func(r *Router) {
		WebSocket(r, "/secure", WSEndpoint[RoomReq0, string, string]{Name: "secure", Auth: Authenticated(),
			Run: func(ctx context.Context, _ RoomReq0, c *WSConn[string, string]) error { return nil }})
		chatRoute(r, echoRun)
	})
	r.SetGuard(guardFunc(func(req *http.Request, a Access) (*http.Request, error) {
		if a.Auth != nil && req.Header.Get("Authorization") != "Bearer ok" {
			return req, errs.Unauthorized("UNAUTHENTICATED", "sign in")
		}
		return req, nil
	}))
	attempt := func(path string, h http.Header) (int, string) {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_, res, err := ws.Dial(ctx, wsURL(srv, path), ws.DialOptions{Header: h})
		if err == nil {
			t.Fatalf("%s: the upgrade must fail", path)
		}
		b, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(b)
	}
	if code, body := attempt("/secure", nil); code != 401 || !strings.Contains(body, "UNAUTHENTICATED") {
		t.Fatalf("authentication happens before the upgrade: %d %s", code, body)
	}
	if code, body := attempt("/rooms/x/chat", nil); code != 422 || !strings.Contains(body, "VALIDATION_FAILED") {
		t.Fatalf("a bad path parameter: %d %s", code, body)
	}
	if code, body := attempt("/rooms/lobby/chat", http.Header{"Origin": {"https://evil.example"}}); code != 403 || !strings.Contains(body, "WEBSOCKET_HANDSHAKE") {
		t.Fatalf("a cross-site origin is refused as a problem response: %d %s", code, body)
	}
	if c := dialWS(t, srv, "/secure", ws.DialOptions{Header: http.Header{"Authorization": {"Bearer ok"}}}); c == nil {
		t.Fatal("authenticated")
	}
	// a plain GET to a WebSocket endpoint explains itself
	res, gerr := http.Get(srv.URL + "/rooms/lobby/chat")
	if gerr != nil {
		t.Fatal(gerr)
	}
	b, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 400 || !strings.Contains(string(b), "WEBSOCKET_HANDSHAKE") || !strings.Contains(string(b), "WebSocket") {
		t.Fatalf("%d %s", res.StatusCode, b)
	}
}

type RoomReq0 struct{}

func TestWebSocketHandlerResultsBecomeCloseCodes(t *testing.T) {
	cases := []struct {
		name   string
		err    error
		code   int
		reason string

		failure string // the code of the failure envelope sent before the close; "" for none
	}{
		{"nil", nil, ws.CloseNormal, "", ""},
		{"WSClose", WSClose{4001, "kicked"}, 4001, "kicked", ""},
		{"a 4xx errs.Error", errs.Forbidden("NO_ENTRY", "members only"), ws.ClosePolicyViolation, "members only", "NO_ENTRY"},
		{"bad message", ErrWSBadMessage, ws.CloseInvalidPayload, "invalid message", "WEBSOCKET_BAD_MESSAGE"},
		{"an unexpected error", errors.New("secret internals"), ws.CloseInternalError, "internal error", "INTERNAL"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, srv := sseServer(t, func(r *Router) {
				WebSocket(r, "/x", WSEndpoint[RoomReq0, string, string]{Name: "x",
					Run: func(ctx context.Context, _ RoomReq0, c *WSConn[string, string]) error { return tc.err }})
			})
			c := dialWS(t, srv, "/x", ws.DialOptions{})
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			_, msg, err := c.ReadMessage(ctx)
			if tc.failure != "" {
				var env Envelope[any]
				if err != nil || json.Unmarshal(msg, &env) != nil || env.Status != StatusFailure || env.Code != tc.failure || strings.Contains(string(msg), "secret") {
					t.Fatalf("a failing session first sends a failure envelope: %s %v", msg, err)
				}
				_, _, err = c.ReadMessage(ctx)
			}
			var ce *ws.CloseError
			if !errors.As(err, &ce) || ce.Code != tc.code || ce.Reason != tc.reason {
				t.Fatalf("closed with %v, want %d %q", err, tc.code, tc.reason)
			}
		})
	}
}

func TestWebSocketValidatesIncomingMessages(t *testing.T) {
	got := make(chan error, 3)
	_, srv := sseServer(t, func(r *Router) {
		chatRoute(r, func(ctx context.Context, in RoomReq, c *WSConn[ChatIn, ChatOut]) error {
			for {
				m, err := c.Recv(ctx)
				if err != nil {
					got <- err
					if errors.Is(err, ErrWSBadMessage) || errs.From(err).Code == "VALIDATION_FAILED" {
						continue // a chat tolerates a bad message and carries on
					}
					return err
				}
				_ = c.Send(ctx, ChatOut{Text: m.Text})
			}
		})
	})
	c := dialWS(t, srv, "/rooms/lobby/chat", ws.DialOptions{})
	ctx := context.Background()
	_ = c.WriteMessage(ctx, ws.Text, []byte(`not json`))
	_ = c.WriteMessage(ctx, ws.Text, []byte(`{"text":""}`))
	_ = c.WriteMessage(ctx, ws.Text, []byte(`{"text":"way too long for the rule"}`))
	_ = c.WriteMessage(ctx, ws.Text, []byte(`{"text":"ok"}`))
	if e := <-got; !errors.Is(e, ErrWSBadMessage) {
		t.Fatalf("%v", e)
	}
	for range 2 {
		e := <-got
		if errs.From(e).Code != "VALIDATION_FAILED" {
			t.Fatalf("Fields() rules apply to messages: %v", e)
		}
	}
	if recvText(t, c) != `{"from":"","text":"ok"}` {
		t.Fatal("the connection survives bad messages the handler tolerates")
	}
}

func TestWebSocketStringAndBytesMessages(t *testing.T) {
	_, srv := sseServer(t, func(r *Router) {
		WebSocket(r, "/text", WSEndpoint[RoomReq0, string, string]{Name: "text", Run: func(ctx context.Context, _ RoomReq0, c *WSConn[string, string]) error {
			for {
				m, err := c.Recv(ctx)
				if err != nil {
					return err
				}
				_ = c.Send(ctx, "echo:"+m)
			}
		}})
		WebSocket(r, "/bin", WSEndpoint[RoomReq0, []byte, []byte]{Name: "bin", Run: func(ctx context.Context, _ RoomReq0, c *WSConn[[]byte, []byte]) error {
			for {
				m, err := c.Recv(ctx)
				if err != nil {
					return err
				}
				_ = c.Send(ctx, append([]byte{0xFF}, m...))
			}
		}})
	})
	c := dialWS(t, srv, "/text", ws.DialOptions{})
	_ = c.WriteMessage(context.Background(), ws.Text, []byte("hello"))
	if recvText(t, c) != `"echo:hello"` {
		t.Fatal("text")
	}
	b := dialWS(t, srv, "/bin", ws.DialOptions{})
	_ = b.WriteMessage(context.Background(), ws.Binary, []byte{1, 2})
	typ, msg, err := b.ReadMessage(context.Background())
	if err != nil || typ != ws.Binary || string(msg) != "\xff\x01\x02" {
		t.Fatalf("%d %q %v", typ, msg, err)
	}
}

func TestWebSocketDeclarationErrorsPanicAtStartup(t *testing.T) {
	mustPanic := func(name string, f func()) {
		t.Helper()
		defer func() {
			if recover() == nil {
				t.Errorf("%s: expected a panic", name)
			}
		}()
		f()
	}
	type bodyReq struct{ Body Body[ChatIn] }
	mustPanic("nil Run", func() { WebSocket(NewRouter(), "/x", WSEndpoint[RoomReq0, string, string]{}) })
	mustPanic("a Body on the upgrade request", func() {
		WebSocket(NewRouter(), "/x", WSEndpoint[bodyReq, string, string]{Run: func(context.Context, bodyReq, *WSConn[string, string]) error { return nil }})
	})
	mustPanic("SSE without Run", func() { SSE(NewRouter(), "/x", SSEEndpoint[Empty, Tick]{}) })
}

// ---- descriptor and shutdown

func TestStreamEndpointsAreDocumented(t *testing.T) {
	r := NewRouter()
	SSE(r, "/orders/{id}/events", SSEEndpoint[watchReq, Tick]{Name: "orders.watch", Summary: "Watch an order",
		Run: func(context.Context, watchReq, func(Tick) error) error { return nil }})
	chatRoute(r, echoRun)
	d := r.Describe(AppDoc{Name: "t"}, DefaultConfig())
	var sse, chat *EndpointDoc
	for i := range d.Endpoints {
		switch d.Endpoints[i].Name {
		case "orders.watch":
			sse = &d.Endpoints[i]
		case "rooms.chat":
			chat = &d.Endpoints[i]
		}
	}
	if sse == nil || chat == nil {
		t.Fatalf("%+v", d.Endpoints)
	}
	if sse.Stream == nil || sse.Stream.Kind != "sse" || sse.Stream.Event != "Tick" || len(sse.Responses) != 1 ||
		sse.Responses[0].ContentType != "text/event-stream" || sse.Responses[0].Type != "Tick" || sse.Responses[0].Status != 200 {
		t.Fatalf("%+v %+v", sse.Stream, sse.Responses)
	}
	if chat.Stream == nil || chat.Stream.Kind != "websocket" || chat.Stream.Send != "ChatOut" || chat.Stream.Receive != "ChatIn" ||
		chat.Responses[0].Status != 101 || chat.Method != "GET" {
		t.Fatalf("%+v %+v", chat.Stream, chat.Responses)
	}
	if d.Types["Tick"] == nil || d.Types["ChatIn"] == nil || d.Types["ChatOut"] == nil {
		t.Fatalf("the message types are described: %v", d.Types)
	}
	var in *TypeDoc = d.Types["ChatIn"]
	if len(in.Fields) != 1 || in.Fields[0].Rules == nil || !in.Fields[0].Required {
		t.Fatalf("their rules too: %+v", in)
	}
	b, _ := json.Marshal(sse.Responses[0])
	if !strings.Contains(string(b), `"content_type":"text/event-stream"`) {
		t.Fatal(string(b))
	}
}

func TestShutdownEndsStreamsAndSessions(t *testing.T) {
	r := NewRouter()
	r.core.log = quietLog
	var sseEnded, wsEnded atomic.Bool
	SSE(r, "/forever", SSEEndpoint[Empty, Tick]{Name: "forever", Run: func(ctx context.Context, _ Empty, send func(Tick) error) error {
		<-ctx.Done()
		sseEnded.Store(true)
		return nil
	}})
	chatRoute(r, func(ctx context.Context, in RoomReq, c *WSConn[ChatIn, ChatOut]) error {
		defer wsEnded.Store(true)
		_, err := c.Recv(ctx) // blocks until the client says something or the server says goodbye
		return err
	})
	cfg := DefaultConfig()
	cfg.Port = 0
	server := NewServer(cfg, r, quietLog)
	if err := server.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	base := "http://" + server.Addr()

	res, err := http.Get(base + "/forever")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	c, _, err := ws.Dial(context.Background(), "ws"+strings.TrimPrefix(base, "http")+"/rooms/lobby/chat", ws.DialOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseNow()

	wsClose := make(chan error, 1)
	go func() { _, _, err := c.ReadMessage(context.Background()); wsClose <- err }()
	time.Sleep(50 * time.Millisecond)

	begin := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := server.Stop(ctx); err != nil {
		t.Fatalf("a graceful stop must not be held up by open streams: %v", err)
	}
	if time.Since(begin) > 3*time.Second {
		t.Fatalf("took %v", time.Since(begin))
	}
	if !sseEnded.Load() || !wsEnded.Load() {
		t.Fatalf("sse ended=%v ws ended=%v", sseEnded.Load(), wsEnded.Load())
	}
	var ce *ws.CloseError
	if err := <-wsClose; !errors.As(err, &ce) || ce.Code != ws.CloseGoingAway {
		t.Fatalf("a WebSocket client is told the server is going away: %v", err)
	}
	if _, err := io.ReadAll(res.Body); err != nil {
		t.Fatalf("the SSE response ends cleanly: %v", err)
	}
}

// ---- limits (security review)

func TestAStalledSSEClientIsCutOffNotHeldForever(t *testing.T) {
	ended := make(chan error, 1)
	_, srv := sseServer(t, func(r *Router) {
		SSE(r, "/firehose", SSEEndpoint[Empty, string]{Name: "firehose", WriteTimeout: 200 * time.Millisecond, Heartbeat: -1,
			Run: func(ctx context.Context, _ Empty, send func(string) error) error {
				chunk := strings.Repeat("x", 64<<10)
				for i := 0; i < 2000; i++ { // far more than any socket buffer holds
					if err := send(chunk); err != nil {
						ended <- err
						return err
					}
				}
				ended <- nil
				return nil
			}})
	})
	// A client that sends the request and then never reads a byte.
	nc, err := net.Dial("tcp", strings.TrimPrefix(srv.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	fmt.Fprintf(nc, "GET /firehose HTTP/1.1\r\nHost: x\r\n\r\n")
	select {
	case err := <-ended:
		if err == nil {
			t.Fatal("the stream must not complete into a client that is not reading")
		}
	case <-time.After(15 * time.Second):
		t.Fatal("a client that stops reading held the stream's goroutine: writes need a deadline")
	}
}

func TestConnectionLimitsRefuseTheNextOne(t *testing.T) {
	release := make(chan struct{})
	_, srv := sseServer(t, func(r *Router) {
		SSE(r, "/s", SSEEndpoint[Empty, string]{Name: "s", MaxConnections: 2, Heartbeat: -1,
			Run: func(ctx context.Context, _ Empty, send func(string) error) error {
				select {
				case <-release:
				case <-ctx.Done():
				}
				return nil
			}})
		WebSocket(r, "/w", WSEndpoint[Empty, string, string]{Name: "w", MaxConnections: 1,
			Run: func(ctx context.Context, _ Empty, c *WSConn[string, string]) error { _, err := c.Recv(ctx); return err }})
	})
	open := func() *http.Response {
		res, err := http.Get(srv.URL + "/s")
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	a, b := open(), open()
	defer a.Body.Close()
	defer b.Body.Close()
	third := open()
	body, _ := io.ReadAll(third.Body)
	third.Body.Close()
	if third.StatusCode != 503 || !strings.Contains(string(body), "TOO_MANY_CONNECTIONS") {
		t.Fatalf("the third stream of an endpoint limited to two is refused with a problem response: %d %s", third.StatusCode, body)
	}
	close(release)
	a.Body.Close()
	deadline := time.Now().Add(3 * time.Second)
	for {
		again := open()
		code := again.StatusCode
		again.Body.Close()
		if code == 200 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("a slot is given back when a stream ends: %d", code)
		}
		time.Sleep(20 * time.Millisecond)
	}

	first := dialWS(t, srv, "/w", ws.DialOptions{})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, res, err := ws.Dial(ctx, wsURL(srv, "/w"), ws.DialOptions{})
	if err == nil || res.StatusCode != 503 {
		t.Fatalf("a second WebSocket past the limit is refused before the upgrade: %v %v", res, err)
	}
	_ = first.Close(ws.CloseNormal, "")
	deadline = time.Now().Add(3 * time.Second)
	for {
		c, _, err := ws.Dial(context.Background(), wsURL(srv, "/w"), ws.DialOptions{})
		if err == nil {
			c.CloseNow()
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the WebSocket slot must be released: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// syncBuf is a log sink written by the server's goroutines and read by the test.
type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) { s.mu.Lock(); defer s.mu.Unlock(); return s.b.Write(p) }
func (s *syncBuf) String() string              { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

// A client that drops the connection without a close handshake is the
// client's doing: it is logged at debug, not as a server error. An unexpected
// handler error still is one.
func TestWebSocketPeerDroppingIsNotAServerError(t *testing.T) {
	var logs syncBuf
	r := NewRouter()
	r.core.log = slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	WebSocket(r, "/echo", WSEndpoint[RoomReq0, string, string]{Name: "echo",
		Run: func(ctx context.Context, _ RoomReq0, c *WSConn[string, string]) error {
			for {
				m, err := c.Recv(ctx)
				if err != nil {
					return err // what a handler typically does with a read error
				}
				if m == "fail" {
					return errors.New("secret internals")
				}
			}
		}})
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)
	waitLog := func(want string) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for !strings.Contains(logs.String(), want) {
			if time.Now().After(deadline) {
				t.Fatalf("no %q in the log:\n%s", want, logs.String())
			}
			time.Sleep(10 * time.Millisecond)
		}
	}

	c := dialWS(t, srv, "/echo", ws.DialOptions{})
	c.CloseNow() // gone, no goodbye
	waitLog("websocket peer went away")
	if strings.Contains(logs.String(), "level=ERROR") {
		t.Fatalf("a dropped peer must not be logged as an error:\n%s", logs.String())
	}

	c = dialWS(t, srv, "/echo", ws.DialOptions{})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := c.WriteMessage(ctx, ws.Text, []byte("fail")); err != nil {
		t.Fatal(err)
	}
	waitLog("websocket session failed")
}
