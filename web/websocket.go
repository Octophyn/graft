package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"reflect"
	"syscall"
	"time"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/errs"
	"github.com/Octophyn/graft/web/ws"
)

// Errors a WebSocket handler can see from Recv.
var (
	// ErrWSBadMessage is returned by Recv when a message cannot be decoded as In.
	// Returned from Run, it closes the connection with 1007.
	ErrWSBadMessage = errs.BadRequest("WEBSOCKET_BAD_MESSAGE", "the message could not be decoded")
)

// IsWSMessageProblem reports whether err from Recv means the client sent a
// message that cannot be accepted (undecodable, or breaking a rule) while the
// connection itself is fine: a handler can answer and carry on.
func IsWSMessageProblem(err error) bool {
	return errors.Is(err, ErrWSBadMessage) || (errors.As(err, new(*errs.Error)) && errs.From(err).Code == "VALIDATION_FAILED")
}

// WSClose, returned from Run, closes the connection with a chosen status code
// (see the ws.Close* constants) and reason.
type WSClose struct {
	Code   int
	Reason string
}

func (c WSClose) Error() string { return fmt.Sprintf("websocket close %d %s", c.Code, c.Reason) }

// WSEndpoint is the typed declaration of a WebSocket endpoint. Req is bound and
// validated from the upgrade request (path, query, headers, cookies; a Body is
// not allowed), In is what clients send, Out is what the server sends. Clients
// send In as plain JSON (a string In receives the text, []byte the raw
// message). Every message the server sends is a response envelope (see
// Envelope) in a text frame whose data is the Out value; only an Out of []byte
// is sent as a raw binary frame. Rules on In (Fields() declarations) are
// enforced by Recv, like request bodies.
//
//	web.WebSocket(api, "/rooms/{id}/chat", web.WSEndpoint[JoinReq, ChatIn, ChatOut]{
//	    Name: "rooms.chat",
//	    Auth: web.Authenticated(),
//	    Run: func(ctx context.Context, in JoinReq, c *web.WSConn[ChatIn, ChatOut]) error {
//	        for {
//	            msg, err := c.Recv(ctx)
//	            if err != nil {
//	                return err // closed, or a bad message: the framework answers
//	            }
//	            if err := c.Send(ctx, ChatOut{From: "me", Text: msg.Text}); err != nil {
//	                return err
//	            }
//	        }
//	    },
//	})
//
// Everything before the upgrade (authentication, binding, validation) is the
// normal HTTP failure response. After it, when Run returns the connection is
// closed for you: nil or the peer's own close is a normal 1000; WSClose chooses
// the code. Any other error is first sent as a failure envelope message, then
// the connection closes: 1007 for an undecodable message, 1008 for another
// 4xx *errs.Error, and 1011 for anything else (which is logged, and whose
// envelope is the generic INTERNAL one). On server shutdown connections get
// 1001 "going away" and the server waits for sessions to end.
//
// Browsers cannot set an Authorization header on a WebSocket: authenticate with
// a cookie, or a token the Req type reads from the query or a subprotocol.
type WSEndpoint[Req, In, Out any] struct {
	Name        string
	Summary     string
	Description string
	Tags        []string

	Run func(ctx context.Context, in Req, c *WSConn[In, Out]) error

	Responses  []Response
	Fails      []*errs.Error
	Auth       *AuthSpec
	Public     bool
	Deprecated *Deprecation
	Since      string
	Hidden     bool
	Middleware []Middleware

	// MaxMessageBytes limits one incoming message (default 1 MiB; 1009 above).
	MaxMessageBytes int64
	// PingInterval is the keep-alive interval (default 30s, negative disables);
	// a client that answers nothing for PingInterval plus 20s is dropped.
	PingInterval time.Duration
	// WriteTimeout bounds each Send (default 10s).
	WriteTimeout time.Duration
	// Origins lists allowed browser origins ("https://app.example.com", or "*").
	// By default only the same origin is allowed, which blocks other sites from
	// opening the socket with a visitor's cookies.
	Origins []string
	// Subprotocols the endpoint speaks; the client's first match is selected.
	Subprotocols []string
	// StrictJSON rejects unknown fields in incoming messages.
	StrictJSON bool
	// MaxConnections limits how many connections of this endpoint may be open at
	// once (default 1000; negative: unlimited); the next upgrade is refused with
	// 503 TOO_MANY_CONNECTIONS.
	MaxConnections int
}

