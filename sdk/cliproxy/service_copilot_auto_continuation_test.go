package cliproxy

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/copilot"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestCopilotAutoResponsesContinuation(t *testing.T) {
	for _, route := range []struct{ model, path string }{
		{autoCodexModel, copilot.Responses}, {autoChatModel, copilot.Chat}, {"claude-sonnet-5", copilot.Messages},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", route.model, stream), func(t *testing.T) {
				var selections atomic.Int32
				wire := make(chan copilotAutoCall, 2)
				h := newCopilotAutoHarness(t, func(w http.ResponseWriter, c copilotAutoCall) {
					if c.path == "/auto" {
						selections.Add(1)
						fmt.Fprint(w, copilotAutoSelection(route.model, route.path, "token", time.Now().Add(time.Hour), ""))
						return
					}
					wire <- c
					if c.body.Get("previous_response_id").Exists() {
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					writeCopilotAutoInference(w, c)
				})
				account := h.addAccount("account")
				doc := ojson.NewDocString(`{"model":"copilot/fusion-standard","input":"first question"}`)
				_ = doc.Set("stream", stream)
				first := h.request("/v1/responses", account, "caller", "", "", doc.Bytes())
				var id string
				if stream {
					for line := range strings.SplitSeq(first.Body.String(), "\n") {
						event := ojson.Parse(strings.TrimPrefix(line, "data: "))
						if event.Get("type").String() == "response.completed" {
							id = event.Get("response.id").String()
						}
					}
				} else {
					id = ojson.GetBytesNoCopy(first.Body.Bytes(), "id").String()
				}
				if first.Code != 200 || id == "" || len(wire) != 1 {
					t.Fatalf("first request: %d %s", first.Code, first.Body.String())
				}
				initial := <-wire
				_ = doc.Set("input", "second question")
				_ = doc.Set("previous_response_id", id)
				_ = doc.Set("stream", !stream)
				next := h.request("/v1/responses", account, "caller", "", "", doc.Bytes())
				if next.Code != 200 || len(wire) != 1 || selections.Load() != 1 {
					t.Fatalf("continuation: HTTP %d, selections=%d, %s", next.Code, selections.Load(), next.Body.String())
				}
				call := <-wire
				history := call.body.Get("messages")
				if route.path == copilot.Responses {
					history = call.body.Get("input")
				}
				firstIndex, answerIndex, nextIndex := strings.Index(history.Raw, "first question"), strings.Index(history.Raw, `"ok"`), strings.Index(history.Raw, "second question")
				if call.path != route.path || !(firstIndex >= 0 && firstIndex < answerIndex && answerIndex < nextIndex) ||
					initial.header.Get("X-Interaction-Id") == call.header.Get("X-Interaction-Id") || call.header.Get("Copilot-Session-Token") != "token" {
					t.Fatalf("wrong route or replay: %s %s", call.path, history.Raw)
				}
			})
		}
	}
}

func TestCopilotAutoResponsesContinuationPayloadRules(t *testing.T) {
	for _, tc := range []struct {
		model, endpoint, replacement string
		stream                       bool
	}{
		{autoCodexModel, copilot.Responses, "seed/R", false},
		{autoChatModel, copilot.Chat, "seed/C", true},
	} {
		t.Run(tc.model, func(t *testing.T) {
			var selections atomic.Int32
			wire := make(chan copilotAutoCall, 2)
			h := newCopilotAutoHarness(t, func(w http.ResponseWriter, c copilotAutoCall) {
				if c.path == "/auto" {
					model, path := autoCodexModel, copilot.Responses
					if selections.Add(1) == 2 {
						model, path = tc.model, tc.endpoint
					}
					if strings.Contains(c.body.Get("prompt").String(), "seed/") {
						t.Errorf("selection prompt contains an inference replacement: %s", c.body.Raw)
					}
					fmt.Fprint(w, copilotAutoSelection(model, path, "token", time.Now().Add(time.Hour), `,"hydra_rl_multi_turn":{"state_token":"state","skip_turns":0}`))
					return
				}
				wire <- c
				writeCopilotAutoInference(w, c)
			})
			h.cfg.Payload.Replace = []config.PayloadReplaceRule{
				{Models: []config.PayloadModelRule{{Name: autoCodexModel, FromProtocol: "responses"}}, Target: config.PayloadReplaceTarget{Role: "user", All: true}, Replacements: []config.PayloadReplacement{{"seed": "seed/R"}}},
				{Models: []config.PayloadModelRule{{Name: autoChatModel, FromProtocol: "responses"}}, Target: config.PayloadReplaceTarget{Role: "user", All: true}, Replacements: []config.PayloadReplacement{{"seed": "seed/C"}}},
			}
			h.cfg.Payload.Filter = []config.PayloadFilterRule{{Models: []config.PayloadModelRule{{Name: autoCodexModel}}, Params: []string{"input.0.content.1"}}}
			account := h.addAccount("account")
			doc := ojson.NewDocString(`{"model":"copilot/fusion-standard","input":[{"role":"user","content":[{"type":"input_text","text":"seed first"},{"type":"input_text","text":"filtered block"},{"type":"input_text","text":"retained block"}]}]}`)
			_ = doc.Set("stream", tc.stream)
			first := h.request("/v1/responses", account, "caller", "session", "", doc.Bytes())
			if first.Code != 200 || !strings.Contains(first.Body.String(), "resp_auto") || len(wire) != 1 {
				t.Fatalf("first response: %d %s", first.Code, first.Body.String())
			}
			if initial := <-wire; initial.path != copilot.Responses || !strings.Contains(initial.body.Get("input").Raw, "seed/R first") || initial.body.Get("input.0.content.1.text").String() != "retained block" {
				t.Fatalf("first request lost its payload rule: %s", initial.body.Raw)
			}
			_ = doc.Set("previous_response_id", "resp_auto")
			_ = doc.Set("input", "seed next")
			_ = doc.Set("stream", !tc.stream)
			next := h.request("/v1/responses", account, "caller", "session", "", doc.Bytes())
			if next.Code != 200 || len(wire) != 1 || selections.Load() != 2 {
				t.Fatalf("continuation: %d %s", next.Code, next.Body.String())
			}
			call := <-wire
			history := call.body.Get("input")
			if tc.endpoint == copilot.Chat {
				history = call.body.Get("messages")
			}
			if call.path != tc.endpoint || !strings.Contains(history.Raw, tc.replacement+" first") || !strings.Contains(history.Raw, tc.replacement+" next") {
				t.Errorf("expected each user message to be rewritten once for %s: %s", tc.model, history.Raw)
			}
			if !strings.Contains(history.Raw, "retained block") || strings.Contains(history.Raw, "filtered block") != (tc.endpoint == copilot.Chat) {
				t.Errorf("history did not use the current route's positional filter: %s", history.Raw)
			}
		})
	}
}

