package cliproxy

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/copilot"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/kvstore"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers/openai"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executionregistry"
)

type fusionHomeDispatch []byte

func (fusionHomeDispatch) HeartbeatOK() bool       { return true }
func (fusionHomeDispatch) AbortAmbiguousDispatch() {}
func (reply fusionHomeDispatch) RPopAuth(context.Context, string, string, http.Header, int) ([]byte, error) {
	return reply, nil
}

func TestCopilotFusionHomeWebsocketToolContinuation(t *testing.T) {
	const apiKey = "fixture-key"
	for _, tc := range []struct {
		name             string
		headers          http.Header
		upgradePrincipal string
	}{
		{"bearer", http.Header{"Authorization": {"Bearer " + apiKey}}, ""},
		{"fallback key", http.Header{"Authorization": {"Bearer other"}, "X-Api-Key": {apiKey}}, ""},
		{"upgrade principal", http.Header{"Authorization": {"Bearer " + apiKey}}, "frontend-caller"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend, errOpen := kvstore.OpenBoltStore(filepath.Join(t.TempDir(), "home-kv.db"))
			if errOpen != nil {
				t.Fatal(errOpen)
			}
			previous := kvstore.RegisterHomeProvider(func() (kvstore.KVClient, bool, error) { return backend, true, nil })
			t.Cleanup(func() {
				kvstore.RegisterHomeProvider(previous)
				if errClose := backend.Close(); errClose != nil {
					t.Error(errClose)
				}
			})
			var plans, inferences atomic.Int32
			h := newCopilotAutoHarness(t, func(w http.ResponseWriter, c copilotAutoCall) {
				if c.path == "/model/fusion" {
					plans.Add(1)
					fusionTestPlan(w, copilot.HydraFusion, "solo", "solver")
					return
				}
				switch inferences.Add(1) {
				case 1:
					writeFusionDraftTool(t, w, copilot.Responses, true)
					return
				case 2:
					if c.body.Get(`input.#(type=="function_call_output").output`).String() != "tool result" {
						t.Error("continuation did not forward the tool result")
					}
				}
				writeCopilotAutoInference(w, c)
			}, fusionTestEndpoints(copilot.Responses, copilot.Responses, copilot.Messages))
			account := h.addAccount("socket")
			auth, _ := h.manager.GetByID(account)
			base := auth.Metadata["base_url"].(string)
			reply := ojson.NewDocString(`{"request_retry":0}`)
			_ = reply.Set("auth", auth)
			_ = reply.Set("model", copilot.FusionHighModel)
			_ = reply.Set("user_api_key", apiKey)
			_ = reply.Set("copilot_catalog", auth.CopilotCatalog.SnapshotForDispatch(account, base, copilot.FusionHighModel, time.Now()))
			h.cfg.Home.Enabled = true
			h.manager.SetConfig(h.cfg)
			h.manager.PublishHomeDispatch(fusionHomeDispatch(reply.Bytes()), executionregistry.New(), 1)

			handler := openai.NewOpenAIResponsesAPIHandler(handlers.NewBaseAPIHandlers(&h.cfg.SDKConfig, h.manager))
			router := gin.New()
			router.Use(func(c *gin.Context) {
				if principal := c.GetHeader("X-Test-Caller"); principal != "" {
					c.Set("userApiKey", principal)
				}
			})
			router.GET("/v1/responses", handler.ResponsesWebsocket)
			router.POST("/v1/responses", handler.Responses)
			server := httptest.NewServer(router)
			defer server.Close()
			tc.headers.Set("X-Session-Id", "fusion-websocket-session")
			tc.headers.Set("X-Test-Caller", tc.upgradePrincipal)
			conn, _, errDial := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/v1/responses", tc.headers)
			if errDial != nil {
				t.Fatal(errDial)
			}
			defer func() {
				if errClose := conn.Close(); errClose != nil {
					t.Error(errClose)
				}
			}()

			var callID string
			turn := func(doc *ojson.Doc) ojson.Result {
				t.Helper()
				if errWrite := conn.WriteMessage(websocket.TextMessage, doc.Bytes()); errWrite != nil {
					t.Fatal(errWrite)
				}
				for {
					_, payload, errRead := conn.ReadMessage()
					if errRead != nil {
						t.Fatal(errRead)
					}
					event := ojson.ParseBytes(payload)
					switch event.Get("type").String() {
					case "response.output_item.done":
						if id := event.Get("item.call_id").String(); id != "" {
							callID = id
						}
					case "response.completed":
						return event.Get("response")
					case "error", "response.failed":
						t.Fatalf("WebSocket turn failed: %s", payload)
					}
				}
			}
			first := ojson.NewDocString(`{"type":"response.create","input":[{"role":"user","content":"Look this up"}],"tools":[{"type":"function","name":"lookup","parameters":{"type":"object"}}]}`)
			_ = first.Set("model", copilot.FusionHighModel)
			id := turn(first).Get("id").String()
			if id == "" || callID == "" {
				t.Fatalf("first turn response ID = %q, call ID = %q", id, callID)
			}
			next := ojson.NewDocString(`{"type":"response.create","input":[{"type":"function_call_output","output":"tool result"}]}`)
			_ = next.Set("previous_response_id", id)
			_ = next.Set("input.0.call_id", callID)
			second := turn(next)
			if got := second.Get("output.0.content.0.text").String(); got != "ok" || plans.Load() != 1 || inferences.Load() != 2 {
				t.Fatalf("answer = %q, plans = %d, inferences = %d", got, plans.Load(), inferences.Load())
			}

			// HTTP preserves previous_response_id and must find the second turn's stored plan.
			secondID := second.Get("id").String()
			if secondID == "" {
				t.Fatal("second turn returned no response ID")
			}
			followup := ojson.NewDocString(`{"input":[{"role":"user","content":"Continue"}]}`)
			_ = followup.Set("model", copilot.FusionHighModel)
			_ = followup.Set("previous_response_id", secondID)
			for _, check := range []struct {
				caller, field, want string
				status              int
			}{
				{"other-frontend-caller", "error.message", "cannot recover the full conversation", http.StatusBadRequest},
				{tc.upgradePrincipal, "output.0.content.0.text", "ok", http.StatusOK},
			} {
				req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/responses", bytes.NewReader(followup.Bytes()))
				req.Header = tc.headers.Clone()
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("X-Test-Caller", check.caller)
				out := httptest.NewRecorder()
				router.ServeHTTP(out, req)
				if got := ojson.GetBytesNoCopy(out.Body.Bytes(), check.field).String(); out.Code != check.status || !strings.Contains(got, check.want) {
					t.Fatalf("previous_response_id for caller %q: HTTP %d %s", check.caller, out.Code, out.Body)
				}
			}
		})
	}
}

