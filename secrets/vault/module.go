package vault

import (
	"log/slog"
	"net/http"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/config"
)

// Option configures Module.
type Option func(*options)

type options struct {
	scheme, section string
	client          *http.Client
}

// Scheme and Section register a second Vault (another cluster): references
// ${<scheme>://...} resolve through the settings in section.
//
//	vault.Module(), vault.Module(vault.Scheme("vault-eu"), vault.Section("secrets.vault_eu"))
func Scheme(s string) Option { return func(o *options) { o.scheme = s } }

// Section sets the configuration section (default "secrets.vault").
func Section(s string) Option { return func(o *options) { o.section = s } }

// WithHTTPClient replaces the HTTP client (its TLS settings then come from it,
// not from the tls_* keys).
func WithHTTPClient(c *http.Client) Option { return func(o *options) { o.client = c } }

// Module registers the vault:// secret scheme, configured by the
// "secrets.vault" section (see Config).
func Module(opts ...Option) graft.Module {
	o := options{scheme: "vault", section: "secrets.vault"}
	for _, opt := range opts {
		opt(&o)
	}
	return graft.NewModule("secrets/"+o.scheme, graft.SecretSource(o.scheme, func(c *config.Config, log *slog.Logger) (config.SecretSource, error) {
		cfg, err := config.Bind[Config](c, o.section)
		if err != nil {
			return nil, err
		}
		return New(cfg, log, o.client)
	}))
}
