package cliproxy

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/copilot"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

const fusionModelsFixture = `{"data":[
    {"id":"solver","supported_endpoints":["/chat/completions"],"capabilities":{"supports":{"reasoning_effort":["low","medium","high"]}}},
    {"id":"reviewer","supported_endpoints":["/chat/completions"],"capabilities":{"supports":{"reasoning_effort":["low","medium","high"]}}},
    {"id":"editor","supported_endpoints":["/chat/completions"],"capabilities":{"supports":{"reasoning_effort":["low","medium","high"]}}}
]}`

func fusionTestCatalog(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/models" {
		fmt.Fprint(w, fusionModelsFixture)
		return
	}
	fmt.Fprint(w, `{"auto":{"default_tier":"efficiency","tiers":[{"id":"balance","enabled":true},{"id":"hydrafusion","status":{"enabled":true}},{"id":"hydrafusion-max","status":{"state":"enabled"}}]}}`)
}
func fusionTestPlan(w http.ResponseWriter, mode, pattern string, models ...string) {
	roles := map[string][]string{"solo": {"generation"}, "cascade": {"draft", "escalation", "repair"}, "critique": {"draft", "critic", "revision"}}[pattern]
	doc := ojson.NewDocString(`{"plan_version":"2","session":{"token":"plan-grant"}}`)
	_ = doc.Set("session.expires_at", time.Now().Add(time.Hour).Unix())
	_ = doc.Set("fusion_pattern", pattern)
	_ = doc.Set("fusion_mode", mode)
	for i, r := range roles {
		_ = doc.Set("steps.-1", map[string]string{"role": r, "model_id": models[i], "reasoning_effort": []string{"low", "medium", "high"}[i]})
	}
	w.Header().Set("Copilot-Session-Token", "plan-grant")
	_, _ = w.Write(doc.Bytes())
}

func fusionChatReply(w http.ResponseWriter, c copilotAutoCall, text, callID string) {
	doc := ojson.NewDocString(`{"id":"chat","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":2}}`)
	_ = doc.Set("model", c.body.Get("model").String())
	_ = doc.Set("choices.0.message.content", text)
	if callID != "" {
		_ = doc.SetRaw("choices.0.message.tool_calls", `[{"index":0,"type":"function","function":{"name":"lookup","arguments":"{}"}}]`)
		_ = doc.Set("choices.0.message.tool_calls.0.id", callID)
		_ = doc.Set("choices.0.finish_reason", "tool_calls")
	}
	if c.body.Get("stream").Bool() {
		_ = doc.Set("object", "chat.completion.chunk")
		_ = doc.SetRaw("choices.0.delta", doc.Get("choices.0.message").Raw)
		_ = doc.Delete("choices.0.message")
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", doc.Bytes())
		return
	}
	_, _ = w.Write(doc.Bytes())
}

const fusionQuestion = "Compute \"λ\".\nGive an example."
const fusionDraft = "Preliminary candidate"
const fusionRepair = "Published correction"
const fusionRationale = "Missing the explicit example."
const fusionRevise = `{"assessment":"revise","feedback":"Give the example","defect":{"target":"example","evidence":"Only a number was supplied"}}`

func fusionConversation(model string, stream bool) *ojson.Doc {
	doc := ojson.NewDocString(`{"messages":[{"role":"system","content":"CLIENT SYSTEM"},{"role":"developer","content":"CLIENT DEVELOPER"},{"role":"user","content":"Previous question"},{"role":"assistant","content":"Previous answer"},{"role":"user"}],"tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object"}}}],"reasoning_effort":"high"}`)
	_ = doc.Set("model", model)
	_ = doc.Set("stream", stream)
	_ = doc.Set("messages.4.content", fusionQuestion)
	return doc
}