func TestCopilotFusionRetryOfToolResult(t *testing.T) {
	var plans, inferences int
	h := newCopilotAutoHarness(t, func(w http.ResponseWriter, c copilotAutoCall) {
		if c.path == "/model/fusion" {
			plans++
			fusionTestPlan(w, copilot.HydraFusion, "solo", "solver")
			return
		}
		inferences++
		if c.path != copilot.Responses || c.body.Get("model").String() != "solver" || c.header.Get("Copilot-Session-Token") != "plan-grant" {
			t.Errorf("unexpected tool route %s for %s", c.path, c.body.Get("model"))
		}
		if c.body.Get("parallel_tool_calls").Raw != "false" || len(c.body.Get("tools").Array()) != 2 {
			t.Error("tool continuation lost the client's sequential tool configuration")
		}
		input := c.body.Get("input").Array()
		if len(input) == 5 && input[4].Get("call_id").String() == "call_fixture_2" {
			if input[2].Get("output").String() != "blue" || input[3].Get("call_id").String() != "call_fixture_2" || input[4].Get("output").String() != "amber" {
				t.Errorf("wrong history after answering the replayed tool: %s", c.body.Get("input"))
			}
			fusionResponsesText(w, "done", "solver", "blue amber")
			return
		}
		name, arguments := "read_first", "{}"
		callID := fmt.Sprintf("call_fixture_%d", inferences)
		if inferences > 1 {
			if len(input) != 3 || input[0].Get("role").String() != "user" ||
				input[1].Get("type").String() != "function_call" || input[1].Get("call_id").String() != "call_fixture_1" ||
				input[2].Get("type").String() != "function_call_output" || input[2].Get("call_id").String() != "call_fixture_1" ||
				input[2].Get("output").String() != "blue" {
				t.Errorf("continuation did not contain just the first call and its result: %s", c.body.Get("input"))
			}
			// A fresh inference can return the same action with new item and call IDs.
			name, arguments = "read_next", `{"label":"blue"}`
		}
		fmt.Fprintf(w, `{"id":"resp_fixture_%d","object":"response","model":"solver","status":"completed","output":[{"type":"function_call","id":"fc_fixture_%d","call_id":%q,"name":%q,"arguments":%q,"status":"completed"}]}`, inferences, inferences, callID, name, arguments)
	}, fusionTestEndpoints(copilot.Responses, copilot.Responses, copilot.Messages))
	auth := h.addAccount("tools")
	doc := ojson.NewDocString(`{"model":"copilot/fusion-high","stream":false,"parallel_tool_calls":false,"messages":[{"role":"user","content":"Read the first label, then look it up."}],"tools":[{"type":"function","function":{"name":"read_first","parameters":{"type":"object","properties":{}}}},{"type":"function","function":{"name":"read_next","parameters":{"type":"object","properties":{"label":{"type":"string"}},"required":["label"]}}}]}`)
	const path = "/v1/chat/completions"
	first := h.request(path, auth, "caller", "tool-session", "", doc.Bytes())
	message := ojson.GetBytesNoCopy(first.Body.Bytes(), "choices.0.message")
	if first.Code != http.StatusOK || message.Get("tool_calls.0.id").String() != "call_fixture_1" || message.Get("tool_calls.0.function.name").String() != "read_first" {
		t.Fatalf("first tool response: HTTP %d %s", first.Code, first.Body)
	}
	_ = doc.SetRaw("messages.-1", message.Raw)
	_ = doc.SetRaw("messages.-1", `{"role":"tool","tool_call_id":"call_fixture_1","content":"blue"}`)
	result := doc.Bytes()
	var firstReply []byte
	var replayedMessage ojson.Result
	for range 2 {
		out := h.request(path, auth, "caller", "tool-session", "retry-first-result", result)
		calls := ojson.GetBytesNoCopy(out.Body.Bytes(), "choices.0.message.tool_calls").Array()
		if out.Code != http.StatusOK || len(calls) != 1 || calls[0].Get("function.name").String() != "read_next" ||
			calls[0].Get("function.arguments").String() != `{"label":"blue"}` || calls[0].Get("id").String() != "call_fixture_2" {
			t.Fatalf("retrying the first result: HTTP %d %s", out.Code, out.Body)
		}
		if firstReply == nil {
			firstReply = bytes.Clone(out.Body.Bytes())
		} else if !bytes.Equal(firstReply, out.Body.Bytes()) {
			t.Fatal("retry changed the public response")
		}
		replayedMessage = ojson.GetBytesNoCopy(out.Body.Bytes(), "choices.0.message")
	}
	if plans != 1 || inferences != 2 {
		t.Fatalf("plans=%d, inferences=%d", plans, inferences)
	}
	_ = doc.SetRaw("messages.-1", replayedMessage.Raw)
	_ = doc.Set("messages.-1", map[string]string{"role": "tool", "tool_call_id": replayedMessage.Get("tool_calls.0.id").String(), "content": "amber"})
	// A new result is a different request even if the client reuses its key.
	final := h.request(path, auth, "caller", "tool-session", "retry-first-result", doc.Bytes())
	if final.Code != http.StatusOK || ojson.GetBytesNoCopy(final.Body.Bytes(), "choices.0.message.content").String() != "blue amber" || plans != 1 || inferences != 3 {
		t.Fatalf("answering the replayed call: HTTP %d %s, plans=%d inferences=%d", final.Code, final.Body, plans, inferences)
	}
}

