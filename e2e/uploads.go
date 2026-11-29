package e2e

// Form bodies, file uploads and the rest of the response vocabulary.
//
//   - web.Form[T] binds multipart/form-data or urlencoded bodies into a struct;
//     web.Upload fields receive files (buffered: memory, then temporary files).
//   - web.Multipart streams the parts to the handler as they arrive, for large
//     uploads: nothing is buffered, so a file can go straight to storage.
//   - web.NoContent, web.WithStatus, web.Found, web.HTML, web.XML, web.CSVStream
//     and web.WithCookie are the response types not shown in
//     responses_builtin.go; web.Compress gzips a group's responses.
//
// Treat Upload.Name, Part.FileName and the declared content types as client
// claims: Name never contains a path, and DetectedContentType looks at the bytes.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"iter"
	"net/http"
	"strings"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/web"
)

// ProfileForm is the body of the buffered upload sample.
type ProfileForm struct {
	Name        string
	Tags        []string     // repeated fields or "a,b"
	Avatar      web.Upload   // one file, required below
	Attachments []web.Upload // any number of files under one name
}

func (f *ProfileForm) Fields() []web.Decl {
	return []web.Decl{
		web.Field(&f.Name).Required().MaxLen(40).Doc("Display name"),
		web.Field(&f.Avatar).Required().Doc("Profile picture"),
	}
}

// ProfileUploadReq wraps the form.
type ProfileUploadReq struct {
	Form web.Form[ProfileForm]
}

// UploadedFile describes one received file.
type UploadedFile struct {
	Field    string `json:"field"`
	Name     string `json:"name"`
	Size     int64  `json:"size"`
	Declared string `json:"declared_type"` // what the client said
	Detected string `json:"detected_type"` // what the bytes are
	SHA256   string `json:"sha256,omitempty"`
}

// ProfileUploadRes is what the buffered upload returns.
type ProfileUploadRes struct {
	Name  string         `json:"name"`
	Tags  []string       `json:"tags"`
	Files []UploadedFile `json:"files"`
}

// StreamUploadReq is the streamed upload: path parameters bind as usual, the
// body is read by the handler.
type StreamUploadReq struct {
	Bucket web.Path[string]
	Body   web.Multipart
}

func (r *StreamUploadReq) Fields() []web.Decl {
	return []web.Decl{web.PathParam(&r.Bucket).MaxLen(32).Doc("Destination bucket")}
}

// StreamUploadRes is what the streamed upload returns.
type StreamUploadRes struct {
	Bucket string            `json:"bucket"`
	Fields map[string]string `json:"fields"`
	Files  []UploadedFile    `json:"files"`
}

// StatusReq picks the status of the WithStatus sample.
type StatusReq struct {
	Code web.Query[int]
}

func (r *StatusReq) Fields() []web.Decl {
	return []web.Decl{web.QueryParam(&r.Code).Default(200).OneOf(200, 201, 202, 207).Doc("Status to answer with")}
}

// Feed is the XML sample's body.
type Feed struct {
	Title string   `xml:"title"`
	Items []string `xml:"item"`
}

func describeUpload(field string, u web.Upload) UploadedFile {
	f := UploadedFile{Field: field, Name: u.Name(), Size: u.Size(), Declared: u.ContentType()}
	f.Detected, _ = u.DetectedContentType()
	if rc, err := u.Open(); err == nil {
		h := sha256.New()
		_, _ = io.Copy(h, rc)
		rc.Close()
		f.SHA256 = hex.EncodeToString(h.Sum(nil))
	}
	return f
}

