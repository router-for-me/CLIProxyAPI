package executor

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func prepareDevinCUARootUnionProbe(t *testing.T, model string, cfg *config.Config) ([]byte, []byte) {
	t.Helper()
	payload := []byte(fmt.Sprintf(`{
		"model":%q,
		"input":"Reply only OK",
		"tools":[
			{"type":"namespace","name":"mcp__cua_repl","tools":[
				{"type":"function","name":"js","parameters":{
					"type":"object",
					"properties":{"code":{"type":"string"},"completion_summary":{"type":"string"}},
					"oneOf":[{"required":["code"]},{"required":["completion_summary"]}]
				}},
				{"type":"function","name":"js_reset","parameters":{"type":"object","properties":{}}}
			]}
		]
	}`, model))
	if cfg == nil {
		cfg = &config.Config{}
	}
	exec := NewDevinExecutor(cfg)
	auth := &cliproxyauth.Auth{ID: "devin-root-union", Provider: "devin", Attributes: map[string]string{"api_key": "test-key"}}
	req := cliproxyexecutor.Request{Model: model, Payload: payload}
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse, OriginalRequest: payload}

	httpReq, _, logBody, err := exec.prepareDevinHTTPRequest(context.Background(), auth, req, opts)
	if err != nil {
		t.Fatalf("prepareDevinHTTPRequest: %v", err)
	}
	framed, err := io.ReadAll(httpReq.Body)
	if err != nil {
		t.Fatalf("read upstream body: %v", err)
	}
	_, wire, err := helps.ReadConnectFrame(bytes.NewReader(framed))
	if err != nil {
		t.Fatalf("read connect frame: %v", err)
	}
	return wire, logBody
}

func TestDevinPrepareHTTPRequest_FoldsCUARootOneOfOnlyForClaudeBackedModels(t *testing.T) {
	for _, tc := range []struct {
		model  string
		folded bool
	}{
		{model: "devin/claude-opus-5-5", folded: true},
		{model: "devin/MODEL_CLAUDE_4_5_OPUS", folded: true},
		{model: "devin/MODEL_CLAUDE_4_5_OPUS_THINKING", folded: true},
		{model: "devin/MODEL_CLAUDE_4_5_OPUS(high)", folded: true},
		{model: "devin/MODEL_CLAUDE_4_5_OPUS_THINKING(high)", folded: true},
		{model: "devin/model-claude-4-5-opus:high", folded: true},
		{model: "devin/MODEL_CLAUDE_4_5_OPUS_OTHER", folded: false},
		{model: "devin/swe-2", folded: false},
	} {
		t.Run(tc.model, func(t *testing.T) {
			wire, _ := prepareDevinCUARootUnionProbe(t, tc.model, nil)
			if !bytes.Contains(wire, []byte("mcp__cua_repl__js")) || !bytes.Contains(wire, []byte("mcp__cua_repl__js_reset")) {
				t.Fatalf("namespace tools were not preserved in wire request")
			}
			for _, key := range []string{`"code"`, `"completion_summary"`} {
				if !bytes.Contains(wire, []byte(key)) {
					t.Fatalf("expected property %s missing from Devin wire", key)
				}
			}
			hasOneOf := bytes.Contains(wire, []byte(`"oneOf"`))
			if hasOneOf == tc.folded {
				t.Fatalf("wire_contains_oneOf=%v, want %v", hasOneOf, !tc.folded)
			}
		})
	}
}

func TestDevinPrepareHTTPRequest_PayloadConfigRunsAfterCUARootUnionFold(t *testing.T) {
	cfg := &config.Config{Payload: config.PayloadConfig{
		Override: []config.PayloadRule{{Models: []config.PayloadModelRule{{Name: "*"}}, Params: map[string]any{
			"tools.0.parameters.properties.code.description": "configured code",
		}}},
		Filter: []config.PayloadFilterRule{{Models: []config.PayloadModelRule{{Name: "*"}}, Params: []string{"tools.1"}}},
	}}
	wire, logBody := prepareDevinCUARootUnionProbe(t, "devin/claude-opus-5-5", cfg)
	for label, body := range map[string][]byte{"wire": wire, "log": logBody} {
		if bytes.Contains(body, []byte(`"oneOf"`)) {
			t.Fatalf("%s still contains root oneOf", label)
		}
		if bytes.Contains(body, []byte("mcp__cua_repl__js_reset")) {
			t.Fatalf("%s still contains filtered js_reset tool", label)
		}
		if !bytes.Contains(body, []byte("configured code")) {
			t.Fatalf("%s missing payload override on folded schema", label)
		}
	}
	if got := ojson.GetBytesNoCopy(logBody, "tools.0.parameters.properties.code.description").String(); got != "configured code" {
		t.Fatalf("payload override on folded schema = %q, want configured code; log=%s", got, logBody)
	}
	if got := ojson.GetBytesNoCopy(logBody, "tools.#").Int(); got != 1 {
		t.Fatalf("tools count after payload filter = %d, want 1; log=%s", got, logBody)
	}
}
