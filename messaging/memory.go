package messaging

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"sync"
)

// Memory is an in-process broker with the semantics real brokers give you:
// topics split into partitions, per-key ordering, consumer groups with their
// own committed positions, competing consumers within a group, in-order
// delivery per partition, explicit ack/nack and redelivery. Everything lives in
// memory and is lost on exit, so use it for tests and local development.
//
// Like a real broker it has retention: a message is dropped once every group
// has acknowledged it and it is older than the most recent Retain messages of
// its partition (default 1,000). A message some group has not yet acknowledged
// is never dropped, so a group that stops consuming holds memory, as a lagging
// consumer holds disk on Kafka. A group created later with StartAt Earliest
// starts at the oldest message still retained.
type Memory struct {
	partitions int
	retain     int // messages kept per partition after every group has consumed them

	mu     sync.Mutex
	cond   *sync.Cond
	topics map[string]*memTopic
	rr     int
	closed bool
}

type memTopic struct {
	parts  []*memPartition
	groups map[string]*memGroup
}

type memPartition struct {
	log  []Message
	base int64 // offset of log[0]: earlier messages were trimmed
}

// end is the offset the next published message gets.
func (p *memPartition) end() int64 { return p.base + int64(len(p.log)) }

type memGroup struct {
	next     []int64 // committed position per partition: the next offset to deliver
	inflight []bool  // a message of this partition is out for delivery
	attempts map[[2]int64]int
	cursor   int // round-robin start, for fairness across partitions
}

// NewMemory returns an in-memory broker. partitions is the number of partitions
// per topic (default 4); it bounds how many messages of one group are processed
// in parallel.
func NewMemory(partitions int) *Memory {
	if partitions <= 0 {
		partitions = 4
	}
	m := &Memory{partitions: partitions, retain: defaultRetain, topics: map[string]*memTopic{}}
	m.cond = sync.NewCond(&m.mu)
	return m
}

const defaultRetain = 1000

// Retain sets how many messages per partition are kept after every group has
// consumed them (0 keeps none beyond what is unconsumed). Call it before use.
func (m *Memory) Retain(n int) *Memory {
	m.mu.Lock()
	m.retain = max(n, 0)
	m.mu.Unlock()
	return m
}

// trim drops the head of a partition that is both fully consumed and beyond the
// retention window. It copies the tail so the old backing array can be freed,
// and only does so when enough has accumulated to make the copy worthwhile.
func (m *Memory) trim(t *memTopic, p int) {
	part := t.parts[p]
	cut := part.end() - int64(m.retain)
	for _, g := range t.groups {
		cut = min(cut, g.next[p])
	}
	drop := cut - part.base
	if drop < 1024 && drop < int64(len(part.log))/2 {
		return
	}
	part.log = append([]Message(nil), part.log[drop:]...)
	part.base = cut
}

func (m *Memory) topic(name string) *memTopic {
	t := m.topics[name]
	if t == nil {
		t = &memTopic{groups: map[string]*memGroup{}}
		for range m.partitions {
			t.parts = append(t.parts, &memPartition{})
		}
		m.topics[name] = t
	}
	return t
}

// Publish implements Publisher.
func (m *Memory) Publish(_ context.Context, msgs ...Message) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return ErrClosed
	}
	for _, msg := range msgs {
		if msg.Topic == "" {
			return errors.New("messaging: a message needs a topic")
		}
		t := m.topic(msg.Topic)
		var p int
		if msg.Key == "" {
			p = m.rr % m.partitions
			m.rr++
		} else {
			h := fnv.New32a()
			_, _ = h.Write([]byte(msg.Key))
			p = int(h.Sum32() % uint32(m.partitions))
		}
		stored := msg
		stored.Partition, stored.Offset = p, t.parts[p].end()
		stored.Headers = copyHeaders(msg.Headers)
		stored.Body = append([]byte(nil), msg.Body...)
		t.parts[p].log = append(t.parts[p].log, stored)
		if len(t.groups) == 0 { // nobody to wait for: only the retention window applies
			m.trim(t, p)
		}
	}
	m.cond.Broadcast()
	return nil
}

func copyHeaders(h map[string]string) map[string]string {
	if h == nil {
		return nil
	}
	out := make(map[string]string, len(h))
	for k, v := range h {
		out[k] = v
	}
	return out
}

// Subscribe implements Broker.
func (m *Memory) Subscribe(ctx context.Context, spec SubscribeSpec, h Handler) (Subscription, error) {
	if spec.Topic == "" || spec.Group == "" {
		return nil, errors.New("messaging: a subscription needs a topic and a group")
	}
	if spec.MaxInFlight <= 0 {
		spec.MaxInFlight = 1
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, ErrClosed
	}
	t := m.topic(spec.Topic)
	g := t.groups[spec.Group]
	if g == nil {
		g = &memGroup{next: make([]int64, m.partitions), inflight: make([]bool, m.partitions), attempts: map[[2]int64]int{}}
		if spec.StartAt == Latest {
			for p, part := range t.parts {
				g.next[p] = part.end()
			}
		} else { // Earliest: the oldest message that still exists
			for p, part := range t.parts {
				g.next[p] = part.base
			}
		}
		t.groups[spec.Group] = g
	}
	m.mu.Unlock()

	s := &memSub{m: m, t: t, g: g, spec: spec, h: h, slots: make(chan struct{}, spec.MaxInFlight), held: map[[2]int64]bool{}}
	s.ctx, s.cancel = context.WithCancel(context.WithoutCancel(ctx))
	s.done = make(chan struct{})
	go s.dispatch()
	go func() { // a cancelled subscribe context ends the subscription
		select {
		case <-ctx.Done():
			s.stop()
		case <-s.done:
		}
	}()
	return s, nil
}

