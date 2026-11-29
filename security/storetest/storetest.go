// Package storetest checks implementations of the security module's store
// interfaces against their contracts. Run it from your store's tests:
//
//	func TestRedisSessionStore(t *testing.T) {
//	    storetest.SessionStore(t, func(t *testing.T) security.SessionStore { return newRedisStore(t) })
//	}
//
// Each check gets a fresh store from the constructor, so stores may share a
// backing database as long as the constructor isolates them (a key prefix, a
// table per test). The expiry checks wait about two seconds in total.
package storetest

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Octophyn/graft/security"
)

// expiryTTL is the lifetime used by the expiry checks: long enough for a
// store with whole-second TTLs, short enough to keep the suite quick.
const expiryTTL = time.Second

func ctx() context.Context { return context.Background() }

func key(i int) string { return fmt.Sprintf("%064x", i) } // shaped like the SHA-256 digests the module uses

// SessionStore checks a SessionStore: round trips, expiry, Touch never
// reviving a deleted or expired session, Delete, and concurrent use. When the
// store also implements SubjectSessionStore, SessionsOf is checked too.
func SessionStore(t *testing.T, newStore func(t *testing.T) security.SessionStore) {
	t.Helper()
	now := time.Now().Truncate(time.Second)
	data := security.SessionData{Subject: "ada", Roles: []string{"admin"}, Scopes: []string{"orders:read"},
		Claims: map[string]any{"email": "ada@example.com"}, CSRF: "csrf-token", Created: now, LastSeen: now}

	t.Run("missing", func(t *testing.T) {
		s := newStore(t)
		if _, ok, err := s.Load(ctx(), key(1)); ok || err != nil {
			t.Fatalf("Load of an unknown key: ok=%v err=%v, want false, nil", ok, err)
		}
		if err := s.Delete(ctx(), key(1)); err != nil {
			t.Fatalf("Delete of an unknown key must not fail: %v", err)
		}
	})

	t.Run("round trip", func(t *testing.T) {
		s := newStore(t)
		if err := s.Save(ctx(), key(1), data, time.Hour); err != nil {
			t.Fatal(err)
		}
		got, ok, err := s.Load(ctx(), key(1))
		if err != nil || !ok {
			t.Fatalf("Load after Save: ok=%v err=%v", ok, err)
		}
		if got.Subject != data.Subject || !slices.Equal(got.Roles, data.Roles) || !slices.Equal(got.Scopes, data.Scopes) ||
			got.CSRF != data.CSRF || !got.Created.Equal(data.Created) || !got.LastSeen.Equal(data.LastSeen) ||
			fmt.Sprint(got.Claims["email"]) != "ada@example.com" {
			t.Fatalf("Load returned %+v, saved %+v", got, data)
		}
		got.Roles[0] = "changed"
		again, _, _ := s.Load(ctx(), key(1))
		if again.Roles[0] != "admin" {
			t.Fatal("a loaded session must be a copy: changing it changed the store")
		}
	})

	t.Run("expiry", func(t *testing.T) {
		s := newStore(t)
		if err := s.Save(ctx(), key(1), data, expiryTTL); err != nil {
			t.Fatal(err)
		}
		time.Sleep(expiryTTL + 500*time.Millisecond)
		if _, ok, err := s.Load(ctx(), key(1)); ok || err != nil {
			t.Fatalf("a session past its ttl must be gone: ok=%v err=%v", ok, err)
		}
	})

	t.Run("touch", func(t *testing.T) {
		s := newStore(t)
		if err := s.Save(ctx(), key(1), data, expiryTTL); err != nil {
			t.Fatal(err)
		}
		later := now.Add(time.Minute)
		if err := s.Touch(ctx(), key(1), later, time.Hour); err != nil {
			t.Fatal(err)
		}
		time.Sleep(expiryTTL + 500*time.Millisecond)
		got, ok, err := s.Load(ctx(), key(1))
		if err != nil || !ok {
			t.Fatalf("Touch must extend the lifetime: ok=%v err=%v", ok, err)
		}
		if !got.LastSeen.Equal(later) || got.Subject != "ada" {
			t.Fatalf("Touch must set LastSeen and keep the rest: %+v", got)
		}
		if err := s.Touch(ctx(), key(2), later, time.Hour); err != nil {
			t.Fatalf("Touch of an unknown key must not fail: %v", err)
		}
		if _, ok, _ := s.Load(ctx(), key(2)); ok {
			t.Fatal("Touch must not create a session")
		}
		if err := s.Delete(ctx(), key(1)); err != nil {
			t.Fatal(err)
		}
		_ = s.Touch(ctx(), key(1), later, time.Hour) // a request in flight during logout
		if _, ok, _ := s.Load(ctx(), key(1)); ok {
			t.Fatal("Touch must not bring a deleted session back")
		}
	})

	t.Run("concurrent", func(t *testing.T) {
		s := newStore(t)
		var wg sync.WaitGroup
		for i := range 32 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				k := key(100 + i%8)
				if err := s.Save(ctx(), k, data, time.Hour); err != nil {
					t.Error(err)
				}
				if _, _, err := s.Load(ctx(), k); err != nil {
					t.Error(err)
				}
				if err := s.Touch(ctx(), k, now, time.Hour); err != nil {
					t.Error(err)
				}
			}()
		}
		wg.Wait()
	})

	if _, ok := newStore(t).(security.SubjectSessionStore); !ok {
		return
	}
	t.Run("sessions of a subject", func(t *testing.T) {
		s := newStore(t).(security.SubjectSessionStore)
		other := data
		other.Subject = "bob"
		_ = s.Save(ctx(), key(1), data, time.Hour)
		_ = s.Save(ctx(), key(2), data, time.Hour)
		_ = s.Save(ctx(), key(3), other, time.Hour)
		_ = s.Save(ctx(), key(4), data, expiryTTL)
		_ = s.Delete(ctx(), key(2))
		time.Sleep(expiryTTL + 500*time.Millisecond)
		list, err := s.SessionsOf(ctx(), "ada")
		if err != nil {
			t.Fatal(err)
		}
		var keys []string
		for _, e := range list {
			keys = append(keys, e.Key)
			if !e.Created.Equal(now) {
				t.Errorf("SessionInfo.Created = %v, want %v", e.Created, now)
			}
		}
		if !reflect.DeepEqual(keys, []string{key(1)}) {
			t.Fatalf("SessionsOf(ada) = %v, want only the live, undeleted session %v", keys, key(1))
		}
	})
}