func TestCopilotFusionWorkflow(t *testing.T) {
	for _, tc := range []struct {
		name, tier, pattern, verdict string
		calls                        int
		stream                       bool
	}{
		{"solo high", copilot.FusionHighModel, "solo", "", 1, false}, {"solo max", copilot.FusionMaxModel, "solo", "", 1, true},
		{"cascade accept boundary", copilot.FusionMaxModel, "cascade", `{"score":3,"rationale":"Enough"}`, 2, true},
		{"cascade fenced accept", copilot.FusionHighModel, "cascade", "```json\n{\"score\":4,\"rationale\":\"Enough\"}\n```", 2, false},
		{"cascade repair boundary", copilot.FusionHighModel, "cascade", `{"score":2,"rationale":"Missing the explicit example."}`, 3, false},
		{"cascade repair streamed", copilot.FusionMaxModel, "cascade", `{"score":2,"rationale":"Missing the explicit example."}`, 3, true},
		{"cascade invalid judge", copilot.FusionHighModel, "cascade", `{"score":2.5,"rationale":"invalid"}`, 3, false},
		{"critique approve", copilot.FusionHighModel, "critique", `{"assessment":"approve","feedback":"OK","defect":null}`, 2, false},
		{"critique prefixed revise", copilot.FusionHighModel, "critique", "Result: " + fusionRevise, 3, false},
		{"critique revise", copilot.FusionMaxModel, "critique", fusionRevise, 3, true},
		{"critique revise nonstream", copilot.FusionHighModel, "critique", fusionRevise, 3, false},
		{"critique invalid", copilot.FusionMaxModel, "critique", "invalid reviewer", 2, true},
		{"critique ungrounded", copilot.FusionHighModel, "critique", `{"assessment":"revise","feedback":"change","defect":{"target":"x","evidence":" "}}`, 2, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mode := copilot.ModelTier(tc.tier)
			var calls []copilotAutoCall
			h := newCopilotAutoHarness(t, func(w http.ResponseWriter, c copilotAutoCall) {
				calls = append(calls, c)
				if c.path == "/model/fusion" {
					if len(c.body.Map()) != 3 || c.body.Get("prompt").String() != fusionQuestion || c.body.Get("plan_version").Raw != `"2"` || c.body.Get("fusion_mode").String() != mode {
						t.Errorf("plan request %s", c.body.Raw)
					}
					fusionTestPlan(w, mode, tc.pattern, "solver", "reviewer", "editor")
					return
				}
				if c.path != copilot.Chat || c.header.Get("Copilot-Session-Token") != "plan-grant" {
					t.Errorf("inference path or grant mismatch at %s", c.path)
				}
				switch c.body.Get("model").String() {
				case "solver":
					fusionChatReply(w, c, fusionDraft, "")
				case "reviewer":
					fusionChatReply(w, c, tc.verdict, "")
				case "editor":
					fusionChatReply(w, c, fusionRepair, "")
				default:
					t.Errorf("unexpected phase model %s", c.body.Get("model"))
				}
			}, fusionTestCatalog)
			account := h.addAccount("a")
			// A physical model override must be the final write on every phase.
			h.cfg.Payload.Override = []config.PayloadRule{{Models: []config.PayloadModelRule{{Name: "reviewer"}}, Params: map[string]any{"temperature": 0.123}}}
			out := h.request("/v1/chat/completions", account, "caller", "session", "", fusionConversation(tc.tier, tc.stream).Bytes())
			if out.Code != 200 || len(calls) != 1+tc.calls {
				t.Fatalf("HTTP %d body=%s calls=%d", out.Code, out.Body, len(calls))
			}
			want := fusionDraft
			if tc.calls == 3 {
				want = fusionRepair
			}
			v := out.Body.String()
			if !strings.Contains(v, want) || (tc.calls == 3 && strings.Contains(v, fusionDraft)) || strings.Contains(v, "handoff") || strings.Contains(v, "assessment") || strings.Contains(v, "rationale") {
				t.Fatalf("unexpected public answer %s", v)
			}
			for i, c := range calls[1:] {
				if c.header.Get("X-Client-Session-Id") == "" || c.header.Get("X-Client-Session-Id") != calls[0].header.Get("X-Client-Session-Id") || (i == 1 && (c.header.Get("X-Interaction-Type") != "conversation-agent" || c.header.Get("X-Interaction-Id") != c.header.Get("X-Client-Session-Id"))) {
					t.Fatalf("phase %d lost its CLI session headers", i)
				}
				if c.body.Get("reasoning_effort").String() != []string{"low", "medium", "high"}[i] {
					t.Errorf("phase %d effort=%s", i, c.body.Get("reasoning_effort"))
				}
			}
			if tc.calls == 1 {
				return
			}
			checkFusionReviewMessages(t, calls[2], tc.pattern)
			if tc.calls == 3 {
				before, after := calls[1].body.Get("messages").Array(), calls[3].body.Get("messages").Array()
				if len(after) != len(before)+1 || !slices.EqualFunc(before, after[:len(before)], func(a, b ojson.Result) bool { return a.Raw == b.Raw }) || calls[1].body.Get("tools").Raw != calls[3].body.Get("tools").Raw {
					t.Fatalf("original conversation or tools lost: %s", calls[3].body.Raw)
				}
				if after[len(before)].Get("role").String() != "user" {
					t.Fatal("handoff role")
				}
				msg := after[len(before)].Get("content").String()
				_, handoff, ok := strings.Cut(msg, "</current_datetime>\n\n")
				if !ok {
					t.Fatalf("missing handoff timestamp %s", msg)
				}
				switch {
				case strings.Contains(tc.name, "invalid judge"):
					if !strings.Contains(handoff, "Outcome: review_unavailable") || !strings.Contains(handoff, "judge_invalid_output") {
						t.Error(handoff)
					}
				case tc.pattern == "cascade":
					fusionGolden(t, "repair", handoff)
				default:
					fusionGolden(t, "revision", handoff)
				}
			}
		})
	}
}

