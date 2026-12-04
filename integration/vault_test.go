package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/config"
	"github.com/Octophyn/graft/db"
	"github.com/Octophyn/graft/di"
	"github.com/Octophyn/graft/secrets/vault"
)

// vaultAdmin talks to the test Vault with its root token, to set up what an
// operator would: secrets, policies, an AppRole, a database secrets engine.
type vaultAdmin struct {
	t           *testing.T
	addr, token string
}

func newVaultAdmin(t *testing.T) *vaultAdmin {
	return &vaultAdmin{t: t, addr: need(t, "GRAFT_IT_VAULT_ADDR"), token: need(t, "GRAFT_IT_VAULT_ROOT_TOKEN")}
}

func (v *vaultAdmin) call(method, path string, body any) map[string]any {
	v.t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, v.addr+"/v1/"+path, rd)
	req.Header.Set("X-Vault-Token", v.token)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		v.t.Fatal(err)
	}
	defer res.Body.Close()
	data, _ := io.ReadAll(res.Body)
	if res.StatusCode >= 300 && !strings.Contains(string(data), "path is already in use") {
		v.t.Fatalf("vault %s %s: %d %s", method, path, res.StatusCode, data)
	}
	var out map[string]any
	_ = json.Unmarshal(data, &out)
	return out
}

// appRole creates a role limited to policy and returns files holding its role
// and secret IDs, as a platform would mount them.
func (v *vaultAdmin) appRole(name, policy string) (roleIDFile, secretIDFile string) {
	v.t.Helper()
	v.call("POST", "sys/auth/approle", map[string]any{"type": "approle"})
	v.call("PUT", "sys/policies/acl/"+name, map[string]any{"policy": policy})
	v.call("POST", "auth/approle/role/"+name, map[string]any{"token_policies": []string{name}, "token_ttl": "1h"})
	roleID := v.call("GET", "auth/approle/role/"+name+"/role-id", nil)["data"].(map[string]any)["role_id"].(string)
	secretID := v.call("POST", "auth/approle/role/"+name+"/secret-id", map[string]any{})["data"].(map[string]any)["secret_id"].(string)
	dir := v.t.TempDir()
	roleIDFile, secretIDFile = filepath.Join(dir, "role-id"), filepath.Join(dir, "secret-id")
	_ = os.WriteFile(roleIDFile, []byte(roleID), 0o600)
	_ = os.WriteFile(secretIDFile, []byte(secretID), 0o600)
	return roleIDFile, secretIDFile
}

func vaultSection(addr, roleIDFile, secretIDFile string) string {
	roleID, _ := os.ReadFile(roleIDFile)
	return fmt.Sprintf(`secrets:
  vault:
    address: %s
    allow_insecure_http: true   # the local development server only
    auth:
      method: approle
      role_id: %s
      secret_id_file: %s
`, addr, roleID, secretIDFile)
}

type svcSettings struct {
	Token string `validate:"min=32"`
}

