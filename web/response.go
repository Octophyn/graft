package web

import (
	"encoding/csv"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"iter"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/Octophyn/graft/errs"
)

// This file is the built-in response vocabulary. An endpoint returns one of
// these as its Res type when it needs more than "200 plus a JSON body": a
// chosen status, a Location header, a redirect, a file, CSV, a stream.
// Every type implements Responder (so the handler never touches the
// ResponseWriter) and Describer (so the API descriptor and Graft Docs show the
// real status and content type). JSON bodies are the data of the response
// envelope (see Envelope); the Msg fields set the envelope's message.
// Files, CSV, text, HTML, XML, raw bytes and streams are written as they are.
//
//	web.Post(api, "/users", web.Endpoint[CreateUser, web.Created[User]]{
//	    Run: func(ctx context.Context, in CreateUser) (web.Created[User], error) {
//	        u, err := svc.Create(ctx, in)
//	        return web.Created[User]{Body: u, Location: "/users/" + u.ID}, err
//	    },
//	})

// ResponseInfo documents one response of a Responder type. See Describer.
type ResponseInfo struct {
	Status      int          // HTTP status
	ContentType string       // empty means application/json
	Type        reflect.Type // body type for the docs; nil means no body
	Description string
}

// Describer is implemented by a response type that knows how it appears in the
// API descriptor. Endpoint.Status, when set, overrides the documented success
// status: types whose status is chosen per call (Redirect, WithStatus, Raw,
// Stream) use it to document the one the endpoint returns. ResponseDocs must work on the zero value of the type and
// must not depend on request data. The first entry is the success response;
// further entries are documented as extra responses.
type Describer interface {
	ResponseDocs() []ResponseInfo
}

var (
	describerType = reflect.TypeFor[Describer]()
	bytesType     = reflect.TypeFor[[]byte]()
	stringType    = reflect.TypeFor[string]()
)

// describeResponse returns the documented responses of a Res type, or nil
// when it does not implement Describer.
func describeResponse(t reflect.Type) []ResponseInfo {
	if !t.Implements(describerType) {
		return nil
	}
	v := reflect.New(deref(t))
	if t.Kind() != reflect.Pointer {
		v = v.Elem()
	}
	d, _ := v.Interface().(Describer)
	if d == nil {
		return nil
	}
	return d.ResponseDocs()
}

// bodyInfo documents a JSON (or nested Describer) body of type T.
func bodyInfo[T any](status int, desc string) ResponseInfo {
	t := reflect.TypeFor[T]()
	if inner := describeResponse(t); len(inner) > 0 {
		info := inner[0]
		info.Status, info.Description = status, desc
		return info
	}
	info := ResponseInfo{Status: status, Description: desc}
	if t != emptyType {
		info.Type = t
	}
	return info
}

// ---- status helpers

// Created is a 201 response with an optional Location header.
type Created[T any] struct {
	Body     T
	Location string // URL of the new resource
	Msg      string // the envelope's message, e.g. "user created"
}

// Respond implements Responder.
func (c Created[T]) Respond(w http.ResponseWriter, r *http.Request) error {
	if c.Location != "" {
		w.Header().Set("Location", c.Location)
	}
	return writeBody(w, r, http.StatusCreated, c.Msg, c.Body)
}

// ResponseDocs implements Describer.
func (Created[T]) ResponseDocs() []ResponseInfo {
	return []ResponseInfo{bodyInfo[T](http.StatusCreated, "created; the Location header points to the new resource")}
}

// Accepted is a 202 response for work that continues after the response,
// with an optional Content-Location pointing at a status resource.
type Accepted[T any] struct {
	Body      T
	StatusURL string // where the client can poll for the outcome
	Msg       string // the envelope's message
}

// Respond implements Responder.
func (a Accepted[T]) Respond(w http.ResponseWriter, r *http.Request) error {
	if a.StatusURL != "" {
		w.Header().Set("Content-Location", a.StatusURL)
	}
	return writeBody(w, r, http.StatusAccepted, a.Msg, a.Body)
}

// ResponseDocs implements Describer.
func (Accepted[T]) ResponseDocs() []ResponseInfo {
	return []ResponseInfo{bodyInfo[T](http.StatusAccepted, "accepted; processing continues after the response")}
}

// NoContent is a success with nothing to return: 200 with null data, so the
// client still gets the envelope (use web.Empty as Res when it is always so).
type NoContent struct {
	Msg string // the envelope's message, e.g. "user deleted"
}

