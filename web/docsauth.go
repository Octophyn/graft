package web

import (
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"html/template"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Octophyn/graft/errs"
)

var errDocsLogin = errs.Unauthorized("DOCS_LOGIN_REQUIRED", "sign in to view the API documentation")

// docsHashPrefix is the PBKDF2-SHA256 hash format shared with the security module.
const docsHashPrefix = "$pbkdf2-sha256$"

const (
	docsSessionCookie = "graft_docs_session"
	docsLoginCookie   = "graft_docs_login"
	docsMaxFails      = 5
	docsFailWindow    = 15 * time.Minute
)

// verifyDocsPassword checks password against a "$pbkdf2-sha256$i=N$salt$key"
// hash in constant time. A malformed hash never verifies.
func verifyDocsPassword(password, encoded string) bool {
	rest, ok := strings.CutPrefix(encoded, docsHashPrefix)
	parts := strings.Split(rest, "$")
	if !ok || len(parts) != 3 || !strings.HasPrefix(parts[0], "i=") {
		return false
	}
	iter, err := strconv.Atoi(parts[0][2:])
	if err != nil || iter < 1 || iter > 10_000_000 {
		return false
	}
	enc := base64.RawStdEncoding
	salt, err1 := enc.DecodeString(parts[1])
	want, err2 := enc.DecodeString(parts[2])
	if err1 != nil || err2 != nil || len(want) == 0 {
		return false
	}
	got, err := pbkdf2.Key(sha256.New, password, salt, iter, len(want))
	return err == nil && subtle.ConstantTimeCompare(got, want) == 1
}

// docsGate is the login in front of Graft Docs.
type docsGate struct {
	accounts map[string]string // user -> hash
	secret   []byte
	ttl      time.Duration

	mu    sync.Mutex
	fails map[string]*docsFail // by client IP

	dummyOnce sync.Once
	dummy     string
}

type docsFail struct {
	n     int
	first time.Time
	until time.Time
}

func newDocsGate(accounts []docsAccount, c DocsSecure) *docsGate {
	g := &docsGate{accounts: map[string]string{}, ttl: c.SessionTTL, fails: map[string]*docsFail{}}
	for _, a := range accounts {
		g.accounts[a.user] = a.hash
	}
	if c.SessionSecret != "" {
		g.secret = []byte(c.SessionSecret)
	} else {
		g.secret = make([]byte, 32)
		_, _ = rand.Read(g.secret)
	}
	if g.ttl <= 0 {
		g.ttl = 8 * time.Hour
	}
	return g
}

func (g *docsGate) mac(parts ...string) string {
	m := hmac.New(sha256.New, g.secret)
	for _, p := range parts {
		m.Write([]byte(p))
		m.Write([]byte{0})
	}
	return hex.EncodeToString(m.Sum(nil))
}

func randToken() string {
	b := make([]byte, 24)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

// session returns the logged-in user and the raw cookie value.
func (g *docsGate) session(r *http.Request) (user, raw string, ok bool) {
	c, err := r.Cookie(docsSessionCookie)
	if err != nil {
		return "", "", false
	}
	payload, sig, found := strings.Cut(c.Value, ".")
	if !found || subtle.ConstantTimeCompare([]byte(sig), []byte(g.mac("session", payload))) != 1 {
		return "", "", false
	}
	b, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil {
		return "", "", false
	}
	u, exp, found := strings.Cut(string(b), "|")
	n, err := strconv.ParseInt(exp, 10, 64)
	if !found || err != nil || time.Now().Unix() >= n {
		return "", "", false
	}
	if _, exists := g.accounts[u]; !exists { // removing an account ends its sessions
		return "", "", false
	}
	return u, c.Value, true
}

func (g *docsGate) setSession(w http.ResponseWriter, r *http.Request, user string) {
	payload := base64.RawURLEncoding.EncodeToString([]byte(user + "|" + strconv.FormatInt(time.Now().Add(g.ttl).Unix(), 10)))
	http.SetCookie(w, &http.Cookie{Name: docsSessionCookie, Value: payload + "." + g.mac("session", payload),
		Path: DocsPath, HttpOnly: true, SameSite: http.SameSiteStrictMode, Secure: r.TLS != nil, MaxAge: int(g.ttl.Seconds())})
}

func (g *docsGate) clearSession(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{Name: docsSessionCookie, Path: DocsPath, HttpOnly: true, SameSite: http.SameSiteStrictMode, Secure: r.TLS != nil, MaxAge: -1})
}

