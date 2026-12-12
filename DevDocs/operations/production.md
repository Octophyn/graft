# Production checklist

What to check and configure before a Graft service takes production traffic, and how it behaves under a deployment platform.

## Before the first deploy

```bash
graft doctor --profile prod     # wiring, configuration and production-readiness findings
graft security check            # development settings left in production, exposed endpoints
graft config validate --profile prod
```

`graft doctor --profile prod` builds the application the way production would, without starting it, and reports what is unsafe or unfinished: open management endpoints, `security.default_access: public`, Graft Docs or the try-it console on, a missing `actuator.token`, a rate limit that is off, migrations that would run automatically, and more. Run it in CI with `--fail-on warning`. See [CLI](../reference/cli.md#production-readiness-checks-graft-doctor).

## Checklist

- **Profile.** No `GRAFT_PROFILE` means `prod`. Keep development settings in `config-dev.yaml` only.
- **TLS.** Terminate TLS at a proxy or load balancer. If the application is reached over HTTPS, turn on `server.hsts` (off by default: it is hard to undo in browsers).
- **Limits.** The server caps open connections at `server.max_connections` (10,000 by default) and bodies at `server.max_body_bytes`. Set per-client connection and rate limits at the load balancer too: `security.rate_limit` counts per instance.
- **Behind a proxy**, set `security.rate_limit.trust_proxy_header` and `security.rate_limit.proxy_hops`, or every client shares the proxy's address.
- **Management endpoints.** Serve them on a private port (`actuator.port`) and set `actuator.token` (from a secret manager: `${vault://...}`). See [Actuator](actuator.md).
- **Database.** Use Postgres or MySQL for more than one instance; SQLite is for a single instance at low write load. Run migrations as a deploy step (`graft migrate up`, or `GRAFT_TOOL="migrate up" ./app`) and set `database.migrate: check` so a replica that meets the wrong schema refuses to start. See [Migrations](../data/migrations.md).
- **Secrets.** Reference them from a secret manager or a mounted file instead of plain environment variables; they rotate without a restart. See [Secrets](../security/secrets.md).
- **Versions.** Pin module versions. Modules below `v1.0.0` may change in a minor release: read the [changelog](../../CHANGELOG.md) and run `graft upgrade` when you move ([Upgrading](../guides/upgrading.md)).
- **Generated code.** Ship with `graft generate` output, checked in CI with `graft generate --check`.

## Deployment shape

One binary, configured per environment by profile files, environment variables and secret references.

- One binary, profile selected by `GRAFT_PROFILE`.
- Put management endpoints on a private port (`actuator.port`) and set
  `actuator.token`.
- Run migrations explicitly in prod: a deploy step (`graft migrate up`, or
  `GRAFT_TOOL="migrate up" ./app`), and `database.migrate: check` on the replicas so
  one that meets the wrong schema refuses to start; automatically in dev/test (`auto`).
  See [Migrations](../data/migrations.md).
- Jobs, the scheduler and the outbox relay are safe on every instance (leases in
  the database); set `jobs.concurrency: 0` to make an instance API-only.
- Set `server.shutdown_delay` so load balancers drain before listeners close.

## Kubernetes probes

| Probe | Path | Meaning |
|---|---|---|
| startup | `/startupz` | the application finished starting (migrations checked, components started) |
| liveness | `/healthz` | the process is alive; it does not check dependencies, so a database outage does not restart pods |
| readiness | `/readyz` | every `graft.HealthChecker` passes (database, brokers, caches); unready during startup and shutdown |

On `SIGTERM` the application turns unready, waits `server.shutdown_delay` so the load balancer stops sending traffic, stops accepting connections, drains requests, streams and workers in reverse dependency order, and exits within the shutdown timeout. Set `terminationGracePeriodSeconds` above `shutdown_delay` plus that timeout.

## Running jobs, the scheduler and the outbox relay

They are safe on every instance: work is claimed with leases in the database and a schedule fires once across instances. To keep an instance API-only, set `jobs.concurrency: 0`.

## What Graft does not do for you

- An independent security review has not been done yet; see the [security model](../security/security-model.md) and review the parts you rely on.
- Rate limits and response caches are per instance unless you give them a shared store.
- Cross-database transactions are not supported: a transaction belongs to one datasource.
