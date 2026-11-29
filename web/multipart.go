package web

import (
	"bufio"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"strconv"
	"time"

	"github.com/Octophyn/graft/errs"
)

// Multipart is a streamed multipart/form-data request body. Unlike Form, which
// reads the whole body (to memory and temporary files) before the handler runs,
// Multipart hands the handler each part as it arrives, so a file can be copied
// to its destination, hashed or parsed while it is still being uploaded, and
// nothing is buffered beyond a few kilobytes.
//
//	type UploadReq struct {
//	    Bucket web.Path[string]
//	    Body   web.Multipart
//	}
//
//	Run: func(ctx context.Context, in UploadReq) (Res, error) {
//	    for {
//	        p, err := in.Body.Next()
//	        if err == io.EOF {
//	            break
//	        }
//	        if err != nil {
//	            return Res{}, err // 400 MALFORMED_FORM, 413 over the limit, ...
//	        }
//	        if p.IsFile() {
//	            _, err = io.Copy(dst, p) // straight to storage, chunk by chunk
//	        }
//	        ...
//	    }
//	}
//
// Parts must be read in order: Next discards whatever is left of the previous
// part. A request with a Multipart body has no other body field; path, query,
// header and cookie parameters are bound and validated as usual before the
// handler runs, and the body is never touched until the handler reads it. A
// Content-Type other than multipart/form-data is refused with 415 before the
// handler runs.
//
// Limits: Endpoint.MaxBodyBytes (or the server-wide limit) still caps the whole
// body; raise it to the largest upload you accept. At most 1000 parts are read
// (more is a 400 TOO_MANY_PARTS). While the handler reads the body, the server's
// read timeout (server.read_timeout) becomes an idle timeout: the upload may take
// as long as it needs as long as the client keeps sending, and the response
// still gets the full write timeout once the body is done. The handler's own
// deadline (Endpoint.Timeout, server.request_timeout) is not extended: set
// Endpoint.Timeout for long uploads.
type Multipart struct{ s *partStream }

func (Multipart) graftInput() inputKind { return inStream }

// maxStreamParts bounds the parts of a streamed body (net/http's multipart
// parser has the same default for buffered forms).
const maxStreamParts = 1000

// Next returns the next part. It returns io.EOF after the last one. Errors are
// framework errors the handler can return as they are: 400 MALFORMED_FORM for a
// broken body, 400 TOO_MANY_PARTS, and 413 when the body limit is reached.
func (m Multipart) Next() (*Part, error) {
	if m.s == nil {
		return nil, io.EOF
	}
	return m.s.next()
}

type partStream struct {
	mr  *multipart.Reader // nil for an empty body
	cur *Part
	n   int
	err error // sticky
}

func (s *partStream) next() (*Part, error) {
	if s.err != nil {
		return nil, s.err
	}
	if s.mr == nil {
		s.err = io.EOF
		return nil, io.EOF
	}
	if s.cur != nil {
		s.cur.done = true
	}
	p, err := s.mr.NextPart()
	if err != nil {
		s.err = streamError(err)
		return nil, s.err
	}
	if s.n++; s.n > maxStreamParts {
		_ = p.Close()
		s.err = errs.BadRequest("TOO_MANY_PARTS", "the multipart body has more than "+strconv.Itoa(maxStreamParts)+" parts")
		return nil, s.err
	}
	s.cur = &Part{p: p, br: bufio.NewReaderSize(p, 512)}
	return s.cur, nil
}

// Part is one part of a streamed multipart body: a form field or a file. It is
// an io.Reader over the part's content, valid until the next call to Next.
//
// FileName and ContentType are what the client claimed: treat them as
// untrusted. Use DetectedContentType, not ContentType, to decide what the bytes
// are.
type Part struct {
	p    *multipart.Part
	br   *bufio.Reader
	done bool
}

// Read reads the part's content. It returns io.EOF at the end of the part, and
// an error once Next has moved past it.
func (p *Part) Read(b []byte) (int, error) {
	if p.done {
		return 0, errors.New("web: part read after Multipart.Next moved past it")
	}
	n, err := p.br.Read(b)
	if err != nil && err != io.EOF {
		err = streamError(err)
	}
	return n, err
}

// FormName is the part's form field name.
func (p *Part) FormName() string { return p.p.FormName() }

// IsFile reports whether the part is a file (it was sent with a file name).
func (p *Part) IsFile() bool {
	_, params, err := mime.ParseMediaType(p.p.Header.Get("Content-Disposition"))
	if err != nil {
		return false
	}
	_, ok := params["filename"]
	return ok
}

// FileName is the client's file name reduced as for Upload.Name. It is "" for
// a form field, and when no usable name was sent.
func (p *Part) FileName() string {
	if !p.IsFile() {
		return ""
	}
	return safeFileName(p.p.FileName())
}

