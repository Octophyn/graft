package kafka

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/sasl"
	"github.com/twmb/franz-go/pkg/sasl/aws"
	"github.com/twmb/franz-go/pkg/sasl/oauth"
	"github.com/twmb/franz-go/pkg/sasl/plain"
	"github.com/twmb/franz-go/pkg/sasl/scram"
	"golang.org/x/oauth2/clientcredentials"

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
//
// Connections can use TLS (with a private CA and client certificates) and any
// of the SASL mechanisms below. For anything else (Kerberos, credentials from
// a cloud SDK, a custom dialer or SASL mechanism) build the Options with
// OptionsFromSection and add franz-go options in code, or use DriverWith.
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
	// SASL authenticates to the brokers. sasl_mechanism is one of (empty: no SASL):
	//
	//	PLAIN, SCRAM-SHA-256, SCRAM-SHA-512   with sasl_username and sasl_password
	//	OAUTHBEARER                           with the sasl_oauth_* settings
	//	AWS_MSK_IAM                           with the aws_* settings
	//
	// Use it with TLS: PLAIN sends the password as it is.
	SASLMechanism string `config:"sasl_mechanism"`
	SASLUsername  string `config:"sasl_username"`
	SASLPassword  string `config:"sasl_password" secret:"true"`
	// OAUTHBEARER fetches tokens from an OAuth 2.0 token endpoint with the
	// client-credentials grant (Keycloak, Okta, Entra ID, Confluent Cloud's
	// identity pools...) and renews them before they expire.
	// sasl_oauth_extensions are "key=value" SASL extensions, for example
	// [logicalCluster=lkc-123, identityPoolId=pool-abc] for Confluent Cloud.
	SASLOAuthTokenURL     string   `config:"sasl_oauth_token_url"`
	SASLOAuthClientID     string   `config:"sasl_oauth_client_id"`
	SASLOAuthClientSecret string   `config:"sasl_oauth_client_secret" secret:"true"`
	SASLOAuthScopes       []string `config:"sasl_oauth_scopes"`
	SASLOAuthExtensions   []string `config:"sasl_oauth_extensions"`
	// AWS_MSK_IAM signs in to Amazon MSK with an access key. Left empty, the
	// standard AWS_ACCESS_KEY_ID, AWS_SECRET_ACCESS_KEY and AWS_SESSION_TOKEN
	// environment variables are read at each connection. For an IAM role
	// (instance profile, EKS pod identity), use DriverWith with the AWS SDK's
	// credentials (see the package documentation).
	AWSAccessKeyID     string `config:"aws_access_key_id"`
	AWSSecretAccessKey string `config:"aws_secret_access_key" secret:"true"`
	AWSSessionToken    string `config:"aws_session_token" secret:"true"`
}

// FromConfig builds the broker from the "messaging.kafka" section. Pass it to
// messaging.WithBrokerFunc.
func FromConfig(c *config.Config, log *slog.Logger) (messaging.Broker, error) {
	return FromSection(c, "messaging.kafka", log)
}

// FromSection builds the broker from any configuration section shaped like
// Config, for applications that keep several Kafka clusters.
func FromSection(c *config.Config, section string, log *slog.Logger) (messaging.Broker, error) {
	o, err := OptionsFromSection(c, section, log)
	if err != nil {
		return nil, err
	}
	return New(o)
}

// OptionsFromSection reads a configuration section shaped like Config into
// Options without connecting, so code can add to it before calling New: a
// SASL mechanism or credentials the configuration cannot express, a dialer,
// any franz-go option.
//
//	messaging.WithBrokerFunc(func(c *config.Config, log *slog.Logger) (messaging.Broker, error) {
//	    o, err := kafka.OptionsFromSection(c, "messaging.kafka", log)
//	    if err != nil {
//	        return nil, err
//	    }
//	    o.Extra = append(o.Extra, kgo.SASL(myMechanism))
//	    return kafka.New(o)
//	})
func OptionsFromSection(c *config.Config, section string, log *slog.Logger) (Options, error) {
	cfg, err := config.Bind[Config](c, section)
	if err != nil {
		return Options{}, err
	}
	o := Options{Brokers: cfg.Brokers, ClientID: cfg.ClientID, Partitions: cfg.Partitions, ReplicationFactor: cfg.ReplicationFactor,
		DisableTopicCreation: cfg.DisableTopicCreation, AckInterval: cfg.AckInterval, SessionTimeout: cfg.SessionTimeout, Logger: log}
	files := tlsfiles.Files{CA: cfg.TLSCAFile, Cert: cfg.TLSCertFile, Key: cfg.TLSKeyFile, ServerName: cfg.TLSServerName}
	if cfg.TLS || files.Set() {
		tc, err := tlsfiles.Client(files)
		if err != nil {
			return Options{}, fmt.Errorf("%s: %w", section, err)
		}
		o.TLS = tc
	}
	mech, err := saslFrom(cfg)
	if err != nil {
		return Options{}, fmt.Errorf("%s: %w", section, err)
	}
	if mech != nil {
		o.Extra = append(o.Extra, kgo.SASL(mech))
	}
	return o, nil
}

const mechanisms = "PLAIN, SCRAM-SHA-256, SCRAM-SHA-512, OAUTHBEARER or AWS_MSK_IAM"

