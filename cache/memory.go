package cache

import (
	"container/list"
	"context"
	"hash/maphash"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"time"
)

// Memory is an in-process cache: sharded to limit lock contention, each shard
// an LRU list with lazy expiry (and a periodic sweep from the Registry).
type Memory[K comparable, V any] struct {
	name     string
	o        options
	disabled bool
	seed     maphash.Seed
	shards   []*shard[K, V]
	mask     uint64
	flight   *flight[K, V]

	hits, misses, loads, loadErrors, evictions, expirations atomic.Uint64
}

type shard[K comparable, V any] struct {
	mu    sync.Mutex
	items map[K]*list.Element
	lru   *list.List // front = most recently used
	cap   int
}

type entry[K comparable, V any] struct {
	key K
	val V
	exp time.Time // zero = never expires
}

// NewMemory creates an in-process cache and registers it with r (for metrics
// and the expiry sweep). r may be nil for standalone use. The name must be
// unique within the registry.
func NewMemory[K comparable, V any](r *Registry, name string, opts ...Option) *Memory[K, V] {
	o := newOptions(r, opts)
	n := 1
	for n < o.shards && n*2 <= o.maxEntries { // a shard holds at least one entry: no more shards than entries
		n <<= 1
	}
	m := &Memory[K, V]{name: name, o: o, seed: maphash.MakeSeed(), mask: uint64(n - 1), flight: newFlight[K, V](),
		disabled: r != nil && !r.cfg.Enabled}
	// The shard capacities add up to exactly MaxEntries (n never exceeds it).
	base, extra := o.maxEntries/n, o.maxEntries%n
	m.shards = make([]*shard[K, V], n)
	for i := range m.shards {
		c := base
		if i < extra {
			c++
		}
		m.shards[i] = &shard[K, V]{items: map[K]*list.Element{}, lru: list.New(), cap: c}
	}
	if r != nil {
		r.register(name, m.Stats, m.sweep)
	}
	return m
}

func (m *Memory[K, V]) shardFor(key K) *shard[K, V] {
	return m.shards[maphash.Comparable(m.seed, key)&m.mask]
}

// Get implements Cache.
func (m *Memory[K, V]) Get(_ context.Context, key K) (V, bool, error) {
	var zero V
	if m.disabled {
		m.misses.Add(1)
		return zero, false, nil
	}
	s := m.shardFor(key)
	now := m.o.clock()
	s.mu.Lock()
	el, ok := s.items[key]
	if !ok {
		s.mu.Unlock()
		m.misses.Add(1)
		return zero, false, nil
	}
	e := el.Value.(*entry[K, V])
	if !e.exp.IsZero() && !now.Before(e.exp) {
		s.lru.Remove(el)
		delete(s.items, key)
		s.mu.Unlock()
		m.expirations.Add(1)
		m.misses.Add(1)
		return zero, false, nil
	}
	s.lru.MoveToFront(el)
	v := e.val
	s.mu.Unlock()
	m.hits.Add(1)
	return v, true, nil
}

// Set implements Cache.
func (m *Memory[K, V]) Set(_ context.Context, key K, value V, opts ...CallOption) error {
	if m.disabled {
		return nil
	}
	m.flight.invalidate(key)
	m.put(key, value, m.o.expiry(resolve(opts), m.o.clock(), rand.Float64))
	return nil
}

func (m *Memory[K, V]) put(key K, value V, exp time.Time) {
	s := m.shardFor(key)
	s.mu.Lock()
	if el, ok := s.items[key]; ok {
		e := el.Value.(*entry[K, V])
		e.val, e.exp = value, exp
		s.lru.MoveToFront(el)
		s.mu.Unlock()
		return
	}
	s.items[key] = s.lru.PushFront(&entry[K, V]{key, value, exp})
	evicted := 0
	for s.lru.Len() > s.cap {
		back := s.lru.Back()
		delete(s.items, back.Value.(*entry[K, V]).key)
		s.lru.Remove(back)
		evicted++
	}
	s.mu.Unlock()
	if evicted > 0 {
		m.evictions.Add(uint64(evicted))
	}
}

// Delete implements Cache.
func (m *Memory[K, V]) Delete(_ context.Context, key K) error {
	m.flight.invalidate(key)
	s := m.shardFor(key)
	s.mu.Lock()
	if el, ok := s.items[key]; ok {
		s.lru.Remove(el)
		delete(s.items, key)
	}
	s.mu.Unlock()
	return nil
}

// GetOrLoad implements Cache.
func (m *Memory[K, V]) GetOrLoad(ctx context.Context, key K, load func(context.Context) (V, error), opts ...CallOption) (V, error) {
	if v, ok, _ := m.Get(ctx, key); ok {
		return v, nil
	}
	co := resolve(opts)
	return m.flight.do(ctx, key, m.o.loadTimeout, load,
		func(v V) {
			if !m.disabled {
				m.put(key, v, m.o.expiry(co, m.o.clock(), rand.Float64))
			}
		},
		func(err error) {
			m.loads.Add(1)
			if err != nil {
				m.loadErrors.Add(1)
			}
		})
}

// Len returns the number of entries (including expired ones not yet swept).
func (m *Memory[K, V]) Len() int {
	n := 0
	for _, s := range m.shards {
		s.mu.Lock()
		n += len(s.items)
		s.mu.Unlock()
	}
	return n
}

// Stats returns a snapshot of the counters.
func (m *Memory[K, V]) Stats() Stats {
	return Stats{Hits: m.hits.Load(), Misses: m.misses.Load(), Loads: m.loads.Load(), LoadErrors: m.loadErrors.Load(),
		Evictions: m.evictions.Load(), Expirations: m.expirations.Load(), Entries: m.Len()}
}

// sweep removes expired entries so values nobody reads again do not sit in
// memory until they are evicted.
func (m *Memory[K, V]) sweep() {
	now := m.o.clock()
	var removed uint64
	for _, s := range m.shards {
		s.mu.Lock()
		for el := s.lru.Back(); el != nil; {
			prev := el.Prev()
			if e := el.Value.(*entry[K, V]); !e.exp.IsZero() && !now.Before(e.exp) {
				s.lru.Remove(el)
				delete(s.items, e.key)
				removed++
			}
			el = prev
		}
		s.mu.Unlock()
	}
	if removed > 0 {
		m.expirations.Add(removed)
	}
}
