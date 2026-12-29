package executor

import (
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/watcher/synthesizer"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestBedrockProfileSwitch(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "profiles")
	if err := os.WriteFile(path, []byte("[yellow]\naws_access_key_id = yellow\naws_secret_access_key = test\n[blue]\naws_access_key_id = blue\naws_secret_access_key = test\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", path)
	t.Setenv("AWS_CONFIG_FILE", filepath.Join(dir, "config"))
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	cfg := &config.Config{OpenAICompatibility: []config.OpenAICompatibility{{Name: "managed"}}}
	e := NewOpenAICompatExecutor("managed", cfg)
	const runtimeURL = "https://bedrock-runtime.us-east-1.amazonaws.com/openai/v1"
	for _, tc := range []struct{ profile, base string }{
		{"yellow", runtimeURL}, {"blue", runtimeURL}, {"blue", "https://bedrock-mantle.us-east-1.api.aws/v1"},
	} {
		cfg.OpenAICompatibility[0].BaseURL = tc.base
		cfg.OpenAICompatibility[0].BedrockProfile = tc.profile
		auths, err := synthesizer.NewConfigSynthesizer().Synthesize(&synthesizer.SynthesisContext{Config: cfg})
		if err != nil || len(auths) != 1 {
			t.Fatalf("synthesize: count=%d err=%v", len(auths), err)
		}
		ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", openAICompatTTFTRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			if !strings.Contains(req.Header.Get("Authorization"), "Credential="+tc.profile+"/") || req.URL.String() != tc.base+"/chat/completions" {
				t.Errorf("signer did not switch to %s at %s", tc.profile, tc.base)
			}
			return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"choices":[{"message":{"content":"ok"}}]}`))}, nil
		}))
		req := cliproxyexecutor.Request{Model: "managed-chat", Payload: []byte(`{"messages":[{"role":"user","content":"test"}]}`)}
		if _, errExec := e.Execute(ctx, auths[0], req, cliproxyexecutor.Options{SourceFormat: translator.FormatOpenAI}); errExec != nil {
			t.Fatal(errExec)
		}
	}
}

func TestBedrockProfileRequiresLocalGroup(t *testing.T) {
	cfg := &config.Config{OpenAICompatibility: []config.OpenAICompatibility{{
		Name: "managed", BaseURL: "https://bedrock-runtime.us-east-1.amazonaws.com/openai/v1", BedrockProfile: "app",
	}}}
	synth := synthesizer.NewConfigSynthesizer()
	input := &synthesizer.SynthesisContext{Config: cfg}
	auths, err := synth.Synthesize(input)
	if err != nil || len(auths) != 1 {
		t.Fatalf("synthesize: count=%d err=%v", len(auths), err)
	}
	auth := auths[0]
	e := NewOpenAICompatExecutor(auth.Provider, cfg)
	transport := openAICompatTTFTRoundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("unexpected upstream request")
		return nil, nil
	})
	ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", transport)
	req := cliproxyexecutor.Request{Model: "managed-chat", Payload: []byte(`{"messages":[{"role":"user","content":"hello"}]}`)}
	opts := cliproxyexecutor.Options{SourceFormat: translator.FormatOpenAI}
	for field, value := range map[string]string{
		"source": "file", "base_url": "https://other.invalid", "config_index": "-1", "bedrock_profile": "other", "compat_name": "other",
	} {
		changed := auth.Clone()
		changed.Attributes[field] = value
		if _, errExec := e.Execute(ctx, changed, req, opts); errExec == nil || !strings.Contains(errExec.Error(), "local AWS profile group") {
			t.Errorf("%s: expected profile mismatch, got %v", field, errExec)
		}
	}
	if errPrepare := e.PrepareRequest(&http.Request{}, auth); errPrepare == nil {
		t.Error("allowed arbitrary credential injection")
	}
	for _, stream := range []bool{false, true} {
		imageOpts := cliproxyexecutor.Options{SourceFormat: translator.FromString("openai-image"), Stream: stream}
		if stream {
			_, err = e.ExecuteStream(ctx, auth, req, imageOpts)
		} else {
			_, err = e.Execute(ctx, auth, req, imageOpts)
		}
		if err == nil || !strings.Contains(err.Error(), "Chat Completions only") {
			t.Errorf("image request stream=%t: %v", stream, err)
		}
	}
	cfg.OpenAICompatibility[0].BedrockProfile = "new"
	updated, err := synth.Synthesize(input)
	if err != nil || len(updated) != 1 || updated[0].ID == auth.ID {
		t.Fatal("profile change must replace the credential")
	}
	if _, errExec := e.Execute(ctx, auth, req, opts); errExec == nil || !strings.Contains(errExec.Error(), "local AWS profile group") {
		t.Errorf("stale profile: %v", errExec)
	}
	cfg.Home.Enabled = true
	if _, errExec := e.Execute(ctx, updated[0], req, opts); errExec == nil || !strings.Contains(errExec.Error(), "local AWS profile group") {
		t.Errorf("Home: %v", errExec)
	}
}
