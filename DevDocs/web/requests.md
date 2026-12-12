# Requests

A request is a struct of typed wrappers: the wrapper says where a value comes from, and rules declared on the real fields validate it before the handler runs. This page covers parameters, bodies, validation, forms and streamed uploads.

## Request types

A request is a struct of typed wrappers. The wrapper says where the value comes
from; the struct says nothing else.

| Wrapper | Source | Notes |
|---|---|---|
| `web.Path[T]` | `{name}` in the path | Always required. Wire name is the snake_case field name (`UserID` is `{user_id}`). |
| `web.Query[T]` | query string | `.Set` reports whether the client sent it. Slices accept `a,b` or repeats. |
| `web.Header[T]` | request header | |
| `web.Cookie[T]` | cookie | |
| `web.Body[T]` | JSON body | `Validate() error` on the request runs after the typed rules. |
| `web.Empty` | nothing | As `Req`: no binding at all. As `Res`: 200 with a success envelope whose `data` is `null`. |

`T` can be a string, integer or float type, `bool`, `time.Duration`, `time.Time`,
`*time.Time`, or a slice of those.

```go
type ListUsersReq struct {
	Limit  web.Query[int]
	Cursor web.Query[string]
	Trace  web.Header[string]
}

func (r *ListUsersReq) Fields() []web.Decl {
	return []web.Decl{
		web.QueryParam(&r.Limit).Default(20).Range(1, 100).Doc("Page size"),
		web.QueryParam(&r.Cursor).MaxLen(64),
		web.HeaderParam(&r.Trace).Name("X-Trace-Id"),
	}
}
```

### Rules

Rules are typed builders on the real fields, so a rename updates them and a
mistake (`Min` on a string, a path field not in the path) **panics at startup**.

`web.Field(&x)` (body fields), `PathParam`, `QueryParam`, `HeaderParam`,
`CookieParam`, then chain: `Required`, `Default`, `Min`, `Max`, `Range`, `Len`,
`MinLen`, `MaxLen`, `OneOf`, `Email`, `URL`, `UUID`, `Name` (wire name), `Doc`,
`Example`.

```go
type CreateUserBody struct {
	Name  string `json:"name"`
	Email string `json:"email"`
}

func (b *CreateUserBody) Fields() []web.Decl {
	return []web.Decl{
		web.Field(&b.Name).Required().MinLen(2).MaxLen(50).Doc("Display name").Example("Ada"),
		web.Field(&b.Email).Required().Email(),
	}
}

type CreateUserReq struct{ Body web.Body[CreateUserBody] }   // in.Body.Value is validated
```

Nested types declare their own rules; violations carry the full path
(`items[1].qty`). A request that breaks a rule never reaches `Run`: **422
`VALIDATION_FAILED`** listing every violation. A value that cannot be parsed is
a **400**.

Cross-field rules go in `Validate() error` on the request type:

```go
func (r *CreateOrderReq) Validate() error {
	if r.Body.Value.Express && r.Body.Value.Country != "US" {
		return errs.Unprocessable("EXPRESS_US_ONLY", "express shipping is US only")
	}
	return nil
}
```

### Forms and file uploads (`web.Form`)

`web.Form[T]` is a request body in `multipart/form-data` or `application/x-www-form-urlencoded` (a JSON `web.Body` stays the default). `T` is a struct; field names are snake_case (or the `json` tag), and the supported types are the query-parameter scalars and slices, pointers (optional), `web.Upload`, `*web.Upload` and `[]web.Upload`. Rules in `T.Fields()` apply as for JSON.

```go
type UploadReq struct{ Form web.Form[Upload] }
type Upload struct {
	Title string
	Tags  []string
	Cover web.Upload
}
func (u *Upload) Fields() []web.Decl { return []web.Decl{web.Field(&u.Title).Required().MaxLen(80), web.Field(&u.Cover).Required()} }

web.Post(r, "/covers", web.Endpoint[UploadReq, web.Empty]{Name: "covers.upload", MaxBodyBytes: 20 << 20, Run: ...})
```

`Upload` offers `Name()` (reduced to its last path element), `Size()`, `ContentType()` (client-declared), `Open()` and `DetectedContentType()` (sniffed from the bytes: trust this, not the declared type). A wrong field type is `400 INVALID_PARAMETER`, a non-form body `415`, a malformed one `400 MALFORMED_FORM`, a missing required field or failed rule `422`. Up to 8 MiB of a body is held in memory, the rest goes to temporary files that are removed when the request ends. A `Form` is read completely before the handler runs; for very large files, or to process a file while it arrives, use a streamed `web.Multipart` body (below).

`Endpoint.MaxBodyBytes` replaces `server.max_body_bytes` for one endpoint, up or down: raise it for uploads and keep the global limit small. `graft generate` emits plain-Go binders for `web.Form` and `web.Multipart` bodies like any other request; `GRAFT_NO_CODEGEN=1` falls back to the reflective binder, which behaves identically (the codegen conformance tests send the same multipart bodies to both).

### Streamed uploads (`web.Multipart`)

`web.Multipart` is a request body read part by part while it arrives. Nothing is buffered beyond a few kilobytes and nothing goes to disk, so a multi-gigabyte file can be copied straight to storage, hashed or parsed as it uploads.

```go
type StoreReq struct {
	Bucket web.Path[string]
	Body   web.Multipart
}

web.Post(r, "/buckets/{bucket}/files", web.Endpoint[StoreReq, Stored]{
	Name: "files.store", MaxBodyBytes: 10 << 30, Timeout: time.Hour,
	Run: func(ctx context.Context, in StoreReq) (Stored, error) {
		for {
			p, err := in.Body.Next()
			if err == io.EOF {
				break
			}
			if err != nil {
				return Stored{}, err // 400 MALFORMED_FORM / TOO_MANY_PARTS, 413 over the limit
			}
			if p.IsFile() {
				if _, err := io.Copy(dst, p); err != nil { // dst: your storage writer
					return Stored{}, err
				}
			}
		}
		return Stored{}, nil
	},
})
```

A `Part` is an `io.Reader` with `FormName()`, `IsFile()`, `FileName()` (reduced to its last path element), `ContentType()` (client-declared), `Header()`, `DetectedContentType()` (sniffs the first 512 bytes without consuming them) and `Value(max)` for small text fields. Parts are read in order: `Next` discards the rest of the previous part. Before the handler runs, a non-multipart `Content-Type` is `415`, and path, query, header and cookie parameters are bound and validated as usual. The body itself is untouched until the handler reads it.

Limits: `Endpoint.MaxBodyBytes` (or `server.max_body_bytes`) caps the whole body, and more than 1000 parts is `400 TOO_MANY_PARTS`. While the body streams, `server.read_timeout` acts as an idle timeout: the upload may take as long as it needs while bytes keep arriving, and the response still gets the full `server.write_timeout` afterwards. The handler deadline (`Endpoint.Timeout`, `server.request_timeout`) is not extended, so set `Endpoint.Timeout` for long uploads.
