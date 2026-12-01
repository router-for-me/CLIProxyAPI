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
	fmt.Fprint(w, `{"auto":{"default_tier":"balance","tiers":[{"id":"balance","status":{"enabled":true}},{"id":"hydrafusion","status":{"enabled":true}},{"id":"hydrafusion-max","status":{"enabled":true}}]}}`)
}

func fusionTestEndpoints(draft, reviewer, final string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/models" {
			fusionTestCatalog(w, r)
			return
		}
		models := ojson.NewDocString(fusionModelsFixture)
		for i, endpoint := range []string{draft, reviewer, final} {
			_ = models.Set(fmt.Sprintf("data.%d.supported_endpoints.0", i), endpoint)
			if endpoint == copilot.Messages {
				_ = models.Set(fmt.Sprintf("data.%d.capabilities.supports.adaptive_thinking", i), true)
			}
		}
		_, _ = w.Write(models.Bytes())
	}
}

var fusionPlanSteps = map[string][]struct{ role, effort string }{
	"solo":     {{"generation", "high"}},
	"cascade":  {{"draft", "medium"}, {"escalation", "high"}, {"repair", "medium"}},
	"critique": {{"draft", "medium"}, {"critic", "high"}, {"revision", "high"}},
}

func fusionTestPlan(w http.ResponseWriter, mode, pattern string, models ...string) {
	token := w.Header().Get("Copilot-Session-Token")
	if token == "" {
		token = "plan-grant"
	}
	doc := ojson.NewDocString(`{"plan_version":"2"}`)
	_ = doc.Set("session.token", token)
	_ = doc.Set("session.expires_at", time.Now().Add(time.Hour).Unix())
	_ = doc.Set("fusion_pattern", pattern)
	_ = doc.Set("fusion_mode", mode)
	for i, step := range fusionPlanSteps[pattern] {
		_ = doc.Set("steps.-1", map[string]string{"role": step.role, "model_id": models[i], "reasoning_effort": step.effort})
	}
	w.Header().Set("Copilot-Session-Token", token)
	_, _ = w.Write(doc.Bytes())
}

