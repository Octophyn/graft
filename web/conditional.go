package web

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strings"

	"github.com/Octophyn/graft/errs"
)

// Conditional requests (RFC 9110, section 13): ETags let a client cache a
// response and ask "has it changed?" (If-None-Match, answered 304 Not
// Modified), and let a writer say which version it means to change (If-Match,
// answered 412 Precondition Failed when someone else changed it first).
// See Endpoint.ETag, Endpoint.AutoETag and Endpoint.RequireIfMatch (and
// Cached, for one response). The tag helpers are in response_decor.go.

// ErrPreconditionFailed is the answer when a write's If-Match does not match
// the current version of the resource: someone else changed it after the
// client read it. Return it from an endpoint that checks IfMatch.
var ErrPreconditionFailed = errs.New("PRECONDITION_FAILED", "the resource has changed since it was read; read it again and retry", http.StatusPreconditionFailed, 9)

// ErrPreconditionRequired answers a request to an endpoint with RequireIfMatch
// that sent no If-Match header.
var ErrPreconditionRequired = errs.New("PRECONDITION_REQUIRED", "this request must name the version it changes (If-Match)", http.StatusPreconditionRequired, 9)

type ifMatchKey struct{}

// IfMatch reports whether the request's If-Match header allows changing the
// resource whose current ETag is current (with or without its quotes). present
// is false when the request sent no If-Match. The comparison is strong: a weak
// tag (W/"...") never matches, and "*" matches any current version.
//
//	note, _ := repo.FindByID(ctx, id)
//	if ok, present := web.IfMatch(ctx, note.Version); present && !ok {
//	    return Note{}, web.ErrPreconditionFailed
//	}
func IfMatch(ctx context.Context, current string) (match, present bool) {
	header, _ := ctx.Value(ifMatchKey{}).(string)
	if header == "" {
		return false, false
	}
	want := quoteETag(current)
	for _, tag := range strings.Split(header, ",") {
		tag = strings.TrimSpace(tag)
		if tag == "*" || (tag == want && !strings.HasPrefix(tag, "W/")) {
			return true, true
		}
	}
	return false, true
}

// autoETag is a weak ETag over the encoded response data (not the envelope,
// whose request id differs on every request).
func autoETag(data any) (string, error) {
	jw := jsonPool.Get().(*jsonWriter)
	jw.buf.Reset()
	defer func() {
		if jw.buf.Cap() <= 64<<10 {
			jsonPool.Put(jw)
		}
	}()
	if f, ok := encoderFor(data); ok {
		if err := f(&jw.buf, data); err != nil {
			return "", err
		}
	} else if err := jw.enc.Encode(data); err != nil {
		return "", err
	}
	sum := sha256.Sum256(bytes.TrimSuffix(jw.buf.Bytes(), []byte("\n")))
	return `W/"` + hex.EncodeToString(sum[:12]) + `"`, nil
}
