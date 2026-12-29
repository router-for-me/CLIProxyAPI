package cliproxy

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/copilot"
)

// Copilot returns function_call item IDs of several hundred characters.
var fusionLongItemID = strings.Repeat("X", 424)

func writeFusionToolCall(w http.ResponseWriter, model string, stream bool) {
	const reasoning = `{"type":"reasoning","id":"rs_fixture","encrypted_content":"opaque-reasoning","summary":[]}`
	call := fmt.Sprintf(`{"type":"function_call","id":%q,"call_id":"call_fixture","name":"lookup","arguments":"{\"key\":\"value\"}","status":"completed"}`, fusionLongItemID)
	response := fmt.Sprintf(`{"id":"resp_fixture","object":"response","model":%q,"status":"completed","output":[%s,%s]}`, model, reasoning, call)
	if !stream {
		fmt.Fprint(w, response)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	started := strings.Replace(call, `"arguments":"{\"key\":\"value\"}","status":"completed"`, `"arguments":"","status":"in_progress"`, 1)
	for _, event := range []string{
		fmt.Sprintf(`{"type":"response.created","response":{"id":"resp_fixture","model":%q,"status":"in_progress","output":[]}}`, model),
		`{"type":"response.output_item.added","output_index":0,"item":` + reasoning + `}`,
		`{"type":"response.output_item.done","output_index":0,"item":` + reasoning + `}`,
		`{"type":"response.output_item.added","output_index":1,"item":` + started + `}`,
		fmt.Sprintf(`{"type":"response.function_call_arguments.delta","output_index":1,"item_id":%q,"delta":"{\"key\":"}`, fusionLongItemID),
		fmt.Sprintf(`{"type":"response.function_call_arguments.delta","output_index":1,"item_id":%q,"delta":"\"value\"}"}`, fusionLongItemID),
		fmt.Sprintf(`{"type":"response.function_call_arguments.done","output_index":1,"item_id":%q,"arguments":"{\"key\":\"value\"}"}`, fusionLongItemID),
		`{"type":"response.output_item.done","output_index":1,"item":` + call + `}`,
		`{"type":"response.completed","response":` + response + `}`,
	} {
		fmt.Fprintf(w, "data: %s\n\n", event)
	}
}

func responsesStreamEvents(body string) []ojson.Result {
	var events []ojson.Result
	for line := range strings.SplitSeq(body, "\n") {
		if data, ok := strings.CutPrefix(line, "data:"); ok && strings.TrimSpace(data) != "[DONE]" {
			events = append(events, ojson.Parse(strings.TrimSpace(data)))
		}
	}
	return events
}

type fusionToolFixture struct {
	h         *copilotAutoHarness
	account   string
	requests  []ojson.Result // Bodies received by the upstream inference endpoint.
	output    []ojson.Result // Items delivered to the client.
	responses string
	stream    bool
	model     string
}

func newFusionToolFixture(t *testing.T, model string, stream bool) *fusionToolFixture {
	t.Helper()
	f := &fusionToolFixture{model: model, stream: stream}
	var catalog []http.HandlerFunc
	if model == copilot.FusionHighModel {
		catalog = append(catalog, fusionTestEndpoints(copilot.Responses, copilot.Responses, copilot.Messages))
	}
	f.h = newCopilotAutoHarness(t, func(w http.ResponseWriter, c copilotAutoCall) {
		switch c.path {
		case "/model/fusion":
			fusionTestPlan(w, copilot.HydraFusion, "solo", "solver")
		case "/auto":
			fmt.Fprint(w, copilotAutoSelection(autoCodexModel, copilot.Responses, "token", time.Now().Add(time.Hour), ""))
		case copilot.Responses:
			f.requests = append(f.requests, c.body)
			if len(f.requests) == 1 {
				writeFusionToolCall(w, c.body.Get("model").String(), c.body.Get("stream").Bool())
				return
			}
			writeCopilotAutoInference(w, c)
		default:
			t.Errorf("unexpected upstream endpoint %s", c.path)
		}
	}, catalog...)
	f.account = f.h.addAccount("tools")
	out := f.send(t, `[{"role":"user","content":"Look this up"}]`, http.StatusOK)
	f.responses = out
	if stream {
		for _, event := range responsesStreamEvents(out) {
			if event.Get("type").String() == "response.completed" {
				f.output = event.Get("response.output").Array()
			}
		}
	} else {
		f.output = ojson.Parse(out).Get("output").Array()
	}
	return f
}

func (f *fusionToolFixture) send(t *testing.T, input string, status int) string {
	t.Helper()
	doc := ojson.NewDocString(`{"tools":[{"type":"function","name":"lookup","parameters":{"type":"object"}}]}`)
	_ = doc.Set("model", f.model)
	_ = doc.Set("stream", f.stream)
	_ = doc.SetRaw("input", input)
	out := f.h.request("/v1/responses", f.account, "caller", "fixture-session", "", doc.Bytes())
	if out.Code != status {
		t.Fatalf("HTTP %d, want %d: %s", out.Code, status, out.Body)
	}
	return out.Body.String()
}

func TestCopilotFusionRebuildsFunctionItemIDs(t *testing.T) {
	for _, model := range []string{copilot.FusionHighModel, copilot.FusionStandardModel} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s stream=%t", model, stream), func(t *testing.T) {
				f := newFusionToolFixture(t, model, stream)
				if strings.Contains(f.responses, fusionLongItemID) {
					t.Fatal("the upstream item ID reached the client")
				}
				if len(f.output) != 2 || f.output[0].Get("id").String() != "rs_fixture" || f.output[0].Get("encrypted_content").String() != "opaque-reasoning" ||
					f.output[1].Get("id").String() != "fc_call_fixture" || f.output[1].Get("call_id").String() != "call_fixture" {
					t.Fatalf("public output = %v", f.output)
				}
				if stream {
					var seen int
					for _, event := range responsesStreamEvents(f.responses) {
						switch event.Get("type").String() {
						case "response.output_item.added", "response.output_item.done":
							if event.Get("item.type").String() == "function_call" {
								seen++
								if event.Get("item.id").String() != "fc_call_fixture" {
									t.Errorf("item event = %s", event.Raw)
								}
							}
						case "response.function_call_arguments.delta", "response.function_call_arguments.done":
							seen++
							if event.Get("item_id").String() != "fc_call_fixture" {
								t.Errorf("arguments event = %s", event.Raw)
							}
						}
					}
					if seen != 5 {
						t.Errorf("saw %d function_call events, want 5", seen)
					}
				}

				// A client replays the history it received, with or without the call item.
				result := `{"type":"function_call_output","call_id":"call_fixture","output":"tool result"}`
				history := fmt.Sprintf(`[{"role":"user","content":"Look this up"},%s,%s,%s]`, f.output[0].Raw, f.output[1].Raw, result)
				references := `[{"role":"user","content":"Look this up"},{"type":"item_reference","id":"fc_call_fixture"},` + result + `]`
				for name, input := range map[string]string{"history": history, "item_reference": references} {
					before := len(f.requests)
					f.send(t, input, http.StatusOK)
					if len(f.requests) != before+1 {
						t.Fatalf("%s: got %d inferences, want %d", name, len(f.requests)-before, 1)
					}
					wire := f.requests[before].Get("input")
					call := wire.Get(`#(type=="function_call")`)
					if call.Get("id").String() != "fc_call_fixture" || call.Get("call_id").String() != "call_fixture" ||
						wire.Get(`#(type=="function_call_output").call_id`).String() != "call_fixture" {
						t.Errorf("%s: upstream history = %s", name, wire.Raw)
					}
					if name == "history" && wire.Get(`#(type=="reasoning").encrypted_content`).String() != "opaque-reasoning" {
						t.Errorf("%s: reasoning was not replayed: %s", name, wire.Raw)
					}
					if strings.Contains(wire.Raw, "item_reference") {
						t.Errorf("%s: reference was not expanded: %s", name, wire.Raw)
					}
				}
			})
		}
	}
}
