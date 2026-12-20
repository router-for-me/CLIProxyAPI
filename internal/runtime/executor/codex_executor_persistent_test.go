package executor

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestCodexPersistentRequiresSDKSettings(t *testing.T) {
	exec := NewCodexWebsocketsExecutor(&config.Config{})
	auth := codexOAuthTestAuth("https://proxy.example.com")
	for _, tc := range []struct {
		name   string
		format sdktranslator.Format
		model  string
		body   string
	}{
		{"suffix only", sdktranslator.FormatOpenAIResponse, "gpt-6.3-astra(persistent)", `{"input":"review"}`},
		{"disabled effort", sdktranslator.FormatOpenAIResponse, "gpt-6.3-astra", `{"input":"review","reasoning":{"effort":"disabled"}}`},
		{"native protocol", sdktranslator.FormatCodex, "gpt-6.3-astra", `{"input":"review",` + persistentSDKSettings + `}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := cliproxyexecutor.Request{Model: tc.model, Payload: []byte(tc.body)}
			opts := cliproxyexecutor.Options{SourceFormat: tc.format}
			prepared, err := exec.prepareCodexWebsocketStream(t.Context(), auth, req, opts)
			if err != nil {
				t.Fatal(err)
			}
			body := ojson.ParseBytes(prepared.clientBody)
			if strings.Contains(body.Raw, "<persistent_mode>") || strings.Contains(body.Raw, "The task deadline is ") || strings.Contains(body.Raw, "<current_time_reminder>") {
				t.Fatal("unexpected SDK context injection")
			}
			if tc.format == sdktranslator.FormatCodex && body.Get("reasoning.experimental.persistent.deadline").String() != "24h" {
				t.Fatal("native Codex settings were consumed")
			}
		})
	}
}

const persistentSDKSettings = `"reasoning":{"experimental":{"persistent":{"deadline":"24h"}}},"tools":[{"type":"clock"}]`

func TestCodexSDKPersistentRouting(t *testing.T) {
	const model = "gpt-6.3-astra"
	const payload = `{"input":"review",` + persistentSDKSettings + `}`
	const url = "https://api.openai.com/v1"
	exec := NewCodexWebsocketsExecutor(&config.Config{})
	for _, tc := range []struct {
		name    string
		auth    *cliproxyauth.Auth
		convert bool
	}{
		{"OAuth", codexOAuthTestAuth("https://proxy.example.com"), true},
		{"API key", codexAPIKeyTestAuth(url), false},
		{"SIWC", codexSIWCAuthForUpdateTest(url), false},
		{"explicit Codex backend", codexAPIKeyTestAuth("https://chatgpt.com/backend-api/codex"), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := cliproxyexecutor.Request{Model: model, Payload: []byte(payload)}
			opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse, OriginalRequest: req.Payload}
			prepared, err := exec.prepareCodexWebsocketStream(t.Context(), tc.auth, req, opts)
			if err != nil {
				t.Fatal(err)
			}
			body := ojson.ParseBytes(prepared.clientBody)
			if body.Get("model").String() != model || string(req.Payload) != payload {
				t.Fatal("model or original request was mutated")
			}
			if tc.convert {
				if body.Get("reasoning.experimental").Exists() || body.Get("tools.0.type").String() == "clock" || body.Get("reasoning.effort").String() != "disabled" ||
					body.Get("input.#").Int() != 4 || !strings.HasPrefix(body.Get("input.0.content.0.text").String(), "<persistent_mode>") || strings.Count(body.Raw, "The task deadline is ") != 1 || strings.Contains(body.Raw, "refreshes every 12 hours") {
					t.Fatalf("expected one Codex Persistent turn with a fixed deadline, got effort %q, %d input items and %d mode tags", body.Get("reasoning.effort").String(), body.Get("input.#").Int(), strings.Count(body.Raw, "persistent_mode"))
				}
			} else if body.Get("reasoning.experimental.persistent.deadline").String() != "24h" || body.Get("tools.0.type").String() != "clock" ||
				body.Get("reasoning.effort").Exists() || strings.Contains(body.Raw, "persistent_mode") {
				t.Fatal("public API Persistent request was rewritten")
			}
		})
	}
}

func TestCodexSDKPersistentLocalCompaction(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		summary := ojson.ParseBytes(body)
		if !summary.IsObject() || summary.Get("tools").Exists() || summary.Get("reasoning.experimental.persistent").Exists() ||
			strings.Contains(summary.Raw, "persistent_mode") || strings.Contains(summary.Raw, "clock_call") {
			t.Error("expected a tool-free summary request without Persistent settings or instructions")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `data: {"type":"response.completed","response":{"id":"resp_summary","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"summary"}]}]}}`+"\n\n")
	}))
	defer server.Close()

	const model = "gpt-6.3-astra"
	info := registry.LookupStaticModelInfo(model)
	info.IsCompat = true
	req := cliproxyexecutor.Request{
		Model: model,
		Payload: []byte(`{"input":[
			{"role":"user","content":"summarize"},
			{"type":"clock_call","call_id":"c_1"},
			{"type":"clock_call_output","call_id":"c_1","output":"2026-12-20T13:00:00Z"},
			{"type":"compaction_trigger"}
		],` + persistentSDKSettings + `}`),
		Metadata: map[string]any{"cliproxy.resolved_codex_oauth_model_info": info},
	}
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse}
	resp, err := NewCodexExecutor(&config.Config{}).Execute(t.Context(), codexOAuthTestAuth(server.URL), req, opts)
	if err != nil {
		t.Fatal(err)
	}
	if got := ojson.GetBytes(resp.Payload, "output.0.type").String(); got != "compaction" {
		t.Fatalf("output type = %q, want compaction", got)
	}
}

