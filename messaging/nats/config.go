package nats

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sync/atomic"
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
//
// Connections can use TLS (with a private CA and client certificates) and
// one kind of credentials below. For anything else (credentials from a secret
// manager or callbacks, a custom dialer, any nats.go option) build the Options
// with OptionsFromSection and add to Options.Connect in code, or use DriverWith.
type Config struct {
	URL           string        `validate:"required"`
	Partitions    int           `default:"4" validate:"min=1,max=1024"`
	SubjectPrefix string        `config:"subject_prefix" default:"graft"`
	AckWait       time.Duration `config:"ack_wait" default:"30s" validate:"min=1s"`
	MaxAge        time.Duration `config:"max_age" default:"0s" validate:"min=0s"`
	Replicas      int           `default:"1" validate:"min=1,max=5"`
	Memory        bool
	// PingInterval and MaxPingsOut are how a dead connection is noticed: after
	// max_pings_out pings go unanswered, the client drops the connection and
	// reconnects. With the defaults a server that stops answering (a host that
	// died, a partition) is noticed within about a minute.
	PingInterval time.Duration `config:"ping_interval" default:"20s" validate:"min=100ms"`
	MaxPingsOut  int           `config:"max_pings_out" default:"3" validate:"min=1,max=100"`
	// TLS connects with TLS, verifying the server against the system roots.
	// The tls_* files give a private CA, a client certificate (mutual TLS)
	// and the name to verify; setting any of them turns TLS on.
	TLS           bool
	TLSCAFile     string `config:"tls_ca_file"`
	TLSCertFile   string `config:"tls_cert_file"`
	TLSKeyFile    string `config:"tls_key_file"`
	TLSServerName string `config:"tls_server_name"`
	// Credentials: at most one of user and password, token, creds_file (a
	// .creds file holding a user JWT and NKey seed, for decentralised auth) or
	// nkey_seed_file (a file holding a user NKey seed, "SU...").
	User         string
	Password     string `secret:"true"`
	Token        string `secret:"true"`
	CredsFile    string `config:"creds_file"`
	NKeySeedFile string `config:"nkey_seed_file"`
}

// FromConfig builds the broker from the "messaging.nats" section. Pass it to
// messaging.WithBrokerFunc.
func FromConfig(c *config.Config, log *slog.Logger) (messaging.Broker, error) {
	return FromSection(c, "messaging.nats", log)
}

// FromSection builds the broker from any configuration section shaped like
// Config, for applications that keep several NATS clusters.
func FromSection(c *config.Config, section string, log *slog.Logger) (messaging.Broker, error) {
	o, err := OptionsFromSection(c, section)
	if err != nil {
		return nil, err
	}
	return New(o)
}

// OptionsFromSection reads a configuration section shaped like Config into
// Options without connecting, so code can add to it before calling New:
// credentials the configuration cannot express, a dialer, any nats.go option.
//
//	messaging.WithBrokerFunc(func(c *config.Config, log *slog.Logger) (messaging.Broker, error) {
//	    o, err := nats.OptionsFromSection(c, "messaging.nats")
//	    if err != nil {
//	        return nil, err
//	    }
//	    o.Connect = append(o.Connect, natsgo.UserJWT(fetchJWT, sign))
//	    return nats.New(o)
//	})
func OptionsFromSection(c *config.Config, section string) (Options, error) {
	cfg, err := config.Bind[Config](c, section)
	if err != nil {
		return Options{}, err
	}
	connect, creds, err := connectOptions(cfg)
	if err != nil {
		return Options{}, fmt.Errorf("%s: %w", section, err)
	}
	o := Options{URL: cfg.URL, Partitions: cfg.Partitions, SubjectPrefix: cfg.SubjectPrefix,
		AckWait: cfg.AckWait, MaxAge: cfg.MaxAge, Replicas: cfg.Replicas, Memory: cfg.Memory,
		PingInterval: cfg.PingInterval, MaxPingsOut: cfg.MaxPingsOut, Connect: connect}
	if creds != nil {
		o.stopRotation = c.OnSecretRotation(func(config.SecretRotation) { creds.rebind(c, section) })
	}
	return o, nil
}

// liveCreds holds the password or token the connection authenticates with,
// read at every (re)connection, and replaced when the secret it comes from is
// rotated. The open connection is not affected; a server that drops it for the
// old credentials is reconnected to with the new ones.
type liveCreds struct {
	cur atomic.Pointer[userPass]
}

type userPass struct{ user, password, token string }

func (l *liveCreds) userInfo() (string, string) { p := l.cur.Load(); return p.user, p.password }
func (l *liveCreds) authToken() string          { return l.cur.Load().token }

func (l *liveCreds) rebind(c *config.Config, section string) {
	cfg, err := config.Bind[Config](c, section)
	if err != nil {
		slog.Error("nats: rotated settings rejected; keeping the current credentials", "section", section, "error", err)
		return
	}
	next, cur := userPass{cfg.User, cfg.Password, cfg.Token}, l.cur.Load()
	switch {
	case next == *cur:
		return // the rotation was for another secret
	case (next.token == "") != (cur.token == "") || (next.user == "") != (cur.user == "") ||
		(next.user != "" && next.password == ""):
		slog.Error("nats: a rotation cannot change the kind of credentials; restart to apply it", "section", section)
		return
	}
	l.cur.Store(&next)
	slog.Info("nats: credentials rotated; reconnections use them", "section", section)
}

// connectOptions turns the TLS and credential settings into nats.go options.
// A user and password or a token are read through the returned liveCreds at
// each connection, so they can be rotated; creds files and NKey seed files are
// read from disk at each connection already.
func connectOptions(cfg Config) ([]natsgo.Option, *liveCreds, error) {
	var opts []natsgo.Option
	var creds *liveCreds
	if cfg.Password != "" || cfg.Token != "" {
		creds = &liveCreds{}
		creds.cur.Store(&userPass{cfg.User, cfg.Password, cfg.Token})
	}
	files := tlsfiles.Files{CA: cfg.TLSCAFile, Cert: cfg.TLSCertFile, Key: cfg.TLSKeyFile, ServerName: cfg.TLSServerName}
	if cfg.TLS || files.Set() {
		tc, err := tlsfiles.Client(files)
		if err != nil {
			return nil, nil, err
		}
		opts = append(opts, natsgo.Secure(tc))
	}
	kinds := 0
	if cfg.User != "" || cfg.Password != "" {
		if cfg.User == "" || cfg.Password == "" {
			return nil, nil, errors.New("user and password must be set together")
		}
		kinds++
		opts = append(opts, natsgo.UserInfoHandler(creds.userInfo))
	}
	if cfg.Token != "" {
		kinds++
		opts = append(opts, natsgo.TokenHandler(creds.authToken))
	}
	if cfg.CredsFile != "" {
		if _, err := os.Stat(cfg.CredsFile); err != nil {
			return nil, nil, fmt.Errorf("creds_file: %w", err)
		}
		kinds++
		opts = append(opts, natsgo.UserCredentials(cfg.CredsFile))
	}
	if cfg.NKeySeedFile != "" {
		opt, err := natsgo.NkeyOptionFromSeed(cfg.NKeySeedFile)
		if err != nil {
			return nil, nil, fmt.Errorf("nkey_seed_file: %w", err)
		}
		kinds++
		opts = append(opts, opt)
	}
	if kinds > 1 {
		return nil, nil, errors.New("set one kind of credentials: user and password, token, creds_file or nkey_seed_file")
	}
	return opts, creds, nil
}