func checkFusionReviewMessages(t *testing.T, c copilotAutoCall, pattern string) {
	t.Helper()
	if len(c.body.Get("messages").Array()) != 2 || c.body.Get("messages.0.role").String() != "system" || c.body.Get("messages.1.role").String() != "user" || c.body.Get("tools.0").Exists() || c.body.Get("temperature").Float() != 0.123 {
		t.Fatalf("review conversation or tools %s", c.body.Raw)
	}
	role := "critic"
	if pattern == "cascade" {
		role = "judge"
	}
	fusionGolden(t, role+" system", c.body.Get("messages.0.content").String())
	fusionGolden(t, role+" user", c.body.Get("messages.1.content").String())
}

// Golden digests of complete 1.0.117 messages for this fixture, with the
// workspace marked unavailable. Changes anywhere in a phase prompt are visible.
func fusionGolden(t *testing.T, phase, message string) {
	t.Helper()
	expected := map[string]string{"judge system": "7d042c6cf99f38ec9f677784b86f8803fc4deb6150e24331517e079ad613fa49", "judge user": "44d9f2bb52616c2ae3e8fa5ef915c6fabc8638b05972b0c931ddea28de80acbe", "repair": "46da309f12aaa7e600021e7c6342be20bfb333587c7f9476d1e36f900c5f3b5c", "critic system": "0f4d46842b665a1dafcdc7f6dbe7a07d277d04f68cab724e22d941e541cdedfb", "critic user": "576ae54ebbb17467f38db708645c0f99c225776fa2bf1ed98c04957e32d574f3", "revision": "4bcbcd361f5d77d34f35a4e61a35db514b807ddd10437ef5cb09bef0b457d696"}
	if got := fmt.Sprintf("%x", sha256.Sum256([]byte(message))); got != expected[phase] {
		t.Errorf("%s digest=%s\n%s", phase, got, message)
	}
}

