package redis

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/alicebob/miniredis/v2"
	goredis "github.com/redis/go-redis/v9"

	"github.com/Octophyn/graft/cache"
	"github.com/Octophyn/graft/config"
)

// DriverWith lets code supply what configuration cannot: here the password
// comes from a credentials provider (as a rotating secret or a cloud IAM token
// would), asked again for every new connection.
func TestDriverWithSuppliesCredentialsFromCode(t *testing.T) {
	mr := miniredis.RunT(t)
	mr.RequireUserAuth("app", "rotated-secret")
	in := cache.OpenInput{Instance: "sessions", Prefix: "cache.instances.sessions", Config: config.FromMap(map[string]any{
		"cache": map[string]any{"instances": map[string]any{"sessions": map[string]any{
			"redis": map[string]any{"addrs": []any{mr.Addr()}, "key_prefix": "s:"}}}}})}
	ctx := context.Background()

	plain, err := (driver{}).Open(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	if err := plain.Store().Set(ctx, "k", []byte("v"), 0); err == nil {
		t.Fatal("without credentials the server must refuse")
	}

	var asked atomic.Int32
	d := driver{customize: func(in cache.OpenInput, o *Options) error {
		if in.Instance != "sessions" || o.KeyPrefix != "s:" {
			t.Errorf("instance %q, options from config %+v", in.Instance, o)
		}
		o.Customize = func(u *goredis.UniversalOptions) {
			u.CredentialsProviderContext = func(context.Context) (string, string, error) {
				asked.Add(1)
				return "app", "rotated-secret", nil
			}
		}
		return nil
	}}
	b, err := d.Open(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Store().Set(ctx, "k", []byte("v"), 0); err != nil {
		t.Fatal(err)
	}
	if v, ok, err := b.Store().Get(ctx, "k"); err != nil || !ok || string(v) != "v" {
		t.Fatalf("%q %v %v", v, ok, err)
	}
	if !mr.Exists("s:k") || asked.Load() == 0 {
		t.Fatalf("key under the configured prefix: %v; provider asked %d times", mr.Exists("s:k"), asked.Load())
	}

	d.customize = func(cache.OpenInput, *Options) error { return errors.New("vault sealed") }
	if _, err := d.Open(ctx, in); err == nil || !strings.Contains(err.Error(), "cache.instances.sessions.redis: vault sealed") {
		t.Fatalf("a customize error names the section: %v", err)
	}
}

// Options.Client takes a client built in code, for example from
// UniversalOptions with settings of your own.
func TestOwnClientFromUniversalOptions(t *testing.T) {
	mr := miniredis.RunT(t)
	o, err := OptionsFromSection(config.FromMap(map[string]any{"cache": map[string]any{"redis": map[string]any{
		"addrs": []any{mr.Addr()}}}}), "cache.redis")
	if err != nil {
		t.Fatal(err)
	}
	uo := o.UniversalOptions()
	uo.ClientName = "billing"
	cl := goredis.NewUniversalClient(uo)
	defer cl.Close()
	s, err := New(Options{Client: cl, KeyPrefix: "b:"})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Set(context.Background(), "x", []byte("1"), 0); err != nil || !mr.Exists("b:x") {
		t.Fatalf("%v %v", err, mr.Exists("b:x"))
	}
}
