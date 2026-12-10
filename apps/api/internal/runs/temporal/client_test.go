package temporal

import (
	"context"
	"errors"
	"testing"

	temporalclient "go.temporal.io/sdk/client"
)

type fakeClient struct {
	healthErr    error
	closed       bool
	executeCalls int
	signalCalls  int
	cancelCalls  int
}

func (f *fakeClient) ExecuteWorkflow(context.Context, temporalclient.StartWorkflowOptions, interface{}, ...interface{}) (temporalclient.WorkflowRun, error) {
	f.executeCalls++
	return nil, nil
}

func (f *fakeClient) SignalWorkflow(context.Context, string, string, string, interface{}) error {
	f.signalCalls++
	return nil
}

func (f *fakeClient) CancelWorkflow(context.Context, string, string) error {
	f.cancelCalls++
	return nil
}

func (f *fakeClient) CheckHealth(context.Context, *temporalclient.CheckHealthRequest) (*temporalclient.CheckHealthResponse, error) {
	if f.healthErr != nil {
		return nil, f.healthErr
	}
	return &temporalclient.CheckHealthResponse{}, nil
}

func (f *fakeClient) Close() { f.closed = true }

func TestClientProvider_DialsOnceAndCaches(t *testing.T) {
	fake := &fakeClient{}
	dials := 0
	provider := NewClientProviderWithDial("temporal:7233", func(temporalclient.Options) (Client, error) {
		dials++
		return fake, nil
	})

	first, err := provider.Get()
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	second, err := provider.Get()
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if first != second {
		t.Error("Get must return the cached client")
	}
	if dials != 1 {
		t.Errorf("dial calls = %d, want 1", dials)
	}
}

func TestClientProvider_DialError(t *testing.T) {
	provider := NewClientProviderWithDial("temporal:7233", func(temporalclient.Options) (Client, error) {
		return nil, errors.New("connection refused")
	})
	if _, err := provider.Get(); err == nil {
		t.Fatal("Get() error = nil, want dial error")
	}
}

func TestClientProvider_Ready(t *testing.T) {
	provider := NewClientProviderWithDial("temporal:7233", func(temporalclient.Options) (Client, error) {
		return &fakeClient{}, nil
	})
	if err := provider.Ready(context.Background()); err != nil {
		t.Errorf("Ready() error = %v, want nil", err)
	}
}

func TestClientProvider_ReadyFailsWhenServerIsDown(t *testing.T) {
	provider := NewClientProviderWithDial("temporal:7233", func(temporalclient.Options) (Client, error) {
		return &fakeClient{healthErr: errors.New("unavailable")}, nil
	})
	if err := provider.Ready(context.Background()); err == nil {
		t.Fatal("Ready() error = nil, want the health check error")
	}
}

func TestClientProvider_Close(t *testing.T) {
	fake := &fakeClient{}
	provider := NewClientProviderWithDial("temporal:7233", func(temporalclient.Options) (Client, error) {
		return fake, nil
	})
	if _, err := provider.Get(); err != nil {
		t.Fatalf("Get: %v", err)
	}
	provider.Close()
	if !fake.closed {
		t.Error("Close must close the cached client")
	}
	// Closing twice is a no-op.
	provider.Close()
}

func TestNewClientProvider_UsesRealDial(t *testing.T) {
	// The constructor wires the real dial function; Get on an unreachable host
	// must still return a client because Dial is lazy, or an error if it is
	// not. Either outcome is acceptable: this only covers the constructor.
	provider := NewClientProvider("127.0.0.1:1")
	if provider == nil {
		t.Fatal("NewClientProvider returned nil")
	}
	provider.Close()
}