func TestCopilotFusionTiersAndRetries(t *testing.T) {
	var changed atomic.Bool
	var plans, inferred []string
	var failOnce atomic.Bool
	h := newCopilotAutoHarness(t, func(w http.ResponseWriter, c copilotAutoCall) {
		owner := c.header.Get("Authorization")
		if c.path == "/model/fusion" {
			plans = append(plans, owner)
			fusionTestPlan(w, c.body.Get("fusion_mode").String(), "solo", "solver")
			return
		}
		inferred = append(inferred, owner)
		if failOnce.CompareAndSwap(true, false) {
			w.WriteHeader(429)
			fmt.Fprint(w, `{"error":{"message":"rate limit","code":"rate_limit_exceeded"}}`)
			return
		}
		fusionChatReply(w, c, "ok", "")
	}, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/models" {
			fmt.Fprint(w, fusionModelsFixture)
			return
		}
		bearer := r.Header.Get("Authorization")
		high := strings.HasSuffix(bearer, "-b") || strings.HasSuffix(bearer, "-c") || changed.Load()
		maxTier := strings.HasSuffix(bearer, "-a") && !changed.Load()
		fmt.Fprintf(w, `{"auto":{"enabled":true,"default_tier":"efficiency","tiers":[{"id":"efficiency","enabled":true},{"id":"balance"},{"id":"hydrafusion","status":{"enabled":%t}},{"id":"hydrafusion-max","enabled":%t}]}}`, high, maxTier)
	})
	a, b, c := h.addAccount("a"), h.addAccount("b"), h.addAccount("c")
	list := func() []string {
		res := httptest.NewRecorder()
		h.handler.ServeHTTP(res, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
		var ids []string
		for _, m := range ojson.GetBytesNoCopy(res.Body.Bytes(), "data").Array() {
			ids = append(ids, m.Get("id").String())
		}
		return ids
	}
	ids := list()
	if !slices.Contains(ids, copilot.FusionHighModel) || !slices.Contains(ids, copilot.FusionMaxModel) || slices.Contains(ids, copilot.FusionStandardModel) || slices.Contains(ids, "copilot/auto") {
		t.Fatalf("published tiers %v", ids)
	}
	reg := GlobalModelRegistry()
	if reg.ClientSupportsModel(a, copilot.FusionHighModel) || reg.ClientSupportsModel(b, copilot.FusionMaxModel) || !reg.ClientSupportsModel(c, copilot.FusionHighModel) {
		t.Fatal("incorrect credential entitlements")
	}
	for _, model := range []string{"copilot/unknown", "copilot/auto", "copilot/auto(high)"} {
		out := h.request("/v1/chat/completions", a, "caller", "session", "", fusionConversation(model, false).Bytes())
		if out.Code < 400 || !strings.Contains(out.Body.String(), "unknown") || len(plans)+len(inferred) != 0 {
			t.Fatalf("unknown %s: HTTP %d %s", model, out.Code, out.Body)
		}
	}
	h.manager.SetSelector(&coreauth.RoundRobinSelector{})
	failOnce.Store(true)
	out := h.request("/v1/chat/completions", "", "caller", "session", "", fusionConversation(copilot.FusionHighModel, false).Bytes())
	if out.Code != 200 || len(inferred) != 2 || inferred[0] == inferred[1] || slices.Contains(inferred, "Bearer cpa-test-a") || !slices.Equal(inferred, plans) {
		t.Fatalf("retry %d %v %v %s", out.Code, inferred, plans, out.Body)
	}
	changed.Store(true)
	h.discovery.states[a].refresh = true
	h.discovery.reconcileID(t.Context(), a, time.Now().Add(copilotCatalogRetryDelay))
	var job *copilotCatalogJob
	select {
	case job = <-h.discovery.jobs:
	default:
		t.Fatal("catalog refresh was not scheduled")
	}
	if err := h.discovery.fetch(job); err != nil {
		t.Fatal(err)
	}
	h.discovery.finish(job, time.Now())
	job.cancel()
	h.discovery.reconcileID(t.Context(), a, time.Now())
	if reg.ClientSupportsModel(a, copilot.FusionMaxModel) || !reg.ClientSupportsModel(a, copilot.FusionHighModel) || slices.Contains(list(), copilot.FusionMaxModel) {
		t.Fatalf("unchanged /models masked entitlement refresh: %v", list())
	}
}

func TestCopilotFusionToolPhases(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprint("stream=", stream), func(t *testing.T) {
			var calls []copilotAutoCall
			h := newCopilotAutoHarness(t, func(w http.ResponseWriter, c copilotAutoCall) {
				calls = append(calls, c)
				switch len(calls) {
				case 1:
					fusionTestPlan(w, copilot.HydraFusion, "cascade", "solver", "reviewer", "editor")
				case 2:
					fusionChatReply(w, c, "hidden pre-tool draft", "draft-call")
				case 3:
					fusionChatReply(w, c, fusionDraft, "")
				case 4:
					fusionChatReply(w, c, `{"score":1,"rationale":"Check the other value"}`, "")
				case 5:
					fusionChatReply(w, c, "", "edit-call")
				case 6:
					fusionChatReply(w, c, fusionRepair, "")
				default:
					t.Errorf("extra upstream request %s", c.path)
				}
			}, fusionTestCatalog)
			h.addAccount("one")
			h.addAccount("two")
			h.manager.SetSelector(&coreauth.RoundRobinSelector{})
			doc := fusionConversation(copilot.FusionHighModel, stream)
			run := func() *httptest.ResponseRecorder {
				return h.request("/v1/chat/completions", "", "owner", "tools", "", doc.Bytes())
			}
			first := run()
			if first.Code != 200 || !strings.Contains(first.Body.String(), "draft-call") || strings.Contains(first.Body.String(), "hidden pre-tool draft") || len(calls) != 2 {
				t.Fatalf("draft tool %d %s (%d calls)", first.Code, first.Body, len(calls))
			}
			addResult := func(id, value string) {
				_ = doc.Set("messages.-1", map[string]any{"role": "assistant", "tool_calls": []any{map[string]any{"id": id, "type": "function", "function": map[string]string{"name": "lookup", "arguments": "{}"}}}})
				_ = doc.Set("messages.-1", map[string]string{"role": "tool", "tool_call_id": id, "content": value})
			}
			addResult("draft-call", "Client observed value A")
			second := run()
			if second.Code != 200 || !strings.Contains(second.Body.String(), "edit-call") || strings.Contains(second.Body.String(), "draft-call") || len(calls) != 5 {
				t.Fatalf("repair tool %d %s (%d calls)", second.Code, second.Body, len(calls))
			}
			addResult("edit-call", "Client observed value B")
			last := run()
			if last.Code != 200 || !strings.Contains(last.Body.String(), fusionRepair) || len(calls) != 6 {
				t.Fatalf("final continuation %d %s (%d calls)", last.Code, last.Body, len(calls))
			}
			for i, c := range calls[1:] {
				if c.path != copilot.Chat || c.header.Get("Authorization") != calls[0].header.Get("Authorization") || c.header.Get("Copilot-Session-Token") != "plan-grant" || c.body.Get("model").String() != []string{"solver", "solver", "reviewer", "editor", "editor"}[i] {
					t.Fatalf("continuation changed account, phase, or token at %d", i)
				}
			}
			if !strings.Contains(calls[3].body.Get("messages.1.content").String(), "Client observed value A") {
				t.Fatal("missing client evidence")
			}
			if msgs := calls[5].body.Get("messages").Array(); len(msgs) != 8 || msgs[5].Get("content").String() != calls[4].body.Get("messages.5.content").String() || msgs[6].Get("tool_calls.0.id").String() != "edit-call" || msgs[7].Get("content").String() != "Client observed value B" {
				t.Fatalf("resumed wrong history: %s", calls[5].body.Get("messages"))
			}
		})
	}
}

