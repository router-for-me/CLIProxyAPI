package executor_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	_ "github.com/router-for-me/CLIProxyAPI/v8/internal/translator"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	"google.golang.org/protobuf/encoding/protowire"
)

const compactGeminiModel = "gemini-3.8-flash"
const compactGeminiTools = `[{"type":"function","name":"exec_command","parameters":{"type":"object","properties":{"cmd":{"type":"string"}}}}]`
const compactGeminiSummary = `{"candidates":[{"content":{"role":"model","parts":[{"text":"Summary preserves COBALT-731."}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":12,"candidatesTokenCount":6,"totalTokenCount":18,"cachedContentTokenCount":4,"thoughtsTokenCount":2}}`

type compactGeminiTransport func(*http.Request) (*http.Response, error)

func (f compactGeminiTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func compactGeminiContext(f compactGeminiTransport) context.Context {
	return context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(f))
}

func compactGeminiAuth() *cliproxyauth.Auth {
	return &cliproxyauth.Auth{ID: "gemini-compact-test", Provider: "gemini", Attributes: map[string]string{"base_url": "https://gemini.example", "header:Authorization": "Bearer fixture-key"}}
}

func compactGeminiHTTPResponse(req *http.Request, status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}, "X-Test-Upstream": {"retained"}}, Body: io.NopCloser(strings.NewReader(body)), Request: req}
}

func compactGeminiPayload(input string) []byte {
	return []byte(fmt.Sprintf(`{"model":%q,"tools":%s,"input":%s}`, compactGeminiModel, compactGeminiTools, input))
}

func compactGeminiOptions() cliproxyexecutor.Options {
	return cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse, ResponseFormat: sdktranslator.FormatOpenAIResponse}
}

func compactGeminiCompleted(t *testing.T, chunks <-chan cliproxyexecutor.StreamChunk) []byte {
	t.Helper()
	var result []byte
	var doneCount int
	for chunk := range chunks {
		if chunk.Err != nil {
			t.Fatal(chunk.Err)
		}
		for _, line := range bytes.Split(chunk.Payload, []byte("\n")) {
			if !bytes.HasPrefix(line, []byte("data: ")) {
				continue
			}
			data := bytes.TrimPrefix(line, []byte("data: "))
			switch ojson.GetBytes(data, "type").String() {
			case "response.output_item.done":
				if ojson.GetBytes(data, "item.type").String() == "compaction" {
					doneCount++
				}
			case "response.completed":
				result = []byte(ojson.GetBytes(data, "response").Raw)
			}
		}
	}
	if len(result) == 0 || doneCount != 1 {
		t.Fatalf("completed response missing or compaction done count = %d", doneCount)
	}
	return result
}

func compactGeminiItem(t *testing.T, response []byte) string {
	t.Helper()
	items := ojson.GetBytes(response, "output").Array()
	if len(items) != 1 || items[0].Get("type").String() != "compaction" || items[0].Get("encrypted_content").String() == "" {
		t.Fatalf("expected one nonempty compaction item, got %s", response)
	}
	return items[0].Raw
}

