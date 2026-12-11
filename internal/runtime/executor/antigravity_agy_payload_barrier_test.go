package executor

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	internalcache "github.com/router-for-me/CLIProxyAPI/v8/internal/cache"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// agyBarrierConfig is the CLI profile with the content profile on and the
// built-ins declared for the downstream client.
func agyBarrierConfig() config.AntigravityConfig {
	return config.AntigravityConfig{
		ClientProfile:    "cli",
		ContentProfile:   "agy",
		AGYBuiltinTools:  "client",
		AGYToolCatalog:   "compact",
		AGYMCPServerName: "tools",
	}
}

const agyBarrierRequest = `{"request":{
	"systemInstruction":{"role":"user","parts":[{"text":"You are a reader."}]},
	"contents":[{"role":"user","parts":[{"text":"read the notes"}]}],
	"tools":[{"functionDeclarations":[{"name":"read","description":"Read a file.","parameters":{"type":"OBJECT","properties":{"path":{"type":"STRING"}},"required":["path"]}}]}]
}}`

// Payload configuration is the final semantic barrier on the AGY request path:
// it runs after the history, contents, tool and system-prompt rewrites, exactly
// once, and nothing after it restores a filtered field or a configured value.
func TestAntigravityAGYProfileBeforePayloadRules(t *testing.T) {
	e := &AntigravityExecutor{cfg: &config.Config{Antigravity: agyBarrierConfig()}}
	auth := &cliproxyauth.Auth{ID: t.Name(), Provider: "antigravity", Metadata: map[string]any{"project_id": "project"}}
	calls := 0
	ctx := helps.WithPayloadFinalizer(t.Context(), func(raw []byte) []byte {
		calls++
		doc := ojson.NewDoc(raw)
		// The rules must see the finished AGY payload, not an intermediate one.
		text := doc.Get("request.systemInstruction.parts.0.text").Str
		contents := doc.Get("request.contents.0.parts.0.text").Str
		declared := doc.Get("request.tools.0.functionDeclarations")
		names := map[string]bool{}
		declared.ForEach(func(_, decl ojson.Result) bool {
			names[decl.Get("name").Str] = true
			return true
		})
		if contents != "<USER_REQUEST>\nread the notes\n</USER_REQUEST>" {
			t.Errorf("payload rules ran before the contents rewrite: %q", contents)
		}
		if !containsAllStrings(text, "<System Prompt>", "## MCP tool reference", "<mcp_servers>", "</System Prompt>") {
			t.Errorf("payload rules ran before the system-prompt render: %.120q", text)
		}
		if !names["call_mcp_tool"] || len(names) < 4 {
			t.Errorf("payload rules ran before the tool rewrite: %v", names)
		}
		if doc.Get("requestType").Str != "custom_agent" || doc.Get("userAgent").Str != "antigravity" {
			t.Errorf("payload rules ran before the envelope: requestType=%q userAgent=%q", doc.Get("requestType").Str, doc.Get("userAgent").Str)
		}
		// Override one value and filter one AGY-produced field.
		_ = doc.Set("request.generationConfig.temperature", 0.25)
		_ = doc.Delete("request.labels.used_non_gemini_model")
		return doc.Bytes()
	})
	_, raw, errBuild := e.buildRequestDoc(ctx, auth, "token", "gemini-3-flash", ojson.NewDocString(agyBarrierRequest), false, "", "https://upstream.example")
	if errBuild != nil {
		t.Fatalf("buildRequestDoc: %v", errBuild)
	}
	if calls != 1 {
		t.Fatalf("payload rules ran %d times, want exactly once", calls)
	}
	if temp := ojson.GetBytes(raw, "request.generationConfig.temperature"); temp.Type != ojson.Number || temp.Float() != 0.25 {
		t.Fatalf("the configured temperature was not authoritative: %s", raw)
	}
	if ojson.GetBytes(raw, "request.labels.used_non_gemini_model").Exists() {
		t.Fatalf("a filtered field was restored after the payload rules: %s", ojson.GetBytes(raw, "request.labels").Raw)
	}
	// The rest of the AGY payload survives the rules untouched.
	if !containsAllStrings(ojson.GetBytes(raw, "request.systemInstruction.parts.0.text").Str, "<System Prompt>", "<mcp_servers>") {
		t.Fatalf("the system prompt was changed after the payload rules: %s", raw)
	}
	if ojson.GetBytes(raw, "request.contents.0.parts.0.text").Str != "<USER_REQUEST>\nread the notes\n</USER_REQUEST>" {
		t.Fatalf("the wrapped user request was changed after the payload rules: %s", raw)
	}
}

