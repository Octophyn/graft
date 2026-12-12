package rabbitmq

import (
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/Octophyn/graft/config"
	"github.com/Octophyn/graft/internal/tlsfiles"
	"github.com/Octophyn/graft/messaging"
)

// Config is the "messaging.rabbitmq" configuration section.
//
//	messaging:
//	  driver: rabbitmq
//	  rabbitmq:
//	    url: amqps://rabbit.internal:5671/orders   # the vhost is the path
//	    username: orders-svc
//	    password: ${awssm://prod/rabbit#password}
//	    partitions: 8
//
// The password (or credentials in the URL) can come from a secret manager; a
// rotated password is used by the next connection.
type Config struct {
	URL string `validate:"required"`
	// Username and Password authenticate to RabbitMQ when the URL carries none;
	// the password is rotated live when it comes from a secret manager.
	Username string
	// Password authenticates to RabbitMQ, with Username.
	Password       string        `secret:"true"`
	Partitions     int           `default:"4" validate:"min=1,max=256"`
	ExchangePrefix string        `config:"exchange_prefix" default:"graft."`
	Heartbeat      time.Duration `default:"10s" validate:"min=1s"`
	ConnectionName string        `config:"connection_name" default:"graft"`
	// The tls_* files, for an amqps:// URL: a private CA, a client
	// certificate (mutual TLS) and the name to verify.
	TLSCAFile     string `config:"tls_ca_file"`
	TLSCertFile   string `config:"tls_cert_file"`
	TLSKeyFile    string `config:"tls_key_file"`
	TLSServerName string `config:"tls_server_name"`
}

// FromConfig builds the broker from the "messaging.rabbitmq" section. Pass it
// to messaging.WithBrokerFunc.
func FromConfig(c *config.Config, log *slog.Logger) (messaging.Broker, error) {
	return FromSection(c, "messaging.rabbitmq", log)
}

// FromSection builds the broker from any configuration section shaped like
// Config, for applications that use several RabbitMQ servers.
func FromSection(c *config.Config, section string, log *slog.Logger) (messaging.Broker, error) {
	o, err := OptionsFromSection(c, section, log)
	if err != nil {
		return nil, err
	}
	return New(o)
}

// OptionsFromSection reads a configuration section shaped like Config into
// Options without connecting, so code can adjust them before calling New.
func OptionsFromSection(c *config.Config, section string, log *slog.Logger) (Options, error) {
	cfg, err := config.Bind[Config](c, section)
	if err != nil {
		return Options{}, err
	}
	o := Options{URL: cfg.URL, Username: cfg.Username, Password: cfg.Password, Partitions: cfg.Partitions,
		ExchangePrefix: cfg.ExchangePrefix, Heartbeat: cfg.Heartbeat, ConnectionName: cfg.ConnectionName, Logger: log}
	files := tlsfiles.Files{CA: cfg.TLSCAFile, Cert: cfg.TLSCertFile, Key: cfg.TLSKeyFile, ServerName: cfg.TLSServerName}
	if files.Set() {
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
		o.stopRotation = c.OnSecretRotation(func(config.SecretRotation) { creds.rebind(c, section, log) })
	}
	return o, nil
}

// liveCreds holds the username and password the next connection uses,
// replaced when the secret they come from is rotated. The open connection is
// not affected; after a reconnect it authenticates with the new password.
type liveCreds struct {
	cur atomic.Pointer[[2]string]
}

func (l *liveCreds) get() (string, string) { p := l.cur.Load(); return p[0], p[1] }

func (l *liveCreds) rebind(c *config.Config, section string, log *slog.Logger) {
	if log == nil {
		log = slog.Default()
	}
	cfg, err := config.Bind[Config](c, section)
	switch {
	case err != nil:
		log.Error("rabbitmq: rotated settings rejected; keeping the current credentials", "section", section, "error", err)
		return
	case cfg.Password == "":
		log.Error("rabbitmq: the rotated password is empty; keeping the current one", "section", section)
		return
	}
	next := [2]string{cfg.Username, cfg.Password}
	if next == *l.cur.Load() {
		return
	}
	l.cur.Store(&next)
	log.Info("rabbitmq: credentials rotated; the next connection uses them", "section", section)
}
