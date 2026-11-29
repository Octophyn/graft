package web

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"os"
	"strings"
	"testing"
	"time"
)

type streamReq struct {
	ID   Path[int]
	Body Multipart
}

type streamedPart struct {
	Field, File, Detected, SHA string
	Size                       int64
	IsFile                     bool
}

// readParts reads every part, hashing it, the way a handler copying to storage would.
func readParts(m Multipart) ([]streamedPart, error) {
	var out []streamedPart
	for {
		p, err := m.Next()
		if err == io.EOF {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		det, err := p.DetectedContentType()
		if err != nil {
			return nil, err
		}
		h := sha256.New()
		n, err := io.Copy(h, p)
		if err != nil {
			return nil, err
		}
		out = append(out, streamedPart{p.FormName(), p.FileName(), det, hex.EncodeToString(h.Sum(nil)), n, p.IsFile()})
	}
}

func streamRouter(t *testing.T, cfg Config, e Endpoint[streamReq, []streamedPart]) *Router {
	t.Helper()
	r := defaultRouter(cfg, nil)
	if e.Run == nil {
		e.Run = func(_ context.Context, in streamReq) ([]streamedPart, error) { return readParts(in.Body) }
	}
	e.Name = "stream"
	Post(r, "/stream/{id}", e)
	return r
}

func TestMultipartStreamsPartsInOrder(t *testing.T) {
	r := streamRouter(t, Config{MaxBodyBytes: 1 << 20}, Endpoint[streamReq, []streamedPart]{})
	ct, body := multipartBody(t, map[string][]string{"title": {"hello"}},
		part{"cover", "../../etc/a.png", "image/png", "\x89PNG\r\n\x1a\n-data"}, part{"notes", `C:\x\n.txt`, "text/plain", "short"})
	req := httptest.NewRequest("POST", "/stream/7", body)
	req.Header.Set("Content-Type", ct)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	var got []streamedPart
	_ = json.Unmarshal(dataOf(rec.Body.Bytes()), &got)
	if len(got) != 3 || got[0].Field != "title" || got[0].IsFile || got[0].Size != 5 {
		t.Fatalf("%+v", got)
	}
	if got[1].File != "a.png" || got[1].Detected != "image/png" || got[1].Size != 13 || !got[1].IsFile {
		t.Fatalf("the name is reduced to its last element and sniffing does not consume bytes: %+v", got[1])
	}
	if got[2].File != "n.txt" {
		t.Fatalf("%+v", got[2])
	}
}

// The handler runs, and reads the first part, before the client has finished
// sending: nothing is buffered ahead of it.
func TestMultipartHandlerRunsBeforeTheBodyEnds(t *testing.T) {
	firstPart := make(chan string, 1)
	r := streamRouter(t, Config{MaxBodyBytes: 1 << 30}, Endpoint[streamReq, []streamedPart]{
		Run: func(_ context.Context, in streamReq) ([]streamedPart, error) {
			p, err := in.Body.Next()
			if err != nil {
				return nil, err
			}
			b := make([]byte, 5)
			if _, err := io.ReadFull(p, b); err != nil {
				return nil, err
			}
			firstPart <- string(b)
			rest, err := readParts(in.Body)
			return rest, err
		}})
	srv := httptest.NewServer(r)
	defer srv.Close()

	pr, pw := io.Pipe()
	mw := multipart.NewWriter(pw)
	done := make(chan *http.Response, 1)
	go func() {
		res, err := http.Post(srv.URL+"/stream/1", mw.FormDataContentType(), pr)
		if err != nil {
			t.Error(err)
		}
		done <- res
	}()
	w, _ := mw.CreateFormFile("big", "big.bin")
	_, _ = io.WriteString(w, "first")
	select {
	case got := <-firstPart:
		if got != "first" {
			t.Fatalf("%q", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the handler did not see the first bytes while the upload was still open")
	}
	_, _ = io.WriteString(w, strings.Repeat("x", 1<<20))
	_ = mw.Close()
	_ = pw.Close()
	res := <-done
	if res == nil || res.StatusCode != 200 {
		t.Fatalf("%v", res)
	}
	res.Body.Close()
}

func TestMultipartLargeUploadUsesNoTempFiles(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	r := streamRouter(t, Config{MaxBodyBytes: 1 << 30}, Endpoint[streamReq, []streamedPart]{})
	big := strings.Repeat("B", formMemory+4<<20) // a Form would spill this to disk
	ct, body := multipartBody(t, nil, part{"f", "big.bin", "application/octet-stream", big})
	req := httptest.NewRequest("POST", "/stream/1", body)
	req.Header.Set("Content-Type", ct)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), fmt.Sprint(len(big))) {
		t.Fatalf("%d %.300s", rec.Code, rec.Body)
	}
	if entries, _ := os.ReadDir(tmp); len(entries) != 0 {
		t.Fatalf("a streamed body must not touch the disk: %v", entries)
	}
}

func TestMultipartErrors(t *testing.T) {
	r := streamRouter(t, Config{MaxBodyBytes: 1 << 10}, Endpoint[streamReq, []streamedPart]{MaxBodyBytes: 4 << 10})
	send := func(target, ct string, body io.Reader) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", target, body)
		if ct != "" {
			req.Header.Set("Content-Type", ct)
		}
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		return rec
	}
	ct, body := multipartBody(t, nil, part{"f", "a.bin", "", strings.Repeat("A", 8<<10)})
	if rec := send("/stream/1", ct, body); rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("over the endpoint's limit mid-stream: %d %s", rec.Code, rec.Body)
	}
	ct, body = multipartBody(t, nil, part{"f", "a.bin", "", strings.Repeat("A", 2<<10)})
	if rec := send("/stream/1", ct, body); rec.Code != 200 {
		t.Fatalf("the endpoint raised the server-wide limit: %d %s", rec.Code, rec.Body)
	}
	if rec := send("/stream/1", "application/json", strings.NewReader("{}")); rec.Code != 415 {
		t.Fatalf("%d", rec.Code)
	}
	if rec := send("/stream/1", "multipart/form-data", strings.NewReader("x")); rec.Code != 400 || !strings.Contains(rec.Body.String(), "MALFORMED_FORM") {
		t.Fatalf("no boundary: %d %s", rec.Code, rec.Body)
	}
	if rec := send("/stream/1", "multipart/form-data; boundary=zz", strings.NewReader("garbage")); rec.Code != 400 || !strings.Contains(rec.Body.String(), "MALFORMED_FORM") {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if rec := send("/stream/abc", "multipart/form-data; boundary=zz", strings.NewReader("--zz--\r\n")); rec.Code != 400 || !strings.Contains(rec.Body.String(), "INVALID_PARAMETER") {
		t.Fatalf("parameters are checked as usual: %d %s", rec.Code, rec.Body)
	}
	if rec := send("/stream/1", "", nil); rec.Code != 200 {
		t.Fatalf("an empty body has no parts: %d %s", rec.Code, rec.Body)
	}
}

