# Security policy

## Reporting a vulnerability

Please report suspected vulnerabilities **privately**, not in a public issue or pull request.

Use GitHub's private vulnerability reporting: on https://github.com/Octophyn/graft, open the **Security** tab and choose **Report a vulnerability**. Only the maintainers can see the report.

Include what you found, the version or commit, how to reproduce it, and what you think the impact is. A failing test is the best report.

## What to expect

These are the targets this project holds itself to:

- acknowledgement within 3 working days;
- an assessment (accepted, needs more information, or not a vulnerability, with reasons) within 10 working days;
- a fix or mitigation for an accepted report, released as a patch to every supported version, and a security advisory with credit to the reporter unless you prefer otherwise;
- coordinated disclosure: we ask for up to 90 days before details are made public, and will tell you if we need less or more.

## Supported versions

The latest minor release of the latest major version receives security fixes. Pre-1.0 modules (see `STABILITY.md`) receive them on their latest release only.

## Scope

In scope: the Graft modules in this repository, and the code `graft generate` emits. Out of scope: vulnerabilities in dependencies that Graft does not call (report them upstream; `make vuln` runs `govulncheck` over every module), and misconfiguration the documentation warns about.

## What has been reviewed

The security design has been reviewed by the framework's author; that is a self-review, not an independent audit.

Automated checks: CI runs `govulncheck` over every module on pull requests and weekly, fuzzes the parsers of untrusted input weekly, and Dependabot proposes dependency updates weekly. TLS and every authentication mode of the integrations (Kafka SASL and OAUTHBEARER, NATS credentials, Redis and database TLS, OAuth2 login with PKCE) are tested against the real services in `make integration`.
