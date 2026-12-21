package cliproxy

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"runtime"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/api"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/pluginhost"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

type shutdownBarrierUsagePlugin struct {
	host        *pluginhost.Host
	pluginID    string
	blockID     string
	entered     chan struct{}
	enterOnce   sync.Once
	release     chan struct{}
	releaseOnce sync.Once

	mu         sync.Mutex
	delivered  []string
	loadedSeen map[string]bool
}

func newShutdownBarrierUsagePlugin(host *pluginhost.Host, pluginID, blockID string) *shutdownBarrierUsagePlugin {
	return &shutdownBarrierUsagePlugin{
		host:       host,
		pluginID:   pluginID,
		blockID:    blockID,
		entered:    make(chan struct{}),
		release:    make(chan struct{}),
		loadedSeen: make(map[string]bool),
	}
}

func (p *shutdownBarrierUsagePlugin) releaseBarrier() {
	p.releaseOnce.Do(func() { close(p.release) })
}

func (p *shutdownBarrierUsagePlugin) HandleUsage(_ context.Context, record pluginapi.UsageRecord) {
	if p.blockID != "" && record.RequestID == p.blockID {
		p.enterOnce.Do(func() { close(p.entered) })
		<-p.release
	}
	loaded := p.host != nil && p.host.PluginLoaded(p.pluginID)
	p.mu.Lock()
	p.delivered = append(p.delivered, record.RequestID)
	p.loadedSeen[record.RequestID] = loaded
	p.mu.Unlock()
}

func (p *shutdownBarrierUsagePlugin) snapshot() ([]string, map[string]bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := append([]string(nil), p.delivered...)
	loaded := make(map[string]bool, len(p.loadedSeen))
	for k, v := range p.loadedSeen {
		loaded[k] = v
	}
	return out, loaded
}

func cleanupUsageManager(t *testing.T, mgr *usage.Manager, release func()) {
	t.Helper()
	t.Cleanup(func() {
		if release != nil {
			release()
		}
		if mgr != nil {
			mgr.Stop()
			select {
			case <-mgr.Done():
			case <-time.After(5 * time.Second):
				t.Errorf("timed out waiting for usage manager to finish draining during cleanup")
			}
		}
	})
}