// WSConn is a connection as seen by the handler: typed messages in and out.
type WSConn[In, Out any] struct {
	c        *ws.Conn
	strict   bool
	validate func(*In) []Violation
	rid, tid string // request and trace id of the upgrade request, for envelopes
}

// Recv blocks for the next message from the client. It returns a *ws.CloseError
// when the client closes the connection (ws.IsNormalClose says whether that was
// a normal goodbye), ErrWSBadMessage when the message is not an In, and a
// VALIDATION_FAILED error when it breaks In's rules.
func (c *WSConn[In, Out]) Recv(ctx context.Context) (In, error) {
	var in In
	_, data, err := c.c.ReadMessage(ctx)
	if err != nil {
		return in, err
	}
	switch p := any(&in).(type) {
	case *string:
		*p = string(data)
		return in, nil
	case *[]byte:
		*p = data
		return in, nil
	}
	dec := json.NewDecoder(bytesReader(data))
	if c.strict {
		dec.DisallowUnknownFields()
	}
	if err := dec.Decode(&in); err != nil {
		return in, ErrWSBadMessage.Wrap(err)
	}
	if c.validate != nil {
		if bad := c.validate(&in); len(bad) > 0 {
			return in, errs.Unprocessable("VALIDATION_FAILED", "message validation failed").With("violations", bad)
		}
	}
	return in, nil
}

// Send writes a message to the client: a success envelope whose data is out
// (an Out of []byte is sent as a raw binary frame).
func (c *WSConn[In, Out]) Send(ctx context.Context, out Out) error {
	if v, ok := any(out).([]byte); ok {
		return c.c.WriteMessage(ctx, ws.Binary, v)
	}
	if _, err := json.Marshal(out); err != nil {
		return fmt.Errorf("web: encoding a websocket message: %w", err)
	}
	return c.c.WriteMessage(ctx, ws.Text, marshalEnvelope(StatusSuccess, CodeOK, "", c.rid, c.tid, out))
}

// SendError writes err to the client as a failure envelope and keeps the
// connection open, for a handler that answers a bad message and carries on
// (see IsWSMessageProblem). Errors that are not *errs.Error are sent as the
// generic INTERNAL failure.
func (c *WSConn[In, Out]) SendError(ctx context.Context, err error) error {
	return c.c.WriteMessage(ctx, ws.Text, failureMessage(err, c.rid, c.tid))
}

func failureMessage(err error, rid, tid string) []byte {
	e := errs.From(err)
	return marshalEnvelope(StatusFailure, e.Code, e.Message, rid, tid, errorData(e))
}

// Close starts the close handshake with a status code and reason. Returning
// from Run closes the connection too; use Close to choose the code first.
func (c *WSConn[In, Out]) Close(code int, reason string) error { return c.c.Close(code, reason) }

// Subprotocol is the negotiated subprotocol ("" if none).
func (c *WSConn[In, Out]) Subprotocol() string { return c.c.Subprotocol() }

// RemoteAddr is the client's address.
func (c *WSConn[In, Out]) RemoteAddr() net.Addr { return c.c.RemoteAddr() }

// WebSocket registers a typed WebSocket endpoint (GET).
func WebSocket[Req, In, Out any](r *Router, path string, e WSEndpoint[Req, In, Out]) {
	where := "GET " + r.prefix + path
	if e.Run == nil {
		panic(fmt.Sprintf("web: %s: WSEndpoint.Run is nil", where))
	}
	var validate func(*In) []Violation
	switch any(*new(In)).(type) {
	case string, []byte:
	default:
		node, err := compileValue(reflect.TypeFor[In](), nil, false, map[reflect.Type]bool{})
		if err != nil {
			panic(fmt.Sprintf("web: %s: message type %s: %v", where, reflect.TypeFor[In](), err))
		}
		if node != nil {
			validate = func(v *In) []Violation {
				var out []Violation
				node(reflect.ValueOf(v).Elem(), "", "body", &out)
				return out
			}
		}
	}
	core := r.core
	slots := newSlots(streamLimit(e.MaxConnections))
	opts := ws.AcceptOptions{
		Options:      ws.Options{MaxMessageBytes: e.MaxMessageBytes, PingInterval: e.PingInterval, WriteTimeout: e.WriteTimeout},
		Origins:      e.Origins,
		Subprotocols: e.Subprotocols,
	}
	register(r, http.MethodGet, path, Endpoint[Req, wsResponse]{
		Name: e.Name, Summary: e.Summary, Description: e.Description, Tags: e.Tags,
		Responses: e.Responses, Fails: e.Fails, Auth: e.Auth, Public: e.Public, Deprecated: e.Deprecated, Since: e.Since,
		Hidden: e.Hidden, Middleware: e.Middleware,
		Run: func(_ context.Context, in Req) (wsResponse, error) {
			release, err := slots.acquire()
			if err != nil {
				return wsResponse{}, err
			}
			return wsResponse{core: core, opts: opts, release: release, session: func(ctx context.Context, c *ws.Conn) error {
				rid, tid := graft.RequestID(ctx), graft.TraceID(ctx)
				return e.Run(ctx, in, &WSConn[In, Out]{c: c, strict: e.StrictJSON, validate: validate, rid: rid, tid: tid})
			}}, nil
		},
	}, func(rt *Route) {
		if rt.plan != nil && rt.plan.bodyField >= 0 {
			panic(fmt.Sprintf("web: %s: a WebSocket request cannot have a Body (the upgrade is a GET)", where))
		}
		rt.Status, rt.Res = http.StatusSwitchingProtocols, emptyType
		rt.Stream = &StreamSpec{Kind: "websocket", Event: reflect.TypeFor[Out](), Receive: reflect.TypeFor[In]()}
	})
}

