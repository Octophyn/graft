package web

import (
	"context"
	"encoding/xml"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/Octophyn/graft/errs"
)

func TestNegotiate(t *testing.T) {
	offers := []string{"application/json", "text/csv", "application/xml"}
	for _, c := range []struct {
		accept, want string
		ok           bool
	}{
		{"", "application/json", true},
		{"*/*", "application/json", true},
		{"text/csv", "text/csv", true},
		{"text/csv, application/json;q=0.5", "text/csv", true},
		{"text/csv;q=0.2, application/xml;q=0.8", "application/xml", true},
		{"application/*", "application/json", true},
		{"text/*, application/json;q=0.1", "text/csv", true},
		{"*/*;q=0.1, text/csv", "text/csv", true},
		{"text/csv;q=0, */*", "application/json", true}, // csv refused explicitly
		{"image/png", "", false},
		{"text/csv;q=0", "", false},
		{"garbage;;;", "", false},
		{"text/csv;q=nope", "", false},
	} {
		got, ok := negotiate(c.accept, offers)
		if got != c.want || ok != c.ok {
			t.Errorf("Accept %q: %q,%v want %q,%v", c.accept, got, ok, c.want, c.ok)
		}
	}
}

func TestEncodersNegotiateBodies(t *testing.T) {
	r := NewRouter()
	Get(r, "/u", Endpoint[Empty, rUser]{Run: func(context.Context, Empty) (rUser, error) { return rUser{1, "ada"}, nil }})
	Get(r, "/created", Endpoint[Empty, Created[rUser]]{Run: func(context.Context, Empty) (Created[rUser], error) {
		return Created[rUser]{Body: rUser{2, "b"}}, nil
	}})

	// No registration: Accept is ignored, no Vary, zero overhead path.
	w := get(t, r, "GET", "/u", "Accept", "text/csv")
	if w.Code != 200 || w.Header().Get("Vary") != "" {
		t.Fatalf("unregistered: %d %v", w.Code, w.Header())
	}

	r.RegisterEncoder("application/xml", EncoderFunc(func(w io.Writer, v any) error { return xml.NewEncoder(w).Encode(v) }))
	r.RegisterEncoder("text/plain; charset=utf-8", EncoderFunc(func(w io.Writer, v any) error {
		_, err := io.WriteString(w, "user")
		return err
	}))
	r.RegisterEncoder("text/boom", EncoderFunc(func(io.Writer, any) error { return errors.New("secret detail") }))

	w = get(t, r, "GET", "/u", "Accept", "application/xml")
	if w.Code != 200 || w.Header().Get("Content-Type") != "application/xml" || !strings.Contains(w.Body.String(), "<Data><ID>1</ID>") || w.Header().Get("Vary") != "Accept" {
		t.Fatalf("xml: %d %v %s", w.Code, w.Header(), w.Body)
	}
	if w = get(t, r, "GET", "/u", "Accept", "text/plain"); w.Body.String() != "user" || w.Header().Get("Content-Length") != "4" {
		t.Fatalf("plain: %v %q", w.Header(), w.Body)
	}
	for _, accept := range []string{"", "*/*", "application/json"} {
		w = get(t, r, "GET", "/u", "Accept", accept)
		if w.Header().Get("Content-Type") != "application/json" || w.Header().Get("Vary") != "Accept" {
			t.Errorf("Accept %q must give JSON: %v", accept, w.Header())
		}
	}
	w = get(t, r, "GET", "/u", "Accept", "image/png")
	if w.Code != 406 || w.Header().Get("Content-Type") != "application/json" || !strings.Contains(w.Body.String(), "NOT_ACCEPTABLE") {
		t.Fatalf("406: %d %v %s", w.Code, w.Header(), w.Body)
	}
	w = get(t, r, "GET", "/u", "Accept", "text/boom")
	if w.Code != 500 || strings.Contains(w.Body.String(), "secret detail") {
		t.Fatalf("encoder failure must not leak: %d %s", w.Code, w.Body)
	}
	// A Responder owns its response: not negotiated.
	if w = get(t, r, "GET", "/created", "Accept", "application/xml"); w.Code != 201 || w.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("responder: %d %v", w.Code, w.Header())
	}
}

func TestRegisterEncoderRejectsBadInput(t *testing.T) {
	for _, mt := range []string{"", "json", "*/*", "text/*"} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("RegisterEncoder(%q) should panic", mt)
				}
			}()
			NewRouter().RegisterEncoder(mt, EncoderFunc(func(io.Writer, any) error { return nil }))
		}()
	}
}