// csrf is the token a logged-in page sends with POST /logout.
func (g *docsGate) csrf(raw string) string { return g.mac("csrf", raw) }

func clientIP(r *http.Request) string {
	h, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return h
}

// locked reports whether ip is locked out after repeated failed logins.
func (g *docsGate) locked(ip string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	f := g.fails[ip]
	return f != nil && time.Now().Before(f.until)
}

func (g *docsGate) fail(ip string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := time.Now()
	if len(g.fails) > 10_000 { // bound memory under a spray of addresses
		for k, v := range g.fails {
			if now.After(v.until) && now.Sub(v.first) > docsFailWindow {
				delete(g.fails, k)
			}
		}
	}
	f := g.fails[ip]
	if f == nil || now.Sub(f.first) > docsFailWindow {
		f = &docsFail{first: now}
		g.fails[ip] = f
	}
	f.n++
	if f.n >= docsMaxFails {
		f.until = now.Add(docsFailWindow)
	}
}

func (g *docsGate) succeed(ip string) {
	g.mu.Lock()
	delete(g.fails, ip)
	g.mu.Unlock()
}

// check verifies a username and password. Unknown users still pay for one hash
// so response time does not reveal which usernames exist.
func (g *docsGate) check(user, password string) bool {
	hash, ok := g.accounts[user]
	if !ok {
		g.dummyOnce.Do(func() {
			// A well-formed hash of a random password, at the strength of the real ones.
			salt := make([]byte, 16)
			_, _ = rand.Read(salt)
			key, _ := pbkdf2.Key(sha256.New, randToken(), salt, 600_000, 32)
			enc := base64.RawStdEncoding
			g.dummy = docsHashPrefix + "i=600000$" + enc.EncodeToString(salt) + "$" + enc.EncodeToString(key)
		})
		verifyDocsPassword(password, g.dummy)
		return false
	}
	return verifyDocsPassword(password, hash)
}

// guard wraps a docs handler: without a valid session, page loads go to the
// login page and everything else gets 401.
func (g *docsGate) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		docsSecureHeaders(w)
		if _, _, ok := g.session(r); ok {
			next.ServeHTTP(w, r)
			return
		}
		if r.Method == http.MethodGet && strings.Contains(r.Header.Get("Accept"), "text/html") {
			http.Redirect(w, r, DocsPath+"/login", http.StatusSeeOther)
			return
		}
		w.Header().Set("WWW-Authenticate", `Cookie realm="Graft Docs"`)
		WriteError(w, r, errDocsLogin)
	})
}

func docsSecureHeaders(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Referrer-Policy", "no-referrer")
}

