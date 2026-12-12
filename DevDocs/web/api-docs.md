# API documentation (Graft Docs)

Graft Docs is the API documentation built from your declarations: every endpoint, parameter, rule, response and error, with a try-it console and an OpenAPI collection. The same descriptor covers gRPC methods, topics, jobs and events.

Graft Docs is **off by default**. Turn it on, and choose what it offers, under
`server.docs` (keys may be added in a minor release):

```yaml
server:
  docs:
    enabled: true         # serve /_graft/docs (default false)
    try_it: false         # the "Try it" console, which sends real requests (default false)
    collection: true      # "Download collection" button + /_graft/docs/openapi.json (default true)
    collection_name: ''   # download file name; default = application name, else apicollection
    title: Orders API     # descriptive metadata, also from code (below)
    description: Public order API.
    servers: ["https://api.example.com"]
    tags:                 # describe endpoint tags
      - {name: orders, description: Order management}
    endpoints:            # override what the code declares, by endpoint Name (or "GET /path")
      - {name: orders.get, summary: Fetch one order, tags: [orders]}
      - {name: internal.ping, hidden: true}
    secure:
      enabled: false      # login in front of the docs (default false)
      session_ttl: 8h
      session_secret: ""  # set it when you run more than one instance
      accounts: ["dev:$pbkdf2-sha256$i=600000$..."]
```

The descriptor (`graft.api/v1`) is built from your declarations, types, rules,
`Fails`, auth and Go doc comments, then the `server.docs` settings are applied on top
(**configuration wins over code**). From code, `graft.Invoke(func(d *web.Docs) { d.Meta(web.DocsMeta{...}) })`
supplies the same metadata. `server.docs.enabled` is the switch; the old scalar
form (`server.docs: on|auto|off`) was removed before v1.0 and is refused at startup
(`graft upgrade` points it out).

## Built at build time, regenerated at every start

With `server.docs.enabled`, `graft generate` runs the application in tool mode
(wired, never started), builds the descriptor and the API collection with the
configuration applied, and writes them to `graft_docs_gen.go` beside your `main`
package (overwriting the previous one). Every time the application **starts** it
also generates the docs afresh from the running code and configuration, replacing
any earlier copy, so what is served can never be stale; the build-time copy is
only the fallback if that fails. Do not edit the file; `--no-docs` skips the build
step, and turning the docs off removes the file on the next `graft generate`.
`try_it`, `collection` and `secure` are read at run time, so changing them needs no rebuild.

## What each endpoint page shows

Name, method and path, summary and description, tags, version, `since`, deprecation (with
sunset and replacement), auth requirement, public and tenant mode, timeout, idempotency,
body limit and request type; every parameter (path, query, header, cookie) with type,
required, default, example, enum and validation rules; the request body and each
response body with their fields, an example payload and the documented error codes.
**Copy example** and **Copy schema** (JSON Schema 2020-12, with `$defs` for nested types) are
on every request and response body, and **Copy cURL** gives a ready command for the endpoint
(server URL, path and query values, `Authorization` header for protected endpoints, body).
Examples come from your `example`/`default` declarations, otherwise placeholders.

## Beyond HTTP: gRPC, topics, jobs and events

The descriptor describes the whole service, not only its HTTP routes. The
modules that own the other contracts add them, with no code from you:

| Section | From | What it lists |
|---|---|---|
| `rpc` | `rpc` | every gRPC method: service, method, unary or streaming, request and response messages (described from their protobuf descriptors, so the generated Go internals do not show), access, tenant, timeout, declared errors |
| `topics` | `messaging` | every topic declared with `messaging.NewTopic`: message type, codec, schema version, dead-letter topic, and the consumer groups of this service (concurrency, attempts, timeout, dead-lettering) |
| `jobs` | `jobs` | every job declared with `jobs.Define`: payload, queue, priority, attempts, whether this service handles it (and its timeout), and the schedules that fire it |
| `events` | `events` | each event type with subscribers, and whether each runs synchronously, asynchronously or after commit |

Message types share the catalogue with HTTP bodies: a struct that is both a
response and a topic message is one type, and its page lists everywhere it is
used ("used by `GET /orders/{id}`, topic `orders.placed`, job `send-receipt`").
Graft Docs has a sidebar section and a page for each. A component of your own
can contribute too, by implementing `graft.SurfaceDescriber` (experimental).

`graft api check` / `graft diff` know these contracts:

- **gRPC:** a removed method, a changed message or streaming kind, new
  authentication, scopes or a required tenant are breaking.
- **Topics:** a removed topic, a changed codec, a message type changed without
  a new schema version (`messaging.WithVersion`), a field removed from a
  message or a new required one are breaking; a version bump is a warning
  (consumers handle both during the rollout); a consumer group removed, or no
  longer dead-lettering, is a warning.
- **Jobs:** a job payload is a contract with the jobs already in the queue:
  changing its type or a field's type, removing a field or adding a required
  one, or removing a handled job, is breaking. A schedule removed is a warning.

**AsyncAPI.** With topics, the artifacts include `asyncapi.json`, an AsyncAPI
3.0 document: one channel per topic with its message (payload schema and the
Graft envelope headers), a receive operation per consumer group and a send
operation for a topic declared without a consumer here. `graft export asyncapi
[--check]` writes it for schema registries, event catalogues and AsyncAPI
tools. Publishing is not declared, so a topic this service both publishes and
consumes shows only its receive operations.

## Try it

With `try_it: true` every request/response endpoint gets a console that calls this
application from the browser (streams are explained, not called). It has no
proxy: requests go to the origin that served the docs, with whatever
`Authorization` header you type. Leave it off in production.

## API collection

`/_graft/docs/openapi.json` (the **Download collection** button) is an OpenAPI 3
document with every endpoint, parameter, body schema, response and error code, and
a bearer scheme for endpoints that declare `Auth`. It is tool-neutral: import
it into Postman, Insomnia, Bruno, Hoppscotch, Swagger UI and the like. `servers`
fills the base URL (default: this host and port).

## Secure docs

With `secure.enabled`, the UI, `api.json` and the collection need a login; a
browser is sent to `/_graft/docs/login` (username and password form). Accounts
are `username:hash` entries; create one with

```
printf '%s\n' 'a-long-password' | graft docs account dev
```

and paste the output into `server.docs.secure.accounts` (or set it from the
environment; it is a secret and is masked in `/_graft/config`). Plaintext passwords are
rejected at start-up, and so is `secure.enabled` with no accounts. Hashes are
PBKDF2-SHA256, the format of the `security` module.

Sessions are signed `HttpOnly`, `SameSite=Strict` cookies (`Secure` on TLS) that
last `session_ttl`; removing an account ends its sessions. The login form is
CSRF-protected, five failed logins from one address lock it out for 15 minutes, and
unknown users cost the same time as wrong passwords. This protects the documentation,
not the API: the application's own authentication is unchanged. Without
`session_secret` a random key is used, so logins end on restart.

`graft docs diff old.json new.json` fails CI on breaking API changes: save
`/_graft/docs/api.json` from a run as the baseline and compare later runs against it
([CLI](../reference/cli.md)).