func TestResponseFilters(t *testing.T) {
	r := NewRouter()
	Get(r, "/u", Endpoint[Empty, rUser]{Run: func(context.Context, Empty) (rUser, error) { return rUser{1, "ada"}, nil }})
	Get(r, "/created", Endpoint[Empty, Created[rUser]]{Run: func(context.Context, Empty) (Created[rUser], error) { return Created[rUser]{}, nil }})
	r.UseFilter(func(_ *http.Request, m *ResponseMeta) error {
		m.Header.Set("X-First", "1")
		if u, ok := m.Body.(rUser); ok {
			u.Name = "***" // mask
			m.Body = u
		}
		return nil
	})
	r.UseFilter(func(req *http.Request, m *ResponseMeta) error {
		if req.Header.Get("X-Deny") != "" {
			return errs403
		}
		if req.Header.Get("X-Status") != "" {
			m.Status = 203
		}
		m.Header.Set("X-Second", m.Header.Get("X-First")+"2")
		return nil
	})
	w := get(t, r, "GET", "/u")
	if w.Header().Get("X-Second") != "12" || !strings.Contains(w.Body.String(), `"***"`) || w.Code != 200 {
		t.Fatalf("filters: %v %s", w.Header(), w.Body)
	}
	if w = get(t, r, "GET", "/u", "X-Status", "1"); w.Code != 203 {
		t.Fatalf("status: %d", w.Code)
	}
	if w = get(t, r, "GET", "/u", "X-Deny", "1"); w.Code != 403 || problem(t, w).Code != "DENIED" {
		t.Fatalf("filter error: %d %v", w.Code, w.Header())
	}
	if w = get(t, r, "GET", "/created"); w.Header().Get("X-First") != "" {
		t.Fatal("filters do not apply to Responders")
	}
}

var errs403 = errs.Forbidden("DENIED", "denied")

type domainErr struct{ Field string }

func (e *domainErr) Error() string { return "bad " + e.Field }

func domainMapper(err error) (*errs.Error, bool) {
	var d *domainErr
	if errors.As(err, &d) {
		return errs.Conflict("DOMAIN_CONFLICT", err.Error()).With("field", d.Field), true
	}
	return nil, false
}

func TestErrorMapper(t *testing.T) {
	r := NewRouter()
	r.UseErrorMapper(domainMapper)
	Get(r, "/d", Endpoint[Empty, rUser]{Run: func(context.Context, Empty) (rUser, error) { return rUser{}, &domainErr{"email"} }})
	Get(r, "/wrapped", Endpoint[Empty, rUser]{Run: func(context.Context, Empty) (rUser, error) {
		return rUser{}, errors.Join(errors.New("ctx"), &domainErr{"zip"})
	}})
	Get(r, "/other", Endpoint[Empty, rUser]{Run: func(context.Context, Empty) (rUser, error) { return rUser{}, errors.New("db down") }})
	Get(r, "/typed", Endpoint[Empty, rUser]{Run: func(context.Context, Empty) (rUser, error) { return rUser{}, errTaken }})

	w := get(t, r, "GET", "/d")
	b := w.Body.String()
	if w.Code != 409 || w.Header().Get("Content-Type") != "application/json" ||
		!strings.Contains(b, `"code":"DOMAIN_CONFLICT"`) || !strings.Contains(b, `"status":"failure"`) || !strings.Contains(b, `"data":{"field":"email"}`) {
		t.Fatalf("mapped: %d %s", w.Code, b)
	}
	if w = get(t, r, "GET", "/wrapped"); w.Code != 409 {
		t.Fatalf("wrapped: %d", w.Code)
	}
	if w = get(t, r, "GET", "/other"); w.Code != 500 || strings.Contains(w.Body.String(), "db down") {
		t.Fatalf("unmapped must stay generic: %d %s", w.Code, w.Body)
	}
	if w = get(t, r, "GET", "/typed"); w.Code != 409 || !strings.Contains(w.Body.String(), "EMAIL_TAKEN") {
		t.Fatalf("*errs.Error is not remapped: %d %s", w.Code, w.Body)
	}

	// Another router in the same process does not see this router's mappers.
	other := NewRouter()
	Get(other, "/d", Endpoint[Empty, rUser]{Run: func(context.Context, Empty) (rUser, error) { return rUser{}, &domainErr{"email"} }})
	if w = get(t, other, "GET", "/d"); w.Code != 500 {
		t.Fatalf("mappers must be per router: %d %s", w.Code, w.Body)
	}
}

// Groups share their router's mappers, and middleware that writes an error
// itself (WriteError) sees them too.
func TestErrorMapperReachesGroupsAndMiddleware(t *testing.T) {
	r := NewRouter()
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if req.Header.Get("X-Fail") != "" {
				WriteError(w, req, &domainErr{"header"})
				return
			}
			next.ServeHTTP(w, req)
		})
	})
	g := r.Group("/g")
	Get(g, "/d", Endpoint[Empty, rUser]{Run: func(context.Context, Empty) (rUser, error) { return rUser{}, &domainErr{"g"} }})
	r.UseErrorMapper(domainMapper) // registered after the routes: still applies
	if w := get(t, r, "GET", "/g/d"); w.Code != 409 {
		t.Fatalf("group: %d %s", w.Code, w.Body)
	}
	if w := get(t, r, "GET", "/g/d", "X-Fail", "1"); w.Code != 409 || !strings.Contains(w.Body.String(), `"field":"header"`) {
		t.Fatalf("middleware: %d %s", w.Code, w.Body)
	}
}

func TestErrorMapperBadStatusBecomes500(t *testing.T) {
	r := NewRouter()
	r.UseErrorMapper(func(error) (*errs.Error, bool) { return &errs.Error{HTTPStatus: 200}, true })
	Get(r, "/x", Endpoint[Empty, rUser]{Run: func(context.Context, Empty) (rUser, error) { return rUser{}, errors.New("x") }})
	w := get(t, r, "GET", "/x")
	if w.Code != 500 || !strings.Contains(w.Body.String(), `"code":"ERROR"`) || !strings.Contains(w.Body.String(), `"msg":"internal server error"`) {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
}
