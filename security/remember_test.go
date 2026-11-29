package security

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Octophyn/graft"
)

func newRemember(t *testing.T) (*RememberMe, *time.Time) {
	t.Helper()
	m, err := NewRememberMe(RememberConfig{CookieName: "rm", Lifetime: time.Hour, RotateAfter: time.Minute, Grace: 5 * time.Second},
		nil, func(_ context.Context, sub string) (graft.Identity, error) {
			switch sub {
			case "gone":
				return graft.Identity{}, fmt.Errorf("user deleted: %w", ErrIdentityGone)
			case "flaky":
				return graft.Identity{}, errors.New("users database is down")
			}
			return graft.Identity{Subject: sub, Roles: []string{"user"}}, nil
		}, nil)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	m.now = func() time.Time { return now }
	return m, &now
}

func serve(m *RememberMe, c *http.Cookie, method string, hdr map[string]string) (*httptest.ResponseRecorder, graft.Identity, bool, error) {
	var id graft.Identity
	var ok bool
	var err error
	rec := httptest.NewRecorder()
	h := m.Middleware()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, ok, err = m.Authenticator().Authenticate(r)
		w.WriteHeader(200)
	}))
	r := httptest.NewRequest(method, "http://svc/x", nil)
	r.AddCookie(c)
	for k, v := range hdr {
		r.Header.Set(k, v)
	}
	h.ServeHTTP(rec, r)
	return rec, id, ok, err
}

func TestRememberRotationAndTheft(t *testing.T) {
	m, now := newRemember(t)
	c0, err := m.Remember(context.Background(), graft.Identity{Subject: "ann"})
	if err != nil {
		t.Fatal(err)
	}

	_, id, ok, err := serve(m, c0, "GET", nil)
	if !ok || err != nil || id.Subject != "ann" || !id.HasRole("user") {
		t.Fatalf("first use: %+v %v %v", id, ok, err)
	}
	*now = now.Add(2 * time.Minute) // older than RotateAfter
	r1, _, ok, err := serve(m, c0, "GET", nil)
	if !ok || err != nil {
		t.Fatal(err)
	}
	cs := r1.Result().Cookies()
	if len(cs) != 1 || cs[0].Value == c0.Value {
		t.Fatalf("expected a rotated cookie, got %v", cs)
	}
	c1 := cs[0]
	// the old cookie is still accepted inside the grace period (parallel request)
	if _, _, ok, err := serve(m, c0, "GET", nil); !ok || err != nil {
		t.Fatalf("grace: %v %v", ok, err)
	}
	// after the grace period the old cookie means theft: it and the new one die
	*now = now.Add(time.Minute)
	if _, _, ok, err := serve(m, c0, "GET", nil); !ok || err == nil {
		t.Fatal("stale token must be rejected")
	}
	if _, _, ok, _ := serve(m, c1, "GET", nil); ok {
		t.Fatal("theft must revoke the legitimate token too")
	}
}

func TestRememberUnsafeNeedsOrigin(t *testing.T) {
	m, _ := newRemember(t)
	c, _ := m.Remember(context.Background(), graft.Identity{Subject: "ann"})
	if _, _, ok, err := serve(m, c, "POST", nil); ok || err == nil {
		t.Fatal("POST without Origin must be refused")
	}
	if _, _, ok, err := serve(m, c, "POST", map[string]string{"Origin": "https://evil.example"}); ok || err == nil {
		t.Fatal("foreign Origin must be refused")
	}
	if _, _, ok, err := serve(m, c, "POST", map[string]string{"Origin": "http://svc"}); !ok || err != nil {
		t.Fatalf("same origin POST: %v %v", ok, err)
	}
}

func TestRememberRefusedUserAndForget(t *testing.T) {
	m, _ := newRemember(t)
	gone, _ := m.Remember(context.Background(), graft.Identity{Subject: "gone"})
	if _, _, ok, err := serve(m, gone, "GET", nil); !ok || err == nil {
		t.Fatal("a user the loader refuses must be rejected")
	}
	c, _ := m.Remember(context.Background(), graft.Identity{Subject: "bob"})
	m.ForgetAll(context.Background(), "bob")
	if _, _, ok, _ := serve(m, c, "GET", nil); ok {
		t.Fatal("ForgetAll must end remembered logins")
	}
	if _, _, ok, _ := serve(m, &http.Cookie{Name: "rm", Value: "junk"}, "GET", nil); ok {
		t.Fatal("malformed cookie is no credentials")
	}
}

