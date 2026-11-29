package kafka

import (
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/sasl"
	"github.com/twmb/franz-go/pkg/sasl/plain"
	"github.com/twmb/franz-go/pkg/sasl/scram"

	"github.com/Octophyn/graft/config"
	"github.com/Octophyn/graft/internal/tlsfiles"
	"github.com/Octophyn/graft/messaging"
)

// Config is the "messaging.kafka" configuration section.
//
//	messaging:
//	  kafka:
//	    brokers: [kafka-1:9092, kafka-2:9092]
//	    partitions: 12            # used when the driver creates a missing topic
type Config struct {
	Brokers              []string      `validate:"required"`
	ClientID             string        `config:"client_id" default:"graft"`
	Partitions           int           `default:"4" validate:"min=1,max=10000"`
	ReplicationFactor    int           `config:"replication_factor" default:"1" validate:"min=1,max=10"`
	DisableTopicCreation bool          `config:"disable_topic_creation"`
	AckInterval          time.Duration `config:"ack_interval" default:"1s" validate:"min=10ms"`
	SessionTimeout       time.Duration `config:"session_timeout" default:"10s" validate:"min=1s"`
	// TLS connects with TLS, verifying the brokers against the system roots.
	// The tls_* files give a private CA, a client certificate (mutual TLS)
	// and the name to verify; setting any of them turns TLS on.
	TLS           bool
	TLSCAFile     string `config:"tls_ca_file"`
	TLSCertFile   string `config:"tls_cert_file"`
	TLSKeyFile    string `config:"tls_key_file"`
	TLSServerName string `config:"tls_server_name"`
	// SASL authenticates to the brokers: sasl_mechanism is PLAIN,
	// SCRAM-SHA-256 or SCRAM-SHA-512 (empty: no SASL). Use it with TLS:
	// PLAIN sends the password as it is.
	SASLMechanism string `config:"sasl_mechanism"`
	SASLUsername  string `config:"sasl_username"`
	SASLPassword  string `config:"sasl_password" secret:"true"`
}

// FromConfig builds the broker from the "messaging.kafka" section. Pass it to
// messaging.WithBrokerFunc.
func FromConfig(c *config.Config, log *slog.Logger) (messaging.Broker, error) {
	return FromSection(c, "messaging.kafka", log)
}

// FromSection builds the broker from any configuration section shaped like
// Config, for applications that keep several Kafka clusters.
func FromSection(c *config.Config, section string, log *slog.Logger) (messaging.Broker, error) {
	cfg, err := config.Bind[Config](c, section)
	if err != nil {
		return nil, err
	}
	o := Options{Brokers: cfg.Brokers, ClientID: cfg.ClientID, Partitions: cfg.Partitions, ReplicationFactor: cfg.ReplicationFactor,
		DisableTopicCreation: cfg.DisableTopicCreation, AckInterval: cfg.AckInterval, SessionTimeout: cfg.SessionTimeout, Logger: log}
	files := tlsfiles.Files{CA: cfg.TLSCAFile, Cert: cfg.TLSCertFile, Key: cfg.TLSKeyFile, ServerName: cfg.TLSServerName}
	if cfg.TLS || files.Set() {
		tc, err := tlsfiles.Client(files)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", section, err)
		}
		o.TLS = tc
	}
	mech, err := saslFrom(cfg)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", section, err)
	}
	if mech != nil {
		o.Extra = append(o.Extra, kgo.SASL(mech))
	}
	return New(o)
}

// saslFrom builds the SASL mechanism the configuration asks for, or nil.
func saslFrom(cfg Config) (sasl.Mechanism, error) {
	m := strings.ToUpper(strings.TrimSpace(cfg.SASLMechanism))
	if m == "" {
		if cfg.SASLUsername != "" || cfg.SASLPassword != "" {
			return nil, fmt.Errorf("sasl_username and sasl_password need sasl_mechanism (PLAIN, SCRAM-SHA-256 or SCRAM-SHA-512)")
		}
		return nil, nil
	}
	if cfg.SASLUsername == "" || cfg.SASLPassword == "" {
		return nil, fmt.Errorf("sasl_mechanism %s needs sasl_username and sasl_password", m)
	}
	switch m {
	case "PLAIN":
		return plain.Auth{User: cfg.SASLUsername, Pass: cfg.SASLPassword}.AsMechanism(), nil
	case "SCRAM-SHA-256":
		return scram.Auth{User: cfg.SASLUsername, Pass: cfg.SASLPassword}.AsSha256Mechanism(), nil
	case "SCRAM-SHA-512":
		return scram.Auth{User: cfg.SASLUsername, Pass: cfg.SASLPassword}.AsSha512Mechanism(), nil
	}
	return nil, fmt.Errorf("sasl_mechanism %q is not supported: use PLAIN, SCRAM-SHA-256 or SCRAM-SHA-512", cfg.SASLMechanism)
}