// Respond implements Responder.
func (n NoContent) Respond(w http.ResponseWriter, r *http.Request) error {
	writeJSON(w, r, http.StatusOK, n.Msg, nil)
	return nil
}

// ResponseDocs implements Describer.
func (NoContent) ResponseDocs() []ResponseInfo {
	return []ResponseInfo{{Status: http.StatusOK, Description: "success; data is null"}}
}

// WithStatus is a JSON body with a status chosen at runtime. The docs show 200
// unless you set Endpoint.Status, and other statuses it may return can be
// documented with Responses.
type WithStatus[T any] struct {
	Status int // 200-599; 0 means 200
	Body   T
	Msg    string // the envelope's message
}

// Respond implements Responder.
func (s WithStatus[T]) Respond(w http.ResponseWriter, r *http.Request) error {
	code, err := finalStatus("web.WithStatus", s.Status)
	if err != nil {
		return err
	}
	return writeBody(w, r, code, s.Msg, s.Body)
}

// ResponseDocs implements Describer.
func (WithStatus[T]) ResponseDocs() []ResponseInfo {
	return []ResponseInfo{bodyInfo[T](http.StatusOK, "the status is chosen per request")}
}

// writeBody writes v as the envelope's data; web.Empty is null data.
func writeBody(w http.ResponseWriter, r *http.Request, status int, msg string, v any) error {
	if _, ok := v.(Empty); ok {
		v = nil
	}
	writeJSON(w, r, status, msg, v)
	return nil
}

// ---- redirects

// Redirect sends the client to URL. Status defaults to 302; use one of the
// constructors for the others. The URL is written as given: never build it
// from unvalidated input (open redirect). The docs show 302; set
// Endpoint.Status (e.g. 303 for SeeOther) to document the status you return.
// The body is a success envelope whose data is {"location": URL}.
type Redirect struct {
	URL    string
	Status int // a 3xx status other than 304; 0 means 302
}

// Found is a 302 redirect.
func Found(url string) Redirect { return Redirect{url, http.StatusFound} }

// SeeOther is a 303 redirect: fetch the target with GET, typical after a POST.
func SeeOther(url string) Redirect { return Redirect{url, http.StatusSeeOther} }

// MovedPermanently is a 301 redirect.
func MovedPermanently(url string) Redirect { return Redirect{url, http.StatusMovedPermanently} }

// TemporaryRedirect is a 307 redirect that keeps the method and body.
func TemporaryRedirect(url string) Redirect { return Redirect{url, http.StatusTemporaryRedirect} }

// PermanentRedirect is a 308 redirect that keeps the method and body.
func PermanentRedirect(url string) Redirect { return Redirect{url, http.StatusPermanentRedirect} }

// Respond implements Responder.
func (d Redirect) Respond(w http.ResponseWriter, r *http.Request) error {
	code := d.Status
	if code == 0 {
		code = http.StatusFound
	}
	if code < 300 || code > 399 || code == http.StatusNotModified {
		return errs.Internal(fmt.Errorf("web.Redirect: %d is not a redirect status", code))
	}
	if d.URL == "" {
		return errs.Internal(errors.New("web.Redirect: empty URL"))
	}
	w.Header().Set("Location", d.URL)
	writeJSON(w, r, code, "", RedirectData{d.URL})
	return nil
}

// RedirectData is the data of a redirect's envelope.
type RedirectData struct {
	Location string `json:"location"` // the URL of the Location header
}

// ResponseDocs implements Describer.
func (Redirect) ResponseDocs() []ResponseInfo {
	return []ResponseInfo{{Status: http.StatusFound, Type: reflect.TypeFor[RedirectData](), Description: "redirect; see the Location header"}}
}

// ---- other content types

// Text is a text/plain response.
type Text string

// Respond implements Responder.
func (t Text) Respond(w http.ResponseWriter, _ *http.Request) error {
	return writeString(w, "text/plain; charset=utf-8", string(t))
}

// ResponseDocs implements Describer.
func (Text) ResponseDocs() []ResponseInfo {
	return []ResponseInfo{{Status: 200, ContentType: "text/plain", Type: stringType}}
}

// HTML is a text/html response. The content is written as is: escape
// anything that came from users.
type HTML string

// Respond implements Responder.
func (h HTML) Respond(w http.ResponseWriter, _ *http.Request) error {
	return writeString(w, "text/html; charset=utf-8", string(h))
}

// ResponseDocs implements Describer.
func (HTML) ResponseDocs() []ResponseInfo {
	return []ResponseInfo{{Status: 200, ContentType: "text/html", Type: stringType}}
}

