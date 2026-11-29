package web

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"unicode/utf8"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/errs"
)

// Every JSON response Graft writes, success or failure, has the same shape:
//
//	{
//	  "status":     "success" | "failure",
//	  "msg":        "email already registered",
//	  "code":       "OK" | "EMAIL_TAKEN",
//	  "request_id": "r-123",
//	  "trace_id":   "4bf92f35...",
//	  "data":       <the endpoint's value> | <error data> | null
//	}
//
// The HTTP status line still carries the real status (201, 404, 422, 500...).
// On success data is the endpoint's response value; on failure it is the
// error's details: the list of violations for validation errors, the error's
// Details map otherwise, or null. Every key is always present.
//
// Bodies that are not JSON (files, CSV, text, HTML, XML, raw bytes, streams)
// are written as they are; their errors still use the envelope.

// Envelope status values.
const (
	StatusSuccess = "success"
	StatusFailure = "failure"
)

// CodeOK is the code of every successful response.
const CodeOK = "OK"

// Envelope is the body of every JSON response: see the package documentation
// of the response format above. Decode a response into Envelope[T] to read it
// as a client; T is the endpoint's response type on success.
type Envelope[T any] struct {
	Status    string `json:"status"`
	Msg       string `json:"msg"`
	Code      string `json:"code"`
	RequestID string `json:"request_id"`
	TraceID   string `json:"trace_id"`
	Data      T      `json:"data"`
}

// WriteData writes data as a success envelope with the given HTTP status, for
// plain http.Handlers that answer JSON outside a typed endpoint.
func WriteData(w http.ResponseWriter, r *http.Request, status int, data any) {
	writeEnvelope(w, r, status, StatusSuccess, CodeOK, "", data)
}

// WriteEnvelope writes e with the given HTTP status. Empty fields are filled
// in: Status from the HTTP status (failure from 400), Code (OK, or the
// standard code of the status), and the request and trace ids from the
// request context.
func WriteEnvelope(w http.ResponseWriter, r *http.Request, httpStatus int, e Envelope[any]) {
	if e.Status == "" {
		e.Status = StatusSuccess
		if httpStatus >= 400 {
			e.Status = StatusFailure
		}
	}
	if e.Code == "" {
		e.Code = CodeOK
		if httpStatus >= 400 {
			e.Code = statusCode(httpStatus)
		}
	}
	ctx := r.Context()
	if e.RequestID == "" {
		e.RequestID = graft.RequestID(ctx)
	}
	if e.TraceID == "" {
		e.TraceID = graft.TraceID(ctx)
	}
	writeEnvelopeIDs(w, r, httpStatus, e.Status, e.Code, e.Msg, e.RequestID, e.TraceID, e.Data)
}

// writeEnvelope is the one place JSON responses are written.
func writeEnvelope(w http.ResponseWriter, r *http.Request, httpStatus int, status, code, msg string, data any) {
	ctx := r.Context()
	writeEnvelopeIDs(w, r, httpStatus, status, code, msg, graft.RequestID(ctx), graft.TraceID(ctx), data)
}

func writeEnvelopeIDs(w http.ResponseWriter, r *http.Request, httpStatus int, status, code, msg, rid, tid string, data any) {
	jw := jsonPool.Get().(*jsonWriter)
	jw.buf.Reset()
	defer func() {
		if jw.buf.Cap() <= 64<<10 { // don't pin huge buffers
			jsonPool.Put(jw)
		}
	}()
	if err := appendEnvelope(&jw.buf, jw.enc, status, code, msg, rid, tid, data); err != nil {
		// The value cannot be encoded: answer with an encodable failure instead.
		jw.buf.Reset()
		e := errs.Internal(fmt.Errorf("encode response: %w", err))
		_ = appendEnvelope(&jw.buf, jw.enc, StatusFailure, e.Code, e.Message, rid, tid, nil)
		httpStatus = http.StatusInternalServerError
	}
	h := w.Header()
	h["Content-Type"] = jsonContentType
	if httpStatus == http.StatusNoContent || httpStatus == http.StatusNotModified || httpStatus < 200 {
		w.WriteHeader(httpStatus) // a status that cannot carry a body
		return
	}
	if n := jw.buf.Len(); n >= contentLengthFrom {
		h.Set("Content-Length", strconv.Itoa(n))
	}
	w.WriteHeader(httpStatus)
	_, _ = w.Write(jw.buf.Bytes())
}