// ContentType is the media type the client declared for the part.
func (p *Part) ContentType() string { return p.p.Header.Get("Content-Type") }

// Header returns the part's MIME headers.
func (p *Part) Header() textproto.MIMEHeader { return p.p.Header }

// DetectedContentType sniffs the media type from the first 512 bytes
// (http.DetectContentType) without consuming them: reading the part afterwards
// still starts at its first byte.
func (p *Part) DetectedContentType() (string, error) {
	if p.done {
		return "", errors.New("web: part read after Multipart.Next moved past it")
	}
	b, err := p.br.Peek(512)
	if err != nil && err != io.EOF && !errors.Is(err, bufio.ErrBufferFull) {
		return "", streamError(err)
	}
	return http.DetectContentType(b), nil
}

// Value reads the whole part as a string, for form fields. A part longer than
// max bytes is a 400 INVALID_PARAMETER rather than being read into memory.
func (p *Part) Value(max int64) (string, error) {
	b, err := io.ReadAll(io.LimitReader(p, max+1))
	if err != nil {
		return "", err
	}
	if int64(len(b)) > max {
		return "", errs.BadRequest("INVALID_PARAMETER", "invalid form fields").With("violations", []Violation{
			{Field: p.FormName(), In: "body", Rule: "maxlen", Message: "must be at most " + strconv.FormatInt(max, 10) + " bytes"}})
	}
	return string(b), nil
}

func streamError(err error) error {
	if err == io.EOF {
		return io.EOF
	}
	var tooBig *http.MaxBytesError
	if errors.As(err, &tooBig) {
		return err // WriteError renders 413
	}
	if errors.Is(err, io.ErrUnexpectedEOF) {
		return errs.BadRequest("MALFORMED_FORM", "the form body is malformed: unexpected end of body")
	}
	return formError(err)
}

// streamBody marks the body of a request to a Multipart endpoint with what
// binding it needs (the response writer for deadlines, the router's timeouts),
// so generated binders, whose signature has only the request, can bind it too.
// The request is not cloned.
type streamBody struct {
	io.ReadCloser
	core *routerCore
	w    http.ResponseWriter
}

// prepareStream marks r's body for bindStream.
func prepareStream(core *routerCore, w http.ResponseWriter, r *http.Request) {
	if r.Body != nil && r.Body != http.NoBody {
		r.Body = &streamBody{ReadCloser: r.Body, core: core, w: w}
	}
}

// bindStream checks the content type and prepares the part reader. It reads
// nothing from the body.
func bindStream(r *http.Request) (Multipart, error) {
	if r.Body == nil || r.Body == http.NoBody {
		return Multipart{&partStream{}}, nil
	}
	mt, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mt != "multipart/form-data" {
		return Multipart{}, errs.New("UNSUPPORTED_MEDIA_TYPE", "Content-Type must be multipart/form-data",
			http.StatusUnsupportedMediaType, 3)
	}
	if params["boundary"] == "" {
		return Multipart{}, errs.BadRequest("MALFORMED_FORM", "the form body is malformed: no multipart boundary")
	}
	var body io.Reader = r.Body
	var d *deadlines
	if sb, ok := r.Body.(*streamBody); ok && sb.core.readTimeout > 0 {
		d = &deadlines{rc: http.NewResponseController(sb.w), idle: sb.core.readTimeout, write: sb.core.writeTimeout}
		body = &deadlineReader{r: sb.ReadCloser, d: d}
	}
	return Multipart{&partStream{mr: multipart.NewReader(body, params["boundary"])}}, nil
}

// deadlines turns the connection's read timeout into an idle timeout while a
// streamed body is read: each read pushes the read deadline idle further out,
// and the write deadline far enough that the response still gets the full
// write timeout after the last read.
type deadlines struct {
	rc          *http.ResponseController
	idle, write time.Duration
	last        time.Time
	off         bool // the connection does not support deadlines
}

func (d *deadlines) extend() {
	if d.off {
		return
	}
	now := time.Now()
	if now.Sub(d.last) < d.idle/4 {
		return // a quarter of the window is plenty of slack; setting a deadline is not free
	}
	d.last = now
	if err := d.rc.SetReadDeadline(now.Add(d.idle)); err != nil {
		d.off = true
		return
	}
	if d.write > 0 {
		_ = d.rc.SetWriteDeadline(now.Add(d.idle + d.write))
	}
}

type deadlineReader struct {
	r io.Reader
	d *deadlines
}

func (b *deadlineReader) Read(p []byte) (int, error) {
	b.d.extend()
	return b.r.Read(p)
}

// BindMultipart prepares a streamed multipart body; it reads nothing.
//
// Internal: support for code generated by graft generate; not part of the stable API. Regenerate after upgrading.
func BindMultipart(r *http.Request, dst *Multipart) error {
	m, err := bindStream(r)
	if err != nil {
		return err
	}
	*dst = m
	return nil
}
