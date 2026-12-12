package redis

import (
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/Octophyn/graft/config"
	"github.com/Octophyn/graft/internal/tlsfiles"
)

// Config is the "cache.redis" configuration section.
//
//	cache:
//	  redis:
//	    addrs: [redis-1:6379]          # several = Cluster; with master_name = Sentinels
//	    password: ${REDIS_PASSWORD}
//	    key_prefix: "billing:"
//	    tls_ca_file: /etc/redis-ca.pem  # a private CA; any tls_* key turns TLS on
//
// One address is a single server; several are a Redis Cluster; with
// master_name they are Sentinels. For anything else (credentials from a
// secret manager, a custom dialer, any go-redis option) build the Options
// with OptionsFromSection and set Options.Client in code, or use DriverWith.
type Config struct {
	Addrs      []string `validate:"required"`
	MasterName string   `config:"master_name"`
	// Username and Password authenticate to Redis (ACL user; password alone for
	// the default user). Password is rotated live when it comes from a secret
	// manager.
	Username string
	// Password authenticates to Redis, with Username for an ACL user.
	Password string `secret:"true"`
	DB       int    `validate:"min=0,max=15"`
	// TLS connects with TLS, verifying the server against the system roots.
	// The tls_* files give a private CA, a client certificate (mutual TLS)
	// and the name to verify; setting any of them turns TLS on.
	TLS           bool
	TLSCAFile     string        `config:"tls_ca_file"`
	TLSCertFile   string        `config:"tls_cert_file"`
	TLSKeyFile    string        `config:"tls_key_file"`
	TLSServerName string        `config:"tls_server_name"`
	KeyPrefix     string        `config:"key_prefix"`
	PoolSize      int           `config:"pool_size" validate:"min=0"`
	DialTimeout   time.Duration `config:"dial_timeout" default:"5s" validate:"min=1ms"`
	ReadTimeout   time.Duration `config:"read_timeout" default:"3s" validate:"min=1ms"`
	WriteTimeout  time.Duration `config:"write_timeout" default:"3s" validate:"min=1ms"`
}

// FromConfig builds the store from the "cache.redis" section.
func FromConfig(c *config.Config, _ *slog.Logger) (*Store, error) {
	return FromSection(c, "cache.redis")
}

// FromSection builds the store from any configuration section shaped like
// Config, for applications that keep several Redis connections.
func FromSection(c *config.Config, section string) (*Store, error) {
	o, err := OptionsFromSection(c, section)
	if err != nil {
		return nil, err
	}
	return New(o)
}

// OptionsFromSection reads a configuration section shaped like Config into
// Options without connecting, so code can adjust them before calling New, or
// build its own client from them (Options.UniversalOptions) and set
// Options.Client.
func OptionsFromSection(c *config.Config, section string) (Options, error) {
	cfg, err := config.Bind[Config](c, section)
	if err != nil {
		return Options{}, err
	}
	o := Options{Addrs: cfg.Addrs, MasterName: cfg.MasterName, Username: cfg.Username, Password: cfg.Password,
		DB: cfg.DB, KeyPrefix: cfg.KeyPrefix, PoolSize: cfg.PoolSize,
		DialTimeout: cfg.DialTimeout, ReadTimeout: cfg.ReadTimeout, WriteTimeout: cfg.WriteTimeout}
	files := tlsfiles.Files{CA: cfg.TLSCAFile, Cert: cfg.TLSCertFile, Key: cfg.TLSKeyFile, ServerName: cfg.TLSServerName}
	if cfg.TLS || files.Set() {
		tc, err := tlsfiles.Client(files)
		if err != nil {
			return Options{}, fmt.Errorf("%s: %w", section, err)
		}
		o.TLS = tc
	}
	if cfg.Password != "" {
		creds := &liveCreds{}
		creds.cur.Store(&[2]string{cfg.Username, cfg.Password})
		o.creds = creds
		o.stopRotation = c.OnSecretRotation(func(config.SecretRotation) { creds.rebind(c, section) })
	}
	return o, nil
}

// liveCreds holds the username and password new connections authenticate
// with, replaced when the secret they come from is rotated. Open connections
// stay authenticated (Redis does not drop them when a password changes).
type liveCreds struct {
	cur atomic.Pointer[[2]string]
}

func (l *liveCreds) get() (string, string) { p := l.cur.Load(); return p[0], p[1] }

func (l *liveCreds) rebind(c *config.Config, section string) {
	cfg, err := config.Bind[Config](c, section)
	switch {
	case err != nil:
		slog.Error("redis: rotated settings rejected; keeping the current credentials", "section", section, "error", err)
		return
	case cfg.Password == "":
		slog.Error("redis: the rotated password is empty; keeping the current one", "section", section)
		return
	}
	next := [2]string{cfg.Username, cfg.Password}
	if next == *l.cur.Load() {
		return // the rotation was for another secret
	}
	l.cur.Store(&next)
	slog.Info("redis: credentials rotated; new connections use them", "section", section)
}