func TestCodexSDKPersistentConfigurationUpdate(t *testing.T) {
	const model = "gpt-6.3-astra"
	exec := NewCodexWebsocketsExecutor(&config.Config{})
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse}
	for _, kind := range []string{`configuration_update`, `\u0063onfiguration_update`} {
		raw := `{"tools":[{"type":"clock"}],"input":[{"type":"` + kind + `","reasoning":{"experimental":{"persistent":{"deadline":"24h"}}}},{"role":"user","content":"review"}]}`
		for _, updates := range []bool{false, true} {
			info := registry.LookupStaticModelInfo(model)
			info.SupportConfigurationUpdate = updates
			req := cliproxyexecutor.Request{Model: model, Payload: []byte(raw), Metadata: map[string]any{"cliproxy.resolved_codex_oauth_model_info": info}}
			prepared, err := exec.prepareCodexWebsocketStream(t.Context(), codexOAuthTestAuth("https://proxy.example.com"), req, opts)
			if err != nil {
				t.Fatal(err)
			}
			body := ojson.ParseBytes(prepared.clientBody)
			effort := body.Get("reasoning.effort")
			if updates {
				effort = body.Get(`input.#(type=="configuration_update").reasoning.effort`)
			}
			if effort.String() != "disabled" || strings.Contains(body.Raw, "experimental") || body.Get(`tools.#(type=="clock")`).Exists() ||
				!strings.HasPrefix(body.Get("input.0.content.0.text").String(), "<persistent_mode>") || strings.Count(body.Raw, "The task deadline is ") != 1 ||
				!strings.HasPrefix(body.Get("input.@reverse.0.content.0.text").String(), "<current_time_reminder>") {
				t.Errorf("type=%s updates=%t: unexpected Persistent translation (effort=%q, deadlines=%d)", kind, updates, effort.String(), strings.Count(body.Raw, "The task deadline is "))
			}
		}
	}
}

