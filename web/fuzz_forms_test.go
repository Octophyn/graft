package web

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Octophyn/graft/errs"
)

// failureOrSuccess fails t unless rec is a success or a well-formed client error.
func failureOrSuccess(t *testing.T, rec *httptest.ResponseRecorder, input any) {
	t.Helper()
	if rec.Code >= 500 {
		t.Fatalf("a request must never cause a server error: %d %s\ninput: %q", rec.Code, rec.Body, input)
	}
	if rec.Code >= 400 {
		var p Envelope[any]
		if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil || p.Code == "" || p.Status != StatusFailure {
			t.Fatalf("a client error must be a well-formed failure envelope: %d %q (%v)", rec.Code, rec.Body, err)
		}
	}
}

func seedMultipart(f *testing.F, boundary string, build func(w *multipart.Writer)) {
	var b bytes.Buffer
	w := multipart.NewWriter(&b)
	_ = w.SetBoundary(boundary)
	build(w)
	_ = w.Close()
	f.Add(true, boundary, b.Bytes())
	f.Add(true, boundary, b.Bytes()[:b.Len()/2]) // cut off mid-body
}

func formSeeds(f *testing.F) {
	const bd = "graftfuzzboundary"
	seedMultipart(f, bd, func(w *multipart.Writer) {
		_ = w.WriteField("title", "hello")
		_ = w.WriteField("count", "3")
		_ = w.WriteField("tags", "a,b")
		fw, _ := w.CreateFormFile("cover", "../../etc/passwd")
		_, _ = fw.Write([]byte("%PDF-1.4 not really"))
		fw, _ = w.CreateFormFile("pages", "")
		_, _ = fw.Write([]byte("x"))
	})
	seedMultipart(f, bd, func(w *multipart.Writer) {
		fw, _ := w.CreateFormFile("cover", "a.txt")
		_, _ = fw.Write([]byte("one"))
		fw, _ = w.CreateFormFile("cover", "b.txt") // two files for a single Upload
		_, _ = fw.Write([]byte("two"))
		_ = w.WriteField("count", "not-a-number")
	})
	f.Add(true, "", []byte("--x\r\n\r\n--x--"))
	f.Add(true, strings.Repeat("b", 80), []byte("--"+strings.Repeat("b", 80)+"\r\nContent-Disposition: form-data; name=\"title\"\r\n\r\nhi\r\n--"+strings.Repeat("b", 80)+"--\r\n"))
	f.Add(false, "", []byte("title=hello&count=2&public=true&tags=a&tags=b"))
	f.Add(false, "", []byte("title=%ZZ&count=99999999999999999999&public=maybe"))
	f.Add(false, "", []byte(strings.Repeat("a=1&", 2000)))
}

func fuzzRequest(multi bool, boundary string, body []byte, target string) *http.Request {
	req := httptest.NewRequest("POST", target, bytes.NewReader(body))
	if multi {
		req.Header.Set("Content-Type", "multipart/form-data; boundary="+boundary)
	} else {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	return req
}

// FuzzFormBinding throws arbitrary multipart and urlencoded bodies at a Form
// endpoint with every kind of field, including files: never a 5xx, never a panic.
func FuzzFormBinding(f *testing.F) {
	r := defaultRouter(Config{MaxBodyBytes: 1 << 10}, nil)
	Post(r, "/upload", Endpoint[uploadReq, uploadRes]{Name: "upload", MaxBodyBytes: 64 << 10,
		Run: func(_ context.Context, in uploadReq) (uploadRes, error) {
			v := in.Form.Value
			out := uploadRes{Title: v.Title, Cover: v.Cover.Name(), Size: v.Cover.Size()}
			if v.Cover.Present() {
				if strings.ContainsAny(out.Cover, "/\\") || out.Cover == "." || out.Cover == ".." {
					return out, errors.New("an upload name must never be a path") // a 500 fails the fuzz
				}
				out.Detected, _ = v.Cover.DetectedContentType()
			}
			for _, p := range v.Pages {
				out.Pages = append(out.Pages, p.Name())
			}
			return out, nil
		}})
	formSeeds(f)
	f.Fuzz(func(t *testing.T, multi bool, boundary string, body []byte) {
		if strings.ContainsAny(boundary, "\r\n\x00") {
			t.Skip()
		}
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, fuzzRequest(multi, boundary, body, "/upload"))
		failureOrSuccess(t, rec, body)
	})
}

