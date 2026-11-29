package e2e

import (
	"net/http"
	"strings"
	"testing"
)

// cookieOf returns "name=value" of the Set-Cookie named name, or "".
func cookieOf(r resp, name string) string {
	for _, c := range (&http.Response{Header: r.hdr}).Cookies() {
		if c.Name == name && c.MaxAge >= 0 {
			return c.Name + "=" + c.Value
		}
	}
	return ""
}

func TestBrowserLoginSample(t *testing.T) {
	base, _ := startApp(t)
	b := base + "/api/v1/samples/browser"

	want(t, call(t, "POST", b+"/login", `{"username":"ada","password":"wrong"}`), 401, "INVALID_LOGIN")
	login := call(t, "POST", b+"/login", `{"username":"ada","password":"lovelace","remember_me":true}`)
	want(t, login, 200, "csrf_token")
	session, remember := cookieOf(login, "graft_session"), cookieOf(login, "graft_remember")
	if session == "" || remember == "" {
		t.Fatalf("login must set both cookies: %v", login.hdr.Values("Set-Cookie"))
	}
	if !strings.Contains(strings.Join(login.hdr.Values("Set-Cookie"), ";"), "HttpOnly") {
		t.Fatal("session cookies are HttpOnly")
	}
	csrf, _ := login.json(t)["csrf_token"].(string)

	want(t, call(t, "GET", b+"/me", "", "Cookie", session), 200, `"subject":"ada"`, `"source":"session"`)
	want(t, call(t, "GET", b+"/me", ""), 401, "UNAUTHENTICATED")

	// Unsafe requests by cookie need the CSRF token.
	want(t, call(t, "POST", b+"/notes", "", "Cookie", session), 403, "CSRF_FAILED")
	want(t, call(t, "POST", b+"/notes", "", "Cookie", session, "X-CSRF-Token", "forged"), 403, "CSRF_FAILED")
	want(t, call(t, "POST", b+"/notes", "", "Cookie", session, "X-CSRF-Token", csrf, "Origin", "http://evil.test"), 403, "CSRF_FAILED")
	want(t, call(t, "POST", b+"/notes", "", "Cookie", session, "X-CSRF-Token", csrf), 200, "saved")

	// With the session gone, the remember-me cookie signs the browser back in.
	other := call(t, "POST", b+"/login", `{"username":"ada","password":"lovelace"}`)
	otherCSRF, _ := other.json(t)["csrf_token"].(string)
	out := call(t, "POST", b+"/logout", "", "Cookie", cookieOf(other, "graft_session"), "X-CSRF-Token", otherCSRF)
	want(t, out, 200, "signed out")
	want(t, call(t, "GET", b+"/me", "", "Cookie", cookieOf(other, "graft_session")), 401)
	want(t, call(t, "GET", b+"/me", "", "Cookie", remember), 200, `"source":"remember"`)

	// Logging out with both cookies ends the session and forgets this browser.
	out = call(t, "POST", b+"/logout", "", "Cookie", session, "Cookie", remember, "X-CSRF-Token", csrf)
	want(t, out, 200)
	want(t, call(t, "GET", b+"/me", "", "Cookie", session), 401)
	want(t, call(t, "GET", b+"/me", "", "Cookie", remember), 401)
}