func TestCopilotFusionPerTurnAndFallback(t *testing.T) {
	var picks []string
	var order []string
	h := newCopilotAutoHarness(t, func(w http.ResponseWriter, c copilotAutoCall) {
		order = append(order, c.path)
		if c.path == "/model/fusion" {
			if c.body.Get("prompt").String() != fusionQuestion {
				t.Errorf("incorrect per-turn prompt %s", c.body.Raw)
			}
			// "single" is a CLI event, and the response must use "solo".
			fmt.Fprint(w, `{"plan_version":"2","fusion_mode":"hydrafusion","fusion_pattern":"single","steps":[],"session":{"token":"invalid","expires_at":4294967296}}`)
			return
		}
		if c.header.Get("Copilot-Session-Token") != "" {
			t.Error("fallback used invalid plan token")
		}
		picks = append(picks, c.body.Get("model").String())
		fusionChatReply(w, c, "fallback", "")
	}, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/models" {
			fusionTestCatalog(w, r)
			return
		}
		fmt.Fprint(w, `{"data":[{"id":"gpt-6.1-sol","policy":{"state":"disabled"},"supported_endpoints":["/chat/completions"]},{"id":"gpt-6-luna","supported_endpoints":["/chat/completions"]},{"id":"gpt-6-sol","supported_endpoints":["/chat/completions"]}]}`)
	})
	a := h.addAccount("a")
	for i, tier := range []string{copilot.FusionHighModel, copilot.FusionMaxModel, copilot.FusionHighModel} {
		doc := fusionConversation(tier, false)
		// A suffix on Standard or High cannot promote to another Fusion tier.
		_ = doc.Set("model", tier+"(high)")
		res := h.request("/v1/chat/completions", a, "caller", "session", fmt.Sprint(i), doc.Bytes())
		if res.Code != 200 {
			t.Fatalf("HTTP %d %s", res.Code, res.Body)
		}
	}
	if !slices.Equal(picks, []string{"gpt-6-luna", "gpt-6-sol", "gpt-6-luna"}) || !slices.Equal(order, []string{"/model/fusion", copilot.Chat, "/model/fusion", copilot.Chat, "/model/fusion", copilot.Chat}) {
		t.Fatalf("fallback %v %v", picks, order)
	}
}

func TestCopilotFusionCancelDuringReview(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprint("stream=", stream), func(t *testing.T) {
			entered, canceled := make(chan struct{}), make(chan struct{})
			var count atomic.Int32
			h := newCopilotAutoHarness(t, func(w http.ResponseWriter, c copilotAutoCall) {
				switch count.Add(1) {
				case 1:
					fusionTestPlan(w, copilot.HydraFusion, "critique", "solver", "reviewer", "editor")
				case 2:
					fusionChatReply(w, c, fusionDraft, "")
				case 3:
					close(entered)
					<-c.ctx.Done()
					close(canceled)
				default:
					t.Error("inference after cancellation")
				}
			}, fusionTestCatalog)
			account := h.addAccount("a")
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/chat/completions", strings.NewReader(fusionConversation(copilot.FusionHighModel, stream).String()))
			req.Header.Set("X-Test-Account", account)
			req.Header.Set("Content-Type", "application/json")
			done := make(chan struct{})
			go func() { defer close(done); h.handler.ServeHTTP(httptest.NewRecorder(), req) }()
			select {
			case <-entered:
			case <-done:
				t.Fatal("review never started")
			}
			cancel()
			<-canceled
			<-done
			if count.Load() != 3 {
				t.Errorf("%d requests after cancel", count.Load())
			}
		})
	}
}

