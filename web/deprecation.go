package web

import (
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/Octophyn/graft/errs"
)

// EnforceSunset makes endpoints answer 410 Gone (ENDPOINT_SUNSET) once their
// Deprecation.Sunset date has passed. By default a sunset date is only
// advertised in the Sunset header and the endpoint keeps working, so a removal
// is always a deliberate release rather than the clock. Call it before serving.
func (r *Router) EnforceSunset() { r.core.enforceSunset.Store(true) }

// errSunset is the response for an endpoint past its sunset date.
func errSunset(d *Deprecation) *errs.Error {
	e := errs.New("ENDPOINT_SUNSET", "this endpoint has been removed", http.StatusGone, 9)
	e = e.With("sunset", d.Sunset)
	if d.Replacement != "" {
		e = e.With("replacement", d.Replacement)
	}
	return e
}

// deprecationHeaders is a Deprecation compiled at registration: dates parsed,
// header values precomputed, so a request only copies strings.
type deprecationHeaders struct {
	d          *Deprecation
	deprecated string // Deprecation header value
	sunset     string // Sunset header value, "" when none
	link       string // Link header value, "" when none
	sunsetAt   time.Time
}

func newDeprecationHeaders(d *Deprecation, fail func(error)) *deprecationHeaders {
	if d == nil {
		return nil
	}
	h := &deprecationHeaders{d: d, deprecated: "true"}
	if d.Since != "" {
		t, err := parseDeprecationDate(d.Since)
		if err != nil {
			fail(fmt.Errorf("Deprecation.Since %q: %w", d.Since, err))
		}
		h.deprecated = "@" + fmt.Sprint(t.Unix()) // RFC 9745 date
	}
	if d.Sunset != "" {
		t, err := parseDeprecationDate(d.Sunset)
		if err != nil {
			fail(fmt.Errorf("Deprecation.Sunset %q: %w", d.Sunset, err))
		}
		h.sunsetAt = t
		h.sunset = t.UTC().Format(http.TimeFormat)
	}
	if strings.HasPrefix(d.Replacement, "/") {
		h.link = "<" + d.Replacement + `>; rel="successor-version"`
	}
	return h
}

func (h *deprecationHeaders) apply(c *routerCore, w http.ResponseWriter) error {
	hd := w.Header()
	hd.Set("Deprecation", h.deprecated)
	if h.sunset != "" {
		hd.Set("Sunset", h.sunset)
	}
	if h.link != "" {
		hd.Add("Link", h.link)
	}
	if h.sunset != "" && c.enforceSunset.Load() {
		now := time.Now
		if c.now != nil {
			now = c.now
		}
		if !now().Before(h.sunsetAt) {
			return errSunset(h.d)
		}
	}
	return nil
}

func parseDeprecationDate(s string) (time.Time, error) {
	for _, layout := range []string{"2006-01-02", time.RFC3339, http.TimeFormat} {
		if t, err := time.Parse(layout, s); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf(`not a date: use "2006-01-02" or RFC 3339`)
}