func TestServiceShutdownDrainsUsageBeforeUnloadingPlugins(t *testing.T) {
	const pluginID = "issue9204-usage-consumer"

	mgr := usage.NewManager(16)
	host := pluginhost.New()
	plugin := newShutdownBarrierUsagePlugin(host, pluginID, "req-1")
	cleanupUsageManager(t, mgr, plugin.releaseBarrier)

	host.RegisterPluginForTest(pluginID, pluginapi.Plugin{
		Capabilities: pluginapi.Capabilities{
			UsagePlugin: plugin,
		},
	})
	host.RegisterUsagePluginsTo(mgr)

	if !host.PluginLoaded(pluginID) {
		t.Fatalf("expected plugin %q to be loaded before shutdown", pluginID)
	}

	// Publish req-1 (blocks at deterministic barrier) and req-2 (queued behind req-1).
	mgr.Publish(context.Background(), usage.Record{
		RequestID: "req-1",
		Provider:  "openai",
		Model:     "gpt-5.4",
	})
	select {
	case <-plugin.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for req-1 to enter usage plugin")
	}

	mgr.Publish(context.Background(), usage.Record{
		RequestID: "req-2",
		Provider:  "openai",
		Model:     "gpt-5.4",
	})

	drainWaiting := make(chan struct{})
	svc := &Service{
		cfg:                &config.Config{},
		pluginHost:         host,
		usageManager:       mgr,
		usageDrainWaitHook: func() { close(drainWaiting) },
	}

	shutdownDone := make(chan error, 1)
	go func() {
		shutdownDone <- svc.Shutdown(context.Background())
	}()

	// Wait deterministically until Shutdown has stopped the queue and entered the drain wait.
	select {
	case <-drainWaiting:
	case <-time.After(5 * time.Second):
		t.Fatal("Shutdown never entered usage drain phase")
	}

	// Records published after Shutdown stopped the queue must be dropped.
	mgr.Publish(context.Background(), usage.Record{
		RequestID: "req-after-stop",
		Provider:  "openai",
		Model:     "gpt-5.4",
	})

	select {
	case errEarly := <-shutdownDone:
		t.Fatalf("Shutdown returned early (err=%v) while usage records were still draining", errEarly)
	default:
	}

	if !host.PluginLoaded(pluginID) {
		t.Fatalf("plugin %q was unloaded while usage queue was still draining", pluginID)
	}

	plugin.releaseBarrier()

	select {
	case errShutdown := <-shutdownDone:
		if errShutdown != nil {
			t.Fatalf("Shutdown returned error: %v", errShutdown)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Shutdown did not return after usage drain completed")
	}

	delivered, loadedSeen := plugin.snapshot()
	if want := []string{"req-1", "req-2"}; !slices.Equal(delivered, want) {
		t.Fatalf("delivered records = %v, want %v", delivered, want)
	}
	for _, id := range []string{"req-1", "req-2"} {
		if !loadedSeen[id] {
			t.Fatalf("plugin %q was not loaded when handling %q", pluginID, id)
		}
	}
	if host.PluginLoaded(pluginID) {
		t.Fatalf("plugin %q remained loaded after Shutdown completed", pluginID)
	}
}

func TestServiceShutdownDrainsUsagePublishedDuringHTTPServerDrain(t *testing.T) {
	gin.SetMode(gin.TestMode)

	ln, errListen := net.Listen("tcp", "127.0.0.1:0")
	if errListen != nil {
		t.Fatalf("failed to allocate loopback port: %v", errListen)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	if errCloseLn := ln.Close(); errCloseLn != nil {
		t.Fatalf("failed to close probe listener: %v", errCloseLn)
	}

	const pluginID = "issue9204-http-drain-consumer"
	mgr := usage.NewManager(16)
	host := pluginhost.New()
	plugin := newShutdownBarrierUsagePlugin(host, pluginID, "req-http-drain")
	cleanupUsageManager(t, mgr, plugin.releaseBarrier)

	host.RegisterPluginForTest(pluginID, pluginapi.Plugin{
		Capabilities: pluginapi.Capabilities{
			UsagePlugin: plugin,
		},
	})
	host.RegisterUsagePluginsTo(mgr)

	reqStarted := make(chan struct{})
	releaseReq := make(chan struct{})
	var releaseReqOnce sync.Once
	releaseHTTP := func() { releaseReqOnce.Do(func() { close(releaseReq) }) }
	t.Cleanup(releaseHTTP)

	cfg := &config.Config{
		Host:                   "127.0.0.1",
		Port:                   port,
		ShutdownTimeoutSeconds: 5,
	}
	server := api.NewServer(cfg, nil, nil, "", api.WithEngineConfigurator(func(engine *gin.Engine) {
		engine.GET("/issue9204-drain", func(c *gin.Context) {
			close(reqStarted)
			select {
			case <-releaseReq:
			case <-c.Request.Context().Done():
			}
			mgr.Publish(c.Request.Context(), usage.Record{
				RequestID: "req-http-drain",
				Provider:  "openai",
				Model:     "gpt-5.4",
			})
			c.String(http.StatusOK, "ok")
		})
	}))

	go func() {
		_ = server.Start()
	}()
	t.Cleanup(func() {
		if errStop := server.Stop(context.Background()); errStop != nil {
			t.Logf("cleanup server stop error: %v", errStop)
		}
	})

	// Wait until the server is accepting TCP connections.
	readyDeadline := time.Now().Add(5 * time.Second)
	for {
		conn, errDial := net.DialTimeout("tcp", addr, 100*time.Millisecond)
		if errDial == nil {
			if errCloseConn := conn.Close(); errCloseConn != nil {
				t.Logf("probe conn close error: %v", errCloseConn)
			}
			break
		}
		if time.Now().After(readyDeadline) {
			t.Fatalf("server failed to start listening on %s: %v", addr, errDial)
		}
		runtime.Gosched()
	}

	httpClient := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	reqDone := make(chan error, 1)
	go func() {
		resp, errGet := httpClient.Get("http://" + addr + "/issue9204-drain")
		if errGet != nil {
			reqDone <- errGet
			return
		}
		defer func() {
			if errCloseBody := resp.Body.Close(); errCloseBody != nil {
				t.Logf("response body close error: %v", errCloseBody)
			}
		}()
		body, errRead := io.ReadAll(resp.Body)
		if errRead != nil {
			reqDone <- errRead
			return
		}
		if resp.StatusCode != http.StatusOK || string(body) != "ok" {
			reqDone <- fmt.Errorf("unexpected response: status=%d body=%q", resp.StatusCode, string(body))
			return
		}
		reqDone <- nil
	}()

	select {
	case <-reqStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("in-flight HTTP request never reached handler")
	}

	svc := &Service{
		cfg:          cfg,
		server:       server,
		pluginHost:   host,
		usageManager: mgr,
	}

	shutdownDone := make(chan error, 1)
	go func() {
		shutdownDone <- svc.Shutdown(context.Background())
	}()

	// Wait deterministically until server.Stop has closed the listening socket and entered HTTP drain.
	closeDeadline := time.Now().Add(5 * time.Second)
	for {
		conn, errDial := net.DialTimeout("tcp", addr, 50*time.Millisecond)
		if errDial != nil {
			break
		}
		if errCloseConn := conn.Close(); errCloseConn != nil {
			t.Logf("drain probe conn close error: %v", errCloseConn)
		}
		if time.Now().After(closeDeadline) {
			t.Fatal("timed out waiting for server listener to close during Shutdown")
		}
		runtime.Gosched()
	}

	// Complete the in-flight HTTP request so it publishes usage during HTTP drain.
	releaseHTTP()

	select {
	case errReq := <-reqDone:
		if errReq != nil {
			t.Fatalf("in-flight HTTP request failed during shutdown drain: %v", errReq)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for drained HTTP request to finish")
	}

	// Verify the published usage record reaches the plugin while it is still loaded.
	select {
	case <-plugin.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("usage record published during HTTP drain never reached usage plugin")
	}

	if !host.PluginLoaded(pluginID) {
		t.Fatalf("plugin %q was unloaded before HTTP-drained usage record finished processing", pluginID)
	}

	plugin.releaseBarrier()

	select {
	case errShutdown := <-shutdownDone:
		if errShutdown != nil {
			t.Fatalf("Shutdown returned error: %v", errShutdown)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Shutdown did not complete after usage drain")
	}

	delivered, loadedSeen := plugin.snapshot()
	if want := []string{"req-http-drain"}; !slices.Equal(delivered, want) {
		t.Fatalf("delivered records = %v, want %v", delivered, want)
	}
	if !loadedSeen["req-http-drain"] {
		t.Fatalf("plugin %q was not loaded while handling req-http-drain", pluginID)
	}
	if host.PluginLoaded(pluginID) {
		t.Fatalf("plugin %q remained loaded after Shutdown completed", pluginID)
	}
}

func TestServiceShutdownDrainsAsyncPluginUsageReplayBeforeUnload(t *testing.T) {
	const pluginID = "issue9204-async-replay-consumer"

	mgr := usage.NewManager(16)
	host := pluginhost.New()

	heldEntered := make(chan struct{})
	releaseHeld := make(chan struct{})
	var heldEnterOnce sync.Once
	var releaseHeldOnce sync.Once
	unblockHeld := func() { releaseHeldOnce.Do(func() { close(releaseHeld) }) }

	postEntered := make(chan struct{})
	releasePost := make(chan struct{})
	var postEnterOnce sync.Once
	var releasePostOnce sync.Once
	unblockPost := func() { releasePostOnce.Do(func() { close(releasePost) }) }

	cleanupUsageManager(t, mgr, func() {
		unblockHeld()
		unblockPost()
	})

	var mu sync.Mutex
	var delivered []string
	loadedSeen := make(map[string]bool)

	plugin := pluginUsageFunc(func(_ context.Context, record pluginapi.UsageRecord) {
		switch record.RequestID {
		case "held-1":
			heldEnterOnce.Do(func() { close(heldEntered) })
			<-releaseHeld
		case "post-during-replay":
			postEnterOnce.Do(func() { close(postEntered) })
			<-releasePost
		}
		loaded := host.PluginLoaded(pluginID)
		mu.Lock()
		delivered = append(delivered, record.RequestID)
		loadedSeen[record.RequestID] = loaded
		mu.Unlock()
	})

	host.RegisterPluginForTest(pluginID, pluginapi.Plugin{
		Capabilities: pluginapi.Capabilities{
			UsagePlugin: plugin,
		},
	})
	host.RegisterUsagePluginsTo(mgr)

	// Register a sequential observer after the pluginhost usage adapter so each channel
	// closes strictly after the adapter has handed that record to pluginhost.
	heldDispatched := make(chan struct{})
	queuedDispatched := make(chan struct{})
	mgr.Register(usagePluginFunc(func(_ context.Context, record usage.Record) {
		switch record.RequestID {
		case "held-1":
			close(heldDispatched)
		case "queued-during-async-replay":
			close(queuedDispatched)
		}
	}))

	// Enter replacement quiescing mode and queue held-1.
	if !host.BeginUsageReplacementForTest(context.Background(), pluginID) {
		t.Fatal("BeginUsageReplacementForTest returned false, want true")
	}
	mgr.Publish(context.Background(), usage.Record{RequestID: "held-1", Provider: "openai", Model: "gpt-5.4"})
	select {
	case <-heldDispatched:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for held-1 to enter pluginhost pending queue")
	}

	replaySyncDone := make(chan struct{})
	go func() {
		defer close(replaySyncDone)
		host.FinishUsageReplacementForTest(pluginID)
	}()

	select {
	case <-heldEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for held-1 to start replaying")
	}

	// Enqueue records while synchronous replay is active so FinishUsageReplacement
	// hands off remaining records to drainPostReplayUsage asynchronously.
	mgr.Publish(context.Background(), usage.Record{RequestID: "post-during-replay", Provider: "openai", Model: "gpt-5.4"})
	mgr.Publish(context.Background(), usage.Record{RequestID: "queued-during-async-replay", Provider: "openai", Model: "gpt-5.4"})
	select {
	case <-queuedDispatched:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for queued-during-async-replay to enter pluginhost pending queue")
	}

	unblockHeld()
	select {
	case <-replaySyncDone:
	case <-time.After(5 * time.Second):
		t.Fatal("FinishUsageReplacementForTest did not hand off to async replay")
	}

	select {
	case <-postEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for async drainPostReplayUsage to enter post-during-replay")
	}

	drainWaiting := make(chan struct{})
	svc := &Service{
		cfg:                &config.Config{},
		pluginHost:         host,
		usageManager:       mgr,
		usageDrainWaitHook: func() { close(drainWaiting) },
	}

	shutdownDone := make(chan error, 1)
	go func() {
		shutdownDone <- svc.Shutdown(context.Background())
	}()

	select {
	case <-drainWaiting:
	case <-time.After(5 * time.Second):
		t.Fatal("Shutdown never entered usage drain phase")
	}

	// Outer usage.Manager.Done() closes immediately because all records were already handed off
	// to pluginhost's async replay queue, yet Shutdown MUST still wait for DrainUsageContext.
	select {
	case <-mgr.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("outer usage manager Done did not close")
	}

	if !host.HasPendingUsage() {
		t.Fatal("expected plugin host to still report pending async replay usage")
	}
	if !host.PluginLoaded(pluginID) {
		t.Fatalf("plugin %q was unloaded before async plugin usage replay finished", pluginID)
	}
	select {
	case errEarly := <-shutdownDone:
		t.Fatalf("Shutdown returned early (err=%v) while plugin async usage replay was still pending", errEarly)
	default:
	}

	unblockPost()

	select {
	case errShutdown := <-shutdownDone:
		if errShutdown != nil {
			t.Fatalf("Shutdown returned error: %v", errShutdown)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Shutdown did not return after async plugin usage replay completed")
	}

	mu.Lock()
	gotDelivered := append([]string(nil), delivered...)
	gotLoaded := make(map[string]bool, len(loadedSeen))
	for k, v := range loadedSeen {
		gotLoaded[k] = v
	}
	mu.Unlock()

	want := []string{"held-1", "post-during-replay", "queued-during-async-replay"}
	if !slices.Equal(gotDelivered, want) {
		t.Fatalf("delivered records = %v, want %v", gotDelivered, want)
	}
	for _, id := range want {
		if !gotLoaded[id] {
			t.Fatalf("plugin %q was not loaded when handling %q", pluginID, id)
		}
	}
	if host.PluginLoaded(pluginID) {
		t.Fatalf("plugin %q remained loaded after Shutdown completed", pluginID)
	}
}

type pluginUsageFunc func(context.Context, pluginapi.UsageRecord)

func (f pluginUsageFunc) HandleUsage(ctx context.Context, record pluginapi.UsageRecord) {
	f(ctx, record)
}

type usagePluginFunc func(context.Context, usage.Record)

func (f usagePluginFunc) HandleUsage(ctx context.Context, record usage.Record) {
	f(ctx, record)
}

func TestServiceShutdownUsageDrainTimeoutDetachesBlockedGuardedPluginClient(t *testing.T) {
	const pluginID = "issue9204-guarded-slow-rpc"

	mgr := usage.NewManager(16)
	host := pluginhost.New()

	rpcEntered := make(chan struct{})
	releaseRPC := make(chan struct{})
	clientShutdownDone := make(chan struct{})
	var enterOnce sync.Once
	var releaseOnce sync.Once
	var shutdownOnce sync.Once
	unblockRPC := func() { releaseOnce.Do(func() { close(releaseRPC) }) }
	cleanupUsageManager(t, mgr, unblockRPC)

	host.RegisterGuardedUsagePluginForTest(
		pluginID,
		func(_ context.Context, record pluginapi.UsageRecord) error {
			if record.RequestID == "req-guarded-blocked" {
				enterOnce.Do(func() { close(rpcEntered) })
				<-releaseRPC
			}
			return nil
		},
		func() {
			shutdownOnce.Do(func() { close(clientShutdownDone) })
		},
	)
	host.RegisterUsagePluginsTo(mgr)

	mgr.Publish(context.Background(), usage.Record{
		RequestID: "req-guarded-blocked",
		Provider:  "openai",
		Model:     "gpt-5.4",
	})
	select {
	case <-rpcEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for guarded RPC usage call to start")
	}

	svc := &Service{
		cfg:               &config.Config{},
		pluginHost:        host,
		usageManager:      mgr,
		usageDrainTimeout: 30 * time.Millisecond,
	}

	// Caller passes unbounded context.Background(); Shutdown must NOT re-wait indefinitely
	// inside guardedPluginClient.ShutdownContext after usageDrainTimeout expires.
	shutdownDone := make(chan error, 1)
	go func() {
		shutdownDone <- svc.Shutdown(context.Background())
	}()

	select {
	case errShutdown := <-shutdownDone:
		if errShutdown != nil {
			t.Fatalf("Shutdown returned error: %v", errShutdown)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Shutdown hung on blocked guardedPluginClient after usageDrainTimeout expired")
	}

	if host.PluginLoaded(pluginID) {
		t.Fatalf("plugin %q remained loaded after Shutdown detached blocked guarded client", pluginID)
	}

	// Releasing the stuck RPC must allow the detached guarded client's async Shutdown to complete.
	unblockRPC()
	select {
	case <-clientShutdownDone:
	case <-time.After(5 * time.Second):
		t.Fatal("detached guardedPluginClient did not finish async Shutdown after stuck RPC returned")
	}
}

func TestServiceShutdownUsageDrainRespectsDrainTimeout(t *testing.T) {
	const pluginID = "issue9204-slow-consumer"

	mgr := usage.NewManager(16)
	host := pluginhost.New()
	plugin := newShutdownBarrierUsagePlugin(host, pluginID, "req-blocked")
	cleanupUsageManager(t, mgr, plugin.releaseBarrier)

	host.RegisterPluginForTest(pluginID, pluginapi.Plugin{
		Capabilities: pluginapi.Capabilities{
			UsagePlugin: plugin,
		},
	})
	host.RegisterUsagePluginsTo(mgr)

	mgr.Publish(context.Background(), usage.Record{
		RequestID: "req-blocked",
		Provider:  "openai",
		Model:     "gpt-5.4",
	})
	select {
	case <-plugin.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for blocked usage record to enter plugin")
	}

	svc := &Service{
		cfg:               &config.Config{},
		pluginHost:        host,
		usageManager:      mgr,
		usageDrainTimeout: 30 * time.Millisecond,
	}

	shutdownDone := make(chan error, 1)
	go func() {
		shutdownDone <- svc.Shutdown(context.Background())
	}()

	select {
	case errShutdown := <-shutdownDone:
		if errShutdown != nil {
			t.Fatalf("Shutdown returned error: %v", errShutdown)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Shutdown hung instead of honoring usageDrainTimeout")
	}

	if host.PluginLoaded(pluginID) {
		t.Fatalf("plugin %q was not unloaded after usageDrainTimeout expired", pluginID)
	}
}

func TestServiceShutdownUsageDrainRespectsTighterCallerContext(t *testing.T) {
	const pluginID = "issue9204-caller-ctx-consumer"

	mgr := usage.NewManager(16)
	host := pluginhost.New()
	plugin := newShutdownBarrierUsagePlugin(host, pluginID, "req-blocked")
	cleanupUsageManager(t, mgr, plugin.releaseBarrier)

	host.RegisterPluginForTest(pluginID, pluginapi.Plugin{
		Capabilities: pluginapi.Capabilities{
			UsagePlugin: plugin,
		},
	})
	host.RegisterUsagePluginsTo(mgr)

	mgr.Publish(context.Background(), usage.Record{
		RequestID: "req-blocked",
		Provider:  "openai",
		Model:     "gpt-5.4",
	})
	select {
	case <-plugin.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for blocked usage record to enter plugin")
	}

	svc := &Service{
		cfg:               &config.Config{},
		pluginHost:        host,
		usageManager:      mgr,
		usageDrainTimeout: 10 * time.Second,
	}

	callerCtx, callerCancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer callerCancel()

	shutdownDone := make(chan error, 1)
	go func() {
		shutdownDone <- svc.Shutdown(callerCtx)
	}()

	select {
	case errShutdown := <-shutdownDone:
		if errShutdown != nil {
			t.Fatalf("Shutdown returned error: %v", errShutdown)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Shutdown ignored tighter caller context deadline during usage drain")
	}

	if host.PluginLoaded(pluginID) {
		t.Fatalf("plugin %q was not unloaded after caller context expired", pluginID)
	}
}

func TestServiceShutdownUsageDrainReturnsImmediatelyWhenIdleWithCanceledContext(t *testing.T) {
	const pluginID = "issue9204-idle-consumer"

	mgr := usage.NewManager(16)
	host := pluginhost.New()
	plugin := newShutdownBarrierUsagePlugin(host, pluginID, "")
	cleanupUsageManager(t, mgr, nil)

	host.RegisterPluginForTest(pluginID, pluginapi.Plugin{
		Capabilities: pluginapi.Capabilities{
			UsagePlugin: plugin,
		},
	})
	host.RegisterUsagePluginsTo(mgr)

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	svc := &Service{
		cfg:               &config.Config{},
		pluginHost:        host,
		usageManager:      mgr,
		usageDrainTimeout: 10 * time.Second,
	}

	if errShutdown := svc.Shutdown(canceledCtx); errShutdown != nil {
		t.Fatalf("Shutdown returned error: %v", errShutdown)
	}

	select {
	case <-mgr.Done():
	case <-time.After(time.Second):
		t.Fatal("usage manager Done channel did not close on Shutdown")
	}

	if host.PluginLoaded(pluginID) {
		t.Fatalf("plugin %q remained loaded after Shutdown", pluginID)
	}
}
