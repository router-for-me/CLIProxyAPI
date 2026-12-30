package auth_test

import (
	"context"
	"errors"
	"testing"

	"github.com/MoeForge/moego/ojson"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	runtimeexecutor "github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

type replayExecutorWrapper struct{ coreauth.ProviderExecutor }

func (w replayExecutorWrapper) Unwrap() coreauth.ProviderExecutor { return w.ProviderExecutor }

func TestResponsesCompactionReplayCapability(t *testing.T) {
	gemini := runtimeexecutor.NewGeminiExecutor(&config.Config{})
	interactions := runtimeexecutor.NewGeminiInteractionsExecutor(&config.Config{})
	for _, tc := range []struct {
		name, provider string
		executor       coreauth.ProviderExecutor
		want           bool
	}{
		{"Gemini", "gemini", gemini, true},
		{"wrapped Gemini", "gemini", replayExecutorWrapper{gemini}, true},
		{"native Interactions", "gemini-interactions", interactions, false},
		{"unknown", "unknown", nil, false},
		{"unregistered Gemini", "gemini", nil, false},
		{"legacy Codex", "codex", nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := coreauth.SupportsResponsesCompactionReplay(tc.executor, &coreauth.Auth{Provider: tc.provider}); got != tc.want {
				t.Errorf("capability=%t, want %t", got, tc.want)
			}
		})
	}
	if coreauth.SupportsResponsesCompactionReplay(gemini, nil) {
		t.Error("nil credential has replay capability")
	}
	manager := coreauth.NewManager(nil, nil, nil)
	auth := &coreauth.Auth{Provider: "gemini"}
	if manager.SupportsResponsesCompactionReplay(auth) {
		t.Error("unregistered executor advertised replay")
	}
	manager.RegisterExecutor(replayExecutorWrapper{gemini})
	if !manager.SupportsResponsesCompactionReplay(auth) {
		t.Error("registered wrapped executor capability was lost")
	}
	manager.UnregisterExecutor("gemini")
	if manager.SupportsResponsesCompactionReplay(auth) {
		t.Error("removed executor left a stale capability")
	}
}

type replayDenyingWrapper struct{ replayExecutorWrapper }

func (w replayDenyingWrapper) SupportsResponsesCompactionReplay(*coreauth.Auth) bool { return false }

func TestResponsesCompactionReplayFormats(t *testing.T) {
	gemini := runtimeexecutor.NewGeminiExecutor(&config.Config{})
	for _, tc := range []struct {
		name, provider string
		executor       coreauth.ProviderExecutor
		cpa, native    bool
	}{
		{"Gemini", "gemini", gemini, true, false},
		{"wrapped Gemini", "gemini", replayExecutorWrapper{gemini}, true, false},
		{"denying wrapper", "gemini", replayDenyingWrapper{replayExecutorWrapper{gemini}}, false, false},
		{"Interactions", "gemini-interactions", runtimeexecutor.NewGeminiInteractionsExecutor(&config.Config{}), false, false},
		{"unregistered Gemini", "gemini", nil, false, false},
		{"Codex legacy", "codex", nil, true, true},
		{"unknown", "unknown", nil, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			auth := &coreauth.Auth{Provider: tc.provider}
			for _, item := range []struct {
				formats coreauth.ResponsesCompactionReplayFormats
				want    bool
			}{
				{coreauth.ResponsesCompactionReplayCPA, tc.cpa},
				{coreauth.ResponsesCompactionReplayNative, tc.native},
				{coreauth.ResponsesCompactionReplayCPA | coreauth.ResponsesCompactionReplayNative, tc.cpa && tc.native},
				{0, false}, {128, false},
			} {
				if got := coreauth.SupportsResponsesCompactionReplayFormats(tc.executor, auth, item.formats); got != item.want {
					t.Errorf("formats=%d: got %t, want %t", item.formats, got, item.want)
				}
			}
		})
	}
	if coreauth.SupportsResponsesCompactionReplayFormats(gemini, nil, coreauth.ResponsesCompactionReplayCPA) {
		t.Error("nil credential advertised replay")
	}
	manager := coreauth.NewManager(nil, nil, nil)
	auth := &coreauth.Auth{Provider: "gemini"}
	manager.RegisterExecutor(replayExecutorWrapper{gemini})
	if !manager.SupportsResponsesCompactionReplayFormats(auth, coreauth.ResponsesCompactionReplayCPA) || manager.SupportsResponsesCompactionReplayFormats(auth, coreauth.ResponsesCompactionReplayNative) {
		t.Error("manager lost executor's scoped capability")
	}
	manager.UnregisterExecutor("gemini")
	if manager.SupportsResponsesCompactionReplayFormats(auth, coreauth.ResponsesCompactionReplayCPA) {
		t.Error("manager retained stale capability")
	}
}

