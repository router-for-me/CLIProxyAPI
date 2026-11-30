package cliproxy

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/api"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/copilot"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

const (
	autoChatModel   = "gpt-4.1"
	autoCodexModel  = "gpt-5.1-codex"
	autoClaudeModel = "claude-sonnet-4.6"
	autoLowScores   = `{"reasoning":0.10,"code_gen":0.20,"debugging":0.30,"tool_use":0.40}`
	autoHighScores  = `{"reasoning":0.10,"code_gen":0.90,"debugging":0.30,"tool_use":0.40}`
)

type copilotAutoCall struct {
	ctx    context.Context
	path   string
	header http.Header
	body   ojson.Result
}

type copilotAutoHarness struct {
	t         *testing.T
	cfg       *config.Config
	manager   *coreauth.Manager
	discovery *copilotCatalogRefresher
	handler   http.Handler
	now       time.Time
}

type copilotAutoTestSelector struct{}

func (copilotAutoTestSelector) Pick(_ context.Context, _, _ string, opts cliproxyexecutor.Options, auths []*coreauth.Auth) (*coreauth.Auth, error) {
	for _, auth := range auths {
		if auth.ID == opts.Headers.Get("X-Test-Account") {
			return auth, nil
		}
	}
	return nil, &coreauth.Error{Code: "auth_not_found", Message: "requested test account is unavailable"}
}

func newCopilotAutoHarness(t *testing.T, handle func(http.ResponseWriter, copilotAutoCall), catalog ...http.HandlerFunc) *copilotAutoHarness {
	t.Helper()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if req.URL.Path == "/copilot_internal/user" {
			if !strings.HasPrefix(req.Header.Get("Authorization"), "Bearer github-test-") {
				t.Error("subscription lookup did not use the GitHub grant")
			}
			fmt.Fprint(w, `{"copilot_plan":"individual"}`)
			return
		}
		if !strings.HasPrefix(req.Header.Get("Authorization"), "Bearer cpa-test-") {
			t.Error("upstream did not get the selected Copilot API bearer")
		}
		if len(catalog) > 0 && (req.URL.Path == "/models" || req.URL.Path == "/meta") {
			catalog[0].ServeHTTP(w, req)
			return
		}
		switch req.URL.Path {
		case "/models":
			fmt.Fprint(w, `{"data":[
				{"id":"gpt-4.1","supported_endpoints":["/chat/completions"],"model_picker_enabled":false},
				{"id":"gpt-5.1-codex","supported_endpoints":["/responses"],"model_picker_enabled":false},
				{"id":"claude-sonnet-4.6","supported_endpoints":["/v1/messages"],"billing":{"restricted_to":["pro_plus","business","enterprise","max"]},"model_picker_enabled":false},
				{"id":"claude-sonnet-5","supported_endpoints":["/v1/messages","/chat/completions"],"billing":{"restricted_to":["pro","pro_plus","business","enterprise","max"]},"model_picker_enabled":false}
			]}`)
		case "/meta":
			enabled := !strings.HasSuffix(req.Header.Get("Authorization"), "disabled")
			fmt.Fprintf(w, `{"models":{"data":[]},"auto":{"default_tier":"balance","tiers":[{"id":"balance","status":{"enabled":%t}}]}}`, enabled)
		default:
			if req.Method != http.MethodPost {
				t.Errorf("upstream method = %q", req.Method)
			}
			body, err := io.ReadAll(req.Body)
			if err != nil {
				t.Error(err)
			}
			handle(w, copilotAutoCall{req.Context(), req.URL.Path, req.Header, ojson.ParseBytes(body)})
		}
	}))
	t.Cleanup(upstream.Close)
	address, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	transport := upstream.Client().Transport
	cfg := &config.Config{AuthDir: t.TempDir(), RequestRetry: 4}
	m := coreauth.NewManager(nil, copilotAutoTestSelector{}, nil)
	m.SetConfig(cfg)
	m.SetRetryConfig(cfg.RequestRetry, 0, 0)
	m.SetRoundTripperProvider(copilotAccountTransport(func(_ *coreauth.Auth) http.RoundTripper {
		return copilotCatalogTransport(func(req *http.Request) (*http.Response, error) {
			if req.URL.Scheme != "https" || (req.URL.Host != "api.individual.githubcopilot.com" && !(req.URL.Host == "api.github.com" && req.URL.Path == "/copilot_internal/user")) {
				return nil, fmt.Errorf("unexpected upstream origin: %s", req.URL.Host)
			}
			local := req.Clone(req.Context())
			local.URL.Scheme, local.URL.Host, local.Host = address.Scheme, address.Host, address.Host
			return transport.RoundTrip(local)
		})
	}))
	h := &copilotAutoHarness{t: t, cfg: cfg, manager: m, discovery: newCopilotCatalogTestRefresher(t, m, cfg), now: time.Now()}
	m.RegisterExecutor(executor.NewCopilotExecutor(cfg).WithClock(func() time.Time { return h.now }))
	srv := api.NewServer(cfg, m, nil, filepath.Join(t.TempDir(), "config.yaml"), api.WithMiddleware(func(c *gin.Context) {
		if caller := c.GetHeader("X-Test-Caller"); caller != "" {
			c.Set("userApiKey", caller)
		}
	}))
	t.Cleanup(func() {
		if err := srv.Stop(context.Background()); err != nil {
			t.Error(err)
		}
	})
	h.handler = srv.Handler()
	return h
}

