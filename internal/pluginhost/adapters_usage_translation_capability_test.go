package pluginhost

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func newAllTranslationCapabilitiesPlugin(name string) pluginapi.Plugin {
	return pluginapi.Plugin{
		Metadata: pluginapi.Metadata{Name: name},
		Capabilities: pluginapi.Capabilities{
			RequestNormalizer: requestNormalizerFunc(func(_ context.Context, req pluginapi.RequestTransformRequest) (pluginapi.PayloadResponse, error) {
				return pluginapi.PayloadResponse{Body: req.Body}, nil
			}),
			RequestTranslator: requestTranslatorFunc(func(_ context.Context, req pluginapi.RequestTransformRequest) (pluginapi.PayloadResponse, error) {
				return pluginapi.PayloadResponse{Body: req.Body}, nil
			}),
			ResponseBeforeTranslator: responseNormalizerFunc(func(_ context.Context, req pluginapi.ResponseTransformRequest) (pluginapi.PayloadResponse, error) {
				return pluginapi.PayloadResponse{Body: req.Body}, nil
			}),
			ResponseTranslator: responseTranslatorFunc(func(_ context.Context, req pluginapi.ResponseTransformRequest) (pluginapi.PayloadResponse, error) {
				return pluginapi.PayloadResponse{Body: req.Body}, nil
			}),
			ResponseAfterTranslator: responseNormalizerFunc(func(_ context.Context, req pluginapi.ResponseTransformRequest) (pluginapi.PayloadResponse, error) {
				return pluginapi.PayloadResponse{Body: req.Body}, nil
			}),
		},
	}
}

