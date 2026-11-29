package cache

import (
	"context"
	"strings"
	"testing"
	"time"
)

// MaxEntries is the capacity, however it compares with the shard count, and
// zero means the default rather than a tiny cache.
func TestMemoryCapacityIsExact(t *testing.T) {
	for _, max := range []int{1, 5, 10, 17, 100} {
		m := NewMemory[int, int](nil, "c", MaxEntries(max))
		total := 0
		for _, s := range m.shards {
			total += s.cap
		}
		if total != max {
			t.Errorf("MaxEntries(%d): capacity %d", max, total)
		}
		for i := range 10 * max {
			_ = m.Set(context.Background(), i, i)
		}
		if n := m.Stats().Entries; n > max {
			t.Errorf("MaxEntries(%d) holds %d entries", max, n)
		}
	}
	m := NewMemory[int, int](nil, "c", MaxEntries(0))
	total := 0
	for _, s := range m.shards {
		total += s.cap
	}
	if total != defaultMaxEntries {
		t.Errorf("MaxEntries(0) gives %d entries, want the default %d", total, defaultMaxEntries)
	}
}

// A value whose TTL has already run out when it reaches the store is not
// stored (a store's ttl 0 means "no expiry").
func TestRemoteDoesNotStoreExpiredValuesForEver(t *testing.T) {
	st := NewMemoryStore()
	clock := time.Now()
	c := NewRemote[string, int](nil, "c", st, nil, nil, TTL(time.Nanosecond), WithClock(func() time.Time { clock = clock.Add(time.Millisecond); return clock }))
	if err := c.write(context.Background(), "k", 1, nil); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := st.Get(context.Background(), "c:k"); ok {
		t.Fatal("an already expired value must not be stored without expiry")
	}
}

func TestRemoteNamesCannotContainAColon(t *testing.T) {
	defer func() {
		if p := recover(); p == nil || !strings.Contains(p.(string), "no ':'") {
			t.Fatalf("want a panic for a name with ':', got %v", p)
		}
	}()
	NewRemote[string, int](nil, "users:1", NewMemoryStore(), nil, nil)
}

// A caller's long TTL or no-expiry goes to L2, but L1 still keeps the value no
// longer than the tier's L1 TTL.
func TestTieredCapsTheL1TTLWhateverTheCallerAsks(t *testing.T) {
	now := time.Now()
	clock := func() time.Time { return now }
	l1 := NewMemory[string, int](nil, "l1", WithClock(clock))
	l2 := NewRemote[string, int](nil, "l2", NewMemoryStore(), nil, nil)
	tc := NewTiered[string, int](nil, "t", l1, l2, time.Second)
	_ = tc.Set(context.Background(), "a", 1, WithTTL(time.Hour))
	_ = tc.Set(context.Background(), "b", 2, WithNoExpiry())
	_ = tc.Set(context.Background(), "c", 3, WithTTL(100*time.Millisecond))
	now = now.Add(200 * time.Millisecond)
	if _, ok, _ := l1.Get(context.Background(), "c"); ok {
		t.Error("a shorter caller TTL is kept in L1")
	}
	now = now.Add(2 * time.Second)
	for _, k := range []string{"a", "b"} {
		if _, ok, _ := l1.Get(context.Background(), k); ok {
			t.Errorf("%s: L1 must not keep a value past its TTL whatever the caller asked", k)
		}
		if _, ok, _ := l2.Get(context.Background(), k); !ok {
			t.Errorf("%s: L2 keeps the caller's TTL", k)
		}
	}
}
