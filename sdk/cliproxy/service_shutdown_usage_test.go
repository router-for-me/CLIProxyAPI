package cliproxy

import (
	"context"
	"os"
	"os/exec"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

const shutdownUsageChildEnv = "CLIPROXY_SHUTDOWN_USAGE_DRAIN_CHILD"

// gateShutdownUsagePlugin holds every record until release is closed, so the queue
// cannot drain behind the test's back.
type gateShutdownUsagePlugin struct {
	release     chan struct{}
	started     chan struct{}
	startedOnce sync.Once
	delivered   atomic.Int64
}

func (p *gateShutdownUsagePlugin) HandleUsage(_ context.Context, _ usage.Record) {
	p.startedOnce.Do(func() { close(p.started) })
	<-p.release
	p.delivered.Add(1)
}

// Shutdown must not return while accepted usage is still undelivered: the process
// exits right afterwards and anything undelivered is lost. The default usage manager
// is a process-wide singleton that stops only once, so the assertion runs in a child
// process instead of depending on this package's test order.
func TestServiceShutdownDeliversQueuedUsageBeforeReturning(t *testing.T) {
	if os.Getenv(shutdownUsageChildEnv) != "1" {
		ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^"+t.Name()+"$", "-test.count=1", "-test.v")
		cmd.WaitDelay = time.Second
		cmd.Env = append(os.Environ(), shutdownUsageChildEnv+"=1")
		output, errRun := cmd.CombinedOutput()
		if ctx.Err() != nil {
			t.Fatalf("shutdown drain child timed out: %v\n%s", ctx.Err(), output)
		}
		if errRun != nil {
			t.Fatalf("shutdown drain child failed: %v\n%s", errRun, output)
		}
		return
	}

	plugin := &gateShutdownUsagePlugin{release: make(chan struct{}), started: make(chan struct{})}
	usage.RegisterNamedPlugin("shutdown-usage-drain", plugin)
	usage.StartDefault(context.Background())
	const queued = 4
	for i := 0; i < queued; i++ {
		usage.DefaultManager().Publish(context.Background(), usage.Record{Provider: "test", Model: "test"})
	}

	shutdownDone := make(chan error, 1)
	go func() { shutdownDone <- (&Service{}).Shutdown(context.Background()) }()

	// The dispatcher is blocked on the first record; the other three are queued.
	select {
	case <-plugin.started:
	case <-time.After(10 * time.Second):
		t.Fatal("dispatcher did not pick up the first usage record")
	}
	select {
	case errShutdown := <-shutdownDone:
		t.Fatalf("Shutdown() returned (%v) while %d accepted usage records were still undelivered", errShutdown, queued)
	case <-time.After(200 * time.Millisecond):
	}

	close(plugin.release)
	select {
	case errShutdown := <-shutdownDone:
		if errShutdown != nil {
			t.Fatalf("Shutdown() error = %v", errShutdown)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Shutdown() did not return after the usage queue was released")
	}
	if got := plugin.delivered.Load(); got != queued {
		t.Fatalf("delivered %d of %d queued usage records when Shutdown returned", got, queued)
	}
}