func TestCopilotAutoStoredItemReferences(t *testing.T) {
	for _, route := range []struct{ model, endpoint string }{
		{autoChatModel, copilot.Chat}, {autoCodexModel, copilot.Responses}, {"claude-sonnet-5", copilot.Messages},
	} {
		t.Run(route.model, func(t *testing.T) {
			var selections atomic.Int32
			wire := make(chan copilotAutoCall, 4)
			h := newCopilotAutoHarness(t, func(w http.ResponseWriter, c copilotAutoCall) {
				if c.path == "/auto" {
					selections.Add(1)
					fmt.Fprint(w, copilotAutoSelection(route.model, route.endpoint, "token", time.Now().Add(time.Hour), ""))
					return
				}
				wire <- c
				writeCopilotAutoInference(w, c)
			})
			account := h.addAccount("account")
			other := h.addAccount("other")
			const path = "/v1/responses"
			first := h.request(path, account, "caller", "session", "", []byte(`{"model":"copilot/fusion-standard","input":"FIRST"}`))
			issued := ojson.GetBytesNoCopy(first.Body.Bytes(), "output.0.id").String()
			if first.Code != 200 || issued == "" || len(wire) != 1 {
				t.Fatalf("first response: HTTP %d %s", first.Code, first.Body.String())
			}
			<-wire
			doc := ojson.NewDocString(`{"model":"copilot/fusion-standard","input":[{"role":"user","content":"FIRST"},{"type":"item_reference"},{"role":"user","content":"SECOND"}]}`)
			for _, tc := range []struct {
				acct, caller, session, id string
				status                    int
				want                      string
			}{
				{account, "other", "session", issued, 400, "resend the full conversation history"},
				{account, "caller", "other", issued, 400, "resend the full conversation history"},
				// Owner pinning excludes the selector's explicitly requested other account.
				{other, "caller", "session", issued, 503, "requested test account is unavailable"},
				{account, "caller", "session", "msg_unknown", 400, "resend the full conversation history"},
			} {
				_ = doc.Set("input.1.id", tc.id)
				out := h.request(path, tc.acct, tc.caller, tc.session, "", doc.Bytes())
				if out.Code != tc.status || !strings.Contains(out.Body.String(), tc.want) || len(wire) != 0 || selections.Load() != 1 {
					t.Fatalf("unrecoverable reference: HTTP %d %s, selections=%d inferences=%d", out.Code, out.Body, selections.Load(), len(wire))
				}
			}
			_ = doc.Set("input.1.id", issued)
			second := h.request(path, account, "caller", "session", "", doc.Bytes())
			if second.Code != 200 || selections.Load() != 1 || len(wire) != 1 {
				t.Fatalf("issued reference: HTTP %d %s", second.Code, second.Body.String())
			}
			call := <-wire
			history := call.body.Get("messages")
			if route.endpoint == copilot.Responses {
				history = call.body.Get("input")
			}
			firstUser, answer, secondUser := strings.Index(history.Raw, "FIRST"), strings.Index(history.Raw, `"ok"`), strings.Index(history.Raw, "SECOND")
			if call.path != route.endpoint || firstUser < 0 || answer <= firstUser || secondUser <= answer || strings.Contains(history.Raw, "item_reference") {
				t.Fatalf("inference did not receive the previous assistant reply: %s", history.Raw)
			}
		})
	}
}

