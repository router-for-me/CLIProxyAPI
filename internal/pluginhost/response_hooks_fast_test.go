package pluginhost

import (
	"context"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func plainRecordForResponseHooks() capabilityRecord {
	return capabilityRecord{id: "plain", priority: 10, plugin: pluginapi.Plugin{Capabilities: pluginapi.Capabilities{
		RequestNormalizer: requestNormalizerFunc(func(ctx context.Context, req pluginapi.RequestTransformRequest) (pluginapi.PayloadResponse, error) {
			return pluginapi.PayloadResponse{Body: req.Body}, nil
		}),
	}}}
}

func hookedRecordForResponseHooks() capabilityRecord {
	return capabilityRecord{id: "hooked", priority: 20, plugin: pluginapi.Plugin{Capabilities: pluginapi.Capabilities{
		ResponseBeforeTranslator: responseNormalizerFunc(func(ctx context.Context, req pluginapi.ResponseTransformRequest) (pluginapi.PayloadResponse, error) {
			return pluginapi.PayloadResponse{Body: append(req.Body, []byte("|before")...)}, nil
		}),
		ResponseAfterTranslator: responseNormalizerFunc(func(ctx context.Context, req pluginapi.ResponseTransformRequest) (pluginapi.PayloadResponse, error) {
			return pluginapi.PayloadResponse{Body: append(req.Body, []byte("|after")...)}, nil
		}),
	}}}
}

func normalizeBoth(host *Host, body string) (string, string) {
	before := host.NormalizeResponseBefore(context.Background(), sdktranslator.FormatCodex, sdktranslator.FormatOpenAIResponse, "model", nil, nil, []byte(body), true)
	after := host.NormalizeResponseAfter(context.Background(), sdktranslator.FormatCodex, sdktranslator.FormatOpenAIResponse, "model", nil, nil, []byte(body), true)
	return string(before), string(after)
}

// Every stream chunk passes both hooks. With plugins loaded but none implementing a response hook,
// a chunk costs its copy and nothing else: no walk of the active records under the host lock.
func TestResponseHooksWithoutANormalizerCostOnlyTheCopy(t *testing.T) {
	host := newHostWithRecords(plainRecordForResponseHooks())
	body := []byte(`data: {"type":"response.output_text.delta","delta":"x"}`)
	for _, after := range []bool{false, true} {
		normalize := host.NormalizeResponseBefore
		if after {
			normalize = host.NormalizeResponseAfter
		}
		got := normalize(context.Background(), sdktranslator.FormatCodex, sdktranslator.FormatOpenAIResponse, "model", nil, nil, body, true)
		if string(got) != string(body) || (len(got) > 0 && &got[0] == &body[0]) {
			t.Fatalf("after=%v: got %q (a copy of the chunk expected)", after, got)
		}
		allocs := testing.AllocsPerRun(200, func() {
			_ = normalize(context.Background(), sdktranslator.FormatCodex, sdktranslator.FormatOpenAIResponse, "model", nil, nil, body, true)
		})
		if allocs != 1 {
			t.Fatalf("after=%v: %.0f allocations per chunk, want 1 (the copy)", after, allocs)
		}
	}
}

// The shortcut is decided on every call from the snapshot in force: a plugin that brings a response
// hook later (loaded or reloaded at runtime) runs on the next chunk, and one that leaves stops.
func TestResponseHooksFollowThePluginsLoadedNow(t *testing.T) {
	host := newHostWithRecords(plainRecordForResponseHooks())
	if before, after := normalizeBoth(host, "chunk"); before != "chunk" || after != "chunk" {
		t.Fatalf("without a hook: before=%q after=%q", before, after)
	}
	setHostSnapshotForTest(host, true, plainRecordForResponseHooks(), hookedRecordForResponseHooks())
	if before, after := normalizeBoth(host, "chunk"); before != "chunk|before" || after != "chunk|after" {
		t.Fatalf("after a hook was loaded: before=%q after=%q", before, after)
	}
	setHostSnapshotForTest(host, true, plainRecordForResponseHooks())
	if before, after := normalizeBoth(host, "chunk"); before != "chunk" || after != "chunk" {
		t.Fatalf("after the hook left: before=%q after=%q", before, after)
	}
}

// A plugin published or dropped on its own at runtime (a recovered or re-registered plugin, one
// detached after a failure) stores its own snapshot without a full rebuild; the hooks follow it too.
func TestResponseHooksFollowAPluginPublishedOrDroppedAtRuntime(t *testing.T) {
	host := newHostWithRecords(plainRecordForResponseHooks())
	host.updateActivePluginRecord(normalizeTestCapabilityRecord(hookedRecordForResponseHooks()))
	if before, after := normalizeBoth(host, "chunk"); before != "chunk|before" || after != "chunk|after" {
		t.Fatalf("after the hooked plugin was published: before=%q after=%q", before, after)
	}
	host.removeActivePluginRecord("hooked")
	if before, after := normalizeBoth(host, "chunk"); before != "chunk" || after != "chunk" {
		t.Fatalf("after the hooked plugin was dropped: before=%q after=%q", before, after)
	}
}