// UploadsSampleModule registers the samples.
func UploadsSampleModule() graft.Module {
	return graft.NewModule("samples-uploads",
		graft.Invoke(func(r *web.Router, d *web.Docs) {
			d.Meta(web.DocsMeta{Tags: []web.TagDoc{{Name: "uploads", Description: "Form bodies and file uploads, buffered and streamed"}}})

			up := r.Group("/api/v1/samples/uploads")
			tags := []string{"uploads"}

			web.Post(up, "/profile", web.Endpoint[ProfileUploadReq, web.Created[ProfileUploadRes]]{
				Name: "samples.upload_form", Summary: "web.Form: fields and files in one multipart body", Tags: tags,
				MaxBodyBytes: 5 << 20, // uploads raise the 1 MiB server-wide limit for this endpoint only
				Run: func(_ context.Context, in ProfileUploadReq) (web.Created[ProfileUploadRes], error) {
					f := in.Form.Value
					res := ProfileUploadRes{Name: f.Name, Tags: f.Tags, Files: []UploadedFile{describeUpload("avatar", f.Avatar)}}
					for _, a := range f.Attachments {
						res.Files = append(res.Files, describeUpload("attachments", a))
					}
					return web.Created[ProfileUploadRes]{Body: res, Msg: "profile saved"}, nil
				},
			})

			web.Post(up, "/stream/{bucket}", web.Endpoint[StreamUploadReq, StreamUploadRes]{
				Name: "samples.upload_stream", Summary: "web.Multipart: parts handed over as they arrive", Tags: tags,
				MaxBodyBytes: 64 << 20,
				Run: func(_ context.Context, in StreamUploadReq) (StreamUploadRes, error) {
					res := StreamUploadRes{Bucket: in.Bucket.Value, Fields: map[string]string{}}
					for {
						p, err := in.Body.Next()
						if err == io.EOF {
							return res, nil
						}
						if err != nil {
							return StreamUploadRes{}, err // 400 MALFORMED_FORM, 413, ...
						}
						if !p.IsFile() {
							v, err := p.Value(1 << 10)
							if err != nil {
								return StreamUploadRes{}, err
							}
							res.Fields[p.FormName()] = v
							continue
						}
						f := UploadedFile{Field: p.FormName(), Name: p.FileName(), Declared: p.ContentType()}
						f.Detected, _ = p.DetectedContentType() // peeks; the copy below still starts at byte 0
						h := sha256.New()
						n, err := io.Copy(h, p) // a real app copies to storage here
						if err != nil {
							return StreamUploadRes{}, err
						}
						f.Size, f.SHA256 = n, hex.EncodeToString(h.Sum(nil))
						res.Files = append(res.Files, f)
					}
				},
			})

			more := r.Group("/api/v1/samples/more")
			more.Use(web.Compress(web.CompressMinBytes(256))) // gzip for clients that ask, on this group only
			mtags := []string{"samples"}

			web.Delete(more, "/things/{id}", web.Endpoint[web.Empty, web.NoContent]{
				Name: "samples.no_content", Summary: "web.NoContent: success with null data", Tags: mtags,
				Run: func(context.Context, web.Empty) (web.NoContent, error) {
					return web.NoContent{Msg: "thing deleted"}, nil
				},
			})

			web.Get(more, "/status", web.Endpoint[StatusReq, web.WithStatus[map[string]int]]{
				Name: "samples.with_status", Summary: "web.WithStatus: a status chosen per call", Tags: mtags,
				Run: func(_ context.Context, in StatusReq) (web.WithStatus[map[string]int], error) {
					return web.WithStatus[map[string]int]{Status: in.Code.Value, Body: map[string]int{"status": in.Code.Value}}, nil
				},
			})

			web.Get(more, "/old-home", web.Endpoint[web.Empty, web.Redirect]{
				Name: "samples.found", Summary: "web.Found: a 302 redirect", Tags: mtags,
				Run: func(context.Context, web.Empty) (web.Redirect, error) {
					return web.Found("/api/v1/samples/more/page"), nil
				},
			})

			web.Get(more, "/page", web.Endpoint[web.Empty, web.HTML]{
				Name: "samples.html", Summary: "web.HTML: a page (escape anything from users)", Tags: mtags,
				Run: func(context.Context, web.Empty) (web.HTML, error) {
					return web.HTML("<!doctype html><title>graft</title><h1>Hello from web.HTML</h1>"), nil
				},
			})

			web.Get(more, "/feed.xml", web.Endpoint[web.Empty, web.XML[Feed]]{
				Name: "samples.xml", Summary: "web.XML: encoding/xml with the XML declaration", Tags: mtags,
				Run: func(context.Context, web.Empty) (web.XML[Feed], error) {
					return web.XML[Feed]{Body: Feed{Title: "gadgets", Items: []string{gadgets[0].Name, gadgets[1].Name}}}, nil
				},
			})

			web.Get(more, "/gadgets.csv", web.Endpoint[web.Empty, web.CSVStream]{
				Name: "samples.csv_stream", Summary: "web.CSVStream: rows written as they are produced (gzipped here)", Tags: mtags,
				Run: func(context.Context, web.Empty) (web.CSVStream, error) {
					rows := iter.Seq2[[]string, error](func(yield func([]string, error) bool) {
						for _, g := range gadgets { // a real app ranges over database rows
							if !yield([]string{fmt.Sprint(g.ID), g.Name}, nil) {
								return
							}
						}
					})
					return web.CSVStream{Filename: "all-gadgets.csv", Header: []string{"id", "name"}, Rows: rows}, nil
				},
			})

			web.Post(more, "/preferences", web.Endpoint[web.Empty, web.Decorated[map[string]string]]{
				Name: "samples.with_cookie", Summary: "web.WithCookie: set a cookie on any response", Tags: mtags,
				Run: func(context.Context, web.Empty) (web.Decorated[map[string]string], error) {
					c := &http.Cookie{Name: "theme", Value: "dark", Path: "/", HttpOnly: true, SameSite: http.SameSiteLaxMode}
					return web.WithCookie(map[string]string{"theme": "dark"}, c), nil
				},
			})

			web.Get(more, "/report", web.Endpoint[web.Empty, web.Text]{
				Name: "samples.compressed_text", Summary: "web.Compress: this group gzips large text-like bodies", Tags: mtags,
				Run: func(context.Context, web.Empty) (web.Text, error) {
					return web.Text(strings.Repeat("graft compresses text-like responses\n", 40)), nil
				},
			})
		}),
	)
}
