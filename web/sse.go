package web

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/errs"
)

// SSEEndpoint is the typed declaration of a Server-Sent Events stream: a GET
// whose request is bound and validated like any endpoint's, and whose response
// is a stream of typed events.
//
//	web.SSE(api, "/orders/{id}/events", web.SSEEndpoint[WatchOrderReq, OrderEvent]{
//	    Name: "orders.watch",
//	    Run: func(ctx context.Context, in WatchOrderReq, send func(OrderEvent) error) error {
//	        for ev := range orders.Subscribe(ctx, in.ID.Value) {
//	            if err := send(ev); err != nil {
//	                return err // the client went away
//	            }
//	        }
//	        return nil
//	    },
//	})
//
// Each event's data is one response envelope (see Envelope) whose data is the
// event (a string or []byte event is a JSON string). The stream ends when Run
// returns, when the client disconnects (ctx is cancelled) or when the server
// shuts down. Idle streams get a comment line every Heartbeat so proxies do not
// close them. An error returned by Run is sent as a final `event: error`
// message carrying a failure envelope, because the HTTP status can no longer
// change once the stream is open; checks that should answer with a status
// (404, 403) belong in Open, and binding, validation and authentication errors
// are always the usual failure response.
type SSEEndpoint[Req, Event any] struct {
	Name        string
	Summary     string
	Description string
	Tags        []string

	// Open, optional, runs before the stream starts. Use it for checks against
	// state (does the order exist? may this user watch it?): an error returned
	// here is the normal failure response with the right HTTP status, which Run
	// can no longer produce once the stream is open.
	Open func(ctx context.Context, in Req) error

	Run func(ctx context.Context, in Req, send func(Event) error) error

	// EventName names each event (the SSE "event:" field, which EventSource
	// listeners subscribe to by name). Default: unnamed, delivered to "message".
	EventName func(Event) string
	// EventID sets each event's id; browsers send the last one back as the
	// Last-Event-ID header when they reconnect. Declare a web.Header[string]
	// named "Last-Event-ID" on the request type to resume from it.
	EventID func(Event) string
	// Heartbeat is the keep-alive interval (default 15s, negative disables).
	Heartbeat time.Duration
	// Retry tells browsers how long to wait before reconnecting (default: theirs).
	Retry time.Duration
	// WriteTimeout bounds each write to the client (default 10s). A client that
	// stops reading would otherwise hold the stream's goroutine and connection
	// until the operating system gave up on it.
	WriteTimeout time.Duration
	// MaxConnections limits how many streams of this endpoint may be open at once
	// (default 1000; negative: unlimited); the next one is refused with 503
	// TOO_MANY_CONNECTIONS. Each stream holds a connection and a goroutine, so
	// an unbounded endpoint lets a client exhaust file descriptors.
	MaxConnections int

	Responses  []Response
	Fails      []*errs.Error
	Auth       *AuthSpec
	Public     bool
	Deprecated *Deprecation
	Since      string
	Hidden     bool
	Middleware []Middleware
}

// SSE registers a typed Server-Sent Events endpoint (GET).
func SSE[Req, Event any](r *Router, path string, e SSEEndpoint[Req, Event]) {
	if e.Run == nil {
		panic(fmt.Sprintf("web: GET %s%s: SSEEndpoint.Run is nil", r.prefix, path))
	}
	if e.Heartbeat == 0 {
		e.Heartbeat = 15 * time.Second
	}
	if e.WriteTimeout <= 0 {
		e.WriteTimeout = 10 * time.Second
	}
	core := r.core
	slots := newSlots(streamLimit(e.MaxConnections))
	register(r, http.MethodGet, path, Endpoint[Req, sseResponse[Event]]{
		Name: e.Name, Summary: e.Summary, Description: e.Description, Tags: e.Tags,
		Responses: e.Responses, Fails: e.Fails, Auth: e.Auth, Public: e.Public, Deprecated: e.Deprecated, Since: e.Since,
		Hidden: e.Hidden, Middleware: e.Middleware,
		Run: func(ctx context.Context, in Req) (sseResponse[Event], error) {
			if e.Open != nil {
				if err := e.Open(ctx, in); err != nil {
					return sseResponse[Event]{}, err
				}
			}
			release, err := slots.acquire()
			if err != nil {
				return sseResponse[Event]{}, err
			}
			return sseResponse[Event]{
				core: core, name: e.EventName, id: e.EventID, heartbeat: e.Heartbeat, retry: e.Retry, writeTimeout: e.WriteTimeout, release: release,
				run: func(ctx context.Context, send func(Event) error) error { return e.Run(ctx, in, send) },
			}, nil
		},
	}, func(rt *Route) {
		rt.Status, rt.Res = http.StatusOK, emptyType
		rt.Stream = &StreamSpec{Kind: "sse", Event: reflect.TypeFor[Event]()}
	})
}