func TestCopilotFusionResponsesHistoryAcrossEndpoints(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprint("stream=", stream), func(t *testing.T) {
			var calls []copilotAutoCall
			h := newCopilotAutoHarness(t, func(w http.ResponseWriter, c copilotAutoCall) {
				calls = append(calls, c)
				switch len(calls) {
				case 1:
					fusionTestPlan(w, copilot.HydraFusionMax, "critique", "solver", "reviewer", "editor")
				case 2:
					fusionChatReply(w, c, fusionDraft, "")
				case 3:
					reply := ojson.NewDocString(`{"id":"msg_critic","type":"message","role":"assistant","content":[{"type":"text"}],"stop_reason":"end_turn"}`)
					_ = reply.Set("content.0.text", fusionRevise)
					_, _ = w.Write(reply.Bytes())
				case 4:
					writeCopilotAutoInference(w, c)
				case 5:
					fusionTestPlan(w, copilot.HydraFusionMax, "solo", "solver")
				case 6:
					fusionChatReply(w, c, "selected followup", "")
				default:
					t.Errorf("unexpected request %s", c.path)
				}
			}, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/models" {
					doc := ojson.NewDocString(fusionModelsFixture)
					_ = doc.Set("data.1.supported_endpoints.0", copilot.Messages)
					_ = doc.Set("data.1.capabilities.supports.adaptive_thinking", true)
					_ = doc.Set("data.2.supported_endpoints.0", copilot.Responses)
					_, _ = w.Write(doc.Bytes())
					return
				}
				fusionTestCatalog(w, r)
			})
			owner := h.addAccount("mixed")
			h.addAccount("other")
			h.manager.SetSelector(&coreauth.RoundRobinSelector{})
			req := ojson.NewDocString(`{"model":"copilot/fusion-max","instructions":"Private client system","input":[{"role":"user","content":"Original task"},{"role":"developer","content":"Trailing developer instructions"}],"tools":[{"type":"function","name":"lookup","parameters":{"type":"object"}}]}`)
			_ = req.Set("stream", stream)
			out := h.request("/v1/responses", owner, "client", "mixed-session", "", req.Bytes())
			if out.Code != 200 || len(calls) != 4 || !strings.Contains(out.Body.String(), "resp_auto") || strings.Contains(out.Body.String(), fusionDraft) {
				t.Fatalf("revision HTTP %d, %d calls, %s", out.Code, len(calls), out.Body)
			}
			draft, critic, revision := calls[1], calls[2], calls[3]
			if draft.path != copilot.Chat || critic.path != copilot.Messages || revision.path != copilot.Responses ||
				draft.body.Get("reasoning_effort").String() != "low" || critic.body.Get("output_config.effort").String() != "medium" || revision.body.Get("reasoning.effort").String() != "high" {
				t.Fatalf("phase routing: %s %s %s, critic %s", draft.path, critic.path, revision.path, critic.body.Raw)
			}
			if critic.body.Get("tools.0").Exists() || strings.Contains(critic.body.Raw, "Trailing developer") || strings.Contains(critic.body.Raw, "Private client system") || !strings.Contains(critic.body.Get("system").Raw, "HydraFusion critic") {
				t.Fatal("private client context leaked into the independent critic")
			}
			if !strings.Contains(revision.body.Raw, "Private client system") || !strings.Contains(revision.body.Get("input.1").Raw, "Trailing developer") || !strings.Contains(revision.body.Get("input.2").Raw, "revision handoff") || revision.body.Get("tools.0.name").String() != "lookup" {
				t.Fatalf("incomplete original context: %s", revision.body.Raw)
			}
			next := h.request("/v1/responses", "", "client", "mixed-session", "", []byte(`{"model":"copilot/fusion-max","previous_response_id":"resp_auto","input":"Follow up"}`))
			if next.Code != 200 || len(calls) != 6 || calls[4].body.Get("prompt").String() != "Follow up" || !strings.Contains(next.Body.String(), "selected followup") {
				t.Fatalf("follow-up HTTP %d, %d calls, %s", next.Code, len(calls), next.Body)
			}
			past := calls[5].body.Get("messages").Raw
			if !strings.Contains(past, "Original task") || !strings.Contains(past, "Trailing developer") || !strings.Contains(past, "ok") || strings.Contains(past, fusionDraft) || strings.Contains(past, "handoff") || strings.Contains(past, "critic decision") || calls[0].header.Get("Authorization") != calls[4].header.Get("Authorization") {
				t.Fatalf("public history crossed phase or account: %s", past)
			}
		})
	}
}