func fusionChatReply(w http.ResponseWriter, c copilotAutoCall, text, callID string, arguments ...string) {
	doc := ojson.NewDocString(`{"id":"chat","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":2}}`)
	_ = doc.Set("model", c.body.Get("model").String())
	_ = doc.Set("choices.0.message.content", text)
	if callID != "" {
		_ = doc.SetRaw("choices.0.message.tool_calls", `[{"index":0,"type":"function","function":{"name":"lookup","arguments":"{}"}}]`)
		_ = doc.Set("choices.0.message.tool_calls.0.id", callID)
		if len(arguments) > 0 {
			_ = doc.Set("choices.0.message.tool_calls.0.function.arguments", arguments[0])
		}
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

func fusionResponsesText(w http.ResponseWriter, suffix, model, text string) {
	doc := ojson.NewDocString(`{"object":"response","status":"completed","output":[{"type":"reasoning","summary":[]},{"type":"message","role":"assistant","phase":"final_answer","status":"completed","content":[{"type":"output_text","annotations":[]}]}]}`)
	_ = doc.Set("id", "resp_"+suffix)
	_ = doc.Set("model", model)
	_ = doc.Set("output.0.id", "rs_"+suffix)
	_ = doc.Set("output.1.id", "msg_"+suffix)
	_ = doc.Set("output.1.content.0.text", text)
	_, _ = w.Write(doc.Bytes())
}

const fusionQuestion = "Compute \"λ\".\nGive an example."
const fusionDraft = "Preliminary candidate"
const fusionRepair = "Published correction"
const fusionRationale = "Missing the explicit example."
const fusionRevise = `{"assessment":"revise","feedback":"Give the example","defect":{"target":"example","evidence":"Only a number was supplied"}}`

func fusionConversation(model string, stream bool) *ojson.Doc {
	doc := ojson.NewDocString(`{"messages":[{"role":"system","content":"CLIENT SYSTEM"},{"role":"developer","content":"CLIENT DEVELOPER"},{"role":"user","content":"Previous question"},{"role":"assistant","content":"Previous answer"},{"role":"user"}],"tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object"}}}]}`)
	_ = doc.Set("model", model)
	_ = doc.Set("stream", stream)
	_ = doc.Set("messages.4.content", fusionQuestion)
	return doc
}

func fusionChatAnswer(t *testing.T, out *httptest.ResponseRecorder, stream bool) string {
	t.Helper()
	if !stream {
		return ojson.GetBytesNoCopy(out.Body.Bytes(), "choices.0.message.content").String()
	}
	if !strings.HasPrefix(out.Header().Get("Content-Type"), "text/event-stream") {
		t.Fatal("expected a Chat SSE response")
	}
	var answer strings.Builder
	var done bool
	for line := range strings.SplitSeq(out.Body.String(), "\n") {
		data, ok := strings.CutPrefix(line, "data:")
		if !ok {
			continue
		}
		if done {
			t.Fatal("received SSE data after [DONE]")
		}
		if data = strings.TrimSpace(data); data == "[DONE]" {
			done = true
			continue
		}
		if !ojson.Valid(data) {
			t.Fatalf("invalid Chat chunk %q", data)
		}
		answer.WriteString(ojson.Get(data, "choices.0.delta.content").String())
	}
	if !done {
		t.Fatal("missing Chat [DONE] event")
	}
	return answer.String()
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
			request := fusionConversation(tc.tier, tc.stream)
			// A conflicting client effort must not override the individual plan steps.
			_ = request.Set("reasoning_effort", "low")
			_ = request.Set("temperature", 0.7)
			_ = request.Set("top_p", 0.9)
			_ = request.Set("top_k", 40)
			out := h.request("/v1/chat/completions", account, "caller", "session", "", request.Bytes())
			if out.Code != 200 || len(calls) != 1+tc.calls {
				t.Fatalf("HTTP %d body=%s calls=%d", out.Code, out.Body, len(calls))
			}
			want := fusionDraft
			if tc.calls == 3 {
				want = fusionRepair
			}
			v := out.Body.String()
			if fusionChatAnswer(t, out, tc.stream) != want || (tc.calls == 3 && strings.Contains(v, fusionDraft)) || strings.Contains(v, "handoff") || strings.Contains(v, "assessment") || strings.Contains(v, "rationale") {
				t.Fatalf("unexpected public answer %s", v)
			}
			for i, c := range calls[1:] {
				if c.header.Get("X-Client-Session-Id") == "" || c.header.Get("X-Client-Session-Id") != calls[0].header.Get("X-Client-Session-Id") || (i == 1 && (c.header.Get("X-Interaction-Type") != "conversation-agent" || c.header.Get("X-Interaction-Id") != c.header.Get("X-Client-Session-Id"))) {
					t.Fatalf("phase %d lost its CLI session headers", i)
				}
				if c.body.Get("reasoning_effort").String() != fusionPlanSteps[tc.pattern][i].effort {
					t.Errorf("phase %d effort=%s", i, c.body.Get("reasoning_effort"))
				}
				if topP, topK := c.body.Get("top_p"), c.body.Get("top_k"); topP.Exists() || topK.Exists() {
					t.Errorf("phase %d received client sampling parameters: top_p=%s top_k=%s", i, topP.Raw, topK.Raw)
				}
				if c.body.Get("model").String() != "reviewer" && c.body.Get("temperature").Exists() {
					t.Errorf("phase %d received client temperature: %s", i, c.body.Get("temperature"))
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

func TestCopilotFusionResponsesStream(t *testing.T) {
	events := []string{
		`{"type":"response.created","response":{"id":"resp_fixture_solo","object":"response","model":"solver","status":"in_progress","output":[]}}`,
		`{"type":"response.output_item.added","output_index":0,"item":{"type":"message","id":"msg_fixture_solo","role":"assistant","status":"in_progress","phase":"final_answer","content":[]}}`,
		`{"type":"response.content_part.added","output_index":0,"item_id":"msg_fixture_solo","content_index":0,"part":{"type":"output_text","text":"","annotations":[]}}`,
		`{"type":"response.output_text.delta","output_index":0,"item_id":"msg_fixture_solo","content_index":0,"delta":"Sample "}`,
		`{"type":"response.output_text.delta","output_index":0,"item_id":"msg_fixture_solo","content_index":0,"delta":"answer."}`,
		`{"type":"response.output_text.done","output_index":0,"item_id":"msg_fixture_solo","content_index":0,"text":"Sample answer."}`,
		`{"type":"response.content_part.done","output_index":0,"item_id":"msg_fixture_solo","content_index":0,"part":{"type":"output_text","text":"Sample answer.","annotations":[]}}`,
		`{"type":"response.output_item.done","output_index":0,"item":{"type":"message","id":"msg_fixture_solo","role":"assistant","status":"completed","phase":"final_answer","content":[{"type":"output_text","text":"Sample answer.","annotations":[]}]}}`,
		`{"type":"response.completed","response":{"id":"resp_fixture_solo","object":"response","model":"solver","status":"completed","output":[{"type":"message","id":"msg_fixture_solo","role":"assistant","status":"completed","phase":"final_answer","content":[{"type":"output_text","text":"Sample answer.","annotations":[]}]}],"usage":{"input_tokens":8,"output_tokens":3,"total_tokens":11}}}`,
	}
	const text = "Sample answer."
	for _, tc := range []struct {
		model, pattern string
		want           []string
	}{
		{copilot.FusionMaxModel, "solo", []string{"plan", "solver"}},
		{copilot.FusionHighModel, "cascade", []string{"plan", "solver", "reviewer"}},
	} {
		t.Run(tc.pattern, func(t *testing.T) {
			var calls []string
			h := newCopilotAutoHarness(t, func(w http.ResponseWriter, c copilotAutoCall) {
				if c.path == "/model/fusion" {
					calls = append(calls, "plan")
					if c.body.Get("fusion_mode").String() != copilot.ModelTier(tc.model) {
						t.Errorf("unexpected plan request %s", c.body.Raw)
					}
					fusionTestPlan(w, copilot.ModelTier(tc.model), tc.pattern, "solver", "reviewer", "editor")
					return
				}
				model := c.body.Get("model").String()
				calls = append(calls, model)
				if c.path != copilot.Responses {
					t.Errorf("unexpected inference endpoint %s", c.path)
				}
				switch model {
				case "solver":
					if c.body.Get("top_p").Exists() {
						w.WriteHeader(http.StatusBadRequest)
						fmt.Fprint(w, `{"error":{"message":"Unsupported parameter: 'top_p' is not supported with this model.","code":"invalid_request_body"}}`)
						return
					}
					if !c.body.Get("stream").Bool() || c.body.Get("reasoning.effort").String() != fusionPlanSteps[tc.pattern][0].effort {
						t.Errorf("unexpected generation request %s", c.body.Raw)
					}
					w.Header().Set("Content-Type", "text/event-stream")
					for _, event := range events {
						fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ojson.Get(event, "type").String(), event)
					}
				case "reviewer":
					// Deltas, the completed item, and the terminal response describe the same text.
					if c.body.Get("stream").Bool() || strings.Count(c.body.Get("input.1.content.0.text").String(), text) != 1 {
						t.Error("judge did not receive exactly one copy of the draft")
					}
					fusionResponsesText(w, "review", model, `{"score":3,"rationale":"Sufficient"}`)
				default:
					t.Errorf("unexpected model %s", model)
				}
			}, fusionTestEndpoints(copilot.Responses, copilot.Responses, copilot.Messages))
			auth := h.addAccount("stream")
			doc := ojson.NewDocString(`{
				"temperature":1,"top_p":1,
				"messages":[
					{"role":"user","content":"hi"},
					{"role":"assistant","content":"Hello! How can I help you today?"},
					{"role":"user","content":"hi"},
					{"role":"user","content":"hi"}
				],
				"stream":true,"stream_options":{"include_usage":true}
			}`)
			_ = doc.Set("model", tc.model)
			out := h.request("/v1/chat/completions", auth, "caller", "stream", "", doc.Bytes())
			if out.Code != http.StatusOK || !slices.Equal(calls, tc.want) || fusionChatAnswer(t, out, true) != text {
				t.Fatalf("HTTP %d, upstream calls %v, public response %s", out.Code, calls, out.Body)
			}
			if !strings.Contains(out.Body.String(), `"total_tokens":11`) {
				t.Fatalf("missing streaming usage: %s", out.Body)
			}
		})
	}
}

func TestCopilotFusionResponsesReviewerSampling(t *testing.T) {
	const incomplete = `{
  "id": "resp_fixture_judge",
  "object": "response",
  "model": "reviewer",
  "status": "incomplete",
  "incomplete_details": {"reason": "max_output_tokens"},
  "output": [
    {"type": "reasoning", "id": "rs_fixture_a", "summary": []},
    {"type": "reasoning", "id": "rs_fixture_b", "summary": [{"type": "summary_text", "text": "Fixture review in progress."}]}
  ],
  "usage": {"input_tokens": 15, "output_tokens": 4096, "output_tokens_details": {"reasoning_tokens": 4096}, "total_tokens": 4111}
}`
	for _, tc := range []struct {
		name, pattern, draftEndpoint, verdict string
		stream, override                      bool
	}{
		{"judge", "cascade", copilot.Responses, `{"score":5,"rationale":"Complete"}`, false, false},
		{"critic approves streamed draft", "critique", copilot.Messages, `{"assessment":"approve","feedback":"Complete","defect":null}`, true, false},
		{"explicit payload rule", "cascade", copilot.Responses, `{"score":3,"rationale":"Sufficient"}`, false, true},
		{"judge exhausts output budget", "cascade", copilot.Responses, "", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const question = "Check the sample total."
			var order []string
			h := newCopilotAutoHarness(t, func(w http.ResponseWriter, c copilotAutoCall) {
				order = append(order, c.path)
				if c.path == "/model/fusion" {
					fusionTestPlan(w, copilot.HydraFusion, tc.pattern, "solver", "reviewer", "editor")
					return
				}
				switch c.body.Get("model").String() {
				case "solver":
					if c.body.Get("stream").Bool() != tc.stream {
						t.Errorf("draft stream = %s", c.body.Get("stream"))
					}
					writeCopilotAutoInference(w, c)
				case "reviewer":
					temp, topP := c.body.Get("temperature"), c.body.Get("top_p")
					if topP.Exists() || temp.Exists() != tc.override || (tc.override && temp.Float() != 0.25) {
						t.Errorf("unexpected sampling parameters: temperature=%s top_p=%s", temp.Raw, topP.Raw)
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					reviewText := c.body.Get("input.1.content.0.text").String()
					if c.body.Get("stream").Bool() || c.body.Get("reasoning.effort").String() != "high" || c.body.Get("max_output_tokens").Int() <= 0 ||
						c.body.Get("tools.0").Exists() || !strings.Contains(reviewText, question) ||
						(!strings.Contains(reviewText, "\nok\n") && !strings.Contains(reviewText, `"ok"`)) {
						t.Errorf("incorrect review request %s", c.body.Raw)
					}
					if tc.verdict == "" {
						fmt.Fprintln(w, incomplete)
						return
					}
					fusionResponsesText(w, "review", "reviewer", tc.verdict)
				case "editor":
					content := c.body.Get("messages.0.content")
					handoff := content.Get("1.text").String()
					if c.body.Get("output_config.effort").String() != "medium" || content.Get("0.text").String() != question ||
						!strings.Contains(handoff, "judge_invalid_output") || !strings.Contains(handoff, "Outcome: review_unavailable") ||
						!strings.Contains(handoff, "\nok\n") || strings.Contains(handoff, "Fixture review in progress.") {
						t.Errorf("incorrect repair handoff %s", c.body.Raw)
					}
					fmt.Fprint(w, `{"id":"msg_repair","type":"message","model":"editor","role":"assistant","content":[{"type":"text","text":"Corrected total."}],"stop_reason":"end_turn"}`)
				default:
					t.Errorf("unexpected inference %s", c.body.Raw)
				}
			}, fusionTestEndpoints(tc.draftEndpoint, copilot.Responses, copilot.Messages))
			if tc.override {
				h.cfg.Payload.Override = []config.PayloadRule{{Models: []config.PayloadModelRule{{Name: "reviewer"}}, Params: map[string]any{"temperature": 0.25}}}
			}
			id := h.addAccount("sampling")
			doc := ojson.NewDocString(`{"model":"copilot/fusion-high","messages":[{"role":"user"}]}`)
			_ = doc.Set("messages.0.content", question)
			_ = doc.Set("stream", tc.stream)
			out := h.request("/v1/chat/completions", id, "caller", "sampling", "", doc.Bytes())
			want, routes := "ok", []string{"/model/fusion", tc.draftEndpoint, copilot.Responses}
			if tc.verdict == "" {
				want, routes = "Corrected total.", append(routes, copilot.Messages)
			}
			if out.Code != http.StatusOK || !slices.Equal(order, routes) {
				t.Fatalf("HTTP %d, upstream calls %v", out.Code, order)
			}
			if fusionChatAnswer(t, out, tc.stream) != want || strings.Contains(out.Body.String(), "judge_invalid_output") || strings.Contains(out.Body.String(), "assessment") {
				t.Errorf("public response %s", out.Body)
			}
		})
	}
}

func TestCopilotFusionResponsesReferencesOnOneAccount(t *testing.T) {
	const question = "Give one sample color."
	const followup = "Repeat the color."
	var plans int
	var requests []ojson.Result
	h := newCopilotAutoHarness(t, func(w http.ResponseWriter, c copilotAutoCall) {
		switch c.path {
		case "/model/fusion":
			plans++
			// A solo plan can also omit the optional effort.
			plan := ojson.NewDocString(`{"fusion_mode":"hydrafusion","fusion_pattern":"solo","plan_version":"2","session":{"token":"plan-grant"},"steps":[{"role":"generation","model_id":"solver"}]}`)
			_ = plan.Set("session.expires_at", time.Now().Add(time.Hour).Unix())
			w.Header().Set("Copilot-Session-Token", "plan-grant")
			_, _ = w.Write(plan.Bytes())
		case copilot.Responses:
			if c.body.Get("model").String() != "solver" || c.header.Get("Copilot-Session-Token") != "plan-grant" {
				t.Error("inference lost the selected route")
			}
			requests = append(requests, c.body)
			fusionResponsesText(w, fmt.Sprintf("fixture_%d", len(requests)), "solver", "blue")
		default:
			t.Errorf("unexpected upstream endpoint %s", c.path)
		}
	}, fusionTestEndpoints(copilot.Responses, copilot.Responses, copilot.Messages))
	auth := h.addAccount("references")
	doc := ojson.NewDocString(`{"model":"copilot/fusion-high"}`)
	_ = doc.Set("input", question)
	const path = "/v1/responses"
	root := h.request(path, auth, "caller", "reference-session", "", doc.Bytes())
	respID := ojson.GetBytesNoCopy(root.Body.Bytes(), "id").String()
	msgID := ojson.GetBytesNoCopy(root.Body.Bytes(), `output.#(type=="message").id`).String()
	if root.Code != http.StatusOK || respID == "" || msgID == "" {
		t.Fatalf("missing initial response or item ID: HTTP %d %s", root.Code, root.Body)
	}
	for _, link := range []string{"item_reference", "previous_response_id"} {
		if link == "item_reference" {
			_ = doc.Set("input", []map[string]string{{"role": "user", "content": question}, {"type": "item_reference", "id": msgID}, {"role": "user", "content": followup}})
		} else {
			_ = doc.Set("input", followup)
			_ = doc.Set("previous_response_id", respID)
		}
		before := len(requests)
		out := h.request(path, auth, "caller", "reference-session", "", doc.Bytes())
		if out.Code != http.StatusOK || len(requests) != before+1 || ojson.GetBytesNoCopy(out.Body.Bytes(), `output.#(type=="message").content.0.text`).String() != "blue" {
			t.Fatalf("%s: HTTP %d, inferences=%d", link, out.Code, len(requests))
		}
		body := requests[before]
		history := body.Get("input").Array()
		if body.Get("previous_response_id").Exists() || body.Get(`input.#(type=="item_reference")`).Exists() {
			t.Errorf("%s was not expanded before inference", link)
		}
		// An item reference restores only the named message. A response reference restores all output items.
		messageIndex := 1
		if link == "previous_response_id" {
			messageIndex++
		}
		if len(history) != messageIndex+2 || history[0].Get("content").String() != question ||
			history[messageIndex].Get("id").String() != msgID || history[messageIndex].Get("content.0.text").String() != "blue" ||
			history[messageIndex+1].Get("content").String() != followup || (messageIndex == 2 && history[1].Get("type").String() != "reasoning") {
			t.Errorf("%s restored unexpected history: %s", link, body.Get("input"))
		}
	}
	if plans != 3 || len(requests) != 3 {
		t.Errorf("plans=%d, inferences=%d for three user turns", plans, len(requests))
	}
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
		highState := "disabled"
		if strings.HasSuffix(bearer, "-b") || strings.HasSuffix(bearer, "-c") || changed.Load() {
			highState = "enabled"
		}
		maxTier := strings.HasSuffix(bearer, "-a") && !changed.Load()
		fmt.Fprintf(w, `{"auto":{"enabled":true,"default_tier":"efficiency","tiers":[{"id":"efficiency","enabled":true},{"id":"balance"},{"id":"hydrafusion","status":{"state":%q}},{"id":"hydrafusion-max","enabled":%t}]}}`, highState, maxTier)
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
	const draftArgs = `{"item":"red","bin":2}`
	const newArgs = `{"item":"blue","bin":2}`
	const repeatedArgs = `{ "bin":2, "item":"red" }`
	const escalate = `{"score":1,"rationale":"Check the other value"}`
	for _, tc := range []struct {
		name, pattern, verdict, args string
		stream, repeat               bool
	}{
		{"new action", "cascade", escalate, newArgs, false, false},
		{"streamed new action", "cascade", escalate, newArgs, true, false},
		{"same action with new ID", "cascade", escalate, repeatedArgs, false, true},
		{"streamed same action with new ID", "cascade", escalate, repeatedArgs, true, true},
		{"revision requests new action", "critique", fusionRevise, newArgs, false, false},
		{"revision repeats draft action", "critique", fusionRevise, repeatedArgs, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls []copilotAutoCall
			h := newCopilotAutoHarness(t, func(w http.ResponseWriter, c copilotAutoCall) {
				calls = append(calls, c)
				switch len(calls) {
				case 1:
					fusionTestPlan(w, copilot.HydraFusion, tc.pattern, "solver", "reviewer", "editor")
				case 2:
					fusionChatReply(w, c, "hidden pre-tool draft", "draft-call", draftArgs)
				case 3:
					fusionChatReply(w, c, fusionDraft, "")
				case 4:
					fusionChatReply(w, c, tc.verdict, "")
				case 5:
					msgs := c.body.Get("messages")
					if msgs.Get(`#(tool_calls.0.id=="draft-call").tool_calls.0.function.name`).String() != "lookup" ||
						msgs.Get(`#(tool_call_id=="draft-call").content`).String() != "Client observed value A" {
						t.Error("repair did not receive the completed draft call and its tool result")
					}
					fusionChatReply(w, c, "", "edit-call", tc.args)
				case 6:
					fusionChatReply(w, c, fusionRepair, "")
				default:
					t.Errorf("extra upstream request %s", c.path)
				}
			}, fusionTestCatalog)
			h.addAccount("one")
			h.addAccount("two")
			h.manager.SetSelector(&coreauth.RoundRobinSelector{})
			doc := fusionConversation(copilot.FusionHighModel, tc.stream)
			run := func() *httptest.ResponseRecorder {
				return h.request("/v1/chat/completions", "", "owner", "tools", "", doc.Bytes())
			}
			first := run()
			if first.Code != 200 || !strings.Contains(first.Body.String(), "draft-call") || strings.Contains(first.Body.String(), "hidden pre-tool draft") || len(calls) != 2 {
				t.Fatalf("draft tool %d %s (%d calls)", first.Code, first.Body, len(calls))
			}
			addResult := func(id, args, value string) {
				_ = doc.Set("messages.-1", map[string]any{"role": "assistant", "tool_calls": []any{map[string]any{"id": id, "type": "function", "function": map[string]string{"name": "lookup", "arguments": args}}}})
				_ = doc.Set("messages.-1", map[string]string{"role": "tool", "tool_call_id": id, "content": value})
			}
			addResult("draft-call", draftArgs, "Client observed value A")
			second := run()
			if tc.repeat {
				if second.Code != 200 || fusionChatAnswer(t, second, tc.stream) != fusionDraft || strings.Contains(second.Body.String(), "edit-call") || len(calls) != 5 {
					t.Fatalf("repeated action escaped or lost the completed draft: %d %s (%d calls)", second.Code, second.Body, len(calls))
				}
				retry := run()
				if retry.Body.String() != second.Body.String() || len(calls) != 5 {
					t.Fatal("retry executed the tool round again or changed the answer")
				}
				return
			}
			if second.Code != 200 || !strings.Contains(second.Body.String(), "edit-call") || strings.Contains(second.Body.String(), "draft-call") || len(calls) != 5 {
				t.Fatalf("repair tool %d %s (%d calls)", second.Code, second.Body, len(calls))
			}
			addResult("edit-call", tc.args, "Client observed value B")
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
			if msgs := calls[5].body.Get("messages").Array(); len(msgs) != 10 || msgs[5].Get("content").String() != calls[4].body.Get("messages.5.content").String() || msgs[8].Get("tool_calls.0.id").String() != "edit-call" || msgs[9].Get("content").String() != "Client observed value B" {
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
			}, fusionTestEndpoints(copilot.Chat, copilot.Messages, copilot.Responses))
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
				draft.body.Get("reasoning_effort").String() != "medium" || critic.body.Get("output_config.effort").String() != "high" || revision.body.Get("reasoning.effort").String() != "high" {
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