func TestCopilotAutoRejectedTurnKeepsSelectionWindow(t *testing.T) {
	lookups := make(chan copilotAutoCall, 8)
	var inferred atomic.Int32
	h := newCopilotAutoHarness(t, func(w http.ResponseWriter, c copilotAutoCall) {
		if c.path == "/auto" {
			lookups <- c
			fmt.Fprint(w, copilotAutoSelection(autoCodexModel, copilot.Responses, "token", time.Now().Add(time.Hour), `,"hydra_rl_multi_turn":{"state_token":"rl","skip_turns":1}`))
			return
		}
		n := inferred.Add(1)
		fmt.Fprintf(w, `{"id":"resp_%d","object":"response","model":"gpt-5.1-codex","status":"completed","output":[]}`, n)
	})
	account := h.addAccount("account")
	post := func(body string, status int) {
		t.Helper()
		out := h.request("/v1/responses", account, "caller", "session", "", []byte(`{"model":"copilot/fusion-standard",`+body+`}`))
		if out.Code != status {
			t.Fatalf("HTTP %d, want %d: %s", out.Code, status, out.Body.String())
		}
	}
	post(`"input":"FIRST"`, 200)
	post(`"conversation":"conv_server","input":"REJECTED"`, 400)
	post(`"input":[{"role":"user","content":"FIRST"},{"type":"item_reference","id":"missing"},{"role":"user","content":"REJECTED"}]`, 400)
	post(`"previous_response_id":"resp_1","input":[{"type":"unknown_item"},{"role":"user","content":"REJECTED"}]`, 400)
	h.cfg.Payload.Override = []config.PayloadRule{{Models: []config.PayloadModelRule{{Name: copilot.FusionStandardModel}}, Params: map[string]any{"model": "another-model"}}}
	post(`"input":"REJECTED BY PAYLOAD"`, 400)
	h.cfg.Payload.Override = nil
	post(`"input":"SECOND"`, 200)
	if len(lookups) != 1 || inferred.Load() != 2 {
		t.Fatalf("rejected requests advanced selection: lookups=%d inferences=%d", len(lookups), inferred.Load())
	}
	<-lookups
	post(`"input":"THIRD"`, 200)
	if len(lookups) != 1 || inferred.Load() != 3 {
		t.Fatalf("scheduled recheck: lookups=%d inferences=%d", len(lookups), inferred.Load())
	}
	if got := (<-lookups).body.Get("prompt").String(); got != "FIRST\n\nSECOND\n\nTHIRD" {
		t.Fatalf("selection prompt = %q", got)
	}
}

func TestCopilotAutoStoredItemsOnSiblingBranches(t *testing.T) {
	var selections, inferences atomic.Int32
	wire := make(chan copilotAutoCall, 8)
	h := newCopilotAutoHarness(t, func(w http.ResponseWriter, c copilotAutoCall) {
		wire <- c
		if c.path == "/auto" {
			n := selections.Add(1)
			model, endpoint := autoCodexModel, copilot.Responses
			if n == 4 {
				model, endpoint = autoChatModel, copilot.Chat
			}
			policy := fmt.Sprintf(`,"hydra_rl_multi_turn":{"state_token":"rl-%d","skip_turns":0}`, n)
			fmt.Fprint(w, copilotAutoSelection(model, endpoint, "token", time.Now().Add(time.Hour), policy))
			return
		}
		n := inferences.Add(1)
		if c.path == copilot.Chat {
			writeCopilotAutoInference(w, c)
			return
		}
		fmt.Fprintf(w, `{"id":"resp_%[1]d","object":"response","model":"gpt-5.1-codex","status":"completed","output":[{"type":"reasoning","id":"rs_%[1]d","encrypted_content":"private-%[1]d","summary":[]},{"type":"message","role":"assistant","id":"msg_%[1]d","content":[{"type":"output_text","text":"answer-%[1]d"}]},{"type":"message","role":"assistant","id":"msg_collision","content":[{"type":"output_text","text":"reused-%[1]d"}]}]}`, n)
	})
	account := h.addAccount("account")
	post := func(fields string) (copilotAutoCall, copilotAutoCall) {
		t.Helper()
		out := h.request("/v1/responses", account, "caller", "session", "", []byte(`{"model":"copilot/fusion-standard",`+fields+`}`))
		if out.Code != 200 || len(wire) != 2 {
			t.Fatalf("HTTP %d, upstream calls=%d: %s", out.Code, len(wire), out.Body.String())
		}
		return <-wire, <-wire
	}
	post(`"input":"root"`)
	post(`"previous_response_id":"resp_1","input":"left"`)
	post(`"previous_response_id":"resp_1","input":"right"`)
	out := h.request("/v1/responses", account, "caller", "session", "", []byte(`{"model":"copilot/fusion-standard","input":[{"type":"item_reference","id":"msg_collision"},{"role":"user","content":"ambiguous"}]}`))
	if out.Code != 400 || len(wire) != 0 {
		t.Fatalf("reused item ID: HTTP %d, upstream calls=%d", out.Code, len(wire))
	}
	selected, next := post(`"input":[{"role":"user","content":"root"},{"type":"item_reference","id":"msg_1"},{"role":"user","content":"left"},{"type":"item_reference","id":"rs_2"},{"type":"item_reference","id":"msg_2"},{"role":"user","content":"child"}]`)
	history := next.body.Get("messages").Raw
	if selected.body.Get("hydra_rl_multi_turn.state_token").String() != "rl-2" || selected.body.Get("prompt").String() != "root\n\nleft\n\nchild" ||
		next.path != copilot.Chat || !strings.Contains(history, "answer-2") || strings.Contains(history, "right") || strings.Contains(history, "answer-3") || strings.Contains(history, "private-") {
		t.Fatalf("wrong branch or private replay: selection=%s inference=%s", selected.body.Raw, history)
	}
}

