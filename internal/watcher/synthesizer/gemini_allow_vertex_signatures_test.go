package synthesizer

import (
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

func TestConfigSynthesizerGeminiAllowVertexSignatures(t *testing.T) {
	cfg := &config.Config{
		GeminiKey: []config.GeminiKey{
			{APIKey: "gemini-default", BaseURL: "https://generativelanguage.googleapis.com"},
			{APIKey: "gemini-vertex", BaseURL: "https://relay.example.com", AllowVertexSignatures: true},
		},
		InteractionsKey: []config.GeminiKey{
			{APIKey: "inter-default"},
			{APIKey: "inter-vertex", BaseURL: "https://relay.example.com", AllowVertexSignatures: true},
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
	if len(auths) != 4 {
		t.Fatalf("len(auths) = %d, want 4", len(auths))
	}

	wantByKey := map[string]string{
		"gemini-default": "",
		"gemini-vertex":  "true",
		"inter-default":  "",
		"inter-vertex":   "true",
	}
	for _, a := range auths {
		apiKey := a.Attributes["api_key"]
		want, ok := wantByKey[apiKey]
		if !ok {
			t.Fatalf("unexpected api_key %q", apiKey)
		}
		if got := a.Attributes["allow_vertex_signatures"]; got != want {
			t.Fatalf("api_key=%s allow_vertex_signatures = %q, want %q", apiKey, got, want)
		}
	}
}
