package executor

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	log "github.com/sirupsen/logrus"
)

func TestAntigravityCustomAgentEnvelopeAndRequestID(t *testing.T) {
	t.Run("custom_agent runs agent envelope, preserves 14 labels in order, and preserves native safetySettings", func(t *testing.T) {
		var capturedBody []byte
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var errRead error
			capturedBody, errRead = io.ReadAll(r.Body)
			if errRead != nil {
				t.Errorf("read request body: %v", errRead)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(`data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}]}}` + "\n\n"))
		}))
		defer server.Close()

		exec := NewAntigravityExecutor(&config.Config{})
		auth := testAntigravityAuth(server.URL)
		auth.ID = t.Name()
		auth.Provider = "antigravity"
		auth.Metadata["project_id"] = "proj-custom-agent"
		cliproxyauth.StoreAntigravityModelEnums(t.Context(), auth, map[string]string{
			"gemini-4-hydrogen-high": "MODEL_GEMINI_4H",
		})

		payload := []byte(`{
			"requestType": "custom_agent",
			"userPromptId": "prompt-sub-1",
			"request": {
				"sessionId": "subagent-sess-1",
				"safetySettings": [{"category": "HARM_CATEGORY_DANGEROUS_CONTENT", "threshold": "BLOCK_ONLY_HIGH"}],
				"labels": {
					"subagent_type": "researcher",
					"siloed": "true",
					"parent_cascade_id": "root-cascade-uuid",
					"root_cascade_id": "root-cascade-uuid",
					"last_execution_id": "exec-77",
					"prompt_cache_keep_alive": "false"
				},
				"contents": [{"role": "user", "parts": [{"text": "inspect repo"}]}]
			}
		}`)

		res, errStream := exec.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
			Model:   "gemini-4-hydrogen-high",
			Payload: payload,
		}, cliproxyexecutor.Options{
			SourceFormat: sdktranslator.FormatAntigravity,
			Stream:       true,
		})
		if errStream != nil {
			t.Fatalf("ExecuteStream() error = %v", errStream)
		}
		for chunk := range res.Chunks {
			if chunk.Err != nil {
				t.Fatalf("stream chunk error = %v", chunk.Err)
			}
		}

		parsed := ojson.ParseBytes(capturedBody)
		if got := parsed.Get("requestType").String(); got != "custom_agent" {
			t.Fatalf("requestType = %q, want %q", got, "custom_agent")
		}
		requestID := parsed.Get("requestId").String()
		segments := strings.Split(requestID, "/")
		if len(segments) != 5 || segments[0] != "custom_agent" || segments[4] != "1" {
			t.Fatalf("custom_agent requestId = %q, want custom_agent/<cascade>/<ms>/<trajectory>/1", requestID)
		}
		if got := parsed.Get("request.safetySettings.0.threshold").String(); got != "BLOCK_ONLY_HIGH" {
			t.Fatalf("native request.safetySettings was not preserved: %s", capturedBody)
		}

		var gotLabelKeys []string
		parsed.Get("request.labels").ForEach(func(k, _ ojson.Result) bool {
			gotLabelKeys = append(gotLabelKeys, k.Str)
			return true
		})
		wantLabelKeys := []string{
			"cascade_id",
			"last_execution_id",
			"last_step_index",
			"model_enum",
			"parent_cascade_id",
			"prompt_cache_keep_alive",
			"request_id",
			"root_cascade_id",
			"siloed",
			"subagent_type",
			"trajectory_id",
			"used_claude",
			"used_claude_conservative",
			"used_non_gemini_model",
		}
		if !slices.Equal(gotLabelKeys, wantLabelKeys) {
			t.Fatalf("request.labels key order = %v, want %v", gotLabelKeys, wantLabelKeys)
		}
	})

	t.Run("13-value requestType whitelist is recognized and preserved verbatim", func(t *testing.T) {
		whitelist := []string{
			"chat",
			"eval",
			"plan",
			"agent",
			"mquery",
			"command",
			"fastapply",
			"checkpoint",
			"custom_agent",
			"context_check",
			"agent_monitoring",
			"antigravity_review",
			"generate_commit_message",
		}
		for _, rt := range whitelist {
			if !isValidAntigravityRequestType(rt) {
				t.Fatalf("isValidAntigravityRequestType(%q) = false, want true", rt)
			}
			doc := ojson.NewDocString(`{"requestType":"` + rt + `","request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
			isAgent := geminiToAntigravityDocForAuth(doc, cliproxyauth.AntigravityModelSelection{ID: "gemini-4-hydrogen-high"}, "proj-wl", nil)
			if got := doc.Get("requestType").String(); got != rt {
				t.Fatalf("requestType %q overwritten to %q", rt, got)
			}
			wantAgent := rt == "agent" || rt == "custom_agent"
			if isAgent != wantAgent {
				t.Fatalf("isAgent for %q = %v, want %v", rt, isAgent, wantAgent)
			}
		}
		if isValidAntigravityRequestType("totally_unknown_type") {
			t.Fatal("expected unknown requestType to return false")
		}
	})

	t.Run("unknown requestType is deleted from final outgoing payload and uses safe agent requestId fallback", func(t *testing.T) {
		var capturedBody []byte
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var errRead error
			capturedBody, errRead = io.ReadAll(r.Body)
			if errRead != nil {
				t.Errorf("read body: %v", errRead)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(`data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}]}}` + "\n\n"))
		}))
		defer server.Close()

		exec := NewAntigravityExecutor(&config.Config{})
		auth := testAntigravityAuth(server.URL)
		auth.ID = t.Name()
		auth.Metadata["project_id"] = "proj-unknown-rt"

		payload := []byte(`{"requestType":"totally_unknown_type","request":{"contents":[{"role":"user","parts":[{"text":"hello"}]}]}}`)
		res, errStream := exec.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
			Model:   "gemini-4-hydrogen-high",
			Payload: payload,
		}, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatAntigravity,
			OriginalRequest: payload,
			Stream:          true,
		})
		if errStream != nil {
			t.Fatalf("ExecuteStream() error = %v", errStream)
		}
		for chunk := range res.Chunks {
			if chunk.Err != nil {
				t.Fatalf("stream chunk error = %v", chunk.Err)
			}
		}

		parsed := ojson.ParseBytes(capturedBody)
		if parsed.Get("requestType").Exists() {
			t.Fatalf("unknown requestType leaked to upstream payload: %s", capturedBody)
		}
		reqID := parsed.Get("requestId").String()
		if !strings.HasPrefix(reqID, "agent/") || strings.HasPrefix(reqID, "/") {
			t.Fatalf("requestId = %q, want safe agent/<uuid> prefix", reqID)
		}
	})

	t.Run("trims padded valid requestType and deduplicates duplicate requestType keys in final serialized bytes", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			payload     string
			wantPresent bool
			wantVal     string
		}{
			{
				name:        "whitespace padded agent",
				payload:     `{"requestType":" agent ","request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`,
				wantPresent: true,
				wantVal:     "agent",
			},
			{
				name:        "duplicate valid then unknown deletes all requestType keys",
				payload:     `{"requestType":"agent","requestType":"bogus_type","request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`,
				wantPresent: false,
			},
			{
				name:        "duplicate unknown then padded custom_agent yields single canonical key",
				payload:     `{"requestType":"bogus_type","requestType":" custom_agent ","request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`,
				wantPresent: true,
				wantVal:     "custom_agent",
			},
			{
				name:        "absent requestType defaults to agent",
				payload:     `{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`,
				wantPresent: true,
				wantVal:     "agent",
			},
			{
				name:        "explicit null requestType is deleted instead of defaulting",
				payload:     `{"requestType":null,"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`,
				wantPresent: false,
			},
			{
				name:        "duplicate valid then null requestType deletes all requestType keys",
				payload:     `{"requestType":"agent","requestType":null,"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`,
				wantPresent: false,
			},
			{
				name:        "non-string numeric requestType is deleted",
				payload:     `{"requestType":123,"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`,
				wantPresent: false,
			},
			{
				name:        "duplicate null then valid custom_agent yields single canonical key",
				payload:     `{"requestType":null,"requestType":" custom_agent ","request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`,
				wantPresent: true,
				wantVal:     "custom_agent",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var capturedBody []byte
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					var errRead error
					capturedBody, errRead = io.ReadAll(r.Body)
					if errRead != nil {
						t.Errorf("read body: %v", errRead)
						return
					}
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = w.Write([]byte(`data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}]}}` + "\n\n"))
				}))
				defer server.Close()

				exec := NewAntigravityExecutor(&config.Config{})
				auth := testAntigravityAuth(server.URL)
				auth.ID = t.Name()
				auth.Metadata["project_id"] = "proj-rt-canon"

				payload := []byte(tc.payload)
				res, errStream := exec.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
					Model:   "gemini-4-hydrogen-high",
					Payload: payload,
				}, cliproxyexecutor.Options{
					SourceFormat:    sdktranslator.FormatAntigravity,
					OriginalRequest: payload,
					Stream:          true,
				})
				if errStream != nil {
					t.Fatalf("ExecuteStream() error = %v", errStream)
				}
				for chunk := range res.Chunks {
					if chunk.Err != nil {
						t.Fatalf("stream chunk error = %v", chunk.Err)
					}
				}

				keyCount := 0
				var lastVal string
				ojson.ParseBytes(capturedBody).ForEach(func(key, val ojson.Result) bool {
					if key.Str == "requestType" {
						keyCount++
						lastVal = val.String()
					}
					return true
				})
				if !tc.wantPresent {
					if keyCount != 0 {
						t.Fatalf("expected 0 requestType keys, got %d (%q); body=%s", keyCount, lastVal, capturedBody)
					}
					return
				}
				if keyCount != 1 || lastVal != tc.wantVal {
					t.Fatalf("requestType count=%d val=%q, want count=1 val=%q; body=%s", keyCount, lastVal, tc.wantVal, capturedBody)
				}
			})
		}
	})

	t.Run("non-string requestType warning logs only JSON type name without raw payload content", func(t *testing.T) {
		var logBuf bytes.Buffer
		prevOut := log.StandardLogger().Out
		prevLevel := log.StandardLogger().GetLevel()
		log.StandardLogger().SetOutput(&logBuf)
		log.StandardLogger().SetLevel(log.WarnLevel)
		defer func() {
			log.StandardLogger().SetOutput(prevOut)
			log.StandardLogger().SetLevel(prevLevel)
		}()

		doc := ojson.NewDocString(`{"requestType":{"secret":"must-not-leak-into-logs"},"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
		geminiToAntigravityDocForAuth(doc, cliproxyauth.AntigravityModelSelection{ID: "gemini-4-hydrogen-high"}, "proj-log-test", &cliproxyauth.Auth{ID: "auth-log-test"})

		if doc.Get("requestType").Exists() {
			t.Fatalf("expected non-string requestType to be deleted, got %s", doc.String())
		}
		logged := logBuf.String()
		if strings.Contains(logged, "must-not-leak-into-logs") {
			t.Fatalf("warning log leaked raw requestType JSON payload: %s", logged)
		}
		if !strings.Contains(logged, "type=JSON") {
			t.Fatalf("warning log missing JSON type name: %s", logged)
		}
	})
}

func TestAntigravityNativeHeaderForwarding(t *testing.T) {
	t.Run("forwards X-Goog-Request-Reason and X-Vertex-AI-LLM-Shared-Request-Type", func(t *testing.T) {
		var capturedHeaders http.Header
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			capturedHeaders = r.Header.Clone()
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(`data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}]}}` + "\n\n"))
		}))
		defer server.Close()

		exec := NewAntigravityExecutor(&config.Config{})
		auth := testAntigravityAuth(server.URL)
		auth.ID = t.Name()
		auth.Metadata["project_id"] = "proj-hdr"

		res, errStream := exec.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
			Model:   "gemini-4-hydrogen-high",
			Payload: []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`),
		}, cliproxyexecutor.Options{
			SourceFormat: sdktranslator.FormatAntigravity,
			Stream:       true,
			Headers: http.Header{
				"X-Goog-Request-Reason":               {"antigravity-subagent"},
				"X-Vertex-AI-LLM-Shared-Request-Type": {"priority"},
			},
		})
		if errStream != nil {
			t.Fatalf("ExecuteStream() error = %v", errStream)
		}
		for chunk := range res.Chunks {
			if chunk.Err != nil {
				t.Fatalf("stream chunk error = %v", chunk.Err)
			}
		}

		if got := capturedHeaders.Get("X-Goog-Request-Reason"); got != "antigravity-subagent" {
			t.Fatalf("X-Goog-Request-Reason = %q, want %q", got, "antigravity-subagent")
		}
		if got := capturedHeaders.Get("X-Vertex-AI-LLM-Shared-Request-Type"); got != "priority" {
			t.Fatalf("X-Vertex-AI-LLM-Shared-Request-Type = %q, want %q", got, "priority")
		}
	})

	t.Run("CountTokens also forwards native headers via shared helps helper", func(t *testing.T) {
		var capturedHeaders http.Header
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			capturedHeaders = r.Header.Clone()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"totalTokens": 12}`))
		}))
		defer server.Close()

		exec := NewAntigravityExecutor(&config.Config{})
		auth := testAntigravityAuth(server.URL)
		auth.ID = t.Name()
		auth.Metadata["project_id"] = "proj-hdr-ct"

		if _, errCount := exec.CountTokens(context.Background(), auth, cliproxyexecutor.Request{
			Model:   "gemini-4-hydrogen-high",
			Payload: []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`),
		}, cliproxyexecutor.Options{
			SourceFormat: sdktranslator.FormatAntigravity,
			Headers: http.Header{
				"X-Goog-Request-Reason":               {"antigravity-count"},
				"X-Vertex-AI-LLM-Shared-Request-Type": {"batch"},
			},
		}); errCount != nil {
			t.Fatalf("CountTokens() error = %v", errCount)
		}
		if got := capturedHeaders.Get("X-Goog-Request-Reason"); got != "antigravity-count" {
			t.Fatalf("CountTokens X-Goog-Request-Reason = %q, want %q", got, "antigravity-count")
		}
		if got := capturedHeaders.Get("X-Vertex-AI-LLM-Shared-Request-Type"); got != "batch" {
			t.Fatalf("CountTokens X-Vertex-AI-LLM-Shared-Request-Type = %q, want %q", got, "batch")
		}
	})

	t.Run("auth custom header attributes take precedence over forwarded headers", func(t *testing.T) {
		var capturedHeaders http.Header
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			capturedHeaders = r.Header.Clone()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}]}}`))
		}))
		defer server.Close()

		exec := NewAntigravityExecutor(&config.Config{})
		auth := testAntigravityAuth(server.URL)
		auth.ID = t.Name()
		auth.Metadata["project_id"] = "proj-hdr-override"
		auth.Attributes["header:X-Goog-Request-Reason"] = "custom-attr-reason"

		_, errExec := exec.Execute(context.Background(), auth, cliproxyexecutor.Request{
			Model:   "gemini-4-hydrogen-high",
			Payload: []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`),
		}, cliproxyexecutor.Options{
			SourceFormat: sdktranslator.FormatAntigravity,
			Headers: http.Header{
				"X-Goog-Request-Reason":               {"incoming-reason"},
				"X-Vertex-AI-LLM-Shared-Request-Type": {"batch"},
			},
		})
		if errExec != nil {
			t.Fatalf("Execute() error = %v", errExec)
		}

		if got := capturedHeaders.Get("X-Goog-Request-Reason"); got != "custom-attr-reason" {
			t.Fatalf("X-Goog-Request-Reason = %q, want custom attr %q", got, "custom-attr-reason")
		}
		if got := capturedHeaders.Get("X-Vertex-AI-LLM-Shared-Request-Type"); got != "batch" {
			t.Fatalf("X-Vertex-AI-LLM-Shared-Request-Type = %q, want %q", got, "batch")
		}
	})
}