func TestCopilotFusionToolResultStreamRetry(t *testing.T) {
	var plans, inferences int
	h := newCopilotAutoHarness(t, func(w http.ResponseWriter, c copilotAutoCall) {
		if c.path == "/model/fusion" {
			plans++
			fusionTestPlan(w, copilot.HydraFusionMax, "cascade", "solver", "reviewer", "editor")
			return
		}
		inferences++
		switch inferences {
		case 1:
			fmt.Fprint(w, `{"id":"msg_first","type":"message","role":"assistant","content":[{"type":"tool_use","id":"call_1","name":"lookup","input":{}}],"stop_reason":"tool_use"}`)
		case 2:
			writeFusionDraftTool(t, w, copilot.Messages, true)
		case 3:
			blocks := c.body.Get(`messages.#(content.0.type=="thinking").content`)
			if c.path != copilot.Messages || c.header.Get("Copilot-Session-Token") != "plan-grant" ||
				blocks.Get("0.signature").String() != "private-reasoning" || blocks.Get("1.text").String() != "provisional-answer" ||
				blocks.Get("2.id").String() != "call_draft" || !strings.Contains(c.body.Raw, "second-result") {
				t.Errorf("lost the private draft history after replay: %s", c.body.Raw)
			}
			writeCopilotAutoInference(w, c)
		case 4:
			fusionChatReply(w, c, `{"score":4,"rationale":"Complete"}`, "")
		default:
			t.Errorf("unexpected inference %d", inferences)
		}
	}, fusionTestEndpoints(copilot.Messages, copilot.Chat, copilot.Chat))
	auth := h.addAccount("tools")
	doc := fusionConversation(copilot.FusionMaxModel, false)
	run := func() (int, string) {
		out := h.request("/v1/chat/completions", auth, "caller", "max-tools", "", doc.Bytes())
		return out.Code, out.Body.String()
	}
	status, first := run()
	if status != http.StatusOK || ojson.Get(first, "choices.0.message.tool_calls.0.id").String() != "call_1" {
		t.Fatalf("initial call: HTTP %d %s", status, first)
	}
	_ = doc.SetRaw("messages.-1", ojson.Get(first, "choices.0.message").Raw)
	_ = doc.SetRaw("messages.-1", `{"role":"tool","tool_call_id":"call_1","content":"blue"}`)
	_ = doc.Set("stream", true)
	status, frames := run()
	if status != http.StatusOK || !strings.Contains(frames, "call_draft") || !strings.Contains(frames, "data: [DONE]") ||
		strings.Contains(frames, "private-reasoning") || strings.Contains(frames, "provisional-answer") {
		t.Fatalf("streamed tool: HTTP %d %s", status, frames)
	}
	status, replay := run()
	if status != http.StatusOK || replay != frames || plans != 1 || inferences != 2 {
		t.Fatalf("stream retry: HTTP %d, identical=%t, plans=%d inferences=%d", status, replay == frames, plans, inferences)
	}
	_ = doc.Set("stream", false)
	_ = doc.SetRaw("messages.-1", `{"role":"assistant","tool_calls":[{"id":"call_draft","type":"function","function":{"name":"lookup","arguments":"{\"key\":\"client-key\"}"}}]}`)
	_ = doc.SetRaw("messages.-1", `{"role":"tool","tool_call_id":"call_draft","content":"second-result"}`)
	status, final := run()
	if status != http.StatusOK || ojson.Get(final, "choices.0.message.content").String() != "ok" || plans != 1 || inferences != 4 {
		t.Fatalf("latest tool result: HTTP %d %s, plans=%d inferences=%d", status, final, plans, inferences)
	}
}