type wsResponse struct {
	core    *routerCore
	release func() // gives the connection slot back
	opts    ws.AcceptOptions
	session func(ctx context.Context, c *ws.Conn) error
}

// Respond implements Responder: upgrade, run the session, close properly.
func (s wsResponse) Respond(w http.ResponseWriter, r *http.Request) error {
	defer s.release()
	conn, err := ws.Accept(w, r, s.opts)
	if err != nil {
		var he *ws.HandshakeError
		if errors.As(err, &he) {
			return errs.New("WEBSOCKET_HANDSHAKE", he.Msg, he.Status, 3)
		}
		return err
	}
	s.core.streams.Add(1)
	defer s.core.streams.Done()
	ctx, cancel := context.WithCancel(context.WithoutCancel(r.Context())) // the request context is not the session's
	defer cancel()
	go func() {
		select {
		case <-s.core.closing:
			_ = conn.Close(ws.CloseGoingAway, "server shutting down")
		case <-conn.Done():
		}
	}()
	err = s.session(ctx, conn)
	s.finish(ctx, conn, err, graft.RequestID(ctx), graft.TraceID(ctx))
	return nil
}

func (s wsResponse) logger() *slog.Logger {
	if s.core.log != nil {
		return s.core.log
	}
	return slog.Default()
}

// peerGone reports whether err means the connection dropped under the
// session: the stream ended mid-frame, or the peer reset or closed it.
func peerGone(err error) bool {
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, net.ErrClosed) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE)
}

// finish closes the connection with a code that says why the session ended,
// after sending a failure envelope when it ended in an error.
func (s wsResponse) finish(ctx context.Context, conn *ws.Conn, err error, rid, tid string) {
	code, reason := ws.CloseNormal, ""
	var wc WSClose
	var ee *errs.Error
	failed := false
	switch {
	case err == nil:
	case errors.As(err, new(*ws.CloseError)), errors.Is(err, ws.ErrClosed):
		return // the peer ended it, or it is already closed
	case peerGone(err):
		// The peer dropped the connection without a close handshake (1006,
		// abnormal closure): its doing, not a server fault, and there is
		// nobody left to send anything to.
		s.logger().DebugContext(ctx, "websocket peer went away", "error", err)
		return
	case errors.As(err, &wc):
		code, reason = wc.Code, wc.Reason
	case errors.Is(err, ErrWSBadMessage):
		code, reason, failed = ws.CloseInvalidPayload, "invalid message", true
	case errors.Is(err, context.Canceled):
		code, reason = ws.CloseGoingAway, "going away"
	case errors.As(err, &ee) && ee.HTTPStatus >= 400 && ee.HTTPStatus < 500:
		code, reason, failed = ws.ClosePolicyViolation, ee.Message, true
	default:
		code, reason, failed = ws.CloseInternalError, "internal error", true
		s.logger().ErrorContext(ctx, "websocket session failed", "error", err)
	}
	if failed {
		wctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		_ = conn.WriteMessage(wctx, ws.Text, failureMessage(err, rid, tid))
		cancel()
	}
	_ = conn.Close(code, reason)
	// Wait (briefly) for the peer's close so the handshake completes cleanly.
	dctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	for {
		if _, _, rerr := conn.ReadMessage(dctx); rerr != nil {
			return
		}
	}
}
