package nats

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"time"

	natsgo "github.com/nats-io/nats.go"

	"github.com/Octophyn/graft/config"
	"github.com/Octophyn/graft/internal/tlsfiles"
	"github.com/Octophyn/graft/messaging"
)

// Config is the "messaging.nats" configuration section.
//
//	messaging:
//	  nats:
//	    url: nats://nats-1:4222,nats://nats-2:4222
//	    partitions: 8
type Config struct {
	URL           string        `validate:"required"`
	Partitions    int           `default:"4" validate:"min=1,max=1024"`
	SubjectPrefix string        `config:"subject_prefix" default:"graft"`
	AckWait       time.Duration `config:"ack_wait" default:"30s" validate:"min=1s"`
	MaxAge        time.Duration `config:"max_age" default:"0s" validate:"min=0s"`
	Replicas      int           `default:"1" validate:"min=1,max=5"`
	Memory        bool
	// TLS connects with TLS, verifying the server against the system roots.
	// The tls_* files give a private CA, a client certificate (mutual TLS)
	// and the name to verify; setting any of them turns TLS on.
	TLS           bool
	TLSCAFile     string `config:"tls_ca_file"`
	TLSCertFile   string `config:"tls_cert_file"`
	TLSKeyFile    string `config:"tls_key_file"`
	TLSServerName string `config:"tls_server_name"`
	// Credentials: at most one of user and password, token, or creds_file
	// (a .creds file holding a user JWT and NKey seed).
	User      string
	Password  string `secret:"true"`
	Token     string `secret:"true"`
	CredsFile string `config:"creds_file"`
}

// FromConfig builds the broker from the "messaging.nats" section. Pass it to
// messaging.WithBrokerFunc.
func FromConfig(c *config.Config, log *slog.Logger) (messaging.Broker, error) {
	return FromSection(c, "messaging.nats", log)
}

// FromSection builds the broker from any configuration section shaped like
// Config, for applications that keep several NATS clusters.
func FromSection(c *config.Config, section string, log *slog.Logger) (messaging.Broker, error) {
	cfg, err := config.Bind[Config](c, section)
	if err != nil {
		return nil, err
	}
	connect, err := connectOptions(cfg)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", section, err)
	}
	return New(Options{URL: cfg.URL, Partitions: cfg.Partitions, SubjectPrefix: cfg.SubjectPrefix,
		AckWait: cfg.AckWait, MaxAge: cfg.MaxAge, Replicas: cfg.Replicas, Memory: cfg.Memory, Connect: connect})
}

// connectOptions turns the TLS and credential settings into nats.go options.
func connectOptions(cfg Config) ([]natsgo.Option, error) {
	var opts []natsgo.Option
	files := tlsfiles.Files{CA: cfg.TLSCAFile, Cert: cfg.TLSCertFile, Key: cfg.TLSKeyFile, ServerName: cfg.TLSServerName}
	if cfg.TLS || files.Set() {
		tc, err := tlsfiles.Client(files)
		if err != nil {
			return nil, err
		}
		opts = append(opts, natsgo.Secure(tc))
	}
	kinds := 0
	if cfg.User != "" || cfg.Password != "" {
		if cfg.User == "" || cfg.Password == "" {
			return nil, errors.New("user and password must be set together")
		}
		kinds++
		opts = append(opts, natsgo.UserInfo(cfg.User, cfg.Password))
	}
	if cfg.Token != "" {
		kinds++
		opts = append(opts, natsgo.Token(cfg.Token))
	}
	if cfg.CredsFile != "" {
		if _, err := os.Stat(cfg.CredsFile); err != nil {
			return nil, fmt.Errorf("creds_file: %w", err)
		}
		kinds++
		opts = append(opts, natsgo.UserCredentials(cfg.CredsFile))
	}
	if kinds > 1 {
		return nil, errors.New("set one kind of credentials: user and password, token, or creds_file")
	}
	return opts, nil
}
