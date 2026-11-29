package security

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/web"
)

type testFlow struct {
	name string
	est  Establisher
}

func (f testFlow) Name() string { return f.name }
func (f testFlow) Mount(r *web.Router) error {
	r.HandleFunc("GET /login/"+f.name, func(w http.ResponseWriter, req *http.Request) {
		fields, err := f.est.Establish(w, req, graft.Identity{Subject: "ann", Roles: []string{"user"}})
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		WriteEstablished(w, req, fields)
	})
	return nil
}

func TestFlowsMountAndEstablish(t *testing.T) {
	router := web.NewRouter()
	cfg := Config{DefaultAccess: "authenticated", Session: SessionConfig{Enabled: true, CookieName: "sid", IdleTimeout: 3600e9, AbsoluteTimeout: 3600e9}}
	var sec *Security
	est := EstablisherFunc(func(w http.ResponseWriter, r *http.Request, id graft.Identity) (map[string]any, error) {
		c, csrf, err := sec.Sessions().Start(r.Context(), id)
		if err != nil {
			return nil, err
		}
		http.SetCookie(w, c)
		return map[string]any{"csrf_token": csrf}, nil
	})
	var err error
	sec, err = New(cfg, slog.Default(), router, WithFlows(testFlow{name: "t", est: est}))
	if err != nil {
		t.Fatal(err)
	}
	// the flow route is reachable without authentication
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest("GET", "/login/t", nil))
	if rec.Code != 200 || len(rec.Result().Cookies()) != 1 {
		t.Fatalf("flow route: %d cookies=%d body=%s", rec.Code, len(rec.Result().Cookies()), rec.Body)
	}
	if _, err := New(cfg, slog.Default(), web.NewRouter(), WithFlows(testFlow{name: "d"}, testFlow{name: "d"})); err == nil {
		t.Fatal("duplicate flow names must fail")
	}
	id, _ := DefaultIdentityMapper(nil, Principal{Provider: "google", Subject: "42", Email: "a@b.c", EmailVerified: true})
	if id.Subject != "google:42" || id.Claims["email"] != "a@b.c" {
		t.Fatalf("mapper: %+v", id)
	}
}