// Close implements Broker.
func (m *Memory) Close(context.Context) error {
	m.mu.Lock()
	m.closed = true
	m.cond.Broadcast()
	m.mu.Unlock()
	return nil
}

// Pending returns, per partition, how many messages the group has not yet
// acknowledged: the consumer lag. It is for tests and diagnostics.
func (m *Memory) Pending(topic, group string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	t := m.topics[topic]
	if t == nil || t.groups[group] == nil {
		return 0
	}
	n := 0
	for p, part := range t.parts {
		n += int(part.end() - t.groups[group].next[p])
	}
	return n
}

type memSub struct {
	m    *Memory
	t    *memTopic
	g    *memGroup
	spec SubscribeSpec
	h    Handler

	ctx    context.Context
	cancel context.CancelFunc
	slots  chan struct{}
	done   chan struct{} // closed when the dispatcher has exited
	wg     sync.WaitGroup

	stopped bool
	held    map[[2]int64]bool // deliveries of this subscription not yet acked/nacked, by (partition, offset)
}

// dispatch hands out the next message of any partition that is not already
// out for delivery, while there is a free in-flight slot.
func (s *memSub) dispatch() {
	defer close(s.done)
	for {
		select {
		case s.slots <- struct{}{}: // wait for capacity first: backpressure
		case <-s.ctx.Done():
			return
		}
		p, msg, attempt, ok := s.claim()
		if !ok {
			<-s.slots
			return
		}
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			var once sync.Once
			finish := func(advance bool) error {
				once.Do(func() {
					key := [2]int64{int64(p), msg.Offset}
					s.m.mu.Lock()
					// If Close already released this delivery (deadline passed), a late
					// ack must not touch the partition: someone else may own it now.
					if s.held[key] {
						delete(s.held, key)
						s.g.inflight[p] = false
						if advance {
							s.g.next[p] = msg.Offset + 1
							delete(s.g.attempts, key)
							s.m.trim(s.t, p)
						}
						s.m.cond.Broadcast()
					}
					s.m.mu.Unlock()
					<-s.slots
				})
				return nil
			}
			s.h(s.ctx, NewDelivery(msg, attempt, func() error { return finish(true) }, func() error { return finish(false) }))
			// A handler that returned without acking or nacking would hold its
			// partition forever: treat that as a nack so the message is redelivered.
			_ = finish(false)
		}()
	}
}

// claim blocks until a message is available (or the subscription stops) and
// marks its partition as in flight.
func (s *memSub) claim() (partition int, msg Message, attempt int, ok bool) {
	s.m.mu.Lock()
	defer s.m.mu.Unlock()
	for {
		if s.stopped || s.m.closed || s.ctx.Err() != nil {
			return 0, Message{}, 0, false
		}
		n := len(s.t.parts)
		for i := 0; i < n; i++ {
			p := (s.g.cursor + i) % n
			if s.g.inflight[p] || s.g.next[p] >= s.t.parts[p].end() {
				continue
			}
			s.g.cursor = (p + 1) % n
			s.g.inflight[p] = true
			off := s.g.next[p]
			key := [2]int64{int64(p), off}
			s.g.attempts[key]++
			s.held[key] = true
			return p, s.t.parts[p].log[off-s.t.parts[p].base], s.g.attempts[key], true
		}
		s.m.cond.Wait()
	}
}

func (s *memSub) stop() {
	s.m.mu.Lock()
	s.stopped = true
	s.m.cond.Broadcast()
	s.m.mu.Unlock()
	s.cancel()
}

// Close implements Subscription.
func (s *memSub) Close(ctx context.Context) error {
	s.stop()
	finished := make(chan struct{})
	// The dispatcher must be gone before waiting on handlers: it is the one that
	// adds to the WaitGroup, and Add must not race with Wait.
	go func() { <-s.done; s.wg.Wait(); close(finished) }()
	select {
	case <-finished:
		return nil
	case <-ctx.Done():
		// Release whatever is still out so the next subscriber redelivers it.
		s.m.mu.Lock()
		for key := range s.held {
			s.g.inflight[key[0]] = false
			delete(s.held, key)
		}
		s.m.cond.Broadcast()
		s.m.mu.Unlock()
		return fmt.Errorf("messaging: subscription did not drain before the deadline: %w", ctx.Err())
	}
}

// AllLag reports every group's unacknowledged message count by topic and group.
func (m *Memory) AllLag() map[[2]string]int {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := map[[2]string]int{}
	for name, t := range m.topics {
		for gname, g := range t.groups {
			n := 0
			for p, part := range t.parts {
				n += int(part.end() - g.next[p])
			}
			out[[2]string{name, gname}] = n
		}
	}
	return out
}
