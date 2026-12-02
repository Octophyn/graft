package integration

// Connection modes beyond a plain address and password, against the real
// services: SASL mechanisms Kafka brokers use in managed clouds, credentials
// and TLS supplied by code through the connector hooks, and Redis Cluster
// and Sentinel topologies. The listeners come from scripts/services.sh up.

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"database/sql/driver"
	"fmt"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	goredis "github.com/redis/go-redis/v9"
	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/sasl/oauth"
	"golang.org/x/oauth2/clientcredentials"

	"github.com/Octophyn/graft"
	gredis "github.com/Octophyn/graft/cache/redis"
	"github.com/Octophyn/graft/config"
	"github.com/Octophyn/graft/db"
	"github.com/Octophyn/graft/messaging"
	"github.com/Octophyn/graft/messaging/kafka"
)

// TestKafkaSCRAMSHA512FromConfig creates a SCRAM user through the admin API,
// then signs in as it over SASL_SSL with nothing but configuration.
func TestKafkaSCRAMSHA512FromConfig(t *testing.T) {
	admin, err := kgo.NewClient(kgo.SeedBrokers(need(t, "GRAFT_IT_KAFKA_BROKERS")))
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	user := fmt.Sprintf("scram-%d", time.Now().UnixNano())
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	res, err := kadm.NewClient(admin).AlterUserSCRAMs(ctx, nil, []kadm.UpsertSCRAM{{
		User: user, Mechanism: kadm.ScramSha512, Iterations: 8192, Password: "scram-secret"}})
	if err == nil {
		err = res.Error()
	}
	if err != nil {
		t.Fatalf("creating the SCRAM user: %v", err)
	}
	// The credential reaches the broker's SASL layer asynchronously.
	var b messaging.Broker
	deadline := time.Now().Add(20 * time.Second)
	for {
		b, err = kafka.FromConfig(kafkaSASLConfig(t, map[string]any{
			"sasl_mechanism": "SCRAM-SHA-512", "sasl_username": user, "sasl_password": "scram-secret"}), quiet)
		if err == nil {
			if err = roundTrip(t, b); err == nil {
				break
			}
			_ = b.Close(context.Background())
		}
		if time.Now().After(deadline) {
			t.Fatalf("publish and consume as a SCRAM-SHA-512 user: %v", err)
		}
		time.Sleep(time.Second)
	}
	t.Cleanup(func() { _ = b.Close(context.Background()) })

	wrong, err := kafka.FromConfig(kafkaSASLConfig(t, map[string]any{
		"sasl_mechanism": "SCRAM-SHA-512", "sasl_username": user, "sasl_password": "wrong"}), quiet)
	if err != nil {
		t.Fatal(err)
	}
	defer wrong.Close(context.Background())
	if err := publishOnce(wrong); err == nil {
		t.Fatal("a wrong SCRAM password must be refused")
	}
}

func keycloakTokenURL(t *testing.T) string {
	return need(t, "GRAFT_IT_KEYCLOAK_ISSUER") + "/protocol/openid-connect/token"
}

func oauthKafkaConfig(t *testing.T, secret string) *config.Config {
	return kafkaSASLConfig(t, map[string]any{"sasl_mechanism": "OAUTHBEARER", "sasl_username": "", "sasl_password": "",
		"sasl_oauth_token_url": keycloakTokenURL(t), "sasl_oauth_client_id": "graft-it", "sasl_oauth_client_secret": secret})
}

// TestKafkaOAUTHBEARERWithKeycloakTokens signs in with tokens Keycloak issues
// with the client-credentials grant; the broker validates them against
// Keycloak's signing keys, issuer and audience.
func TestKafkaOAUTHBEARERWithKeycloakTokens(t *testing.T) {
	b, err := kafka.FromConfig(oauthKafkaConfig(t, "graft-it-secret"), quiet)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close(context.Background()) })
	if err := roundTrip(t, b); err != nil {
		t.Fatalf("publish and consume with OAUTHBEARER: %v", err)
	}

	wrong, err := kafka.FromConfig(oauthKafkaConfig(t, "wrong-secret"), quiet)
	if err != nil {
		t.Fatal(err)
	}
	defer wrong.Close(context.Background())
	if err := publishOnce(wrong); err == nil {
		t.Fatal("a client Keycloak refuses must not reach the broker")
	}

	// A token the broker cannot verify (unsigned, wrong issuer) is refused by
	// the broker itself, not only by the identity provider.
	o, err := kafka.OptionsFromSection(kafkaSASLConfig(t, map[string]any{"sasl_mechanism": "", "sasl_username": "", "sasl_password": ""}),
		"messaging.kafka", quiet)
	if err != nil {
		t.Fatal(err)
	}
	forged := "eyJhbGciOiJub25lIn0.eyJzdWIiOiJtYWxsb3J5IiwiaXNzIjoiaHR0cDovL2V2aWwiLCJhdWQiOiJncmFmdC1hcGkiLCJleHAiOjQxMDI0NDQ4MDB9."
	o.Extra = append(o.Extra, kgo.SASL(oauth.Auth{Token: forged}.AsMechanism()))
	fb, err := kafka.New(o)
	if err != nil {
		t.Fatal(err)
	}
	defer fb.Close(context.Background())
	if err := publishOnce(fb); err == nil {
		t.Fatal("a forged token must be refused by the broker")
	}
}