func TestCodexSDKPersistentReplay(t *testing.T) {
	const raw = `{
		"reasoning":{"effort":null,"summary":"auto","experimental":{"persistent":{"deadline":"24h"},"other":true}},
		"tools":[{"type":"clock"},{"type":"function","name":"clock","parameters":{"type":"object"}}],
		"tool_choice":{"type":"function","name":"clock"},
		"input":[
			{"role":"user","content":"review"},
			{"type":"reasoning_deadline","id":"rd_1","deadline":"2026-12-21T09:30:00Z","reason":"activated"},
			{"type":"clock_call","id":"ck_1","call_id":"c_1"},
			{"type":"clock_call_output","id":"cko_1","call_id":"c_1","output":"2026-12-20T13:00:00Z"},
			{"type":"reasoning_deadline","id":"rd_2","deadline":"2026-12-21T13:00:00.123Z","reason":"updated"},
			{"type":"function_call","name":"clock","call_id":"call_keep","arguments":"{}"},
			{"type":"function_call_output","call_id":"call_keep","output":"ok"}
		]}`
	exec := NewCodexWebsocketsExecutor(&config.Config{SDKConfig: config.SDKConfig{DisableImageGeneration: config.DisableImageGenerationAll}})
	req := cliproxyexecutor.Request{Model: "gpt-6.3-astra", Payload: []byte(raw)}
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse}
	prepared, err := exec.prepareCodexWebsocketStream(t.Context(), codexOAuthTestAuth("https://proxy.example.com"), req, opts)
	if err != nil {
		t.Fatal(err)
	}
	body := ojson.ParseBytes(prepared.clientBody)
	if body.Get("reasoning.experimental.persistent").Exists() || strings.Contains(body.Raw, "clock_call") || strings.Contains(body.Raw, "reasoning_deadline") {
		t.Fatal("SDK-only fields reached the Codex backend")
	}
	for path, want := range map[string]string{
		"reasoning.effort": "disabled", "reasoning.summary": "auto", "reasoning.experimental.other": "true",
		"tools.#": "1", "tools.0.type": "function", "tools.0.name": "clock", "tool_choice.name": "clock",
		"input.#": "6", "input.2.content": "review", "input.3.type": "function_call", "input.3.call_id": "call_keep",
		"input.4.type": "function_call_output", "input.4.call_id": "call_keep", "input.4.output": "ok",
	} {
		if got := body.Get(path).String(); got != want {
			t.Errorf("%s = %q, want %q", path, got, want)
		}
	}
	if !strings.HasSuffix(body.Get("input.1.content.0.text").String(), "The task deadline is 2026-12-21 13:00:00 UTC.") ||
		!strings.HasPrefix(body.Get("input.5.content.0.text").String(), "<current_time_reminder>") {
		t.Fatal("the latest deadline and current time were not applied to the tool continuation")
	}
}

func TestCodexSDKPersistentBudgetBeforeConfigurationUpdate(t *testing.T) {
	const payload = `{
        "reasoning":{"experimental":{"persistent":{"deadline":"24h"}}},
        "tools":[{"type":"clock"}],
        "input":[
            {"role":"user","content":"first"},
            {"role":"assistant","phase":"final_answer","content":"done"},
            {"role":"developer","content":"<developer_instructions>keep</developer_instructions>\n\nThe task deadline is 2026-09-03 08:00:00 UTC."},
            {"type":"configuration_update","text":{"format":{"type":"text"}}},
            {"role":"user","content":"next"}
        ]
    }`
	exec := NewCodexWebsocketsExecutor(&config.Config{SDKConfig: config.SDKConfig{DisableImageGeneration: config.DisableImageGenerationAll}})
	req := cliproxyexecutor.Request{Model: "gpt-6.3-astra", Payload: []byte(payload)}
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse}
	prepared, err := exec.prepareCodexWebsocketStream(t.Context(), codexOAuthTestAuth("https://proxy.example.com"), req, opts)
	if err != nil {
		t.Fatal(err)
	}
	body := ojson.ParseBytes(prepared.clientBody)
	if got := strings.Count(body.Raw, "The task deadline is "); got != 1 || !strings.Contains(body.Get("input").Raw, "The task deadline is 2026-09-03 08:00:00 UTC.") {
		t.Fatalf("got %d deadlines; want only supplied deadline; input=%s", got, body.Get("input").Raw)
	}
}

