package aws

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/Octophyn/graft/config"
)

// fakeSecretsManager speaks the Secrets Manager JSON protocol for
// GetSecretValue.
type fakeSecretsManager struct {
	mu   sync.Mutex
	last map[string]any
}

func (f *fakeSecretsManager) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("X-Amz-Target") != "secretsmanager.GetSecretValue" || !strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256") {
		http.Error(w, "unsigned or unexpected request", 400)
		return
	}
	var in map[string]any
	_ = json.NewDecoder(r.Body).Decode(&in)
	f.mu.Lock()
	f.last = in
	f.mu.Unlock()
	w.Header().Set("Content-Type", "application/x-amz-json-1.1")
	fail := func(status int, typ string) {
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]string{"__type": typ, "message": typ})
	}
	switch in["SecretId"] {
	case "prod/shop/db":
		value := `{"dsn":"postgres://u:p@db/shop","user":"u"}`
		if in["VersionStage"] == "AWSPREVIOUS" {
			value = `{"dsn":"postgres://old","user":"u"}`
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"Name": "prod/shop/db", "SecretString": value, "VersionId": "v2"})
	case "binary":
		_ = json.NewEncoder(w).Encode(map[string]any{"Name": "binary", "SecretBinary": []byte("raw-bytes")})
	case "denied":
		fail(400, "AccessDeniedException")
	case "throttled":
		fail(400, "ThrottlingException")
	default:
		fail(400, "ResourceNotFoundException")
	}
}

func newSource(t *testing.T) (*Source, *fakeSecretsManager) {
	t.Helper()
	// Dummy credentials for the local fake only.
	t.Setenv("AWS_ACCESS_KEY_ID", "test-access-key")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "test-secret-key")
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	f := &fakeSecretsManager{}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	s, err := New(context.Background(), Config{Region: "eu-west-1", Endpoint: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	return s, f
}

func TestFetch(t *testing.T) {
	s, f := newSource(t)
	ctx := context.Background()
	v, err := s.Fetch(ctx, "prod/shop/db")
	if err != nil || !strings.Contains(v.Value, `"dsn":"postgres://u:p@db/shop"`) {
		t.Fatalf("%v %+v", err, v)
	}
	v, err = s.Fetch(ctx, "prod/shop/db?version_stage=AWSPREVIOUS")
	if err != nil || !strings.Contains(v.Value, "postgres://old") || f.last["VersionStage"] != "AWSPREVIOUS" {
		t.Fatalf("version stage: %v %+v %v", err, v, f.last)
	}
	if _, err := s.Fetch(ctx, "prod/shop/db?version_id=abc"); err != nil || f.last["VersionId"] != "abc" {
		t.Fatalf("version id: %v %v", err, f.last)
	}
	if v, err := s.Fetch(ctx, "binary"); err != nil || v.Value != "raw-bytes" {
		t.Fatalf("binary: %v %+v", err, v)
	}
	var perm *config.PermanentSecretError
	for _, id := range []string{"missing", "denied", "x?bogus=1", ""} {
		if _, err := s.Fetch(ctx, id); !errors.As(err, &perm) {
			t.Errorf("%q: want a permanent error, got %v", id, err)
		}
	}
	if _, err := s.Fetch(ctx, "throttled"); err == nil || errors.As(err, &perm) {
		t.Errorf("throttling is worth retrying: %v", err)
	}
}

func TestNeedsARegion(t *testing.T) {
	t.Setenv("AWS_REGION", "")
	t.Setenv("AWS_DEFAULT_REGION", "")
	t.Setenv("AWS_CONFIG_FILE", "/nonexistent")
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	if _, err := New(context.Background(), Config{}); err == nil || !strings.Contains(err.Error(), "region") {
		t.Fatalf("%v", err)
	}
}