// saslFrom builds the SASL mechanism the configuration asks for, or nil.
func saslFrom(cfg Config) (sasl.Mechanism, error) {
	m := strings.ToUpper(strings.TrimSpace(cfg.SASLMechanism))
	password := cfg.SASLUsername != "" || cfg.SASLPassword != ""
	oauthSet := cfg.SASLOAuthTokenURL != "" || cfg.SASLOAuthClientID != "" || cfg.SASLOAuthClientSecret != "" ||
		len(cfg.SASLOAuthScopes) > 0 || len(cfg.SASLOAuthExtensions) > 0
	awsSet := cfg.AWSAccessKeyID != "" || cfg.AWSSecretAccessKey != "" || cfg.AWSSessionToken != ""
	switch {
	case m == "" && (password || oauthSet || awsSet):
		return nil, fmt.Errorf("SASL credentials are set but sasl_mechanism is empty: use %s", mechanisms)
	case m == "":
		return nil, nil
	case password && m != "PLAIN" && !strings.HasPrefix(m, "SCRAM-"):
		return nil, fmt.Errorf("sasl_username and sasl_password are for PLAIN and SCRAM, not %s", m)
	case oauthSet && m != "OAUTHBEARER":
		return nil, fmt.Errorf("the sasl_oauth_* settings are for OAUTHBEARER, not %s", m)
	case awsSet && m != "AWS_MSK_IAM":
		return nil, fmt.Errorf("the aws_* settings are for AWS_MSK_IAM, not %s", m)
	}
	switch m {
	case "PLAIN", "SCRAM-SHA-256", "SCRAM-SHA-512":
		if cfg.SASLUsername == "" || cfg.SASLPassword == "" {
			return nil, fmt.Errorf("sasl_mechanism %s needs sasl_username and sasl_password", m)
		}
		switch m {
		case "PLAIN":
			return plain.Auth{User: cfg.SASLUsername, Pass: cfg.SASLPassword}.AsMechanism(), nil
		case "SCRAM-SHA-256":
			return scram.Auth{User: cfg.SASLUsername, Pass: cfg.SASLPassword}.AsSha256Mechanism(), nil
		default:
			return scram.Auth{User: cfg.SASLUsername, Pass: cfg.SASLPassword}.AsSha512Mechanism(), nil
		}
	case "OAUTHBEARER":
		return oauthFrom(cfg)
	case "AWS_MSK_IAM":
		return awsFrom(cfg)
	}
	return nil, fmt.Errorf("sasl_mechanism %q is not supported: use %s, or add a franz-go mechanism in code (OptionsFromSection, DriverWith)", cfg.SASLMechanism, mechanisms)
}

// oauthFrom fetches tokens with the client-credentials grant. The token
// source caches each token until shortly before it expires, so a connection
// (or reconnection) reuses a valid token and only an expiring one is renewed.
func oauthFrom(cfg Config) (sasl.Mechanism, error) {
	if cfg.SASLOAuthTokenURL == "" || cfg.SASLOAuthClientID == "" || cfg.SASLOAuthClientSecret == "" {
		return nil, errors.New("sasl_mechanism OAUTHBEARER needs sasl_oauth_token_url, sasl_oauth_client_id and sasl_oauth_client_secret")
	}
	ext := map[string]string{}
	for _, kv := range cfg.SASLOAuthExtensions {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || strings.TrimSpace(k) == "" {
			return nil, fmt.Errorf("sasl_oauth_extensions: %q is not key=value", kv)
		}
		ext[strings.TrimSpace(k)] = strings.TrimSpace(v)
	}
	cc := clientcredentials.Config{ClientID: cfg.SASLOAuthClientID, ClientSecret: cfg.SASLOAuthClientSecret,
		TokenURL: cfg.SASLOAuthTokenURL, Scopes: cfg.SASLOAuthScopes}
	ts := cc.TokenSource(context.Background())
	return oauth.Oauth(func(context.Context) (oauth.Auth, error) {
		t, err := ts.Token()
		if err != nil {
			return oauth.Auth{}, fmt.Errorf("kafka: fetching an OAUTHBEARER token from %s: %w", cfg.SASLOAuthTokenURL, err)
		}
		return oauth.Auth{Token: t.AccessToken, Extensions: ext}, nil
	}), nil
}

// awsFrom signs MSK IAM requests with the configured key, or with the
// standard environment variables read at each connection.
func awsFrom(cfg Config) (sasl.Mechanism, error) {
	if (cfg.AWSAccessKeyID == "") != (cfg.AWSSecretAccessKey == "") {
		return nil, errors.New("aws_access_key_id and aws_secret_access_key must be set together")
	}
	if cfg.AWSAccessKeyID == "" && cfg.AWSSessionToken != "" {
		return nil, errors.New("aws_session_token needs aws_access_key_id and aws_secret_access_key")
	}
	return aws.ManagedStreamingIAM(func(context.Context) (aws.Auth, error) {
		if cfg.AWSAccessKeyID != "" {
			return aws.Auth{AccessKey: cfg.AWSAccessKeyID, SecretKey: cfg.AWSSecretAccessKey, SessionToken: cfg.AWSSessionToken}, nil
		}
		id, secret := os.Getenv("AWS_ACCESS_KEY_ID"), os.Getenv("AWS_SECRET_ACCESS_KEY")
		if id == "" || secret == "" {
			return aws.Auth{}, errors.New("kafka: AWS_MSK_IAM: no aws_access_key_id in configuration and no AWS_ACCESS_KEY_ID/AWS_SECRET_ACCESS_KEY in the environment")
		}
		return aws.Auth{AccessKey: id, SecretKey: secret, SessionToken: os.Getenv("AWS_SESSION_TOKEN")}, nil
	}), nil
}
