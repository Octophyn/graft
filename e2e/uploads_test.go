package e2e

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"mime/multipart"
	"net/http"
	"strings"
	"testing"
)

type upPart struct{ field, file, ctype, body string }

func multipartPost(t *testing.T, url string, parts ...upPart) resp {
	t.Helper()
	var b bytes.Buffer
	w := multipart.NewWriter(&b)
	for _, p := range parts {
		if p.file == "" && p.ctype == "" {
			_ = w.WriteField(p.field, p.body)
			continue
		}
		h := make(map[string][]string)
		h["Content-Disposition"] = []string{`form-data; name="` + p.field + `"; filename="` + p.file + `"`}
		if p.ctype != "" {
			h["Content-Type"] = []string{p.ctype}
		}
		pw, err := w.CreatePart(h)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.WriteString(pw, p.body)
	}
	_ = w.Close()
	res, err := http.Post(url, w.FormDataContentType(), &b)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	return resp{res.StatusCode, res.Header, string(body)}
}

func sha(s string) string { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:]) }

func TestUploadAndResponseSamples(t *testing.T) {
	base, _ := startApp(t)
	up := base + "/api/v1/samples/uploads"
	more := base + "/api/v1/samples/more"
	png := "\x89PNG\r\n\x1a\n" + strings.Repeat("\x00", 32)

	t.Run("buffered form with files", func(t *testing.T) {
		r := multipartPost(t, up+"/profile",
			upPart{field: "name", body: "Ada"},
			upPart{field: "tags", body: "math,engines"},
			upPart{field: "avatar", file: `..\..\avatar.png`, ctype: "text/plain", body: png}, // lies about its type
			upPart{field: "attachments", file: "notes.txt", ctype: "text/plain", body: "hello"},
			upPart{field: "attachments", file: "more.txt", ctype: "text/plain", body: "world"},
		)
		want(t, r, 201, `"msg":"profile saved"`, `"name":"Ada"`, `"tags":["math","engines"]`,
			`"name":"avatar.png"`, `"declared_type":"text/plain"`, `"detected_type":"image/png"`,
			`"name":"notes.txt"`, `"name":"more.txt"`, sha("hello"))
		want(t, multipartPost(t, up+"/profile", upPart{field: "name", body: "Ada"}), 422, "VALIDATION_FAILED", `"field":"avatar"`)
		want(t, multipartPost(t, up+"/profile", upPart{field: "name", body: "Ada"},
			upPart{field: "avatar", file: "a.png", body: "1"}, upPart{field: "avatar", file: "b.png", body: "2"}), 400, "INVALID_PARAMETER", "expects one file")
		want(t, call(t, "POST", up+"/profile", `{"name":"json"}`), 415, "UNSUPPORTED_MEDIA_TYPE")
	})

	t.Run("streamed multipart", func(t *testing.T) {
		big := strings.Repeat("0123456789", 300_000) // 3 MB: over the server-wide limit, under the endpoint's
		r := multipartPost(t, up+"/stream/photos",
			upPart{field: "caption", body: "holiday"},
			upPart{field: "file", file: "/tmp/../x.bin", ctype: "application/octet-stream", body: big},
		)
		want(t, r, 200, `"bucket":"photos"`, `"caption":"holiday"`, `"name":"x.bin"`, `"size":3000000`, sha(big))
		want(t, multipartPost(t, up+"/stream/photos", upPart{field: "caption", body: strings.Repeat("x", 2000)}), 400, "INVALID_PARAMETER", "at most 1024 bytes")
		want(t, call(t, "POST", up+"/stream/photos", `{}`), 415, "UNSUPPORTED_MEDIA_TYPE")
	})

	t.Run("more response types", func(t *testing.T) {
		want(t, call(t, "DELETE", more+"/things/1", ""), 200, `"msg":"thing deleted"`, `"data":null`)
		want(t, call(t, "GET", more+"/status?code=207", ""), 207, `"status":207`)
		want(t, call(t, "GET", more+"/status", ""), 200, `"status":200`)
		want(t, call(t, "GET", more+"/status?code=500", ""), 422, "VALIDATION_FAILED")
		if r := call(t, "GET", more+"/old-home", ""); r.code != 302 || r.hdr.Get("Location") != "/api/v1/samples/more/page" {
			t.Fatalf("found: %+v", r)
		}
		r := call(t, "GET", more+"/page", "")
		want(t, r, 200, "<h1>Hello from web.HTML</h1>")
		if !strings.HasPrefix(r.hdr.Get("Content-Type"), "text/html") {
			t.Fatalf("html content type: %v", r.hdr)
		}
		r = call(t, "GET", more+"/feed.xml", "")
		want(t, r, 200, `<?xml version="1.0"`, "<item>gadget-01</item>")
		r = call(t, "POST", more+"/preferences", "")
		want(t, r, 200, `"theme":"dark"`)
		if c := r.hdr.Get("Set-Cookie"); !strings.Contains(c, "theme=dark") || !strings.Contains(c, "HttpOnly") {
			t.Fatalf("cookie: %q", c)
		}
	})

	t.Run("compression on a group", func(t *testing.T) {
		for _, path := range []string{"/report", "/gadgets.csv"} {
			req, _ := http.NewRequest("GET", more+path, nil)
			req.Header.Set("Accept-Encoding", "gzip") // set by hand: the transport then leaves the body alone
			res, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			if res.Header.Get("Content-Encoding") != "gzip" || !strings.Contains(strings.Join(res.Header.Values("Vary"), ","), "Accept-Encoding") {
				t.Fatalf("%s: not compressed: %v", path, res.Header)
			}
			zr, err := gzip.NewReader(res.Body)
			if err != nil {
				t.Fatal(err)
			}
			body, err := io.ReadAll(zr)
			res.Body.Close()
			if err != nil {
				t.Fatalf("%s: %v", path, err)
			}
			if !strings.Contains(string(body), "graft compresses") && !strings.Contains(string(body), "57,gadget-57") {
				t.Fatalf("%s: body %q", path, body[:min(80, len(body))])
			}
		}
		r := call(t, "GET", more+"/report", "") // the client does not ask: plain
		if r.hdr.Get("Content-Encoding") != "" || !strings.Contains(r.body, "graft compresses") {
			t.Fatalf("uncompressed: %v", r.hdr)
		}
	})
}