// RememberStore checks a RememberStore: round trips, Rotate as an atomic
// compare-and-swap (of concurrent rotations from one hash exactly one
// succeeds), Delete and DeleteSubject.
func RememberStore(t *testing.T, newStore func(t *testing.T) security.RememberStore) {
	t.Helper()
	now := time.Now().Truncate(time.Second)
	tok := security.RememberToken{Subject: "ada", Hash: "h1", Created: now, Rotated: now, Expires: now.Add(time.Hour)}

	t.Run("round trip", func(t *testing.T) {
		s := newStore(t)
		if _, ok, err := s.Load(ctx(), key(1)); ok || err != nil {
			t.Fatalf("Load of an unknown series: ok=%v err=%v", ok, err)
		}
		if err := s.Save(ctx(), key(1), tok); err != nil {
			t.Fatal(err)
		}
		got, ok, err := s.Load(ctx(), key(1))
		if err != nil || !ok || got.Subject != "ada" || got.Hash != "h1" || got.PrevHash != "" ||
			!got.Created.Equal(now) || !got.Rotated.Equal(now) || !got.Expires.Equal(tok.Expires) {
			t.Fatalf("Load returned %+v %v %v, saved %+v", got, ok, err, tok)
		}
	})

	t.Run("rotate", func(t *testing.T) {
		s := newStore(t)
		_ = s.Save(ctx(), key(1), tok)
		next := tok
		next.PrevHash, next.Hash, next.Rotated = "h1", "h2", now.Add(time.Minute)
		if ok, err := s.Rotate(ctx(), key(1), "wrong", next); ok || err != nil {
			t.Fatalf("Rotate from a hash that is not current must not write: ok=%v err=%v", ok, err)
		}
		if ok, err := s.Rotate(ctx(), key(1), "h1", next); !ok || err != nil {
			t.Fatalf("Rotate from the current hash: ok=%v err=%v", ok, err)
		}
		got, _, _ := s.Load(ctx(), key(1))
		if got.Hash != "h2" || got.PrevHash != "h1" || !got.Rotated.Equal(next.Rotated) {
			t.Fatalf("after Rotate: %+v", got)
		}
		if ok, _ := s.Rotate(ctx(), key(1), "h1", next); ok {
			t.Fatal("a second Rotate from the old hash must fail")
		}
		if ok, err := s.Rotate(ctx(), key(9), "h1", next); ok || err != nil {
			t.Fatalf("Rotate of an unknown series must fail without error: ok=%v err=%v", ok, err)
		}
		if _, ok, _ := s.Load(ctx(), key(9)); ok {
			t.Fatal("Rotate must not create a series")
		}
	})

	t.Run("concurrent rotate", func(t *testing.T) {
		s := newStore(t)
		_ = s.Save(ctx(), key(1), tok)
		var won atomic.Int32
		var wg sync.WaitGroup
		for i := range 16 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				next := tok
				next.PrevHash, next.Hash = "h1", fmt.Sprintf("h-%d", i)
				ok, err := s.Rotate(ctx(), key(1), "h1", next)
				if err != nil {
					t.Error(err)
				}
				if ok {
					won.Add(1)
				}
			}()
		}
		wg.Wait()
		if won.Load() != 1 {
			t.Fatalf("%d concurrent rotations from one hash succeeded, want exactly 1 (Rotate must be atomic)", won.Load())
		}
	})

	t.Run("delete", func(t *testing.T) {
		s := newStore(t)
		bob := tok
		bob.Subject = "bob"
		_ = s.Save(ctx(), key(1), tok)
		_ = s.Save(ctx(), key(2), tok)
		_ = s.Save(ctx(), key(3), bob)
		if err := s.Delete(ctx(), key(1)); err != nil {
			t.Fatal(err)
		}
		if _, ok, _ := s.Load(ctx(), key(1)); ok {
			t.Fatal("Delete must remove the series")
		}
		if err := s.DeleteSubject(ctx(), "ada"); err != nil {
			t.Fatal(err)
		}
		if _, ok, _ := s.Load(ctx(), key(2)); ok {
			t.Fatal("DeleteSubject must remove every series of the subject")
		}
		if _, ok, _ := s.Load(ctx(), key(3)); !ok {
			t.Fatal("DeleteSubject must leave other subjects alone")
		}
		if err := s.Delete(ctx(), key(9)); err != nil {
			t.Fatalf("Delete of an unknown series must not fail: %v", err)
		}
	})
}

