package security

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/web"
)

func limitedRoute(r *web.Router, path string, spec *web.RateLimitSpec) {
	web.Get(r, path, web.Endpoint[web.Empty, web.Empty]{Name: strings.TrimPrefix(path, "/"), Public: true, RateLimit: spec, Run: ok})
}

func TestRouteRateLimitPerCaller(t *testing.T) {
	h, err := startAccess(t, func(r *web.Router) {
		limitedRoute(r, "/login", web.PerMinute(2))
		limitedRoute(r, "/byip", web.PerMinute(2).CountByIP())
	}, apiKeySource())
	if err != nil {
		t.Fatal(err)
	}
	for i := range 2 {
		if code, body, _ := h.do(t, "GET", "/login"); code != 200 {
			t.Fatalf("anonymous %d: %d %s", i, code, body)
		}
	}
	code, body, hdr := h.do(t, "GET", "/login")
	if code != http.StatusTooManyRequests || !strings.Contains(body, "RATE_LIMITED") || hdr.Get("Retry-After") == "" {
		t.Fatalf("anonymous past the limit: %d %s %v", code, body, hdr)
	}
	// A signed-in caller is counted by identity, not by the shared IP.
	for i := range 2 {
		if code, body, _ := h.do(t, "GET", "/login", "X-API-Key", apiKey); code != 200 {
			t.Fatalf("authenticated %d: %d %s", i, code, body)
		}
	}
	if code, _, _ := h.do(t, "GET", "/login", "X-API-Key", apiKey); code != http.StatusTooManyRequests {
		t.Fatalf("authenticated past its own limit: %d", code)
	}
	if !strings.Contains(h.logs.String(), "rate_limited") {
		t.Fatal("a refusal is audited")
	}

	// CountByIP: identity does not give a separate bucket.
	h.do(t, "GET", "/byip")
	h.do(t, "GET", "/byip")
	if code, _, _ := h.do(t, "GET", "/byip", "X-API-Key", apiKey); code != http.StatusTooManyRequests {
		t.Fatalf("CountByIP counts the authenticated caller by IP: %d", code)
	}
}

func TestRouteRateLimitTrustedProxy(t *testing.T) {
	spec := web.PerMinute(1)
	req := func(xff string) *http.Request {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = "10.0.0.9:5000" // the proxy
		r.Header.Set("X-Forwarded-For", xff)
		return r
	}
	g := &guard{trustProxy: true, proxyHops: 1}
	if ok, _ := g.allow(req("203.0.113.1"), spec, graft.Identity{}, false); !ok {
		t.Fatal("first client")
	}
	if ok, _ := g.allow(req("203.0.113.2"), spec, graft.Identity{}, false); !ok {
		t.Fatal("behind a trusted proxy each client has its own bucket")
	}
	if ok, wait := g.allow(req("203.0.113.1"), spec, graft.Identity{}, false); ok || wait <= 0 {
		t.Fatalf("the first client again: %v %v", ok, wait)
	}
	untrusted := &guard{}
	untrusted.allow(req("203.0.113.1"), spec, graft.Identity{}, false)
	if ok, _ := untrusted.allow(req("203.0.113.2"), spec, graft.Identity{}, false); ok {
		t.Fatal("without trust the header is ignored: one bucket for the proxy address")
	}
}