func TestCopilotFusionRetryAfterFailedToolResult(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprint("stream=", stream), func(t *testing.T) {
			var inferences int
			h := newCopilotAutoHarness(t, func(w http.ResponseWriter, c copilotAutoCall) {
				if c.path == "/model/fusion" {
					fusionTestPlan(w, copilot.HydraFusion, "solo", "solver")
					return
				}
				inferences++
				if inferences == 2 {
					http.Error(w, "upstream rejected this attempt", http.StatusBadRequest)
					return
				}
				fusionChatReply(w, c, "", fmt.Sprintf("call_%d", inferences))
			}, fusionTestCatalog)
			auth := h.addAccount("retry")
			doc := fusionConversation(copilot.FusionHighModel, false)
			run := func() (int, string) {
				out := h.request("/v1/chat/completions", auth, "caller", "retry", "same-key", doc.Bytes())
				return out.Code, out.Body.String()
			}
			status, first := run()
			if status != http.StatusOK || ojson.Get(first, "choices.0.message.tool_calls.0.id").String() != "call_1" {
				t.Fatalf("initial tool: HTTP %d %s", status, first)
			}
			_ = doc.Set("stream", stream)
			_ = doc.SetRaw("messages.-1", ojson.Get(first, "choices.0.message").Raw)
			_ = doc.SetRaw("messages.-1", `{"role":"tool","tool_call_id":"call_1","content":"blue"}`)
			if status, _ = run(); status != http.StatusBadRequest {
				t.Fatalf("first result submission: HTTP %d", status)
			}
			status, second := run()
			if status != http.StatusOK || !strings.Contains(second, "call_3") {
				t.Fatalf("retry after failure: HTTP %d %s", status, second)
			}
			if status, replay := run(); status != http.StatusOK || replay != second || inferences != 3 {
				t.Fatalf("retry after success: HTTP %d, identical=%t, inferences=%d", status, replay == second, inferences)
			}
		})
	}
}

