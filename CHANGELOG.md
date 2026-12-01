# Changelog

Every change that can affect code or configuration written against an earlier
release: API changes, behaviour changes and fixes. Modules are versioned and
tagged separately (`web/v0.1.0`), so each entry names the modules it touches.

The core, `web`, `db`, `actuator`, `security` and `test` follow the v1
compatibility promise once they reach `v1.0.0` (see `STABILITY.md`). The other
modules are pre-1.0 and may change in a minor release; such changes are listed
here, and `graft upgrade` reports the ones it can detect in your code.

## v0.0.1 (2026-12-01)

First release: every published module is tagged `v0.0.1` (`v0.0.1`,
`web/v0.0.1`, `db/v0.0.1`...). From here on modules are versioned
independently: `scripts/release.sh` releases any subset of modules, each at
its own version (`scripts/release.sh - web@v0.0.2 db@v0.1.0`), and a module
requires its siblings at their latest released versions.

- **`graft new`** requires Graft `v0.0.1` and runs `go mod tidy` and
  `graft generate` with or without `--replace`.
- **v1 API, reviewed and frozen:**
  - core (`graft`, `config`, `di`, `errs`): modules, dependency injection,
    lifecycle, layered configuration with live reload, errors, logging and
    tracing;
  - `web`, `db`, `actuator`, `security`, `test`.
- **Pre-1.0 modules:** `cache` and `cache/redis`, `jobs`, `messaging` with
  `messaging/kafka` and `messaging/nats`, `outbox`, `otel`, `httpclient`,
  `resilience` with `resilience/shed`, `rpc`, `tenancy`, and the `security`
  extensions `oauth2`, `webauthn`, `authserver` and `passwordx`.
- **CLI (`cmd/graft`):** `new`, `generate`, `dev`, `doctor`, `docs`, `api`,
  `upgrade` and `migrate`.
- **Databases:** Postgres, MySQL 8.0 or later, and SQLite. `jobs` does not
  support MySQL yet and refuses to start on it.