func TestVaultSecretsThroughTheApplication(t *testing.T) {
	v := newVaultAdmin(t)
	id := fmt.Sprintf("it%d", time.Now().UnixNano())
	path := "secret/data/" + id + "/jwt"
	v.call("POST", path, map[string]any{"data": map[string]any{"value": strings.Repeat("a", 40)}})
	v.call("POST", "secret/data/other-"+id, map[string]any{"data": map[string]any{"value": "not yours"}})
	roleFile, secretFile := v.appRole(id, fmt.Sprintf(`path "secret/data/%s/*" { capabilities = ["read"] }`, id))

	dir := t.TempDir()
	write := func(ref string) {
		yaml := vaultSection(v.addr, roleFile, secretFile) + "svc:\n  token: ${vault://" + ref + "}\n"
		if err := os.WriteFile(filepath.Join(dir, "config-prod.yaml"), []byte(yaml), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(path + "#value")
	cfg, err := config.Load(config.Options{Dir: dir, Profile: "prod"})
	if err != nil {
		t.Fatal(err)
	}
	var live *config.Dynamic[svcSettings]
	app, err := graft.New(graft.WithLogger(quiet), graft.WithConfig(cfg), vault.Module(),
		graft.NewModule("svc", graft.Invoke(func(c *config.Config) (err error) {
			live, err = config.NewDynamic[svcSettings](c, "svc")
			return err
		})))
	if err != nil {
		t.Fatal(err)
	}
	_ = app
	if got := live.Get().Token; got != strings.Repeat("a", 40) {
		t.Fatalf("token %q", got)
	}
	for _, e := range cfg.Explain() {
		if e.Key == "svc.token" && (e.Value != "******" || !strings.Contains(e.Source, "vault://")) {
			t.Fatalf("masked, with its reference as the source: %+v", e)
		}
	}

	// A new version is rotated into the running application.
	v.call("POST", path, map[string]any{"data": map[string]any{"value": strings.Repeat("b", 40)}})
	cfg.ConfigureSecrets(config.SecretSettings{RefreshInterval: time.Millisecond})
	time.Sleep(5 * time.Millisecond)
	if err := cfg.RefreshSecrets(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := live.Get().Token; got != strings.Repeat("b", 40) {
		t.Fatalf("after rotation %q", got)
	}

	// A secret the policy does not grant stops startup at once (no retries).
	write("secret/data/other-" + id + "#value")
	cfg2, _ := config.Load(config.Options{Dir: dir, Profile: "prod"})
	start := time.Now()
	_, err = graft.New(graft.WithLogger(quiet), graft.WithConfig(cfg2), vault.Module(),
		graft.NewModule("svc", graft.Invoke(func(c *config.Config) error { _, err := config.Bind[svcSettings](c, "svc"); return err })))
	if err == nil || !strings.Contains(err.Error(), "permission denied") || time.Since(start) > 5*time.Second {
		t.Fatalf("want a prompt permission error, got %v after %v", err, time.Since(start))
	}
	if strings.Contains(err.Error(), "not yours") {
		t.Fatal("an error must never contain a secret's value")
	}
}

// Dynamic database credentials: Vault creates a Postgres user per lease. The
// lease is renewed while Vault allows it; when it cannot be extended, new
// credentials are fetched and the pool opens its new connections with them,
// without a restart.
func TestVaultDynamicPostgresCredentials(t *testing.T) {
	v := newVaultAdmin(t)
	pg := need(t, "GRAFT_IT_PG_DSN")
	hostPort := hostPort.FindString(pg)
	id := fmt.Sprintf("it%d", time.Now().UnixNano())
	mount := "db-" + id
	v.call("POST", "sys/mounts/"+mount, map[string]any{"type": "database"})
	t.Cleanup(func() { v.call("DELETE", "sys/mounts/"+mount, nil) }) // revokes every lease and drops the users
	v.call("POST", mount+"/config/pg", map[string]any{
		"plugin_name":    "postgresql-database-plugin",
		"connection_url": "postgresql://{{username}}:{{password}}@" + hostPort + "/graft?sslmode=disable",
		"username":       "graft", "password": "graft", "allowed_roles": []string{"shop"},
	})
	v.call("POST", mount+"/roles/shop", map[string]any{
		"db_name":             "pg",
		"creation_statements": []string{`CREATE ROLE "{{name}}" WITH LOGIN PASSWORD '{{password}}' VALID UNTIL '{{expiration}}';`},
		"default_ttl":         "30s", "max_ttl": "45s",
	})
	roleFile, secretFile := v.appRole(id, fmt.Sprintf(`
path "%s/creds/shop" { capabilities = ["read"] }
path "sys/leases/renew" { capabilities = ["update"] }`, mount))

	dir := t.TempDir()
	ref := "${vault://" + mount + "/creds/shop#%s}"
	yaml := vaultSection(v.addr, roleFile, secretFile) + fmt.Sprintf(`database:
  driver: pgx
  dsn: postgres://%s:%s@%s/graft?sslmode=disable
  migrate: "off"
  conn_max_lifetime: 1m
`, fmt.Sprintf(ref, "username"), fmt.Sprintf(ref, "password"), hostPort)
	if err := os.WriteFile(filepath.Join(dir, "config-prod.yaml"), []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(config.Options{Dir: dir, Profile: "prod"})
	if err != nil {
		t.Fatal(err)
	}
	app, err := graft.New(graft.WithLogger(quiet), graft.WithConfig(cfg), vault.Module(), db.Module())
	if err != nil {
		t.Fatal(err)
	}
	d, err := di.Get[*db.DB](app.Container())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Stop(context.Background()) })
	ctx := context.Background()
	user := func() string {
		t.Helper()
		var u string
		qctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		if err := d.QueryRow(qctx, "SELECT current_user").Scan(&u); err != nil {
			t.Fatal(err)
		}
		return u
	}
	first := user()
	if !strings.HasPrefix(first, "v-") {
		t.Fatalf("connected as %q, not a Vault-made user", first)
	}
	// Only the lease drives refreshing here: at 20s it is renewed (the same
	// user), and once max_ttl leaves less than 10s, new credentials come.
	cfg.ConfigureSecrets(config.SecretSettings{RefreshInterval: time.Hour})
	start := time.Now()
	var next string
	for time.Since(start) < 90*time.Second {
		if err := cfg.RefreshSecrets(ctx); err != nil {
			t.Fatal(err)
		}
		if u := user(); u != first {
			next = u
			break
		}
		time.Sleep(time.Second)
	}
	if next == "" || !strings.HasPrefix(next, "v-") {
		t.Fatalf("the credentials were never rotated (still %q after %v)", first, time.Since(start))
	}
	t.Logf("rotated from %s to %s after %v, without a restart", first, next, time.Since(start).Round(time.Second))
}