func TestGeminiCompactionTrigger(t *testing.T) {
	for _, stream := range []bool{false, true} {
		for _, originalOnly := range []bool{false, true} {
			t.Run(fmt.Sprintf("stream=%t/original=%t", stream, originalOnly), func(t *testing.T) {
				var calls int
				ctx := compactGeminiContext(func(r *http.Request) (*http.Response, error) {
					calls++
					body, errRead := io.ReadAll(r.Body)
					if errRead != nil {
						return nil, errRead
					}
					if r.URL.Path != "/v1beta/models/gemini-3.8-flash:generateContent" || r.Header.Get("Authorization") != "Bearer fixture-key" {
						t.Errorf("unexpected summary route or credential")
					}
					if !bytes.Contains(body, []byte("COBALT-731")) || bytes.Contains(body, []byte("compaction_trigger")) {
						t.Errorf("summary did not preserve conversation or strip trigger")
					}
					if ojson.GetBytes(body, "tools.0.functionDeclarations.0.name").String() != "exec_command" || ojson.GetBytes(body, "toolConfig.functionCallingConfig.mode").String() != "NONE" {
						t.Errorf("historical tool declarations must remain inert: %s", body)
					}
					if ojson.GetBytes(body, "generationConfig.maxOutputTokens").Int() != 2048 {
						t.Errorf("summary did not apply user payload rules")
					}
					return compactGeminiHTTPResponse(r, 200, compactGeminiSummary), nil
				})
				cfg := &config.Config{Payload: config.PayloadConfig{Override: []config.PayloadRule{{Models: []config.PayloadModelRule{{Name: compactGeminiModel, Protocol: "gemini"}}, Params: map[string]any{"generationConfig.maxOutputTokens": 2048}}}}}
				exec := executor.NewGeminiExecutor(cfg)
				payload := compactGeminiPayload(`[{"type":"message","role":"user","content":"Remember COBALT-731."},{"type":"compaction_trigger"}]`)
				req := cliproxyexecutor.Request{Model: compactGeminiModel, Payload: payload}
				opts := compactGeminiOptions()
				opts.Stream = stream
				if originalOnly {
					opts.OriginalRequest = payload
					req.Payload = compactGeminiPayload(`[{"role":"user","content":"working copy"}]`)
				}
				var response []byte
				var headers http.Header
				if stream {
					res, errStream := exec.ExecuteStream(ctx, compactGeminiAuth(), req, opts)
					if errStream != nil {
						t.Fatal(errStream)
					}
					response, headers = compactGeminiCompleted(t, res.Chunks), res.Headers
					if headers.Get("Content-Type") != "text/event-stream" {
						t.Fatal("missing SSE content type")
					}
				} else {
					res, errExecute := exec.Execute(ctx, compactGeminiAuth(), req, opts)
					if errExecute != nil {
						t.Fatal(errExecute)
					}
					response, headers = res.Payload, res.Headers
				}
				compactGeminiItem(t, response)
				if calls != 1 || headers.Get("X-Test-Upstream") != "retained" {
					t.Fatalf("summary calls = %d or upstream headers lost", calls)
				}
				if ojson.GetBytes(response, "usage.input_tokens").Int() != 12 || ojson.GetBytes(response, "usage.input_tokens_details.cached_tokens").Int() != 4 {
					t.Fatal("summary usage lost")
				}
			})
		}
	}
}

