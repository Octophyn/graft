package web

import (
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"reflect"
	"strings"
	"unicode"

	"github.com/Octophyn/graft/errs"
)

// Form is a form request body: multipart/form-data (with file uploads) or
// application/x-www-form-urlencoded. T is a struct; each exported field is one
// form field, named in snake_case like a query parameter (Title -> title,
// ContentType -> content_type), or by its `json` tag when it has one.
//
//	type UploadReq struct {
//	    Form web.Form[Upload]
//	}
//	type Upload struct {
//	    Title string
//	    Tags  []string   // repeated or comma-separated
//	    Cover web.Upload   // one file
//	    Pages []web.Upload // several files under one name
//	}
//
// Supported field types are the scalar types and slices that query parameters
// accept, pointers to them (optional), web.Upload, *web.Upload and []web.Upload.
// Rules declared in T's Fields() method (Required, Range, MaxLen...) apply as
// for a JSON body. A form field that is sent but not valid is a 400
// INVALID_PARAMETER with one violation per field; rule failures are 422.
//
// The body limit for an endpoint with a Form is Endpoint.MaxBodyBytes (the
// server-wide limit, 1 MiB by default, otherwise): raise it for uploads. Up to
// 8 MiB of a multipart body is held in memory, the rest spills to temporary
// files that are removed when the request finishes. For very large uploads, or
// to process a file while it arrives, use a streamed Multipart body instead.
//
// `graft generate` emits plain-Go binding for forms like any other body.
type Form[T any] struct{ Value T }

func (Form[T]) graftInput() inputKind { return inForm }

// Upload is one uploaded file. The zero Upload means none was sent.
//
// Name and ContentType are what the client claimed: treat them as untrusted.
// Never use Name as a path; use DetectedContentType, not ContentType, to decide
// what the bytes are.
type Upload struct{ h *multipart.FileHeader }

// Present reports whether a file was uploaded.
func (f Upload) Present() bool { return f.h != nil }

// Name is the client's file name reduced to its last path element, with
// control characters and surrounding spaces removed. It is "" when no usable
// name was sent (never "." or ".."), and may still be surprising: do not use it
// as a path.
func (f Upload) Name() string {
	if f.h == nil {
		return ""
	}
	return safeFileName(f.h.Filename)
}

// safeFileName reduces a client file name to its last path element, without
// control characters or surrounding spaces. It is "" when nothing usable is
// left, including for "." and "..", so it can never name a directory.
func safeFileName(raw string) string {
	name := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, raw)
	name = strings.ReplaceAll(name, "\\", "/")
	if i := strings.LastIndex(name, "/"); i >= 0 {
		name = name[i+1:]
	}
	name = strings.TrimSpace(name)
	if name == "." || name == ".." {
		return ""
	}
	return name
}

// Size is the number of bytes uploaded.
func (f Upload) Size() int64 {
	if f.h == nil {
		return 0
	}
	return f.h.Size
}

// ContentType is the media type the client declared for the part.
func (f Upload) ContentType() string {
	if f.h == nil {
		return ""
	}
	return f.h.Header.Get("Content-Type")
}

// Header returns the part's MIME headers.
func (f Upload) Header() textproto.MIMEHeader {
	if f.h == nil {
		return nil
	}
	return f.h.Header
}

// Open opens the file for reading. The caller must close it.
func (f Upload) Open() (io.ReadCloser, error) {
	if f.h == nil {
		return nil, errors.New("web: no file was uploaded")
	}
	return f.h.Open()
}

// DetectedContentType sniffs the media type from the first 512 bytes
// (http.DetectContentType). It is what the bytes look like, whatever the
// client said.
func (f Upload) DetectedContentType() (string, error) {
	rc, err := f.Open()
	if err != nil {
		return "", err
	}
	defer rc.Close()
	buf := make([]byte, 512)
	n, err := io.ReadFull(rc, buf)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		return "", err
	}
	return http.DetectContentType(buf[:n]), nil
}

// formMemory is how much of a multipart body is kept in memory.
const formMemory = 8 << 20

var (
	uploadType      = reflect.TypeFor[Upload]()
	uploadSliceType = reflect.TypeFor[[]Upload]()
	uploadPtrType   = reflect.TypeFor[*Upload]()
)

type formField struct {
	index int
	name  string
	file  bool // Upload, *Upload or []Upload
	set   func(reflect.Value, []string) error
}

type formPlan struct{ fields []formField }

// compileForm checks the form struct type once, at registration.
func compileForm(t reflect.Type) (*formPlan, error) {
	if t.Kind() != reflect.Struct {
		return nil, fmt.Errorf("web.Form[%s]: the type must be a struct", t)
	}
	p := &formPlan{}
	seen := map[string]bool{}
	for i := range t.NumField() {
		f := t.Field(i)
		if !f.IsExported() {
			return nil, fmt.Errorf("%s.%s: form types may only contain exported fields", t, f.Name)
		}
		name := formFieldName(f)
		if name == "" {
			continue
		}
		if seen[name] {
			return nil, fmt.Errorf("%s: two fields are named %q in the form", t, name)
		}
		seen[name] = true
		ff := formField{index: i, name: name}
		switch f.Type {
		case uploadType, uploadPtrType, uploadSliceType:
			ff.file = true
		default:
			set, err := makeSetter(f.Type)
			if err != nil {
				return nil, fmt.Errorf("%s.%s: %w (form fields are scalars, slices of scalars and web.Upload)", t, f.Name, err)
			}
			ff.set = set
		}
		p.fields = append(p.fields, ff)
	}
	return p, nil
}

