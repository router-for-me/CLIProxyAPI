package executor

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

const (
	claudeCompactionSummaryPrompt = "Please provide a concise and comprehensive summary"
	claudeCompactionSummaryText   = "Sealed summary of the build."
)

func TestClaudeCompactionSummaryFormats_Issue9465(t *testing.T) {
	for _, tc := range []struct {
		name  string
		reply string
	}{
		{"claude without stop_reason", `{"id":"msg_1","model":"claude-opus-5-6","type":"message","role":"assistant","content":[{"type":"text","text":"Summary."}]}`},
		{"openai chat", `{"choices":[{"message":{"role":"assistant","content":"Summary."},"finish_reason":"stop"}]}`},
		{"openai responses", `{"status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"Summary."}]}]}`},
		{"gemini", `{"candidates":[{"content":{"parts":[{"text":"Summary."}]},"finishReason":"STOP"}]}`},
		{"claude empty stop_reason", `{"content":[{"type":"text","text":"Summary."}],"stop_reason":""}`},
		{"chat without finish_reason", `{"choices":[{"message":{"content":"Summary."}}]}`},
		{"responses without status", `{"output":[{"type":"reasoning"},{"type":"message","content":"Summary."}]}`},
		{"gemini without finishReason", `{"candidates":[{"content":{"parts":[{"thought":true,"text":"Thought."},{"text":"Summary."}]}}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, tc.reply)
			}))
			defer server.Close()

			auth := &cliproxyauth.Auth{Attributes: map[string]string{"api_key": "test-key", "base_url": server.URL}}
			resp, _, errRun := runCompactionMode(t.Context(), NewClaudeExecutor(&config.Config{}), auth, "claude-opus-5-6", false, "responses/compact")
			if errRun != nil {
				t.Fatalf("Execute() error = %v", errRun)
			}
			capsule := ojson.GetBytesNoCopy(resp.Payload, "output.0.encrypted_content").String()
			if got, err := helps.UnsealAntigravityCompaction(capsule); err != nil || got != "Summary." {
				t.Fatalf("unsealed summary = (%q, %v), want (Summary., nil)", got, err)
			}
		})
	}
}

func TestClaudeCompactionSummaryUsage_Issue9465(t *testing.T) {
	type tokens struct {
		input, output, total, cached, reasoning int64
	}
	for _, tc := range []struct {
		name, reply           string
		wantUsage, wantRecord tokens
		wantTier              string
	}{
		{
			name:       "chat",
			reply:      `{"choices":[{"message":{"content":"Summary."},"finish_reason":"stop"}],"usage":{"prompt_tokens":21,"completion_tokens":8,"total_tokens":29,"prompt_tokens_details":{"cached_tokens":5},"completion_tokens_details":{"reasoning_tokens":3}}}`,
			wantUsage:  tokens{21, 8, 29, 5, 3},
			wantRecord: tokens{21, 8, 29, 5, 3},
		},
		{
			name:       "responses",
			reply:      `{"status":"completed","output":[{"type":"message","content":"Summary."}],"usage":{"input_tokens":32,"output_tokens":9,"total_tokens":41,"input_tokens_details":{"cached_tokens":7},"output_tokens_details":{"reasoning_tokens":4}}}`,
			wantUsage:  tokens{32, 9, 41, 7, 4},
			wantRecord: tokens{32, 9, 41, 7, 4},
		},
		{
			name:       "wrapped responses",
			reply:      `{"type":"response.completed","response":{"status":"completed","output":[{"type":"message","content":"Summary."}],"usage":{"input_tokens":18,"output_tokens":6,"input_tokens_details":{"cached_tokens":4},"output_tokens_details":{"reasoning_tokens":2}}}}`,
			wantUsage:  tokens{18, 6, 24, 4, 2},
			wantRecord: tokens{18, 6, 24, 4, 2},
		},
		{
			name:       "wrapped responses with only service tier and top-level counts",
			reply:      `{"type":"response.completed","response":{"status":"completed","output":[{"type":"message","content":"Summary."}],"usage":{},"service_tier":"priority"},"usage":{"input_tokens":25,"output_tokens":6,"total_tokens":31,"input_tokens_details":{"cached_tokens":4},"output_tokens_details":{"reasoning_tokens":2}}}`,
			wantUsage:  tokens{25, 6, 31, 4, 2},
			wantRecord: tokens{25, 6, 31, 4, 2},
			wantTier:   "priority",
		},
		{
			name:       "gemini",
			reply:      `{"candidates":[{"content":{"parts":[{"text":"Summary."}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":27,"candidatesTokenCount":6,"thoughtsTokenCount":3,"cachedContentTokenCount":8,"totalTokenCount":36}}`,
			wantUsage:  tokens{27, 9, 36, 8, 3},
			wantRecord: tokens{27, 6, 36, 8, 3},
		},
		{
			name:       "wrapped gemini",
			reply:      `{"response":{"candidates":[{"content":{"parts":[{"text":"Summary."}]}}],"usageMetadata":{"promptTokenCount":15,"candidatesTokenCount":5,"cachedContentTokenCount":2}}}`,
			wantUsage:  tokens{15, 5, 20, 2, 0},
			wantRecord: tokens{15, 5, 20, 2, 0},
		},
		{
			name:       "claude",
			reply:      `{"content":[{"type":"text","text":"Summary."}],"usage":{"input_tokens":11,"output_tokens":7,"cache_creation_input_tokens":3,"cache_read_input_tokens":100,"output_tokens_details":{"thinking_tokens":2}}}`,
			wantUsage:  tokens{114, 7, 121, 100, 2},
			wantRecord: tokens{11, 7, 121, 100, 2},
		},
	} {
		for _, mode := range []struct {
			name, alt string
			stream    bool
		}{{"compact", "responses/compact", false}, {"stream", "", true}} {
			t.Run(tc.name+"/"+mode.name, func(t *testing.T) {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, tc.reply)
				}))
				defer server.Close()

				auth := &cliproxyauth.Auth{
					ID:         t.Name(),
					Provider:   "claude",
					Attributes: map[string]string{"api_key": "test-key", "base_url": server.URL},
				}
				capture := registerCompactionUsageCapture(t, auth.ID)
				_, payload, errRun := runCompactionMode(t.Context(), NewClaudeExecutor(&config.Config{}), auth, "claude-opus-5-6", mode.stream, mode.alt)
				if errRun != nil {
					t.Fatalf("compaction failed: %v", errRun)
				}
				var u ojson.Result
				if mode.stream {
					u = claudeCompactionCompletedResponse(t, string(payload)).Get("response.usage")
				} else {
					u = ojson.GetBytesNoCopy(payload, "usage")
				}
				got := tokens{
					u.Get("input_tokens").Int(), u.Get("output_tokens").Int(), u.Get("total_tokens").Int(),
					u.Get("input_tokens_details.cached_tokens").Int(), u.Get("output_tokens_details.reasoning_tokens").Int(),
				}
				if got != tc.wantUsage {
					t.Errorf("response usage = %+v, want %+v", got, tc.wantUsage)
				}
				rec := requireSingleUsageRecord(t, capture)
				d := rec.Detail
				reported := tokens{d.InputTokens, d.OutputTokens, d.TotalTokens, d.CachedTokens, d.ReasoningTokens}
				if rec.Failed || reported != tc.wantRecord {
					t.Errorf("published usage = %+v (failed=%t), want %+v (success)", reported, rec.Failed, tc.wantRecord)
				}
				if rec.ResponseServiceTier != tc.wantTier {
					t.Errorf("response service tier = %q, want %q", rec.ResponseServiceTier, tc.wantTier)
				}
			})
		}
	}
}

func TestClaudeCompactionRejectsInvalidSummaries_Issue9465(t *testing.T) {
	for _, tc := range []struct {
		name  string
		reply string
	}{
		{"claude max_tokens", `{"stop_reason":"max_tokens","content":[{"type":"text","text":"Partial"}]}`},
		{"claude refusal without stop_reason", `{"stop_details":{"type":"refusal"},"content":[{"type":"text","text":"I cannot help."}]}`},
		{"claude refusal with empty stop_reason", `{"stop_reason":"","stop_details":{"type":"refusal"},"content":[{"type":"text","text":"I cannot help."}]}`},
		{"claude tool_use", `{"content":[{"type":"text","text":"Partial"},{"type":"tool_use","name":"read"}]}`},
		{"claude blank", `{"content":[{"type":"text","text":" \n "}]}`},
		{"claude stop_reason overrides chat", `{"stop_reason":"refusal","choices":[{"message":{"content":"Partial"}}]}`},
		{"claude empty content overrides chat", `{"content":[],"choices":[{"message":{"content":"Partial"}}]}`},
		{"chat length", `{"choices":[{"message":{"content":"Partial"},"finish_reason":"length"}]}`},
		{"chat content_filter", `{"choices":[{"message":{"content":"Partial"},"finish_reason":"content_filter"}]}`},
		{"chat tool_calls", `{"choices":[{"message":{"content":"Partial","tool_calls":[{"type":"function"}]},"finish_reason":"stop"}]}`},
		{"chat function_call", `{"choices":[{"message":{"content":"Partial","function_call":{"name":"read"}}}]}`},
		{"chat blank", `{"choices":[{"message":{"content":" \t "}}]}`},
		{"responses incomplete", `{"status":"incomplete","output":[{"type":"message","content":"Partial"}]}`},
		{"responses failed", `{"status":"failed","output":[{"type":"message","content":"Partial"}]}`},
		{"responses cancelled", `{"status":"cancelled","output":[{"type":"message","content":"Partial"}]}`},
		{"responses function_call", `{"status":"completed","output":[{"type":"message","content":"Partial"},{"type":"function_call"}]}`},
		{"responses tool without status", `{"output":[{"type":"custom_tool_call"},{"type":"message","content":"Partial"}]}`},
		{"responses incomplete item", `{"output":[{"type":"message","status":"incomplete","content":"Partial"}]}`},
		{"responses blank", `{"status":"completed","output":[{"type":"message","content":" "}]}`},
		{"gemini MAX_TOKENS", `{"candidates":[{"content":{"parts":[{"text":"Partial"}]},"finishReason":"MAX_TOKENS"}]}`},
		{"gemini SAFETY", `{"candidates":[{"content":{"parts":[{"text":"Partial"}]},"finishReason":"SAFETY"}]}`},
		{"gemini functionCall", `{"candidates":[{"content":{"parts":[{"text":"Partial"},{"functionCall":{"name":"read"}}]},"finishReason":"STOP"}]}`},
		{"gemini blank", `{"candidates":[{"content":{"parts":[{"text":" "}]}}]}`},
		{"empty", ""},
		{"whitespace", " \n "},
		{"unrecognized", `{"message":"Partial"}`},
		{"error", `{"error":{"message":"failed"}}`},
		{"error with text", `{"error":{"message":"failed"},"choices":[{"message":{"content":"Partial"}}]}`},
		{"truncated JSON", `{"content":[{"type":"text","text":"Partial"}]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, err := validateAndExtractClaudeCompactionSummary([]byte(tc.reply)); err == nil || got != "" {
				t.Fatalf("summary = (%q, %v), want empty text and an error", got, err)
			}
		})
	}
}

func TestClaudeExecutor_CompactionTriggerReturnsSingleCompactionItem(t *testing.T) {
	var seen []byte
	server := httptest.NewServer(claudeCompactionUpstream(t, &seen))
	defer server.Close()

	executor := NewClaudeExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{Attributes: map[string]string{
		"api_key":  "key-compaction",
		"base_url": server.URL,
	}}
	payload := []byte(`{"model":"claude-haiku-4-5-20251001","stream":false,"input":[` +
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"Check the build next."}]},` +
		`{"type":"message","role":"assistant","content":[{"type":"output_text","text":"OK, I will check the build."}]},` +
		`{"type":"compaction_trigger"}]}`)

	resp, errExecute := executor.Execute(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "claude-haiku-4-5-20251001",
		Payload: payload,
	}, cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatOpenAIResponse,
		ResponseFormat:  sdktranslator.FormatOpenAIResponse,
		OriginalRequest: payload,
	})
	if errExecute != nil {
		t.Fatalf("Execute() error = %v", errExecute)
	}
	assertSingleCompactionOutput(t, resp.Payload)
	assertClaudeCompactionSummaryRequest(t, seen)
}

func TestClaudeExecutor_CompactionTriggerStreamReturnsSingleCompactionItem(t *testing.T) {
	var seen []byte
	server := httptest.NewServer(claudeCompactionUpstream(t, &seen))
	defer server.Close()

	executor := NewClaudeExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{Attributes: map[string]string{
		"api_key":  "key-compaction",
		"base_url": server.URL,
	}}
	payload := []byte(`{"model":"claude-haiku-4-5-20251001","stream":true,"input":[` +
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"Check the build next."}]},` +
		`{"type":"message","role":"assistant","content":[{"type":"output_text","text":"OK, I will check the build."}]},` +
		`{"type":"compaction_trigger"}]}`)

	streamResult, errStream := executor.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "claude-haiku-4-5-20251001",
		Payload: payload,
	}, cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatOpenAIResponse,
		ResponseFormat:  sdktranslator.FormatOpenAIResponse,
		Stream:          true,
		OriginalRequest: payload,
	})
	if errStream != nil {
		t.Fatalf("ExecuteStream() error = %v", errStream)
	}

	var buf bytes.Buffer
	for chunk := range streamResult.Chunks {
		if chunk.Err != nil {
			t.Fatalf("chunk error: %v", chunk.Err)
		}
		buf.Write(chunk.Payload)
	}
	completed := claudeCompactionCompletedResponse(t, buf.String())
	assertSingleCompactionOutput(t, []byte(completed.Raw))
	assertClaudeCompactionSummaryRequest(t, seen)
}

func TestClaudeExecutor_ReplayedCompactionCapsuleIsExpanded(t *testing.T) {
	capsule, errSeal := helps.SealAntigravityCompaction(claudeCompactionSummaryText, "claude-haiku-4-5-20251001")
	if errSeal != nil {
		t.Fatalf("SealAntigravityCompaction() error = %v", errSeal)
	}

	var seen []byte
	server := httptest.NewServer(claudeCompactionUpstream(t, &seen))
	defer server.Close()

	executor := NewClaudeExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{Attributes: map[string]string{
		"api_key":  "key-compaction",
		"base_url": server.URL,
	}}
	payload := []byte(`{"model":"claude-haiku-4-5-20251001","stream":false,"input":[` +
		`{"type":"compaction","encrypted_content":` + ojson.Get(`{"v":"`+capsule+`"}`, "v").Raw + `},` +
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"continue"}]}]}`)

	_, errExecute := executor.Execute(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "claude-haiku-4-5-20251001",
		Payload: payload,
	}, cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatOpenAIResponse,
		ResponseFormat:  sdktranslator.FormatOpenAIResponse,
		OriginalRequest: payload,
	})
	if errExecute != nil {
		t.Fatalf("Execute() error = %v", errExecute)
	}
	if !bytes.Contains(seen, []byte(claudeCompactionSummaryText)) {
		t.Fatalf("replayed compaction summary missing from upstream request: %s", seen)
	}
	if bytes.Contains(seen, []byte(`"type":"compaction"`)) || bytes.Contains(seen, []byte(`"type": "compaction"`)) {
		t.Fatalf("compaction item reached upstream request: %s", seen)
	}
}

