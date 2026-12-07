package codegentest

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Octophyn/graft/errs"
	"github.com/Octophyn/graft/web"
)

// testFormat is a stand-in wire format: JSON behind a "TF:" prefix.
type testFormat struct{}

func (testFormat) MediaType() string { return "application/x-tf" }

func (testFormat) Encode(w io.Writer, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = w.Write(append([]byte("TF:"), b...))
	return err
}

func (testFormat) Decode(r io.Reader, v any, strict bool) error {
	b, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(bytes.TrimPrefix(b, []byte("TF:"))))
	if strict {
		dec.DisallowUnknownFields()
	}
	return dec.Decode(v)
}

// A registered format reads bodies and writes responses (failures included)
// the same way on the generated and the reflective path.
func TestRegisteredFormatsAgree(t *testing.T) {
	gen, refl := routers(t)
	gen.RegisterFormat(testFormat{})
	refl.RegisterFormat(testFormat{})
	tf := map[string]string{"Content-Type": "application/x-tf"}
	tfBoth := map[string]string{"Content-Type": "application/x-tf", "Accept": "application/x-tf"}
	good := `TF:{"customer":{"name":"Ada","email":"ada@example.com"},"items":[{"sku":"a","qty":2}],"home":{"city":"X"},"count":1,"extra":3,"when":"2026-01-01T00:00:00Z","meta":{"a":"b"}}`
	for _, s := range []reqSpec{
		{"POST", "/c", good, tf},
		{"POST", "/c", good, tfBoth},
		{"POST", "/c", `TF:{"customer":{"name":"","email":"bad"}}`, tfBoth},
		{"POST", "/c", `TF:{"count":"x"}`, tf},
		{"POST", "/strict", `TF:{"note":"hi","extra":1}`, tf},
		{"POST", "/c", good, map[string]string{"Content-Type": "application/xml"}},
		{"POST", "/l", `TF:[{"sku":"a","qty":1}]`, tfBoth},
	} {
		mustMatch(t, gen, refl, s)
	}
	code, body := serve(gen, reqSpec{"POST", "/c", good, tfBoth})
	if code != 200 || !strings.HasPrefix(body, `TF:{"status":"success"`) {
		t.Fatalf("the format is used both ways: %d %s", code, body)
	}
	code, body = serve(gen, reqSpec{"POST", "/c", `TF:{"customer":{"name":"","email":"bad"}}`, tfBoth})
	if code != 422 || !strings.HasPrefix(body, `TF:{"status":"failure"`) {
		t.Fatalf("a failure in the accepted format: %d %s", code, body)
	}
	code, body = serve(gen, reqSpec{"POST", "/c", good, map[string]string{"Content-Type": "application/xml"}})
	if code != 415 || !strings.Contains(body, "application/x-tf") {
		t.Fatalf("415 lists the formats: %d %s", code, body)
	}
}

var _ web.Format = testFormat{}

// A failure varies on Accept, in JSON too, once a format is registered.
func TestFailuresVaryOnAccept(t *testing.T) {
	r := web.NewRouter()
	r.RegisterFormat(testFormat{})
	web.Get(r, "/x", web.Endpoint[web.Empty, web.Empty]{Run: func(context.Context, web.Empty) (web.Empty, error) {
		return web.Empty{}, errs.NotFound("NOPE", "no")
	}})
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest("GET", "/x", nil))
	if w.Code != 404 || w.Header().Get("Vary") != "Accept" {
		t.Fatalf("%d %v", w.Code, w.Header())
	}
}