// TestKafkaMechanismFromCode adds a SASL mechanism in code to options read
// from configuration: the path for Kerberos, cloud SDK credentials or any
// mechanism of your own. Here an OAUTHBEARER mechanism built by hand.
func TestKafkaMechanismFromCode(t *testing.T) {
	o, err := kafka.OptionsFromSection(kafkaSASLConfig(t, map[string]any{"sasl_mechanism": "", "sasl_username": "", "sasl_password": ""}),
		"messaging.kafka", quiet)
	if err != nil {
		t.Fatal(err)
	}
	var fetched atomic.Int32
	ts := (&clientcredentials.Config{ClientID: "graft-it", ClientSecret: "graft-it-secret", TokenURL: keycloakTokenURL(t)}).
		TokenSource(context.Background())
	o.Extra = append(o.Extra, kgo.SASL(oauth.Oauth(func(context.Context) (oauth.Auth, error) {
		fetched.Add(1)
		tok, err := ts.Token()
		if err != nil {
			return oauth.Auth{}, err
		}
		return oauth.Auth{Token: tok.AccessToken}, nil
	})))
	b, err := kafka.New(o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close(context.Background()) })
	if err := roundTrip(t, b); err != nil {
		t.Fatalf("publish and consume with a mechanism from code: %v", err)
	}
	if fetched.Load() == 0 {
		t.Fatal("the mechanism from code was not used")
	}
}

func publishOnce(b messaging.Broker) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return b.Publish(ctx, messaging.Message{Topic: fmt.Sprintf("refused-%d", time.Now().UnixNano()), Body: []byte("x")})
}

// startDB runs db.Module with the given options and configuration, and returns
// the default database.
func startDB(t *testing.T, cfg map[string]any, opts ...db.ModuleOption) (*db.DB, error) {
	t.Helper()
	var d *db.DB
	app, err := graft.New(graft.WithLogger(quiet), graft.Profile("dev"),
		graft.WithConfig(config.FromMap(map[string]any{"database": cfg})), db.Module(opts...),
		graft.NewModule("t", graft.Invoke(func(x *db.DB) { d = x })))
	if err != nil {
		return nil, err
	}
	if err := app.Start(context.Background()); err != nil {
		return nil, err
	}
	t.Cleanup(func() { _ = app.Stop(context.Background()) })
	return d, nil
}

func caPool(t *testing.T, file string) *x509.CertPool {
	t.Helper()
	pem, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		t.Fatalf("no certificate in %s", file)
	}
	return pool
}

// mysqlTLSConnector verifies the server against roots, through the driver's
// own connector: the way to give MySQL a private CA without registering a
// named TLS configuration globally.
func mysqlTLSConnector(roots *x509.CertPool) db.ConnectorFunc {
	return func(in db.ConnectInput) (driver.Connector, error) {
		mc, err := mysql.ParseDSN(in.Config.DSN)
		if err != nil {
			return nil, err
		}
		mc.TLS = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
		return mysql.NewConnector(mc)
	}
}

func TestMySQLOverVerifiedTLSThroughAConnector(t *testing.T) {
	cfg := map[string]any{"driver": "mysql", "dsn": need(t, "GRAFT_IT_MYSQL_TLS_DSN"), "migrate": "off"}
	d, err := startDB(t, cfg, db.WithConnector(mysqlTLSConnector(caPool(t, cert(t, "ca.pem")))))
	if err != nil {
		t.Fatal(err)
	}
	var name, cipher string
	if err := d.QueryRow(context.Background(), "SHOW SESSION STATUS LIKE 'Ssl_cipher'").Scan(&name, &cipher); err != nil {
		t.Fatal(err)
	}
	if cipher == "" {
		t.Fatal("the connection is not encrypted")
	}
	if _, err := startDB(t, cfg, db.WithConnector(mysqlTLSConnector(caPool(t, otherCA(t))))); err == nil {
		t.Fatal("a server certificate from another CA must be refused")
	}
}