func TestGeminiCompactionReplayPreservesToolSignatures(t *testing.T) {
	// A syntactically valid opaque fixture exercises transport preservation, not provider cryptography.
	inner := protowire.AppendTag(nil, 1, protowire.BytesType)
	inner = protowire.AppendBytes(inner, []byte("e24830a7-5cd6-42fe-998b-ee539e72b9c3"))
	outer := protowire.AppendTag(nil, 2, protowire.BytesType)
	signature := base64.StdEncoding.EncodeToString(protowire.AppendBytes(outer, inner))
	var stage int
	ctx := compactGeminiContext(func(r *http.Request) (*http.Response, error) {
		body, errRead := io.ReadAll(r.Body)
		if errRead != nil {
			return nil, errRead
		}
		stage++
		if stage >= 2 && !bytes.Contains(body, []byte("Summary preserves COBALT-731.")) {
			t.Error("capsule summary not replayed")
		}
		if bytes.Contains(body, []byte("cpa-ag-compact-v1:")) {
			t.Error("opaque capsule forwarded upstream")
		}
		if stage == 2 {
			toolReply := fmt.Sprintf(`{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"exec_command","args":{"cmd":"echo COBALT-731"}},"thoughtSignature":%q}]},"finishReason":"STOP"}]}`, signature)
			return compactGeminiHTTPResponse(r, 200, toolReply), nil
		}
		if stage == 3 || stage == 4 {
			var found bool
			for _, content := range ojson.GetBytes(body, "contents").Array() {
				for _, part := range content.Get("parts").Array() {
					if part.Get("functionCall").Exists() {
						found = true
						if part.Get("thoughtSignature").String() != signature {
							t.Error("original function signature was not preserved")
						}
					}
				}
			}
			if !found {
				t.Error("historical function call lost")
			}
		}
		if stage == 4 && ojson.GetBytes(body, "toolConfig.functionCallingConfig.mode").String() != "NONE" {
			t.Error("compaction allowed new tools")
		}
		if stage == 5 {
			return compactGeminiHTTPResponse(r, 200, `{"totalTokens":7}`), nil
		}
		return compactGeminiHTTPResponse(r, 200, compactGeminiSummary), nil
	})
	exec := executor.NewGeminiExecutor(&config.Config{})
	opts := compactGeminiOptions()
	trigger := compactGeminiPayload(`[{"role":"user","content":"Remember COBALT-731."},{"type":"compaction_trigger"}]`)
	first, errFirst := exec.Execute(ctx, compactGeminiAuth(), cliproxyexecutor.Request{Model: compactGeminiModel, Payload: trigger}, opts)
	if errFirst != nil {
		t.Fatal(errFirst)
	}
	capsule := compactGeminiItem(t, first.Payload)
	replay := compactGeminiPayload(`[` + capsule + `,{"role":"user","content":"Read the marker."}]`)
	tool, errTool := exec.Execute(ctx, compactGeminiAuth(), cliproxyexecutor.Request{Model: compactGeminiModel, Payload: replay}, opts)
	if errTool != nil {
		t.Fatal(errTool)
	}
	var items []string
	items = append(items, capsule, `{"role":"user","content":"Read the marker."}`)
	var callID string
	for _, item := range ojson.GetBytes(tool.Payload, "output").Array() {
		items = append(items, item.Raw)
		if item.Get("type").String() == "function_call" {
			callID = item.Get("call_id").String()
		}
	}
	if callID == "" {
		t.Fatal("fixture tool call missing")
	}
	items = append(items, fmt.Sprintf(`{"type":"function_call_output","call_id":%q,"output":"COBALT-731"}`, callID))
	continued := compactGeminiPayload("[" + strings.Join(items, ",") + "]")
	if _, errContinue := exec.Execute(ctx, compactGeminiAuth(), cliproxyexecutor.Request{Model: compactGeminiModel, Payload: continued}, opts); errContinue != nil {
		t.Fatal(errContinue)
	}
	items = append(items, `{"type":"compaction_trigger"}`)
	second, errSecond := exec.Execute(ctx, compactGeminiAuth(), cliproxyexecutor.Request{Model: compactGeminiModel, Payload: compactGeminiPayload("[" + strings.Join(items, ",") + "]")}, opts)
	if errSecond != nil {
		t.Fatal(errSecond)
	}
	secondItem := compactGeminiItem(t, second.Payload)
	restarted := executor.NewGeminiExecutor(&config.Config{})
	countPayload := compactGeminiPayload("[" + secondItem + `,{"role":"user","content":"Count this restored context."}]`)
	if _, errCount := restarted.CountTokens(ctx, compactGeminiAuth(), cliproxyexecutor.Request{Model: compactGeminiModel, Payload: countPayload}, opts); errCount != nil {
		t.Fatal(errCount)
	}
	if stage != 5 {
		t.Fatalf("upstream stages = %d, want 5", stage)
	}
}

func TestGeminiCompactionRejectsInvalidSummaries(t *testing.T) {
	for _, tc := range []struct {
		name, reply string
		status      int
	}{
		{"truncated", `{"candidates":[{"content":{"parts":[{"text":"partial"}]},"finishReason":"MAX_TOKENS"}]}`, 200},
		{"blocked", `{"candidates":[{"content":{"parts":[{"text":"blocked"}]},"finishReason":"SAFETY"}]}`, 200},
		{"whitespace", `{"candidates":[{"content":{"parts":[{"text":"  \n "}]},"finishReason":"STOP"}]}`, 200},
		{"tool only", `{"candidates":[{"content":{"parts":[{"functionCall":{"name":"exec_command","args":{}}}]},"finishReason":"STOP"}]}`, 200},
		{"text and tool", `{"candidates":[{"content":{"parts":[{"text":"summary"},{"functionCall":{"name":"exec_command","args":{}}}]},"finishReason":"STOP"}]}`, 200},
		{"upstream rejection", `{"error":{"message":"fixture rejection"}}`, 400},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", tc.name, stream), func(t *testing.T) {
				ctx := compactGeminiContext(func(r *http.Request) (*http.Response, error) {
					return compactGeminiHTTPResponse(r, tc.status, tc.reply), nil
				})
				exec := executor.NewGeminiExecutor(&config.Config{})
				req := cliproxyexecutor.Request{Model: compactGeminiModel, Payload: compactGeminiPayload(`[{"role":"user","content":"summarize"},{"type":"compaction_trigger"}]`)}
				opts := compactGeminiOptions()
				var err error
				if stream {
					_, err = exec.ExecuteStream(ctx, compactGeminiAuth(), req, opts)
				} else {
					_, err = exec.Execute(ctx, compactGeminiAuth(), req, opts)
				}
				if err == nil {
					t.Fatal("invalid summary returned success")
				}
			})
		}
	}
}