// A loader error other than ErrIdentityGone is an outage: 503, and the
// remembered login survives it.
func TestRememberTransientLoadErrorKeepsTheLogin(t *testing.T) {
	m, _ := newRemember(t)
	c, err := m.Remember(context.Background(), graft.Identity{Subject: "flaky"})
	if err != nil {
		t.Fatal(err)
	}
	_, _, ok, err := serve(m, c, "GET", nil)
	if !ok || !errors.As(err, new(unavailableErr)) {
		t.Fatalf("want an unavailable error, got ok=%v err=%v", ok, err)
	}
	series, _, _ := strings.Cut(c.Value, ".")
	if _, found, _ := m.store.Load(context.Background(), digest(series)); !found {
		t.Fatal("a transient error must not end the remembered login")
	}
}

// Parallel requests that all find the token due for rotation: exactly one
// rotates (and sends a new cookie), and whichever cookie the browser ends up
// with keeps working, instead of looking like theft.
func TestRememberConcurrentRotationIsNotTheft(t *testing.T) {
	m, now := newRemember(t)
	const n = 16
	bs := &barrierStore{MemoryRememberStore: NewMemoryRememberStore()}
	m.store = bs
	c, _ := m.Remember(context.Background(), graft.Identity{Subject: "ada"})
	*now = now.Add(2 * time.Minute) // past RotateAfter
	bs.arm(n)                       // every request loads the same token before any rotates

	var wg sync.WaitGroup
	var mu sync.Mutex
	var rotated []*http.Cookie
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, _, ok, err := serve(m, c, "GET", nil)
			if !ok || err != nil {
				t.Errorf("parallel request refused: %v", err)
			}
			mu.Lock()
			rotated = append(rotated, r.Result().Cookies()...)
			mu.Unlock()
		}()
	}
	wg.Wait()
	bs.wg = nil
	if len(rotated) != 1 {
		t.Fatalf("exactly one request must rotate, %d did", len(rotated))
	}
	*now = now.Add(time.Minute) // past Grace: only the rotated secret is good now
	if _, _, ok, err := serve(m, rotated[0], "GET", nil); !ok || err != nil {
		t.Fatalf("the rotated cookie must work: %v", err)
	}
}

// barrierStore holds each Load until n of them are waiting, so n requests all
// see the token before any of them rotates it: the race, made deterministic.
type barrierStore struct {
	*MemoryRememberStore
	wg *sync.WaitGroup
}

func (b *barrierStore) arm(n int) { b.wg = &sync.WaitGroup{}; b.wg.Add(n) }

func (b *barrierStore) Load(ctx context.Context, series string) (RememberToken, bool, error) {
	t, ok, err := b.MemoryRememberStore.Load(ctx, series)
	if wg := b.wg; wg != nil {
		wg.Done()
		wg.Wait()
	}
	return t, ok, err
}

// Forget ends the remembered login of the browser's own cookie, found by the
// middleware, whatever source authenticated the request.
func TestRememberForgetUsesTheRequestCookie(t *testing.T) {
	m, _ := newRemember(t)
	c, _ := m.Remember(context.Background(), graft.Identity{Subject: "ann"})
	other, _ := m.Remember(context.Background(), graft.Identity{Subject: "ann"}) // another browser
	var clear *http.Cookie
	h := m.Middleware()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var err error
		if clear, err = m.Forget(r.Context()); err != nil {
			t.Error(err)
		}
	}))
	r := httptest.NewRequest("POST", "http://svc/logout", nil)
	r.AddCookie(c)
	h.ServeHTTP(httptest.NewRecorder(), r)
	if clear == nil || clear.MaxAge >= 0 || clear.Name != "rm" {
		t.Fatalf("Forget must return a clearing cookie: %+v", clear)
	}
	if _, _, ok, _ := serve(m, c, "GET", nil); ok {
		t.Fatal("the forgotten cookie must no longer sign in")
	}
	if _, _, ok, err := serve(m, other, "GET", nil); !ok || err != nil {
		t.Fatalf("another browser's remembered login is untouched: %v", err)
	}
}