func TestResponsesCompactionInputFormats(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want coreauth.ResponsesCompactionReplayFormats
	}{
		{`[{"type":"compaction","encrypted_content":" cpa-ag-compact-v1:fixture "}]`, coreauth.ResponsesCompactionReplayCPA},
		{`[{"type":"compaction","id":"cmp_ag_compact_fixture","encrypted_content":"invalid"}]`, coreauth.ResponsesCompactionReplayCPA},
		{`[{"type":"compaction","encrypted_content":"foreign"}]`, coreauth.ResponsesCompactionReplayNative},
		{`[{"type":"compaction_summary","summary":"text"}]`, coreauth.ResponsesCompactionReplayNative},
		{`[{"type":"compaction","encrypted_content":"cpa-ag-compact-v1:fixture"},{"type":"compaction","encrypted_content":"foreign"}]`, coreauth.ResponsesCompactionReplayCPA | coreauth.ResponsesCompactionReplayNative},
		{`[{"role":"user","content":"question"}]`, 0},
	} {
		if got := coreauth.ResponsesCompactionReplayFormatsForInput(ojson.Parse(tc.raw)); got != tc.want {
			t.Errorf("formats=%d, want %d", got, tc.want)
		}
	}
}

func TestResponsesCompactionReplayInputWithCallerHooks(t *testing.T) {
	gemini := runtimeexecutor.NewGeminiExecutor(&config.Config{})
	for _, tc := range []struct {
		name, raw    string
		executor     coreauth.ProviderExecutor
		want, failed bool
	}{
		{"plugin", `[{"type":"compaction","encrypted_content":"plugin:known"}]`, gemini, true, false},
		{"wrapped", `[{"type":"compaction","encrypted_content":"plugin:known"}]`, replayExecutorWrapper{gemini}, true, false},
		{"CPA and plugin", `[{"type":"compaction","encrypted_content":"cpa-ag-compact-v1:fixture"},{"type":"compaction","encrypted_content":"plugin:known"}]`, gemini, true, false},
		{"plugin and foreign", `[{"type":"compaction","encrypted_content":"plugin:known"},{"type":"compaction","encrypted_content":"foreign"}]`, gemini, false, false},
		{"foreign", `[{"type":"compaction","encrypted_content":"foreign"}]`, gemini, false, false},
		{"native summary", `[{"type":"compaction_summary","summary":"text"}]`, gemini, false, false},
		{"denying wrapper", `[{"type":"compaction","encrypted_content":"plugin:known"}]`, replayDenyingWrapper{replayExecutorWrapper{gemini}}, false, false},
		{"no executor", `[{"type":"compaction","encrypted_content":"plugin:known"}]`, nil, false, false},
		{"reject", `[{"type":"compaction","encrypted_content":"plugin:reject"}]`, gemini, false, true},
		{"foreign then reject", `[{"type":"compaction","encrypted_content":"foreign"},{"type":"compaction","encrypted_content":"plugin:reject"}]`, gemini, false, true},
		{"invalid", `[{"type":"compaction","encrypted_content":"plugin:invalid"}]`, gemini, false, true},
		{"no markers", `[{"role":"user","content":"question"}]`, gemini, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			support := func(_ context.Context, auth *coreauth.Auth, item ojson.Result) (bool, error) {
				calls++
				if auth == nil || auth.Provider != "gemini" {
					t.Fatal("invalid credential passed to caller support")
				}
				response := coreexecutor.CompactionExpandHookResponse{}
				switch item.Get("encrypted_content").String() {
				case "plugin:known":
					response = coreexecutor.CompactionExpandHookResponse{Handled: true, Summary: "summary"}
				case "plugin:reject":
					response = coreexecutor.CompactionExpandHookResponse{Handled: true, Reject: true, RejectStatusCode: 422, RejectMessage: "fixture rejection"}
				case "plugin:invalid":
					response = coreexecutor.CompactionExpandHookResponse{Handled: true, ReplacementItems: [][]byte{[]byte(`{"type":"compaction"}`)}}
				}
				return coreexecutor.ValidateCompactionExpandHookResponse(response)
			}
			got, errSupport := coreauth.SupportsResponsesCompactionReplayInput(context.Background(), tc.executor, &coreauth.Auth{Provider: "gemini"}, ojson.Parse(tc.raw), support)
			if got != tc.want || (errSupport != nil) != tc.failed {
				t.Fatalf("supported=%t, error=%v; want supported=%t, failure=%t", got, errSupport, tc.want, tc.failed)
			}
			if tc.failed {
				var scoped interface{ IsRequestScoped() bool }
				if !errors.As(errSupport, &scoped) || !scoped.IsRequestScoped() || !coreauth.IsRequestStopError(errSupport) {
					t.Error("hook failure must stop without credential cooling")
				}
			}
			if (tc.name == "denying wrapper" || tc.name == "no executor" || tc.name == "no markers" || tc.name == "native summary") && calls != 0 {
				t.Error("unsupported execution contract invoked caller hook")
			}
		})
	}
	manager := coreauth.NewManager(nil, nil, nil)
	manager.RegisterExecutor(gemini)
	auth := &coreauth.Auth{Provider: "gemini"}
	input := ojson.Parse(`[{"type":"compaction","encrypted_content":"plugin:known"}]`)
	support := func(context.Context, *coreauth.Auth, ojson.Result) (bool, error) { return true, nil }
	if got, errSupport := manager.SupportsResponsesCompactionReplayInput(context.Background(), auth, input, support); !got || errSupport != nil {
		t.Fatal("manager lost caller-provided support")
	}
	if manager.SupportsResponsesCompactionReplayFormats(auth, coreauth.ResponsesCompactionReplayNative) {
		t.Fatal("caller support broadened executor's native capability")
	}
	manager.UnregisterExecutor("gemini")
	if got, errSupport := manager.SupportsResponsesCompactionReplayInput(context.Background(), auth, input, support); got || errSupport != nil {
		t.Fatal("manager retained removed executor's capability")
	}
}