func TestMultipartTooManyParts(t *testing.T) {
	r := streamRouter(t, Config{MaxBodyBytes: 1 << 20}, Endpoint[streamReq, []streamedPart]{})
	fields := map[string][]string{"f": make([]string, maxStreamParts+1)}
	ct, body := multipartBody(t, fields)
	req := httptest.NewRequest("POST", "/stream/1", body)
	req.Header.Set("Content-Type", ct)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != 400 || !strings.Contains(rec.Body.String(), "TOO_MANY_PARTS") {
		t.Fatalf("%d %.200s", rec.Code, rec.Body)
	}
}

func TestPartValueAndOrdering(t *testing.T) {
	var errs []string
	r := streamRouter(t, Config{MaxBodyBytes: 1 << 20}, Endpoint[streamReq, []streamedPart]{
		Run: func(_ context.Context, in streamReq) ([]streamedPart, error) {
			p, _ := in.Body.Next()
			if v, err := p.Value(10); err != nil || v != "short" {
				errs = append(errs, fmt.Sprintf("value: %q %v", v, err))
			}
			p2, _ := in.Body.Next()
			if _, err := p.Read(make([]byte, 1)); err == nil {
				errs = append(errs, "a part is unreadable once Next moved past it")
			}
			if _, err := p2.Value(3); err == nil || !strings.Contains(err.Error(), "invalid form fields") {
				errs = append(errs, fmt.Sprintf("an over-long value is refused: %v", err))
			}
			return nil, nil
		}})
	ct, body := multipartBody(t, nil, part{"a", "", "", "short"}, part{"b", "", "", "much too long"})
	body2 := strings.ReplaceAll(body.String(), `; filename=""`, "") // plain fields
	req := httptest.NewRequest("POST", "/stream/1", strings.NewReader(body2))
	req.Header.Set("Content-Type", ct)
	r.ServeHTTP(httptest.NewRecorder(), req)
	if len(errs) > 0 {
		t.Fatal(errs)
	}
}

