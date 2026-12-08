package db

import (
	"os"
	"reflect"
	"sync"
)

// GeneratedCodeV1 is the version of the protocol between graft generate and
// this package: generated files reference it, so a file generated for a
// different runtime fails the build instead of misbehaving.
//
// Internal: referenced by generated code.
const GeneratedCodeV1 = true

// RowCodec is generated code (graft generate) for a struct that named queries
// read rows into or take parameters from, so they need no reflection:
// Field returns a pointer to the field a column maps to (nil if none), Value
// the value of the field a parameter names, and List the elements of a list
// field (for IN lists).
//
// Internal: emitted by graft generate.
type RowCodec[T any] struct {
	Field func(v *T, name string) any
	Value func(v *T, name string) (any, bool)
	List  func(v *T, name string) ([]any, bool)
}

// RegisterRowCodec installs generated code for T. Generated files call it
// from init.
//
// Internal: emitted by graft generate.
func RegisterRowCodec[T any](c RowCodec[T]) {
	rowCodecs.Store(reflect.TypeFor[T](), &rowCodecEntry[T]{c: c})
}

var (
	rowCodecs  sync.Map // reflect.Type -> *rowCodecEntry[T]
	codegenOff = os.Getenv("GRAFT_NO_CODEGEN") != ""
)

type rowCodecEntry[T any] struct {
	c     RowCodec[T]
	once  sync.Once
	valid bool // the generated mapping agrees with the reflective one
}

// rowCodec returns T's generated code, or nil to use reflection: when there
// is none, when GRAFT_NO_CODEGEN is set, or when it disagrees with what the
// reflective mapping would do (a stale generated file), so the two paths
// can never behave differently.
func rowCodec[T any]() *RowCodec[T] {
	if codegenOff {
		return nil
	}
	v, ok := rowCodecs.Load(reflect.TypeFor[T]())
	if !ok {
		return nil
	}
	e := v.(*rowCodecEntry[T])
	e.once.Do(func() { e.valid = agrees(e.c) })
	if !e.valid {
		return nil
	}
	return &e.c
}

// agrees compares a generated codec with the reflective mapping of T.
func agrees[T any](c RowCodec[T]) bool {
	t := reflect.TypeFor[T]()
	if t.Kind() != reflect.Struct {
		return false
	}
	plan, err := planFor(t)
	if err != nil {
		return false
	}
	var zero T
	for name, i := range plan.byName {
		ptr := c.Field(&zero, name)
		if ptr == nil || reflect.ValueOf(ptr).Pointer() != reflect.ValueOf(&zero).Elem().Field(i).Addr().Pointer() {
			return false
		}
		if _, ok := c.Value(&zero, name); !ok {
			return false
		}
		_, isList := c.List(&zero, name)
		if isList != isListType(t.Field(i).Type) {
			return false
		}
	}
	return c.Field(&zero, "\x00not a column") == nil
}
