package security

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"log/slog"
	"net/http"
	"net/mail"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/Octophyn/graft/errs"
	"github.com/Octophyn/graft/web"
)

// LinkSender delivers a sign-in link (email, SMS, chat). The application
// supplies it; Graft never sends mail itself.
//
// Experimental: the magic link is a Flow, and goes with it (see Flow).
type LinkSender interface {
	SendLink(ctx context.Context, address, link string, expires time.Time) error
}

// LinkSenderFunc adapts a function to a LinkSender.
//
// Experimental: see LinkSender.
type LinkSenderFunc func(ctx context.Context, address, link string, expires time.Time) error

// SendLink implements LinkSender.
func (f LinkSenderFunc) SendLink(ctx context.Context, address, link string, expires time.Time) error {
	return f(ctx, address, link, expires)
}

// OneTimeStore keeps single-use tokens by digest. Consume must be atomic: of two
// concurrent calls for the same key only one gets ok=true.
//
// Experimental: see LinkSender.
type OneTimeStore interface {
	Put(ctx context.Context, key, address string, ttl time.Duration) error
	Consume(ctx context.Context, key string) (address string, ok bool, err error)
}

type memOTP struct {
	address string
	expires time.Time
}

// MemoryOneTimeStore is an in-process OneTimeStore (single instance only).
//
// Experimental: see LinkSender.
type MemoryOneTimeStore struct {
	mu sync.Mutex
	m  map[string]memOTP
}

// NewMemoryOneTimeStore returns an empty store.
//
// Experimental: see LinkSender.
func NewMemoryOneTimeStore() *MemoryOneTimeStore { return &MemoryOneTimeStore{m: map[string]memOTP{}} }

// Put implements OneTimeStore.
func (s *MemoryOneTimeStore) Put(_ context.Context, key, address string, ttl time.Duration) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	if len(s.m) >= 100_000 {
		for k, v := range s.m {
			if !v.expires.After(now) {
				delete(s.m, k)
			}
		}
		if len(s.m) >= 100_000 {
			return errors.New("too many pending links")
		}
	}
	s.m[key] = memOTP{address, now.Add(ttl)}
	return nil
}

// Consume implements OneTimeStore.
func (s *MemoryOneTimeStore) Consume(_ context.Context, key string) (string, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.m[key]
	delete(s.m, key)
	if !ok || !v.expires.After(time.Now()) {
		return "", false, nil
	}
	return v.address, true, nil
}

// MagicLinkConfig configures the passwordless "email me a link" login flow.
//
// Experimental: see LinkSender.
type MagicLinkConfig struct {
	// BaseURL is the public URL of this service (https://app.example.com).
	BaseURL string
	// Path is the route prefix (default "/magic"): POST {Path}/request asks for
	// a link, GET {Path}/verify shows a confirmation page and POST {Path}/verify
	// completes the login.
	Path string
	// LinkURL, when set, is where the emailed link points (a front-end page that
	// POSTs the token to {Path}/verify). Default: BaseURL + Path + "/verify".
	LinkURL string
	// TTL is how long a link works (default 15m).
	TTL time.Duration
	// Cooldown is the shortest gap between links to one address (default 60s).
	Cooldown time.Duration
	// Sender delivers the link. Required.
	Sender LinkSender
	// Allow, when set, decides whether to send a link to an address (for a
	// sign-up allow-list). The response never reveals the answer.
	Allow func(ctx context.Context, address string) bool
	// Establisher and Mapper complete the login as for any flow. Required and
	// optional (DefaultIdentityMapper) respectively.
	Establisher Establisher
	Mapper      IdentityMapper
	// Store keeps the pending tokens (default: in memory).
	Store OneTimeStore
	// TrustedOrigins are origins (https://app.example.com) other than BaseURL's
	// and LinkURL's that may POST {Path}/verify, for a front end elsewhere. A
	// browser POST from any other origin is refused (login CSRF: a foreign page
	// signing the victim in to the attacker's account).
	TrustedOrigins []string
	// Insecure allows an http:// BaseURL (local development only).
	Insecure bool
	Logger   *slog.Logger
}

type magicLink struct {
	c       MagicLinkConfig
	mu      sync.Mutex
	last    map[string]time.Time
	now     func() time.Time
	origins map[string]bool
	slots   chan struct{}  // bounds deliveries in flight
	pending sync.WaitGroup // deliveries in flight (tests wait on it)
}

