package executor

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/MoeForge/moego/ojson"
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
