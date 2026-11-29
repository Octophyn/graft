package web

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"os"
	"strings"
	"testing"
)

type uploadForm struct {
	Title   string
	Count   int
	Tags    []string
	Public  *bool
	Cover   Upload
	Pages   []Upload
	Maybe   *Upload
	Skipped string `json:"-"`
}

func (f *uploadForm) Fields() []Decl {
	return []Decl{
		Field(&f.Title).Required().MaxLen(20),
		Field(&f.Count).Range(0, 10),
		Field(&f.Cover).Required(),
	}
}

type uploadReq struct{ Form Form[uploadForm] }

type uploadRes struct {
	Title, Cover, Detected string
	Size                   int64
	Count                  int
	Tags                   []string
	Pages                  []string
	Public                 *bool
	HasMaybe               bool
	Content                string
}

func uploadRouter(t *testing.T, e Endpoint[uploadReq, uploadRes]) *Router {
	t.Helper()
	r := defaultRouter(Config{MaxBodyBytes: 1 << 10}, nil) // 1 KiB server-wide: uploads must raise it
	if e.Run == nil {
		e.Run = func(_ context.Context, in uploadReq) (uploadRes, error) {
			f := in.Form.Value
			out := uploadRes{Title: f.Title, Count: f.Count, Tags: f.Tags, Public: f.Public, HasMaybe: f.Maybe != nil, Cover: f.Cover.Name(), Size: f.Cover.Size()}
			if f.Cover.Present() {
				out.Detected, _ = f.Cover.DetectedContentType()
				rc, _ := f.Cover.Open()
				b, _ := io.ReadAll(rc)
				rc.Close()
				out.Content = string(b)
			}
			for _, p := range f.Pages {
				out.Pages = append(out.Pages, p.Name())
			}
			return out, nil
		}
	}
	e.Name = "upload"
	Post(r, "/upload", e)
	return r
}

type part struct{ name, file, ctype, body string }

func multipartBody(t *testing.T, fields map[string][]string, files ...part) (string, *bytes.Buffer) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for k, vs := range fields {
		for _, v := range vs {
			_ = mw.WriteField(k, v)
		}
	}
	for _, f := range files {
		h := textproto.MIMEHeader{}
		h.Set("Content-Disposition", `form-data; name="`+f.name+`"; filename="`+f.file+`"`)
		if f.ctype != "" {
			h.Set("Content-Type", f.ctype)
		}
		w, _ := mw.CreatePart(h)
		_, _ = io.WriteString(w, f.body)
	}
	_ = mw.Close()
	return mw.FormDataContentType(), &buf
}