func TestAntigravitySubagentAutoPromotionRequestType(t *testing.T) {
	auth := &cliproxyauth.Auth{
		ID:       t.Name(),
		Provider: "antigravity",
		Metadata: map[string]any{"project_id": "proj-subagent-promo"},
	}

	t.Run("empty requestType with distinct root_cascade_id promotes to custom_agent", func(t *testing.T) {
		doc := ojson.NewDocString(`{"request":{"labels":{"cascade_id":"c-child","root_cascade_id":"c-root"},"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
		isAgent := geminiToAntigravityDocForAuth(doc, cliproxyauth.AntigravityModelSelection{ID: "gemini-4-hydrogen-high"}, "proj-subagent-promo", auth)
		if !isAgent {
			t.Fatal("isAgent = false, want true")
		}
		if got := doc.Get("requestType").String(); got != "custom_agent" {
			t.Fatalf("requestType = %q, want custom_agent", got)
		}
		if reqID := doc.Get("requestId").String(); !strings.HasPrefix(reqID, "custom_agent/c-child/") {
			t.Fatalf("requestId = %q, want custom_agent/c-child/...", reqID)
		}
	})

	t.Run("explicit agent requestType with root_cascade_id only promotes to custom_agent with distinct cascade_id", func(t *testing.T) {
		doc := ojson.NewDocString(`{"requestType":"agent","request":{"labels":{"root_cascade_id":"c-root-only"},"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
		isAgent := geminiToAntigravityDocForAuth(doc, cliproxyauth.AntigravityModelSelection{ID: "gemini-4-hydrogen-high"}, "proj-subagent-promo", auth)
		if !isAgent {
			t.Fatal("isAgent = false, want true")
		}
		if got := doc.Get("requestType").String(); got != "custom_agent" {
			t.Fatalf("requestType = %q, want custom_agent", got)
		}
		if got := doc.Get("request.labels.root_cascade_id").String(); got != "c-root-only" {
			t.Fatalf("root_cascade_id = %q, want c-root-only", got)
		}
		if got := doc.Get("request.labels.cascade_id").String(); got == "" || got == "c-root-only" {
			t.Fatalf("cascade_id = %q, want non-empty distinct from c-root-only", got)
		}
		if reqID := doc.Get("requestId").String(); !strings.HasPrefix(reqID, "custom_agent/") {
			t.Fatalf("requestId = %q, want custom_agent/ prefix", reqID)
		}
	})

	t.Run("non-agent and invalid requestTypes and root agents are never promoted", func(t *testing.T) {
		// Same root and cascade stays agent.
		docSame := ojson.NewDocString(`{"requestType":"agent","request":{"labels":{"cascade_id":"c-1","root_cascade_id":"c-1"},"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
		geminiToAntigravityDocForAuth(docSame, cliproxyauth.AntigravityModelSelection{ID: "gemini-4-hydrogen-high"}, "proj-subagent-promo", auth)
		if got := docSame.Get("requestType").String(); got != "agent" {
			t.Fatalf("same cascade/root requestType = %q, want agent", got)
		}

		// web_search stays web_search even with distinct root_cascade_id.
		docSearch := ojson.NewDocString(`{"requestType":"web_search","request":{"labels":{"cascade_id":"c-child","root_cascade_id":"c-root"},"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
		geminiToAntigravityDocForAuth(docSearch, cliproxyauth.AntigravityModelSelection{ID: "gemini-4-hydrogen-high"}, "proj-subagent-promo", auth)
		if got := docSearch.Get("requestType").String(); got != "web_search" {
			t.Fatalf("web_search requestType = %q, want web_search", got)
		}

		// Unknown requestType remains deleted (never promoted).
		docUnknown := ojson.NewDocString(`{"requestType":"bogus_type","request":{"labels":{"cascade_id":"c-child","root_cascade_id":"c-root"},"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
		geminiToAntigravityDocForAuth(docUnknown, cliproxyauth.AntigravityModelSelection{ID: "gemini-4-hydrogen-high"}, "proj-subagent-promo", auth)
		if docUnknown.Get("requestType").Exists() {
			t.Fatalf("unknown requestType must remain deleted, got %q", docUnknown.Get("requestType").String())
		}

		// Image model stays image_gen.
		docImg := ojson.NewDocString(`{"request":{"labels":{"cascade_id":"c-child","root_cascade_id":"c-root"},"contents":[{"role":"user","parts":[{"text":"draw"}]}]}}`)
		geminiToAntigravityDocForAuth(docImg, cliproxyauth.AntigravityModelSelection{ID: "gemini-3-pro-image"}, "proj-subagent-promo", auth)
		if got := docImg.Get("requestType").String(); got != "image_gen" {
			t.Fatalf("image model requestType = %q, want image_gen", got)
		}
	})
}
