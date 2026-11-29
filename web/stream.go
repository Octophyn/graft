package web

import (
	"bytes"
	"context"
	"errors"
	"reflect"
	"sync"
	"sync/atomic"

	"github.com/Octophyn/graft/errs"
)

// StreamSpec describes a long-lived endpoint for the API descriptor.
//
// Experimental: part of Route.
type StreamSpec struct {
	Kind    string       // "sse" or "websocket"
	Event   reflect.Type // sse: the event type; websocket: what the server sends
	Receive reflect.Type // websocket: what the client sends
}

func (c *routerCore) beginClosing() { c.closeOnce.Do(func() { close(c.closing) }) }

// waitStreams waits for every stream and session to finish, or ctx to end.
func (c *routerCore) waitStreams(ctx context.Context) error {
	done := make(chan struct{})
	go func() { c.streams.Wait(); close(done) }()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return errors.New("web: streams or WebSocket sessions were still open at the shutdown deadline")
	}
}

// Closing returns a channel that is closed when the server begins shutting
// down. Handlers that run for a long time (outside SSE and WebSocket endpoints,
// which are ended for you) can select on it to finish promptly.
func (r *Router) Closing() <-chan struct{} { return r.core.closing }

func bytesReader(b []byte) *bytes.Reader { return bytes.NewReader(b) }

// ErrTooManyConnections is the refusal when an endpoint's MaxConnections is reached.
var ErrTooManyConnections = errs.Unavailable("TOO_MANY_CONNECTIONS", "too many open connections to this endpoint; retry shortly")

// defaultMaxConnections is the per-endpoint limit of open SSE streams or
// WebSocket connections when MaxConnections is 0.
const defaultMaxConnections = 1000

// streamLimit resolves an endpoint's MaxConnections: 0 is the default, a
// negative value no limit.
func streamLimit(n int) int {
	switch {
	case n == 0:
		return defaultMaxConnections
	case n < 0:
		return 0
	}
	return n
}

// slots counts open connections against a limit.
type slots struct {
	max int
	n   atomic.Int64
}

func newSlots(max int) *slots { return &slots{max: max} }

func (s *slots) acquire() (release func(), err error) {
	if s.max <= 0 {
		return func() {}, nil
	}
	if s.n.Add(1) > int64(s.max) {
		s.n.Add(-1)
		return nil, ErrTooManyConnections
	}
	var once sync.Once
	return func() { once.Do(func() { s.n.Add(-1) }) }, nil
}
