# Static files

Serve files and single-page applications from an embedded or on-disk file system, with ETags, precompressed variants, cache headers and the same access guard as endpoints.

```go
//go:embed dist
var dist embed.FS

sub, _ := fs.Sub(dist, "dist")
web.Static(r, "/app", sub, web.StaticSPA("index.html"))              // a single-page application
web.Static(r, "/assets", os.DirFS("public"), web.StaticCache(365*24*time.Hour, true)) // fingerprinted files
```

- Content type from the extension, a strong ETag from the content (304 on
  `If-None-Match`, cached per file version), `Range`, `HEAD`,
  `If-Modified-Since`.
- `name.br` / `name.gz` next to a file are sent instead when the client
  accepts that encoding (`Content-Encoding`, `Vary: Accept-Encoding`, an ETag
  per variant). Compress at build time; nothing is compressed per request.
- `Cache-Control` is `no-cache` by default (kept, revalidated on every use);
  `StaticCache(d, true)` for fingerprinted assets.
- `StaticSPA("index.html")` serves the shell for paths without an extension
  that are not files (client-side routes); a missing `.js` stays 404.
- `StaticIndex` sets the directory index (default `index.html`; `""` for
  none). There are never directory listings.
- Dotfiles (`.env`, `.git/`) are refused unless `StaticDotfiles()`; `..` cannot
  leave the file system.
- Public by default; `StaticAuth(web.Authenticated())` (or scopes, roles)
  goes through the same guard as endpoints and fails closed without a
  security module. Static routes are not in the API descriptor.
