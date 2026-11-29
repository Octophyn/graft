package httpclient

import (
	"sync"

	"github.com/Octophyn/graft"
)

// Factory creates named clients that share the application's configuration and
// report their metrics together. Create clients once (a field of the service
// that uses them) and reuse them: each owns a connection pool.
type Factory struct {
	cfg Config

	mu      sync.Mutex
	clients []*Client
}

// NewFactory builds the factory.
func NewFactory(cfg Config) *Factory { return &Factory{cfg: cfg} }

// Client creates a client named name (the name labels its metrics and spans'
// user agent) with the configured defaults and the given overrides.
func (f *Factory) Client(name string, opts ...Option) (*Client, error) {
	c, err := New(name, f.cfg, opts...)
	if err != nil {
		return nil, err
	}
	f.mu.Lock()
	f.clients = append(f.clients, c)
	f.mu.Unlock()
	return c, nil
}

// Metrics implements graft.MetricsSource for every client the factory made.
func (f *Factory) Metrics() []graft.MetricSample {
	f.mu.Lock()
	clients := append([]*Client(nil), f.clients...)
	f.mu.Unlock()
	var out []graft.MetricSample
	for _, c := range clients {
		out = append(out, c.samples()...)
	}
	return out
}

// Module provides Config (section "httpclient") and the *Factory.
//
//	func NewPayments(f *httpclient.Factory) (*Payments, error) {
//	    c, err := f.Client("payments", httpclient.BaseURL("https://payments.internal"))
//	    ...
//	}
func Module() graft.Module {
	return graft.NewModule("httpclient",
		graft.ProvideConfig[Config]("httpclient"),
		graft.Provide(NewFactory),
	)
}