func post(r http.Handler, ct string, body io.Reader) *httptest.ResponseRecorder {
	req := httptest.NewRequest("POST", "/upload", body)
	if ct != "" {
		req.Header.Set("Content-Type", ct)
	}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

func TestMultipartFormBindsFieldsAndFiles(t *testing.T) {
	r := uploadRouter(t, Endpoint[uploadReq, uploadRes]{MaxBodyBytes: 1 << 20})
	ct, body := multipartBody(t, map[string][]string{"title": {"Hello"}, "count": {"3"}, "tags": {"a", "b"}, "public": {"true"}},
		part{"cover", "../../etc/passwd.png", "image/png", "\x89PNG\r\n\x1a\n-data"},
		part{"pages", "p1.txt", "text/plain", "one"}, part{"pages", `C:\dir\p2.txt`, "text/plain", "two"})
	rec := post(r, ct, body)
	if rec.Code != 200 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	var out uploadRes
	_ = json.Unmarshal(dataOf(rec.Body.Bytes()), &out)
	if out.Title != "Hello" || out.Count != 3 || strings.Join(out.Tags, ",") != "a,b" || out.Public == nil || !*out.Public {
		t.Fatalf("%+v", out)
	}
	if out.Cover != "passwd.png" {
		t.Fatalf("the client's name is reduced to its last path element: %q", out.Cover)
	}
	if out.Detected != "image/png" || !strings.HasSuffix(out.Content, "-data") || out.Size != 13 {
		t.Fatalf("%+v", out)
	}
	if strings.Join(out.Pages, ",") != "p1.txt,p2.txt" || out.HasMaybe {
		t.Fatalf("%+v", out)
	}
}

func TestURLEncodedFormWorksToo(t *testing.T) {
	type simple struct {
		Name string
		Age  int
	}
	type req struct{ Form Form[simple] }
	r := NewRouter()
	Post(r, "/f", Endpoint[req, Empty]{Name: "f", Run: func(_ context.Context, in req) (Empty, error) {
		if in.Form.Value.Name != "ada" || in.Form.Value.Age != 36 {
			t.Errorf("%+v", in.Form.Value)
		}
		return Empty{}, nil
	}})
	rec := do(r, "POST", "/f", "name=ada&age=36", "Content-Type", "application/x-www-form-urlencoded")
	if rec.Code != 200 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
}

func TestFormErrors(t *testing.T) {
	r := uploadRouter(t, Endpoint[uploadReq, uploadRes]{MaxBodyBytes: 1 << 20})
	cover := part{"cover", "a.txt", "text/plain", "x"}

	ct, body := multipartBody(t, map[string][]string{"title": {"ok"}, "count": {"many"}}, cover)
	if rec := post(r, ct, body); rec.Code != 400 || !strings.Contains(rec.Body.String(), "INVALID_PARAMETER") || !strings.Contains(rec.Body.String(), `"count"`) {
		t.Fatalf("a field of the wrong type: %d %s", rec.Code, rec.Body)
	}
	ct, body = multipartBody(t, map[string][]string{"title": {"ok"}}) // no cover
	if rec := post(r, ct, body); rec.Code != 422 || !strings.Contains(rec.Body.String(), "VALIDATION_FAILED") {
		t.Fatalf("a missing required file is a validation failure: %d %s", rec.Code, rec.Body)
	}
	ct, body = multipartBody(t, map[string][]string{"title": {strings.Repeat("x", 30)}}, cover)
	if rec := post(r, ct, body); rec.Code != 422 {
		t.Fatalf("rules from Fields() apply: %d %s", rec.Code, rec.Body)
	}
	ct, body = multipartBody(t, map[string][]string{"title": {"ok"}}, cover, part{"cover", "b.txt", "text/plain", "y"})
	if rec := post(r, ct, body); rec.Code != 400 || !strings.Contains(rec.Body.String(), "expects one file") {
		t.Fatalf("two files for a single-file field: %d %s", rec.Code, rec.Body)
	}
	if rec := post(r, "application/json", strings.NewReader(`{"title":"x"}`)); rec.Code != 415 {
		t.Fatalf("JSON to a form endpoint: %d %s", rec.Code, rec.Body)
	}
	if rec := post(r, "multipart/form-data; boundary=zzz", strings.NewReader("garbage")); rec.Code != 400 || !strings.Contains(rec.Body.String(), "MALFORMED_FORM") {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
}

func TestBodyLimitPerEndpoint(t *testing.T) {
	big := strings.Repeat("A", 4096)
	ct, body := multipartBody(t, map[string][]string{"title": {"ok"}}, part{"cover", "a.bin", "application/octet-stream", big})

	// the server-wide limit (1 KiB here) applies when the endpoint does not raise it
	strict := uploadRouter(t, Endpoint[uploadReq, uploadRes]{})
	if rec := post(strict, ct, bytes.NewReader(body.Bytes())); rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("want 413 over the server-wide limit, got %d %s", rec.Code, rec.Body)
	}
	raised := uploadRouter(t, Endpoint[uploadReq, uploadRes]{MaxBodyBytes: 1 << 20})
	if rec := post(raised, ct, bytes.NewReader(body.Bytes())); rec.Code != 200 {
		t.Fatalf("an endpoint may raise its own limit: %d %s", rec.Code, rec.Body)
	}
	tight := uploadRouter(t, Endpoint[uploadReq, uploadRes]{MaxBodyBytes: 2048})
	if rec := post(tight, ct, bytes.NewReader(body.Bytes())); rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("and lower it: %d", rec.Code)
	}
}

func TestMultipartTempFilesAreRemoved(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	r := uploadRouter(t, Endpoint[uploadReq, uploadRes]{MaxBodyBytes: 64 << 20})
	big := strings.Repeat("B", formMemory+1<<20) // forces a spill to disk
	ct, body := multipartBody(t, map[string][]string{"title": {"ok"}}, part{"cover", "big.bin", "application/octet-stream", big})
	if rec := post(r, ct, body); rec.Code != 200 {
		t.Fatalf("%d", rec.Code)
	}
	if entries, err := os.ReadDir(tmp); err != nil || len(entries) != 0 {
		t.Fatalf("temporary upload files must be removed when the request ends: %v %v", entries, err)
	}
}

func TestFormRegistrationErrors(t *testing.T) {
	type nested struct{ Inner struct{ X int } }
	type bad struct{ Form Form[nested] }
	type dup struct {
		A string `json:"x"`
		X string
	}
	type badDup struct{ Form Form[dup] }
	type twoBodies struct {
		A Form[dup]
		B Body[dup]
	}
	for name, f := range map[string]func(){
		"nested struct": func() {
			Post(NewRouter(), "/a", Endpoint[bad, Empty]{Run: func(context.Context, bad) (Empty, error) { return Empty{}, nil }})
		},
		"duplicate": func() {
			Post(NewRouter(), "/a", Endpoint[badDup, Empty]{Run: func(context.Context, badDup) (Empty, error) { return Empty{}, nil }})
		},
		"two bodies": func() {
			Post(NewRouter(), "/a", Endpoint[twoBodies, Empty]{Run: func(context.Context, twoBodies) (Empty, error) { return Empty{}, nil }})
		},
		"negative limit": func() {
			Post(NewRouter(), "/a", Endpoint[uploadReq, Empty]{MaxBodyBytes: -1, Run: func(context.Context, uploadReq) (Empty, error) { return Empty{}, nil }})
		},
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("%s: want a registration panic", name)
				}
			}()
			f()
		}()
	}
}

func TestFormIsDescribedAsMultipart(t *testing.T) {
	r := uploadRouter(t, Endpoint[uploadReq, uploadRes]{})
	d := r.Describe(AppDoc{Name: "t", Version: "1"}, DefaultConfig())
	found := false
	for _, e := range d.Endpoints {
		if e.Name == "upload" && e.Body != nil && e.Body.ContentType == "multipart/form-data" {
			found = true
		}
	}
	if !found {
		t.Fatal("the descriptor must say multipart/form-data")
	}
}
