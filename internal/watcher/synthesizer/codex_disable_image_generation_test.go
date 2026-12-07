package synthesizer

import (
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func modePtr(m config.DisableImageGenerationMode) *config.DisableImageGenerationMode {
	return &m
}

func TestConfigSynthesizerCodexDisableImageGeneration(t *testing.T) {
	cfg := &config.Config{
		CodexKey: []config.CodexKey{
			{APIKey: "codex-inherit", BaseURL: "https://codex.example.invalid/v1"},
			{APIKey: "codex-false", BaseURL: "https://codex.example.invalid/v1", DisableImageGeneration: modePtr(config.DisableImageGenerationOff)},
			{APIKey: "codex-true", BaseURL: "https://azure.example.invalid/openai/v1", DisableImageGeneration: modePtr(config.DisableImageGenerationAll)},
			{APIKey: "codex-chat", BaseURL: "https://azure.example.invalid/openai/v1", DisableImageGeneration: modePtr(config.DisableImageGenerationChat)},
			{APIKey: "codex-passthrough", BaseURL: "https://azure.example.invalid/openai/v1", DisableImageGeneration: modePtr(config.DisableImageGenerationPassthrough)},
		},
		XAIKey: []config.XAIKey{
			{APIKey: "xai-key", BaseURL: "https://api.x.ai/v1", DisableImageGeneration: modePtr(config.DisableImageGenerationChat)},
		},
		MetaKey: []config.MetaKey{
			{APIKey: "meta-key", BaseURL: "https://meta.example.invalid/v1", DisableImageGeneration: modePtr(config.DisableImageGenerationChat)},
		},
	}

	synth := NewConfigSynthesizer()
	auths, errSynth := synth.Synthesize(&SynthesisContext{
		Config:      cfg,
		Now:         time.Now(),
		IDGenerator: NewStableIDGenerator(),
	})
	if errSynth != nil {
		t.Fatalf("Synthesize() error = %v", errSynth)
	}
	if len(auths) != 7 {
		t.Fatalf("len(auths) = %d, want 7", len(auths))
	}

	wantByKey := map[string]struct {
		present bool
		value   string
	}{
		"codex-inherit":     {present: false},
		"codex-false":       {present: true, value: "false"},
		"codex-true":        {present: true, value: "true"},
		"codex-chat":        {present: true, value: "chat"},
		"codex-passthrough": {present: true, value: "passthrough"},
		"xai-key":           {present: false},
		"meta-key":          {present: false},
	}

	for _, a := range auths {
		apiKey := a.Attributes["api_key"]
		want, ok := wantByKey[apiKey]
		if !ok {
			t.Fatalf("unexpected api_key %q", apiKey)
		}
		got, exists := a.Attributes[coreauth.AttributeCodexDisableImageGeneration]
		if exists != want.present || got != want.value {
			t.Fatalf("api_key=%s %s = (%q, exists=%t), want (%q, exists=%t)",
				apiKey, coreauth.AttributeCodexDisableImageGeneration, got, exists, want.value, want.present)
		}
	}
}
