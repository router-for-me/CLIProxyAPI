package cliproxy

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/copilot"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

func TestCopilotFusionRoutingCredentialFailover(t *testing.T) {
	for _, stream := range []bool{false, true} {
		for _, status := range []int{http.StatusTooManyRequests, http.StatusForbidden, http.StatusPaymentRequired, http.StatusUnauthorized} {
			t.Run(fmt.Sprintf("stream=%t/status=%d", stream, status), func(t *testing.T) {
				var plans, inferences []string
				h := newCopilotAutoHarness(t, func(w http.ResponseWriter, c copilotAutoCall) {
					owner := c.header.Get("Authorization")
					if c.path == "/model/fusion" {
						plans = append(plans, owner)
						if owner == "Bearer cpa-test-a" {
							w.WriteHeader(status)
							return
						}
						fusionTestPlan(w, copilot.HydraFusion, "solo", "solver")
						return
					}
					inferences = append(inferences, owner)
					fusionChatReply(w, c, "healthy account", "")
				}, fusionTestCatalog)
				h.addAccount("a")
				h.addAccount("b")
				h.manager.SetSelector(&coreauth.FillFirstSelector{})
				out := h.request("/v1/chat/completions", "", "caller", "routing-failover", "", fusionConversation(copilot.FusionHighModel, stream).Bytes())
				if out.Code != http.StatusOK || !strings.Contains(out.Body.String(), "healthy account") ||
					!slices.Equal(plans, []string{"Bearer cpa-test-a", "Bearer cpa-test-b"}) ||
					!slices.Equal(inferences, []string{"Bearer cpa-test-b"}) {
					t.Fatalf("HTTP %d %s, plans=%v, inferences=%v", out.Code, out.Body, plans, inferences)
				}
			})
		}
	}
}

func TestCopilotFusionLocalAliasContinuationOwner(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			var calls []copilotAutoCall
			h := newCopilotAutoHarness(t, func(w http.ResponseWriter, c copilotAutoCall) {
				calls = append(calls, c)
				if c.path == "/model/fusion" {
					fusionTestPlan(w, copilot.HydraFusion, "solo", "solver")
					return
				}
				if len(calls) == 2 {
					fusionChatReply(w, c, "", "alias-call")
				} else {
					fusionChatReply(w, c, "continued", "")
				}
			}, fusionTestCatalog)
			h.cfg.OAuthModelAlias = map[string][]config.OAuthModelAlias{copilot.Provider: {{Name: copilot.FusionHighModel, Alias: "fusion-alias", Fork: true}}}
			h.manager.SetOAuthModelAlias(h.cfg.OAuthModelAlias)
			h.addAccount("a")
			h.addAccount("b")
			h.manager.SetSelector(&coreauth.RoundRobinSelector{})
			doc := fusionConversation("fusion-alias", stream)
			first := h.request("/v1/chat/completions", "", "caller", "alias-tools", "", doc.Bytes())
			if first.Code != http.StatusOK || !strings.Contains(first.Body.String(), "alias-call") {
				t.Fatalf("initial HTTP %d %s", first.Code, first.Body)
			}
			_ = doc.SetRaw("messages.-1", `{"role":"assistant","tool_calls":[{"id":"alias-call","type":"function","function":{"name":"lookup","arguments":"{}"}}]}`)
			_ = doc.SetRaw("messages.-1", `{"role":"tool","tool_call_id":"alias-call","content":"result"}`)
			out := h.request("/v1/chat/completions", "", "caller", "alias-tools", "", doc.Bytes())
			if out.Code != http.StatusOK || !strings.Contains(out.Body.String(), "continued") || len(calls) != 3 || calls[1].header.Get("Authorization") != calls[2].header.Get("Authorization") {
				t.Fatalf("continuation HTTP %d %s, calls=%d", out.Code, out.Body, len(calls))
			}
		})
	}
}

func TestCopilotFusionItemReferenceContinuationOwner(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			var calls []copilotAutoCall
			h := newCopilotAutoHarness(t, func(w http.ResponseWriter, c copilotAutoCall) {
				calls = append(calls, c)
				if c.path == "/model/fusion" {
					fusionTestPlan(w, copilot.HydraFusion, "solo", "solver")
					return
				}
				if c.body.Get("stream").Bool() {
					response := httptest.NewRecorder()
					fusionResponsesText(response, fmt.Sprintf("owner_%d", len(calls)), "solver", "blue")
					w.Header().Set("Content-Type", "text/event-stream")
					fmt.Fprintf(w, "data: {\"type\":\"response.completed\",\"response\":%s}\n\n", response.Body.Bytes())
				} else {
					fusionResponsesText(w, fmt.Sprintf("owner_%d", len(calls)), "solver", "blue")
				}
			}, fusionTestEndpoints(copilot.Responses, copilot.Responses, copilot.Messages))
			h.addAccount("a")
			h.addAccount("b")
			h.manager.SetSelector(&coreauth.RoundRobinSelector{})
			doc := ojson.NewDocString(`{"model":"copilot/fusion-high","input":"Give one sample color."}`)
			_ = doc.Set("stream", stream)
			first := h.request("/v1/responses", "", "caller", "item-owner", "", doc.Bytes())
			const id = "msg_owner_2"
			if first.Code != http.StatusOK || !strings.Contains(first.Body.String(), id) {
				t.Fatalf("initial HTTP %d %s", first.Code, first.Body)
			}
			_ = doc.Set("input", []map[string]string{{"role": "user", "content": "Give one sample color."}, {"type": "item_reference", "id": id}, {"role": "user", "content": "Repeat the color."}})
			out := h.request("/v1/responses", "", "caller", "item-owner", "", doc.Bytes())
			if out.Code != http.StatusOK || len(calls) != 4 || calls[0].header.Get("Authorization") != calls[2].header.Get("Authorization") || calls[1].header.Get("Authorization") != calls[3].header.Get("Authorization") || calls[3].body.Get(`input.#(type=="item_reference")`).Exists() || !strings.Contains(calls[3].body.Get("input").Raw, "blue") {
				t.Fatalf("continuation HTTP %d %s, calls=%d", out.Code, out.Body, len(calls))
			}
			for _, tc := range []struct{ caller, session string }{{"other", "item-owner"}, {"caller", "other"}} {
				out = h.request("/v1/responses", "", tc.caller, tc.session, "", doc.Bytes())
				if out.Code != http.StatusBadRequest || len(calls) != 4 {
					t.Fatalf("foreign reference HTTP %d %s, calls=%d", out.Code, out.Body, len(calls))
				}
			}
		})
	}
}
