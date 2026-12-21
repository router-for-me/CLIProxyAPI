package pluginhost

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestHostDrainUsageContextWaitsForApplyConfigAsyncPostReplay(t *testing.T) {
	replacementRegisterStarted := make(chan struct{})
	releaseReplacementRegister := make(chan struct{})
	heldReplayStarted := make(chan struct{})
	releaseHeldReplay := make(chan struct{})
	postReplayStarted := make(chan struct{})
	releasePostReplay := make(chan struct{})
	var heldOnce sync.Once
	var postOnce sync.Once
	var releaseHeldOnce sync.Once
	var releasePostOnce sync.Once
	var releaseRegOnce sync.Once

	unblockAll := func() {
		releaseRegOnce.Do(func() { close(releaseReplacementRegister) })
		releaseHeldOnce.Do(func() { close(releaseHeldReplay) })
		releasePostOnce.Do(func() { close(releasePostReplay) })
	}

	var deliveryMu sync.Mutex
	var delivered []string

	oldClient := &lifecycleTestClient{call: func(_ context.Context, method string, _ []byte) ([]byte, error) {
		switch method {
		case pluginabi.MethodPluginRegister:
			return lifecycleRegistrationResult(validTestPlugin("alpha"))
		case pluginabi.MethodPluginQuiesce:
			return marshalRPCResult(rpcEmptyResponse{})
		default:
			return nil, fmt.Errorf("unexpected old plugin method %s", method)
		}
	}}
	replacementClient := &lifecycleTestClient{call: func(_ context.Context, method string, request []byte) ([]byte, error) {
		switch method {
		case pluginabi.MethodPluginRegister:
			close(replacementRegisterStarted)
			<-releaseReplacementRegister
			return lifecycleRegistrationResult(validTestPlugin("alpha"))
		case pluginabi.MethodUsageHandle:
			var rec pluginapi.UsageRecord
			if errUnmarshal := json.Unmarshal(request, &rec); errUnmarshal != nil {
				return nil, errUnmarshal
			}
			if rec.RequestID == "held-1" {
				heldOnce.Do(func() { close(heldReplayStarted) })
				<-releaseHeldReplay
			}
			if rec.RequestID == "post-during-replay" {
				postOnce.Do(func() { close(postReplayStarted) })
				<-releasePostReplay
			}
			deliveryMu.Lock()
			delivered = append(delivered, rec.RequestID)
			deliveryMu.Unlock()
			return marshalRPCResult(rpcEmptyResponse{})
		default:
			return nil, fmt.Errorf("unexpected replacement plugin method %s", method)
		}
	}}

	loader := &sequencePluginLoader{clients: []pluginClient{oldClient, replacementClient}}
	h := NewForTest(loader)
	t.Cleanup(func() {
		unblockAll()
		h.ShutdownAll()
	})

	pluginsDir, _ := makeVersionedPluginDir(t, "alpha", "1.0.0")
	h.ApplyConfig(context.Background(), versionedPluginHostConfig(t, pluginsDir, "1.0.0"))

	mgr := coreusage.NewManager(16)
	t.Cleanup(func() {
		unblockAll()
		mgr.Stop()
		select {
		case <-mgr.Done():
		case <-time.After(5 * time.Second):
			t.Errorf("timed out waiting for usage manager cleanup")
		}
	})
	h.RegisterUsagePluginsTo(mgr)
	heldDispatched := make(chan struct{})
	mgr.Register(coreUsagePluginFunc(func(_ context.Context, record coreusage.Record) {
		if record.RequestID == "held-1" {
			close(heldDispatched)
		}
	}))

	writeVersionedPluginFile(t, pluginsDir, "alpha", "2.0.0")
	applyDone := make(chan struct{})
	go func() {
		defer close(applyDone)
		h.ApplyConfig(context.Background(), versionedPluginHostConfig(t, pluginsDir, "2.0.0"))
	}()

	waitForHostTestSignal(t, replacementRegisterStarted, "replacement registration start")
	mgr.Publish(context.Background(), coreusage.Record{RequestID: "held-1", Provider: "openai", Model: "gpt-5.4"})
	waitForHostTestSignal(t, heldDispatched, "held-1 queued into pluginhost pending buffer")

	releaseRegOnce.Do(func() { close(releaseReplacementRegister) })
	waitForHostTestSignal(t, heldReplayStarted, "held usage replay start")

	mgr.Publish(context.Background(), coreusage.Record{RequestID: "post-during-replay", Provider: "openai", Model: "gpt-5.4"})
	mgr.Stop()
	waitForHostTestSignal(t, mgr.Done(), "outer usage manager drain completion")

	releaseHeldOnce.Do(func() { close(releaseHeldReplay) })
	waitForHostTestSignal(t, applyDone, "ApplyConfig completion")
	waitForHostTestSignal(t, postReplayStarted, "async post-replay usage start")

	// Start DrainUsageContext; it must block until post-during-replay completes.
	drainResult := make(chan bool, 1)
	go func() {
		drainResult <- h.DrainUsageContext(context.Background())
	}()

	if !h.HasPendingUsage() {
		t.Fatal("HasPendingUsage() = false while async post-replay is blocked, want true")
	}

	// Verify a tighter context returns false without hanging.
	shortCtx, shortCancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer shortCancel()
	if h.DrainUsageContext(shortCtx) {
		t.Fatal("DrainUsageContext(shortCtx) = true while async post-replay is blocked, want false")
	}

	releasePostOnce.Do(func() { close(releasePostReplay) })
	select {
	case drained := <-drainResult:
		if !drained {
			t.Fatal("DrainUsageContext(background) = false, want true")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("DrainUsageContext did not return after async post-replay completed")
	}

	if h.HasPendingUsage() {
		t.Fatal("HasPendingUsage() = true after DrainUsageContext succeeded, want false")
	}

	deliveryMu.Lock()
	gotDelivered := append([]string(nil), delivered...)
	deliveryMu.Unlock()
	if want := []string{"held-1", "post-during-replay"}; !slices.Equal(gotDelivered, want) {
		t.Fatalf("delivered = %v, want %v", gotDelivered, want)
	}
}