func TestCopilotFusionAnsweredToolBatches(t *testing.T) {
	for _, tc := range []struct {
		name           string
		gemini, stream bool
		resultIDField  string
		issued         []string
	}{
		{"chat older batch", false, false, "", []string{"call_a", "call_b", "call_a"}},
		{"chat older batch streamed", false, true, "", []string{"call_a", "call_b", "call_a"}},
		{"gemini immediate", true, false, "id", []string{"call_a", "call_a"}},
		{"gemini alias", true, true, "callId", []string{"call_a", "call_a"}},
		{"gemini name only", true, false, "", []string{"call_a", "call_b", "call_a"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var plans, calls int
			h := newCopilotAutoHarness(t, func(w http.ResponseWriter, c copilotAutoCall) {
				if c.path == "/model/fusion" {
					plans++
					fusionTestPlan(w, copilot.HydraFusion, "solo", "solver")
					return
				}
				id := tc.issued[calls%len(tc.issued)]
				calls++
				fusionChatReply(w, c, "", id)
			}, fusionTestCatalog)
			// Exercise a new turn immediately after the expected upstream 502.
			h.cfg.DisableCooling = true
			h.manager.SetConfig(h.cfg)
			auth := h.addAccount("tools")
			path := "/v1/chat/completions"
			doc := fusionConversation(copilot.FusionHighModel, false)
			if tc.gemini {
				path = "/v1beta/models/copilot/fusion-high:generateContent"
				doc = ojson.NewDocString(`{"contents":[{"role":"user","parts":[{"text":"Read two values"}]}],"tools":[{"functionDeclarations":[{"name":"lookup","parameters":{"type":"OBJECT","properties":{}}}]}]}`)
			}
			for i, id := range tc.issued {
				last := i == len(tc.issued)-1
				if last && tc.stream {
					if tc.gemini {
						path = "/v1beta/models/copilot/fusion-high:streamGenerateContent?alt=sse"
					} else {
						_ = doc.Set("stream", true)
					}
				}
				out := h.request(path, auth, "caller", "same-session", "", doc.Bytes())
				if last {
					if out.Code != http.StatusBadGateway || !strings.Contains(out.Body.String(), "repeated an answered tool") || strings.Contains(out.Body.String(), id) {
						t.Fatalf("duplicate was not stopped: HTTP %d %s", out.Code, out.Body)
					}
					break
				}
				if out.Code != http.StatusOK || !strings.Contains(out.Body.String(), id) {
					t.Fatalf("tool call %d: HTTP %d %s", i, out.Code, out.Body)
				}
				if tc.gemini {
					_ = doc.SetRaw("contents.-1", ojson.GetBytesNoCopy(out.Body.Bytes(), "candidates.0.content").Raw)
					result := ojson.NewDocString(`{"role":"user","parts":[{"functionResponse":{"name":"lookup","response":{"result":"done"}}}]}`)
					if tc.resultIDField != "" {
						_ = result.Set("parts.0.functionResponse."+tc.resultIDField, id)
					}
					_ = doc.SetRawBytes("contents.-1", result.Bytes())
				} else {
					_ = doc.SetRaw("messages.-1", ojson.GetBytesNoCopy(out.Body.Bytes(), "choices.0.message").Raw)
					_ = doc.Set("messages.-1", map[string]string{"role": "tool", "tool_call_id": id, "content": "done"})
				}
			}
			if plans != 1 || calls != len(tc.issued) {
				t.Fatalf("plans=%d inferences=%d", plans, calls)
			}
			// A new user turn can legitimately receive an ID used in the previous turn.
			next := fusionConversation(copilot.FusionHighModel, false)
			_ = next.Set("messages.4.content", "A different task")
			out := h.request("/v1/chat/completions", auth, "caller", "same-session", "", next.Bytes())
			if out.Code != http.StatusOK || plans != 2 || !strings.Contains(out.Body.String(), tc.issued[0]) {
				t.Fatalf("tool ID leaked into a new turn: HTTP %d, plans=%d", out.Code, plans)
			}
		})
	}
}