func TestCodexSDKPersistentGuards(t *testing.T) {
	const model = "gpt-6.3-astra"
	exec := NewCodexWebsocketsExecutor(&config.Config{})
	auth := codexOAuthTestAuth("https://proxy.example.com")
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse}
	for _, tc := range []struct {
		name, model, body, want string
	}{
		{"deadline", model, `{"input":"hi","reasoning":{"experimental":{"persistent":{"deadline":"1h"}}},"tools":[{"type":"clock"}]}`, "24h"},
		{"clock", model, `{"input":"hi","reasoning":{"experimental":{"persistent":{"deadline":"24h"}}},"tools":[{"type":"function","name":"clock"}]}`, "clock"},
		{"effort", model, `{"input":"hi","reasoning":{"effort":"high","experimental":{"persistent":{"deadline":"24h"}}},"tools":[{"type":"clock"}]}`, "effort"},
		{"update effort", model, `{"input":[{"type":"configuration_update","reasoning":{"effort":"max","experimental":{"persistent":{"deadline":"24h"}}}}],"tools":[{"type":"clock"}]}`, "effort"},
		{"unsupported", "gpt-6.2-astra", `{"input":"hi",` + persistentSDKSettings + `}`, "support"},
		{"deadline content", model, `{"input":[{"type":"reasoning_deadline","deadline":"2026-12-21T00:00:00Z\\nother text"}],` + persistentSDKSettings + `}`, "UTC"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := cliproxyexecutor.Request{Model: tc.model, Payload: []byte(tc.body)}
			_, err := exec.prepareCodexWebsocketStream(t.Context(), auth, req, opts)
			if status, ok := err.(interface{ StatusCode() int }); !ok || status.StatusCode() != 400 || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected 400 mentioning %q, got %v", tc.want, err)
			}
		})
	}
}

func TestCodexNativePersistentModeOwnsContext(t *testing.T) {
	const nativeInput = `[{"type":"message","role":"developer","content":[{"type":"input_text","text":"first"},{"type":"input_text","text":"second"},{"type":"input_text","text":"<persistent_mode>original</persistent_mode>"}]},{"role":"user","content":"review"}]`
	const disabledInput = `[{"type":"message","role":"developer","content":[{"type":"input_text","text":"<persistent_mode>The previously provided persistent-mode instructions no longer apply.</persistent_mode>"}]},{"role":"user","content":"stop"}]`
	exec := NewCodexWebsocketsExecutor(&config.Config{})
	auth := codexOAuthTestAuth("https://proxy.example.com")
	for _, tc := range []struct {
		name, input, effort, ua, previous string
	}{
		{"native multipart", nativeInput, "disabled", "", ""},
		{"native disable", disabledInput, "high", "", ""},
		{"native user agent", `[{"role":"user","content":"hi"}]`, "high", "codex_cli_rs/1.0", ""},
		{"incremental", `[{"role":"user","content":"next"}]`, "disabled", "codex_cli_rs/1.0", "resp_native"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := ojson.NewDocString(`{"model":"gpt-6.3-astra","input":` + tc.input + `}`)
			if err := body.Set("reasoning.effort", tc.effort); err != nil {
				t.Fatal(err)
			}
			if tc.previous != "" {
				if err := body.Set("previous_response_id", tc.previous); err != nil {
					t.Fatal(err)
				}
			}
			opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse, Headers: map[string][]string{"User-Agent": {tc.ua}}}
			req := cliproxyexecutor.Request{Model: "gpt-6.3-astra", Payload: body.Bytes()}
			prepared, err := exec.prepareCodexWebsocketStream(t.Context(), auth, req, opts)
			if err != nil {
				t.Fatal(err)
			}
			got := ojson.ParseBytes(prepared.clientBody)
			if got.Get("reasoning.effort").String() != tc.effort || got.Get("previous_response_id").String() != tc.previous || got.Get("input").Raw != tc.input {
				t.Fatalf("native request was changed, got effort %q and %d input items", got.Get("reasoning.effort").String(), got.Get("input.#").Int())
			}
		})
	}
}