func TestGeminiCompactionBadCapsuleFailsBeforeUpstream(t *testing.T) {
	for _, mode := range []string{"execute", "stream", "count"} {
		t.Run(mode, func(t *testing.T) {
			var calls int
			ctx := compactGeminiContext(func(r *http.Request) (*http.Response, error) {
				calls++
				return compactGeminiHTTPResponse(r, 200, compactGeminiSummary), nil
			})
			exec := executor.NewGeminiExecutor(&config.Config{})
			req := cliproxyexecutor.Request{Model: compactGeminiModel, Payload: compactGeminiPayload(`[{"type":"compaction","encrypted_content":"cpa-ag-compact-v1:broken"},{"role":"user","content":"continue"}]`)}
			opts := compactGeminiOptions()
			var err error
			switch mode {
			case "execute":
				_, err = exec.Execute(ctx, compactGeminiAuth(), req, opts)
			case "stream":
				_, err = exec.ExecuteStream(ctx, compactGeminiAuth(), req, opts)
			case "count":
				_, err = exec.CountTokens(ctx, compactGeminiAuth(), req, opts)
			}
			if err == nil || calls != 0 {
				t.Fatalf("bad capsule error = %v, upstream calls = %d", err, calls)
			}
		})
	}
}

func TestGeminiCompactionPayloadCannotEnableTools(t *testing.T) {
	var calls int
	ctx := compactGeminiContext(func(r *http.Request) (*http.Response, error) {
		calls++
		return compactGeminiHTTPResponse(r, 200, compactGeminiSummary), nil
	})
	cfg := &config.Config{Payload: config.PayloadConfig{Override: []config.PayloadRule{{Models: []config.PayloadModelRule{{Name: compactGeminiModel, Protocol: "gemini"}}, Params: map[string]any{"toolConfig.functionCallingConfig.mode": "ANY"}}}}}
	_, err := executor.NewGeminiExecutor(cfg).Execute(ctx, compactGeminiAuth(), cliproxyexecutor.Request{Model: compactGeminiModel, Payload: compactGeminiPayload(`[{"role":"user","content":"summarize"},{"type":"compaction_trigger"}]`)}, compactGeminiOptions())
	if err == nil || calls != 0 {
		t.Fatalf("unsafe payload error = %v, upstream calls = %d", err, calls)
	}
}

func TestGeminiCompactionCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(compactGeminiContext(func(r *http.Request) (*http.Response, error) { return nil, r.Context().Err() }))
	cancel()
	_, err := executor.NewGeminiExecutor(&config.Config{}).Execute(ctx, compactGeminiAuth(), cliproxyexecutor.Request{Model: compactGeminiModel, Payload: compactGeminiPayload(`[{"role":"user","content":"summarize"},{"type":"compaction_trigger"}]`)}, compactGeminiOptions())
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context cancellation", err)
	}
}

