# Changelog

Every change that can affect code or configuration written against an earlier
release: API changes, behaviour changes and fixes. Modules are versioned and
tagged separately (`web/v0.1.0`), so each entry names the modules it touches.

The core, `web`, `db`, `actuator`, `security` and `test` follow the v1
compatibility promise once they reach `v1.0.0` (see `STABILITY.md`). The other
modules are pre-1.0 and may change in a minor release; such changes are listed
here, and `graft upgrade` reports the ones it can detect in your code.

## Unreleased

First release, planned as `v0.1.0` for every published module.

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