// TestPostgresPasswordFromAConnector gives Postgres a password only code
// knows, fetched for each new connection: how IAM tokens (AWS RDS, Cloud SQL,
// Entra ID) and rotated secrets work.
func TestPostgresPasswordFromAConnector(t *testing.T) {
	u, err := url.Parse(need(t, "GRAFT_IT_PG_DSN"))
	if err != nil {
		t.Fatal(err)
	}
	password, _ := u.User.Password()
	u.User = url.User(u.User.Username()) // the DSN in configuration has no password
	var asked atomic.Int32
	connector := func(secret string) db.ConnectorFunc {
		return func(in db.ConnectInput) (driver.Connector, error) {
			pc, err := pgx.ParseConfig(in.Config.DSN)
			if err != nil {
				return nil, err
			}
			return stdlib.GetConnector(*pc, stdlib.OptionBeforeConnect(func(_ context.Context, c *pgx.ConnConfig) error {
				asked.Add(1)
				c.Password = secret
				return nil
			})), nil
		}
	}
	cfg := map[string]any{"driver": "pgx", "dsn": u.String(), "migrate": "off", "max_open_conns": 4, "conn_max_lifetime": "1s"}
	d, err := startDB(t, cfg, db.WithConnector(connector(password)))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	var one int
	if err := d.QueryRow(ctx, "SELECT 1").Scan(&one); err != nil {
		t.Fatal(err)
	}
	before := asked.Load()
	time.Sleep(1500 * time.Millisecond) // past conn_max_lifetime: the pool reconnects
	if err := d.QueryRow(ctx, "SELECT 1").Scan(&one); err != nil {
		t.Fatal(err)
	}
	if before == 0 || asked.Load() <= before {
		t.Fatalf("the password must be fetched for every new connection: %d then %d", before, asked.Load())
	}
	if _, err := startDB(t, cfg, db.WithConnector(connector("wrong"))); err == nil || !strings.Contains(err.Error(), "password") {
		t.Fatalf("a wrong password from the connector fails startup: %v", err)
	}
}

func clusterAddrs(t *testing.T) []any {
	var out []any
	for _, a := range strings.Split(need(t, "GRAFT_IT_REDIS_CLUSTER_ADDRS"), ",") {
		out = append(out, a)
	}
	return out
}

// TestRedisClusterFromConfig stores keys across a 3-master cluster: several
// addresses select Cluster mode, and keys land on every master.
func TestRedisClusterFromConfig(t *testing.T) {
	addrs := clusterAddrs(t)
	s, err := gredis.FromConfig(config.FromMap(map[string]any{"cache": map[string]any{"redis": map[string]any{
		"addrs": addrs, "key_prefix": fmt.Sprintf("it%d:", time.Now().UnixNano())}}}), quiet)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	for i := range 300 {
		k := fmt.Sprintf("k%d", i)
		if err := s.Set(ctx, k, []byte(k), time.Minute); err != nil {
			t.Fatalf("set %s: %v", k, err)
		}
		if v, ok, err := s.Get(ctx, k); err != nil || !ok || string(v) != k {
			t.Fatalf("get %s: %q %v %v", k, v, ok, err)
		}
	}
	for _, a := range addrs {
		node := goredis.NewClient(&goredis.Options{Addr: a.(string)})
		n, err := node.DBSize(ctx).Result()
		_ = node.Close()
		if err != nil || n == 0 {
			t.Errorf("master %s holds %d keys (%v): keys must spread over the cluster", a, n, err)
		}
	}
}

// TestRedisSentinelFromConfig finds the master through a sentinel.
func TestRedisSentinelFromConfig(t *testing.T) {
	s, err := gredis.FromConfig(config.FromMap(map[string]any{"cache": map[string]any{"redis": map[string]any{
		"addrs": []any{need(t, "GRAFT_IT_REDIS_SENTINEL_ADDR")}, "master_name": need(t, "GRAFT_IT_REDIS_SENTINEL_MASTER"),
		"key_prefix": fmt.Sprintf("it%d:", time.Now().UnixNano())}}}), quiet)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	if err := s.Set(ctx, "k", []byte("v"), time.Minute); err != nil {
		t.Fatal(err)
	}
	if v, ok, err := s.Get(ctx, "k"); err != nil || !ok || string(v) != "v" {
		t.Fatalf("%q %v %v", v, ok, err)
	}
}
