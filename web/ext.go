package web

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"reflect"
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
//   - decoders read request bodies in other media types than JSON, by the
//     Content-Type header (Router.RegisterDecoder, Router.RegisterFormat).
//
// Filters and encoders apply to plain bodies (a Res that is not a Responder).
// A Responder owns its response and is not passed through them; wrap it in
// middleware instead. A failure envelope is written in a registered format
// when the client accepts it, and as JSON otherwise.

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

// Decoder reads a request body in one media type into v (a pointer to the
// endpoint's body value). strict is the endpoint's StrictJSON: reject fields
// the type does not have, where the format can tell.
//
// Experimental: request decoders may change in a minor release.
type Decoder interface {
	Decode(r io.Reader, v any, strict bool) error
}

// Format is a wire format both ways: response bodies (the whole envelope, as
// for an Encoder) and request bodies. See Router.RegisterFormat.
//
// Experimental: request decoders may change in a minor release.
type Format interface {
	MediaType() string
	Encoder
	Decoder
}

// TypedFormat is implemented by an Encoder, Decoder or Format that handles
// only some types (protobuf: generated messages). A format is offered for an
// endpoint only when it handles the endpoint's response (or body) type, so a
// client asking for it elsewhere gets 406 (or 415) rather than a broken body.
//
// Experimental: request decoders may change in a minor release.
type TypedFormat interface {
	Handles(t reflect.Type) bool
}

func handles(f any, t reflect.Type) bool {
	tf, ok := f.(TypedFormat)
	return !ok || t == nil || tf.Handles(t)
}

type decoderEntry struct {
	mediaType string
	dec       Decoder
}

// extensions is an immutable snapshot, replaced wholesale on registration so
// requests read it without locking.
type extensions struct {
	decoders []decoderEntry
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

// RegisterDecoder adds a wire format for request bodies, chosen by the
// request's Content-Type. JSON is always accepted; a body in a media type
// that is neither JSON nor registered (or whose decoder does not handle the
// endpoint's body type, see TypedFormat) is refused with 415
// UNSUPPORTED_MEDIA_TYPE. The body limit (server.max_body_bytes, MaxBodyBytes)
// and validation apply as for JSON.
//
// Experimental: request decoders may change in a minor release.
func (r *Router) RegisterDecoder(mediaType string, d Decoder) {
	mt, _, err := mime.ParseMediaType(mediaType)
	if err != nil || d == nil || !strings.Contains(mt, "/") || strings.ContainsAny(mt, "*") || mt == jsonMediaType {
		panic(fmt.Sprintf("web: RegisterDecoder(%q): need a concrete media type other than JSON, and a decoder", mediaType))
	}
	r.core.updateExt(func(x *extensions) {
		for i := range x.decoders {
			if x.decoders[i].mediaType == mt {
				x.decoders[i].dec = d
				return
			}
		}
		x.decoders = append(x.decoders, decoderEntry{mt, d})
	})
}

// RegisterFormat registers f for both directions: response bodies by Accept
// (RegisterEncoder) and request bodies by Content-Type (RegisterDecoder).
// Failure envelopes use it too, when the client accepts it.
//
// Experimental: request decoders may change in a minor release.
func (r *Router) RegisterFormat(f Format) {
	if f == nil {
		panic("web: RegisterFormat(nil)")
	}
	r.RegisterEncoder(f.MediaType(), f)
	r.RegisterDecoder(f.MediaType(), f)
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
		next.decoders = append([]decoderEntry(nil), cur.decoders...)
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
	var vt reflect.Type
	if v != nil {
		vt = reflect.TypeOf(v)
	}
	for _, e := range x.encoders {
		if handles(e.enc, vt) {
			offers = append(offers, e.mediaType)
		}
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
// when it has error mappers, decoders or encoders.
type mappersKey struct{}

// withMappers returns req with the router's mappers attached, or req itself
// when the router has none (the common case costs nothing).
func (c *routerCore) withMappers(req *http.Request) *http.Request {
	x := c.ext.Load()
	if x == nil || len(x.mappers)+len(x.decoders)+len(x.encoders) == 0 {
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

// extOf is the extensions snapshot of the router serving r, or nil.
func extOf(r *http.Request) *extensions {
	if r == nil {
		return nil
	}
	x, _ := r.Context().Value(mappersKey{}).(*extensions)
	return x
}

// writeFailureIn writes a failure envelope in a registered format the client
// accepts (and prefers to JSON); false leaves it to the JSON writer.
func writeFailureIn(w http.ResponseWriter, r *http.Request, status int, code, msg string, data any) bool {
	x := extOf(r)
	if x == nil || len(x.encoders) == 0 {
		return false
	}
	// The answer depends on Accept whichever format is chosen, so a shared
	// cache must not serve this failure to a client asking for another one.
	w.Header().Add("Vary", "Accept")
	accept := r.Header.Get("Accept")
	if accept == "" {
		return false
	}
	offers := make([]string, 0, len(x.encoders)+1)
	offers = append(offers, jsonMediaType)
	for _, e := range x.encoders {
		offers = append(offers, e.mediaType)
	}
	chosen, ok := negotiate(accept, offers)
	if !ok || chosen == jsonMediaType {
		return false
	}
	var enc Encoder
	for _, e := range x.encoders {
		if e.mediaType == chosen {
			enc = e.enc
		}
	}
	ctx := r.Context()
	env := Envelope[any]{Status: StatusFailure, Msg: msg, Code: code, RequestID: graft.RequestID(ctx), TraceID: graft.TraceID(ctx), Data: data}
	var buf bytes.Buffer
	if err := enc.Encode(&buf, env); err != nil {
		return false // the JSON envelope always works
	}
	h := w.Header()
	h.Set("Content-Type", chosen)
	h.Set("Content-Length", strconv.Itoa(buf.Len()))
	w.WriteHeader(status)
	_, _ = w.Write(buf.Bytes())
	return true
}

// decodeOther reads a body whose Content-Type is not JSON with a registered
// decoder; ok is false when none is registered for mt and dst's type.
func decodeOther(r *http.Request, mt string, dst any, strict bool) (err error, ok bool) {
	x := extOf(r)
	if x == nil {
		return nil, false
	}
	t := reflect.TypeOf(dst).Elem()
	for _, d := range x.decoders {
		if d.mediaType != mt || !handles(d.dec, t) {
			continue
		}
		if err := d.dec.Decode(r.Body, dst, strict); err != nil {
			var tooBig *http.MaxBytesError
			var e *errs.Error
			switch {
			case errors.As(err, &tooBig), errors.As(err, &e):
				return err, true
			}
			return errs.BadRequest("INVALID_BODY", "invalid "+mt+" request body: "+err.Error()), true
		}
		return nil, true
	}
	return nil, false
}

// acceptedBodyTypes lists the media types an endpoint with body type t reads.
func (x *extensions) acceptedBodyTypes(t reflect.Type) []string {
	out := []string{jsonMediaType}
	if x == nil {
		return out
	}
	for _, d := range x.decoders {
		if handles(d.dec, t) {
			out = append(out, d.mediaType)
		}
	}
	return out
}