func (h *copilotAutoHarness) addAccount(name string) string {
	h.t.Helper()
	id := h.t.Name() + "-" + name
	_, err := h.manager.Register(h.t.Context(), &coreauth.Auth{
		ID: id, Provider: copilot.Provider, Status: coreauth.StatusActive,
		Metadata: map[string]any{
			"access_token":  "cpa-test-" + name,
			"refresh_token": "github-test-" + name,
			"base_url":      "https://api.individual.githubcopilot.com",
			"expired":       time.Now().Add(24 * time.Hour).Format(time.RFC3339),
		},
	})
	if err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(id) })
	h.discovery.reconcileID(h.t.Context(), id, time.Now())
	job := <-h.discovery.jobs
	if err = h.discovery.fetch(job); err != nil {
		h.t.Fatal(err)
	}
	h.discovery.finish(job, time.Now())
	job.cancel()
	h.discovery.reconcileID(h.t.Context(), id, time.Now())
	return id
}

func (h *copilotAutoHarness) request(path, account, caller, session, idempotency string, body []byte) *httptest.ResponseRecorder {
	h.t.Helper()
	req := httptest.NewRequestWithContext(h.t.Context(), http.MethodPost, path, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Test-Account", account)
	req.Header.Set("X-Test-Caller", caller)
	req.Header.Set("X-Session-Id", session)
	req.Header.Set("Idempotency-Key", idempotency)
	out := httptest.NewRecorder()
	h.handler.ServeHTTP(out, req)
	return out
}

func copilotAutoSelection(model, endpoint, token string, expires time.Time, extra string) string {
	return fmt.Sprintf(`{"selected_model":{"id":%q,"supported_endpoints":[%q],"model_picker_enabled":false,"capabilities":{"type":"chat","supports":{"tool_calls":true,"vision":true}}},"session_token":%q,"expires_at":%d%s}`, model, endpoint, token, expires.Unix(), extra)
}

func writeCopilotAutoInference(w http.ResponseWriter, call copilotAutoCall) {
	model := call.body.Get("model").String()
	switch call.path {
	case copilot.Chat:
		if call.body.Get("stream").Bool() {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, "data: {\"id\":\"chat\",\"model\":%q,\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"ok\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":11,\"completion_tokens\":1,\"prompt_tokens_details\":{\"cached_tokens\":7}}}\n\ndata: [DONE]\n\n", model)
		} else {
			fmt.Fprintf(w, `{"id":"chat","model":%q,"object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":11,"completion_tokens":1,"prompt_tokens_details":{"cached_tokens":7}}}`, model)
		}
	case copilot.Responses:
		const output = `[{"type":"message","role":"assistant","id":"msg_auto","status":"completed","content":[{"type":"output_text","text":"ok","annotations":[]}]}]`
		response := fmt.Sprintf(`{"id":"resp_auto","object":"response","model":%q,"status":"completed","output":%s,"usage":{"input_tokens":11,"output_tokens":1,"input_tokens_details":{"cached_tokens":7}}}`, model, output)
		if call.body.Get("stream").Bool() {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, "data: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_auto\",\"model\":%q,\"output\":[]}}\n\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"ok\"}\n\ndata: {\"type\":\"response.completed\",\"response\":%s}\n\n", model, response)
		} else {
			fmt.Fprint(w, response)
		}
	case copilot.Messages:
		if call.body.Get("stream").Bool() {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, "data: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_auto\",\"model\":%q,\"type\":\"message\",\"role\":\"assistant\",\"content\":[],\"usage\":{\"input_tokens\":11,\"cache_read_input_tokens\":7}}}\n\n", model)
			for _, event := range []string{
				`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
				`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"ok"}}`,
				`{"type":"content_block_stop","index":0}`,
				`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":1}}`,
				`{"type":"message_stop"}`,
			} {
				fmt.Fprintf(w, "data: %s\n\n", event)
			}
			return
		}
		fmt.Fprintf(w, `{"id":"msg_auto","model":%q,"type":"message","role":"assistant","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":11,"output_tokens":1,"cache_read_input_tokens":7}}`, model)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func TestCopilotAutoGlobalSelection(t *testing.T) {
	var selections, inferences atomic.Int32
	h := newCopilotAutoHarness(t, func(w http.ResponseWriter, call copilotAutoCall) {
		if call.path == "/auto" {
			selections.Add(1)
			fmt.Fprint(w, copilotAutoSelection(autoChatModel, copilot.Chat, "token", time.Now().Add(time.Hour), ""))
			return
		}
		inferences.Add(1)
		if call.path != copilot.Chat || call.body.Get("model").String() != autoChatModel || call.header.Get("Copilot-Session-Token") != "token" {
			t.Errorf("unexpected inference: path=%s model=%s", call.path, call.body.Get("model").String())
		}
		writeCopilotAutoInference(w, call)
	})
	account := h.addAccount("enabled")
	out := h.request("/v1/chat/completions", account, "caller", "session", "", []byte(`{"model":"auto","messages":[{"role":"user","content":"hello"}]}`))
	if out.Code != http.StatusOK || selections.Load() != 1 || inferences.Load() != 1 {
		t.Fatalf("Auto-only account: HTTP %d, selections=%d inferences=%d", out.Code, selections.Load(), inferences.Load())
	}

	globalID := t.Name() + "-global"
	t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(globalID) })
	for _, tc := range []struct {
		created int64
		want    string
	}{{0, copilot.FusionStandardModel}, {1, "z-global-chat"}} {
		GlobalModelRegistry().RegisterClient(globalID, "openai", []*registry.ModelInfo{{ID: "z-global-chat", Created: tc.created}})
		if got := util.ResolveAutoModel("auto"); got != tc.want {
			t.Fatalf("bare auto with z-global-chat created=%d chose %q, want %q", tc.created, got, tc.want)
		}
	}
}