func writeString(w http.ResponseWriter, contentType, s string) error {
	w.Header().Set("Content-Type", contentType)
	_, _ = io.WriteString(w, s) // a failed write means the client is gone
	return nil
}

// XML encodes Body with encoding/xml, preceded by the XML declaration.
type XML[T any] struct {
	Body T
}

// Respond implements Responder.
func (x XML[T]) Respond(w http.ResponseWriter, _ *http.Request) error {
	out, err := xml.Marshal(x.Body)
	if err != nil {
		return errs.Internal(fmt.Errorf("encode xml response: %w", err))
	}
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	if _, err = io.WriteString(w, xml.Header); err == nil {
		_, _ = w.Write(out)
	}
	return nil // a failed write means the client is gone
}

// ResponseDocs implements Describer.
func (XML[T]) ResponseDocs() []ResponseInfo {
	info := bodyInfo[T](200, "")
	info.ContentType = "application/xml"
	return []ResponseInfo{info}
}

// Raw is a response with a body and content type you supply.
type Raw struct {
	Status      int // 200-599; 0 means 200
	ContentType string
	Body        []byte
}

// Respond implements Responder.
func (b Raw) Respond(w http.ResponseWriter, _ *http.Request) error {
	code, err := finalStatus("web.Raw", b.Status)
	if err != nil {
		return err
	}
	if b.ContentType != "" {
		w.Header().Set("Content-Type", b.ContentType)
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(b.Body)))
	w.WriteHeader(code)
	_, _ = w.Write(b.Body) // a failed write means the client is gone
	return nil
}

// ResponseDocs implements Describer.
func (Raw) ResponseDocs() []ResponseInfo {
	return []ResponseInfo{{Status: 200, ContentType: "application/octet-stream", Type: bytesType}}
}

// Stream copies Body to the client as it is read, with a content type you
// supply. If Body is an io.Closer it is closed afterwards. Use it for large or
// generated payloads; for files prefer File, which supports ranges and caching.
// If reading Body fails after the response has started the connection is
// aborted, so the client sees a broken transfer rather than a truncated file.
type Stream struct {
	Status      int // 200-599; 0 means 200
	ContentType string
	Body        io.Reader
}

// Respond implements Responder.
func (s Stream) Respond(w http.ResponseWriter, _ *http.Request) error {
	if s.Body == nil {
		return errs.Internal(errors.New("web.Stream: nil Body"))
	}
	code, err := finalStatus("web.Stream", s.Status)
	if err != nil {
		return err
	}
	if c, ok := s.Body.(io.Closer); ok {
		defer c.Close()
	}
	if s.ContentType != "" {
		w.Header().Set("Content-Type", s.ContentType)
	}
	w.WriteHeader(code)
	if _, err := io.Copy(w, s.Body); err != nil {
		panic(http.ErrAbortHandler) // the status is sent: nothing honest can follow
	}
	return nil
}

// ResponseDocs implements Describer.
func (Stream) ResponseDocs() []ResponseInfo {
	return []ResponseInfo{{Status: 200, ContentType: "application/octet-stream", Type: bytesType}}
}

// finalStatus is a response's status: 0 means 200, and anything outside
// 200-599 is a programming error reported as a 500 before a byte is written.
func finalStatus(who string, c int) (int, error) {
	if c == 0 {
		return http.StatusOK, nil
	}
	if c < 200 || c > 599 {
		return 0, errs.Internal(fmt.Errorf("%s: invalid status %d", who, c))
	}
	return c, nil
}

// CSV is a text/csv response built from in-memory rows. Filename, when set,
// makes it a download. Cells that start with = + - @ are written as given:
// prefix them yourself if the file will be opened in a spreadsheet and the
// content is untrusted.
type CSV struct {
	Filename string
	Header   []string
	Rows     [][]string
}

// Respond implements Responder.
func (c CSV) Respond(w http.ResponseWriter, _ *http.Request) error {
	cw := startCSV(w, c.Filename, c.Header)
	_ = cw.WriteAll(c.Rows) // a failed write means the client is gone
	return nil
}

// ResponseDocs implements Describer.
func (CSV) ResponseDocs() []ResponseInfo {
	return []ResponseInfo{{Status: 200, ContentType: "text/csv", Type: stringType}}
}

// CSVStream is CSV for large results: rows are written as the sequence yields
// them. An error yielded after the first row cannot change the status (it is
// already sent); the connection is aborted so the client sees a truncated
// response rather than a complete-looking one.
type CSVStream struct {
	Filename string
	Header   []string
	Rows     iter.Seq2[[]string, error]
}