// maxDeliveries bounds the link deliveries running at once. Beyond it a
// request is still answered the same way and the link is not sent (logged):
// a flood must not pile up goroutines behind a slow mail server.
const maxDeliveries = 64

// deliveryTimeout bounds one delivery (the Allow check, the store and the
// sender) after the response has gone.
const deliveryTimeout = 30 * time.Second

// NewMagicLink returns the magic-link login flow. Register it with WithFlows.
// Links are single-use, expire, and are stored only as digests. The request
// endpoint answers identically, and before any check of the address runs, whether
// or not the address is known or allowed, so it cannot be used to discover
// accounts; the link is sent in the background. A link opens a confirmation page
// rather than logging in on GET, so mail scanners that prefetch links do not
// spend them. Put the request endpoint behind the rate limiter.
//
// Experimental: see LinkSender.
func NewMagicLink(c MagicLinkConfig) (Flow, error) {
	if c.Sender == nil || c.Establisher == nil {
		return nil, errors.New("security: a magic link needs a Sender and an Establisher")
	}
	u, err := url.Parse(c.BaseURL)
	if err != nil || u.Host == "" || (u.Scheme != "https" && !(c.Insecure && u.Scheme == "http")) {
		return nil, fmt.Errorf("security: magic link BaseURL %q must be https:// (Insecure allows http)", c.BaseURL)
	}
	c.BaseURL = strings.TrimRight(c.BaseURL, "/")
	if c.Path == "" {
		c.Path = "/magic"
	}
	c.Path = "/" + strings.Trim(c.Path, "/")
	if c.LinkURL == "" {
		c.LinkURL = c.BaseURL + c.Path + "/verify"
	}
	if c.TTL <= 0 {
		c.TTL = 15 * time.Minute
	}
	if c.Cooldown <= 0 {
		c.Cooldown = time.Minute
	}
	if c.Mapper == nil {
		c.Mapper = DefaultIdentityMapper
	}
	if c.Store == nil {
		c.Store = NewMemoryOneTimeStore()
	}
	if c.Logger == nil {
		c.Logger = slog.Default()
	}
	m := &magicLink{c: c, last: map[string]time.Time{}, now: time.Now, origins: map[string]bool{}, slots: make(chan struct{}, maxDeliveries)}
	for _, o := range append([]string{c.BaseURL, c.LinkURL}, c.TrustedOrigins...) {
		u, err := url.Parse(o)
		if err != nil || u.Scheme == "" || u.Host == "" {
			return nil, fmt.Errorf("security: magic link origin %q must look like https://host[:port]", o)
		}
		m.origins[strings.ToLower(u.Scheme+"://"+u.Host)] = true
	}
	return m, nil
}

func (m *magicLink) Name() string { return "magic-link" }

func (m *magicLink) Mount(r *web.Router) error {
	r.HandleFunc("POST "+m.c.Path+"/request", m.request)
	r.HandleFunc("GET "+m.c.Path+"/verify", m.page)
	r.HandleFunc("POST "+m.c.Path+"/verify", m.verify)
	return nil
}

func tokenDigest(t string) string {
	h := sha256.Sum256([]byte(t))
	return hex.EncodeToString(h[:])
}

// cooldown reports whether a link may be sent to addr now, and records it.
func (m *magicLink) cooldown(addr string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	if t, ok := m.last[addr]; ok && now.Sub(t) < m.c.Cooldown {
		return false
	}
	if len(m.last) >= 50_000 {
		for k, t := range m.last {
			if now.Sub(t) >= m.c.Cooldown {
				delete(m.last, k)
			}
		}
	}
	if len(m.last) < 50_000 {
		m.last[addr] = now
	}
	return true
}

func readField(w http.ResponseWriter, r *http.Request, name string) (string, error) {
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	if strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		b, err := io.ReadAll(r.Body)
		if err != nil {
			return "", err
		}
		var m map[string]string
		if err := json.Unmarshal(b, &m); err != nil {
			return "", err
		}
		return m[name], nil
	}
	if err := r.ParseForm(); err != nil {
		return "", err
	}
	return r.PostForm.Get(name), nil
}