// formFieldName is a form field's name on the wire: its json tag, else its Go
// name in snake_case; "" for a field tagged json:"-".
func formFieldName(f reflect.StructField) string {
	switch j := strings.Split(f.Tag.Get("json"), ",")[0]; j {
	case "-":
		return ""
	case "":
		return snakeCase(f.Name)
	default:
		return j
	}
}

// decode fills dst (a settable struct value) from the request body.
func (p *formPlan) decode(r *http.Request, dst reflect.Value) error {
	if ok, err := ParseFormBody(r); !ok || err != nil {
		return err
	}
	var bad []Violation
	for _, f := range p.fields {
		fv := dst.Field(f.index)
		if f.file {
			switch fv.Type() {
			case uploadSliceType:
				if files := FormUploads(r, f.name); files != nil {
					fv.Set(reflect.ValueOf(files))
				}
			case uploadPtrType:
				if u, ok := FormUpload(r, f.name, &bad); ok {
					fv.Set(reflect.ValueOf(&u))
				}
			default:
				if u, ok := FormUpload(r, f.name, &bad); ok {
					fv.Set(reflect.ValueOf(u))
				}
			}
			continue
		}
		vals := r.PostForm[f.name]
		if len(vals) == 0 || len(vals) == 1 && vals[0] == "" {
			continue
		}
		if err := f.set(fv, vals); err != nil {
			bad = append(bad, Violation{Field: f.name, In: "body", Rule: "type", Message: err.Error()})
		}
	}
	if len(bad) > 0 {
		return BadForm(bad)
	}
	return nil
}

// ParseFormBody parses a multipart or urlencoded form body into r.PostForm and
// r.MultipartForm. ok is false when there is no body (nothing to bind; required
// fields are reported by validation).
//
// Internal: support for code generated by graft generate (and the reflective
// binder, so both behave the same); not part of the stable API. Regenerate after upgrading.
func ParseFormBody(r *http.Request) (ok bool, err error) {
	if r.Body == nil || r.Body == http.NoBody {
		return false, nil
	}
	mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	switch {
	case err == nil && mt == "multipart/form-data":
		if err := r.ParseMultipartForm(formMemory); err != nil {
			return false, formError(err)
		}
	case err == nil && mt == "application/x-www-form-urlencoded":
		if err := r.ParseForm(); err != nil {
			return false, formError(err)
		}
	default:
		return false, errs.New("UNSUPPORTED_MEDIA_TYPE", "Content-Type must be multipart/form-data or application/x-www-form-urlencoded",
			http.StatusUnsupportedMediaType, 3)
	}
	return true, nil
}

// FormUploads returns the files sent under name, or nil.
//
// Internal: support for code generated by graft generate; not part of the stable API. Regenerate after upgrading.
func FormUploads(r *http.Request, name string) []Upload {
	if r.MultipartForm == nil {
		return nil
	}
	hs := r.MultipartForm.File[name]
	if len(hs) == 0 {
		return nil
	}
	files := make([]Upload, len(hs))
	for i, h := range hs {
		files[i] = Upload{h}
	}
	return files
}

// FormUpload returns the single file sent under name. ok is false when none was
// sent, or when several were (which adds a violation to bad).
//
// Internal: support for code generated by graft generate; not part of the stable API. Regenerate after upgrading.
func FormUpload(r *http.Request, name string, bad *[]Violation) (u Upload, ok bool) {
	if r.MultipartForm == nil {
		return Upload{}, false
	}
	switch hs := r.MultipartForm.File[name]; len(hs) {
	case 0:
		return Upload{}, false
	case 1:
		return Upload{hs[0]}, true
	default:
		*bad = append(*bad, Violation{Field: name, In: "body", Rule: "type", Message: "expects one file, got " + fmt.Sprint(len(hs))})
		return Upload{}, false
	}
}

// BadForm builds the error returned when form fields cannot be parsed.
//
// Internal: support for code generated by graft generate; not part of the stable API. Regenerate after upgrading.
func BadForm(v []Violation) error {
	return errs.BadRequest("INVALID_PARAMETER", "invalid form fields").With("violations", v)
}

func formError(err error) error {
	var tooBig *http.MaxBytesError
	if errors.As(err, &tooBig) {
		return err // WriteError renders 413
	}
	return errs.BadRequest("MALFORMED_FORM", "the form body is malformed: "+strings.TrimPrefix(err.Error(), "multipart: "))
}

// ---- per-endpoint body limit

// limitedBody is the server-wide limited body. It remembers the unlimited one so
// an endpoint with a larger Endpoint.MaxBodyBytes can apply its own limit.
// (The request is not cloned: the router records the matched pattern on the
// request it was given, and tracing and access logs read it from there.)
type limitedBody struct {
	io.ReadCloser
	orig io.ReadCloser
}

// limitBody applies an endpoint's own body limit.
func limitBody(w http.ResponseWriter, r *http.Request, max int64) {
	body := r.Body
	if lb, ok := body.(*limitedBody); ok {
		body = lb.orig
	}
	if body != nil && body != http.NoBody {
		r.Body = http.MaxBytesReader(w, body, max)
	}
}