func TestCopilotFusionPayloadBarrierAndClientEvidence(t *testing.T) {
	var calls []copilotAutoCall
	h := newCopilotAutoHarness(t, func(w http.ResponseWriter, c copilotAutoCall) {
		calls = append(calls, c)
		switch len(calls) {
		case 1:
			fusionTestPlan(w, copilot.HydraFusion, "cascade", "solver", "reviewer", "editor")
		case 2:
			fusionChatReply(w, c, fusionDraft, "")
		case 3:
			fusionChatReply(w, c, `prefix {"score":1,"rationale":"Missing example"}`, "")
		case 4:
			fusionChatReply(w, c, fusionRepair, "")
		}
	}, fusionTestCatalog)
	account := h.addAccount("evidence")
	h.cfg.Payload.Override = []config.PayloadRule{
		{Models: []config.PayloadModelRule{{Name: copilot.FusionHighModel, Protocol: copilot.Provider}}, Params: map[string]any{"prompt": "plan override"}},
		{Models: []config.PayloadModelRule{{Name: "editor"}}, Params: map[string]any{"messages.2.content": "configured handoff"}},
	}
	req := ojson.NewDocString(`{"model":"copilot/fusion-high","system":"Client system","messages":[{"role":"user","content":[{"type":"document","title":"local.txt","source":{"type":"text","media_type":"text/plain","data":"client file evidence"}},{"type":"document","source":{"type":"url","url":"https://invalid.example/private-path"}},{"type":"text","text":"Original task"}]}]}`)
	out := h.request("/v1/messages", account, "client", "docs", "", req.Bytes())
	if out.Code != 200 || len(calls) != 4 || !strings.Contains(out.Body.String(), fusionRepair) {
		t.Fatalf("Claude client HTTP %d %s, %d calls", out.Code, out.Body, len(calls))
	}
	if calls[0].body.Get("prompt").String() != "plan override" || calls[3].body.Get("messages.2.content").String() != "configured handoff" || len(calls[3].body.Get("messages").Array()) != len(calls[1].body.Get("messages").Array())+1 || strings.Contains(calls[3].body.Raw, "strong-repair handoff") {
		t.Fatalf("routing or final payload configuration lost: %s %s", calls[0].body.Raw, calls[3].body.Get("messages"))
	}
	review := calls[2].body.Get("messages.1.content").String()
	if !strings.Contains(review, "client file evidence") || !strings.Contains(review, "local.txt") || !strings.Contains(review, "working_directory_unavailable") || strings.Contains(review, "private-path") || strings.Contains(review, "/workspace/CLIProxyAPI") {
		t.Fatalf("incorrect evidence packet: %s", review)
	}
}

func TestCopilotFusionPhaseFailures(t *testing.T) {
	for _, tc := range []struct {
		name, pattern, failingModel string
		status, count               int
		want                        string
	}{
		{"judge unavailable", "cascade", "reviewer", 200, 3, fusionRepair},
		{"critic unavailable", "critique", "reviewer", 200, 2, fusionDraft},
		{"revision failed", "critique", "editor", 200, 3, fusionDraft},
		{"repair failed", "cascade", "editor", 502, 3, "Fusion repair failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls []copilotAutoCall
			h := newCopilotAutoHarness(t, func(w http.ResponseWriter, c copilotAutoCall) {
				calls = append(calls, c)
				if c.path == "/model/fusion" {
					fusionTestPlan(w, copilot.HydraFusion, tc.pattern, "solver", "reviewer", "editor")
					return
				}
				model := c.body.Get("model").String()
				if model == tc.failingModel {
					w.WriteHeader(http.StatusBadGateway)
					fmt.Fprint(w, `{"error":{"message":"internal phase detail"}}`)
					return
				}
				switch model {
				case "solver":
					fusionChatReply(w, c, fusionDraft, "")
				case "reviewer":
					verdict := fusionRevise
					if tc.pattern == "cascade" {
						verdict = `{"score":1,"rationale":"Missing a requirement"}`
					}
					fusionChatReply(w, c, verdict, "")
				case "editor":
					fusionChatReply(w, c, fusionRepair, "")
				}
			}, fusionTestCatalog)
			h.addAccount("first")
			h.addAccount("second")
			h.manager.SetSelector(&coreauth.RoundRobinSelector{})
			out := h.request("/v1/chat/completions", "", "client", "failed-phase", "", fusionConversation(copilot.FusionHighModel, false).Bytes())
			if out.Code != tc.status || len(calls) != tc.count+1 || !strings.Contains(out.Body.String(), tc.want) || strings.Contains(out.Body.String(), "internal phase detail") {
				t.Fatalf("HTTP %d (%d calls): %s", out.Code, len(calls), out.Body)
			}
			if tc.name == "judge unavailable" && !strings.Contains(calls[3].body.Get("messages").Raw, "judge_call_failed") {
				t.Fatal("missing judge failure context")
			}
		})
	}
}

