package executor

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func newNativeResponsesTestExecutor(t *testing.T, handler http.HandlerFunc) (*OpenAICompatExecutor, *cliproxyauth.Auth) {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	cfg := &config.Config{OpenAICompatibility: []config.OpenAICompatibility{{
		Name: "platform",
		Models: []config.OpenAICompatibilityModel{
			{Name: "native-model", Alias: "mobile", NativeResponses: true, UseMaxCompletionTokens: true},
			{Name: "legacy-model"},
		},
	}}}
	auth := &cliproxyauth.Auth{
		Provider: "openai-compatible-platform",
		Attributes: map[string]string{
			"base_url":    server.URL + "/v1",
			"api_key":     "fixture-key",
			"compat_name": "platform",
		},
	}
	return NewOpenAICompatExecutor(auth.Provider, cfg), auth
}

const nativeResponsesReply = `{"id":"resp_1","object":"response","status":"completed",
	"output":[{"type":"function_call","id":"fc_2","call_id":"call_2","name":"lookup","arguments":"{}"}],
	"usage":{"input_tokens":5,"output_tokens":3,"total_tokens":8}}`

func TestOpenAICompatExecutorNativeResponses(t *testing.T) {
	payload := []byte(`{
		"model":"mobile","store":false,"stream":true,"max_output_tokens":2048,
		"instructions":"Use the tools","prompt_cache_key":"client-session",
		"reasoning":{"effort":"xhigh","summary":"auto"},
		"include":["reasoning.encrypted_content"],
		"input":[
			{"role":"user","content":[{"type":"input_text","text":"Check both records"}]},
			{"type":"reasoning","id":"rs_1","summary":[],"encrypted_content":"opaque-reasoning"},
			{"type":"function_call","call_id":"call_1","name":"lookup","arguments":"{}"},
			{"type":"function_call_output","call_id":"call_1","output":[{"type":"input_text","text":"first record"}]}
		],
		"tools":[{"type":"function","name":"lookup","strict":false,"parameters":{"type":"object","properties":{}}}],
		"tool_choice":"auto"
	}`)
	exec, auth := newNativeResponsesTestExecutor(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/responses" {
			t.Errorf("upstream = %s %s, want POST /v1/responses", r.Method, r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer fixture-key" || r.Header.Get("Originator") != "" {
			t.Error("expected ordinary OpenAI-compatible API key headers")
		}
		body, errRead := io.ReadAll(r.Body)
		if errRead != nil {
			t.Errorf("read upstream: %v", errRead)
		}
		if got := ojson.GetBytes(body, "model").String(); got != "native-model" {
			t.Errorf("upstream model = %q, want resolved model", got)
		}
		if ojson.GetBytes(body, "stream").Type != ojson.False {
			t.Errorf("Execute should disable streaming: %s", body)
		}
		for _, path := range []string{"input", "tools", "tool_choice", "reasoning", "max_output_tokens", "include", "store", "instructions", "prompt_cache_key"} {
			if !reflect.DeepEqual(ojson.GetBytes(body, path).Value(), ojson.GetBytes(payload, path).Value()) {
				t.Errorf("unexpected change to %s: %s", path, body)
			}
		}
		for _, path := range []string{"messages", "reasoning_effort", "max_tokens", "max_completion_tokens", "stream_options"} {
			if ojson.GetBytes(body, path).Exists() {
				t.Errorf("unexpected chat field %s: %s", path, body)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Request-Id", "req_1")
		_, _ = io.WriteString(w, nativeResponsesReply)
	})
	resp, err := exec.Execute(t.Context(), auth, cliproxyexecutor.Request{
		Model: "native-model", Payload: payload,
	}, cliproxyexecutor.Options{
		SourceFormat:    translator.FormatOpenAIResponse,
		OriginalRequest: payload,
		Metadata:        map[string]any{cliproxyexecutor.RequestedModelMetadataKey: "mobile"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Headers.Get("X-Request-Id") != "req_1" || ojson.GetBytes(resp.Payload, "id").String() != "resp_1" ||
		ojson.GetBytes(resp.Payload, "usage.total_tokens").Int() != 8 ||
		!reflect.DeepEqual(ojson.GetBytes(resp.Payload, "output").Value(), ojson.Get(nativeResponsesReply, "output").Value()) {
		t.Fatalf("lost native response headers, tool call or usage: %s", resp.Payload)
	}
}

const nativeResponsesCreated = "event: response.created\ndata: " + `{"type":"response.created","response":{"id":"resp_1","status":"in_progress","output":[]}}` + "\n\n"
const nativeResponsesCompleted = "event: response.completed\ndata: " + `{"type":"response.completed","response":{"id":"resp_1","status":"completed","output":[{"type":"function_call","id":"fc_2","call_id":"call_2","name":"lookup","arguments":"{}"}],"usage":{"input_tokens":5,"output_tokens":3,"total_tokens":8}}}` + "\n\n"

func TestOpenAICompatExecutorNativeResponsesStream(t *testing.T) {
	const frames = nativeResponsesCreated +
		"event: response.output_item.added\ndata: " + `{"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","id":"fc_2","call_id":"call_2","name":"lookup","arguments":""}}` + "\n\n" +
		"event: response.function_call_arguments.delta\ndata: " + `{"type":"response.function_call_arguments.delta","item_id":"fc_2","output_index":0,"delta":"{}"}` + "\n\n" +
		"event: response.function_call_arguments.done\ndata: " + `{"type":"response.function_call_arguments.done","item_id":"fc_2","output_index":0,"arguments":"{}"}` + "\n\n" +
		"event: response.output_item.done\ndata: " + `{"type":"response.output_item.done","output_index":0,"item":{"type":"function_call","id":"fc_2","call_id":"call_2","name":"lookup","arguments":"{}"}}` + "\n\n" +
		nativeResponsesCompleted
	exec, auth := newNativeResponsesTestExecutor(t, func(w http.ResponseWriter, r *http.Request) {
		body, errRead := io.ReadAll(r.Body)
		if errRead != nil {
			t.Errorf("read request: %v", errRead)
		}
		if r.URL.Path != "/v1/responses" || !ojson.GetBytes(body, "stream").Bool() ||
			ojson.GetBytes(body, "stream_options.include_usage").Exists() || ojson.GetBytes(body, "tools.0.name").String() != "lookup" {
			t.Errorf("unexpected upstream stream %s: %s", r.URL.Path, body)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, frames)
	})
	payload := []byte(`{"model":"native-model","input":"check","tools":[{"type":"function","name":"lookup","parameters":{"type":"object"}}]}`)
	ctx, capture := captureUpstreamUsage(t)
	result, err := exec.ExecuteStream(ctx, auth, cliproxyexecutor.Request{Model: "native-model", Payload: payload}, cliproxyexecutor.Options{
		SourceFormat: translator.FormatOpenAIResponse, ResponseFormat: translator.FormatOpenAIResponse, Stream: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	for chunk := range result.Chunks {
		if chunk.Err != nil {
			t.Errorf("stream: %v", chunk.Err)
		}
		buf.Write(chunk.Payload)
	}
	raw := buf.String()
	names, data := parseCompatResponsesSSE(t, raw)
	want, _ := parseCompatResponsesSSE(t, frames)
	if !slices.Equal(names, want) || strings.Count(raw, "event: response.") != len(want) || strings.Contains(raw, "[DONE]") {
		t.Fatalf("unexpected native event stream: %q", raw)
	}
	if data[2].Get("delta").String() != "{}" || data[4].Get("item.call_id").String() != "call_2" ||
		data[5].Get("response.output.0.arguments").String() != "{}" || data[5].Get("response.usage.total_tokens").Int() != 8 {
		t.Fatalf("missing function arguments, call ID or usage: %s", raw)
	}
	if rec := capture.await(t); rec.Detail.TotalTokens != 8 || rec.Detail.InputTokens != 5 || rec.Detail.OutputTokens != 3 {
		t.Fatalf("unexpected Responses usage: %+v", rec.Detail)
	}
}

func TestOpenAICompatExecutorNativeResponsesPayloadRules(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			exec, auth := newNativeResponsesTestExecutor(t, func(w http.ResponseWriter, r *http.Request) {
				body, errRead := io.ReadAll(r.Body)
				if errRead != nil {
					t.Errorf("read request: %v", errRead)
				}
				if r.URL.Path != "/v1/responses" || ojson.GetBytes(body, "model").String() != "final-model" ||
					ojson.GetBytes(body, "reasoning.effort").String() != "low" || ojson.GetBytes(body, "max_output_tokens").Exists() ||
					ojson.GetBytes(body, "prompt_cache_key").Exists() || ojson.GetBytes(body, "input").String() != "check!" {
					t.Errorf("payload rules must win exactly once on %s: %s", r.URL.Path, body)
				}
				if stream {
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = io.WriteString(w, nativeResponsesCreated+nativeResponsesCompleted)
				} else {
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, nativeResponsesReply)
				}
			})
			exec.cfg.OpenAICompatibility[0].SupportPromptCacheKey = true
			models := []config.PayloadModelRule{{Name: "native-model", FromProtocol: "responses"}}
			exec.cfg.Payload = config.PayloadConfig{
				Override: []config.PayloadRule{{Models: models, Params: map[string]any{"model": "final-model", "reasoning.effort": "low"}}},
				Filter:   []config.PayloadFilterRule{{Models: models, Params: []string{"max_output_tokens", "prompt_cache_key"}}},
				Replace: []config.PayloadReplaceRule{{
					Models: models, Target: config.PayloadReplaceTarget{Role: "user", All: true},
					Replacements: []config.PayloadReplacement{{"check": "check!"}},
				}},
			}
			doc := ojson.NewDocString(`{"model":"mobile","input":"check","prompt_cache_key":"initial","max_output_tokens":256,"reasoning":{"effort":"high"}}`)
			if err := doc.Set("stream", stream); err != nil {
				t.Fatal(err)
			}
			req := cliproxyexecutor.Request{Model: "native-model", Payload: doc.Bytes()}
			opts := cliproxyexecutor.Options{SourceFormat: translator.FormatOpenAIResponse, Stream: stream}
			if !stream {
				if _, err := exec.Execute(t.Context(), auth, req, opts); err != nil {
					t.Fatal(err)
				}
				return
			}
			result, err := exec.ExecuteStream(t.Context(), auth, req, opts)
			if err != nil {
				t.Fatal(err)
			}
			for chunk := range result.Chunks {
				if chunk.Err != nil {
					t.Errorf("stream: %v", chunk.Err)
				}
			}
		})
	}
}

func TestOpenAICompatExecutorNativeResponsesRouting(t *testing.T) {
	for _, tc := range []struct {
		name, model    string
		source, target translator.Format
	}{
		{"unconfigured model", "other-model", translator.FormatOpenAIResponse, ""},
		{"default disabled", "legacy-model", translator.FormatOpenAIResponse, ""},
		{"chat request", "native-model", translator.FormatOpenAI, ""},
		{"chat response requested", "native-model", translator.FormatOpenAIResponse, translator.FormatOpenAI},
		{"translated chat input", "native-model", translator.FormatOpenAI, translator.FormatOpenAIResponse},
	} {
		t.Run(tc.name, func(t *testing.T) {
			exec, auth := newNativeResponsesTestExecutor(t, func(w http.ResponseWriter, r *http.Request) {
				body, errRead := io.ReadAll(r.Body)
				if errRead != nil {
					t.Errorf("read request: %v", errRead)
				}
				if r.URL.Path != "/v1/chat/completions" || ojson.GetBytes(body, "messages.0.content").String() != "hi" {
					t.Errorf("expected normal chat request, got %s: %s", r.URL.Path, body)
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"id":"chatcmpl_1","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)
			})
			payload := []byte(`{"input":[{"role":"user","content":"hi"}]}`)
			if tc.source == translator.FormatOpenAI {
				payload = []byte(`{"messages":[{"role":"user","content":"hi"}]}`)
			}
			_, err := exec.Execute(t.Context(), auth, cliproxyexecutor.Request{Model: tc.model, Payload: payload}, cliproxyexecutor.Options{
				SourceFormat: tc.source, ResponseFormat: tc.target,
			})
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestOpenAICompatExecutorNativeResponsesStreamFailure(t *testing.T) {
	for _, tc := range []struct{ name, frames, wantError string }{
		{"truncated", nativeResponsesCreated, "closed before"},
		{"sentinel only", nativeResponsesCreated + "data: [DONE]\n\n", "closed before"},
		{"invalid data", "data: {\"type\":\n\n", "incomplete SSE"},
		{"error", "event: error\ndata: " + `{"type":"error","code":"invalid_request_error","message":"bad request"}` + "\n\n", "bad request"},
		{"failed", nativeResponsesCreated + "event: response.failed\ndata: " + `{"type":"response.failed","response":{"status":"failed","error":{"message":"upstream failure"}}}` + "\n\n", "upstream failure"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			exec, auth := newNativeResponsesTestExecutor(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, tc.frames)
			})
			req := cliproxyexecutor.Request{Model: "native-model", Payload: []byte(`{"model":"native-model","stream":true,"input":"check"}`)}
			result, err := exec.ExecuteStream(t.Context(), auth, req, cliproxyexecutor.Options{SourceFormat: translator.FormatOpenAIResponse, Stream: true})
			if err == nil {
				for chunk := range result.Chunks {
					if chunk.Err != nil {
						err = chunk.Err
					}
					if bytes.Contains(chunk.Payload, []byte("response.completed")) {
						t.Errorf("invented success after %s", tc.name)
					}
				}
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantError) {
				t.Errorf("stream error = %v, want failure containing %q", err, tc.wantError)
			}
		})
	}
}

func TestOpenAICompatExecutorNativeResponsesModelSelection(t *testing.T) {
	for _, tc := range []struct {
		requested, upstream, path string
	}{
		{"team/mobile(high)", "shared(high)", "/v1/responses"},
		{"team/desktop", "shared", "/v1/chat/completions"},
		{"team/shared", "shared", "/v1/chat/completions"},
		{"team/mobile", "pool-member", "/v1/chat/completions"},
	} {
		t.Run(tc.requested, func(t *testing.T) {
			exec, auth := newNativeResponsesTestExecutor(t, func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				if r.URL.Path != tc.path {
					t.Errorf("route %s -> %s used %s, want %s", tc.requested, tc.upstream, r.URL.Path, tc.path)
				}
				if tc.path == "/v1/responses" {
					if ojson.GetBytes(body, "model").String() != "shared" || ojson.GetBytes(body, "reasoning.effort").String() != "high" {
						t.Errorf("resolved model or thinking suffix lost: %s", body)
					}
					_, _ = io.WriteString(w, nativeResponsesReply)
					return
				}
				_, _ = io.WriteString(w, `{"id":"chatcmpl_1","choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)
			})
			auth.Prefix = "team"
			exec.cfg.OpenAICompatibility[0].Models = []config.OpenAICompatibilityModel{
				{Name: "shared", Alias: "mobile", NativeResponses: true},
				{Name: "shared", Alias: "desktop"},
				{Name: "shared"},
				{Name: "pool-member", Alias: "mobile"},
			}
			_, err := exec.Execute(t.Context(), auth, cliproxyexecutor.Request{
				Model: tc.upstream, Payload: []byte(`{"input":"hi","reasoning":{"effort":"low"}}`),
			}, cliproxyexecutor.Options{
				SourceFormat: translator.FormatOpenAIResponse,
				Metadata:     map[string]any{cliproxyexecutor.RequestedModelMetadataKey: tc.requested},
			})
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestOpenAICompatExecutorNativeResponsesTerminal(t *testing.T) {
	const incomplete = `{"id":"resp_1","object":"response","status":"incomplete","incomplete_details":{"reason":"content_filter"},"error":{"code":"refusal","message":"filtered"},"output":[]}`
	for _, status := range []string{"incomplete", "completed"} {
		t.Run(status, func(t *testing.T) {
			reply := nativeResponsesReply
			if status == "incomplete" {
				reply = incomplete
			}
			exec, auth := newNativeResponsesTestExecutor(t, func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				if !ojson.GetBytes(body, "stream").Bool() {
					_, _ = io.WriteString(w, reply)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "data: {\"type\":\"response.created\",\"response\":{\"metadata\":{\"type\":\"response.completed\"}}}\r\n\r\n")
				_, _ = fmt.Fprintf(w, "event: response.%s\r\ndata: {\"type\" : \"response.%s\",\r\ndata: \"response\": %s}\r\n\r\n",
					status, status, strings.ReplaceAll(reply, "\n", ""))
				_, _ = io.WriteString(w, "event: error\ndata: {\"type\":\"error\",\"message\":\"after terminal\"}\n\n")
			})
			req := cliproxyexecutor.Request{Model: "native-model", Payload: []byte(`{"input":"hello"}`)}
			opts := cliproxyexecutor.Options{SourceFormat: translator.FormatOpenAIResponse}
			resp, err := exec.Execute(t.Context(), auth, req, opts)
			if err != nil || resp.Incomplete != (status == "incomplete") || string(resp.Payload) != reply {
				t.Fatalf("non-stream status=%s: %s, err=%v", status, resp.Payload, err)
			}
			result, err := exec.ExecuteStream(t.Context(), auth, req, opts)
			if err != nil {
				t.Fatal(err)
			}
			var chunks []cliproxyexecutor.StreamChunk
			for chunk := range result.Chunks {
				if chunk.Err != nil {
					t.Fatal(chunk.Err)
				}
				chunks = append(chunks, chunk)
			}
			if len(chunks) != 2 || chunks[0].Incomplete || chunks[1].Incomplete != (status == "incomplete") {
				t.Fatalf("unexpected terminal chunks: %+v", chunks)
			}
			names, data := parseCompatResponsesSSE(t, string(chunks[1].Payload))
			if len(data) != 1 || names[0] != "response."+status || !reflect.DeepEqual(data[0].Get("response").Value(), ojson.Parse(reply).Value()) {
				t.Fatalf("corrupt multiline terminal: %s", chunks[1].Payload)
			}
		})
	}
}

func TestOpenAICompatExecutorNativeResponsesCompaction(t *testing.T) {
	for _, alt := range []string{"", "responses/compact"} {
		exec, auth := newNativeResponsesTestExecutor(t, func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			want := "/v1/responses"
			if alt != "" {
				want += "/compact"
				if ojson.GetBytes(body, "stream").Exists() {
					t.Errorf("compact request must omit stream: %s", body)
				}
			}
			if r.URL.Path != want || ojson.GetBytes(body, "input.0.encrypted_content").String() != "opaque" {
				t.Errorf("unexpected compaction request %s: %s", r.URL.Path, body)
			}
			_, _ = io.WriteString(w, nativeResponsesReply)
		})
		_, err := exec.Execute(t.Context(), auth, cliproxyexecutor.Request{
			Model: "native-model", Payload: []byte(`{"input":[{"type":"compaction","encrypted_content":"opaque"}],"stream":false}`),
		}, cliproxyexecutor.Options{SourceFormat: translator.FormatOpenAIResponse, Alt: alt})
		if err != nil {
			t.Fatal(err)
		}
	}
}

func TestOpenAICompatExecutorNativeResponsesNoFallback(t *testing.T) {
	for _, code := range []int{http.StatusBadRequest, http.StatusOK} {
		var calls atomic.Int32
		exec, auth := newNativeResponsesTestExecutor(t, func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			if r.URL.Path != "/v1/responses" {
				t.Errorf("unexpected fallback to %s", r.URL.Path)
			}
			w.WriteHeader(code)
			_, _ = io.WriteString(w, `{"status":"failed","error":{"message":"invalid tool"}}`)
		})
		_, err := exec.Execute(t.Context(), auth, cliproxyexecutor.Request{Model: "native-model", Payload: []byte(`{"input":"test"}`)},
			cliproxyexecutor.Options{SourceFormat: translator.FormatOpenAIResponse})
		if calls.Load() != 1 || err == nil || !strings.Contains(err.Error(), "invalid tool") {
			t.Fatalf("HTTP %d: calls=%d, err=%v", code, calls.Load(), err)
		}
	}
}

func runNativeResponsesManager(t *testing.T, exec *OpenAICompatExecutor, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) cliproxyexecutor.RequestAfterAuthInterceptRequest {
	t.Helper()
	auth.ID, auth.Status = t.Name(), cliproxyauth.StatusActive
	compat := &exec.cfg.OpenAICompatibility[0]
	compat.BaseURL = auth.Attributes["base_url"]
	compat.APIKeyEntries = []config.OpenAICompatibilityAPIKey{{APIKey: auth.Attributes["api_key"]}}
	manager := cliproxyauth.NewManager(nil, nil, nil)
	manager.SetConfig(exec.cfg)
	manager.RegisterExecutor(exec)
	registry.GetGlobalRegistry().RegisterClient(auth.ID, auth.Provider, []*registry.ModelInfo{{ID: req.Model}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(auth.ID) })
	if _, err := manager.Register(t.Context(), auth); err != nil {
		t.Fatal(err)
	}
	var intercepted cliproxyexecutor.RequestAfterAuthInterceptRequest
	opts.RequestAfterAuthInterceptor = func(_ context.Context, r cliproxyexecutor.RequestAfterAuthInterceptRequest) cliproxyexecutor.RequestAfterAuthInterceptResponse {
		intercepted = r
		return cliproxyexecutor.RequestAfterAuthInterceptResponse{}
	}
	providers := []string{auth.Provider}
	if opts.Stream {
		result, err := manager.ExecuteStream(t.Context(), providers, req, opts)
		if err != nil {
			t.Fatal(err)
		}
		for chunk := range result.Chunks {
			if chunk.Err != nil {
				t.Fatal(chunk.Err)
			}
		}
	} else if _, err := manager.Execute(t.Context(), providers, req, opts); err != nil {
		t.Fatal(err)
	}
	return intercepted
}

func TestOpenAICompatExecutorNativeResponsesAfterAuth(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			exec, auth := newNativeResponsesTestExecutor(t, func(w http.ResponseWriter, r *http.Request) {
				body, errRead := io.ReadAll(r.Body)
				if errRead != nil {
					t.Error(errRead)
				}
				if r.URL.Path != "/v1/responses" || ojson.GetBytes(body, "model").String() != "native-model" {
					t.Errorf("unexpected upstream route %s: %s", r.URL.Path, body)
				}
				if ojson.GetBytes(body, "input.#").Int() != 1 || ojson.GetBytes(body, "input.0.content").String() != "hello" ||
					ojson.GetBytes(body, "reasoning.effort").String() != "xhigh" || ojson.GetBytes(body, "reasoning.summary").String() != "auto" {
					t.Errorf("expected the last effort update without control items: %s", body)
				}
				if stream {
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = io.WriteString(w, nativeResponsesCreated+nativeResponsesCompleted)
				} else {
					_, _ = io.WriteString(w, nativeResponsesReply)
				}
			})
			req := cliproxyexecutor.Request{Model: "mobile", Payload: []byte(`{
				"model":"mobile","reasoning":{"effort":"low","summary":"auto"},
				"input":[{"type":"configuration_update","reasoning":{"effort":"medium"}},
				         {"role":"user","content":"hello"},
				         {"type":"configuration_update","reasoning":{"effort":"xhigh"}}]
			}`)}
			opts := cliproxyexecutor.Options{
				SourceFormat: translator.FormatOpenAIResponse, Stream: stream,
			}
			if got := runNativeResponsesManager(t, exec, auth, req, opts).ToFormat; got != translator.FormatOpenAIResponse {
				t.Errorf("after-auth format = %q, want Responses", got)
			}
		})
	}
}

func TestOpenAICompatExecutorNativeResponsesRoutedAlias(t *testing.T) {
	for _, native := range []bool{true, false} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("native=%t/stream=%t", native, stream), func(t *testing.T) {
				path, format := "/v1/chat/completions", translator.FormatOpenAI
				if native {
					path, format = "/v1/responses", translator.FormatOpenAIResponse
				}
				exec, auth := newNativeResponsesTestExecutor(t, func(w http.ResponseWriter, r *http.Request) {
					body, _ := io.ReadAll(r.Body)
					if r.URL.Path != path || ojson.GetBytes(body, "model").String() != "shared" {
						t.Errorf("upstream = %s %s, want %s for shared", r.URL.Path, body, path)
					}
					if stream {
						w.Header().Set("Content-Type", "text/event-stream")
					}
					switch {
					case r.URL.Path == "/v1/responses" && stream:
						_, _ = io.WriteString(w, nativeResponsesCreated+nativeResponsesCompleted)
					case r.URL.Path == "/v1/responses":
						_, _ = io.WriteString(w, nativeResponsesReply)
					case stream:
						_, _ = io.WriteString(w, `data: {"id":"chatcmpl_1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`+"\n\ndata: [DONE]\n\n")
					default:
						_, _ = io.WriteString(w, `{"id":"chatcmpl_1","choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)
					}
				})
				exec.cfg.OpenAICompatibility[0].Models = []config.OpenAICompatibilityModel{
					{Name: "shared", Alias: "desktop", NativeResponses: !native},
					{Name: "shared", Alias: "mobile", NativeResponses: native},
				}
				// The model router selected mobile while the caller's model stays in metadata.
				req := cliproxyexecutor.Request{Model: "mobile", Payload: []byte(`{"model":"public-model","input":"hi"}`)}
				opts := cliproxyexecutor.Options{
					Stream: stream, SourceFormat: translator.FormatOpenAIResponse,
					Metadata: map[string]any{cliproxyexecutor.RequestedModelMetadataKey: "public-model"},
				}
				got := runNativeResponsesManager(t, exec, auth, req, opts)
				if got.ToFormat != format || got.RequestedModel != "public-model" || got.Model != "shared" {
					t.Errorf("after auth: format=%s requested=%s upstream=%s", got.ToFormat, got.RequestedModel, got.Model)
				}
			})
		}
	}
}

func TestOpenAICompatExecutorNativeResponsesCompatInput(t *testing.T) {
	const payload = `{"model":"mobile","input":[{"type":"agent_message","author":"sender","recipient":"worker",
		"internal_chat_message_metadata_passthrough":{"turn_id":"private"},"content":[{"type":"input_text","text":"hello"}]},
		{"type":"function_call","call_id":"call_1","name":"lookup","arguments":"{}"},
		{"type":"function_call_output","call_id":"call_1","output":"result"}]}`
	for _, compat := range []bool{false, true} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("compat=%t/stream=%t", compat, stream), func(t *testing.T) {
				exec, auth := newNativeResponsesTestExecutor(t, func(w http.ResponseWriter, r *http.Request) {
					body, _ := io.ReadAll(r.Body)
					item := ojson.GetBytes(body, "input.0")
					if r.URL.Path != "/v1/responses" || ojson.GetBytes(body, "input.2.call_id").String() != "call_1" {
						t.Errorf("unexpected request %s: %s", r.URL.Path, body)
					}
					if compat {
						if item.Get("type").String() != "message" || item.Get("role").String() != "user" ||
							item.Get("content.0.text").String() != "hello" || item.Get("author").Exists() ||
							item.Get("recipient").Exists() || item.Get("internal_chat_message_metadata_passthrough").Exists() {
							t.Errorf("expected portable user message, got %s", item.Raw)
						}
					} else if item.Raw != ojson.Get(payload, "input.0").Raw {
						t.Errorf("compatibility disabled, item changed: %s", item.Raw)
					}
					if stream {
						w.Header().Set("Content-Type", "text/event-stream")
						_, _ = io.WriteString(w, nativeResponsesCreated+nativeResponsesCompleted)
					} else {
						_, _ = io.WriteString(w, nativeResponsesReply)
					}
				})
				exec.cfg.OpenAICompatibility[0].Models[0].IsCompat = compat
				req := cliproxyexecutor.Request{Model: "mobile", Payload: []byte(payload)}
				opts := cliproxyexecutor.Options{SourceFormat: translator.FormatOpenAIResponse, Stream: stream}
				runNativeResponsesManager(t, exec, auth, req, opts)
			})
		}
	}
}

func TestOpenAICompatExecutorNativeResponsesFailureUsage(t *testing.T) {
	for _, tc := range []struct{ name, errorField string }{
		{"failed status", `null`},
		{"error payload", `{"message":"failed after using tools"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, capture := captureUpstreamUsage(t)
			exec, auth := newNativeResponsesTestExecutor(t, func(w http.ResponseWriter, r *http.Request) {
				_, _ = fmt.Fprintf(w, `{"object":"response","status":"failed","error":%s,
					"output":[{"type":"function_call","call_id":"call_1","name":"lookup","arguments":"{}"}],
					"usage":{"input_tokens":8,"output_tokens":5,"total_tokens":13}}`, tc.errorField)
			})
			req := cliproxyexecutor.Request{Model: "native-model", Payload: []byte(`{"input":"hello"}`)}
			if _, err := exec.Execute(ctx, auth, req, cliproxyexecutor.Options{SourceFormat: translator.FormatOpenAIResponse}); err == nil {
				t.Fatal("failed response reported as success")
			}
			record := capture.await(t)
			detail := record.Detail
			if !record.Failed || detail.InputTokens != 8 || detail.OutputTokens != 5 || detail.TotalTokens != 13 ||
				detail.ToolUsageDetails == nil || detail.ToolUsageDetails.ToolCallsRequested == nil || *detail.ToolUsageDetails.ToolCallsRequested != 1 {
				t.Fatalf("failed=%v input=%d output=%d total=%d tools=%+v", record.Failed, detail.InputTokens, detail.OutputTokens, detail.TotalTokens, detail.ToolUsageDetails)
			}
		})
	}
}

func TestOpenAICompatExecutorNativeResponsesFormatPerAttempt(t *testing.T) {
	exec := NewOpenAICompatExecutor("openai-compatibility", &config.Config{OpenAICompatibility: []config.OpenAICompatibility{
		{Name: "platform", Models: []config.OpenAICompatibilityModel{{Name: "native-model", Alias: "mobile", NativeResponses: true}}},
		{Name: "other", Models: []config.OpenAICompatibilityModel{{Name: "native-model", Alias: "mobile"}}},
	}})
	auth := &cliproxyauth.Auth{Attributes: map[string]string{"compat_name": "platform"}}
	other := &cliproxyauth.Auth{Attributes: map[string]string{"compat_name": "other"}}
	req := cliproxyexecutor.Request{Model: "native-model"}
	opts := cliproxyexecutor.Options{
		SourceFormat: translator.FormatOpenAIResponse,
		Metadata:     map[string]any{cliproxyexecutor.RequestedModelMetadataKey: "mobile"},
	}
	for _, tc := range []struct {
		name         string
		credential   *cliproxyauth.Auth
		countOnly    bool
		output, want translator.Format
	}{
		{"native", auth, false, "", translator.FormatOpenAIResponse},
		{"other credential", other, false, "", translator.FormatOpenAI},
		{"count", auth, true, "", translator.FormatOpenAI},
		{"mixed", auth, false, translator.FormatOpenAI, translator.FormatOpenAI},
	} {
		t.Run(tc.name, func(t *testing.T) {
			attempt := opts
			attempt.ResponseFormat = tc.output
			planned, err := exec.PlanRequestRoute(t.Context(), tc.credential, req, attempt, tc.countOnly)
			if err != nil {
				t.Fatal(err)
			}
			if got := exec.RequestToFormat(req, planned); got != tc.want {
				t.Errorf("format = %q, want %q", got, tc.want)
			}
			if len(opts.Metadata) != 1 {
				t.Error("route planning mutated caller metadata")
			}
		})
	}
}
