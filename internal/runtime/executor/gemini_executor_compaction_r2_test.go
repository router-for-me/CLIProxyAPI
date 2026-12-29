package executor_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func TestGeminiCompactionR2FinalToolsReadOnly(t *testing.T) {
	for _, tc := range []struct {
		name, raw string
		safe      bool
	}{
		{"none", `{"toolConfig":{"functionCallingConfig":{"mode":"NONE"}}}`, true},
		{"historical declaration", `{"tools":[{"functionDeclarations":[{"name":"exec_command","parameters":{"type":"object","properties":{"googleSearch":{"type":"string"}}}}]}],"toolConfig":{"functionCallingConfig":{"mode":"NONE"}}}`, true},
		{"search", `{"tools":[{"googleSearch":{}}],"toolConfig":{"functionCallingConfig":{"mode":"NONE"}}}`, false},
		{"code", `{"tools":[{"codeExecution":{}}],"toolConfig":{"functionCallingConfig":{"mode":"NONE"}}}`, false},
		{"URL", `{"tools":[{"urlContext":{}}],"toolConfig":{"functionCallingConfig":{"mode":"NONE"}}}`, false},
		{"unknown", `{"tools":[{"futureTool":{}}],"toolConfig":{"functionCallingConfig":{"mode":"NONE"}}}`, false},
		{"malformed", `{"tools":{},"toolConfig":{"functionCallingConfig":{"mode":"NONE"}}}`, false},
		{"duplicate tools", `{"tools":[],"tools":[{"googleSearch":{}}],"toolConfig":{"functionCallingConfig":{"mode":"NONE"}}}`, false},
		{"duplicate config", `{"toolConfig":{"functionCallingConfig":{"mode":"NONE"}},"tool_config":{"function_calling_config":{"mode":"AUTO"}}}`, false},
		{"server invocations", `{"toolConfig":{"functionCallingConfig":{"mode":"NONE"},"includeServerSideToolInvocations":true}}`, false},
		{"mode override", `{"toolConfig":{"functionCallingConfig":{"mode":"ANY"}}}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc := ojson.NewDocString(tc.raw)
			before := bytes.Clone(doc.Bytes())
			ctx := helps.WithGeminiCompactionSummary(compactGeminiContext(nil))
			err := helps.ValidateGeminiCompactionSummaryModeDoc(ctx, doc)
			if (err == nil) != tc.safe {
				t.Errorf("safe=%t, error=%v", tc.safe, err)
			}
			if !bytes.Equal(before, doc.Bytes()) {
				t.Error("final validation mutated payload")
			}
			if errNormal := helps.ValidateGeminiCompactionSummaryModeDoc(compactGeminiContext(nil), doc); errNormal != nil {
				t.Error("normal generation inherited summary restriction")
			}
		})
	}
}

func TestGeminiCompactionR2ToolsRejectedBeforeUpstream(t *testing.T) {
	for _, plugin := range []bool{false, true} {
		t.Run(fmt.Sprintf("plugin=%t", plugin), func(t *testing.T) {
			calls := 0
			ctx := compactGeminiContext(func(r *http.Request) (*http.Response, error) {
				calls++
				return compactGeminiHTTPResponse(r, 200, compactGeminiSummary), nil
			})
			cfg := &config.Config{}
			opts := compactGeminiOptions()
			if plugin {
				opts.CompactionHooks = &cliproxyexecutor.CompactionHooks{Compact: func(_ctx context.Context, _req cliproxyexecutor.CompactionHookRequest) cliproxyexecutor.CompactionHookResponse {
					return cliproxyexecutor.CompactionHookResponse{Handled: true, SummaryBody: []byte(`{"tools":[{"type":"web_search"}],"input":[{"role":"user","content":"summarize"}]}`)}
				}}
			} else {
				cfg.Payload.Override = []config.PayloadRule{{Models: []config.PayloadModelRule{{Name: compactGeminiModel, Protocol: "gemini"}}, Params: map[string]any{"tools": []any{map[string]any{"googleSearch": map[string]any{}}}}}}
			}
			_, err := executor.NewGeminiExecutor(cfg).Execute(ctx, compactGeminiAuth(), cliproxyexecutor.Request{Model: compactGeminiModel, Payload: compactGeminiPayload(`[{"role":"user","content":"summarize"},{"type":"compaction_trigger"}]`)}, opts)
			var status interface{ StatusCode() int }
			var scoped interface{ IsRequestScoped() bool }
			if err == nil || calls != 0 || !errors.As(err, &status) || status.StatusCode() != 400 || !errors.As(err, &scoped) || !scoped.IsRequestScoped() || !cliproxyauth.IsRequestStopError(err) {
				t.Errorf("error=%v, upstream calls=%d; want request-scoped 400 before upstream", err, calls)
			}
		})
	}
}

func TestGeminiCompactionR2SummaryOutput(t *testing.T) {
	for _, kind := range []string{"web_search_call", "code_interpreter_call", "image_generation_call", "future_tool_call"} {
		t.Run(kind, func(t *testing.T) {
			payload := []byte(fmt.Sprintf(`{"status":"completed","output":[{"type":%q,"status":"completed"},{"type":"message","role":"assistant","content":[{"type":"output_text","text":"summary"}]}]}`, kind))
			if err := helps.ValidateGeminiCompactionSummaryResponse(payload); err == nil {
				t.Error("non-summary output accepted")
			}
		})
	}
}
