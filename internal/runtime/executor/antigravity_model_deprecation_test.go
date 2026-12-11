package executor

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/kvstore"
	sdkauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestAntigravityModelSelectionAppliesDeprecatedReroute(t *testing.T) {
	for _, mode := range []string{"memory", "local-kv"} {
		t.Run("catalog_snapshot_"+mode, func(t *testing.T) {
			if mode == "local-kv" {
				if errCfg := kvstore.ConfigureLocal(true, filepath.Join(t.TempDir(), "state.db")); errCfg != nil {
					t.Fatal(errCfg)
				}
			}
			t.Cleanup(func() {
				if errDown := kvstore.ShutdownLocal(); errDown != nil {
					t.Error(errDown)
				}
			})

			var capturedBody []byte
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				capturedBody, _ = io.ReadAll(r.Body)
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, `data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":2,"totalTokenCount":7}}}`+"\n\n")
			}))
			defer server.Close()

			auth := newIssue7882Auth("dep-reroute-"+mode, server.URL)
			t.Cleanup(func() { closeAntigravityAuthIdleTransports(auth) })

			stored := cliproxyauth.StoreAntigravityModelCatalogWithDeprecations(
				t.Context(),
				auth,
				map[string]string{
					"gemini-4-hydrogen-high":  "MODEL_PLACEHOLDER_M650",
					"gemini-pro-orchestrator": "MODEL_PLACEHOLDER_M667",
				},
				nil,
				nil,
				map[string]string{
					"gemini-3.8-flash": "gemini-4-hydrogen-high",
					"cycle-x":          "cycle-y",
					"cycle-y":          "cycle-x",
				},
				map[string]string{
					"gemini-3.8-flash": "MODEL_PLACEHOLDER_M650",
				},
			)
			if !stored {
				t.Fatal("StoreAntigravityModelCatalogWithDeprecations() = false")
			}

			sel := cliproxyauth.SelectAntigravityModel(t.Context(), auth, "gemini-3.8-flash", "", nil)
			if sel.ID != "gemini-4-hydrogen-high" || sel.Enum != "MODEL_PLACEHOLDER_M650" || !sel.WebSearch {
				t.Fatalf("SelectAntigravityModel(gemini-3.8-flash) = %+v, want ID=gemini-4-hydrogen-high Enum=MODEL_PLACEHOLDER_M650 WebSearch=true", sel)
			}

			// Cycle must not reroute.
			selCycle := cliproxyauth.SelectAntigravityModel(t.Context(), auth, "cycle-x", "", nil)
			if selCycle.ID != "cycle-x" {
				t.Fatalf("SelectAntigravityModel(cycle-x) = %+v, want unchanged cycle-x", selCycle)
			}

			// End-to-end executor stream must send rerouted model & model_enum upstream.
			exec := NewAntigravityExecutor(&config.Config{})
			res, errStream := exec.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
				Model:   "gemini-3.8-flash",
				Payload: []byte(`{"model":"gemini-3.8-flash","stream":true,"messages":[{"role":"user","content":"hi"}]}`),
			}, cliproxyexecutor.Options{
				SourceFormat:   sdktranslator.FormatOpenAI,
				ResponseFormat: sdktranslator.FormatOpenAI,
				Stream:         true,
			})
			if errStream != nil {
				t.Fatalf("ExecuteStream() error = %v", errStream)
			}
			for chunk := range res.Chunks {
				if chunk.Err != nil {
					t.Fatalf("stream chunk err: %v", chunk.Err)
				}
			}
			if gotModel := ojson.GetBytesNoCopy(capturedBody, "model").String(); gotModel != "gemini-4-hydrogen-high" {
				t.Fatalf("upstream model = %q, want gemini-4-hydrogen-high (body=%s)", gotModel, capturedBody)
			}
			if gotEnum := ojson.GetBytesNoCopy(capturedBody, "request.labels.model_enum").String(); gotEnum != "MODEL_PLACEHOLDER_M650" {
				t.Fatalf("upstream model_enum = %q, want MODEL_PLACEHOLDER_M650 (body=%s)", gotEnum, capturedBody)
			}

			// Search-only requests without effort must retain web_search after deprecated reroute.
			for _, searchCase := range []struct {
				name    string
				format  sdktranslator.Format
				payload string
			}{
				{
					name:    "claude_search_only",
					format:  sdktranslator.FormatClaude,
					payload: `{"model":"gemini-3.8-flash","stream":true,"tool_choice":{"type":"auto"},"messages":[{"role":"user","content":"search web"}],"tools":[{"type":"web_search_20250305","name":"web_search","max_uses":4}]}`,
				},
				{
					name:    "openai_search_only",
					format:  sdktranslator.FormatOpenAI,
					payload: `{"model":"gemini-3.8-flash","stream":true,"messages":[{"role":"user","content":"search web"}],"tools":[{"google_search":{}}]}`,
				},
			} {
				capturedBody = nil
				searchRes, errSearch := exec.ExecuteStream(context.Background(), auth, cliproxyexecutor.Request{
					Model:   "gemini-3.8-flash",
					Payload: []byte(searchCase.payload),
				}, cliproxyexecutor.Options{
					SourceFormat:    searchCase.format,
					ResponseFormat:  searchCase.format,
					OriginalRequest: []byte(searchCase.payload),
					Stream:          true,
				})
				if errSearch != nil {
					t.Fatalf("%s ExecuteStream() error = %v", searchCase.name, errSearch)
				}
				for chunk := range searchRes.Chunks {
					if chunk.Err != nil {
						t.Fatalf("%s stream chunk err: %v", searchCase.name, chunk.Err)
					}
				}
				if gotModel := ojson.GetBytesNoCopy(capturedBody, "model").String(); gotModel != "gemini-4-hydrogen-high" {
					t.Fatalf("%s upstream model = %q, want gemini-4-hydrogen-high (body=%s)", searchCase.name, gotModel, capturedBody)
				}
				if gotType := ojson.GetBytesNoCopy(capturedBody, "requestType").String(); gotType != "web_search" {
					t.Fatalf("%s requestType = %q, want web_search (body=%s)", searchCase.name, gotType, capturedBody)
				}
				if !ojson.GetBytesNoCopy(capturedBody, "request.tools.0.googleSearch").Exists() {
					t.Fatalf("%s missing googleSearch tool after deprecated reroute (body=%s)", searchCase.name, capturedBody)
				}
			}
		})
	}

	t.Run("persisted_metadata_fallback_reroutes_before_live_probe", func(t *testing.T) {
		t.Setenv("USE_AICODE", "")
		auth := newIssue7882Auth("dep-persisted-fallback", sdkauth.AntigravityModelBaseURLDaily)
		auth.Metadata[sdkauth.AntigravityPersistedHintsMetaKey] = sdkauth.BuildPersistedAntigravityCapabilityHints(
			"project-1",
			sdkauth.AntigravityModelBaseURLDaily,
			sdkauth.AntigravityModelCapabilityHints{
				ModelIDs: map[string]struct{}{
					"gemini-4-carbon-high": {},
				},
				DeprecatedModelReroutes: map[string]string{
					"claude-4.6": "gemini-4-carbon-high",
				},
				DeprecatedModelEnums: map[string]string{
					"claude-4.6": "MODEL_PLACEHOLDER_M660",
				},
				GrantFingerprint: cliproxyauth.AntigravityAuthGrantFingerprint(auth),
				RouteFingerprint: sdkauth.AntigravityCapabilityRouteFingerprint("", sdkauth.AntigravityUserAgent()),
				ExpiresAt:        time.Now().Add(time.Hour),
			},
		)

		sel := cliproxyauth.SelectAntigravityModel(t.Context(), auth, "claude-4.6", "", nil)
		if sel.ID != "gemini-4-carbon-high" || sel.Enum != "MODEL_PLACEHOLDER_M660" || !sel.WebSearch {
			t.Fatalf("persisted SelectAntigravityModel(claude-4.6) = %+v, want ID=gemini-4-carbon-high Enum=MODEL_PLACEHOLDER_M660 WebSearch=true", sel)
		}
	})
}

