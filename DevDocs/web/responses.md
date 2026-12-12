# Responses

Every JSON response, success or failure, has the same envelope. This page covers the envelope, the built-in response types, pagination, other wire formats and how to extend the response pipeline.

## The response envelope

Every JSON response, success or failure, from every endpoint, middleware, guard,
the 404/405 fallback, a recovered panic, the actuator and the docs, has the same
shape (`web.Envelope[T]`):

```json
{
  "status": "success",
  "msg": "",
  "code": "OK",
  "request_id": "7f3c9a1e2b4d6f80",
  "trace_id": "4bf92f3577b34da6a3ce929d0e0e4736",
  "data": {"id": 1, "name": "Ada"}
}
```

| Field | Success | Failure |
|---|---|---|
| `status` | `"success"` | `"failure"` |
| `msg` | `""`, or the `Msg` of `Created`, `Accepted`, `WithStatus`, `NoContent` | the error's message (safe to show) |
| `code` | `"OK"` | the stable error code (`EMAIL_TAKEN`, `VALIDATION_FAILED`...) |
| `request_id`, `trace_id` | from the request (`trace_id` is `""` without tracing) | same |
| `data` | the endpoint's value; `null` for `web.Empty` | validation errors: the list of violations; other errors: their `With` details as an object; otherwise `null` |

Every key is always present. The HTTP status line still carries the real status
(201, 404, 422, 503...), so proxies, retries, caches and monitoring keep working.
A validation failure looks like:

```json
{
  "status": "failure",
  "msg": "request validation failed",
  "code": "VALIDATION_FAILED",
  "request_id": "7f3c9a1e2b4d6f80",
  "trace_id": "",
  "data": [
    {"field": "email", "in": "body", "rule": "email", "message": "must be a valid email address"},
    {"field": "age", "in": "body", "rule": "min=18", "message": "must be at least 18"}
  ]
}
```

`INVALID_PARAMETER` and `INVALID_BODY` (values that do not parse) carry the same list.
`field` is the JSON name (`items[0].sku` for nested values) and `in` is where it came from
(`path`, `query`, `header`, `cookie`, `body`), so a path `id` and a body `id` never collide.

What is written as it is, without the envelope:

- bodies that are not JSON: `web.File`, `web.CSV`/`CSVStream`, `web.Text`, `web.HTML`, `web.XML`,
  `web.Raw`, `web.Stream`, Prometheus `/metrics`, pprof profiles, the Graft Docs assets and
  their `api.json`/`openapi.json` documents (their **errors** are envelopes);
- statuses that cannot have a body: 304 Not Modified, HEAD responses, 1xx, the WebSocket
  upgrade, and a 204 an endpoint sets explicitly with `Endpoint.Status`;
- a CORS preflight (204);
- protocol responses whose JSON is fixed by a standard: the OAuth 2.0 token, introspection,
  discovery and JWKS endpoints of `security/authserver`;
- what Go's HTTP server answers before a request reaches Graft (a malformed request line,
  headers too large).

A failure after the response has started (a `web.Stream` whose source breaks, a panic after
the first byte) cannot change the status or append an envelope: the connection is aborted,
so the client sees a broken transfer rather than a complete-looking one. Server-Sent Events
and WebSocket carry the envelope per message instead (see [Streaming](streaming.md)).