func TestHasActiveCapabilityAcrossHotReload(t *testing.T) {
	capabilityChecks := []struct {
		name  string
		match func(pluginapi.Capabilities) bool
	}{
		{name: "request_normalizer", match: func(c pluginapi.Capabilities) bool { return c.RequestNormalizer != nil }},
		{name: "request_translator", match: func(c pluginapi.Capabilities) bool { return c.RequestTranslator != nil }},
		{name: "response_before_normalizer", match: func(c pluginapi.Capabilities) bool { return c.ResponseBeforeTranslator != nil }},
		{name: "response_translator", match: func(c pluginapi.Capabilities) bool { return c.ResponseTranslator != nil }},
		{name: "response_after_normalizer", match: func(c pluginapi.Capabilities) bool { return c.ResponseAfterTranslator != nil }},
	}

	t.Run("stale_precheck_snapshot_sees_hot_reloaded_replacement", func(t *testing.T) {
		host := New()
		v1 := capabilityRecord{
			id:       "translator-plugin",
			path:     "plugins/translator-v1.so",
			version:  "1.0.0",
			priority: 1,
			plugin:   newAllTranslationCapabilitiesPlugin("v1"),
		}
		host.updateActivePluginRecord(v1)
		staleSnap := host.Snapshot()

		v2 := capabilityRecord{
			id:       "translator-plugin",
			path:     "plugins/translator-v2.so",
			version:  "2.0.0",
			priority: 1,
			plugin:   newAllTranslationCapabilitiesPlugin("v2"),
		}
		host.updateActivePluginRecord(v2)

		if host.recordCurrent(v1) {
			t.Fatal("expected v1 record to be stale after v2 hot reload")
		}
		if !host.recordCurrent(v2) {
			t.Fatal("expected v2 record to be current after hot reload")
		}

		for _, check := range capabilityChecks {
			if !host.hasActiveCapabilityWithPrecheckSnapshot(staleSnap, check.match) {
				t.Fatalf("hasActiveCapabilityWithPrecheckSnapshot(%s) = false across v1->v2 reload, want true", check.name)
			}
		}
	})

	t.Run("stale_precheck_snapshot_reflects_removed_capability_after_reload", func(t *testing.T) {
		host := New()
		v1 := capabilityRecord{
			id:       "translator-plugin",
			path:     "plugins/translator-v1.so",
			version:  "1.0.0",
			priority: 1,
			plugin:   newAllTranslationCapabilitiesPlugin("v1"),
		}
		host.updateActivePluginRecord(v1)
		staleSnap := host.Snapshot()

		v2 := capabilityRecord{
			id:       "translator-plugin",
			path:     "plugins/translator-v2.so",
			version:  "2.0.0",
			priority: 1,
			plugin: pluginapi.Plugin{
				Metadata: pluginapi.Metadata{Name: "v2-response-only"},
				Capabilities: pluginapi.Capabilities{
					ResponseBeforeTranslator: responseNormalizerFunc(func(_ context.Context, req pluginapi.ResponseTransformRequest) (pluginapi.PayloadResponse, error) {
						return pluginapi.PayloadResponse{Body: req.Body}, nil
					}),
				},
			},
		}
		host.updateActivePluginRecord(v2)

		if host.hasActiveCapabilityWithPrecheckSnapshot(staleSnap, func(c pluginapi.Capabilities) bool { return c.RequestNormalizer != nil }) {
			t.Fatal("expected removed RequestNormalizer to report false after reload")
		}
		if !host.hasActiveCapabilityWithPrecheckSnapshot(staleSnap, func(c pluginapi.Capabilities) bool { return c.ResponseBeforeTranslator != nil }) {
			t.Fatal("expected retained ResponseBeforeTranslator to report true after reload")
		}
	})

	t.Run("stale_precheck_snapshot_returns_false_after_disable", func(t *testing.T) {
		host := New()
		v1 := capabilityRecord{
			id:       "translator-plugin",
			path:     "plugins/translator-v1.so",
			version:  "1.0.0",
			priority: 1,
			plugin:   newAllTranslationCapabilitiesPlugin("v1"),
		}
		host.updateActivePluginRecord(v1)
		staleSnap := host.Snapshot()

		host.ApplyConfig(context.Background(), &config.Config{})

		for _, check := range capabilityChecks {
			if host.hasActiveCapabilityWithPrecheckSnapshot(staleSnap, check.match) {
				t.Fatalf("hasActiveCapabilityWithPrecheckSnapshot(%s) = true after disabling plugins, want false", check.name)
			}
		}
	})

	t.Run("concurrent_hot_reload_never_reports_inactive_for_always_active_plugin", func(t *testing.T) {
		host := New()
		host.updateActivePluginRecord(capabilityRecord{
			id:       "translator-plugin",
			path:     "plugins/translator-v0.so",
			version:  "0.0.0",
			priority: 1,
			plugin:   newAllTranslationCapabilitiesPlugin("v0"),
		})

		done := make(chan struct{})
		var falseSeen atomic.Bool
		var readers sync.WaitGroup
		for range 4 {
			readers.Add(1)
			go func() {
				defer readers.Done()
				for {
					select {
					case <-done:
						return
					default:
					}
					if !host.HasActiveRequestNormalizer() ||
						!host.HasActiveRequestTranslator() ||
						!host.HasActiveResponseBeforeNormalizer() ||
						!host.HasActiveResponseTranslator() ||
						!host.HasActiveResponseAfterNormalizer() {
						falseSeen.Store(true)
						return
					}
				}
			}()
		}

		for i := 1; i <= 500; i++ {
			host.updateActivePluginRecord(capabilityRecord{
				id:       "translator-plugin",
				path:     fmt.Sprintf("plugins/translator-v%d.so", i),
				version:  fmt.Sprintf("%d.0.0", i),
				priority: 1,
				plugin:   newAllTranslationCapabilitiesPlugin(fmt.Sprintf("v%d", i)),
			})
		}
		close(done)
		readers.Wait()

		if falseSeen.Load() {
			t.Fatal("HasActive* falsely reported inactive during continuous hot reload of an always-active plugin")
		}
	})
}
