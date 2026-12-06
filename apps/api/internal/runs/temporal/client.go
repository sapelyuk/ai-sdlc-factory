// Package temporal owns the lazily dialed Temporal client used by the runs
// handler. The API must start without a reachable Temporal server (liveness),
// but readiness fails while the server is unavailable (ADR-028 point 1).
package temporal

import (
	"context"
	"sync"

	temporalclient "go.temporal.io/sdk/client"

	runshandler "github.com/sapelyuk/ai-sdlc-factory/apps/api/internal/runs/handler"
)

// Client is the Temporal client surface the API uses. The real client.Client
// satisfies it.
type Client interface {
	runshandler.WorkflowClient
	CheckHealth(ctx context.Context, request *temporalclient.CheckHealthRequest) (*temporalclient.CheckHealthResponse, error)
	Close()
}

// DialFunc dials a Temporal client. It is a variable seam for tests.
type DialFunc func(options temporalclient.Options) (Client, error)

// ClientProvider dials Temporal once on first use and caches the client.
type ClientProvider struct {
	host string
	dial DialFunc

	mu     sync.Mutex
	client Client
}

// NewClientProvider creates a provider for the given Temporal host.
func NewClientProvider(host string) *ClientProvider {
	return NewClientProviderWithDial(host, func(options temporalclient.Options) (Client, error) {
		return temporalclient.Dial(options)
	})
}

// NewClientProviderWithDial creates a provider with a custom dial function.
func NewClientProviderWithDial(host string, dial DialFunc) *ClientProvider {
	return &ClientProvider{host: host, dial: dial}
}

// Get returns the cached client, dialing it on first use.
func (p *ClientProvider) Get() (runshandler.WorkflowClient, error) {
	client, err := p.get()
	if err != nil {
		return nil, err
	}
	return client, nil
}

func (p *ClientProvider) get() (Client, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.client != nil {
		return p.client, nil
	}
	client, err := p.dial(temporalclient.Options{HostPort: p.host})
	if err != nil {
		return nil, err
	}
	p.client = client
	return client, nil
}

// Ready reports whether the Temporal server answers a health check. It is used
// by the readiness probe, never by liveness.
func (p *ClientProvider) Ready(ctx context.Context) error {
	client, err := p.get()
	if err != nil {
		return err
	}
	_, err = client.CheckHealth(ctx, &temporalclient.CheckHealthRequest{})
	return err
}

// Close closes the cached client, if any.
func (p *ClientProvider) Close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.client != nil {
		p.client.Close()
		p.client = nil
	}
}