func TestCopilotFusionDeniedAndInvalidPlan(t *testing.T) {
	var denied atomic.Bool
	var inferences atomic.Int32
	h := newCopilotAutoHarness(t, func(w http.ResponseWriter, c copilotAutoCall) {
		if c.path == "/model/fusion" {
			if denied.Load() {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			fmt.Fprint(w, `{"fusion_pattern":"not-a-plan"}`)
			return
		}
		inferences.Add(1)
	}, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/models" {
			fmt.Fprint(w, `{"data":[{"id":"disabled","supported_endpoints":["/chat/completions"],"policy":{"state":"disabled"}}]}`)
			return
		}
		fusionTestCatalog(w, r)
	})
	owner := h.addAccount("account")
	doc := fusionConversation(copilot.FusionHighModel, false)
	invalid := h.request("/v1/chat/completions", owner, "client", "invalid", "", doc.Bytes())
	if invalid.Code != 502 || !strings.Contains(invalid.Body.String(), "invalid plan") || inferences.Load() != 0 {
		t.Fatalf("invalid plan HTTP %d %s", invalid.Code, invalid.Body)
	}
	denied.Store(true)
	forbidden := h.request("/v1/chat/completions", owner, "client", "denied", "", doc.Bytes())
	if forbidden.Code != 403 || strings.Contains(forbidden.Body.String(), "invalid plan") || inferences.Load() != 0 {
		t.Fatalf("denied plan HTTP %d %s", forbidden.Code, forbidden.Body)
	}
}

func TestCopilotFusionDoesNotReissueAnsweredTools(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprint("stream=", stream), func(t *testing.T) {
			var plans, inferences atomic.Int32
			h := newCopilotAutoHarness(t, func(w http.ResponseWriter, c copilotAutoCall) {
				if c.path == "/model/fusion" {
					plans.Add(1)
					fusionTestPlan(w, c.body.Get("fusion_mode").String(), "solo", "solver")
					return
				}
				inferences.Add(1)
				fusionChatReply(w, c, "", "same-action")
			}, fusionTestCatalog)
			owner := h.addAccount("repeated")
			doc := fusionConversation(copilot.FusionHighModel, stream)
			run := func(caller string) *httptest.ResponseRecorder {
				return h.request("/v1/chat/completions", owner, caller, "shared", "", doc.Bytes())
			}
			if out := run("caller"); out.Code != 200 || !strings.Contains(out.Body.String(), "same-action") {
				t.Fatalf("first call HTTP %d %s", out.Code, out.Body)
			}
			_ = doc.SetRaw("messages.-1", `{"role":"assistant","tool_calls":[{"id":"same-action","type":"function","function":{"name":"lookup","arguments":"{}"}}]}`)
			_ = doc.SetRaw("messages.-1", `{"role":"tool","tool_call_id":"same-action","content":"already executed"}`)
			_ = doc.Set("model", copilot.FusionMaxModel)
			if out := run("caller"); out.Code != 400 {
				t.Fatalf("wrong tier HTTP %d %s", out.Code, out.Body)
			}
			_ = doc.Set("model", copilot.FusionHighModel)
			if out := run("other"); out.Code != 400 {
				t.Fatalf("wrong caller HTTP %d %s", out.Code, out.Body)
			}
			out := run("caller")
			if out.Code != 502 || !strings.Contains(out.Body.String(), "repeated an answered tool") || strings.Contains(out.Body.String(), "same-action") || plans.Load() != 1 || inferences.Load() != 2 {
				t.Fatalf("duplicate HTTP %d %s, plans=%d inference=%d", out.Code, out.Body, plans.Load(), inferences.Load())
			}
		})
	}
}