func TestClaudeExecutor_CompactionTriggerKeepsToolsForToolHistory(t *testing.T) {
	var seen []byte
	server := httptest.NewServer(claudeCompactionUpstream(t, &seen))
	defer server.Close()

	executor := NewClaudeExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{Attributes: map[string]string{
		"api_key":  "key-compaction",
		"base_url": server.URL,
	}}
	payload := []byte(`{"model":"claude-haiku-4-5-20251001","stream":false,"tools":[{"type":"function","name":"check_build","description":"Check the build","parameters":{"type":"object","properties":{}}}],"input":[` +
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"Check the build next."}]},` +
		`{"type":"function_call","call_id":"call_1","name":"check_build","arguments":"{}"},` +
		`{"type":"function_call_output","call_id":"call_1","output":"build ok"},` +
		`{"type":"compaction_trigger"}]}`)

	resp, errExecute := executor.Execute(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "claude-haiku-4-5-20251001",
		Payload: payload,
	}, cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatOpenAIResponse,
		ResponseFormat:  sdktranslator.FormatOpenAIResponse,
		OriginalRequest: payload,
	})
	if errExecute != nil {
		t.Fatalf("Execute() error = %v", errExecute)
	}
	assertSingleCompactionOutput(t, resp.Payload)
	assertClaudeCompactionSummaryRequest(t, seen)
	if !bytes.Contains(seen, []byte("check_build")) {
		t.Fatalf("tool definition missing from summary request: %s", seen)
	}
	if !bytes.Contains(seen, []byte(`"type":"tool_use"`)) || !bytes.Contains(seen, []byte(`"type":"tool_result"`)) {
		t.Fatalf("tool history missing from summary request: %s", seen)
	}
	if got := ojson.GetBytes(seen, "tool_choice.type").String(); got != "none" {
		t.Fatalf("tool_choice.type = %q, want none so the summary cannot call tools: %s", got, seen)
	}
}

func TestClaudeExecutor_CompactionTriggerFlattensToolHistoryWithoutTools(t *testing.T) {
	var seen []byte
	server := httptest.NewServer(claudeCompactionUpstream(t, &seen))
	defer server.Close()

	executor := NewClaudeExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{Attributes: map[string]string{
		"api_key":  "key-compaction",
		"base_url": server.URL,
	}}
	payload := []byte(`{"model":"claude-haiku-4-5-20251001","stream":false,"input":[` +
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"Check the build next."}]},` +
		`{"type":"function_call","call_id":"call_1","name":"check_build","arguments":"{\"target\":\"api\"}"},` +
		`{"type":"function_call_output","call_id":"call_1","output":"build ok"},` +
		`{"type":"compaction_trigger"}]}`)

	_, errExecute := executor.Execute(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "claude-haiku-4-5-20251001",
		Payload: payload,
	}, cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatOpenAIResponse,
		ResponseFormat:  sdktranslator.FormatOpenAIResponse,
		OriginalRequest: payload,
	})
	if errExecute != nil {
		t.Fatalf("Execute() error = %v", errExecute)
	}
	if bytes.Contains(seen, []byte(`"type":"tool_use"`)) || bytes.Contains(seen, []byte(`"type":"tool_result"`)) {
		t.Fatalf("tool blocks reached summary request without tool definitions: %s", seen)
	}
	if !bytes.Contains(seen, []byte("build ok")) || !bytes.Contains(seen, []byte("check_build")) {
		t.Fatalf("flattened tool history missing from summary request: %s", seen)
	}
}

