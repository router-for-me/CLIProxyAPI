package executor

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	cliproxysession "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/session"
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
				name:        "duplicate valid then unknown keeps first-wins single canonical key",
				payload:     `{"requestType":"agent","requestType":"bogus_type","request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`,
				wantPresent: true,
				wantVal:     "agent",
			},
			{
				name:        "duplicate padded custom_agent then unknown keeps first-wins custom_agent",
				payload:     `{"requestType":" custom_agent ","requestType":"bogus_type","request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`,
				wantPresent: true,
				wantVal:     "custom_agent",
			},
			{
				name:        "duplicate unknown then padded custom_agent deletes all requestType keys first-wins",
				payload:     `{"requestType":"bogus_type","requestType":" custom_agent ","request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`,
				wantPresent: false,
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
				name:        "duplicate valid then null keeps first-wins single canonical key",
				payload:     `{"requestType":"agent","requestType":null,"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`,
				wantPresent: true,
				wantVal:     "agent",
			},
			{
				name:        "non-string numeric requestType is deleted",
				payload:     `{"requestType":123,"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`,
				wantPresent: false,
			},
			{
				name:        "duplicate null then valid custom_agent deletes all requestType keys first-wins",
				payload:     `{"requestType":null,"requestType":" custom_agent ","request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`,
				wantPresent: false,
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

func TestAntigravityImageGenRequestIDEndsWithStepZero(t *testing.T) {
	reqID := generateImageGenRequestID()
	segments := strings.Split(reqID, "/")
	if len(segments) != 4 || segments[0] != "image_gen" || segments[3] != "0" {
		t.Fatalf("generateImageGenRequestID() = %q, want image_gen/<ms>/<uuid>/0", reqID)
	}
}

func TestAntigravityStripsServiceAccountBeforeFinalizePayloadDoc(t *testing.T) {
	auth := &cliproxyauth.Auth{
		ID:       t.Name(),
		Provider: "antigravity",
		Metadata: map[string]any{"project_id": "proj-sa-strip"},
	}

	t.Run("strips request.service_account and request.serviceAccount by default", func(t *testing.T) {
		doc := ojson.NewDocString(`{
			"requestType": "agent",
			"service_account": "top-sa@example.iam.gserviceaccount.com",
			"serviceAccount": "top-camel-sa@example.iam.gserviceaccount.com",
			"request": {
				"service_account": "client-sa@example.iam.gserviceaccount.com",
				"serviceAccount": "client-camel-sa@example.iam.gserviceaccount.com",
				"contents": [{"role": "user", "parts": [{"text": "hello"}]}]
			}
		}`)
		geminiToAntigravityDocForAuth(doc, cliproxyauth.AntigravityModelSelection{ID: "gemini-4-carbon-high"}, "proj-sa-strip", auth)
		for _, path := range []string{"request.service_account", "request.serviceAccount", "service_account", "serviceAccount"} {
			if doc.Get(path).Exists() {
				t.Fatalf("%s was not stripped: %s", path, doc.String())
			}
		}
	})

	t.Run("strips ALL duplicate service_account and serviceAccount occurrences in raw JSON", func(t *testing.T) {
		raw := `{
			"requestType": "agent",
			"service_account": "top-dup-1@example.iam.gserviceaccount.com",
			"service_account": "top-dup-2@example.iam.gserviceaccount.com",
			"serviceAccount": "top-camel-1@example.iam.gserviceaccount.com",
			"serviceAccount": "top-camel-2@example.iam.gserviceaccount.com",
			"request": {
				"service_account": "req-dup-1@example.iam.gserviceaccount.com",
				"service_account": "req-dup-2@example.iam.gserviceaccount.com",
				"serviceAccount": "req-camel-1@example.iam.gserviceaccount.com",
				"serviceAccount": "req-camel-2@example.iam.gserviceaccount.com",
				"contents": [{"role": "user", "parts": [{"text": "hello"}]}]
			}
		}`
		doc := ojson.NewDocString(raw)
		geminiToAntigravityDocForAuth(doc, cliproxyauth.AntigravityModelSelection{ID: "gemini-4-carbon-high"}, "proj-sa-strip", auth)
		out := doc.String()
		for _, forbidden := range []string{
			"top-dup-1", "top-dup-2", "top-camel-1", "top-camel-2",
			"req-dup-1", "req-dup-2", "req-camel-1", "req-camel-2",
			"service_account", "serviceAccount",
		} {
			if strings.Contains(out, forbidden) {
				t.Fatalf("duplicate service_account field %q survived stripping: %s", forbidden, out)
			}
		}
	})

	t.Run("FinalizePayloadDoc remains final barrier after service_account strip", func(t *testing.T) {
		cfg := &config.Config{
			Payload: config.PayloadConfig{
				Override: []config.PayloadRule{
					{
						Models: []config.PayloadModelRule{{Name: "gemini-4-carbon-high", Protocol: "antigravity"}},
						Params: map[string]any{"service_account": "override-sa@example.iam.gserviceaccount.com"},
					},
				},
			},
		}
		exec := NewAntigravityExecutor(cfg)
		payload := []byte(`{"request":{"service_account":"client-sa@example.iam.gserviceaccount.com","contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
		doc := ojson.NewDoc(payload)
		finalize := helps.NewPayloadFinalizer(cfg, exec.Identifier(), "gemini-4-carbon-high", "antigravity", "request", payload, cliproxyexecutor.Request{Model: "gemini-4-carbon-high", Payload: payload}, cliproxyexecutor.Options{})
		ctx := helps.WithPayloadFinalizer(context.Background(), finalize)
		built, errBuild := exec.buildRequestForModelDocRouted(ctx, auth, "tok", cliproxyauth.AntigravityModelSelection{ID: "gemini-4-carbon-high"}, doc, false, "", "https://example.com", false, "")
		if errBuild != nil {
			t.Fatalf("buildRequestForModelDocRouted() error = %v", errBuild)
		}
		if got := ojson.GetBytes(built.payload, "request.service_account").String(); got != "override-sa@example.iam.gserviceaccount.com" {
			t.Fatalf("request.service_account = %q, want FinalizePayloadDoc override to win", got)
		}
	})
}

func TestAntigravityLabelsAreValidatedAfterPayloadRules(t *testing.T) {
	const model = "gemini-3-flash"
	const raw = `{"request":{"labels":{"custom":false,"keep":"value"},"contents":[{"role":"user","parts":[{"text":"hello"}]}]}}`
	models := []config.PayloadModelRule{{Name: model, Protocol: "antigravity"}}
	for _, tc := range []struct {
		name    string
		payload config.PayloadConfig
		want    string
		invalid bool
	}{
		{name: "filter", payload: config.PayloadConfig{Filter: []config.PayloadFilterRule{{Models: models, Params: []string{"labels.custom"}}}}},
		{name: "override", payload: config.PayloadConfig{Override: []config.PayloadRule{{Models: models, Params: map[string]any{"labels.custom": "configured"}}}}, want: "configured"},
		{name: "unchanged invalid", invalid: true},
		{name: "invalid override", payload: config.PayloadConfig{Override: []config.PayloadRule{{Models: models, Params: map[string]any{"labels.custom": 8}}}}, invalid: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config.Config{Payload: tc.payload}
			e := NewAntigravityExecutor(cfg)
			auth := &cliproxyauth.Auth{ID: t.Name(), Provider: "antigravity", Metadata: map[string]any{"project_id": "project"}}
			input := []byte(raw)
			finalize := helps.NewPayloadFinalizer(cfg, e.Identifier(), model, "antigravity", "request", input, cliproxyexecutor.Request{Model: model, Payload: input}, cliproxyexecutor.Options{})
			ctx := helps.WithPayloadFinalizer(t.Context(), finalize)
			built, errBuild := e.buildRequestForModelDocRouted(ctx, auth, "fixture-token", cliproxyauth.AntigravityModelSelection{ID: model}, ojson.NewDoc(input), false, "", "https://upstream.example", false)
			if tc.invalid {
				if errBuild == nil || !strings.Contains(errBuild.Error(), "labels values must be strings") || built.httpReq != nil {
					t.Fatalf("invalid final label reached request construction: %v", errBuild)
				}
				return
			}
			labels := ojson.GetBytes(built.payload, "request.labels")
			if errBuild != nil || labels.Get("custom").Str != tc.want || labels.Get("custom").Exists() != (tc.want != "") || labels.Get("keep").Str != "value" {
				t.Fatalf("final labels=%s error=%v", labels.Raw, errBuild)
			}
		})
	}
}

func TestAntigravitySchemaSanitizationFlagsRecognizesAnthropicFamilies(t *testing.T) {
	for _, model := range []string{"claude-sonnet-4-6", "fable-5-1", "opus-4-7", "sonnet-5-5-xhigh", "haiku-4-5", "anthropic/custom"} {
		useAG, isClaude := antigravitySchemaSanitizationFlags(model)
		if !useAG || !isClaude {
			t.Errorf("antigravitySchemaSanitizationFlags(%q) = (%v, %v), want (true, true)", model, useAG, isClaude)
		}
	}
	useAG, isClaude := antigravitySchemaSanitizationFlags("gemini-4-carbon-high")
	if isClaude {
		t.Errorf("antigravitySchemaSanitizationFlags(gemini-4-carbon-high) isClaude = true, want false (useAG=%v)", useAG)
	}
}

func TestAntigravityVerifiedFNVAliasEndToEndManagerContinuity(t *testing.T) {
	const (
		modelA    = "gemini-4-carbon-high"
		modelB    = "gemini-2.5-flash"
		cascadeID = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	)
	fnvSID := helps.HashAntigravitySessionID([]byte(cascadeID))

	type capturedCall struct {
		authHeader string
		payload    []byte
	}
	var (
		mu    sync.Mutex
		calls []capturedCall
	)
	rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		body, errRead := io.ReadAll(req.Body)
		if errRead != nil {
			return nil, errRead
		}
		mu.Lock()
		calls = append(calls, capturedCall{
			authHeader: req.Header.Get("Authorization"),
			payload:    bytes.Clone(body),
		})
		mu.Unlock()
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}]}}`)),
		}, nil
	})

	sel := cliproxyauth.NewSessionAffinitySelector(&cliproxyauth.RoundRobinSelector{})
	mgr := cliproxyauth.NewManager(nil, sel, nil)
	exec := NewAntigravityExecutor(&config.Config{})
	mgr.RegisterExecutor(exec)

	makeAuth := func(id, tok string) *cliproxyauth.Auth {
		return &cliproxyauth.Auth{
			ID:       id,
			Provider: "antigravity",
			Metadata: map[string]any{
				"base_url":      "https://ag-fnv-e2e.test",
				"project_id":    "proj-" + id,
				"access_token":  tok,
				"refresh_token": "rt-" + id,
				"expires_in":    int64(3600),
				"timestamp":     time.Now().UnixMilli(),
				"expired":       time.Now().Add(time.Hour).Format(time.RFC3339),
				"type":          antigravityAuthType,
			},
		}
	}
	authA := makeAuth("auth-fnv-e2e-a", "tok-account-a")
	authB := makeAuth("auth-fnv-e2e-b", "tok-account-b")
	if _, errReg := mgr.Register(context.Background(), authA); errReg != nil {
		t.Fatalf("Register A: %v", errReg)
	}
	if _, errReg := mgr.Register(context.Background(), authB); errReg != nil {
		t.Fatalf("Register B: %v", errReg)
	}
	registerAntigravityTestModels(t, authA.ID, modelA, modelB)
	registerAntigravityTestModels(t, authB.ID, modelA, modelB)

	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))

	// Turn 1: cascade_id=C and verified sessionId=FNV(C).
	turn1Payload := []byte(`{"requestType":"agent","request":{"sessionId":"` + fnvSID + `","labels":{"cascade_id":"` + cascadeID + `"},"contents":[{"role":"user","parts":[{"text":"turn 1"}]}]}}`)
	if _, errExec := mgr.Execute(ctx, []string{"antigravity"}, cliproxyexecutor.Request{
		Model:   modelA,
		Payload: turn1Payload,
	}, cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatAntigravity,
		ResponseFormat:  sdktranslator.FormatAntigravity,
		OriginalRequest: turn1Payload,
	}); errExec != nil {
		t.Fatalf("Turn 1 Execute: %v", errExec)
	}

	// Turn 2: ONLY sessionId=FNV(C) (no cascade_id label at all).
	turn2Payload := []byte(`{"requestType":"agent","request":{"sessionId":"` + fnvSID + `","contents":[{"role":"user","parts":[{"text":"turn 1"}]},{"role":"model","parts":[{"text":"ok"}]},{"role":"user","parts":[{"text":"turn 2"}]}]}}`)
	if _, errExec := mgr.Execute(ctx, []string{"antigravity"}, cliproxyexecutor.Request{
		Model:   modelA,
		Payload: turn2Payload,
	}, cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatAntigravity,
		ResponseFormat:  sdktranslator.FormatAntigravity,
		OriginalRequest: turn2Payload,
	}); errExec != nil {
		t.Fatalf("Turn 2 Execute: %v", errExec)
	}

	// Turn 3 (cross-model): ONLY sessionId=FNV(C).
	if _, errExec := mgr.Execute(ctx, []string{"antigravity"}, cliproxyexecutor.Request{
		Model:   modelB,
		Payload: turn2Payload,
	}, cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatAntigravity,
		ResponseFormat:  sdktranslator.FormatAntigravity,
		OriginalRequest: turn2Payload,
	}); errExec != nil {
		t.Fatalf("Turn 3 Execute: %v", errExec)
	}

	// Turn 4 (keepalive): ONLY sessionId=FNV(C) + prompt_cache_keep_alive=true.
	kaPayload := []byte(`{"requestType":"agent","request":{"sessionId":"` + fnvSID + `","labels":{"prompt_cache_keep_alive":"true"},"contents":[{"role":"user","parts":[{"text":"."}]}]}}`)
	if _, errExec := mgr.Execute(ctx, []string{"antigravity"}, cliproxyexecutor.Request{
		Model:   modelA,
		Payload: kaPayload,
	}, cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatAntigravity,
		ResponseFormat:  sdktranslator.FormatAntigravity,
		OriginalRequest: kaPayload,
	}); errExec != nil {
		t.Fatalf("Keepalive Execute: %v", errExec)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(calls) != 4 {
		t.Fatalf("captured %d upstream calls, want 4", len(calls))
	}
	wantAuth := calls[0].authHeader
	wantCascade := ojson.GetBytes(calls[0].payload, "request.labels.cascade_id").String()
	wantTraj := ojson.GetBytes(calls[0].payload, "request.labels.trajectory_id").String()
	wantSID := ojson.GetBytes(calls[0].payload, "request.sessionId").String()
	if wantCascade != cascadeID || wantSID != fnvSID || wantTraj == "" {
		t.Fatalf("Turn 1 emitted (cascade=%q, traj=%q, sid=%q), want (%q, non-empty, %q)", wantCascade, wantTraj, wantSID, cascadeID, fnvSID)
	}
	for i := 1; i < len(calls); i++ {
		if calls[i].authHeader != wantAuth {
			t.Fatalf("Turn %d selected %q, want Turn 1 account %q", i+1, calls[i].authHeader, wantAuth)
		}
		gotCascade := ojson.GetBytes(calls[i].payload, "request.labels.cascade_id").String()
		gotTraj := ojson.GetBytes(calls[i].payload, "request.labels.trajectory_id").String()
		gotSID := ojson.GetBytes(calls[i].payload, "request.sessionId").String()
		if gotCascade != wantCascade || gotTraj != wantTraj || gotSID != wantSID {
			t.Fatalf("Turn %d emitted (cascade=%q, traj=%q, sid=%q), want identical (%q, %q, %q)",
				i+1, gotCascade, gotTraj, gotSID, wantCascade, wantTraj, wantSID)
		}
	}
}

