package e2e

// Calling another service (graft/httpclient).
//
// The client retries idempotent calls with backoff (a 503 from the upstream is
// retried, a POST is not unless it carries an Idempotency-Key), opens a circuit
// breaker per endpoint after repeated failures so a dead dependency fails fast,
// bounds every try and the whole call with timeouts, and forwards the trace
// context and request id so the upstream's spans join this request's trace.
//
// UpstreamConfig.BaseURL defaults to this very service, so it works out
// of the box: GET /api/v1/samples/upstream/7 calls our own /params/7 endpoint
// over HTTP, which shows up as server -> client -> server in one trace.

import (
	"context"
	"errors"

	"github.com/Octophyn/graft"
	"github.com/Octophyn/graft/errs"
	"github.com/Octophyn/graft/httpclient"
	"github.com/Octophyn/graft/web"
)

type UpstreamConfig struct {
	BaseURL string `config:"base_url" default:"http://localhost:8099"`
}

// UpstreamClient wraps the dependency behind a small, typed interface.
type UpstreamClient struct{ c *httpclient.Client }

func NewUpstreamClient(f *httpclient.Factory, cfg UpstreamConfig) (*UpstreamClient, error) {
	c, err := f.Client("upstream", httpclient.BaseURL(cfg.BaseURL))
	if err != nil {
		return nil, err
	}
	return &UpstreamClient{c}, nil
}

func (u *UpstreamClient) Params(ctx context.Context, id int) (ParamsRes, error) {
	return httpclient.Get[ParamsRes](ctx, u.c, "/api/v1/samples/params/"+itoa(id), httpclient.WithQuery("kind", "b"), httpclient.EnvelopeData())
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}

type ProxyReq struct{ ID web.Path[int] }

func (r *ProxyReq) Fields() []web.Decl { return []web.Decl{web.PathParam(&r.ID).Min(1)} }

var errUpstreamFailed = errs.New("UPSTREAM_FAILED", "the upstream service returned an error", 502, 14)

func UpstreamSampleModule() graft.Module {
	return graft.NewModule("samples-upstream",
		graft.ProvideConfig[UpstreamConfig]("upstream"),
		graft.Provide(NewUpstreamClient),
		graft.Invoke(func(r *web.Router, up *UpstreamClient) {
			web.Get(r.Group("/api/v1/samples"), "/upstream/{id}", web.Endpoint[ProxyReq, ParamsRes]{
				Name: "samples.upstream", Summary: "Calls another service through the resilient HTTP client", Tags: []string{"samples"},
				Fails: []*errs.Error{errUpstreamFailed, httpclient.ErrCircuitOpen},
				Run: func(ctx context.Context, in ProxyReq) (ParamsRes, error) {
					res, err := up.Params(ctx, in.ID.Value)
					var se *httpclient.StatusError
					switch {
					case err == nil:
						return res, nil
					case errors.As(err, &se) && se.Status < 500:
						return ParamsRes{}, errs.New("UPSTREAM_REJECTED", "the upstream rejected the request", 502, 14).Wrap(err)
					case errors.Is(err, httpclient.ErrCircuitOpen):
						return ParamsRes{}, err // already a 503 failure
					}
					return ParamsRes{}, errUpstreamFailed.Wrap(err)
				},
			})
		}),
	)
}
