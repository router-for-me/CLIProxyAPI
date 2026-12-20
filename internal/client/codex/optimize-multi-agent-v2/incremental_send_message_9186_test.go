package multiagentv2

import (
	"context"
	"net/http"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

func TestOptimizeCodexMultiAgentV2RequestRenamesIncrementalSendMessageUpdate(t *testing.T) {
	t.Parallel()

	payload := []byte(`{
		"input":[
			{"type":"additional_tools","role":"developer","tools":[
				{"type":"namespace","name":"collaboration","tools":[
					{"type":"function","name":"send_message","parameters":{"type":"object","properties":{"message":{"type":"string","encrypted":true},"target":{"type":"string"}}}}
				]}
			]},
			{"type":"message","role":"user","content":[{"type":"input_text","text":"Reply OK."}]}
		]
	}`)
	headers := http.Header{"User-Agent": []string{"codex_exec/0.179.0"}}
	cfg := &config.Config{SDKConfig: config.SDKConfig{Client: config.ClientConfig{Codex: config.CodexClientConfig{OptimizeMultiAgentV2: true}}}}
	got, optimized := OptimizeCodexMultiAgentV2Request(context.Background(), headers, payload, cfg)

	if !optimized {
		t.Fatalf("incremental send_message update was not optimized: %s", got)
	}
	if name := ojson.GetBytesNoCopy(got, "input.0.tools.0.name").String(); name != codexOptimizedCollaborationNamespace {
		t.Fatalf("input.0.tools.0.name = %q, want %q: %s", name, codexOptimizedCollaborationNamespace, got)
	}
	if encrypted := ojson.GetBytesNoCopy(got, "input.0.tools.0.tools.0.parameters.properties.message.encrypted"); encrypted.Exists() {
		t.Fatalf("message.encrypted was not removed: %s", got)
	}
}