func TestClaudeExecutor_CompactionSummaryPayloadRuleIsLast(t *testing.T) {
	var seen []byte
	server := httptest.NewServer(claudeCompactionUpstream(t, &seen))
	defer server.Close()

	executor := NewClaudeExecutor(&config.Config{
		Payload: config.PayloadConfig{
			Override: []config.PayloadRule{{
				Models: []config.PayloadModelRule{{Name: "claude-haiku-4-5-20251001"}},
				Params: map[string]any{
					"max_tokens":  1234,
					"tool_choice": map[string]any{"type": "auto"},
				},
			}},
		},
	})
	auth := &cliproxyauth.Auth{Attributes: map[string]string{
		"api_key":  "key-compaction",
		"base_url": server.URL,
	}}
	payload := []byte(`{"model":"claude-haiku-4-5-20251001","stream":false,"tools":[{"type":"function","name":"check_build","description":"Check the build","parameters":{"type":"object","properties":{}}}],"input":[` +
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"Check the build next."}]},` +
		`{"type":"function_call","call_id":"call_1","name":"check_build","arguments":"{}"},` +
		`{"type":"function_call_output","call_id":"call_1","output":"build ok"},` +
		`{"type":"compaction_trigger"}]}`)

	_, errExecute := executor.Execute(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "claude-haiku-4-5-20251001",
		Payload: payload,
	}, cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatOpenAIResponse,
		ResponseFormat:  sdktranslator.FormatOpenAIResponse,
		OriginalRequest: payload,
	})
	if errExecute != nil {
		t.Fatalf("Execute() error = %v", errExecute)
	}
	if got := ojson.GetBytes(seen, "max_tokens").Int(); got != 1234 {
		t.Fatalf("max_tokens = %d, want payload rule 1234; body=%s", got, seen)
	}
	if got := ojson.GetBytes(seen, "tool_choice.type").String(); got != "auto" {
		t.Fatalf("tool_choice.type = %q, want payload rule auto to win over built-in none; body=%s", got, seen)
	}
}

func TestClaudeExecutor_CompactionTriggerIncludesPreviousCapsule(t *testing.T) {
	capsule, errSeal := helps.SealAntigravityCompaction("Earlier sealed summary.", "claude-haiku-4-5-20251001")
	if errSeal != nil {
		t.Fatalf("SealAntigravityCompaction() error = %v", errSeal)
	}
	var seen []byte
	server := httptest.NewServer(claudeCompactionUpstream(t, &seen))
	defer server.Close()

	executor := NewClaudeExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{Attributes: map[string]string{
		"api_key":  "key-compaction",
		"base_url": server.URL,
	}}
	payload := []byte(`{"model":"claude-haiku-4-5-20251001","stream":false,"input":[` +
		`{"type":"compaction","encrypted_content":` + ojson.Get(`{"v":"`+capsule+`"}`, "v").Raw + `},` +
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"continue"}]},` +
		`{"type":"message","role":"assistant","content":[{"type":"output_text","text":"continued"}]},` +
		`{"type":"compaction_trigger"}]}`)

	resp, errExecute := executor.Execute(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "claude-haiku-4-5-20251001",
		Payload: payload,
	}, cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatOpenAIResponse,
		ResponseFormat:  sdktranslator.FormatOpenAIResponse,
		OriginalRequest: payload,
	})
	if errExecute != nil {
		t.Fatalf("Execute() error = %v", errExecute)
	}
	assertSingleCompactionOutput(t, resp.Payload)
	if !bytes.Contains(seen, []byte("Earlier sealed summary.")) {
		t.Fatalf("previous capsule missing from the next summary request: %s", seen)
	}
	assertClaudeCompactionSummaryRequest(t, seen)
}

