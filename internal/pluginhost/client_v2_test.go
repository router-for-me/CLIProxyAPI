package pluginhost

import (
	"context"
	"testing"

	wire "github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi/v2"
)

type testBinaryClient struct {
	fn func(*wire.Frame, func(*wire.Frame) error) error
}

func (c testBinaryClient) UsesV2() bool { return true }
func (c testBinaryClient) CallV2(_ context.Context, f *wire.Frame, fn func(*wire.Frame) error) error {
	return c.fn(f, fn)
}
func (c testBinaryClient) Call(context.Context, string, []byte) ([]byte, error) { panic("v1 replay") }
func (c testBinaryClient) Shutdown()                                            {}
func TestV2RegisterOutcome(t *testing.T) {
	c := testBinaryClient{func(f *wire.Frame, fn func(*wire.Frame) error) error {
		return fn(&wire.Frame{Key: f.Key, Kind: wire.Success, Meta: []byte{255}})
	}}
	_, ok, err := callBinary[rpcRegistration](context.Background(), c, "plugin.register", rpcLifecycleRequest{})
	if !ok || err == nil {
		t.Fatal(ok, err)
	}
}
func TestV2GuardCancelThenReuse(t *testing.T) {
	started, release, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	c := newGuardedPluginClient(testBinaryClient{func(f *wire.Frame, fn func(*wire.Frame) error) error { close(started); <-release; return nil }})
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		_, err := callPlugin[rpcEmptyResponse](ctx, c, "plugin.quiesce", rpcEmptyResponse{})
		done <- err
	}()
	<-started
	cancel()
	if <-done != context.Canceled {
		t.Fatal("uncanceled")
	}
	c.mu.Lock()
	calls := c.calls
	c.mu.Unlock()
	if calls != 1 {
		t.Fatal(calls)
	}
	close(release)
	c.Shutdown()
}

func TestV2NeverCallsJSON(t *testing.T) {
	for _, name := range []string{"request.patch_body_before", "request.patch_body_after"} {
		c := newGuardedPluginClient(testBinaryClient{func(f *wire.Frame, fn func(*wire.Frame) error) error {
			if f.Key.Name() != name || len(f.Segments) != 1 || string(f.Segments[0]) != "raw" {
				t.Error("invalid patch body")
			}
			return wire.ErrInvalid
		}})
		if _, err := callPluginRaw[rpcEmptyResponse](context.Background(), c, name, []byte("raw")); err != wire.ErrInvalid {
			t.Fatal(err)
		}
		c.Shutdown()
	}
}
