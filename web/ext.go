package web

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/errs"
)

// This file holds the extension points of the response pipeline:
//
//   - encoders choose the wire format of plain response bodies by the Accept
//     header (Router.RegisterEncoder);
//   - filters adjust every plain response just before it is written
//     (Router.UseFilter);
//   - error mappers turn your own error types into *errs.Error, so they render
//     as a failure envelope with your code and status (Router.UseErrorMapper).
//
// Filters and encoders apply to plain bodies (a Res that is not a Responder).
// A Responder owns its response and is not passed through them; wrap it in
// middleware instead. Errors are always the JSON failure envelope.

// Encoder writes a response body in one media type.
type Encoder interface {
	Encode(w io.Writer, v any) error
}

// EncoderFunc adapts a function to an Encoder.
type EncoderFunc func(w io.Writer, v any) error

// Encode implements Encoder.
func (f EncoderFunc) Encode(w io.Writer, v any) error { return f(w, v) }

// ResponseMeta is a plain response about to be written, as seen by a
// ResponseFilter. Body is the envelope's data, Msg its message.
type ResponseMeta struct {
	Status int         // the status that will be sent
	Header http.Header // the response headers; changes take effect
	Body   any         // the value that will be encoded as the envelope's data; may be replaced
	Msg    string      // the envelope's message; may be replaced
}

// ResponseFilter adjusts a plain response before it is written: add headers,
// change the status, replace or mask the body. Returning an error sends that
// error as a failure envelope instead. Filters run in registration order.
type ResponseFilter func(r *http.Request, m *ResponseMeta) error

type encoderEntry struct {
	mediaType string
	enc       Encoder
}

// extensions is an immutable snapshot, replaced wholesale on registration so
// requests read it without locking.
type extensions struct {
	encoders []encoderEntry
	filters  []ResponseFilter
	mappers  []ErrorMapper
}

// RegisterEncoder adds a wire format for plain response bodies, chosen by the
// request's Accept header. The encoder receives the whole response envelope (an
// Envelope[any] whose Data is the endpoint's value), so every format carries
// the same fields. JSON (application/json) is always available and is
// the answer when Accept is missing or accepts anything. When Accept lists
// only types that are neither JSON nor registered, the answer is 406
// NOT_ACCEPTABLE. Registering an already registered media type replaces it.
//
// Register before serving; it is safe to call at any time but the router
// applies it to requests that start afterwards.
func (r *Router) RegisterEncoder(mediaType string, e Encoder) {
	mt, _, err := mime.ParseMediaType(mediaType)
	if err != nil || e == nil || !strings.Contains(mt, "/") || strings.ContainsAny(mt, "*") {
		panic(fmt.Sprintf("web: RegisterEncoder(%q): need a concrete media type and an encoder", mediaType))
	}
	r.core.updateExt(func(x *extensions) {
		for i := range x.encoders {
			if x.encoders[i].mediaType == mt {
				x.encoders[i].enc = e
				return
			}
		}
		x.encoders = append(x.encoders, encoderEntry{mt, e})
	})
}

// UseFilter adds a ResponseFilter for plain responses on every route of the
// router (groups share it).
func (r *Router) UseFilter(f ResponseFilter) {
	if f == nil {
		panic("web: UseFilter(nil)")
	}
	r.core.updateExt(func(x *extensions) { x.filters = append(x.filters, f) })
}

func (c *routerCore) updateExt(change func(*extensions)) {
	c.extMu.Lock()
	defer c.extMu.Unlock()
	next := &extensions{}
	if cur := c.ext.Load(); cur != nil {
		next.encoders = append([]encoderEntry(nil), cur.encoders...)
		next.filters = append([]ResponseFilter(nil), cur.filters...)
		next.mappers = append([]ErrorMapper(nil), cur.mappers...)
	}
	change(next)
	c.ext.Store(next)
}

// writeBody is the final step for a plain response body.
func (c *routerCore) writeBody(w http.ResponseWriter, r *http.Request, status int, msg string, v any) {
	x := c.ext.Load()
	if x == nil {
		writeJSON(w, r, status, msg, v)
		return
	}
	x.write(w, r, status, msg, v)
}

const jsonMediaType = "application/json"

