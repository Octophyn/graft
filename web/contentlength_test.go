package web

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Small bodies get Content-Length from net/http, large ones from writeJSON;
// either way a client on a real connection sees a known length, never chunked.
func TestJSONResponsesHaveContentLength(t *testing.T) {
	r := NewRouter()
	Get(r, "/small", Endpoint[Empty, map[string]string]{
		Run: func(context.Context, Empty) (map[string]string, error) { return map[string]string{"a": "b"}, nil },
	})
	big := strings.Repeat("x", 4096)
	Get(r, "/big", Endpoint[Empty, map[string]string]{
		Run: func(context.Context, Empty) (map[string]string, error) { return map[string]string{"a": big}, nil },
	})
	srv := httptest.NewServer(r)
	defer srv.Close()
	for _, p := range []string{"/small", "/big"} {
		res, err := http.Get(srv.URL + p)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if res.ContentLength != int64(len(body)) || len(res.TransferEncoding) != 0 {
			t.Fatalf("%s: ContentLength=%d body=%d te=%v", p, res.ContentLength, len(body), res.TransferEncoding)
		}
	}
}
