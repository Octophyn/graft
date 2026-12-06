package web

import (
	"context"
	"errors"
	"net/http"

	"github.com/Octophyn/graft/errs"
)

// WriteError renders err as a failure envelope (see Envelope) with the error's
// HTTP status. Errors that are not *errs.Error become a generic 500 so
// internals never leak, unless an ErrorMapper claims them. The cause of a
// server error (5xx) is kept for AccessLog, which logs it as "error".
//
// When the response has already started (a stream that failed half way)
// nothing is written: the status line is gone and anything more would corrupt
// the body. Typed endpoints abort the connection in that case.
func WriteError(w http.ResponseWriter, r *http.Request, err error) {
	if started, _ := responseStarted(w); started {
		return
	}
	var tooBig *http.MaxBytesError
	if errors.As(err, &tooBig) {
		err = errs.New("PAYLOAD_TOO_LARGE", "request body too large", http.StatusRequestEntityTooLarge, 3)
	}
	if errors.Is(err, context.DeadlineExceeded) && !errors.As(err, new(*errs.Error)) {
		err = errs.Timeout("TIMEOUT", "request timed out")
	}
	if errors.Is(err, context.Canceled) && r.Context().Err() != nil && !errors.As(err, new(*errs.Error)) {
		// The caller went away: not a server fault, so not a 500.
		err = errs.New("CLIENT_CLOSED_REQUEST", "the client closed the request", 499, 1)
	}
	var hdr interface{ Headers() http.Header }
	if errors.As(err, &hdr) { // e.g. WWW-Authenticate on 401, Retry-After on 429
		for k, v := range hdr.Headers() {
			w.Header()[k] = v
		}
	}
	var e *errs.Error
	if !errors.As(err, &e) {
		if m, ok := mapError(r, err); ok {
			e = completeMapped(m)
		} else {
			e = errs.From(err)
		}
	}
	status := e.HTTPStatus
	if status < 400 || status > 599 {
		status = http.StatusInternalServerError
	}
	if status >= 500 {
		recordCause(w, err) // the envelope says "internal error"; the access log says why
	}
	if writeFailureIn(w, r, status, e.Code, e.Message, errorData(e)) {
		return
	}
	writeEnvelope(w, r, status, StatusFailure, e.Code, e.Message, errorData(e))
}

// completeMapped fills in what an ErrorMapper left out.
func completeMapped(e *errs.Error) *errs.Error {
	c := *e
	if c.HTTPStatus < 400 || c.HTTPStatus > 599 {
		c.HTTPStatus = http.StatusInternalServerError
	}
	if c.Code == "" {
		c.Code = "ERROR"
	}
	if c.Message == "" {
		c.Message = statusMsg(c.HTTPStatus)
	}
	return &c
}

// responseStarted reports whether the status line has been sent, as far as a
// statusWriter in the writer chain knows; known is false when there is none.
func responseStarted(w http.ResponseWriter) (started, known bool) {
	for w != nil {
		if sw, ok := w.(*statusWriter); ok {
			return sw.wrote, true
		}
		u, ok := w.(interface{ Unwrap() http.ResponseWriter })
		if !ok {
			return false, false
		}
		w = u.Unwrap()
	}
	return false, false
}

// envelopeErrors returns a writer that turns any error response a foreign
// handler writes (http.FileServer, http.ServeContent, net/http/pprof, a plain
// handler mounted with Router.Handle) into a failure envelope: a status of 400
// or more, unless the handler already answers JSON, has its body replaced.
// Success responses pass through untouched.
func envelopeErrors(w http.ResponseWriter, r *http.Request) *errorRewriter {
	return &errorRewriter{ResponseWriter: w, r: r}
}

type errorRewriter struct {
	http.ResponseWriter
	r         *http.Request
	wrote     bool
	swallowed bool // the foreign body is being discarded
}

func (e *errorRewriter) WriteHeader(code int) {
	if e.wrote {
		return
	}
	e.wrote = true
	if code >= 400 && !isJSON(e.Header().Get("Content-Type")) {
		e.swallowed = true
		h := e.Header()
		h.Del("Content-Length")
		h.Del("Content-Encoding")
		h.Del("Content-Disposition")
		h.Del("Content-Range")
		writeEnvelope(e.ResponseWriter, e.r, code, StatusFailure, statusCode(code), statusMsg(code), nil)
		return
	}
	e.ResponseWriter.WriteHeader(code)
}

func (e *errorRewriter) Write(b []byte) (int, error) {
	if !e.wrote {
		e.WriteHeader(http.StatusOK)
	}
	if e.swallowed {
		return len(b), nil
	}
	return e.ResponseWriter.Write(b)
}

func (e *errorRewriter) Flush() {
	if e.swallowed {
		return
	}
	if f, ok := e.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (e *errorRewriter) Unwrap() http.ResponseWriter { return e.ResponseWriter }

func isJSON(ct string) bool {
	return len(ct) >= len(jsonMediaType) && ct[:len(jsonMediaType)] == jsonMediaType
}

// envelopeHandler wraps a foreign handler with envelopeErrors.
func envelopeHandler(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.ServeHTTP(envelopeErrors(w, r), r)
	})
}

// EnvelopeErrors wraps a plain http.Handler so that any error response it
// writes (status 400 or more, in a format other than JSON) becomes a failure
// envelope with the status's standard code, e.g. 404 NOT_FOUND. Use it for
// third-party handlers whose errors would otherwise be plain text.
func EnvelopeErrors(h http.Handler) http.Handler { return envelopeHandler(h) }