// appendEnvelope encodes an envelope into buf without boxing it in a struct, so
// a response costs no more allocations than encoding data alone.
func appendEnvelope(buf *bytes.Buffer, enc *json.Encoder, status, code, msg, rid, tid string, data any) error {
	buf.WriteString(`{"status":`)
	appendJSONString(buf, status)
	buf.WriteString(`,"msg":`)
	appendJSONString(buf, msg)
	buf.WriteString(`,"code":`)
	appendJSONString(buf, code)
	buf.WriteString(`,"request_id":`)
	appendJSONString(buf, rid)
	buf.WriteString(`,"trace_id":`)
	appendJSONString(buf, tid)
	buf.WriteString(`,"data":`)
	if data == nil {
		buf.WriteString("null")
	} else {
		if err := enc.Encode(data); err != nil {
			return err
		}
		buf.Truncate(buf.Len() - 1) // Encode ends with a newline
	}
	buf.WriteString("}\n")
	return nil
}

// marshalEnvelope returns an envelope as bytes (no trailing newline), for
// messages that are not HTTP responses: SSE events and WebSocket messages.
func marshalEnvelope(status, code, msg, rid, tid string, data any) []byte {
	jw := jsonPool.Get().(*jsonWriter)
	jw.buf.Reset()
	defer func() {
		if jw.buf.Cap() <= 64<<10 {
			jsonPool.Put(jw)
		}
	}()
	if err := appendEnvelope(&jw.buf, jw.enc, status, code, msg, rid, tid, data); err != nil {
		jw.buf.Reset()
		e := errs.Internal(err)
		_ = appendEnvelope(&jw.buf, jw.enc, StatusFailure, "ENCODE_FAILED", e.Message, rid, tid, nil)
	}
	b := jw.buf.Bytes()
	return append([]byte(nil), b[:len(b)-1]...)
}

// appendJSONString writes s as a JSON string, escaped the way encoding/json
// does with HTML escaping off (invalid UTF-8 becomes U+FFFD).
func appendJSONString(buf *bytes.Buffer, s string) {
	const hex = "0123456789abcdef"
	buf.WriteByte('"')
	start := 0
	for i := 0; i < len(s); {
		c := s[i]
		if c < utf8.RuneSelf {
			if c >= 0x20 && c != '"' && c != '\\' {
				i++
				continue
			}
			buf.WriteString(s[start:i])
			switch c {
			case '"', '\\':
				buf.WriteByte('\\')
				buf.WriteByte(c)
			case '\n':
				buf.WriteString(`\n`)
			case '\r':
				buf.WriteString(`\r`)
			case '\t':
				buf.WriteString(`\t`)
			default:
				buf.WriteString(`\u00`)
				buf.WriteByte(hex[c>>4])
				buf.WriteByte(hex[c&0xf])
			}
			i++
			start = i
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			buf.WriteString(s[start:i])
			buf.WriteString(`�`)
			i += size
			start = i
			continue
		}
		if r == ' ' || r == ' ' {
			buf.WriteString(s[start:i])
			buf.WriteString(`\u202`)
			buf.WriteByte(hex[r&0xf])
			i += size
			start = i
			continue
		}
		i += size
	}
	buf.WriteString(s[start:])
	buf.WriteByte('"')
}

// errorData is the data of a failure envelope: the violations of a validation
// error, otherwise the error's details (nil when it has none).
func errorData(e *errs.Error) any {
	if v, ok := e.Details["violations"]; ok {
		return v
	}
	if len(e.Details) == 0 {
		return nil
	}
	return e.Details
}

// statusCode is the code used for a failure that carries no code of its own
// (an error written by a plain handler, net/http or a library): the status
// text in upper snake case, e.g. 416 -> RANGE_NOT_SATISFIABLE.
func statusCode(status int) string {
	t := http.StatusText(status)
	if t == "" {
		if status >= 500 {
			return "INTERNAL"
		}
		return "ERROR"
	}
	b := make([]byte, 0, len(t))
	for i := 0; i < len(t); i++ {
		c := t[i]
		switch {
		case c >= 'a' && c <= 'z':
			b = append(b, c-'a'+'A')
		case c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
			b = append(b, c)
		case len(b) > 0 && b[len(b)-1] != '_':
			b = append(b, '_')
		}
	}
	for len(b) > 0 && b[len(b)-1] == '_' {
		b = b[:len(b)-1]
	}
	return string(b)
}

// statusMsg is the message for such a failure: the status text in lower case.
func statusMsg(status int) string {
	t := http.StatusText(status)
	if t == "" {
		return "error"
	}
	b := []byte(t)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c - 'A' + 'a'
		}
	}
	return string(b)
}
