package executor

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestOpenAICompatExecutorInsecureTLS(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"chatcmpl-1","choices":[{"message":{"role":"assistant","content":"hello"}}]}`))
	}))
	defer server.Close()

	cfg := &config.Config{
		OpenAICompatibility: []config.OpenAICompatibility{{
			Name:     "test-compat",
			BaseURL:  server.URL + "/v1",
			Insecure: true,
			Models:   []config.OpenAICompatibilityModel{{Name: "upstream", Alias: "alias"}},
		}},
	}
	executor := NewOpenAICompatExecutor("openai-compatibility", cfg)
	payload := []byte(`{"model":"alias","messages":[{"role":"user","content":"hi"}],"stream":false}`)
	a := func(insecure bool) *cliproxyauth.Auth {
		attrs := map[string]string{
			"base_url":     server.URL + "/v1",
			"api_key":      "test-key",
			"compat_name":  "test-compat",
			"provider_key": "test-compat",
		}
		if insecure {
			attrs[cliproxyauth.AttributeInsecureTLS] = "true"
		}
		return &cliproxyauth.Auth{Provider: "openai-compatibility", Attributes: attrs}
	}
	request := cliproxyexecutor.Request{Model: "alias", Payload: payload}
	options := cliproxyexecutor.Options{SourceFormat: sdktranslator.FromString("openai"), Stream: false}

	if _, err := executor.Execute(context.Background(), a(false), request, options); err == nil {
		t.Fatal("insecure=false unexpectedly trusted self-signed certificate")
	}
	if _, err := executor.Execute(context.Background(), a(true), request, options); err != nil {
		t.Fatalf("insecure=true inference failed: %v", err)
	}
}
