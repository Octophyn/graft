package graft

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/Octophyn/graft/config"
)

// SecretSource registers a source of secret references for scheme, so
// configuration values such as ${awssm://prod/db#password} resolve through it
// (see config.SecretSource). build runs once, after the configuration is
// loaded and before any component is constructed; it reads the source's own
// settings from cfg (which must not reference the source's own scheme). The
// secrets/aws, secrets/gcp, secrets/azure and secrets/vault modules use it;
// file:// is built in.
//
// Experimental: the secret-source API may change in a minor release.
func SecretSource(scheme string, build func(cfg *config.Config, log *slog.Logger) (config.SecretSource, error)) Item {
	return func(s *moduleSpec) { s.secretSources = append(s.secretSources, secretSourceSpec{scheme, build}) }
}

type secretSourceSpec struct {
	scheme string
	build  func(*config.Config, *slog.Logger) (config.SecretSource, error)
}

// secretsConfig is the "secrets" section: how secret references are fetched
// and refreshed.
type secretsConfig struct {
	// RefreshInterval is how often referenced secrets are fetched again; a
	// changed one is applied while the application runs (see
	// config.RefreshSecrets).
	RefreshInterval time.Duration `config:"refresh_interval" default:"5m" validate:"min=1s"`
	// FetchTimeout bounds one fetch.
	FetchTimeout time.Duration `config:"fetch_timeout" default:"10s" validate:"min=100ms"`
	// StartupTimeout is how long the first fetch of a secret is retried.
	StartupTimeout time.Duration `config:"startup_timeout" default:"30s" validate:"min=0s"`
	// RotationGrace is how long a replaced secret is still accepted where that
	// applies (a JWT secret, the actuator token), so a rotation does not cut
	// off what was issued or configured with the previous value.
	RotationGrace time.Duration `config:"rotation_grace" default:"5m" validate:"min=0s"`
}

// installSecretSources applies the "secrets" settings and builds the sources
// the modules registered.
func (a *App) installSecretSources() error {
	sc, err := config.Bind[secretsConfig](a.cfg, "secrets")
	if err != nil {
		return err
	}
	a.cfg.ConfigureSecrets(config.SecretSettings{FetchTimeout: sc.FetchTimeout, StartupTimeout: sc.StartupTimeout,
		RefreshInterval: sc.RefreshInterval, RotationGrace: sc.RotationGrace})
	a.secretRefresh = sc.RefreshInterval
	a.cfg.OnSecretRotation(func(r config.SecretRotation) {
		a.log.Info("secrets rotated: the new values are in use", "secrets", r.Refs)
	})
	for _, m := range a.modules {
		for _, s := range m.spec.secretSources {
			src, err := s.build(a.cfg, a.log)
			if err != nil {
				return fmt.Errorf("module %q: secret source %s://: %w", m.name, s.scheme, err)
			}
			if err := a.cfg.SetSecretSource(s.scheme, src); err != nil {
				return fmt.Errorf("module %q: %w", m.name, err)
			}
		}
	}
	return nil
}

// secretsStep refreshes the secrets the configuration references, while the
// application runs. It is added only when the wiring bound a secret.
func (a *App) secretsStep() step {
	return step{name: "secrets", run: func(ctx context.Context) error {
		every := a.secretRefresh
		if every <= 0 {
			every = 5 * time.Minute
		}
		// Ticking at a fraction of the interval lets a lease shorter than the
		// interval be renewed in time; RefreshSecrets fetches only what is due.
		tick := time.NewTicker(min(every, 30*time.Second))
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return nil
			case <-tick.C:
			}
			if err := a.cfg.RefreshSecrets(Untraced(ctx)); err != nil {
				a.log.Warn("refreshing secrets", "error", err)
			}
		}
	}}
}