// Respond implements Responder.
func (c CSVStream) Respond(w http.ResponseWriter, _ *http.Request) error {
	if c.Rows == nil {
		return errs.Internal(errors.New("web.CSVStream: nil Rows"))
	}
	cw := startCSV(w, c.Filename, c.Header)
	for row, err := range c.Rows {
		if err != nil {
			cw.Flush()
			panic(http.ErrAbortHandler)
		}
		if err := cw.Write(row); err != nil {
			return nil // the client is gone
		}
	}
	cw.Flush()
	return nil
}

// ResponseDocs implements Describer.
func (CSVStream) ResponseDocs() []ResponseInfo { return CSV{}.ResponseDocs() }

func startCSV(w http.ResponseWriter, filename string, header []string) *csv.Writer {
	h := w.Header()
	h.Set("Content-Type", "text/csv; charset=utf-8")
	if filename != "" {
		h.Set("Content-Disposition", contentDisposition("attachment", filename))
	}
	cw := csv.NewWriter(w)
	if len(header) > 0 {
		_ = cw.Write(header)
	}
	return cw
}

// ---- files

// File serves a file or any io.ReadSeeker with Range, If-Modified-Since and
// ETag handling (http.ServeContent). Set Path or Content, not both.
//
// Path is opened on the server's file system: never build it from request
// input without validating it. Name is the download name and is sanitized
// (directories and control characters removed) before it reaches the header.
type File struct {
	Path        string        // file to serve; opened and closed for you
	Content     io.ReadSeeker // alternative to Path; closed afterwards if it is an io.Closer
	Name        string        // download name; defaults to the base name of Path
	ContentType string        // defaults to a guess from Name's extension, then sniffing
	ModTime     time.Time     // for Last-Modified; taken from the file when Path is set
	ETag        string        // entity tag, e.g. `"v3"` or `W/"v3"`; quotes are added when missing
	Inline      bool          // show in the browser instead of downloading
}

// Respond implements Responder.
func (f File) Respond(w http.ResponseWriter, r *http.Request) error {
	content, name, mod := f.Content, f.Name, f.ModTime
	switch {
	case f.Path != "" && f.Content != nil:
		return errs.Internal(errors.New("web.File: set Path or Content, not both"))
	case f.Path != "":
		fh, err := os.Open(f.Path)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return errs.NotFound("FILE_NOT_FOUND", "file not found")
			}
			return errs.Internal(fmt.Errorf("web.File: %w", err))
		}
		defer fh.Close()
		st, err := fh.Stat()
		if err != nil || st.IsDir() {
			return errs.NotFound("FILE_NOT_FOUND", "file not found")
		}
		content = fh
		if mod.IsZero() {
			mod = st.ModTime()
		}
		if name == "" {
			name = filepath.Base(f.Path)
		}
	case f.Content != nil:
		if c, ok := f.Content.(io.Closer); ok {
			defer c.Close()
		}
	default:
		return errs.Internal(errors.New("web.File: neither Path nor Content set"))
	}
	h := w.Header()
	if f.ContentType != "" {
		h.Set("Content-Type", f.ContentType)
	}
	if f.ETag != "" {
		h.Set("ETag", quoteETag(f.ETag))
	}
	if name != "" {
		kind := "attachment"
		if f.Inline {
			kind = "inline"
		}
		h.Set("Content-Disposition", contentDisposition(kind, name))
	}
	// ServeContent answers range and precondition failures (412, 416) itself,
	// as plain text: turn those into failure envelopes.
	http.ServeContent(envelopeErrors(w, r), r, name, mod, content)
	return nil
}

// ResponseDocs implements Describer.
func (File) ResponseDocs() []ResponseInfo {
	return []ResponseInfo{
		{Status: 200, ContentType: "application/octet-stream", Type: bytesType, Description: "the file; Range requests are supported"},
		{Status: 404, Description: "no such file"},
	}
}

// contentDisposition builds a Content-Disposition value with a safe filename:
// no directories, no control characters, non-ASCII encoded per RFC 6266.
func contentDisposition(kind, name string) string {
	name = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, strings.ReplaceAll(name, "\\", "/"))
	name = filepath.Base(filepath.FromSlash(name))
	if name == "." || name == string(filepath.Separator) || name == "" {
		return kind
	}
	if v := mime.FormatMediaType(kind, map[string]string{"filename": name}); v != "" {
		return v
	}
	return kind
}