func TestCopilotFusionDraftToolPrivateReplay(t *testing.T) {
	const reasoning = "private-reasoning"
	const prose = "provisional-answer"
	const callID = "call_draft"
	for _, endpoint := range []string{copilot.Responses, copilot.Chat, copilot.Messages} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", strings.TrimPrefix(endpoint, "/"), stream), func(t *testing.T) {
				var order []string
				h := newCopilotAutoHarness(t, func(w http.ResponseWriter, c copilotAutoCall) {
					order = append(order, c.path)
					switch len(order) {
					case 1:
						fusionTestPlan(w, copilot.HydraFusion, "cascade", "solver", "reviewer", "editor")
					case 2:
						writeFusionDraftTool(t, w, endpoint, stream)
					case 3:
						if c.body.Get("model").String() != "solver" || !strings.Contains(c.body.Raw, reasoning) || !strings.Contains(c.body.Raw, prose) || !strings.Contains(c.body.Raw, "client-result") || c.header.Get("Copilot-Session-Token") != "plan-grant" {
							t.Errorf("draft continuation lost its native history or grant: %s", c.body.Raw)
						}
						if endpoint == copilot.Messages {
							blocks := c.body.Get(`messages.#(content.0.type=="thinking").content`)
							if blocks.Get("0.thinking").String() != "reason" || blocks.Get("0.signature").String() != reasoning || blocks.Get("1.text").String() != prose || blocks.Get("2.input.key").String() != "client-key" {
								t.Errorf("incorrect Messages replay blocks: %s", blocks.Raw)
							}
						}
						writeCopilotAutoInference(w, c)
					case 4:
						if strings.Contains(c.body.Raw, reasoning) || strings.Contains(c.body.Raw, prose) {
							t.Error("private tool history leaked into the judge")
						}
						fusionChatReply(w, c, `{"score":4,"rationale":"Complete"}`, "")
					default:
						t.Errorf("unexpected upstream request %s", c.path)
					}
				}, func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == "/models" {
						models := ojson.NewDocString(fusionModelsFixture)
						_ = models.Set("data.0.supported_endpoints.0", endpoint)
						if endpoint == copilot.Messages {
							_ = models.Set("data.0.capabilities.supports.adaptive_thinking", true)
						}
						_, _ = w.Write(models.Bytes())
						return
					}
					fusionTestCatalog(w, r)
				})
				auth := h.addAccount("draft")
				doc := fusionConversation(copilot.FusionHighModel, stream)
				run := func() (int, string) {
					out := h.request("/v1/chat/completions", auth, "caller", "draft-tools", "", doc.Bytes())
					return out.Code, out.Body.String()
				}
				status, body := run()
				if status != http.StatusOK || !strings.Contains(body, callID) || strings.Contains(body, reasoning) || strings.Contains(body, prose) {
					t.Fatalf("public tool response: HTTP %d %s", status, body)
				}
				_ = doc.Set("stream", false)
				_ = doc.SetRaw("messages.-1", `{"role":"assistant","tool_calls":[{"id":"call_draft","type":"function","function":{"name":"lookup","arguments":"{\"key\":\"client-key\"}"}}]}`)
				_ = doc.SetRaw("messages.-1", `{"role":"tool","tool_call_id":"call_draft","content":"client-result"}`)
				status, body = run()
				if status != http.StatusOK || ojson.Get(body, "choices.0.message.content").String() != "ok" || !slices.Equal(order, []string{"/model/fusion", endpoint, endpoint, copilot.Chat}) {
					t.Fatalf("continuation HTTP %d %s; upstream %v", status, body, order)
				}
				if status, retried := run(); status != http.StatusOK || retried != body || len(order) != 4 {
					t.Fatalf("draft continuation retry: HTTP %d, identical=%t, upstream %v", status, retried == body, order)
				}
			})
		}
	}
}