// With a short server read timeout, a slow upload survives as long as bytes
// keep arriving: the timeout becomes an idle timeout while the body streams.
func TestMultipartExtendsTheReadTimeout(t *testing.T) {
	cfg := Config{MaxBodyBytes: 1 << 20, ReadTimeout: 300 * time.Millisecond, WriteTimeout: 300 * time.Millisecond}
	r := streamRouter(t, cfg, Endpoint[streamReq, []streamedPart]{})
	srv := httptest.NewUnstartedServer(r)
	srv.Config.ReadTimeout, srv.Config.WriteTimeout = cfg.ReadTimeout, cfg.WriteTimeout
	srv.Start()
	defer srv.Close()

	pr, pw := io.Pipe()
	mw := multipart.NewWriter(pw)
	go func() {
		w, _ := mw.CreatePart(textproto.MIMEHeader{"Content-Disposition": {`form-data; name="f"; filename="slow.bin"`}})
		for range 12 { // ~1.2s in total, four times the read timeout
			_, _ = io.WriteString(w, "chunk")
			time.Sleep(100 * time.Millisecond)
		}
		_ = mw.Close()
		_ = pw.Close()
	}()
	res, err := http.Post(srv.URL+"/stream/1", mw.FormDataContentType(), pr)
	if err != nil {
		t.Fatalf("the slow upload was cut off: %v", err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	if res.StatusCode != 200 || !strings.Contains(string(b), `"Size":60`) {
		t.Fatalf("%d %s", res.StatusCode, b)
	}
}

func TestMultipartRegistrationErrors(t *testing.T) {
	type twoBodies struct {
		A Multipart
		B Body[struct{ X int }]
	}
	type ruled struct{ B Multipart }
	for name, f := range map[string]func(){
		"two bodies": func() {
			Post(NewRouter(), "/a", Endpoint[twoBodies, Empty]{Run: func(context.Context, twoBodies) (Empty, error) { return Empty{}, nil }})
		},
		"rules": func() {
			Post(NewRouter(), "/a", Endpoint[ruledReq, Empty]{Run: func(context.Context, ruledReq) (Empty, error) { return Empty{}, nil }})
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
	_ = ruled{}
}

type ruledReq struct{ B Multipart }

func (r *ruledReq) Fields() []Decl { return []Decl{Field(&r.B).Required()} }

func TestMultipartIsDescribed(t *testing.T) {
	r := streamRouter(t, Config{}, Endpoint[streamReq, []streamedPart]{})
	d := r.Describe(AppDoc{Name: "t", Version: "1"}, DefaultConfig())
	for _, e := range d.Endpoints {
		if e.Name == "stream" {
			if e.Body == nil || e.Body.ContentType != "multipart/form-data" || e.Body.Type != "" {
				t.Fatalf("%+v", e.Body)
			}
			return
		}
	}
	t.Fatal("endpoint not described")
}
