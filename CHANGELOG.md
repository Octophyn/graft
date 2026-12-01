# Changelog

Every change that can affect code or configuration written against an earlier
release: API changes, behaviour changes and fixes. Modules are versioned and
tagged separately (`web/v0.1.0`), so each entry names the modules it touches.

The core, `web`, `db`, `actuator`, `security` and `test` follow the v1
compatibility promise once they reach `v1.0.0` (see `STABILITY.md`). The other
modules are pre-1.0 and may change in a minor release; such changes are listed
here, and `graft upgrade` reports the ones it can detect in your code.

## 2026-12-01: dependency security fixes

`otel/v0.0.2`, `rpc/v0.0.2`, `messaging/kafka/v0.0.2`, `messaging/nats/v0.0.2`,
`security/passwordx/v0.0.2`, `security/webauthn/v0.0.2`. No API or behaviour
change. Upgrade with `go get github.com/Octophyn/graft/<module>@v0.0.2`.

- `golang.org/x/net` v0.63.0 in `otel` and `rpc`: fixes GO-2026-6603,
  GO-2026-6610, GO-2026-6611, GO-2026-6612, GO-2026-6617, GO-2026-6860 and
  GO-2026-6866, of which govulncheck found code paths reaching nine.
- `golang.org/x/crypto` v0.59.0 in `messaging/kafka`, `messaging/nats`,
  `security/passwordx` and `security/webauthn`, and
  `github.com/klauspost/compress` v1.20.5 in `messaging/nats`: advisories on
  the required versions (GO-2026-5013 to 5033, 5932, 6303, 6354, 6355, 6865),
  none reachable from Graft's code.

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