// FuzzMultipartStream does the same for a streamed Multipart body, reading every
// part through each accessor the way a handler would.
func FuzzMultipartStream(f *testing.F) {
	r := defaultRouter(Config{MaxBodyBytes: 64 << 10}, nil)
	Post(r, "/stream/{id}", Endpoint[streamReq, []string]{Name: "stream",
		Run: func(_ context.Context, in streamReq) ([]string, error) {
			var names []string
			for {
				p, err := in.Body.Next()
				if err == io.EOF {
					return names, nil
				}
				if err != nil {
					return nil, err
				}
				if _, err := p.DetectedContentType(); err != nil {
					return nil, err
				}
				if p.IsFile() {
					if n := p.FileName(); strings.ContainsAny(n, "/\\") || n == "." || n == ".." {
						return nil, errors.New("a part file name must never be a path")
					}
					if _, err := io.Copy(io.Discard, p); err != nil {
						return nil, err
					}
				} else if _, err := p.Value(256); err != nil {
					return nil, err
				}
				names = append(names, p.FormName())
			}
		}})
	formSeeds(f)
	f.Fuzz(func(t *testing.T, multi bool, boundary string, body []byte) {
		if strings.ContainsAny(boundary, "\r\n\x00") {
			t.Skip()
		}
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, fuzzRequest(multi, boundary, body, "/stream/1"))
		failureOrSuccess(t, rec, body)
	})
}

// FuzzCursorDecode: any token either decodes or is ErrInvalidCursor, and what a
// signed codec accepts it also produced.
func FuzzCursorDecode(f *testing.F) {
	signed, plain := NewCursorCodec([]byte("k")), NewCursorCodec(nil)
	for _, v := range []any{42, "abc", map[string]any{"id": 7, "at": "2026-01-01"}, []int{1, 2}} {
		s, _ := signed.Encode(v)
		p, _ := plain.Encode(v)
		f.Add(s)
		f.Add(p)
	}
	f.Add("")
	f.Add(".")
	f.Add("eyJ9.")
	f.Add(strings.Repeat("A", maxCursorLen+1))
	f.Fuzz(func(t *testing.T, token string) {
		for _, c := range []*CursorCodec{signed, plain} {
			var v any
			ok, err := c.Decode(token, &v)
			if err != nil && !errors.Is(err, ErrInvalidCursor) {
				t.Fatalf("%q: %v, want ErrInvalidCursor", token, err)
			}
			if ok && c == signed {
				again, err := signed.Encode(v)
				if err != nil {
					t.Fatalf("re-encode %v: %v", v, err)
				}
				var w any
				if ok, err := signed.Decode(again, &w); !ok || err != nil {
					t.Fatalf("round trip of an accepted cursor failed: %q -> %q: %v", token, again, err)
				}
			}
		}
	})
}

// FuzzSortKeys: only allowed fields, each at most once, whatever the input.
func FuzzSortKeys(f *testing.F) {
	allowed := []string{"id", "name", "created"}
	for _, s := range []string{"", "name", "-id,name", "name,name", ",", "-", "--id", " id , -created ", "password", strings.Repeat("id,", 100)} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		keys, err := SortKeys(s, allowed...)
		if err != nil {
			var e *errs.Error
			if !errors.As(err, &e) || e.Code != "INVALID_SORT" || e.HTTPStatus != http.StatusBadRequest {
				t.Fatalf("%q: %v, want a 400 INVALID_SORT", s, err)
			}
			return
		}
		if len(keys) > len(allowed) {
			t.Fatalf("%q: %d keys from %d allowed fields", s, len(keys), len(allowed))
		}
		seen := map[string]bool{}
		for _, k := range keys {
			if seen[k.Field] || !strings.Contains(" id name created ", " "+k.Field+" ") {
				t.Fatalf("%q: bad key %+v in %+v", s, k, keys)
			}
			seen[k.Field] = true
		}
	})
}
