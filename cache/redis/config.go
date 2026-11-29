package redis

import (
	"fmt"
	"log/slog"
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
type Config struct {
	Addrs      []string `validate:"required"`
	MasterName string   `config:"master_name"`
	Username   string
	Password   string `secret:"true"`
	DB         int    `validate:"min=0,max=15"`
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
	cfg, err := config.Bind[Config](c, section)
	if err != nil {
		return nil, err
	}
	o := Options{Addrs: cfg.Addrs, MasterName: cfg.MasterName, Username: cfg.Username, Password: cfg.Password,
		DB: cfg.DB, KeyPrefix: cfg.KeyPrefix, PoolSize: cfg.PoolSize,
		DialTimeout: cfg.DialTimeout, ReadTimeout: cfg.ReadTimeout, WriteTimeout: cfg.WriteTimeout}
	files := tlsfiles.Files{CA: cfg.TLSCAFile, Cert: cfg.TLSCertFile, Key: cfg.TLSKeyFile, ServerName: cfg.TLSServerName}
	if cfg.TLS || files.Set() {
		tc, err := tlsfiles.Client(files)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", section, err)
		}
		o.TLS = tc
	}
	return New(o)
}