// OneTimeStore checks a OneTimeStore: a token is consumed once, concurrent
// consumers get it exactly once, and it expires.
//
// Experimental: see security.OneTimeStore.
func OneTimeStore(t *testing.T, newStore func(t *testing.T) security.OneTimeStore) {
	t.Helper()
	t.Run("once", func(t *testing.T) {
		s := newStore(t)
		if err := s.Put(ctx(), key(1), "ann@example.com", time.Hour); err != nil {
			t.Fatal(err)
		}
		addr, ok, err := s.Consume(ctx(), key(1))
		if err != nil || !ok || addr != "ann@example.com" {
			t.Fatalf("Consume: %q %v %v", addr, ok, err)
		}
		if _, ok, err := s.Consume(ctx(), key(1)); ok || err != nil {
			t.Fatalf("a second Consume must fail: ok=%v err=%v", ok, err)
		}
		if _, ok, err := s.Consume(ctx(), key(2)); ok || err != nil {
			t.Fatalf("Consume of an unknown key: ok=%v err=%v", ok, err)
		}
	})
	t.Run("concurrent", func(t *testing.T) {
		s := newStore(t)
		_ = s.Put(ctx(), key(1), "ann@example.com", time.Hour)
		var won atomic.Int32
		var wg sync.WaitGroup
		for range 16 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if _, ok, err := s.Consume(ctx(), key(1)); err != nil {
					t.Error(err)
				} else if ok {
					won.Add(1)
				}
			}()
		}
		wg.Wait()
		if won.Load() != 1 {
			t.Fatalf("%d concurrent consumers got the token, want exactly 1 (Consume must be atomic)", won.Load())
		}
	})
	t.Run("expiry", func(t *testing.T) {
		s := newStore(t)
		_ = s.Put(ctx(), key(1), "ann@example.com", expiryTTL)
		time.Sleep(expiryTTL + 500*time.Millisecond)
		if _, ok, err := s.Consume(ctx(), key(1)); ok || err != nil {
			t.Fatalf("an expired token must not be consumable: ok=%v err=%v", ok, err)
		}
	})
}
