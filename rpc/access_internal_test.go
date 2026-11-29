package rpc

import (
	"context"
	"net/http"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/Octophyn/graft/web"
)

type allowAll struct{}

func (allowAll) Authorize(r *http.Request, _ web.Access) (*http.Request, error) { return r, nil }

// A method the server has no declaration for is refused rather than run
// unauthenticated; only the built-in health and reflection services are open.
func TestUndeclaredMethodsFailClosed(t *testing.T) {
	s := &Server{methods: map[string]*methodInfo{}}
	s.SetGuard(allowAll{})
	if _, err := s.access(context.Background(), "/acme.Orders/Delete"); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("undeclared method: %v", err)
	}
	for _, m := range []string{"/grpc.health.v1.Health/Check", "/grpc.reflection.v1.ServerReflection/ServerReflectionInfo"} {
		if _, err := s.access(context.Background(), m); err != nil {
			t.Fatalf("%s must stay open: %v", m, err)
		}
	}
}