var loginTmpl = template.Must(template.New("login").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<title>Sign in · Graft Docs</title>
<style>
:root{--bg:#fff;--fg:#1c2330;--muted:#667085;--line:#e4e7ec;--panel:#f7f8fa;--accent:#2a6df4;--bad:#c0392b}
@media (prefers-color-scheme:dark){:root{--bg:#10141b;--fg:#e6e9ef;--muted:#8b95a7;--line:#252c38;--panel:#171c25;--accent:#6b9bff;--bad:#ef7b6d}}
body{margin:0;min-height:100vh;display:grid;place-items:center;background:var(--bg);color:var(--fg);font:14px/1.5 system-ui,-apple-system,Segoe UI,Roboto,sans-serif}
form{width:320px;background:var(--panel);border:1px solid var(--line);border-radius:10px;padding:24px}
h1{font-size:18px;margin:0 0 2px}p{margin:0 0 16px;color:var(--muted)}
label{display:block;font-size:12px;color:var(--muted);margin:12px 0 3px}
input{width:100%;box-sizing:border-box;padding:8px 10px;border:1px solid var(--line);border-radius:6px;background:var(--bg);color:var(--fg);font:inherit}
button{width:100%;margin-top:18px;background:var(--accent);color:#fff;border:0;border-radius:6px;padding:9px;font-weight:600;cursor:pointer}
.err{color:var(--bad);margin-top:12px;font-size:13px}
</style></head><body>
<form method="post" action="` + DocsPath + `/login">
<h1>{{.App}}</h1><p>Sign in to view the API documentation.</p>
<input type="hidden" name="csrf" value="{{.CSRF}}">
<label for="u">Username</label><input id="u" name="username" autocomplete="username" autofocus required>
<label for="p">Password</label><input id="p" name="password" type="password" autocomplete="current-password" required>
<button type="submit">Sign in</button>
{{if .Error}}<div class="err" role="alert">{{.Error}}</div>{{end}}
</form></body></html>`))

func (g *docsGate) renderLogin(w http.ResponseWriter, r *http.Request, app, msg string, status int) {
	nonce := randToken()
	http.SetCookie(w, &http.Cookie{Name: docsLoginCookie, Value: nonce, Path: DocsPath, HttpOnly: true, SameSite: http.SameSiteStrictMode, Secure: r.TLS != nil, MaxAge: 900})
	docsSecureHeaders(w)
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; form-action 'self'; frame-ancestors 'none'")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_ = loginTmpl.Execute(w, map[string]string{"App": orDefault(app, "API"), "CSRF": g.mac("login", nonce), "Error": msg})
}

func orDefault(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

// mount registers the login, logout and (guarded) routes on r.
func (g *docsGate) mount(r *Router, app string, meta *Route) {
	r.handle("GET "+DocsPath+"/login", http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if _, _, ok := g.session(req); ok {
			http.Redirect(w, req, DocsPath+"/", http.StatusSeeOther)
			return
		}
		g.renderLogin(w, req, app, "", http.StatusOK)
	}), meta)
	r.handle("POST "+DocsPath+"/login", http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		ip := clientIP(req)
		if g.locked(ip) {
			g.renderLogin(w, req, app, "Too many failed attempts. Try again later.", http.StatusTooManyRequests)
			return
		}
		req.Body = http.MaxBytesReader(w, req.Body, 8<<10)
		if err := req.ParseForm(); err != nil {
			g.renderLogin(w, req, app, "Bad request.", http.StatusBadRequest)
			return
		}
		nonce, err := req.Cookie(docsLoginCookie)
		if err != nil || subtle.ConstantTimeCompare([]byte(req.PostFormValue("csrf")), []byte(g.mac("login", nonce.Value))) != 1 {
			g.renderLogin(w, req, app, "Your sign-in page expired. Please try again.", http.StatusForbidden)
			return
		}
		user := req.PostFormValue("username")
		if !g.check(user, req.PostFormValue("password")) {
			g.fail(ip)
			g.renderLogin(w, req, app, "Invalid username or password.", http.StatusUnauthorized)
			return
		}
		g.succeed(ip)
		http.SetCookie(w, &http.Cookie{Name: docsLoginCookie, Path: DocsPath, MaxAge: -1})
		g.setSession(w, req, user)
		http.Redirect(w, req, DocsPath+"/", http.StatusSeeOther)
	}), meta)
	r.handle("POST "+DocsPath+"/logout", g.guard(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		_, raw, _ := g.session(req)
		if subtle.ConstantTimeCompare([]byte(req.Header.Get("X-CSRF-Token")), []byte(g.csrf(raw))) != 1 {
			WriteError(w, req, errs.Forbidden("CSRF_FAILED", "the request failed the cross-site request forgery check"))
			return
		}
		g.clearSession(w, req)
		WriteData(w, req, http.StatusOK, nil)
	})), meta)
}