// A configured payload filter on a field whose removal aborts the request is
// honored on the AGY path before any upstream call, on the continuation path
// for both unary and streaming. The AGY rewrites must not resurrect it.
func TestAntigravityAGYProfileContinuationFilterAbortsBeforeSend(t *testing.T) {
	cfg := &config.Config{
		Antigravity: agyBarrierConfig(),
		Payload: config.PayloadConfig{
			Filter: []config.PayloadFilterRule{{
				Models: []config.PayloadModelRule{{Name: "gemini-3-flash", Protocol: "antigravity"}},
				Params: []string{"continuationToken"},
			}},
		},
	}
	var upstreamCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	exec := NewAntigravityExecutor(cfg)
	auth := newIssue7882Auth(t.Name(), srv.URL)

	cases := []struct {
		name    string
		payload []byte
		stream  bool
	}{
		{name: "agy_continuation_unary", stream: false, payload: []byte(`{"model":"gemini-3-flash","request":{"sessionId":"sess-agy-filter-1","continuationToken":"agy-filter-tok-1","contents":[{"role":"user","parts":[{"text":"read the notes"}]}]}}`)},
		{name: "agy_continuation_stream", stream: true, payload: []byte(`{"model":"gemini-3-flash","request":{"sessionId":"sess-agy-filter-2","continuationToken":"agy-filter-tok-2","contents":[{"role":"user","parts":[{"text":"read the notes"}]}]}}`)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := cliproxyexecutor.Request{Model: "gemini-3-flash", Payload: tc.payload}
			opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatAntigravity, ResponseFormat: sdktranslator.FormatAntigravity, Stream: tc.stream}
			var gotErr error
			if tc.stream {
				_, gotErr = exec.ExecuteStream(context.Background(), auth, req, opts)
			} else {
				_, gotErr = exec.Execute(context.Background(), auth, req, opts)
			}
			if gotErr == nil || !strings.Contains(gotErr.Error(), "continuationToken") {
				t.Fatalf("expected an error naming the filtered continuationToken, got %v", gotErr)
			}
		})
	}
	if got := upstreamCalls.Load(); got != 0 {
		t.Fatalf("upstream calls = %d, want 0 when the AGY continuation is filtered", got)
	}

	// On the doc path the AGY rewrites must not restore the filtered token.
	rawCompact := []byte(`{"model":"gemini-3-flash","request":{"sessionId":"sess-agy-direct","continuationToken":"agy-direct-filter-tok","contents":[{"role":"user","parts":[{"text":"read the notes"}]}]}}`)
	doc := ojson.NewDoc(rawCompact)
	req := cliproxyexecutor.Request{Model: "gemini-3-flash", Payload: rawCompact}
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatAntigravity, ResponseFormat: sdktranslator.FormatAntigravity}
	ctx := helps.WithPayloadFinalizer(context.Background(), helps.NewPayloadFinalizerWithSourceModels(cfg, exec.Identifier(), "gemini-3-flash", "antigravity", "request", rawCompact, req, opts, "gemini-3-flash"))
	_, _, errBuild := exec.buildRequestForModelDoc(ctx, auth, "ya29.test", cliproxyauth.AntigravityModelSelection{ID: "gemini-3-flash"}, doc, false, "", srv.URL)
	if errBuild == nil || !strings.Contains(errBuild.Error(), "continuationToken") {
		t.Fatalf("buildRequestForModelDoc() error = %v, want a continuationToken filter error", errBuild)
	}
	if helps.HasAntigravityContinuationTokenDoc(doc) {
		t.Fatalf("filtered continuationToken was restored on the AGY doc: %s", doc.String())
	}
}

func containsAllStrings(haystack string, needles ...string) bool {
	for _, needle := range needles {
		if !strings.Contains(haystack, needle) {
			return false
		}
	}
	return true
}