func TestCopilotAutoCountsConfiguredResponsesHistory(t *testing.T) {
	var selections, inferences atomic.Int32
	h := newCopilotAutoHarness(t, func(w http.ResponseWriter, c copilotAutoCall) {
		if c.path == "/auto" {
			selections.Add(1)
			fmt.Fprint(w, copilotAutoSelection(autoCodexModel, copilot.Responses, "token", time.Now().Add(time.Hour), ""))
			return
		}
		inferences.Add(1)
		writeCopilotAutoInference(w, c)
	})
	h.cfg.Payload.Replace = []config.PayloadReplaceRule{{
		Models: []config.PayloadModelRule{{Name: copilot.FusionStandardModel}}, Target: config.PayloadReplaceTarget{Role: "user", All: true},
		Replacements: []config.PayloadReplacement{{"seed": strings.Repeat("counted ", 48)}},
	}}
	account := h.addAccount("account")
	opts := cliproxyexecutor.Options{SourceFormat: translator.FormatOpenAIResponse, Headers: http.Header{"X-Test-Account": {account}, "X-Session-Id": {"count"}}}
	providers := []string{copilot.Provider}
	full := ojson.NewDocString(`{"model":"copilot/fusion-standard","input":[{"type":"message","role":"user","content":"seed"}]}`)
	req := cliproxyexecutor.Request{Model: copilot.FusionStandardModel, Payload: full.Bytes()}
	first, err := h.manager.Execute(t.Context(), providers, req, opts)
	if err != nil {
		t.Fatal(err)
	}
	resp := ojson.ParseBytes(first.Payload)
	_ = full.SetRaw("input.-1", resp.Get("output.0").Raw)
	_ = full.SetRaw("input.-1", `{"type":"message","role":"user","content":"next"}`)
	delta := ojson.NewDocString(`{"model":"copilot/fusion-standard","input":"next"}`)
	_ = delta.Set("previous_response_id", resp.Get("id").String())
	var counts []int64
	for _, doc := range []*ojson.Doc{full, delta} {
		req.Payload = doc.Bytes()
		count, errCount := h.manager.ExecuteCount(t.Context(), providers, req, opts)
		if errCount != nil {
			t.Fatal(errCount)
		}
		counts = append(counts, ojson.GetBytesNoCopy(count.Payload, "input_tokens").Int())
	}
	if counts[0] < 48 || counts[0] != counts[1] || selections.Load() != 1 || inferences.Load() != 1 {
		t.Fatalf("input tokens with full history and previous_response_id = %v, selections=%d inferences=%d", counts, selections.Load(), inferences.Load())
	}
}