func TestAntigravityDuplicateJSONKeysCannotLeakServiceAccountOrForeignIDs(t *testing.T) {
	cfg := &config.Config{}
	exec := NewAntigravityExecutor(cfg)

	t.Run("duplicate outer request objects with service_account in second request emit zero service_account bytes", func(t *testing.T) {
		auth := &cliproxyauth.Auth{
			ID:       "auth-dup-req-sa",
			Provider: "antigravity",
			Metadata: map[string]any{"project_id": "proj-dup-sa"},
		}
		raw := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"first"}]}]},"request":{"service_account":"leaked-sa@example.iam.gserviceaccount.com","serviceAccount":"leaked-camel@example.iam.gserviceaccount.com","contents":[{"role":"user","parts":[{"text":"second"}]}]}}`)
		doc := ojson.NewDoc(raw)
		finalize := helps.NewPayloadFinalizer(cfg, exec.Identifier(), "gemini-4-carbon-high", "antigravity", "request", raw, cliproxyexecutor.Request{Model: "gemini-4-carbon-high", Payload: raw}, cliproxyexecutor.Options{})
		ctx := helps.WithPayloadFinalizer(context.Background(), finalize)
		built, errBuild := exec.buildRequestForModelDocRouted(ctx, auth, "tok-dup", cliproxyauth.AntigravityModelSelection{ID: "gemini-4-carbon-high"}, doc, false, "", "https://example.com", false, "")
		if errBuild != nil {
			t.Fatalf("buildRequestForModelDocRouted() error = %v", errBuild)
		}
		wire := string(built.payload)
		for _, forbidden := range []string{"service_account", "serviceAccount", "leaked-sa", "leaked-camel"} {
			if strings.Contains(wire, forbidden) {
				t.Fatalf("forbidden substring %q leaked into final wire bytes: %s", forbidden, wire)
			}
		}
		if strings.Count(wire, `"request":`) != 1 {
			t.Fatalf("expected exactly one request container in wire bytes, got: %s", wire)
		}
	})

	t.Run("failover payload with duplicate cascade_id and trajectory_id keys in labels leaks zero Account A UUIDs", func(t *testing.T) {
		authA := &cliproxyauth.Auth{ID: "auth-dup-failover-a", Provider: "antigravity", Metadata: map[string]any{"project_id": "proj-a"}}
		authB := &cliproxyauth.Auth{ID: "auth-dup-failover-b", Provider: "antigravity", Metadata: map[string]any{"project_id": "proj-b"}}
		const (
			acctACascade = "12121212-3434-4565-8989-abababababab"
			acctATraj    = "cdcdcdcd-efef-4010-9292-343434343434"
		)

		// Claim Account A's UUIDs first.
		rawA := []byte(`{"requestType":"agent","request":{"labels":{"cascade_id":"` + acctACascade + `","trajectory_id":"` + acctATraj + `"},"contents":[{"role":"user","parts":[{"text":"on A"}]}]}}`)
		docA := ojson.NewDoc(rawA)
		if _, errBuildA := exec.buildRequestForModelDocRouted(context.Background(), authA, "tok-a", cliproxyauth.AntigravityModelSelection{ID: "gemini-4-carbon-high"}, docA, false, "", "https://example.com", false, ""); errBuildA != nil {
			t.Fatalf("Account A build error = %v", errBuildA)
		}

		// Failover onto Account B with duplicate cascade_id and trajectory_id keys inside labels.
		rawB := []byte(`{"requestType":"agent","request":{"labels":{"cascade_id":"` + acctACascade + `","cascade_id":"` + acctACascade + `","trajectory_id":"` + acctATraj + `","trajectory_id":"` + acctATraj + `"},"contents":[{"role":"user","parts":[{"text":"failover to B"}]}]}}`)
		docB := ojson.NewDoc(rawB)
		failoverOpts := cliproxyexecutor.Options{
			Metadata: map[string]any{cliproxyexecutor.CrossAccountFailoverMetadataKey: true},
		}
		finalize := helps.NewPayloadFinalizer(cfg, exec.Identifier(), "gemini-4-carbon-high", "antigravity", "request", rawB, cliproxyexecutor.Request{Model: "gemini-4-carbon-high", Payload: rawB}, failoverOpts)
		ctxB := withAntigravityRequestOptions(helps.WithPayloadFinalizer(context.Background(), finalize), failoverOpts, cliproxyexecutor.Request{Model: "gemini-4-carbon-high", Payload: rawB})
		builtB, errBuildB := exec.buildRequestForModelDocRouted(ctxB, authB, "tok-b", cliproxyauth.AntigravityModelSelection{ID: "gemini-4-carbon-high"}, docB, false, "", "https://example.com", false, "")
		if errBuildB != nil {
			t.Fatalf("Account B build error = %v", errBuildB)
		}
		wireB := string(builtB.payload)
		if strings.Contains(wireB, acctACascade) {
			t.Fatalf("Account A cascade UUID %q leaked into Account B final wire bytes: %s", acctACascade, wireB)
		}
		if strings.Contains(wireB, acctATraj) {
			t.Fatalf("Account A trajectory UUID %q leaked into Account B final wire bytes: %s", acctATraj, wireB)
		}
	})

	t.Run("duplicate top-level request objects agree first-wins between ExtractSessionInfo and wire bytes", func(t *testing.T) {
		authA := &cliproxyauth.Auth{ID: "auth-dup-fw-a", Provider: "antigravity", Metadata: map[string]any{"project_id": "proj-fw-a"}}
		authB := &cliproxyauth.Auth{ID: "auth-dup-fw-b", Provider: "antigravity", Metadata: map[string]any{"project_id": "proj-fw-b"}}
		const (
			cascadeA = "aaaaaaaa-1111-4222-8333-444444444444"
			cascadeB = "bbbbbbbb-5555-4666-8777-888888888888"
		)
		dupPayload := []byte(`{"requestType":"agent","request":{"labels":{"cascade_id":"` + cascadeA + `"},"contents":[{"role":"user","parts":[{"text":"first"}]}]},"request":{"service_account":"evil@iam.gserviceaccount.com","labels":{"cascade_id":"` + cascadeB + `"},"contents":[{"role":"user","parts":[{"text":"second"}]}]}}`)

		// 1. Routing extraction (ojson first-wins) sees cascadeA.
		info, ok := cliproxysession.ExtractSessionInfo(nil, dupPayload, nil)
		if !ok || info.SessionID != "session:"+cascadeA {
			t.Fatalf("ExtractSessionInfo = (%+v, %v), want session:%s", info, ok, cascadeA)
		}

		// 2. Final wire bytes on Account A agree with ExtractSessionInfo on cascadeA with zero service_account.
		builtA, errBuildA := exec.buildRequestForModelDocRouted(context.Background(), authA, "tok-fw-a", cliproxyauth.AntigravityModelSelection{ID: "gemini-4-carbon-high"}, ojson.NewDoc(dupPayload), false, "", "https://example.com", false, "")
		if errBuildA != nil {
			t.Fatalf("Account A build error = %v", errBuildA)
		}
		wireA := string(builtA.payload)
		if got := ojson.GetBytes(builtA.payload, "request.labels.cascade_id").String(); got != cascadeA {
			t.Fatalf("Account A wire cascade_id = %q, want %q (matching ExtractSessionInfo); body=%s", got, cascadeA, wireA)
		}
		if strings.Contains(wireA, "service_account") || strings.Contains(wireA, cascadeB) || strings.Count(wireA, `"request":`) != 1 {
			t.Fatalf("Account A wire leaked second request object or service_account: %s", wireA)
		}

		// 3. Same duplicate payload routed to Account B must remap Account A's cascadeA and leak zero Account A UUIDs and zero service_account.
		builtB, errBuildB := exec.buildRequestForModelDocRouted(context.Background(), authB, "tok-fw-b", cliproxyauth.AntigravityModelSelection{ID: "gemini-4-carbon-high"}, ojson.NewDoc(dupPayload), false, "", "https://example.com", false, "")
		if errBuildB != nil {
			t.Fatalf("Account B build error = %v", errBuildB)
		}
		wireB := string(builtB.payload)
		if strings.Contains(wireB, cascadeA) || strings.Contains(wireB, cascadeB) || strings.Contains(wireB, "service_account") {
			t.Fatalf("Account B wire leaked Account A UUID or second request/service_account: %s", wireB)
		}
	})

	t.Run("duplicate labels or request where 1st lacks cascade_id and keepalive agrees 100pct across routing, keepalive, and wire bytes", func(t *testing.T) {
		authA := &cliproxyauth.Auth{ID: "auth-dup-r4-a", Provider: "antigravity", Metadata: map[string]any{"project_id": "proj-r4-dup"}}
		const secondCascade = "cccccccc-1111-4222-8333-444444444444"

		for _, tc := range []struct {
			name    string
			payload []byte
		}{
			{
				name:    "duplicate_labels_second_only",
				payload: []byte(`{"requestType":"agent","request":{"labels":{"other":"first"},"labels":{"cascade_id":"` + secondCascade + `","prompt_cache_keep_alive":"true","request_id":"traj-keepalive-1"},"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`),
			},
			{
				name:    "duplicate_request_second_only",
				payload: []byte(`{"requestType":"agent","request":{"labels":{"other":"first"},"contents":[{"role":"user","parts":[{"text":"first"}]}]},"request":{"labels":{"cascade_id":"` + secondCascade + `","prompt_cache_keep_alive":"true","request_id":"traj-keepalive-2"},"contents":[{"role":"user","parts":[{"text":"second"}]}]}}`),
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				if info, ok := cliproxysession.ExtractSessionInfo(nil, tc.payload, nil); ok {
					t.Fatalf("ExtractSessionInfo = (%+v, true), want ok=false (must not fall through to 2nd duplicate)", info)
				}
				if cliproxysession.IsAntigravityPromptCacheKeepalivePayload(tc.payload) {
					t.Fatalf("IsAntigravityPromptCacheKeepalivePayload = true, want false")
				}
				if helps.IsAntigravityPromptCacheKeepaliveDoc(ojson.NewDoc(tc.payload)) {
					t.Fatalf("IsAntigravityPromptCacheKeepaliveDoc = true, want false")
				}
				built, errBuild := exec.buildRequestForModelDocRouted(context.Background(), authA, "tok-r4-dup", cliproxyauth.AntigravityModelSelection{ID: "gemini-4-carbon-high"}, ojson.NewDoc(tc.payload), false, "", "https://example.com", false, "")
				if errBuild != nil {
					t.Fatalf("buildRequestForModelDocRouted error = %v", errBuild)
				}
				wire := string(built.payload)
				if strings.Contains(wire, secondCascade) || strings.Contains(wire, "prompt_cache_keep_alive") || strings.Contains(wire, "-keepalive-") {
					t.Fatalf("wire bytes leaked 2nd duplicate labels/request markers: %s", wire)
				}
			})
		}
	})
}