func TestClaudeExecutor_ForeignCompactionCapsuleIsDropped(t *testing.T) {
	var seen []byte
	server := httptest.NewServer(claudeCompactionUpstream(t, &seen))
	defer server.Close()

	executor := NewClaudeExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{Attributes: map[string]string{
		"api_key":  "key-compaction",
		"base_url": server.URL,
	}}
	payload := []byte(`{"model":"claude-haiku-4-5-20251001","stream":false,"input":[` +
		`{"type":"compaction","encrypted_content":"gAAAAA-openai-native"},` +
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"continue"}]},` +
		`{"type":"compaction_trigger"}]}`)

	resp, errExecute := executor.Execute(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "claude-haiku-4-5-20251001",
		Payload: payload,
	}, cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatOpenAIResponse,
		ResponseFormat:  sdktranslator.FormatOpenAIResponse,
		OriginalRequest: payload,
	})
	if errExecute != nil {
		t.Fatalf("Execute() error = %v", errExecute)
	}
	assertSingleCompactionOutput(t, resp.Payload)
	if bytes.Contains(seen, []byte("gAAAAA-openai-native")) {
		t.Fatalf("foreign compaction capsule reached upstream: %s", seen)
	}
	assertClaudeCompactionSummaryRequest(t, seen)
}

func TestClaudeExecutor_CompactionUsageMatchesResponsesAccounting(t *testing.T) {
	var seen []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, errRead := io.ReadAll(r.Body)
		if errRead != nil {
			t.Errorf("read upstream body: %v", errRead)
		}
		seen = body
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"msg_compact","type":"message","role":"assistant","model":"claude-haiku-4-5-20251001","content":[{"type":"text","text":"Sealed summary of the build."}],"stop_reason":"end_turn","usage":{"input_tokens":11,"output_tokens":7,"cache_creation_input_tokens":3,"cache_read_input_tokens":100}}`))
	}))
	defer server.Close()

	executor := NewClaudeExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{Attributes: map[string]string{
		"api_key":  "key-compaction",
		"base_url": server.URL,
	}}
	payload := []byte(`{"model":"claude-haiku-4-5-20251001","stream":false,"input":[` +
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"Check the build next."}]},` +
		`{"type":"compaction_trigger"}]}`)

	resp, errExecute := executor.Execute(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "claude-haiku-4-5-20251001",
		Payload: payload,
	}, cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatOpenAIResponse,
		ResponseFormat:  sdktranslator.FormatOpenAIResponse,
		OriginalRequest: payload,
	})
	if errExecute != nil {
		t.Fatalf("Execute() error = %v", errExecute)
	}
	usage := ojson.GetBytes(resp.Payload, "usage")
	if usage.Get("input_tokens").Int() != 114 || usage.Get("output_tokens").Int() != 7 || usage.Get("total_tokens").Int() != 121 || usage.Get("input_tokens_details.cached_tokens").Int() != 100 {
		t.Fatalf("usage = %s, want input 114 output 7 total 121 cached 100", usage.Raw)
	}
	_ = seen
}

func TestClaudeExecutor_InvalidCompactionCapsuleReturns400(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("invalid compaction capsule must not reach upstream")
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	executor := NewClaudeExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{Attributes: map[string]string{
		"api_key":  "key-compaction",
		"base_url": server.URL,
	}}
	payload := []byte(`{"model":"claude-haiku-4-5-20251001","stream":false,"input":[` +
		`{"type":"compaction","encrypted_content":"cpa-ag-compact-v1:not-valid-base64"},` +
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"continue"}]}]}`)

	_, errExecute := executor.Execute(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "claude-haiku-4-5-20251001",
		Payload: payload,
	}, cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatOpenAIResponse,
		ResponseFormat:  sdktranslator.FormatOpenAIResponse,
		OriginalRequest: payload,
	})
	if errExecute == nil {
		t.Fatal("Execute() error = nil, want 400")
	}
	assertStatusErr(t, errExecute, http.StatusBadRequest)
}