For plain handlers (`Router.Handle`), write JSON with `web.WriteData(w, r, status, data)`,
`web.WriteEnvelope(w, r, status, env)` or `web.WriteError(w, r, err)`. An error such a handler
writes in another format (`http.Error`'s plain text) is turned into a failure envelope whose
code is the status in upper snake case (`404 NOT_FOUND`); `web.EnvelopeErrors(h)` does the
same for any third-party handler you mount yourself.

| `Res` | Result |
|---|---|
| any struct, slice or map | the envelope's `data`, status 200 (or `Status`) |
| `web.Empty` | 200, `data: null` |
| implements `web.Responder` | takes over the response (redirect, CSV download, plain text, files) |

```go
type CSVDownload struct{ Rows [][]string }

func (c CSVDownload) Respond(w http.ResponseWriter, r *http.Request) error {
	w.Header().Set("Content-Type", "text/csv")
	return csv.NewWriter(w).WriteAll(c.Rows)
}
```

Extra documented success responses: `web.Responses(web.Resp[Draft](202, "saved as a draft"))`.
Document failures with `Fails` (or `web.Fails(...)`): they all share the failure envelope.

## Built-in response types

You rarely need to write a `Responder` yourself. These are ready to return as `Res`
(they may gain fields in a minor release). Each documents its own
status and content type in Graft Docs through `web.Describer`; a custom response type
opts in the same way (`ResponseDocs() []web.ResponseInfo`, valid on the zero value).

| Type | Response |
|---|---|
| `web.Created[T]{Body, Location, Msg}` | 201 + `Location` |
| `web.Accepted[T]{Body, StatusURL, Msg}` | 202 + `Content-Location` |
| `web.NoContent{Msg}` | 200 with `data: null`, for endpoints that only sometimes have nothing to return |
| `web.WithStatus[T]{Status, Body, Msg}` | JSON with a status chosen per call |
| `web.Found/SeeOther/MovedPermanently/TemporaryRedirect/PermanentRedirect(url)`, `web.Redirect{URL, Status}` | redirects: `Location`, and an envelope whose data is `{"location": url}` |
| `web.Text`, `web.HTML`, `web.XML[T]`, `web.Raw{...}`, `web.Stream{...}` | other content types |
| `web.CSV{Filename, Header, Rows}`, `web.CSVStream{... Rows iter.Seq2}` | CSV, in memory or streamed |
| `web.File{Path or Content, Name, ETag, Inline}` | `http.ServeContent`: Range, `If-Modified-Since`, ETag; download name is sanitised |
| `web.WithHeaders(res, k, v...)`, `web.WithCookie(res, c)`, `web.Cached(res, maxAge, etag)` | add headers, cookies, `Cache-Control`, ETag and 304 to any of the above |

Types whose status varies per call (`Redirect`, `WithStatus`, `Raw`, `Stream`) show a default
in the docs; set `Endpoint.Status` to document the one you return. `File` and `Redirect` take a
path or URL as given: never build them from unvalidated input.

## Pagination

Two shapes, same recipe. Declare ordinary `web.Query` fields (request types cannot be embedded),
normalise them, return a page:

```go
type ListReq struct {
	Page web.Query[int]
	Size web.Query[int]
	Sort web.Query[string]
}
func (r *ListReq) Fields() []web.Decl {
	return []web.Decl{
		web.QueryParam(&r.Page).Default(1).Min(1),
		web.QueryParam(&r.Size).Default(20).Range(1, 100),
	}
}

q := web.NewOffset(in.Page.Value, in.Size.Value)        // q.Offset(), q.Limit()
keys, err := web.SortKeys(in.Sort.Value, "id", "name")  // allow-listed: safe to map to columns
return web.NewOffsetPage(rows, q, total), nil            // items, page, size, total, total_pages
```

- **Offset**: `web.OffsetPage[T]` sets `X-Total-Count` and `Link` (`first`, `prev`, `next`, `last`).
- **Cursor**: fetch `q.FetchLimit()` rows, then `web.NewCursorPage(rows, q, cursorOf)` trims the extra
  row, sets `has_more` and `next_cursor`, and writes `Link` (`next`, `prev`). `web.NewCursorCodec(secret)`
  makes opaque tokens; with a secret they are HMAC-signed, so a forged or edited cursor is a 400
  `INVALID_CURSOR`. Without a secret treat a decoded value as untrusted input.

The Link URLs reuse the request path and query, replacing `page`/`size`/`cursor`; name your fields to
match (`web.PageParam`, `SizeParam`, `CursorParam`, `LimitParam`).

## Extending the response pipeline

| Hook | Use |
|---|---|
| `router.RegisterEncoder("application/xml", web.EncoderFunc(...))` | wire formats for plain bodies, chosen by `Accept` (q-values honoured; JSON is always available and the default; no match is 406 `NOT_ACCEPTABLE`; `Vary: Accept` is set). The encoder receives the whole envelope (`web.Envelope[any]`), so every format carries the same fields. Costs nothing until one is registered. |
| `router.UseFilter(func(r, *web.ResponseMeta) error)` | adjust status, headers, data (`Body`) or message (`Msg`) of every plain response; an error becomes a failure envelope |
| `Router.UseErrorMapper(func(err) (*errs.Error, bool))` | render your own error types: return the code, message, status and details to send; consulted for errors that are not already `*errs.Error`, by every route of the router and its groups and by middleware that calls `web.WriteError`; first match wins. The message and details reach the client as they are |
| `router.RegisterDecoder(mediaType, web.Decoder)` (experimental) | request bodies in another media type, chosen by `Content-Type`; JSON is always accepted; an unknown type is 415 `UNSUPPORTED_MEDIA_TYPE` listing what is accepted. Body limit, strict mode and validation apply as for JSON |
| `router.RegisterFormat(web.Format)` (experimental) | both of the above for one media type |

Encoders and filters apply to plain bodies only; a `Responder` owns its response. A failure
envelope is written in a registered format when the client's `Accept` prefers it, and as JSON
otherwise; once a format is registered every failure carries `Vary: Accept`. With formats
registered, a request whose `Accept` names neither JSON, `*/*` nor a registered type gets 406 (as
`RegisterEncoder` always did). An encoder or decoder that implements `web.TypedFormat` is offered only for the types it
handles (elsewhere: 406, or 415 for a body). Graft Docs and the OpenAPI document list the extra
media types per endpoint. See `e2e/responses_builtin.go` for each type in use.

## MessagePack and protobuf

Two ready formats, each its own module so `web` gains no dependency:

```go
graft.Run(web.Module(), msgpack.Module(), protobuf.Module(), ...)
```

- **`web/msgpack`** (`application/msgpack`, and `application/x-msgpack` in requests): the JSON body
  in another encoding, on every endpoint. Responses are encoded to JSON as usual (generated
  encoders included) and converted; requests are converted to JSON and decoded by `encoding/json`.
  So field names, `omitempty`, strict mode, type errors and validation are exactly JSON's, and the
  two can never differ in shape. Times are RFC 3339 strings and `[]byte` base64, as in JSON;
  MessagePack timestamps and binary values in a request are converted to those (a timestamp outside
  years 0-9999 is refused). The decoder checks every declared length against the bytes received,
  nests as deep as `encoding/json` allows (10000) and costs time and memory in proportion to the
  body (it is fuzzed). No third-party library: the established Go ones are unmaintained.
- **`web/protobuf`** (`application/x-protobuf`, and `application/protobuf` in requests): for
  endpoints whose body and response are generated messages (`web.Body[*pb.NewOrder]`,
  `Res = *pb.Order`); elsewhere it is not offered. The response is a `graft.web.v1.Envelope`
  (`web/protobuf/envelope.proto`: status, msg, code, request_id, trace_id, and `data` with the
  message serialized; in a failure, a `google.protobuf.Value` with the violations or details). Go
  clients use `protobuf.DecodeEnvelope(b)` then `env.Unpack(&msg)` or `env.Failure()`. Strict mode
  refuses unknown fields at any depth, in time and memory proportional to the message.

## Errors

Return an `*errs.Error` ([Errors](../concepts/errors.md#declaring-and-returning-errors)). The client gets a
failure envelope with the error's HTTP status, its stable `code`, its message as
`msg`, the `request_id` and (when tracing) `trace_id`; details attached with
`With` are the `data`. A non-`errs` error is a generic 500 (`INTERNAL`,
`"internal error"`) that does not leak its message. Panics are recovered the
same way.
