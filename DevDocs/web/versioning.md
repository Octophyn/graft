# API versioning and deprecation

Version an API by path, mark endpoints deprecated with a sunset date and a replacement, and see who still calls them.

Versioning is by path. `r.Version("v1")` is a group under `/v1` whose endpoints are published with `version: "v1"` in the API descriptor; unversioned routes are left alone and nothing is aliased to a version.

```go
v1 := r.Version("v1", web.GroupDeprecated(web.Deprecation{
    Since: "2026-11-01", Sunset: "2027-06-30", Replacement: "/v2/orders",
}))
web.Get(v1, "/orders", web.Handle(h.List))   // GET /v1/orders
web.Get(r.Version("v2"), "/orders", web.Handle(h.ListV2))
```

A deprecated endpoint answers with `Deprecation` (`@<unix>` from `Since`, else `true`), `Sunset` (an HTTP-date) and, when `Replacement` starts with `/`, `Link: <...>; rel="successor-version"`. Dates are `2006-01-02` or RFC 3339; anything else panics at registration. An endpoint's own `Deprecated` wins over the group's.

A sunset date is advisory by default: the endpoint keeps working. `r.EnforceSunset()` makes it answer `410 ENDPOINT_SUNSET` once the date has passed (the failure envelope's `data` carries `sunset` and `replacement`); note it reads the server clock.

To see who still calls a deprecated endpoint, query `http_server_deprecated_requests_total{route=...}` (actuator metrics); `/_graft/routes` lists `version`, `deprecated` and `sunset` per route, and `graft doctor` warns 30 days before a sunset and errors after it.