type sseResponse[E any] struct {
	core         *routerCore
	name, id     func(E) string
	heartbeat    time.Duration
	retry        time.Duration
	writeTimeout time.Duration
	release      func() // gives the connection slot back
	run          func(ctx context.Context, send func(E) error) error
}

// Respond implements Responder: it owns the response for the life of the stream.
func (s sseResponse[E]) Respond(w http.ResponseWriter, r *http.Request) error {
	defer s.release()
	rc := http.NewResponseController(w)
	// The server's write timeout is for ordinary responses; a stream lives on, so
	// each write gets its own deadline instead (see write).

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	s.core.streams.Add(1)
	defer s.core.streams.Done()
	go func() { // the server is shutting down: end the stream so the drain can finish
		select {
		case <-s.core.closing:
			cancel()
		case <-ctx.Done():
		}
	}()

	var (
		mu     sync.Mutex
		broken error
	)
	write := func(b []byte) error {
		mu.Lock()
		defer mu.Unlock()
		if broken != nil {
			return broken
		}
		_ = rc.SetWriteDeadline(time.Now().Add(s.writeTimeout))
		if _, err := w.Write(b); err != nil {
			broken = err
			return err
		}
		if err := rc.Flush(); err != nil && !errors.Is(err, http.ErrNotSupported) {
			broken = err
			return err
		}
		return nil
	}

	h := w.Header()
	h.Set("Content-Type", "text/event-stream; charset=utf-8")
	h.Set("Cache-Control", "no-cache, no-transform")
	h.Set("X-Accel-Buffering", "no") // nginx: do not buffer the stream
	w.WriteHeader(http.StatusOK)
	first := ""
	if s.retry > 0 {
		first = "retry: " + strconv.FormatInt(s.retry.Milliseconds(), 10) + "\n\n"
	}
	if err := write([]byte(first + ": stream open\n\n")); err != nil { // headers reach the client now
		return nil
	}

	// The heartbeat must be gone before this handler returns: nothing may write
	// to the response after that.
	var hb sync.WaitGroup
	defer func() { cancel(); hb.Wait() }()
	if s.heartbeat > 0 {
		hb.Add(1)
		go func() {
			defer hb.Done()
			t := time.NewTicker(s.heartbeat)
			defer t.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-t.C:
					if write([]byte(": ping\n\n")) != nil {
						cancel()
						return
					}
				}
			}
		}()
	}

	rid, tid := graft.RequestID(r.Context()), graft.TraceID(r.Context())
	send := func(ev E) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		return write(s.frame(ev, rid, tid))
	}
	err := s.run(ctx, send)
	mu.Lock()
	failedWrite := broken != nil
	mu.Unlock()
	if err != nil && ctx.Err() == nil && !failedWrite {
		// The status line is long gone: report the failure in-band, then end.
		e := errs.From(err)
		body := marshalEnvelope(StatusFailure, e.Code, e.Message, rid, tid, errorData(e))
		_ = write([]byte("event: error\ndata: " + string(body) + "\n\n"))
	}
	return nil
}

// frame renders one event: its data is a success envelope around ev.
func (s sseResponse[E]) frame(ev E, rid, tid string) []byte {
	var b strings.Builder
	if s.id != nil {
		if id := oneLine(s.id(ev)); id != "" {
			b.WriteString("id: " + id + "\n")
		}
	}
	if s.name != nil {
		if n := oneLine(s.name(ev)); n != "" {
			b.WriteString("event: " + n + "\n")
		}
	}
	var data any = ev
	if v, ok := any(ev).([]byte); ok {
		data = string(v) // text, not base64
	}
	// Encoded JSON has no raw newlines, so the envelope is one data line.
	b.WriteString("data: ")
	b.Write(marshalEnvelope(StatusSuccess, CodeOK, "", rid, tid, data))
	b.WriteString("\n")
	b.WriteString("\n")
	return []byte(b.String())
}

// oneLine strips what would break out of an SSE field.
func oneLine(s string) string { return strings.NewReplacer("\r", "", "\n", "").Replace(s) }