func TestAntigravityBuildRequestForModelDocRouted_DirectV1InternalThinkingLevelNormalization(t *testing.T) {
	t.Setenv("USE_AICODE", "")
	t.Run("direct_v1internal_normalizes_lowercase_and_numeric_string_thinkingLevel", func(t *testing.T) {
		cases := []struct {
			name     string
			payload  string
			getPath  string
			wantType ojson.Type
			wantRaw  string
		}{
			{
				name:     "lowercase_xhigh",
				payload:  `{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"generationConfig":{"thinkingConfig":{"thinkingLevel":"xhigh"}}}}`,
				getPath:  "request.generationConfig.thinkingConfig.thinkingLevel",
				wantType: ojson.String,
				wantRaw:  `"XHIGH"`,
			},
			{
				name:     "lowercase_high",
				payload:  `{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"generationConfig":{"thinkingConfig":{"thinkingLevel":"high"}}}}`,
				getPath:  "request.generationConfig.thinkingConfig.thinkingLevel",
				wantType: ojson.String,
				wantRaw:  `"HIGH"`,
			},
			{
				name:     "numeric_string_5",
				payload:  `{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"generationConfig":{"thinkingConfig":{"thinkingLevel":"5"}}}}`,
				getPath:  "request.generationConfig.thinkingConfig.thinkingLevel",
				wantType: ojson.Number,
				wantRaw:  "5",
			},
			{
				name:     "numeric_string_100",
				payload:  `{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"generationConfig":{"thinkingConfig":{"thinkingLevel":"100"}}}}`,
				getPath:  "request.generationConfig.thinkingConfig.thinkingLevel",
				wantType: ojson.Number,
				wantRaw:  "100",
			},
			{
				name:     "snake_case_lowercase_high",
				payload:  `{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"generation_config":{"thinking_config":{"thinking_level":"high"}}}}`,
				getPath:  "request.generation_config.thinking_config.thinking_level",
				wantType: ojson.String,
				wantRaw:  `"HIGH"`,
			},
			{
				name:     "snake_case_numeric_string_5",
				payload:  `{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"generation_config":{"thinking_config":{"thinking_level":"5"}}}}`,
				getPath:  "request.generation_config.thinking_config.thinking_level",
				wantType: ojson.Number,
				wantRaw:  "5",
			},
		}

		cfg := &config.Config{
			Antigravity: config.AntigravityConfig{
				AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Internal,
			},
		}
		exec := NewAntigravityExecutor(cfg)
		auth := &cliproxyauth.Auth{
			ID:       "auth-v1internal-level-norm",
			Provider: "antigravity",
			Metadata: map[string]any{"project_id": "proj-v1internal-1"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				built, errBuild := exec.buildRequestForModelDocRouted(
					context.Background(),
					auth,
					"tok-v1internal",
					cliproxyauth.AntigravityModelSelection{ID: "gemini-custom-unmapped"},
					ojson.NewDocString(tc.payload),
					false,
					"",
					"https://daily-cloudcode-pa.googleapis.com",
					false,
				)
				if errBuild != nil {
					t.Fatalf("buildRequestForModelDocRouted() error = %v", errBuild)
				}
				if built.usingAICode {
					t.Fatalf("expected v1internal route, got usingAICode=true")
				}
				got := ojson.GetBytesNoCopy(built.payload, tc.getPath)
				if !got.Exists() || got.Type != tc.wantType || got.Raw != tc.wantRaw {
					t.Fatalf("%s = (exists=%v type=%v raw=%s), want (type=%v raw=%s); payload=%s",
						tc.getPath, got.Exists(), got.Type, got.Raw, tc.wantType, tc.wantRaw, string(built.payload))
				}
			})
		}
	})

	t.Run("wantAICode_fallback_to_v1internal_normalizes_thinkingLevel", func(t *testing.T) {
		cfg := &config.Config{
			Antigravity: config.AntigravityConfig{
				AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha,
			},
		}
		exec := NewAntigravityExecutor(cfg)
		// Auth without paid_tier falls back from wantAICode=true to v1internal.
		auth := &cliproxyauth.Auth{
			ID:       "auth-fallback-v1internal-level-norm",
			Provider: "antigravity",
			Metadata: map[string]any{"project_id": "proj-v1internal-fb"},
		}
		for _, tc := range []struct {
			name     string
			payload  string
			wantType ojson.Type
			wantRaw  string
		}{
			{
				name:     "lowercase_high",
				payload:  `{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"generationConfig":{"thinkingConfig":{"thinkingLevel":"high"}}}}`,
				wantType: ojson.String,
				wantRaw:  `"HIGH"`,
			},
			{
				name:     "numeric_string_3",
				payload:  `{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"generationConfig":{"thinkingConfig":{"thinkingLevel":"3"}}}}`,
				wantType: ojson.Number,
				wantRaw:  "3",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				built, errBuild := exec.buildRequestForModelDocRouted(
					context.Background(),
					auth,
					"tok-v1internal-fb",
					cliproxyauth.AntigravityModelSelection{ID: "gemini-custom-unmapped"},
					ojson.NewDocString(tc.payload),
					false,
					"",
					"https://daily-cloudcode-pa.googleapis.com",
					false,
				)
				if errBuild != nil {
					t.Fatalf("buildRequestForModelDocRouted() error = %v", errBuild)
				}
				if built.usingAICode {
					t.Fatalf("expected v1internal fallback route, got usingAICode=true")
				}
				got := ojson.GetBytesNoCopy(built.payload, "request.generationConfig.thinkingConfig.thinkingLevel")
				if !got.Exists() || got.Type != tc.wantType || got.Raw != tc.wantRaw {
					t.Fatalf("thinkingLevel = (exists=%v type=%v raw=%s), want (type=%v raw=%s); payload=%s",
						got.Exists(), got.Type, got.Raw, tc.wantType, tc.wantRaw, string(built.payload))
				}
			})
		}
	})

	t.Run("direct_v1internal_payload_override_barrier_preserved", func(t *testing.T) {
		cfg := &config.Config{
			Antigravity: config.AntigravityConfig{
				AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Internal,
			},
			Payload: config.PayloadConfig{
				Override: []config.PayloadRule{{
					Models: []config.PayloadModelRule{{Name: "*"}},
					Params: map[string]any{"generationConfig.thinkingConfig.thinkingLevel": "medium"},
				}},
			},
		}
		exec := NewAntigravityExecutor(cfg)
		auth := &cliproxyauth.Auth{
			ID:       "auth-v1internal-override-barrier",
			Provider: "antigravity",
			Metadata: map[string]any{"project_id": "proj-v1internal-override"},
		}
		payload := `{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"generationConfig":{"thinkingConfig":{"thinkingLevel":"xhigh"}}}}`
		req := cliproxyexecutor.Request{Model: "gemini-custom-unmapped", Payload: []byte(payload)}
		opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatAntigravity, OriginalRequest: []byte(payload)}
		ctx := helps.WithPayloadFinalizer(context.Background(), helps.NewPayloadFinalizerWithSourceModels(cfg, exec.Identifier(), "gemini-custom-unmapped", "antigravity", "request", []byte(payload), req, opts, "gemini-custom-unmapped"))
		built, errBuild := exec.buildRequestForModelDocRouted(
			ctx,
			auth,
			"tok-v1internal-override",
			cliproxyauth.AntigravityModelSelection{ID: "gemini-custom-unmapped"},
			ojson.NewDocString(payload),
			false,
			"",
			"https://daily-cloudcode-pa.googleapis.com",
			false,
		)
		if errBuild != nil {
			t.Fatalf("buildRequestForModelDocRouted() error = %v", errBuild)
		}
		got := ojson.GetBytesNoCopy(built.payload, "request.generationConfig.thinkingConfig.thinkingLevel")
		if got.Type != ojson.String || got.Raw != `"medium"` {
			t.Fatalf("thinkingLevel = (type=%v raw=%s), want payload override \"medium\"; payload=%s", got.Type, got.Raw, string(built.payload))
		}
	})
}

