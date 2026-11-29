package errs

import (
	"errors"
	"fmt"
	"testing"
)

func TestIsByCodeAndFrom(t *testing.T) {
	e := NotFound("USER_NOT_FOUND", "user not found").With("id", 7)
	wrapped := fmt.Errorf("svc: %w", e)
	if !errors.Is(wrapped, NotFound("USER_NOT_FOUND", "")) {
		t.Fatal("should match by code")
	}
	if got := From(wrapped); got.HTTPStatus != 404 || got.Details["id"] != 7 {
		t.Fatalf("%+v", got)
	}
	if got := From(errors.New("db password leaked")); got.Code != "INTERNAL" || got.Message != "internal error" {
		t.Fatalf("%+v", got)
	}
	if From(nil) != nil {
		t.Fatal()
	}
}