func TestCopilotAutoResponsesBranches(t *testing.T) {
	var selections, inferences atomic.Int32
	lookups := make(chan copilotAutoCall, 8)
	wire := make(chan copilotAutoCall, 8)
	h := newCopilotAutoHarness(t, func(w http.ResponseWriter, c copilotAutoCall) {
		if c.path == "/auto" {
			lookups <- c
			n := selections.Add(1)
			policy := fmt.Sprintf(`,"hydra_rl_multi_turn":{"state_token":"state-%d","skip_turns":0}`, n)
			fmt.Fprint(w, copilotAutoSelection(autoCodexModel, copilot.Responses, fmt.Sprintf("token-%d", n), time.Now().Add(time.Hour), policy))
			return
		}
		wire <- c
		n := inferences.Add(1)
		fmt.Fprintf(w, `{"id":"resp_%d","object":"response","status":"completed","model":"gpt-5.1-codex","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"answer-%d"}]}]}`, n, n)
	})
	account := h.addAccount("account")
	for _, step := range []struct {
		parent, input, prompt, state, absent string
	}{
		{"", "root", "root", "", ""},
		{"resp_1", "left", "root\n\nleft", "state-1", ""},
		{"resp_1", "right", "root\n\nright", "state-1", "left"},
		{"resp_2", "left child", "root\n\nleft\n\nleft child", "state-2", "right"},
		{"resp_3", "right child", "root\n\nright\n\nright child", "state-3", "left"},
	} {
		doc := ojson.NewDocString(`{"model":"copilot/fusion-standard"}`)
		_ = doc.Set("input", step.input)
		if step.parent != "" {
			_ = doc.Set("previous_response_id", step.parent)
		}
		out := h.request("/v1/responses", account, "caller", "shared", "", doc.Bytes())
		if out.Code != 200 || len(lookups) != 1 || len(wire) != 1 {
			t.Fatalf("branch %q: %d %s", step.input, out.Code, out.Body.String())
		}
		selected, inferred := <-lookups, <-wire
		if selected.body.Get("prompt").String() != step.prompt || selected.body.Get("hydra_rl_multi_turn.state_token").String() != step.state ||
			inferred.body.Get("previous_response_id").Exists() || (step.absent != "" && strings.Contains(inferred.body.Get("input").Raw, step.absent)) {
			t.Fatalf("branch %q: selector=%s inference=%s", step.input, selected.body.Raw, inferred.body.Raw)
		}
	}
	foreign := []byte(`{"model":"copilot/fusion-standard","previous_response_id":"resp_1","input":"another caller"}`)
	if out := h.request("/v1/responses", account, "another caller", "shared", "", foreign); out.Code != 400 || len(wire) != 0 || len(lookups) != 0 {
		t.Fatalf("foreign response ID: HTTP %d, selections=%d inferences=%d", out.Code, len(lookups), len(wire))
	}
}

func TestCopilotAutoResponsesStreamItemHistory(t *testing.T) {
	for _, complete := range []bool{true, false} {
		t.Run(fmt.Sprintf("complete=%t", complete), func(t *testing.T) {
			var calls atomic.Int32
			h := newCopilotAutoHarness(t, func(w http.ResponseWriter, c copilotAutoCall) {
				if c.path == "/auto" {
					fmt.Fprint(w, copilotAutoSelection(autoCodexModel, copilot.Responses, "token", time.Now().Add(time.Hour), ""))
					return
				}
				if calls.Add(1) == 1 {
					w.Header().Set("Content-Type", "text/event-stream")
					fmt.Fprintf(w, "data: %s\n\n", `{"type":"response.created","response":{"id":"resp_items","output":[]}}`)
					fmt.Fprintf(w, "data: %s\n\n", `{"type":"response.output_item.done","output_index":0,"item":{"type":"reasoning","encrypted_content":"same-route-reasoning","summary":[]}}`)
					fmt.Fprintf(w, "data: %s\n\n", `{"type":"response.output_item.added","output_index":1,"item":{"type":"message","role":"assistant"}}`)
					if complete {
						fmt.Fprintf(w, "data: %s\n\n", `{"type":"response.output_item.done","output_index":1,"item":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"streamed answer"}]}}`)
					}
					fmt.Fprint(w, "data: "+`{"type":"response.completed","response":{"id":"resp_items","status":"completed","output":[]}}`+"\n\n")
					return
				}
				if c.body.Get("previous_response_id").Exists() || !strings.Contains(c.body.Get("input").Raw, "streamed answer") ||
					c.body.Get("input.1.encrypted_content").String() != "same-route-reasoning" {
					t.Errorf("incomplete replay on the same route: %s", c.body.Raw)
				}
				writeCopilotAutoInference(w, c)
			})
			account := h.addAccount("acct")
			first := h.request("/v1/responses", account, "caller", "session", "", []byte(`{"model":"copilot/fusion-standard","input":"first","stream":true}`))
			if first.Code != 200 || !strings.Contains(first.Body.String(), "response.completed") {
				t.Fatalf("stream: %d %s", first.Code, first.Body.String())
			}
			next := h.request("/v1/responses", account, "caller", "session", "", []byte(`{"model":"copilot/fusion-standard","previous_response_id":"resp_items","input":"second"}`))
			if complete && (next.Code != 200 || calls.Load() != 2) || !complete && (next.Code != 400 || calls.Load() != 1 || !strings.Contains(next.Body.String(), "resend the full conversation history")) {
				t.Fatalf("follow-up: %d %s", next.Code, next.Body.String())
			}
		})
	}
}

func TestCopilotAutoAmbiguousResponseIDOnToolTurn(t *testing.T) {
	var inferred atomic.Int32
	h := newCopilotAutoHarness(t, func(w http.ResponseWriter, c copilotAutoCall) {
		if c.path == "/auto" {
			fmt.Fprint(w, copilotAutoSelection(autoCodexModel, copilot.Responses, "token", time.Now().Add(time.Hour), ""))
			return
		}
		output := `[{"type":"function_call","call_id":"call1","name":"lookup","arguments":"{}"}]`
		if inferred.Add(1) > 1 {
			output = `[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"answer"}]}]`
		}
		fmt.Fprintf(w, `{"id":"resp_reused","object":"response","model":"gpt-5.1-codex","status":"completed","output":%s}`, output)
	})
	account := h.addAccount("acct")
	for _, tc := range []struct {
		data   string
		status int
	}{
		{`"input":"question"`, 200},
		{`"previous_response_id":"resp_reused","input":[{"type":"function_call_output","call_id":"call1","output":"result"}]`, 200},
		{`"previous_response_id":"resp_reused","input":"follow-up"`, 400},
	} {
		out := h.request("/v1/responses", account, "caller", "session", "", []byte(`{"model":"copilot/fusion-standard",`+tc.data+`}`))
		if out.Code != tc.status {
			t.Fatalf("reused response ID: %d %s", out.Code, out.Body.String())
		}
	}
	if inferred.Load() != 2 {
		t.Fatalf("sent %d inferences", inferred.Load())
	}
}