func TestCodexSDKPersistentUsesSelectedCapabilities(t *testing.T) {
	const raw = `{"input":"review",` + persistentSDKSettings + `}`
	const id = "gpt-6.3-astra"
	auth := codexOAuthTestAuth("https://proxy.example.com")
	exec := NewCodexWebsocketsExecutor(&config.Config{})
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse}
	for _, tc := range []struct {
		name, model, metadataID, wantError string
		advertise                          bool
	}{
		{"alias uses active catalog", "astra-alias", id, "", true},
		{"route disables mode", id, id, "support", false},
		{"no prompt template", "custom", "custom", "template", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			info := &registry.ModelInfo{ID: tc.model, MetadataModelID: tc.metadataID}
			if tc.advertise {
				info.Thinking = &registry.ThinkingSupport{Modes: []string{"persistent"}}
			}
			req := cliproxyexecutor.Request{Model: tc.model, Payload: []byte(raw), Metadata: map[string]any{"cliproxy.resolved_codex_oauth_model_info": info}}
			prepared, err := exec.prepareCodexWebsocketStream(t.Context(), auth, req, opts)
			if tc.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantError) {
					t.Fatalf("want %s, got %v", tc.wantError, err)
				}
				return
			}
			if err != nil || ojson.GetBytes(prepared.clientBody, "reasoning.effort").String() != "disabled" {
				t.Fatalf("alias did not use catalog metadata: %v", err)
			}
		})
	}
}

func TestCodexSDKPersistentTokenCountAndPreviousID(t *testing.T) {
	auth := codexOAuthTestAuth("https://proxy.example.com")
	cfg := &config.Config{}
	exec := NewCodexExecutor(cfg)
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse}
	req := cliproxyexecutor.Request{Model: "gpt-6.3-astra"}
	count := func(raw string) int64 {
		t.Helper()
		req.Payload = []byte(raw)
		resp, err := exec.CountTokens(t.Context(), auth, req, opts)
		if err != nil {
			t.Fatal(err)
		}
		return ojson.GetBytes(resp.Payload, "response.usage.input_tokens").Int()
	}
	base := count(`{"input":"hi"}`)
	const sdk = `{"input":"hi",` + persistentSDKSettings + `}`
	if got := count(sdk); base <= 0 || got <= base {
		t.Fatalf("base %d, persistent %d", base, got)
	}
	cfg.Payload.Filter = []config.PayloadFilterRule{{Models: []config.PayloadModelRule{{Name: req.Model, Protocol: "codex"}}, Params: []string{"input.3", "input.1", "input.0"}}}
	if got := count(sdk); got != base {
		t.Fatalf("filtered %d, want %d", got, base)
	}
	req.Payload = []byte(`{"previous_response_id":"resp_1","input":[{"type":"function_call_output","call_id":"call_1","output":"done"}],` + persistentSDKSettings + `}`)
	_, err := exec.CountTokens(t.Context(), auth, req, opts)
	if err == nil || !strings.Contains(err.Error(), "previous_response_id") {
		t.Fatalf("expected request for full replay, got %v", err)
	}
	_, err = NewCodexWebsocketsExecutor(cfg).prepareCodexWebsocketStream(t.Context(), auth, req, opts)
	if !cliproxyexecutor.IsUpstreamWebsocketTurnError(err) {
		t.Fatalf("expected WS full-context retry, got %v", err)
	}
}
