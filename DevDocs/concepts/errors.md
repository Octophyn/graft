# Errors

Graft has one error type with a stable, machine-readable code. Handlers return it; the web module renders it in the response envelope, the gRPC module maps it to a status, and the API docs list it.

## Declaring and returning errors

```go
var ErrUserNotFound = errs.NotFound("USER_NOT_FOUND", "user not found")

return User{}, ErrUserNotFound.With("id", id)   // adds structured detail, original untouched
```

Constructors: `BadRequest`, `Unauthorized`, `Forbidden`, `NotFound`, `Conflict`,
`Unprocessable`, `TooManyRequests`, `Unavailable`, `Timeout`, `Internal(cause)`,
and `errs.New(code, message, httpStatus, grpcCode)` for anything else.
`errs.From(err)` turns any error into an `*errs.Error` (unknown errors become
`INTERNAL` without leaking the message). Declare the errors an endpoint can
return in `Fails` so they appear in the docs and in `ExpectContract()`.

## What clients see

```json
{"status":"failure","msg":"user not found","code":"USER_NOT_FOUND","request_id":"7f3c9a1e2b4d6f80","trace_id":"","data":{"id":42}}
```

The HTTP status is the error's own (404 here); the body is the [response envelope](../web/responses.md#the-response-envelope). Codes are the contract: messages are for people and may change, so clients match on `code`. Every code the framework itself returns is listed in [Error codes](../reference/error-codes.md).

## Your own error types

To render an error type of your own (a domain error, a library's error) without wrapping it, register a mapper: `Router.UseErrorMapper(func(err error) (*errs.Error, bool))`. See [Responses](../web/responses.md#extending-the-response-pipeline).
