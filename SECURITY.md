# Security policy

## Reporting a vulnerability

Please report suspected vulnerabilities **privately**, not in a public issue or pull request.

Use GitHub's private vulnerability reporting: on https://github.com/Octophyn/graft, open the **Security** tab and choose **Report a vulnerability**. Only the maintainer can see the report.

Include what you found, the version or commit, how to reproduce it, and what you think the impact is. A failing test is the best report.

## What to expect

Graft is maintained by one person. These are the targets it holds itself to:

- acknowledgement within 3 working days;
- an assessment (accepted, needs more information, or not a vulnerability, with reasons) within 10 working days;
- a fix or mitigation for an accepted report, released as a patch to the supported versions (below), and a security advisory with credit to the reporter unless you prefer otherwise;
- coordinated disclosure: please allow up to 90 days before details are made public; you will be told if less or more is needed.

## Supported versions

Every module is below `v1.0.0` today, and security fixes are released on the latest release of each module only: upgrade to receive them. Once the v1 modules reach `v1.0.0` (see [Stability](DevDocs/reference/stability.md)), the latest minor release of the latest major version receives security fixes; pre-1.0 modules keep receiving them on their latest release only.

## Scope

In scope: the Graft modules in this repository, and the code `graft generate` emits. Out of scope: vulnerabilities in dependencies that Graft does not call (report them upstream; `make vuln` runs `govulncheck` over every module), and misconfiguration the documentation warns about.

## What has been reviewed

The security design has been reviewed by the framework's author; that is a self-review, not an independent audit. The areas it covered least are the payload handling of `messaging`, `jobs` and `outbox`, the TLS and SASL settings of the Kafka, NATS and Redis drivers, and `cache/redis`; review them yourself before relying on them for sensitive data.

Automated checks: CI runs `govulncheck` over every module before a change reaches `master` and weekly, fuzzes the parsers of untrusted input weekly, and Dependabot proposes dependency updates weekly. TLS and every authentication mode of the integrations (Kafka SASL and OAUTHBEARER, NATS credentials, RabbitMQ, Redis and database TLS, OAuth2 login with PKCE through Keycloak, Vault) are tested against the real services in `make integration`.