func TestCopilotAutoRetryAfterSelectionOutage(t *testing.T) {
	var lookups, inferences atomic.Int32
	h := newCopilotAutoHarness(t, func(w http.ResponseWriter, c copilotAutoCall) {
		if c.path == "/auto" {
			if lookups.Add(1) <= 2 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			fmt.Fprint(w, copilotAutoSelection(autoChatModel, copilot.Chat, "token", time.Now().Add(time.Hour), ""))
			return
		}
		inferences.Add(1)
		writeCopilotAutoInference(w, c)
	})
	account := h.addAccount("account")
	req := copilotAutoChatInput("retry this turn")
	for _, step := range []struct {
		status              int
		lookups, inferences int32
	}{{503, 2, 0}, {200, 3, 1}, {200, 3, 2}} {
		out := h.request("/v1/chat/completions", account, "caller", "session", "same-request", req)
		if out.Code != step.status || lookups.Load() != step.lookups || inferences.Load() != step.inferences {
			t.Fatalf("retry: status=%d selections=%d inferences=%d", out.Code, lookups.Load(), inferences.Load())
		}
	}
}

func TestCopilotAutoGeminiToolContinuation(t *testing.T) {
	for _, tc := range []struct {
		name, model, path, role, result string
		stream                          bool
	}{
		{"chat", autoChatModel, copilot.Chat, "user", `{"functionResponse":{"id":"call_lookup","name":"lookup","response":{"result":"blue"}}}`, false},
		{"chat_camel_case", autoChatModel, copilot.Chat, "user", `{"functionResponse":{"callId":"call_lookup","name":"lookup","response":{"result":"blue"}}}`, false},
		{"snake_case", autoChatModel, copilot.Chat, "function", `{"function_response":{"call_id":"call_lookup","name":"lookup","response":{"result":"blue"}}}`, false},
		{"echoed_call", autoChatModel, copilot.Chat, "tool", `{"functionResponse":{"name":"lookup","response":{"result":"blue"}}}`, false},
		{"responses", autoCodexModel, copilot.Responses, "user", `{"functionResponse":{"id":"call_lookup","name":"lookup","response":{"result":"blue"}}}`, false},
		{"responses_stream", autoCodexModel, copilot.Responses, "user", `{"functionResponse":{"callId":"call_lookup","name":"lookup","response":{"result":"blue"}}}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var selections, inferences atomic.Int32
			wire := make(chan copilotAutoCall, 3)
			h := newCopilotAutoHarness(t, func(w http.ResponseWriter, c copilotAutoCall) {
				if c.path == "/auto" {
					n := selections.Add(1)
					fmt.Fprint(w, copilotAutoSelection(tc.model, tc.path, fmt.Sprintf("token-%d", n), time.Now().Add(time.Hour), `,"hydra_rl_multi_turn":{"state_token":"next","skip_turns":0}`))
					return
				}
				wire <- c
				if inferences.Add(1) == 1 {
					if c.path == copilot.Responses {
						fmt.Fprint(w, `{"id":"resp_lookup","object":"response","model":"gpt-5.1-codex","status":"completed","output":[{"type":"function_call","id":"fc_1","call_id":"call_lookup","name":"lookup","arguments":"{}","status":"completed"}]}`)
					} else {
						fmt.Fprint(w, `{"id":"c1","object":"chat.completion","model":"gpt-4.1","choices":[{"index":0,"message":{"role":"assistant","tool_calls":[{"id":"call_lookup","type":"function","function":{"name":"lookup","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`)
					}
					return
				}
				writeCopilotAutoInference(w, c)
			})
			account := h.addAccount("acct")
			const path = "/v1beta/models/copilot/fusion-standard:generateContent"
			doc := ojson.NewDocString(`{"contents":[{"role":"user","parts":[{"text":"Look it up"}]}],"tools":[{"functionDeclarations":[{"name":"lookup","parameters":{"type":"object","properties":{}}}]}]}`)
			first := h.request(path, account, "caller", "session", "", doc.Bytes())
			msg := ojson.GetBytesNoCopy(first.Body.Bytes(), "candidates.0.content")
			if first.Code != 200 || msg.Get("parts.0.functionCall.id").String() != "call_lookup" || len(wire) != 1 {
				t.Fatalf("first Gemini request: %d %s", first.Code, first.Body.String())
			}
			initial := <-wire
			_ = doc.SetRaw("contents.-1", msg.Raw)
			if ojson.Get(tc.result, "functionResponse.callId").Exists() {
				// These clients also echo the model's call under the callId spelling.
				_ = doc.Set("contents.1.parts.0.functionCall.callId", msg.Get("parts.0.functionCall.id").String())
				_ = doc.Delete("contents.1.parts.0.functionCall.id")
			}
			_ = doc.SetRaw("contents.-1", fmt.Sprintf(`{"role":%q,"parts":[%s]}`, tc.role, tc.result))
			continuationPath := path
			if tc.stream {
				continuationPath = "/v1beta/models/copilot/fusion-standard:streamGenerateContent?alt=sse"
			}
			out := h.request(continuationPath, account, "caller", "session", "", doc.Bytes())
			if out.Code != 200 || len(wire) != 1 || selections.Load() != 1 {
				t.Fatalf("tool result: HTTP %d, selections=%d, %s", out.Code, selections.Load(), out.Body.String())
			}
			next := <-wire
			if next.body.Get("stream").Bool() != tc.stream {
				t.Fatalf("upstream stream = %s, want %t", next.body.Get("stream").Raw, tc.stream)
			}
			if tc.stream {
				var text string
				for line := range strings.Lines(out.Body.String()) {
					if frame, ok := strings.CutPrefix(line, "data: "); ok {
						text += ojson.Get(frame, "candidates.0.content.parts.0.text").String()
					}
				}
				if text != "ok" {
					t.Fatalf("Gemini stream text = %q, want ok", text)
				}
			}
			if initial.header.Get("X-Interaction-Id") == "" || next.header.Get("X-Interaction-Id") != initial.header.Get("X-Interaction-Id") ||
				next.header.Get("X-Initiator") != "agent" || next.header.Get("Copilot-Session-Token") != "token-1" || next.body.Get("model").String() != tc.model || next.path != tc.path {
				t.Fatalf("tool result changed its originating turn: %s %s", next.path, next.body.Raw)
			}
			var calls, results []string
			for _, m := range next.body.Get("messages").Array() {
				for _, call := range m.Get("tool_calls").Array() {
					calls = append(calls, call.Get("id").String())
				}
				if m.Get("role").String() == "tool" {
					results = append(results, m.Get("tool_call_id").String())
				}
			}
			for _, item := range next.body.Get("input").Array() {
				switch item.Get("type").String() {
				case "function_call":
					calls = append(calls, item.Get("call_id").String())
				case "function_call_output":
					results = append(results, item.Get("call_id").String())
				}
			}
			if !slices.Equal(calls, []string{"call_lookup"}) || !slices.Equal(calls, results) || !strings.Contains(next.body.Raw, "blue") {
				t.Fatalf("missing tool ID or result: %s", next.body.Raw)
			}
		})
	}
}

func TestCopilotAutoChatReasoningOnModelSwitch(t *testing.T) {
	for _, target := range []struct{ model, path string }{
		{autoChatModel, copilot.Chat}, {autoCodexModel, copilot.Responses}, {"claude-sonnet-5", copilot.Messages},
	} {
		t.Run(target.model, func(t *testing.T) {
			var selections, inferences atomic.Int32
			wire := make(chan copilotAutoCall, 4)
			h := newCopilotAutoHarness(t, func(w http.ResponseWriter, c copilotAutoCall) {
				if c.path == "/auto" {
					model, path := target.model, target.path
					if selections.Add(1) == 1 {
						model, path = "gemini-4-argon", copilot.Chat
					}
					fmt.Fprint(w, copilotAutoSelection(model, path, "token", time.Now().Add(time.Hour), `,"hydra_rl_multi_turn":{"state_token":"state"}`))
					return
				}
				wire <- c
				if inferences.Add(1) == 1 {
					fmt.Fprint(w, `{"id":"c1","object":"chat.completion","model":"gemini-4-argon","choices":[{"index":0,"message":{"role":"assistant","reasoning_text":"old-reason","reasoning_opaque":"old-opaque","tool_calls":[{"id":"call_lookup","type":"function","function":{"name":"lookup","arguments":"{}"},"extra_content":{"google":{"thought_signature":"old-signature"}}}]},"finish_reason":"tool_calls"}]}`)
					return
				}
				writeCopilotAutoInference(w, c)
			})
			account := h.addAccount("account")
			const path = "/v1/chat/completions"
			doc := ojson.NewDocString(`{"model":"copilot/fusion-standard","messages":[{"role":"user","content":"first question"}],"tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object"}}}]}`)
			first := h.request(path, account, "caller", "session", "", doc.Bytes())
			if first.Code != 200 || len(wire) != 1 {
				t.Fatalf("first request: %d %s", first.Code, first.Body.String())
			}
			<-wire
			_ = doc.SetRaw("messages.-1", ojson.GetBytesNoCopy(first.Body.Bytes(), "choices.0.message").Raw)
			_ = doc.SetRaw("messages.-1", `{"role":"tool","tool_call_id":"call_lookup","content":"visible-result"}`)
			tool := h.request(path, account, "caller", "session", "", doc.Bytes())
			if tool.Code != 200 || len(wire) != 1 {
				t.Fatalf("tool request: %d %s", tool.Code, tool.Body.String())
			}
			call := <-wire
			for _, marker := range []string{"old-reason", "old-opaque", "old-signature"} {
				if !strings.Contains(call.body.Raw, marker) {
					t.Fatalf("original tool turn dropped %s: %s", marker, call.body.Raw)
				}
			}
			_ = doc.SetRaw("messages.-1", ojson.GetBytesNoCopy(tool.Body.Bytes(), "choices.0.message").Raw)
			for _, question := range []string{"second question", "third question"} {
				_ = doc.Set("messages.-1", map[string]string{"role": "user", "content": question})
				next := h.request(path, account, "caller", "session", "", doc.Bytes())
				if next.Code != 200 || len(wire) != 1 {
					t.Fatalf("switch: %d %s", next.Code, next.Body.String())
				}
				call = <-wire
				if call.path != target.path || call.body.Get("model").String() != target.model || !strings.Contains(call.body.Raw, "visible-result") ||
					!strings.Contains(call.body.Raw, "call_lookup") || strings.Contains(call.body.Raw, "old-reason") || strings.Contains(call.body.Raw, "old-opaque") ||
					strings.Contains(call.body.Raw, "old-signature") != (target.path == copilot.Chat) {
					t.Fatalf("incorrect history on %s: %s", target.path, call.body.Raw)
				}
				_ = doc.SetRaw("messages.-1", ojson.GetBytesNoCopy(next.Body.Bytes(), "choices.0.message").Raw)
			}
		})
	}
}

func TestCopilotAutoGeminiParallelToolResults(t *testing.T) {
	for _, tc := range []struct{ name, idA, idB string }{
		{"names only", "", ""}, {"issued IDs", "id-A", "id-B"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var selections, inferences atomic.Int32
			wire := make(chan copilotAutoCall, 2)
			h := newCopilotAutoHarness(t, func(w http.ResponseWriter, c copilotAutoCall) {
				if c.path == "/auto" {
					selections.Add(1)
					fmt.Fprint(w, copilotAutoSelection(autoCodexModel, copilot.Responses, "token", time.Now().Add(time.Hour), `,"hydra_rl_multi_turn":{"state_token":"rl","skip_turns":0}`))
					return
				}
				wire <- c
				if inferences.Add(1) == 1 {
					fmt.Fprint(w, `{"id":"resp_both","object":"response","status":"completed","model":"gpt-5.1-codex","output":[{"type":"function_call","id":"fc_A","call_id":"id-A","name":"read","arguments":"{}"},{"type":"function_call","id":"fc_B","call_id":"id-B","name":"write","arguments":"{}"}]}`)
					return
				}
				writeCopilotAutoInference(w, c)
			})
			account := h.addAccount("account")
			const path = "/v1beta/models/copilot/fusion-standard:generateContent"
			doc := ojson.NewDocString(`{"contents":[{"role":"user","parts":[{"text":"use both"}]}],"tools":[{"functionDeclarations":[{"name":"read"},{"name":"write"}]}]}`)
			first := h.request(path, account, "caller", "session", "", doc.Bytes())
			msg := ojson.GetBytesNoCopy(first.Body.Bytes(), "candidates.0.content")
			if first.Code != 200 || msg.Get("parts.1.functionCall.id").String() != "id-B" || len(wire) != 1 {
				t.Fatalf("tool calls: %d %s", first.Code, first.Body.String())
			}
			initial := <-wire
			_ = doc.SetRaw("contents.-1", msg.Raw)
			_ = doc.SetRaw("contents.-1", `{"role":"user","parts":[{"functionResponse":{"name":"write","response":{"result":"BBB"}}},{"functionResponse":{"name":"read","response":{"result":"AAA"}}}]}`)
			if tc.idA != "" {
				_ = doc.Set("contents.2.parts.0.functionResponse.id", tc.idB)
				_ = doc.Set("contents.2.parts.1.functionResponse.id", tc.idA)
			}
			second := h.request(path, account, "caller", "session", "", doc.Bytes())
			if second.Code != 200 || selections.Load() != 1 || len(wire) != 1 {
				t.Fatalf("tool results: %d selections=%d %s", second.Code, selections.Load(), second.Body.String())
			}
			call := <-wire
			var outputs []string
			for _, item := range call.body.Get("input").Array() {
				if item.Get("type").String() == "function_call_output" {
					outputs = append(outputs, item.Get("call_id").String()+"="+item.Get("output").String())
				}
			}
			if !slices.Equal(outputs, []string{"id-B=BBB", "id-A=AAA"}) || call.path != copilot.Responses || call.header.Get("X-Initiator") != "agent" ||
				call.header.Get("X-Interaction-Id") != initial.header.Get("X-Interaction-Id") || call.header.Get("Copilot-Session-Token") != "token" {
				t.Fatalf("tool continuation: path=%s outputs=%q", call.path, outputs)
			}
		})
	}
}