func (x *extensions) write(w http.ResponseWriter, r *http.Request, status int, msg string, v any) {
	if len(x.filters) > 0 {
		m := ResponseMeta{Status: status, Header: w.Header(), Body: v, Msg: msg}
		for _, f := range x.filters {
			if err := f(r, &m); err != nil {
				WriteError(w, r, err)
				return
			}
		}
		status, v, msg = m.Status, m.Body, m.Msg
	}
	if len(x.encoders) == 0 {
		writeJSON(w, r, status, msg, v)
		return
	}
	w.Header().Add("Vary", "Accept")
	offers := make([]string, 0, len(x.encoders)+1)
	offers = append(offers, jsonMediaType)
	for _, e := range x.encoders {
		offers = append(offers, e.mediaType)
	}
	chosen, ok := negotiate(r.Header.Get("Accept"), offers)
	if !ok {
		WriteError(w, r, errs.New("NOT_ACCEPTABLE", "none of the requested media types is available", http.StatusNotAcceptable, 3).
			With("available", offers))
		return
	}
	if chosen == jsonMediaType {
		writeJSON(w, r, status, msg, v)
		return
	}
	var enc Encoder
	for _, e := range x.encoders {
		if e.mediaType == chosen {
			enc = e.enc
		}
	}
	ctx := r.Context()
	env := Envelope[any]{Status: StatusSuccess, Msg: msg, Code: CodeOK, RequestID: graft.RequestID(ctx), TraceID: graft.TraceID(ctx), Data: v}
	if status >= 400 {
		env.Status, env.Code = StatusFailure, statusCode(status)
	}
	var buf bytes.Buffer
	if err := enc.Encode(&buf, env); err != nil {
		WriteError(w, r, errs.Internal(fmt.Errorf("encode %s response: %w", chosen, err)))
		return
	}
	h := w.Header()
	h.Set("Content-Type", chosen)
	h.Set("Content-Length", strconv.Itoa(buf.Len()))
	w.WriteHeader(status)
	_, _ = w.Write(buf.Bytes())
}

// negotiate picks the best of offers for an Accept header (RFC 9110 section
// 12.5.1): the highest quality wins, then the most specific range, then the
// earliest offer. A missing header accepts everything.
func negotiate(accept string, offers []string) (string, bool) {
	if strings.TrimSpace(accept) == "" {
		return offers[0], true
	}
	type rng struct {
		typ, sub string
		q        float64
	}
	var ranges []rng
	for _, part := range strings.Split(accept, ",") {
		mt, params, err := mime.ParseMediaType(strings.TrimSpace(part))
		if err != nil {
			continue
		}
		typ, sub, _ := strings.Cut(mt, "/")
		q := 1.0
		if qs, ok := params["q"]; ok {
			if f, err := strconv.ParseFloat(qs, 64); err == nil && f >= 0 && f <= 1 {
				q = f
			} else {
				continue
			}
		}
		ranges = append(ranges, rng{typ, sub, q})
	}
	best, bestQ, bestSpec := "", 0.0, -1
	for _, offer := range offers {
		ot, os, _ := strings.Cut(offer, "/")
		q, spec := -1.0, -1
		for _, rg := range ranges {
			s := -1
			switch {
			case rg.typ == ot && rg.sub == os:
				s = 2
			case rg.typ == ot && rg.sub == "*":
				s = 1
			case rg.typ == "*" && rg.sub == "*":
				s = 0
			}
			if s > spec { // the most specific matching range decides this offer's quality
				q, spec = rg.q, s
			}
		}
		if q <= 0 {
			continue
		}
		if q > bestQ || (q == bestQ && spec > bestSpec) {
			best, bestQ, bestSpec = offer, q, spec
		}
	}
	return best, best != ""
}

// ---- error mappers

// ErrorMapper turns an error of your own (a repository sentinel, a validation
// library's error) into an *errs.Error, which is rendered as the failure
// envelope. Return false to leave the error to the next mapper. Errors that are
// already *errs.Error are not mapped. A status outside 400-599 becomes 500, an
// empty Code becomes ERROR and an empty Message the status text. The Message
// and Details are sent to the client as they are: never copy err.Error() into
// them unless it is safe to show.
type ErrorMapper func(err error) (*errs.Error, bool)

// UseErrorMapper adds a mapper consulted by WriteError for every request this
// router serves (groups share it), so errors returned from handlers and
// middleware render the way you define. Mappers run in registration order and
// the first match wins. Register while wiring the application, before it serves.
//
// The mappers travel with the request (its context), so WriteError called
// anywhere below the router sees them; a router with no mappers adds nothing
// to a request.
func (r *Router) UseErrorMapper(m ErrorMapper) {
	if m == nil {
		panic("web: UseErrorMapper(nil)")
	}
	r.core.updateExt(func(x *extensions) { x.mappers = append(x.mappers, m) })
}

// mappersKey carries a router's extensions snapshot in a request's context
// when it has error mappers.
type mappersKey struct{}

// withMappers returns req with the router's mappers attached, or req itself
// when the router has none (the common case costs nothing).
func (c *routerCore) withMappers(req *http.Request) *http.Request {
	x := c.ext.Load()
	if x == nil || len(x.mappers) == 0 {
		return req
	}
	return req.WithContext(context.WithValue(req.Context(), mappersKey{}, x))
}

// mapError runs the mappers of the router serving r; ok is false when none matched.
func mapError(r *http.Request, err error) (*errs.Error, bool) {
	if r == nil {
		return nil, false
	}
	x, _ := r.Context().Value(mappersKey{}).(*extensions)
	if x == nil {
		return nil, false
	}
	for _, m := range x.mappers {
		if e, ok := m(err); ok && e != nil {
			return e, true
		}
	}
	return nil, false
}