func (m *magicLink) request(w http.ResponseWriter, r *http.Request) {
	raw, err := readField(w, r, "email")
	a, perr := mail.ParseAddress(strings.TrimSpace(raw))
	if err != nil || perr != nil || len(a.Address) > 254 {
		web.WriteError(w, r, errs.BadRequest("INVALID_ADDRESS", "a valid email address is required"))
		return
	}
	addr := strings.ToLower(a.Address)
	// The answer is the same whatever happens next, and it goes out before
	// anything that depends on the address runs (the Allow check, the cooldown,
	// the store, the mail server), so neither its content nor its timing says
	// whether the address can sign in.
	select {
	case m.slots <- struct{}{}:
		m.pending.Add(1)
		go func(ctx context.Context) {
			defer func() { <-m.slots; m.pending.Done() }()
			ctx, cancel := context.WithTimeout(ctx, deliveryTimeout)
			defer cancel()
			m.deliver(ctx, addr)
		}(context.WithoutCancel(r.Context()))
	default:
		m.c.Logger.Warn("security: magic link not sent: too many deliveries in flight")
	}
	w.Header().Set("Cache-Control", "no-store")
	WriteEstablishedStatus(w, r, http.StatusAccepted, "if the address can sign in, a link was sent", nil)
}

// deliver decides whether addr gets a link and sends it.
func (m *magicLink) deliver(ctx context.Context, addr string) {
	if m.c.Allow != nil && !m.c.Allow(ctx, addr) || !m.cooldown(addr) {
		return
	}
	tok, err := randomToken()
	if err == nil {
		err = m.c.Store.Put(ctx, tokenDigest(tok), addr, m.c.TTL)
	}
	if err == nil {
		exp := m.now().Add(m.c.TTL)
		err = m.c.Sender.SendLink(ctx, addr, m.c.LinkURL+"?token="+url.QueryEscape(tok), exp)
	}
	if err != nil {
		m.c.Logger.Error("security: magic link not sent", "error", err)
	}
}

// originAllowed reports whether a browser request comes from this service or a
// trusted origin. A request without Origin (not a browser, or an old one) is
// allowed; "null" (a sandboxed or privacy-redirected page) is not.
func (m *magicLink) originAllowed(r *http.Request) bool {
	o := r.Header.Get("Origin")
	if o == "" {
		return true
	}
	u, err := url.Parse(o)
	if err != nil || u.Host == "" {
		return false
	}
	return strings.EqualFold(u.Host, r.Host) || m.origins[strings.ToLower(u.Scheme+"://"+u.Host)]
}

// page is the confirmation page a link opens: it spends nothing on GET.
func (m *magicLink) page(w http.ResponseWriter, r *http.Request) {
	tok := r.URL.Query().Get("token")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; form-action 'self'")
	fmt.Fprintf(w, `<!doctype html><meta charset=utf-8><title>Sign in</title><form method=post action="%s"><input type=hidden name=token value="%s"><button>Continue signing in</button></form>`,
		html.EscapeString(m.c.Path+"/verify"), html.EscapeString(tok))
}

func (m *magicLink) verify(w http.ResponseWriter, r *http.Request) {
	if !m.originAllowed(r) {
		m.c.Logger.Warn("security: magic link verification from a foreign origin refused", "origin", r.Header.Get("Origin"))
		web.WriteError(w, r, errCSRF)
		return
	}
	tok, err := readField(w, r, "token")
	if err != nil || tok == "" || len(tok) > 200 {
		web.WriteError(w, r, errs.BadRequest("INVALID_LINK", "the sign-in link is invalid or has expired"))
		return
	}
	addr, ok, err := m.c.Store.Consume(r.Context(), tokenDigest(tok))
	if err != nil {
		web.WriteError(w, r, errs.Unavailable("LINK_STORE_UNAVAILABLE", "try again shortly"))
		return
	}
	if !ok {
		web.WriteError(w, r, errs.Unauthorized("INVALID_LINK", "the sign-in link is invalid or has expired"))
		return
	}
	id, err := m.c.Mapper(r.Context(), Principal{Provider: "magic-link", Subject: addr, Email: addr, EmailVerified: true})
	if err != nil {
		m.c.Logger.Info("security: magic link login refused by the identity mapper", "error", err)
		web.WriteError(w, r, errs.Forbidden("LOGIN_REFUSED", "this account may not sign in"))
		return
	}
	fields, err := m.c.Establisher.Establish(w, r, id)
	if err != nil {
		web.WriteError(w, r, errs.Internal(err))
		return
	}
	m.c.Logger.Info("security: magic link login", "subject", id.Subject)
	WriteEstablished(w, r, fields)
}
