package synthesizer

import (
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/watcher/diff"
)

func synthesizeOpenAICompatInsecure(t *testing.T, insecure bool) string {
	t.Helper()
	auths, errSynthesize := NewConfigSynthesizer().Synthesize(&SynthesisContext{
		Config: &config.Config{
			OpenAICompatibility: []config.OpenAICompatibility{
				{
					Name:     "keyed",
					BaseURL:  "https://keyed.example/v1",
					Insecure: insecure,
					APIKeyEntries: []config.OpenAICompatibilityAPIKey{
						{APIKey: "keyed-key"},
					},
				},
				{
					Name:     "keyless",
					BaseURL:  "https://keyless.example/v1",
					Insecure: insecure,
				},
			},
		},
		Now:         time.Now(),
		IDGenerator: NewStableIDGenerator(),
	})
	if errSynthesize != nil {
		t.Fatalf("Synthesize() error = %v", errSynthesize)
	}
	if len(auths) != 2 {
		t.Fatalf("auth count = %d, want 2", len(auths))
	}
	for _, auth := range auths {
		if auth.InsecureTLS() != insecure {
			t.Fatalf("auth %s InsecureTLS() = %v, want %v", auth.ID, auth.InsecureTLS(), insecure)
		}
		if insecure && auth.Attributes["insecure"] != "true" {
			t.Fatalf("auth %s insecure attribute = %q, want true", auth.ID, auth.Attributes["insecure"])
		}
		if !insecure {
			if _, exists := auth.Attributes["insecure"]; exists {
				t.Fatalf("auth %s unexpectedly has insecure attribute", auth.ID)
			}
		}
	}
	return auths[0].ID
}

func TestConfigSynthesizerOpenAICompatInsecure(t *testing.T) {
	strictID := synthesizeOpenAICompatInsecure(t, false)
	insecureID := synthesizeOpenAICompatInsecure(t, true)
	if strictID == insecureID {
		t.Fatal("insecure toggle did not change the synthesized auth identity")
	}
}

func TestDiffOpenAICompatibilityReportsInsecure(t *testing.T) {
	changes := diff.DiffOpenAICompatibility(
		[]config.OpenAICompatibility{{Name: "compat", BaseURL: "https://compat.example/v1", Insecure: false}},
		[]config.OpenAICompatibility{{Name: "compat", BaseURL: "https://compat.example/v1", Insecure: true}},
	)
	if len(changes) == 0 || !strings.Contains(changes[0], "insecure false -> true") {
		t.Fatalf("changes = %v, want insecure detail", changes)
	}
}