func TestCopilotFusionPreviousResponseDraftReplay(t *testing.T) {
	for _, kind := range []string{"function_call", "custom_tool_call"} {
		t.Run(kind, func(t *testing.T) {
			const secret = "encrypted-draft-state"
			var calls int
			h := newCopilotAutoHarness(t, func(w http.ResponseWriter, c copilotAutoCall) {
				calls++
				switch calls {
				case 1:
					fusionTestPlan(w, copilot.HydraFusion, "cascade", "solver", "reviewer", "editor")
				case 2:
					reply := ojson.NewDocString(`{"id":"resp_draft","object":"response","status":"completed","output":[{"type":"reasoning","summary":[]},{"type":"function_call","id":"fc_1","call_id":"call_1","name":"lookup","status":"completed"}]}`)
					_ = reply.Set("output.0.encrypted_content", secret)
					_ = reply.Set("output.1.type", kind)
					if kind == "custom_tool_call" {
						_ = reply.Set("output.1.input", "unquoted text")
					} else {
						_ = reply.Set("output.1.arguments", "{}")
					}
					_, _ = w.Write(reply.Bytes())
				case 3:
					items := c.body.Get("input").Array()
					if len(items) != 4 || items[1].Get("encrypted_content").String() != secret || items[2].Get("type").String() != kind || items[3].Get("output").String() != "client-result" {
						t.Errorf("incomplete draft history: %s", c.body.Get("input").Raw)
					}
					writeCopilotAutoInference(w, c)
				case 4:
					if strings.Contains(c.body.Raw, secret) {
						t.Error("judge received private draft history")
					}
					fusionChatReply(w, c, `{"score":4,"rationale":"Complete"}`, "")
				case 5:
					fusionTestPlan(w, copilot.HydraFusion, "solo", "solver")
				case 6:
					if strings.Contains(c.body.Raw, secret) || !strings.Contains(c.body.Raw, "client-result") {
						t.Errorf("new user turn did not receive the public transcript: %s", c.body.Get("input").Raw)
					}
					writeCopilotAutoInference(w, c)
				default:
					t.Errorf("unexpected upstream call %d", calls)
				}
			}, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/models" {
					models := ojson.NewDocString(fusionModelsFixture)
					_ = models.Set("data.0.supported_endpoints.0", copilot.Responses)
					_, _ = w.Write(models.Bytes())
					return
				}
				fusionTestCatalog(w, r)
			})
			auth := h.addAccount("responses")
			doc := ojson.NewDocString(`{"model":"copilot/fusion-high","input":[{"role":"user","content":"Read a value"}]}`)
			for turn := 0; turn < 3; turn++ {
				out := h.request("/v1/responses", auth, "caller", "draft-history", "", doc.Bytes())
				if out.Code != http.StatusOK || strings.Contains(out.Body.String(), secret) {
					t.Fatalf("turn %d: HTTP %d, %s", turn, out.Code, out.Body)
				}
				reply := ojson.ParseBytes(out.Body.Bytes())
				_ = doc.Set("previous_response_id", reply.Get("id").String())
				if turn == 0 {
					if reply.Get("output.#").Int() != 1 || reply.Get("output.0.type").String() != kind {
						t.Fatalf("unexpected public tool batch: %s", out.Body)
					}
					_ = doc.Set("input", []map[string]string{{"type": kind + "_output", "call_id": reply.Get("output.0.call_id").String(), "output": "client-result"}})
				} else {
					_ = doc.SetRaw("input", `[{"role":"user","content":"New user turn"}]`)
				}
			}
			if calls != 6 {
				t.Fatalf("got %d upstream calls, want 6", calls)
			}
		})
	}
}