func TestCopilotAutoReplayCLI(t *testing.T) {
	type step struct {
		model, advertised, token string
		prompt, policy           string
		intent                   string
		turns, skip              int
		state                    string
	}
	checks := map[int]step{
		1:  {autoChatModel, copilot.Chat, "inference-01", "U01", `,"hydra_scores":` + autoLowScores + `,"multi_turn":{"anchor_skip":1,"initial_skip":1,"context_window":2}`, "anchor", 0, 0, ""},
		3:  {autoCodexModel, copilot.Responses, "inference-unused-03", "U01\n\nU02\n\nU03", `,"hydra_scores":` + autoLowScores + `,"multi_turn":{"initial_skip":1,"context_window":1}`, "drift_check", 2, 1, ""},
		5:  {autoCodexModel, copilot.Responses, "inference-05", "U04\n\nU05", `,"hydra_scores":` + autoHighScores + `,"multi_turn":{"anchor_skip":1}`, "drift_check", 4, 2, ""},
		7:  {autoCodexModel, copilot.Responses, "inference-07", "U02\n\nU03\n\nU04\n\nU05\n\nU06\n\nU07", `,"hydra_scores":` + autoHighScores + `,"hydra_rl_multi_turn":{"state_token":"rl-07","skip_turns":2}`, "drift_check", 2, 2, ""},
		10: {autoClaudeModel, copilot.Messages, "inference-10", "U05\n\nU06\n\nU07\n\nU08\n\nU09\n\nU10", `,"hydra_rl_multi_turn":{"state_token":"rl-10","skip_turns":0}`, "", 0, 0, "rl-07"},
		11: {autoChatModel, copilot.Chat, "inference-11", "U06\n\nU07\n\nU08\n\nU09\n\nU10\n\nU11", `,"hydra_scores":` + autoLowScores + `,"multi_turn":{"anchor_skip":1,"context_window":0}`, "", 0, 0, "rl-10"},
		13: {autoClaudeModel, copilot.Messages, "inference-unused-13", "U13", `,"hydra_scores":` + autoLowScores, "drift_check", 2, 2, ""},
	}
	order := []int{1, 3, 5, 7, 10, 11, 13}
	var selectionCount, inferenceCount atomic.Int32
	calls := make(chan copilotAutoCall, 32)
	expires := time.Now().Add(time.Hour)
	h := newCopilotAutoHarness(t, func(w http.ResponseWriter, call copilotAutoCall) {
		calls <- call
		if call.path == "/auto" {
			index := int(selectionCount.Add(1)) - 1
			if index >= len(order) {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			s := checks[order[index]]
			fmt.Fprint(w, copilotAutoSelection(s.model, s.advertised, s.token, expires, s.policy))
			return
		}
		if inferenceCount.Add(1) == 1 {
			fmt.Fprint(w, `{"id":"chat-01","model":"gpt-4.1","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","tool_calls":[{"id":"call_01","type":"function","function":{"name":"lookup","arguments":"{}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":11,"completion_tokens":1,"prompt_tokens_details":{"cached_tokens":7}}}`)
			return
		}
		writeCopilotAutoInference(w, call)
	})
	account := h.addAccount("enabled")
	disabled := h.addAccount("disabled")
	if models := GlobalModelRegistry().GetModelsForClient(account); len(models) != 1 || models[0].ID != copilot.FusionStandardModel {
		t.Fatalf("Auto-only account published %+v", models)
	}
	if models := GlobalModelRegistry().GetModelsForClient(disabled); len(models) != 0 {
		t.Fatalf("disabled account published %+v", models)
	}
	list := httptest.NewRecorder()
	h.handler.ServeHTTP(list, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	if !slices.ContainsFunc(ojson.GetBytesNoCopy(list.Body.Bytes(), "data").Array(), func(item ojson.Result) bool { return item.Get("id").String() == copilot.FusionStandardModel }) {
		t.Fatalf("model list omitted copilot/fusion-standard: %s", list.Body.Bytes())
	}

	doc := ojson.NewDocString(`{"model":"copilot/fusion-standard","messages":[{"role":"system","content":"SYSTEM"}],"tools":[{"type":"function","function":{"name":"lookup","description":"lookup","parameters":{"type":"object"}}}]}`)
	readCall := func() copilotAutoCall {
		t.Helper()
		select {
		case c := <-calls:
			return c
		default:
			t.Fatal("missing upstream call")
			return copilotAutoCall{}
		}
	}
	checkInference := func(round int, call copilotAutoCall, model, path, token, initiator string) {
		t.Helper()
		if call.path != path || call.body.Get("model").String() != model || call.header.Get("Copilot-Session-Token") != token || call.header.Get("X-Initiator") != initiator {
			t.Fatalf("round %d inference = %s model=%s token=%s initiator=%s", round, call.path, call.body.Get("model").String(), call.header.Get("Copilot-Session-Token"), call.header.Get("X-Initiator"))
		}
	}
	model, endpoint, token := "", "", ""
	// In CLI 1.0.117 the Sonnet 4.6 candidate advertises Messages but infers on Chat.
	wireEndpoints := map[string]string{autoChatModel: copilot.Chat, autoCodexModel: copilot.Responses, autoClaudeModel: copilot.Chat}
	for round := 1; round <= 13; round++ {
		_ = doc.Set("messages.-1", map[string]string{"role": "user", "content": fmt.Sprintf("U%02d", round)})
		stream := round == 2 || round == 8 || round == 10
		_ = doc.Set("stream", stream)
		out := h.request("/v1/chat/completions", account, "caller", "session-13", "", doc.Bytes())
		if out.Code != http.StatusOK || (stream && !strings.Contains(out.Body.String(), "data: ")) {
			t.Fatalf("round %d status=%d body=%s", round, out.Code, out.Body.String())
		}
		if s, lookup := checks[round]; lookup {
			auto := readCall()
			if auto.path != "/auto" || auto.header.Get("Copilot-Session-Token") != "" || auto.body.Get("prompt").String() != s.prompt || auto.body.Get("has_image").Type != ojson.False || !auto.body.Get("fusion").Bool() {
				t.Fatalf("round %d /auto = %s %s", round, auto.path, auto.body.Raw)
			}
			drift, rl := auto.body.Get("multi_turn"), auto.body.Get("hydra_rl_multi_turn")
			if s.intent == "" {
				if drift.Exists() || rl.Get("state_token").String() != s.state || len(rl.Map()) != 1 {
					t.Fatalf("round %d RL continuation = %s", round, auto.body.Raw)
				}
			} else if drift.Get("routing_intent").String() != s.intent || drift.Get("turns_since_anchor").Int() != int64(s.turns) || !rl.IsObject() || len(rl.Map()) != 0 {
				t.Fatalf("round %d scoring request = %s", round, auto.body.Raw)
			} else if s.intent == "drift_check" {
				wantScores := autoLowScores
				if round == 7 {
					wantScores = autoHighScores
				}
				vector, want := drift.Get("anchor_cap_vector"), ojson.Parse(wantScores)
				if drift.Get("current_skip_window").Int() != int64(s.skip) || len(vector.Map()) != len(want.Map()) ||
					vector.Get("reasoning").Float() != want.Get("reasoning").Float() || vector.Get("code_gen").Float() != want.Get("code_gen").Float() ||
					vector.Get("debugging").Float() != want.Get("debugging").Float() || vector.Get("tool_use").Float() != want.Get("tool_use").Float() {
					t.Fatalf("round %d old anchor = %s", round, drift.Raw)
				}
			} else if len(drift.Map()) != 2 || len(auto.body.Map()) != 6 || auto.body.Get("tier").String() != "balance" {
				t.Fatalf("first selection was not minimal: %s", auto.body.Raw)
			}
			if round != 3 && round != 13 {
				model, endpoint, token = s.model, wireEndpoints[s.model], s.token
			}
		}
		inference := readCall()
		checkInference(round, inference, model, endpoint, token, "user")
		if round == 1 {
			_ = doc.SetRaw("messages.-1", ojson.GetBytesNoCopy(out.Body.Bytes(), "choices.0.message").Raw)
			_ = doc.SetRaw("messages.-1", `{"role":"tool","tool_call_id":"call_01","content":"TOOL"}`)
			out = h.request("/v1/chat/completions", account, "caller", "session-13", "", doc.Bytes())
			if out.Code != http.StatusOK {
				t.Fatalf("tool continuation status=%d body=%s", out.Code, out.Body.String())
			}
			continuation := readCall()
			checkInference(round, continuation, model, endpoint, token, "agent")
			if id := inference.header.Get("X-Interaction-Id"); id == "" || id != continuation.header.Get("X-Interaction-Id") {
				t.Fatal("tool continuation changed interaction ID")
			}
		}
		_ = doc.SetRaw("messages.-1", `{"role":"assistant","content":"ASSISTANT"}`)
		if len(calls) != 0 {
			t.Fatalf("round %d had an extra upstream call", round)
		}
	}
	if selectionCount.Load() != 7 || inferenceCount.Load() != 14 {
		t.Fatalf("got %d selections and %d inferences", selectionCount.Load(), inferenceCount.Load())
	}
}

func copilotAutoChatInput(text string) []byte {
	doc := ojson.NewDocString(`{"model":"copilot/fusion-standard","messages":[{"role":"user"}]}`)
	_ = doc.Set("messages.0.content", text)
	return doc.Bytes()
}

func TestCopilotAutoIsolatesSessionsCallersAndCredentials(t *testing.T) {
	var selections atomic.Int32
	seen := make(chan copilotAutoCall, 1)
	expires := time.Now().Add(time.Hour)
	h := newCopilotAutoHarness(t, func(w http.ResponseWriter, call copilotAutoCall) {
		if call.path == "/auto" {
			n := selections.Add(1)
			fmt.Fprint(w, copilotAutoSelection(autoChatModel, copilot.Chat, fmt.Sprintf("token-%d", n), expires, `,"hydra_rl_multi_turn":{"state_token":"state","skip_turns":2}`))
			return
		}
		seen <- call
		writeCopilotAutoInference(w, call)
	})
	a, b := h.addAccount("a"), h.addAccount("b")
	count := func(session string) {
		t.Helper()
		response := h.request("/v1/messages/count_tokens", a, "caller", session, "", copilotAutoChatInput("same text"))
		if response.Code != http.StatusOK || ojson.GetBytesNoCopy(response.Body.Bytes(), "input_tokens").Int() <= 0 {
			t.Fatalf("count failed: %d %s", response.Code, response.Body.String())
		}
	}
	count("cold")
	if n := selections.Load(); n != 0 || len(seen) != 0 {
		t.Fatalf("cold count caused %d requests", n)
	}
	run := func(account, caller, session, key, token string) copilotAutoCall {
		t.Helper()
		out := h.request("/v1/chat/completions", account, caller, session, key, copilotAutoChatInput("same text"))
		if out.Code != http.StatusOK || len(seen) != 1 {
			t.Fatalf("request status=%d body=%s, %d inferences", out.Code, out.Body.String(), len(seen))
		}
		call := <-seen
		if call.header.Get("Copilot-Session-Token") != token {
			t.Fatalf("session %q token=%s, want %s", session, call.header.Get("Copilot-Session-Token"), token)
		}
		return call
	}
	first := run(a, "caller", "one", "turn-1", "token-1")
	run(a, "caller", "two", "turn-1", "token-2")
	duplicate := run(a, "caller", "one", "turn-1", "token-1")
	if first.header.Get("X-Interaction-Id") != duplicate.header.Get("X-Interaction-Id") {
		t.Fatal("duplicate did not reuse its interaction")
	}
	second := run(a, "caller", "one", "turn-2", "token-1")
	if first.header.Get("X-Interaction-Id") == second.header.Get("X-Interaction-Id") {
		t.Fatal("new identical user text did not start a new interaction")
	}
	count("one")
	run(a, "other-caller", "one", "turn-1", "token-3")
	run(a, "caller", "one", "turn-3", "token-1")
	run(a, "caller", "one", "turn-4", "token-4")
	run(b, "caller", "one", "turn-5", "token-5")
	// Switching accounts preserves each credential's own skip window.
	run(a, "caller", "one", "turn-6", "token-4")
	current, _ := h.manager.GetByID(a)
	if _, _, err := h.manager.Modify(t.Context(), a, current.RegistrationEpoch, func(auth *coreauth.Auth) error {
		auth.Metadata["access_token"] = "cpa-test-a-rotated"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	run(a, "caller", "one", "turn-7", "token-6")
	run(a, "caller", "", "", "token-7")
	run(a, "caller", "", "", "token-8")
	run(a, "caller", "", "retry-me", "token-9")
	run(a, "caller", "", "retry-me", "token-9")
	if n := selections.Load(); n != 9 {
		t.Fatalf("selections = %d, want 9", n)
	}
}

func TestCopilotAutoRefreshBeforeSkip(t *testing.T) {
	t.Run("scoring", func(t *testing.T) {
		testCopilotAutoRefreshBeforeSkip(t, `,"multi_turn":{"anchor_skip":20},"hydra_scores":`+autoLowScores, func(body ojson.Result) bool {
			return body.Get("multi_turn.routing_intent").String() == "drift_check" && body.Get("multi_turn.turns_since_anchor").Int() == 2
		})
	})
	t.Run("reinforcement learning", func(t *testing.T) {
		testCopilotAutoRefreshBeforeSkip(t, `,"hydra_rl_multi_turn":{"state_token":"expiring-rl","skip_turns":2}`, func(body ojson.Result) bool {
			return !body.Get("multi_turn").Exists() && body.Get("hydra_rl_multi_turn.state_token").String() == "expiring-rl" && body.Get("hydra_rl_multi_turn.advance").Type == ojson.False
		})
	})
}

func testCopilotAutoRefreshBeforeSkip(t *testing.T, policy string, check func(ojson.Result) bool) {
	t.Helper()
	var selections atomic.Int32
	selected := make(chan copilotAutoCall, 2)
	inferred := make(chan copilotAutoCall, 3)
	start := time.Now().Truncate(time.Second)
	h := newCopilotAutoHarness(t, func(w http.ResponseWriter, call copilotAutoCall) {
		if call.path == "/auto" {
			selected <- call
			n := selections.Add(1)
			fmt.Fprint(w, copilotAutoSelection(autoChatModel, copilot.Chat, fmt.Sprintf("token-%d", n), start.Add(time.Duration(n)*2*time.Minute), policy))
			return
		}
		inferred <- call
		writeCopilotAutoInference(w, call)
	})
	a := h.addAccount("refresh")
	h.now = start
	for i, offset := range []time.Duration{0, 59 * time.Second, 61 * time.Second} {
		h.now = start.Add(offset)
		out := h.request("/v1/chat/completions", a, "caller", "session", "", copilotAutoChatInput(fmt.Sprintf("U%d", i+1)))
		if out.Code != http.StatusOK || len(inferred) != 1 {
			t.Fatalf("refresh round %d: %d %s", i+1, out.Code, out.Body.String())
		}
		want := "token-1"
		if i == 2 {
			want = "token-2"
		}
		if call := <-inferred; call.header.Get("Copilot-Session-Token") != want {
			t.Fatalf("refresh round %d used %s, want %s", i+1, call.header.Get("Copilot-Session-Token"), want)
		}
	}
	if selections.Load() != 2 {
		t.Fatalf("unexpected selections: %d", selections.Load())
	}
	<-selected
	if call := <-selected; !check(call.body) || call.body.Get("prompt").String() != "U1\n\nU2\n\nU3" {
		t.Fatalf("unexpected refresh selection: %s", call.body.Raw)
	}
}

func TestCopilotAutoSelectionFailuresRecover(t *testing.T) {
	for _, tc := range []struct {
		name                string
		status, tries, want int
		extra               string
	}{
		{"unavailable", 503, 2, 503, ""},
		{"unauthorized", 401, 1, 401, ""},
		{"not found", 404, 1, 404, ""},
		{"empty rl", 200, 2, 502, `,"hydra_rl_multi_turn":{}`},
		{"missing state token", 200, 2, 502, `,"hydra_rl_multi_turn":{"skip_turns":2}`},
		{"rl skip above limit", 200, 2, 502, `,"hydra_rl_multi_turn":{"state_token":"rl","skip_turns":8}`},
		{"invalid 200", 200, 2, 502, "broken"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var selections, inferences atomic.Int32
			expires := time.Now().Add(time.Hour)
			h := newCopilotAutoHarness(t, func(w http.ResponseWriter, call copilotAutoCall) {
				if call.path != "/auto" {
					inferences.Add(1)
					writeCopilotAutoInference(w, call)
					return
				}
				if int(selections.Add(1)) <= tc.tries {
					w.WriteHeader(tc.status)
					fmt.Fprint(w, copilotAutoSelection(autoChatModel, copilot.Chat, "private-selection-token", expires, tc.extra))
					return
				}
				fmt.Fprint(w, copilotAutoSelection(autoChatModel, copilot.Chat, "recovered", expires, ""))
			})
			a := h.addAccount("error")
			out := h.request("/v1/chat/completions", a, "caller", "session", "", copilotAutoChatInput("U1"))
			if out.Code != tc.want || int(selections.Load()) != tc.tries || inferences.Load() != 0 || strings.Contains(out.Body.String(), "private-selection-token") {
				t.Fatalf("selection failure status=%d selections=%d inferences=%d body=%s", out.Code, selections.Load(), inferences.Load(), out.Body.String())
			}
			if tc.status == http.StatusUnauthorized {
				// A routing 401 now rejects the credential, just like an inference 401.
				blocked := h.request("/v1/chat/completions", a, "caller", "session", "", copilotAutoChatInput("U2"))
				if blocked.Code != http.StatusServiceUnavailable || int(selections.Load()) != tc.tries || inferences.Load() != 0 {
					t.Fatalf("rejected credential retried: HTTP %d selections=%d inferences=%d", blocked.Code, selections.Load(), inferences.Load())
				}
				a = h.addAccount("healthy")
			}
			out = h.request("/v1/chat/completions", a, "caller", "session", "", copilotAutoChatInput("U2"))
			if out.Code != http.StatusOK || int(selections.Load()) != tc.tries+1 || inferences.Load() != 1 {
				t.Fatalf("next turn failed status=%d selections=%d inferences=%d body=%s", out.Code, selections.Load(), inferences.Load(), out.Body.String())
			}
		})
	}
}

func TestCopilotAutoInferenceQuotaError(t *testing.T) {
	var selections, inferences atomic.Int32
	expires := time.Now().Add(time.Hour)
	h := newCopilotAutoHarness(t, func(w http.ResponseWriter, call copilotAutoCall) {
		if call.path == "/auto" {
			selections.Add(1)
			fmt.Fprint(w, copilotAutoSelection(autoChatModel, copilot.Chat, "inference-token", expires, ""))
			return
		}
		inferences.Add(1)
		w.WriteHeader(http.StatusPaymentRequired)
		fmt.Fprint(w, `{"error":{"code":"quota_exceeded","message":"No remaining Copilot credits"}}`)
	})
	a := h.addAccount("quota")
	out := h.request("/v1/chat/completions", a, "caller", "session", "", copilotAutoChatInput("U1"))
	if out.Code != http.StatusPaymentRequired || ojson.GetBytesNoCopy(out.Body.Bytes(), "error.code").String() != "quota_exceeded" || selections.Load() != 1 || inferences.Load() != 1 {
		t.Fatalf("incorrect quota failure status=%d selections=%d inferences=%d body=%s", out.Code, selections.Load(), inferences.Load(), out.Body.String())
	}
}

func TestCopilotAutoDefaultScoringCadence(t *testing.T) {
	selected := make(chan copilotAutoCall, 21)
	expires := time.Now().Add(time.Hour)
	h := newCopilotAutoHarness(t, func(w http.ResponseWriter, call copilotAutoCall) {
		if call.path == "/auto" {
			selected <- call
			fmt.Fprint(w, copilotAutoSelection(autoChatModel, copilot.Chat, "token", expires, `,"hydra_scores":`+autoLowScores))
			return
		}
		if call.body.Get("model").String() != autoChatModel {
			t.Error("wrong model on stable route")
		}
		writeCopilotAutoInference(w, call)
	})
	a := h.addAccount("defaults")
	var rounds []int
	var windows []int64
	for i := 1; i <= 20; i++ {
		out := h.request("/v1/chat/completions", a, "caller", "session", "", copilotAutoChatInput(fmt.Sprintf("U%02d", i)))
		if out.Code != http.StatusOK {
			t.Fatalf("default round %d: %d %s", i, out.Code, out.Body.String())
		}
		if len(selected) > 0 {
			call := <-selected
			rounds = append(rounds, i)
			windows = append(windows, call.body.Get("multi_turn.current_skip_window").Int())
		}
	}
	if want := []int{1, 2, 5, 10, 19}; !slices.Equal(rounds, want) {
		t.Fatalf("scored rounds = %v, want %v", rounds, want)
	}
	if want := []int64{0, 2, 4, 8, 16}; !slices.Equal(windows, want) {
		t.Fatalf("reported skip windows = %v, want %v", windows, want)
	}
}

func TestCopilotAutoPolicyAloneDoesNotEnableScoring(t *testing.T) {
	var selections atomic.Int32
	expires := time.Now().Add(time.Hour)
	h := newCopilotAutoHarness(t, func(w http.ResponseWriter, call copilotAutoCall) {
		if call.path == "/auto" {
			selections.Add(1)
			fmt.Fprint(w, copilotAutoSelection(autoChatModel, copilot.Chat, "ordinary-token", expires, `,"multi_turn_mode":"model_cards","multi_turn":{"enabled":true,"anchor_skip":0}`))
			return
		}
		if call.header.Get("Copilot-Session-Token") != "ordinary-token" {
			t.Error("ordinary reuse lost the selected token")
		}
		writeCopilotAutoInference(w, call)
	})
	a := h.addAccount("ordinary")
	for i := range 5 {
		out := h.request("/v1/chat/completions", a, "caller", "session", "", copilotAutoChatInput(fmt.Sprintf("U%d", i+1)))
		if out.Code != http.StatusOK {
			t.Fatalf("ordinary reuse returned %d", out.Code)
		}
	}
	if got := selections.Load(); got != 1 {
		t.Fatalf("policy produced %d selections, want 1", got)
	}
}

func TestCopilotAutoPromptHistoryAndImage(t *testing.T) {
	selected := make(chan copilotAutoCall, 4)
	expires := time.Now().Add(time.Hour)
	h := newCopilotAutoHarness(t, func(w http.ResponseWriter, call copilotAutoCall) {
		if call.path == "/auto" {
			selected <- call
			fmt.Fprint(w, copilotAutoSelection(autoChatModel, copilot.Chat, "token", expires, ""))
			return
		}
		if call.body.Get("messages.5.content.1.type").String() == "image_url" && call.header.Get("Copilot-Vision-Request") != "true" {
			t.Error("image did not set the inference vision header")
		}
		writeCopilotAutoInference(w, call)
	})
	a := h.addAccount("prompt")
	doc := ojson.NewDocString(`{"model":"copilot/fusion-standard","messages":[{"role":"user","content":"too old"},{"role":"system","content":"system"},{"role":"user","content":"recent"},{"role":"assistant","content":"assistant"},{"role":"tool","tool_call_id":"call","content":"tool"},{"role":"user","content":[{"type":"text","text":"CURRENT"},{"type":"image_url","image_url":{"url":"data:image/png;base64,eA=="}}]}]}`)
	_ = doc.Set("messages.0.content", strings.Repeat("P", 200000))
	long := strings.Repeat("X", 200000)
	for i, tc := range []struct {
		text, prompt string
	}{{"CURRENT", "recent\n\nCURRENT"}, {long, long}} {
		_ = doc.Set("messages.5.content.0.text", tc.text)
		out := h.request("/v1/chat/completions", a, "caller", fmt.Sprint(i), "", doc.Bytes())
		if out.Code != http.StatusOK || len(selected) != 1 {
			t.Fatalf("long prompt round %d: HTTP %d", i, out.Code)
		}
		call := <-selected
		if prompt := call.body.Get("prompt").String(); prompt != tc.prompt || !call.body.Get("has_image").Bool() {
			t.Fatalf("round %d /auto prompt length=%d, want %d, has_image=%v", i, len(prompt), len(tc.prompt), call.body.Get("has_image").Bool())
		}
	}
	for i, tc := range []struct {
		history string
		fits    bool
	}{
		{strings.Repeat("A", 4076), true},
		{strings.Repeat("A", 4077), false},
		{strings.Repeat("A", 4076) + "\n", false},
		{strings.Repeat("汉", 510), true},
		{strings.Repeat("😀", 511), false},
	} {
		doc := ojson.NewDocString(`{"model":"copilot/fusion-standard","messages":[{"role":"user"},{"role":"user","content":"C"}]}`)
		_ = doc.Set("messages.0.content", tc.history)
		out := h.request("/v1/chat/completions", a, "caller", fmt.Sprintf("budget-%d", i), "", doc.Bytes())
		if out.Code != http.StatusOK || len(selected) != 1 {
			t.Fatalf("budget case %d returned HTTP %d", i, out.Code)
		}
		want := "C"
		if tc.fits {
			want = tc.history + "\n\nC"
		}
		if got := (<-selected).body.Get("prompt").String(); got != want {
			t.Fatalf("budget case %d sent %d bytes, want %d", i, len(got), len(want))
		}
	}
}

func TestCopilotAutoRebuildsResponsesHistoryOnModelSwitch(t *testing.T) {
	var selects atomic.Int32
	inference := make(chan copilotAutoCall, 2)
	expires := time.Now().Add(time.Hour)
	h := newCopilotAutoHarness(t, func(w http.ResponseWriter, call copilotAutoCall) {
		if call.path == "/auto" {
			if selects.Add(1) == 1 {
				fmt.Fprint(w, copilotAutoSelection(autoCodexModel, copilot.Responses, "responses-token", expires, `,"hydra_rl_multi_turn":{"state_token":"response-rl"}`))
			} else {
				fmt.Fprint(w, copilotAutoSelection(autoChatModel, copilot.Chat, "chat-token", expires, ""))
			}
			return
		}
		inference <- call
		if call.path == copilot.Responses {
			fmt.Fprint(w, `{"id":"resp_previous","model":"gpt-5.1-codex","object":"response","status":"completed","output":[{"type":"reasoning","id":"rs_private","encrypted_content":"private-reasoning"},{"type":"message","id":"msg_private","role":"assistant","status":"completed","content":[{"type":"output_text","text":"Prior answer"}]}]}`)
			return
		}
		writeCopilotAutoInference(w, call)
	})
	a := h.addAccount("history")
	response := h.request("/v1/responses", a, "caller", "session", "", []byte(`{"model":"copilot/fusion-standard","input":"First prompt"}`))
	if response.Code != 200 || len(inference) != 1 || (<-inference).path != copilot.Responses {
		t.Fatalf("first native response: %d %s", response.Code, response.Body.String())
	}
	response = h.request("/v1/responses", a, "caller", "session", "", []byte(`{"model":"copilot/fusion-standard","input":"Second prompt","previous_response_id":"resp_previous"}`))
	if response.Code != 200 || len(inference) != 1 {
		t.Fatalf("switch response: %d %s", response.Code, response.Body.String())
	}
	call := <-inference
	if call.path != copilot.Chat || call.header.Get("Copilot-Session-Token") != "chat-token" || call.body.Get("previous_response_id").Exists() || strings.Contains(call.body.Raw, "private") {
		t.Fatalf("switch leaked old route data: %s %s", call.path, call.body.Raw)
	}
	for i, want := range []string{"First prompt", "Prior answer", "Second prompt"} {
		if got := call.body.Get(fmt.Sprintf("messages.%d.content", i)).String(); got != want {
			t.Fatalf("portable history item %d = %q, want %q", i, got, want)
		}
	}
	response = h.request("/v1/responses", a, "caller", "session", "", []byte(`{"model":"copilot/fusion-standard","input":"Third prompt","previous_response_id":"not-known"}`))
	if response.Code != 400 || !strings.Contains(response.Body.String(), "resend the full conversation history") || len(inference) != 0 {
		t.Fatalf("missing history: %d %s", response.Code, response.Body.String())
	}
}

func TestCopilotAutoGeminiImageSelection(t *testing.T) {
	for _, tc := range []struct {
		name, part string
		image      bool
	}{
		{"inline camel", `{"inlineData":{"mimeType":"image/png","data":"YQ=="}}`, true},
		{"inline snake", `{"inline_data":{"mime_type":"image/png","data":"YQ=="}}`, true},
		{"file snake", `{"file_data":{"mime_type":"image/png","file_uri":"https://example.com/img.png"}}`, true},
		{"file mixed", `{"fileData":{"mime_type":"IMAGE/PNG","fileUri":"https://example.com/img.png"}}`, true},
		{"document", `{"inline_data":{"mime_type":"application/pdf","data":"YQ=="}}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := make(chan copilotAutoCall, 2)
			h := newCopilotAutoHarness(t, func(w http.ResponseWriter, c copilotAutoCall) {
				calls <- c
				if c.path == "/auto" {
					fmt.Fprint(w, copilotAutoSelection(autoCodexModel, copilot.Responses, "token", time.Now().Add(time.Hour), ""))
					return
				}
				writeCopilotAutoInference(w, c)
			})
			account := h.addAccount("image")
			body := []byte(`{"contents":[{"role":"user","parts":[{"text":"describe"},` + tc.part + `]}]}`)
			out := h.request("/v1beta/models/copilot/fusion-standard:generateContent", account, "caller", "session", "", body)
			if out.Code != 200 || len(calls) != 2 {
				t.Fatalf("HTTP %d, upstream calls=%d: %s", out.Code, len(calls), out.Body.String())
			}
			selected, inferred := <-calls, <-calls
			if selected.path != "/auto" || selected.body.Get("has_image").Bool() != tc.image || selected.body.Get("prompt").String() != "describe" ||
				inferred.path != copilot.Responses || strings.Contains(inferred.body.Get("input").Raw, `"input_image"`) != tc.image {
				t.Fatalf("selection %s, inference %s", selected.body.Raw, inferred.body.Raw)
			}
		})
	}
}