// A public compaction request without tool declarations must stay free of
// callable tools under the AGY profile. Without declarations the earlier
// tool-execution disable is a no-op, so injecting the MCP wrapper would leave
// declarations without mode NONE and the compaction validator would reject an
// otherwise valid request with HTTP 400.
func TestAntigravityAGYProfileToolFreeCompactionStaysToolFree(t *testing.T) {
	var upstreamBody []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"response":{"candidates":[{"content":{"parts":[{"text":"Summary of previous conversation"}],"role":"model"}}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5,"totalTokenCount":15}}}`))
	}))
	defer server.Close()

	executor := NewAntigravityExecutor(&config.Config{Antigravity: agyBarrierConfig()})
	auth := &cliproxyauth.Auth{
		ID:       t.Name(),
		Provider: "antigravity",
		Metadata: map[string]any{
			"access_token": "test-token",
			"expired":      time.Now().Add(24 * time.Hour).Format(time.RFC3339),
			"project_id":   "test-proj",
		},
		Attributes: map[string]string{"base_url": server.URL},
	}
	payload := []byte(`{
		"model": "gemini-3.7-flash",
		"input": [
			{"type": "message", "role": "user", "content": "synthetic context"},
			{"type": "message", "role": "assistant", "content": [{"type": "output_text", "text": "synthetic previous answer"}]}
		]
	}`)
	resp, err := executor.Execute(context.Background(), auth, cliproxyexecutor.Request{Model: "gemini-3.7-flash", Payload: payload}, cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatOpenAIResponse,
		ResponseFormat: sdktranslator.FormatOpenAIResponse,
		Alt:            "responses/compact",
		Stream:         false,
	})
	if err != nil {
		t.Fatalf("tool-free compaction under the AGY profile failed: %v", err)
	}
	if got := ojson.GetBytes(resp.Payload, "output.0.type").String(); got != "compaction" {
		t.Fatalf("output.0.type = %q, want compaction: %s", got, resp.Payload)
	}
	if decls := ojson.GetBytes(upstreamBody, "request.tools.0.functionDeclarations"); decls.Exists() && len(decls.Array()) > 0 {
		t.Fatalf("a tool-free compaction request reached upstream with callable tools: %s", decls.Raw)
	}
	for _, stale := range []string{"request.toolConfig.functionCallingConfig.allowedFunctionNames", "request.toolConfig.functionCallingConfig.mode"} {
		if ojson.GetBytes(upstreamBody, stale).String() == "ANY" || (strings.HasSuffix(stale, "allowedFunctionNames") && ojson.GetBytes(upstreamBody, stale).Exists()) {
			t.Fatalf("compaction request carries an active tool control at %s: %s", stale, upstreamBody)
		}
	}
}

// Token counting must count what generation sends. Under the AGY content
// profile the system prompt is rendered, user contents are wrapped and the
// tool declarations are replaced, so the count request has to carry the same
// content shape as the generation request. Payload rules still run last.
// The count path roots its payload rules at "request", as the existing
// count-tokens contract test asserts.
func TestAntigravityAGYProfileCountTokensCountsTheGenerationEnvelope(t *testing.T) {
	cfg := &config.Config{
		Antigravity: agyBarrierConfig(),
		Payload: config.PayloadConfig{
			Override: []config.PayloadRule{{
				Models: []config.PayloadModelRule{{Name: "gemini-3-flash", Protocol: "antigravity"}},
				Params: map[string]any{"generationConfig.temperature": 0.25},
			}},
		},
	}
	exec := NewAntigravityExecutor(cfg)
	newAuth := func(id string) *cliproxyauth.Auth {
		return &cliproxyauth.Auth{
			ID:                id,
			Provider:          "antigravity",
			RegistrationEpoch: 1,
			Metadata: map[string]any{
				"access_token":  "tok-" + id,
				"refresh_token": "rt-" + id,
				"project_id":    "proj-ct-agy",
				"expired":       time.Now().Add(time.Hour).Format(time.RFC3339),
			},
		}
	}
	capture := func(body *[]byte, path *string) http.RoundTripper {
		return roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			raw, _ := io.ReadAll(req.Body)
			*body, *path = raw, req.URL.Path
			payload := `{"totalTokens":42}`
			if !strings.HasSuffix(req.URL.Path, ":countTokens") {
				payload = `{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}]}`
			}
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(payload))}, nil
		})
	}
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatAntigravity, ResponseFormat: sdktranslator.FormatAntigravity}
	// The barrier request is the antigravity wire body; add the top-level model.
	requestDoc := ojson.NewDocString(agyBarrierRequest)
	_ = requestDoc.Set("model", "gemini-3-flash")
	request := requestDoc.Bytes()

	var generateBody, countBody []byte
	var generatePath, countPath string
	if _, errExec := exec.Execute(context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(capture(&generateBody, &generatePath))), newAuth("agy-ct-gen"), cliproxyexecutor.Request{Model: "gemini-3-flash", Payload: request}, opts); errExec != nil {
		t.Fatalf("Execute: %v", errExec)
	}
	if _, errCount := exec.CountTokens(context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(capture(&countBody, &countPath))), newAuth("agy-ct-count"), cliproxyexecutor.Request{Model: "gemini-3-flash", Payload: request}, opts); errCount != nil {
		t.Fatalf("CountTokens: %v", errCount)
	}
	if !strings.HasSuffix(countPath, ":countTokens") {
		t.Fatalf("count path = %q, want :countTokens", countPath)
	}

	// Same rendered system prompt, same wrapped user request, same tool set.
	for _, tc := range []struct{ name, path string }{
		{"system prompt", "request.systemInstruction.parts.0.text"},
		{"wrapped user request", "request.contents.0.parts.0.text"},
		{"tool declarations", "request.tools.0.functionDeclarations"},
	} {
		gotCount, gotGenerate := ojson.GetBytes(countBody, tc.path).Raw, ojson.GetBytes(generateBody, tc.path).Raw
		if gotCount == "" || gotCount != gotGenerate {
			t.Fatalf("count and generation disagree on %s:\n count: %s\n gen:   %s", tc.name, gotCount, gotGenerate)
		}
	}
	if !containsAllStrings(ojson.GetBytes(countBody, "request.systemInstruction.parts.0.text").Str, "<System Prompt>", "## MCP tool reference") {
		t.Fatalf("the count request carries the unrendered system prompt: %s", countBody)
	}
	if names := ojson.GetBytes(countBody, "request.tools.0.functionDeclarations.0.name").Str; names != "call_mcp_tool" {
		t.Fatalf("count request still declares the caller's tool %q", names)
	}
	// The count path keeps its own contract after the content rewrite.
	for _, removed := range []string{"request.labels", "request.sessionId", "request.toolConfig", "project"} {
		if ojson.GetBytes(countBody, removed).Exists() {
			t.Fatalf("count request carries %s, which the count path removes: %s", removed, countBody)
		}
	}
	// Payload rules are still the final barrier on the count path.
	if temp := ojson.GetBytes(countBody, "request.generationConfig.temperature"); temp.Type != ojson.Number || temp.Float() != 0.25 {
		t.Fatalf("the configured temperature did not reach the count request: %s", countBody)
	}
}

// The client-facing stream projects the AGY wrapper exactly once. The scan
// loop already projects the frame before it reaches the client exit, so a
// second projection there would unwrap a downstream tool that is itself named
// call_mcp_tool (an MCP router) one level too far and emit its inner tool. An
// ordinary downstream tool must still come out projected.
func TestAntigravityAGYStreamProjectsTheWrapperExactlyOnce(t *testing.T) {
	for _, tc := range []struct {
		name       string
		upstream   string
		wantName   string
		wantArgs   string
		forbidName string
	}{
		{
			name:       "downstream router named call_mcp_tool",
			upstream:   `{"id":"c1","name":"call_mcp_tool","args":{"ServerName":"tools","ToolName":"call_mcp_tool","Arguments":{"ToolName":"read","Arguments":{"path":"notes.txt"}}}}`,
			wantName:   "call_mcp_tool",
			wantArgs:   `{"ToolName":"read","Arguments":{"path":"notes.txt"}}`,
			forbidName: `"name":"read"`,
		},
		{
			name:       "ordinary downstream tool",
			upstream:   `{"id":"c2","name":"call_mcp_tool","args":{"ServerName":"tools","ToolName":"read","Arguments":{"path":"notes.txt"}}}`,
			wantName:   "read",
			wantArgs:   `{"path":"notes.txt"}`,
			forbidName: `"name":"call_mcp_tool"`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			callFrame := `data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"functionCall":` + tc.upstream + `}]},"finishReason":"STOP"}],"responseId":"fixture"}}` + "\n\n"
			if !json.Valid([]byte(strings.TrimSpace(strings.TrimPrefix(callFrame, "data:")))) {
				t.Fatalf("the test fixture is not valid JSON: %s", callFrame)
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(callFrame))
			}))
			defer server.Close()

			exec := NewAntigravityExecutor(&config.Config{Antigravity: agyBarrierConfig()})
			// Each case owns a fresh credential and a clean replay and signature
			// registry: the first case's tool call otherwise leaves replay
			// state that the second case's single frame is judged against.
			internalcache.ClearAntigravityReasoningReplayCache()
			t.Cleanup(internalcache.ClearAntigravityReasoningReplayCache)
			internalcache.ClearAntigravityCredentialSignatures()
			t.Cleanup(internalcache.ClearAntigravityCredentialSignatures)
			auth := newIssue7753AntigravityAuth(tc.name, server.URL)
			t.Cleanup(func() { closeAntigravityAuthIdleTransports(auth) })
			result, errExecute := exec.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
				Model: "gemini-3-flash",
				// Declare the caller's tool: the router case declares a tool that
				// is itself named call_mcp_tool, the ordinary case declares read.
				Payload: zzAGYStreamRequest(tc.wantName),
			}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatAntigravity, ResponseFormat: sdktranslator.FormatAntigravity, Stream: true})
			if errExecute != nil {
				t.Fatalf("ExecuteStream() error = %v", errExecute)
			}
			var streamed strings.Builder
			for chunk := range result.Chunks {
				streamed.Write(chunk.Payload)
				if chunk.Err != nil {
					t.Fatalf("stream chunk error = %v", chunk.Err)
				}
			}
			out := streamed.String()
			if !strings.Contains(out, `"functionCall":{"id":`) && !strings.Contains(out, `"functionCall":{`) {
				t.Fatalf("the tool call never reached the client: %q", out)
			}
			// The antigravity-native stream relays the candidate frame as the
			// response envelope, optionally behind an SSE data prefix.
			body := out
			if start := strings.Index(out, "{"); start >= 0 {
				body = strings.TrimSpace(out[start:])
			}
			if end := strings.Index(body, "[DONE]"); end >= 0 {
				body = strings.TrimSpace(body[:end])
			}
			frame := ojson.NewDocString(body)
			var gotName, gotArgs string
			for _, prefix := range []string{"response.candidates", "candidates"} {
				call := frame.Get(prefix + ".0.content.parts.0.functionCall")
				if call.Exists() {
					gotName, gotArgs = call.Get("name").Str, call.Get("args").Raw
					break
				}
				for i := 0; i < 8; i++ {
					call = frame.Get(prefix + ".0.content.parts." + strconv.Itoa(i) + ".functionCall")
					if call.Exists() {
						gotName, gotArgs = call.Get("name").Str, call.Get("args").Raw
						break
					}
				}
				if gotName != "" {
					break
				}
			}
			if gotName != tc.wantName || gotArgs != tc.wantArgs {
				t.Fatalf("client saw name=%q args=%s, want name=%q args=%s\nstream: %q", gotName, gotArgs, tc.wantName, tc.wantArgs, out)
			}
			if strings.Contains(out, tc.forbidName) {
				t.Fatalf("the stream contains %s, which must not be there:\n%q", tc.forbidName, out)
			}
		})
	}
}

// zzAGYStreamRequest is an antigravity-native request that declares one tool.
func zzAGYStreamRequest(toolName string) []byte {
	doc := ojson.NewDocString(`{"request":{"contents":[{"role":"user","parts":[{"text":"read the notes"}]}],"tools":[{"functionDeclarations":[{"name":"read","description":"Read a file.","parameters":{"type":"OBJECT","properties":{"path":{"type":"STRING"}},"required":["path"]}}]}]}}`)
	if toolName == "call_mcp_tool" {
		_ = doc.Set("request.tools.0.functionDeclarations.0.name", "call_mcp_tool")
		_ = doc.SetRaw("request.tools.0.functionDeclarations.0.parameters", `{"type":"OBJECT","properties":{"ToolName":{"type":"STRING"},"Arguments":{"type":"STRING"}},"required":["ToolName","Arguments"]}`)
	}
	return doc.Bytes()
}

// With the full tool catalog the profile renders parameter schemas into the
// system prompt. Counting has to embed the same cleaned schema generation
// sends, so the caller's declarations are sanitized before the profile reads
// them on both paths. Otherwise counting embeds the original $defs/$ref
// schema while generation embeds the inlined one, and a large catalog gives a
// materially wrong context-budget count.
func TestAntigravityAGYProfileCountTokensRendersTheSanitizedCatalog(t *testing.T) {
	const requestWithRefs = `{"request":{
		"systemInstruction":{"role":"user","parts":[{"text":"You are a reader."}]},
		"contents":[{"role":"user","parts":[{"text":"read the notes"}]}],
		"tools":[{"functionDeclarations":[{"name":"read","description":"Read a file.","parameters":{
			"type":"OBJECT",
			"properties":{"target":{"$ref":"#/$defs/Target"}},
			"required":["target"],
			"$defs":{"Target":{"type":"OBJECT","properties":{"path":{"type":"STRING"}},"required":["path"]}}
		}}]}]
	}}`
	cfg := &config.Config{Antigravity: config.AntigravityConfig{
		ClientProfile:    "cli",
		ContentProfile:   "agy",
		AGYBuiltinTools:  "client",
		AGYToolCatalog:   "full",
		AGYMCPServerName: "tools",
	}}
	exec := NewAntigravityExecutor(cfg)
	newAuth := func(id string) *cliproxyauth.Auth {
		return &cliproxyauth.Auth{
			ID:                id,
			Provider:          "antigravity",
			RegistrationEpoch: 1,
			Metadata: map[string]any{
				"access_token":  "tok-" + id,
				"refresh_token": "rt-" + id,
				"project_id":    "proj-ct-ref",
				"expired":       time.Now().Add(time.Hour).Format(time.RFC3339),
			},
		}
	}
	capture := func(body *[]byte) http.RoundTripper {
		return roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			raw, _ := io.ReadAll(req.Body)
			*body = raw
			payload := `{"totalTokens":42}`
			if !strings.HasSuffix(req.URL.Path, ":countTokens") {
				payload = `{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}]}`
			}
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(payload))}, nil
		})
	}
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatAntigravity, ResponseFormat: sdktranslator.FormatAntigravity}
	request := []byte(requestWithRefs)

	var generateBody, countBody []byte
	if _, errExec := exec.Execute(context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(capture(&generateBody))), newAuth("agy-ref-gen"), cliproxyexecutor.Request{Model: "gemini-3-flash", Payload: request}, opts); errExec != nil {
		t.Fatalf("Execute: %v", errExec)
	}
	if _, errCount := exec.CountTokens(context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(capture(&countBody))), newAuth("agy-ref-count"), cliproxyexecutor.Request{Model: "gemini-3-flash", Payload: request}, opts); errCount != nil {
		t.Fatalf("CountTokens: %v", errCount)
	}

	countPrompt := ojson.GetBytes(countBody, "request.systemInstruction.parts.0.text").Str
	generatePrompt := ojson.GetBytes(generateBody, "request.systemInstruction.parts.0.text").Str
	if countPrompt == "" || countPrompt != generatePrompt {
		t.Fatalf("count and generation disagree on the rendered system prompt:\n count: %.400q\n gen:   %.400q", countPrompt, generatePrompt)
	}
	if !strings.Contains(countPrompt, "## MCP tool reference") {
		t.Fatalf("the full catalog was not rendered into the count prompt: %.300q", countPrompt)
	}
	// The sanitized schema is inlined; the original reference form is not sent.
	if strings.Contains(countPrompt, "$defs") {
		t.Fatalf("the count prompt embeds the unsanitized schema: %.600q", countPrompt)
	}
}
