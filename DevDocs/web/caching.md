# Response caching and conditional requests

Cache successful GET responses on the server, isolated per tenant and caller, and answer conditional requests with ETags, 304 and 412.

## Response caching

```go
web.Get(api, "/products/{id}", web.Endpoint[IDReq, Product]{
    Run:   s.Get,
    Cache: web.CacheFor(5 * time.Minute),               // .Shared(), .VaryBy("Accept-Language")
})

// after a change, from any instance:
err := router.InvalidateCache(ctx, "products.get")      // the endpoint's Name, or "GET /products/{id}"
```

- A successful **GET** (or HEAD) is cached for the TTL; the same request is
  then answered without running the handler (`X-Cache: HIT`). Errors are
  never cached, and concurrent misses of one key run the handler once.
- **Isolation by default.** The key is the endpoint, the path, the query and
  the **tenant**; on an endpoint that requires authentication it also has the
  **caller's identity**, so one user never receives another's response.
  `.Shared()` opts out for responses that are the same for everyone;
  `.VaryBy(header...)` adds request headers.
- It runs after authorization, validation and the rate limit: a request that
  may not call the endpoint never reaches the cache.
- The result is cached, not the bytes: a hit is rebuilt into a fresh envelope
  (its own request id) and `ETag` handling still applies. Results that write
  their own response (`Responder`: files, streams, `web.Cached`) are refused
  at startup; so is `Cache` on anything but GET.
- **Store.** In process by default (up to 10,000 entries). Share one across
  instances with `router.SetResponseCache(store)`: any `cache.Store` fits,
  such as the Redis store:
  `graft.Invoke(func(r *web.Router, s *redis.Store) { r.SetResponseCache(s) })`.
  `InvalidateCache` then reaches every instance within a second.
- `Handle` option: `web.Cache(web.CacheFor(time.Minute))`. The descriptor
  shows it (`behaviour.cache`).

This is server-side caching. For browser and CDN caching send
`Cache-Control` with `web.Cached(res, maxAge, etag)`.

## Conditional requests (ETags)

```go
web.Get(api, "/notes/{id}", web.Endpoint[IDReq, Note]{
    Run:  s.Get,
    ETag: func(n Note) string { return n.Version }, // or AutoETag: true
})

web.Put(api, "/notes/{id}", web.Endpoint[UpdateReq, Note]{
    RequireIfMatch: true, // 428 when the client sends no If-Match
    ETag: func(n Note) string { return n.Version },
    Run: func(ctx context.Context, in UpdateReq) (Note, error) {
        cur, err := s.Get(ctx, in.ID.Value)
        if err != nil {
            return Note{}, err
        }
        if ok, _ := web.IfMatch(ctx, cur.Version); !ok {
            return Note{}, web.ErrPreconditionFailed // 412: changed since the client read it
        }
        return s.Update(ctx, cur, in.Body.Value)
    },
})
```

- `ETag` runs on every successful response and sends the tag (quotes added).
  A GET or HEAD whose `If-None-Match` matches gets **304** with no body.
- `AutoETag` is the same without code: a weak tag from the encoded response
  data (the envelope's request id is left out). The handler still runs; what
  is saved is the transfer. Prefer `ETag` from a version column when there is
  one.
- `RequireIfMatch` answers **428** before the handler when `If-Match` is
  missing, and declares `PRECONDITION_REQUIRED` and `PRECONDITION_FAILED`
  for the docs. `IfMatch` compares strongly (a weak tag never matches) and
  accepts `*`.
- `web.Cached(res, maxAge, etag)` does the same for one response, with
  `Cache-Control`.
- `Handle` options: `web.ETagFrom(fn)`, `web.AutoETag()`, `web.RequireIfMatch()`.