func writeFusionDraftTool(t *testing.T, w http.ResponseWriter, endpoint string, stream bool) {
	t.Helper()
	const chat = `{"id":"chat","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"provisional-answer","reasoning_content":"private-reasoning","tool_calls":[{"index":0,"id":"call_draft","type":"function","function":{"name":"lookup","arguments":"{\"key\":\"client-key\"}"}}]},"finish_reason":"tool_calls"}]}`
	const responses = `{"id":"resp_draft","object":"response","status":"completed","output":[{"type":"reasoning","id":"rs","encrypted_content":"private-reasoning","summary":[]},{"type":"message","id":"msg","role":"assistant","content":[{"type":"output_text","text":"provisional-answer"}]},{"type":"function_call","id":"fc_draft","call_id":"call_draft","name":"lookup","arguments":"{\"key\":\"client-key\"}","status":"completed"}]}`
	const messages = `{"id":"msg_draft","type":"message","role":"assistant","content":[{"type":"thinking","thinking":"reason","signature":"private-reasoning"},{"type":"text","text":"provisional-answer"},{"type":"tool_use","id":"call_draft","name":"lookup","input":{"key":"client-key"}}],"stop_reason":"tool_use"}`
	raw := map[string]string{copilot.Chat: chat, copilot.Responses: responses, copilot.Messages: messages}[endpoint]
	if !stream {
		fmt.Fprint(w, raw)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	switch endpoint {
	case copilot.Chat:
		doc := ojson.NewDocString(raw)
		_ = doc.Set("object", "chat.completion.chunk")
		_ = doc.SetRaw("choices.0.delta", doc.Get("choices.0.message").Raw)
		_ = doc.Delete("choices.0.message")
		fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", doc.Bytes())
	case copilot.Responses:
		fmt.Fprint(w, "data: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_draft\",\"output\":[]}}\n\n")
		for i, item := range ojson.Get(raw, "output").Array() {
			for _, typ := range []string{"response.output_item.added", "response.output_item.done"} {
				fmt.Fprintf(w, "data: {\"type\":%q,\"output_index\":%d,\"item\":%s}\n\n", typ, i, item.Raw)
			}
		}
		// Some upstreams supply complete items only in output_item.done.
		fmt.Fprint(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_draft\",\"status\":\"completed\",\"output\":[]}}\n\n")
	case copilot.Messages:
		for _, event := range []string{
			`{"type":"message_start","message":{"id":"msg_draft","type":"message","role":"assistant","content":[]}}`,
			`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"rea","signature":""}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"son"}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"private-"}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"reasoning"}}`,
			`{"type":"content_block_stop","index":0}`,
			`{"type":"content_block_start","index":1,"content_block":{"type":"text","text":"provisional-"}}`,
			`{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"answer"}}`,
			`{"type":"content_block_stop","index":1}`,
			`{"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"call_draft","name":"lookup","input":{}}}`,
			`{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{\"key\":"}}`,
			`{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"\"client-key\"}"}}`,
			`{"type":"content_block_stop","index":2}`,
			`{"type":"message_delta","delta":{"stop_reason":"tool_use"}}`,
			`{"type":"message_stop"}`,
		} {
			fmt.Fprintf(w, "data: %s\n\n", event)
		}
	}
}