func claudeCompactionUpstream(t *testing.T, seen *[]byte) http.Handler {
	t.Helper()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, errRead := io.ReadAll(r.Body)
		if errRead != nil {
			t.Errorf("read upstream body: %v", errRead)
			http.Error(w, "read", http.StatusBadRequest)
			return
		}
		*seen = body
		if ojson.GetBytes(body, "stream").Bool() {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(strings.Join([]string{
				`event: message_start`,
				`data: {"type":"message_start","message":{"id":"msg_compact","type":"message","role":"assistant","model":"claude-haiku-4-5-20251001","usage":{"input_tokens":11,"output_tokens":0}}}`,
				`event: content_block_start`,
				`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
				`event: content_block_delta`,
				`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Let me examine the current build status."}}`,
				`event: content_block_stop`,
				`data: {"type":"content_block_stop","index":0}`,
				`event: message_delta`,
				`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":7}}`,
				`event: message_stop`,
				`data: {"type":"message_stop"}`,
				``,
			}, "\n")))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"msg_compact","type":"message","role":"assistant","model":"claude-haiku-4-5-20251001","content":[{"type":"text","text":"Sealed summary of the build."}],"stop_reason":"end_turn","usage":{"input_tokens":11,"output_tokens":7}}`))
	})
}

func assertSingleCompactionOutput(t *testing.T, payload []byte) {
	t.Helper()
	output := ojson.GetBytes(payload, "output")
	if !output.Exists() {
		output = ojson.GetBytes(payload, "response.output")
	}
	items := output.Array()
	if len(items) != 1 || items[0].Get("type").String() != "compaction" {
		t.Fatalf("output types = %s, want exactly one compaction; payload=%s", compactionOutputTypes(items), payload)
	}
	plain, errUnseal := helps.UnsealAntigravityCompaction(items[0].Get("encrypted_content").String())
	if errUnseal != nil {
		t.Fatalf("unseal compaction capsule: %v", errUnseal)
	}
	if plain != claudeCompactionSummaryText {
		t.Fatalf("capsule summary = %q, want %q", plain, claudeCompactionSummaryText)
	}
	usage := ojson.GetBytes(payload, "usage")
	if !usage.Exists() {
		usage = ojson.GetBytes(payload, "response.usage")
	}
	if usage.Get("input_tokens").Int() != 11 || usage.Get("output_tokens").Int() != 7 || usage.Get("total_tokens").Int() != 18 {
		t.Fatalf("usage = %s, want input 11 output 7 total 18", usage.Raw)
	}
}

func compactionOutputTypes(items []ojson.Result) string {
	if len(items) == 0 {
		return "<empty>"
	}
	types := make([]string, 0, len(items))
	for _, item := range items {
		types = append(types, item.Get("type").String())
	}
	return strings.Join(types, ",")
}

func assertClaudeCompactionSummaryRequest(t *testing.T, body []byte) {
	t.Helper()
	if !bytes.Contains(body, []byte(claudeCompactionSummaryPrompt)) {
		t.Fatalf("upstream body missing summary prompt %q: %s", claudeCompactionSummaryPrompt, body)
	}
	if bytes.Contains(body, []byte("compaction_trigger")) {
		t.Fatalf("compaction_trigger reached upstream: %s", body)
	}
}

func claudeCompactionCompletedResponse(t *testing.T, stream string) ojson.Result {
	t.Helper()
	for _, frame := range strings.Split(stream, "\n\n") {
		if !strings.Contains(frame, "event: response.completed") {
			continue
		}
		for _, line := range strings.Split(frame, "\n") {
			if !strings.HasPrefix(line, "data:") {
				continue
			}
			return ojson.Parse(strings.TrimSpace(strings.TrimPrefix(line, "data:")))
		}
	}
	t.Fatalf("response.completed missing from stream: %s", stream)
	return ojson.Result{}
}
