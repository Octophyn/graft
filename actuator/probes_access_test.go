package actuator

import (
	"net/http"
	"testing"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/errs"
	"github.com/Octophyn/graft/web"
)

// denyUnlessPublic is what a security module with default_access:
// authenticated does for an anonymous caller.
type denyUnlessPublic struct{}

func (denyUnlessPublic) Authorize(r *http.Request, a web.Access) (*http.Request, error) {
	if a.Public {
		return r, nil
	}
	return nil, errs.Unauthorized("UNAUTHENTICATED", "login required")
}

// The probes and /metrics answer callers without credentials (load
// balancers, Kubernetes, Prometheus) even when every other endpoint needs a
// login.
func TestProbesAreOpenUnderDenyByDefault(t *testing.T) {
	app := newApp(t, map[string]any{"server": map[string]any{"port": 0}}, "prod",
		graft.NewModule("guard", graft.Invoke(func(r *web.Router) { r.SetGuard(denyUnlessPublic{}) })))
	start(t, app)
	base := serverURL(t, app)
	for _, p := range []string{"/healthz", "/readyz", "/startupz", "/metrics"} {
		if code, body, _ := get(t, base, p); code != 200 {
			t.Errorf("%s answered %d to an anonymous caller: %s", p, code, body)
		}
	}
}
