package executor_test

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func TestGeminiCompactionR3RawFinishReason(t *testing.T) {
	for _, tc := range []struct {
		name, raw string
		valid     bool
	}{
		{"STOP", `{"candidates":[{"finishReason":"STOP"}]}`, true},
		{"normalized STOP", `{"candidates":[{"finishReason":" stop "}]}`, true},
		{"wrapped STOP", `{"response":{"candidates":[{"finishReason":"STOP"}]}}`, true},
		{"primary STOP", `{"candidates":[{"finishReason":"STOP"},{"finishReason":"UNEXPECTED_TOOL_CALL"}]}`, true},
		{"primary failure", `{"candidates":[{"finishReason":"UNEXPECTED_TOOL_CALL"},{"finishReason":"STOP"}]}`, false},
		{"missing", `{"candidates":[{}]}`, false},
		{"no candidate", `{"candidates":[]}`, false},
		{"wrong type", `{"candidates":[{"finishReason":1}]}`, false},
		{"unspecified", `{"candidates":[{"finishReason":"FINISH_REASON_UNSPECIFIED"}]}`, false},
		{"unknown", `{"candidates":[{"finishReason":"FUTURE_REASON"}]}`, false},
		{"invalid response", `invalid`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if errValidate := helps.ValidateGeminiCompactionSummaryFinishReason([]byte(tc.raw)); (errValidate == nil) != tc.valid {
				t.Errorf("validation error=%v", errValidate)
			}
		})
	}
}

func TestGeminiCompactionR3AbortedSummaryNeverSeals(t *testing.T) {
	for _, stream := range []bool{false, true} {
		name := "HTTP"
		if stream {
			name = "stream"
		}
		t.Run(name, func(t *testing.T) {
			seals := 0
			opts := compactGeminiOptions()
			opts.CompactionHooks = &coreexecutor.CompactionHooks{Seal: func(context.Context, coreexecutor.CompactionSealHookRequest) coreexecutor.CompactionSealHookResponse {
				seals++
				return coreexecutor.CompactionSealHookResponse{}
			}}
			ctx := compactGeminiContext(func(r *http.Request) (*http.Response, error) {
				return compactGeminiHTTPResponse(r, 200, `{"candidates":[{"content":{"parts":[{"text":"partial summary"}]},"finishReason":"UNEXPECTED_TOOL_CALL"}],"usageMetadata":{"promptTokenCount":12,"candidatesTokenCount":6,"totalTokenCount":18}}`), nil
			})
			req := coreexecutor.Request{Model: compactGeminiModel, Payload: compactGeminiPayload(`[{"role":"user","content":"summarize"},{"type":"compaction_trigger"}]`)}
			e := executor.NewGeminiExecutor(&config.Config{})
			var errResult error
			if stream {
				result, errStream := e.ExecuteStream(ctx, compactGeminiAuth(), req, opts)
				errResult = errStream
				if result != nil {
					t.Error("aborted summary returned a compaction stream")
				}
			} else {
				result, errExecute := e.Execute(ctx, compactGeminiAuth(), req, opts)
				errResult = errExecute
				if len(result.Payload) != 0 {
					t.Error("aborted summary returned a sealed capsule")
				}
			}
			var status interface{ StatusCode() int }
			var scoped interface{ IsRequestScoped() bool }
			if errResult == nil || !errors.As(errResult, &status) || status.StatusCode() != 502 || !errors.As(errResult, &scoped) || !scoped.IsRequestScoped() || !coreauth.IsRequestStopError(errResult) {
				t.Errorf("error=%v; want request-scoped, request-stop 502", errResult)
			}
			if seals != 0 {
				t.Error("aborted summary invoked Seal hook")
			}
			req.Payload = compactGeminiPayload(`[{"role":"user","content":"ordinary generation"}]`)
			if _, errNormal := e.Execute(ctx, compactGeminiAuth(), req, opts); errNormal != nil {
				t.Errorf("ordinary generation inherited summary-only finish restriction: %v", errNormal)
			}
		})
	}
}
