package auth_test

import (
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	runtimeexecutor "github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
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