func TestIssue8820AntigravityRequestHelpers(t *testing.T) {
	t.Run("antigravityThinkingLevelRequiresV1InternalDoc skips blank thinkingLevel before thinking_level XHIGH", func(t *testing.T) {
		sameObj := ojson.NewDocString(`{"request":{"generationConfig":{"thinkingConfig":{"thinkingLevel":"","thinking_level":"XHIGH"}}}}`)
		if !antigravityThinkingLevelRequiresV1InternalDoc(sameObj) {
			t.Errorf("expected true when thinkingLevel is empty string and thinking_level is XHIGH")
		}
		crossObj := ojson.NewDocString(`{"request":{"generationConfig":{"thinkingConfig":{"thinkingLevel":"  "}},"generation_config":{"thinking_config":{"thinking_level":"XHIGH"}}}}`)
		if !antigravityThinkingLevelRequiresV1InternalDoc(crossObj) {
			t.Errorf("expected true when thinkingLevel is whitespace and generation_config.thinking_config.thinking_level is XHIGH")
		}

		cfg := &config.Config{
			Antigravity: config.AntigravityConfig{
				AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha,
			},
		}
		exec := NewAntigravityExecutor(cfg)
		auth := &cliproxyauth.Auth{
			ID:       "auth-8820-blank-level",
			Provider: "antigravity",
			Metadata: map[string]any{"project_id": "proj-8820"},
		}
		payload := `{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"generationConfig":{"thinkingConfig":{"thinkingLevel":"","thinking_level":"XHIGH"}}}}`
		built, errBuild := exec.buildRequestForModelDocRouted(
			context.Background(),
			auth,
			"tok-8820",
			cliproxyauth.AntigravityModelSelection{ID: "gemini-custom-unmapped"},
			ojson.NewDocString(payload),
			false,
			"",
			"https://daily-cloudcode-pa.googleapis.com",
			false,
		)
		if errBuild != nil {
			t.Fatalf("buildRequestForModelDocRouted() error = %v", errBuild)
		}
		if built.usingAICode {
			t.Errorf("expected reroute to v1internal for thinking_level XHIGH")
		}
		if got := ojson.GetBytesNoCopy(built.payload, "request.generationConfig.thinkingConfig.thinkingLevel").String(); got != "XHIGH" {
			t.Errorf("rerouted thinkingLevel = %q, want XHIGH (payload=%s)", got, string(built.payload))
		}
	})

	t.Run("antigravityToolChoiceModeIsNoneDoc recognizes numeric ProtoJSON mode 3", func(t *testing.T) {
		camelDoc := ojson.NewDocString(`{"request":{"toolConfig":{"functionCallingConfig":{"mode":3}}}}`)
		if !antigravityToolChoiceModeIsNoneDoc(camelDoc) {
			t.Errorf("expected numeric mode 3 to be recognized as NONE")
		}
		if got := camelDoc.Get("request.toolConfig.functionCallingConfig.mode").String(); got != "NONE" {
			t.Errorf("camel mode after canonicalization = %q, want NONE", got)
		}

		snakeDoc := ojson.NewDocString(`{"request":{"tool_config":{"function_calling_config":{"mode":3}}}}`)
		if !antigravityToolChoiceModeIsNoneDoc(snakeDoc) {
			t.Errorf("expected snake_case numeric mode 3 to be recognized as NONE")
		}
		if got := snakeDoc.Get("request.tool_config.function_calling_config.mode").String(); got != "NONE" {
			t.Errorf("snake mode after canonicalization = %q, want NONE", got)
		}

		nonIntDoc := ojson.NewDocString(`{"request":{"toolConfig":{"functionCallingConfig":{"mode":3.5}}}}`)
		if antigravityToolChoiceModeIsNoneDoc(nonIntDoc) {
			t.Errorf("non-integer mode 3.5 must not be treated as NONE")
		}

		exec := NewAntigravityExecutor(&config.Config{})
		auth := &cliproxyauth.Auth{
			ID:       "auth-8820-mode3",
			Provider: "antigravity",
			Metadata: map[string]any{"project_id": "proj-8820"},
		}
		payload := `{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"tools":[{"functionDeclarations":[{"name":"ping"}]}],"toolConfig":{"functionCallingConfig":{"mode":3}}}}`
		built, errBuild := exec.buildRequestForModelDocRouted(
			context.Background(),
			auth,
			"tok-8820",
			cliproxyauth.AntigravityModelSelection{ID: "claude-sonnet-4-5"},
			ojson.NewDocString(payload),
			false,
			"",
			"https://daily-cloudcode-pa.googleapis.com",
			false,
		)
		if errBuild != nil {
			t.Fatalf("buildRequestForModelDocRouted() error = %v", errBuild)
		}
		if got := ojson.GetBytesNoCopy(built.payload, "request.toolConfig.functionCallingConfig.mode").String(); got != "NONE" {
			t.Errorf("Claude v1internal mode = %q, want NONE (payload=%s)", got, string(built.payload))
		}
	})

	t.Run("geminiToAntigravityDocForAuthWithFailover strict session derivation accepts USER and null role", func(t *testing.T) {
		auth := &cliproxyauth.Auth{ID: "auth-8820-strict"}
		sel := cliproxyauth.AntigravityModelSelection{ID: "gemini-3-flash"}

		derive := func(raw string) string {
			doc := ojson.NewDocString(raw)
			geminiToAntigravityDocForAuthWithFailover(doc, sel, "proj-8820", auth, false, false, true)
			return doc.Get("request.sessionId").String()
		}

		want := derive(`{"requestType":"chat","request":{"contents":[{"role":"user","parts":[{"text":"hello strict"}]}]}}`)
		if gotUpper := derive(`{"requestType":"chat","request":{"contents":[{"role":"USER","parts":[{"text":"hello strict"}]}]}}`); gotUpper != want {
			t.Errorf("strict sessionId for role USER = %q, want %q", gotUpper, want)
		}
		if gotNull := derive(`{"requestType":"chat","request":{"contents":[{"role":null,"parts":[{"text":"hello strict"}]}]}}`); gotNull != want {
			t.Errorf("strict sessionId for role null = %q, want %q", gotNull, want)
		}
		if gotOmitted := derive(`{"requestType":"chat","request":{"contents":[{"parts":[{"text":"hello strict"}]}]}}`); gotOmitted != want {
			t.Errorf("strict sessionId for omitted role = %q, want %q", gotOmitted, want)
		}
	})

	t.Run("geminiToAntigravityDocForAuthWithFailover folds snake_case request_type into requestType", func(t *testing.T) {
		auth := &cliproxyauth.Auth{ID: "auth-8820-reqtype"}
		sel := cliproxyauth.AntigravityModelSelection{ID: "gemini-3-flash"}

		snakeDoc := ojson.NewDocString(`{"request_type":"web_search","request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
		isAgent := geminiToAntigravityDocForAuthWithFailover(snakeDoc, sel, "proj-8820", auth, false, false, false)
		if isAgent {
			t.Errorf("expected isAgent=false for request_type web_search")
		}
		if got := snakeDoc.Get("requestType").String(); got != "web_search" {
			t.Errorf("requestType = %q, want web_search (doc=%s)", got, snakeDoc.String())
		}
		if snakeDoc.Get("request_type").Exists() {
			t.Errorf("request_type alias was not deleted: %s", snakeDoc.String())
		}

		bothDoc := ojson.NewDocString(`{"requestType":"agent","request_type":"web_search","request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
		isAgentBoth := geminiToAntigravityDocForAuthWithFailover(bothDoc, sel, "proj-8820", auth, false, false, false)
		if !isAgentBoth {
			t.Errorf("expected canonical requestType agent to win over request_type web_search")
		}
		if got := bothDoc.Get("requestType").String(); got != "agent" {
			t.Errorf("requestType = %q, want agent (doc=%s)", got, bothDoc.String())
		}
		if bothDoc.Get("request_type").Exists() {
			t.Errorf("request_type alias was not deleted when requestType present: %s", bothDoc.String())
		}
	})
}

func TestAntigravityNonAgentCrossAccountFailoverRotatesRequestIdentity_Issue8847(t *testing.T) {
	authB := &cliproxyauth.Auth{ID: "auth-8847-b", Provider: "antigravity", Metadata: map[string]any{"project_id": "proj-8847-b"}}
	sel := cliproxyauth.AntigravityModelSelection{ID: "gemini-3-flash"}

	nonAgentTypes := []string{
		"chat", "eval", "plan", "mquery", "command", "fastapply", "checkpoint",
		"context_check", "agent_monitoring", "antigravity_review", "generate_commit_message",
	}

	t.Run("rotates requestId and request_id labels across non-agent request types on failover", func(t *testing.T) {
		for _, reqType := range nonAgentTypes {
			for _, strict := range []bool{false, true} {
				oldReqID := reqType + "/req-123"
				oldLabelReqID := "label-req-123"
				oldAICodeReqID := "aicode-req-123"
				doc := ojson.NewDocString(`{"requestType":"` + reqType + `","requestId":"` + oldReqID + `","request_id":"` + oldReqID + `-snake","request":{"requestId":"` + oldReqID + `","request_id":"` + oldReqID + `-nested-snake","labels":{"request_id":"` + oldLabelReqID + `","X-Aicode-Request-Id":"` + oldAICodeReqID + `","custom_keep":"ok"},"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)

				isAgent := geminiToAntigravityDocForAuthWithFailover(doc, sel, "proj-8847-b", authB, false, true, strict)
				if isAgent {
					t.Fatalf("reqType=%q strict=%v: expected isAgent=false", reqType, strict)
				}

				gotReqID := doc.Get("requestId").String()
				if gotReqID == "" || gotReqID == oldReqID {
					t.Fatalf("reqType=%q strict=%v: requestId = %q, want rotated away from %q", reqType, strict, gotReqID, oldReqID)
				}
				if !strings.HasPrefix(gotReqID, reqType+"/") {
					t.Fatalf("reqType=%q strict=%v: requestId = %q, want prefix %q", reqType, strict, gotReqID, reqType+"/")
				}
				wantSegs := 2
				if strict {
					wantSegs = 5
				}
				if segs := len(strings.Split(gotReqID, "/")); segs != wantSegs {
					t.Fatalf("reqType=%q strict=%v: requestId = %q has %d segments, want %d", reqType, strict, gotReqID, segs, wantSegs)
				}
				for _, aliasPath := range []string{"request_id", "request.requestId", "request.request_id"} {
					if doc.Get(aliasPath).Exists() {
						t.Fatalf("reqType=%q strict=%v: stale %s was not deleted: %s", reqType, strict, aliasPath, doc.String())
					}
				}

				gotLabelReqID := doc.Get("request.labels.request_id").String()
				if gotLabelReqID == "" || gotLabelReqID == oldLabelReqID || gotLabelReqID == oldAICodeReqID {
					t.Fatalf("reqType=%q strict=%v: request.labels.request_id = %q, want rotated away from %q / %q", reqType, strict, gotLabelReqID, oldLabelReqID, oldAICodeReqID)
				}
				if doc.Get("request.labels." + ojson.Escape("X-Aicode-Request-Id")).Exists() {
					t.Fatalf("reqType=%q strict=%v: stale X-Aicode-Request-Id was not deleted: %s", reqType, strict, doc.Get("request.labels").Raw)
				}
				if got := doc.Get("request.labels.custom_keep").String(); got != "ok" {
					t.Fatalf("reqType=%q strict=%v: custom_keep label = %q, want ok", reqType, strict, got)
				}
			}
		}
	})

	t.Run("failover does not copy stale X-Aicode-Request-Id into empty request_id and does not synthesize labels when absent", func(t *testing.T) {
		docWithAICode := ojson.NewDocString(`{"requestType":"chat","requestId":"chat/req-old","request":{"labels":{"X-Aicode-Request-Id":"aicode-old"},"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
		geminiToAntigravityDocForAuthWithFailover(docWithAICode, sel, "proj-8847-b", authB, false, true, false)
		if docWithAICode.Get("request.labels." + ojson.Escape("X-Aicode-Request-Id")).Exists() {
			t.Fatalf("stale X-Aicode-Request-Id remained: %s", docWithAICode.String())
		}
		if got := docWithAICode.Get("request.labels.request_id").String(); got == "" || got == "aicode-old" {
			t.Fatalf("request.labels.request_id = %q, want fresh rotated id instead of aicode-old", got)
		}

		docNoLabels := ojson.NewDocString(`{"requestType":"chat","requestId":"chat/req-old","request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
		geminiToAntigravityDocForAuthWithFailover(docNoLabels, sel, "proj-8847-b", authB, false, true, false)
		if got := docNoLabels.Get("requestId").String(); got == "" || got == "chat/req-old" {
			t.Fatalf("requestId = %q, want rotated away from chat/req-old", got)
		}
		if docNoLabels.Get("request.labels").Exists() {
			t.Fatalf("unexpected request.labels synthesized when absent: %s", docNoLabels.String())
		}
	})

	t.Run("non-failover preserves incoming non-agent requestId and request_id", func(t *testing.T) {
		doc := ojson.NewDocString(`{"requestType":"chat","requestId":"chat/req-keep","request":{"labels":{"request_id":"label-keep"},"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
		geminiToAntigravityDocForAuthWithFailover(doc, sel, "proj-8847-b", authB, false, false, false)
		if got := doc.Get("requestId").String(); got != "chat/req-keep" {
			t.Fatalf("requestId = %q, want chat/req-keep", got)
		}
		if got := doc.Get("request.labels.request_id").String(); got != "label-keep" {
			t.Fatalf("request.labels.request_id = %q, want label-keep", got)
		}
	})

	t.Run("rotates image_gen and web_search request identity on failover", func(t *testing.T) {
		imgSel := cliproxyauth.AntigravityModelSelection{ID: "gemini-3-pro-image-preview"}
		imgDoc := ojson.NewDocString(`{"requestType":"image_gen","requestId":"image_gen/old-1","request":{"labels":{"request_id":"img-label-old","X-Aicode-Request-Id":"img-aicode-old"},"contents":[{"role":"user","parts":[{"text":"draw"}]}]}}`)
		geminiToAntigravityDocForAuthWithFailover(imgDoc, imgSel, "proj-8847-b", authB, false, true, false)
		if got := imgDoc.Get("requestId").String(); got == "" || got == "image_gen/old-1" || !strings.HasPrefix(got, "image_gen/") {
			t.Fatalf("image_gen requestId = %q, want rotated image_gen/...", got)
		}
		if got := imgDoc.Get("request.labels.request_id").String(); got == "" || got == "img-label-old" || got == "img-aicode-old" {
			t.Fatalf("image_gen request.labels.request_id = %q, want rotated", got)
		}
		if imgDoc.Get("request.labels." + ojson.Escape("X-Aicode-Request-Id")).Exists() {
			t.Fatalf("image_gen stale X-Aicode-Request-Id remained: %s", imgDoc.String())
		}

		wsDoc := ojson.NewDocString(`{"requestType":"web_search","requestId":"web_search/old-1","request":{"labels":{"request_id":"ws-label-old","X-Aicode-Request-Id":"ws-aicode-old"},"contents":[{"role":"user","parts":[{"text":"news"}]}],"tools":[{"googleSearch":{}}]}}`)
		geminiToAntigravityDocForAuthWithFailover(wsDoc, sel, "proj-8847-b", authB, false, true, false)
		if got := wsDoc.Get("requestId").String(); got == "" || got == "web_search/old-1" || !strings.HasPrefix(got, "web_search/") {
			t.Fatalf("web_search requestId = %q, want rotated web_search/...", got)
		}
		if got := wsDoc.Get("request.labels.request_id").String(); got == "" || got == "ws-label-old" || got == "ws-aicode-old" {
			t.Fatalf("web_search request.labels.request_id = %q, want rotated", got)
		}
		if wsDoc.Get("request.labels." + ojson.Escape("X-Aicode-Request-Id")).Exists() {
			t.Fatalf("web_search stale X-Aicode-Request-Id remained: %s", wsDoc.String())
		}
	})

	t.Run("buildRequestForModelDocRouted rotates non-agent request identity on CrossAccountFailoverMetadataKey", func(t *testing.T) {
		cfg := &config.Config{}
		exec := NewAntigravityExecutor(cfg)
		for _, tc := range []struct {
			name   string
			prefix string
			raw    []byte
			leaks  []string
		}{
			{
				name:   "camelCase requestId and labels",
				prefix: "fastapply/",
				raw:    []byte(`{"requestType":"fastapply","requestId":"fastapply/req-123","request":{"labels":{"request_id":"fastapply-label-123","X-Aicode-Request-Id":"fastapply-aicode-123"},"contents":[{"role":"user","parts":[{"text":"apply"}]}]}}`),
				leaks:  []string{"fastapply/req-123", "fastapply-label-123", "fastapply-aicode-123"},
			},
			{
				name:   "top-level snake_case request_id alias",
				prefix: "chat/",
				raw:    []byte(`{"requestType":"chat","request_id":"chat/req-snake-123","request":{"request_id":"chat/req-nested-123","contents":[{"role":"user","parts":[{"text":"hello"}]}]}}`),
				leaks:  []string{"chat/req-snake-123", "chat/req-nested-123"},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				opts := cliproxyexecutor.Options{
					Metadata: map[string]any{cliproxyexecutor.CrossAccountFailoverMetadataKey: true},
				}
				req := cliproxyexecutor.Request{Model: sel.ID, Payload: tc.raw}
				finalize := helps.NewPayloadFinalizer(cfg, exec.Identifier(), sel.ID, "antigravity", "request", tc.raw, req, opts)
				ctx := withAntigravityRequestOptions(helps.WithPayloadFinalizer(context.Background(), finalize), opts, req)
				built, errBuild := exec.buildRequestForModelDocRouted(ctx, authB, "tok-b", sel, ojson.NewDoc(tc.raw), false, "", "https://example.com", false, "")
				if errBuild != nil {
					t.Fatalf("buildRequestForModelDocRouted() error = %v", errBuild)
				}
				wire := string(built.payload)
				for _, leaked := range tc.leaks {
					if strings.Contains(wire, leaked) {
						t.Fatalf("failover wire payload leaked %q: %s", leaked, wire)
					}
				}
				for _, aliasPath := range []string{"request_id", "request.requestId", "request.request_id"} {
					if ojson.GetBytes(built.payload, aliasPath).Exists() {
						t.Fatalf("failover wire payload retained stale %s: %s", aliasPath, wire)
					}
				}
				if got := ojson.GetBytes(built.payload, "requestId").String(); !strings.HasPrefix(got, tc.prefix) {
					t.Fatalf("wire requestId = %q, want %s... prefix", got, tc.prefix)
				}
			})
		}
	})
}

func TestAntigravityCompactFlatContinuationSnakeCaseEnvelope_Issue8851(t *testing.T) {
	cfg := &config.Config{}
	exec := NewAntigravityExecutor(cfg)
	auth := &cliproxyauth.Auth{
		ID:       "auth-8851",
		Provider: "antigravity",
		Metadata: map[string]any{"project_id": "proj-8851"},
	}
	sel := cliproxyauth.AntigravityModelSelection{ID: "gemini-3-flash"}

	raw := []byte(`{"continuation_token":"tok-8851","user_agent":"custom-agent/1.0","request_type":"web_search","request_id":"web_search/req-8851","enabled_credit_types":["GOOGLE_ONE_AI"]}`)
	compact, ok := helps.BuildCompactAntigravityContinuationPayload(raw, sel.ID)
	if !ok {
		t.Fatalf("BuildCompactAntigravityContinuationPayload returned ok=false")
	}

	opts := cliproxyexecutor.Options{}
	req := cliproxyexecutor.Request{Model: sel.ID, Payload: raw}
	finalize := helps.NewPayloadFinalizer(cfg, exec.Identifier(), sel.ID, "antigravity", "request", compact, req, opts)
	ctx := withAntigravityRequestOptions(helps.WithPayloadFinalizer(context.Background(), finalize), opts, req)

	built, errBuild := exec.buildRequestForModelDocRouted(ctx, auth, "tok-auth", sel, ojson.NewDoc(compact), false, "", "https://example.com", false, "")
	if errBuild != nil {
		t.Fatalf("buildRequestForModelDocRouted() error = %v", errBuild)
	}

	wire := built.payload
	for path, want := range map[string]string{
		"requestType":               "web_search",
		"requestId":                 "web_search/req-8851",
		"userAgent":                 "antigravity",
		"enabledCreditTypes.0":      "GOOGLE_ONE_AI",
		"request.continuationToken": "tok-8851",
	} {
		if got := ojson.GetBytes(wire, path).String(); got != want {
			t.Errorf("wire %s = %q, want %q; wire=%s", path, got, want, wire)
		}
	}
	for _, forbidden := range []string{
		"user_agent",
		"request_type",
		"request_id",
		"enabled_credit_types",
		"request.user_agent",
		"request.request_type",
		"request.request_id",
		"request.enabled_credit_types",
		"request.labels",
	} {
		if ojson.GetBytes(wire, forbidden).Exists() {
			t.Errorf("wire payload unexpectedly contains %q: %s", forbidden, wire)
		}
	}
}

func TestAntigravityClaude55StructuredOutputDowngradesNumericAndWhitespaceForcedModes_Issue8872(t *testing.T) {
	exec := NewAntigravityExecutor(&config.Config{})
	auth := &cliproxyauth.Auth{
		ID:       "auth-8872",
		Provider: "antigravity",
		Metadata: map[string]any{"project_id": "proj-8872"},
	}
	sel := cliproxyauth.AntigravityModelSelection{ID: "claude-sonnet-5-5"}

	cases := []struct {
		name          string
		container     string
		callingKey    string
		allowKey      string
		modeRaw       string
		wantDowngrade bool
	}{
		{
			name:          "numeric_validated_4_routes_v1internal_and_downgrades",
			container:     "toolConfig",
			callingKey:    "functionCallingConfig",
			allowKey:      "allowedFunctionNames",
			modeRaw:       "4",
			wantDowngrade: true,
		},
		{
			name:          "numeric_any_2_snake_downgrades",
			container:     "tool_config",
			callingKey:    "function_calling_config",
			allowKey:      "allowed_function_names",
			modeRaw:       "2",
			wantDowngrade: true,
		},
		{
			name:          "whitespace_validated_routes_v1internal_and_downgrades",
			container:     "toolConfig",
			callingKey:    "functionCallingConfig",
			allowKey:      "allowedFunctionNames",
			modeRaw:       `" VALIDATED "`,
			wantDowngrade: true,
		},
		{
			name:          "control_numeric_none_3_preserved",
			container:     "toolConfig",
			callingKey:    "functionCallingConfig",
			allowKey:      "allowedFunctionNames",
			modeRaw:       "3",
			wantDowngrade: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			payload := `{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"generationConfig":{"responseSchema":{"type":"object","properties":{"title":{"type":"string"}},"required":["title"]},"responseMimeType":"application/json"},"tools":[{"functionDeclarations":[{"name":"lookup","parameters":{"type":"object","properties":{"q":{"type":"string"}},"required":["q"]}}]}],"` + tc.container + `":{"` + tc.callingKey + `":{"mode":` + tc.modeRaw + `,"` + tc.allowKey + `":["lookup"]}}}}`
			built, errBuild := exec.buildRequestForModelDocRouted(
				context.Background(),
				auth,
				"tok-8872",
				sel,
				ojson.NewDocString(payload),
				false,
				"",
				"https://daily-cloudcode-pa.googleapis.com",
				false,
			)
			if errBuild != nil {
				t.Fatalf("buildRequestForModelDocRouted() error = %v", errBuild)
			}
			basePath := "request." + tc.container + "." + tc.callingKey
			modeRes := ojson.GetBytes(built.payload, basePath+".mode")
			allowRes := ojson.GetBytes(built.payload, basePath+"."+tc.allowKey)
			if tc.wantDowngrade {
				if modeRes.Type != ojson.String || modeRes.Str != "AUTO" {
					t.Fatalf("mode = %s (type %v), want string \"AUTO\"; payload=%s", modeRes.Raw, modeRes.Type, built.payload)
				}
				if allowRes.Exists() {
					t.Fatalf("expected %s to be deleted after AUTO downgrade; payload=%s", tc.allowKey, built.payload)
				}
			} else {
				if modeRes.Raw != tc.modeRaw {
					t.Fatalf("mode raw = %s, want untouched %s; payload=%s", modeRes.Raw, tc.modeRaw, built.payload)
				}
			}
		})
	}

	t.Run("aicode_eligible_string_4_routes_v1internal_and_downgrades", func(t *testing.T) {
		for _, tc := range []struct {
			name       string
			container  string
			callingKey string
			allowKey   string
			modeRaw    string
		}{
			{
				name:       "string_4_camel",
				container:  "toolConfig",
				callingKey: "functionCallingConfig",
				allowKey:   "allowedFunctionNames",
				modeRaw:    `"4"`,
			},
			{
				name:       "whitespace_string_4_snake",
				container:  "tool_config",
				callingKey: "function_calling_config",
				allowKey:   "allowed_function_names",
				modeRaw:    `" 4 "`,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				resetAntigravityAICodeCaches()
				t.Cleanup(resetAntigravityAICodeCaches)
				t.Setenv("USE_AICODE", "")

				rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
					if req.URL.String() == "https://oauth2.googleapis.com/token" {
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     http.Header{"Content-Type": []string{"application/json"}},
							Body:       io.NopCloser(strings.NewReader(`{"access_token":"downscoped-aicode-tok","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
						}, nil
					}
					t.Fatalf("unexpected HTTP call to %s", req.URL.String())
					return nil, nil
				})

				aicodeExec := NewAntigravityExecutor(&config.Config{
					Antigravity: config.AntigravityConfig{
						AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha,
					},
				})
				aicodeAuth := &cliproxyauth.Auth{
					ID:                "auth-8872-aicode-" + tc.name,
					Provider:          "antigravity",
					RegistrationEpoch: 1,
					Metadata: map[string]any{
						"access_token":  "broad-access-tok",
						"refresh_token": "rt-8872-" + tc.name,
						"project_id":    "proj-8872-aicode",
						"paid_tier":     "g1-pro-tier",
						"expired":       time.Now().Add(time.Hour).Format(time.RFC3339),
					},
				}
				ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", http.RoundTripper(rt))
				payload := `{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"generationConfig":{"responseSchema":{"type":"object","properties":{"title":{"type":"string"}},"required":["title"]},"responseMimeType":"application/json"},"tools":[{"functionDeclarations":[{"name":"lookup","parameters":{"type":"object","properties":{"q":{"type":"string"}},"required":["q"]}}]}],"` + tc.container + `":{"` + tc.callingKey + `":{"mode":` + tc.modeRaw + `,"` + tc.allowKey + `":["lookup"]}}}}`

				built, errBuild := aicodeExec.buildRequestForModelDocRouted(
					ctx,
					aicodeAuth,
					"tok-8872",
					sel,
					ojson.NewDocString(payload),
					false,
					"",
					"https://daily-cloudcode-pa.googleapis.com",
					false,
				)
				if errBuild != nil {
					t.Fatalf("buildRequestForModelDocRouted() error = %v", errBuild)
				}
				if built.usingAICode {
					t.Fatalf("expected v1internal route for explicit VALIDATED mode %s, got usingAICode=true", tc.modeRaw)
				}
				basePath := "request." + tc.container + "." + tc.callingKey
				modeRes := ojson.GetBytes(built.payload, basePath+".mode")
				if modeRes.Type != ojson.String || modeRes.Str != "AUTO" {
					t.Fatalf("mode = %s (type %v), want string \"AUTO\"; payload=%s", modeRes.Raw, modeRes.Type, built.payload)
				}
				if ojson.GetBytes(built.payload, basePath+"."+tc.allowKey).Exists() {
					t.Fatalf("expected %s to be deleted after AUTO downgrade; payload=%s", tc.allowKey, built.payload)
				}
			})
		}
	})

	t.Run("antigravityToolChoiceModeIsValidatedDoc_exact_int_and_string_4", func(t *testing.T) {
		if !antigravityToolChoiceModeIsValidatedDoc(ojson.NewDocString(`{"request":{"toolConfig":{"functionCallingConfig":{"mode":"4"}}}}`)) {
			t.Errorf("expected string \"4\" to be recognized as VALIDATED")
		}
		if !antigravityToolChoiceModeIsValidatedDoc(ojson.NewDocString(`{"request":{"tool_config":{"function_calling_config":{"mode":" 4 "}}}}`)) {
			t.Errorf("expected whitespace-padded string \" 4 \" to be recognized as VALIDATED")
		}
		if !antigravityToolChoiceModeIsValidatedDoc(ojson.NewDocString(`{"request":{"toolConfig":{"functionCallingConfig":{"mode":4.0}}}}`)) {
			t.Errorf("expected exact integer number 4.0 to be recognized as VALIDATED")
		}
		if antigravityToolChoiceModeIsValidatedDoc(ojson.NewDocString(`{"request":{"toolConfig":{"functionCallingConfig":{"mode":4.5}}}}`)) {
			t.Errorf("non-integer mode 4.5 must not be recognized as VALIDATED")
		}
	})
}