func TestGeminiCompactionHooks(t *testing.T) {
	var calls int
	ctx := compactGeminiContext(func(r *http.Request) (*http.Response, error) {
		calls++
		body, errRead := io.ReadAll(r.Body)
		if errRead != nil {
			return nil, errRead
		}
		if !bytes.Contains(body, []byte("Recovered plugin summary")) {
			t.Error("plugin capsule did not expand")
		}
		return compactGeminiHTTPResponse(r, 200, compactGeminiSummary), nil
	})
	opts := compactGeminiOptions()
	opts.CompactionHooks = &cliproxyexecutor.CompactionHooks{
		Compact: func(_ context.Context, req cliproxyexecutor.CompactionHookRequest) cliproxyexecutor.CompactionHookResponse {
			if req.Provider != "gemini" {
				t.Error("wrong hook provider")
			}
			return cliproxyexecutor.CompactionHookResponse{Handled: true, Summary: "Plugin summary"}
		},
		Seal: func(_ context.Context, req cliproxyexecutor.CompactionSealHookRequest) cliproxyexecutor.CompactionSealHookResponse {
			if req.Summary != "Plugin summary" {
				t.Error("wrong hook summary")
			}
			return cliproxyexecutor.CompactionSealHookResponse{Handled: true, EncryptedContent: "plugin-gemini-capsule", ResponseID: "resp-plugin", ItemID: "cmp-plugin"}
		},
		Expand: func(_ context.Context, req cliproxyexecutor.CompactionExpandHookRequest) cliproxyexecutor.CompactionExpandHookResponse {
			if req.EncryptedContent == "plugin-gemini-capsule" {
				return cliproxyexecutor.CompactionExpandHookResponse{Handled: true, Summary: "Recovered plugin summary"}
			}
			return cliproxyexecutor.CompactionExpandHookResponse{}
		},
	}
	exec := executor.NewGeminiExecutor(&config.Config{})
	request := cliproxyexecutor.Request{Model: compactGeminiModel, Payload: compactGeminiPayload(`[{"role":"user","content":"summarize"},{"type":"compaction_trigger"}]`)}
	res, errExecute := exec.Execute(ctx, compactGeminiAuth(), request, opts)
	if errExecute != nil {
		t.Fatal(errExecute)
	}
	item := compactGeminiItem(t, res.Payload)
	if calls != 0 || ojson.GetBytes(res.Payload, "id").String() != "resp-plugin" || ojson.GetBytes(res.Payload, "output.0.id").String() != "cmp-plugin" {
		t.Fatal("hook takeover or custom IDs lost")
	}
	request.Payload = compactGeminiPayload("[" + item + `,{"role":"user","content":"continue"}]`)
	if _, errReplay := exec.Execute(ctx, compactGeminiAuth(), request, opts); errReplay != nil {
		t.Fatal(errReplay)
	}
	if calls != 1 {
		t.Fatal("plugin replay made unexpected upstream calls")
	}
	opts.CompactionHooks.Compact = func(context.Context, cliproxyexecutor.CompactionHookRequest) cliproxyexecutor.CompactionHookResponse {
		return cliproxyexecutor.CompactionHookResponse{Handled: true, Reject: true, RejectStatusCode: 422, RejectMessage: "fixture rejected"}
	}
	request.Payload = compactGeminiPayload(`[{"role":"user","content":"summarize"},{"type":"compaction_trigger"}]`)
	if _, errReject := exec.Execute(ctx, compactGeminiAuth(), request, opts); errReject == nil || calls != 1 {
		t.Fatal("hook rejection was ignored")
	}
}

func TestGeminiCompactionScope(t *testing.T) {
	var calls int
	ctx := compactGeminiContext(func(r *http.Request) (*http.Response, error) {
		calls++
		return compactGeminiHTTPResponse(r, 200, compactGeminiSummary), nil
	})
	exec := executor.NewGeminiExecutor(&config.Config{})
	req := cliproxyexecutor.Request{Model: compactGeminiModel, Payload: []byte(`{"contents":[{"role":"user","parts":[{"text":"native request"}]}],"input":[{"type":"compaction_trigger"}]}`)}
	res, errNative := exec.Execute(ctx, compactGeminiAuth(), req, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatGemini})
	if errNative != nil || calls != 1 || ojson.GetBytes(res.Payload, "candidates.0.content.parts.0.text").String() != "Summary preserves COBALT-731." {
		t.Fatal("native Gemini traffic changed")
	}
	opts := compactGeminiOptions()
	opts.Alt = "responses/compact"
	if _, errLegacy := exec.Execute(ctx, compactGeminiAuth(), req, opts); errLegacy == nil || calls != 1 {
		t.Fatal("standalone compact behavior changed")
	}
}
