package gcp

import (
	"context"
	"errors"
	"hash/crc32"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"cloud.google.com/go/secretmanager/apiv1/secretmanagerpb"
	"github.com/Octophyn/graft/config"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
)

// fakeSecretManager implements the published Secret Manager gRPC service.
type fakeSecretManager struct {
	secretmanagerpb.UnimplementedSecretManagerServiceServer
	mu      sync.Mutex
	last    string
	corrupt bool
}

func (f *fakeSecretManager) AccessSecretVersion(_ context.Context, req *secretmanagerpb.AccessSecretVersionRequest) (*secretmanagerpb.AccessSecretVersionResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.last = req.GetName()
	versions := map[string]string{
		"projects/shop-prod/secrets/db/versions/latest": `{"dsn":"postgres://db/shop"}`,
		"projects/shop-prod/secrets/db/versions/1":      `{"dsn":"postgres://old"}`,
		"projects/other/secrets/jwt/versions/3":         "jwt-v3",
	}
	switch {
	case strings.Contains(f.last, "/denied/"):
		return nil, status.Error(codes.PermissionDenied, "permission denied")
	case strings.Contains(f.last, "/busy/"):
		return nil, status.Error(codes.Unavailable, "try again")
	}
	v, ok := versions[f.last]
	if !ok {
		return nil, status.Error(codes.NotFound, "not found")
	}
	sum := int64(crc32.Checksum([]byte(v), crc32.MakeTable(crc32.Castagnoli)))
	if f.corrupt {
		sum++
	}
	return &secretmanagerpb.AccessSecretVersionResponse{Name: f.last, Payload: &secretmanagerpb.SecretPayload{Data: []byte(v), DataCrc32C: &sum}}, nil
}

func newSource(t *testing.T, cfg Config) (*Source, *fakeSecretManager) {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer()
	f := &fakeSecretManager{}
	secretmanagerpb.RegisterSecretManagerServiceServer(srv, f)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	s, err := New(context.Background(), cfg, option.WithEndpoint(lis.Addr().String()), option.WithoutAuthentication(),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s, f
}

func TestFetch(t *testing.T) {
	s, f := newSource(t, Config{Project: "shop-prod"})
	ctx := context.Background()
	for ref, want := range map[string]string{
		"db":                                    `{"dsn":"postgres://db/shop"}`,
		"db?version=1":                          `{"dsn":"postgres://old"}`,
		"projects/other/secrets/jwt/versions/3": "jwt-v3",
	} {
		v, err := s.Fetch(ctx, ref)
		if err != nil || v.Value != want {
			t.Errorf("%s: %v %q", ref, err, v.Value)
		}
	}
	var perm *config.PermanentSecretError
	for _, ref := range []string{"missing", "projects/p/secrets/denied/x", "a/b", "db?v=2", "projects/p/secrets/x/versions/1?version=2"} {
		if _, err := s.Fetch(ctx, ref); !errors.As(err, &perm) {
			t.Errorf("%q: want a permanent error, got %v", ref, err)
		}
	}
	// The client retries Unavailable itself; the application bounds each fetch
	// (secrets.fetch_timeout), as this deadline does.
	short, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	if _, err := s.Fetch(short, "projects/p/secrets/busy"); err == nil || errors.As(err, &perm) {
		t.Errorf("unavailable is worth retrying: %v", err)
	}
	f.mu.Lock()
	f.corrupt = true
	f.mu.Unlock()
	if _, err := s.Fetch(ctx, "db"); err == nil || !strings.Contains(err.Error(), "checksum") {
		t.Errorf("a corrupted payload is refused: %v", err)
	}
	noProject, _ := newSource(t, Config{})
	if _, err := noProject.Fetch(ctx, "db"); err == nil || !strings.Contains(err.Error(), "secrets.gcp.project") {
		t.Errorf("a short name needs the project: %v", err)
	}
}
