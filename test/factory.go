package test

import "sync/atomic"

// Factory builds test data with sensible defaults, so each test states only
// what matters to it.
//
//	users := test.NewFactory(func(n int) User {
//	    return User{ID: n, Name: fmt.Sprintf("user-%d", n), Email: fmt.Sprintf("u%d@example.com", n)}
//	})
//	admin := users.Build(func(u *User) { u.Role = "admin" })
type Factory[T any] struct {
	build  func(n int) T
	seq    *atomic.Int64 // shared with the factories derived by With
	traits []func(*T)
}

// NewFactory returns a factory; build receives a sequence number starting at 1,
// unique per factory, to make values distinct.
func NewFactory[T any](build func(n int) T) *Factory[T] {
	return &Factory[T]{build: build, seq: new(atomic.Int64)}
}

// With returns a factory that applies mutate to every value it builds, after
// this factory's own: a named variant ("trait") for tests to share.
//
//	admins := users.With(func(u *User) { u.Role = "admin" })
//	a := admins.Build(func(u *User) { u.Name = "root" })
//
// It shares this factory's sequence, so values from both stay distinct.
func (f *Factory[T]) With(mutate ...func(*T)) *Factory[T] {
	return &Factory[T]{build: f.build, seq: f.seq, traits: append(append([]func(*T){}, f.traits...), mutate...)}
}

// Build returns one value, with the factory's traits (With) and then the
// mutators applied in order.
func (f *Factory[T]) Build(mutate ...func(*T)) T {
	v := f.build(int(f.seq.Add(1)))
	for _, m := range f.traits {
		m(&v)
	}
	for _, m := range mutate {
		m(&v)
	}
	return v
}

// BuildN returns n values; mutate (optional) receives each value's index.
func (f *Factory[T]) BuildN(n int, mutate ...func(i int, v *T)) []T {
	out := make([]T, n)
	for i := range out {
		out[i] = f.Build()
		for _, m := range mutate {
			m(i, &out[i])
		}
	}
	return out
}