func TestAntigravityCountTokensAppliesDeprecatedModelRerouteWithoutThinkingLevel(t *testing.T) {
	var capturedBody []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"totalTokens":42}`)
	}))
	defer server.Close()

	auth := newIssue7882Auth("dep-reroute-count-tokens", server.URL)
	t.Cleanup(func() { closeAntigravityAuthIdleTransports(auth) })

	stored := cliproxyauth.StoreAntigravityModelCatalogWithDeprecations(
		t.Context(),
		auth,
		map[string]string{
			"gemini-4-hydrogen-high": "MODEL_PLACEHOLDER_M650",
		},
		nil,
		nil,
		map[string]string{
			"gemini-3.8-flash": "gemini-4-hydrogen-high",
		},
		map[string]string{
			"gemini-3.8-flash": "MODEL_PLACEHOLDER_M650",
		},
	)
	if !stored {
		t.Fatal("StoreAntigravityModelCatalogWithDeprecations() = false")
	}

	exec := NewAntigravityExecutor(&config.Config{})

	// OpenAI format with NO thinking level specified.
	if _, errCount := exec.CountTokens(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "gemini-3.8-flash",
		Payload: []byte(`{"model":"gemini-3.8-flash","messages":[{"role":"user","content":"hello"}]}`),
	}, cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatOpenAI,
		ResponseFormat: sdktranslator.FormatOpenAI,
	}); errCount != nil {
		t.Fatalf("CountTokens(OpenAI) error = %v", errCount)
	}
	if got := ojson.GetBytesNoCopy(capturedBody, "request.model").String(); got != "models/gemini-4-hydrogen-high" {
		t.Fatalf("CountTokens(OpenAI) request.model = %q, want models/gemini-4-hydrogen-high (body=%s)", got, capturedBody)
	}

	// Native Antigravity format with pre-populated deprecated request.model and NO thinking level.
	capturedBody = nil
	if _, errCount := exec.CountTokens(context.Background(), auth, cliproxyexecutor.Request{
		Model:   "gemini-3.8-flash",
		Payload: []byte(`{"model":"gemini-3.8-flash","request":{"model":"models/gemini-3.8-flash","contents":[{"role":"user","parts":[{"text":"hello"}]}]}}`),
	}, cliproxyexecutor.Options{
		SourceFormat:   sdktranslator.FormatAntigravity,
		ResponseFormat: sdktranslator.FormatAntigravity,
	}); errCount != nil {
		t.Fatalf("CountTokens(Antigravity) error = %v", errCount)
	}
	if got := ojson.GetBytesNoCopy(capturedBody, "request.model").String(); got != "models/gemini-4-hydrogen-high" {
		t.Fatalf("CountTokens(Antigravity) request.model = %q, want models/gemini-4-hydrogen-high (body=%s)", got, capturedBody)
	}
}
