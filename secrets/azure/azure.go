// Package azure resolves ${azkv://...} secret references against Azure Key
// Vault.
//
//	graft.Run(graft.Name("shop"), azure.Module(), db.Module(), ...)
//
//	database:
//	  dsn: ${azkv://shop-vault/db-dsn}
//	security:
//	  jwt:
//	    secret: ${azkv://shop-vault/jwt?version=0123456789abcdef0123456789abcdef}
//
// A reference is <vault>/<secret>: the vault's name (its host is
// <name>.vault.azure.net, or another cloud's suffix, see Config) or its full
// host name, then the secret's name, optionally ?version=; #field picks one
// key of a JSON secret. The application authenticates with
// DefaultAzureCredential (a managed identity, AKS workload identity, the
// environment, or the Azure CLI in development); credentials are never
// configuration values. Grant it the "Key Vault Secrets User" role (or a
// "get" secret access policy) on the vaults it reads.
package azure

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
	"github.com/Azure/azure-sdk-for-go/sdk/security/keyvault/azsecrets"
	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/config"
)

// Config is the "secrets.azure" configuration section. Every key is optional.
// A user-assigned managed identity is chosen with AZURE_CLIENT_ID, as for
// every Azure SDK (AKS workload identity sets it).
type Config struct {
	// DNSSuffix is appended to vault names: vault.azure.net (default),
	// vault.azure.cn, vault.usgovcloudapi.net. A reference whose vault part
	// is a full host name ignores it.
	DNSSuffix string `config:"dns_suffix" default:"vault.azure.net"`
}

// Source fetches secrets from Key Vault. It implements config.SecretSource.
type Source struct {
	cfg  Config
	cred azcore.TokenCredential
	opts *azsecrets.ClientOptions

	mu      sync.Mutex
	clients map[string]*azsecrets.Client // by vault URL
}

// New prepares the source. A nil cred means DefaultAzureCredential; opts are
// passed to every vault client (tests use them).
func New(cfg Config, cred azcore.TokenCredential, opts *azsecrets.ClientOptions) (*Source, error) {
	if cfg.DNSSuffix == "" {
		cfg.DNSSuffix = "vault.azure.net"
	}
	if cred == nil {
		c, err := azidentity.NewDefaultAzureCredential(nil)
		if err != nil {
			return nil, fmt.Errorf("azure: no credential: %w", err)
		}
		cred = c
	}
	return &Source{cfg: cfg, cred: cred, opts: opts, clients: map[string]*azsecrets.Client{}}, nil
}

func (s *Source) client(vault string) (*azsecrets.Client, error) {
	host := vault
	if !strings.ContainsAny(vault, ".:") {
		host = vault + "." + s.cfg.DNSSuffix
	}
	u := "https://" + host
	s.mu.Lock()
	defer s.mu.Unlock()
	if c := s.clients[u]; c != nil {
		return c, nil
	}
	c, err := azsecrets.NewClient(u, s.cred, s.opts)
	if err != nil {
		return nil, err
	}
	s.clients[u] = c
	return c, nil
}

// Fetch implements config.SecretSource.
func (s *Source) Fetch(ctx context.Context, ref string) (config.SecretValue, error) {
	path, query, _ := strings.Cut(ref, "?")
	vault, name, ok := strings.Cut(path, "/")
	if !ok || vault == "" || name == "" || strings.Contains(name, "/") {
		return config.SecretValue{}, &config.PermanentSecretError{Err: fmt.Errorf("azure: %q is not <vault>/<secret>", path)}
	}
	version := ""
	if query != "" {
		q, err := url.ParseQuery(query)
		if err != nil {
			return config.SecretValue{}, &config.PermanentSecretError{Err: fmt.Errorf("azure: %s: %w", path, err)}
		}
		for k := range q {
			if k != "version" {
				return config.SecretValue{}, &config.PermanentSecretError{Err: fmt.Errorf("azure: %s: unknown option %q (version)", path, k)}
			}
		}
		version = q.Get("version")
	}
	c, err := s.client(vault)
	if err != nil {
		return config.SecretValue{}, &config.PermanentSecretError{Err: fmt.Errorf("azure: %s: %w", path, err)}
	}
	res, err := c.GetSecret(ctx, name, version, nil)
	if err != nil {
		err = fmt.Errorf("azure: reading %s: %w", path, err)
		var re *azcore.ResponseError
		if errors.As(err, &re) {
			switch re.StatusCode {
			case http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound:
				return config.SecretValue{}, &config.PermanentSecretError{Err: err}
			}
		}
		var auth *azidentity.AuthenticationFailedError
		if errors.As(err, &auth) {
			return config.SecretValue{}, &config.PermanentSecretError{Err: err}
		}
		return config.SecretValue{}, err
	}
	if res.Value == nil {
		return config.SecretValue{}, &config.PermanentSecretError{Err: fmt.Errorf("azure: %s has no value", path)}
	}
	if res.Attributes != nil && res.Attributes.Enabled != nil && !*res.Attributes.Enabled {
		return config.SecretValue{}, &config.PermanentSecretError{Err: fmt.Errorf("azure: %s is disabled", path)}
	}
	return config.SecretValue{Value: *res.Value}, nil
}

// Option configures Module.
type Option func(*options)

type options struct {
	scheme, section string
	cred            azcore.TokenCredential
	client          *azsecrets.ClientOptions
}

// Scheme and Section register a second configuration (another cloud or
// identity): references ${<scheme>://...} resolve through section.
func Scheme(s string) Option { return func(o *options) { o.scheme = s } }

// Section sets the configuration section (default "secrets.azure").
func Section(s string) Option { return func(o *options) { o.section = s } }

// WithCredential replaces DefaultAzureCredential (for example a credential
// chain built in code).
func WithCredential(c azcore.TokenCredential) Option { return func(o *options) { o.cred = c } }

// WithClientOptions passes options to the Key Vault clients.
func WithClientOptions(c *azsecrets.ClientOptions) Option { return func(o *options) { o.client = c } }

// Module registers the azkv:// secret scheme, configured by the
// "secrets.azure" section (see Config).
func Module(opts ...Option) graft.Module {
	o := options{scheme: "azkv", section: "secrets.azure"}
	for _, opt := range opts {
		opt(&o)
	}
	return graft.NewModule("secrets/"+o.scheme, graft.SecretSource(o.scheme, func(c *config.Config, _ *slog.Logger) (config.SecretSource, error) {
		cfg, err := config.Bind[Config](c, o.section)
		if err != nil {
			return nil, err
		}
		return New(cfg, o.cred, o.client)
	}))
}
