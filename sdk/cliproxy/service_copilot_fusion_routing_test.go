package cliproxy

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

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

func TestCopilotStandardRoutingCredentialFailover(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusPaymentRequired, http.StatusForbidden, http.StatusTooManyRequests, http.StatusBadRequest} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("status=%d/stream=%t", status, stream), func(t *testing.T) {
				var calls []string
				h := newCopilotAutoHarness(t, func(w http.ResponseWriter, c copilotAutoCall) {
					owner := strings.TrimPrefix(c.header.Get("Authorization"), "Bearer cpa-test-")
					calls = append(calls, owner+c.path)
					if c.path == "/auto" {
						if owner == "a" {
							w.WriteHeader(status)
							return
						}
						fmt.Fprint(w, copilotAutoSelection(autoChatModel, copilot.Chat, "grant-b", time.Now().Add(time.Hour), ""))
						return
					}
					fusionChatReply(w, c, "selected account", "")
				})
				h.addAccount("a")
				h.addAccount("b")
				h.manager.SetSelector(&coreauth.FillFirstSelector{})
				out := h.request("/v1/chat/completions", "", "caller", "standard", "", fusionConversation(copilot.FusionStandardModel, stream).Bytes())
				wantCode, wantCalls := http.StatusOK, []string{"a/auto", "b/auto", "b/chat/completions"}
				if status == http.StatusBadRequest {
					wantCode, wantCalls = status, []string{"a/auto"}
				}
				if out.Code != wantCode || !slices.Equal(calls, wantCalls) {
					t.Fatalf("HTTP %d %s, calls=%v; want HTTP %d, calls=%v", out.Code, out.Body, calls, wantCode, wantCalls)
				}
				if wantCode == http.StatusOK && fusionChatAnswer(t, out, stream) != "selected account" {
					t.Fatalf("missing selected account response: %s", out.Body)
				}
			})
		}
	}
}

func TestCopilotFusionPlanAccountOnRateLimit(t *testing.T) {
	for _, tc := range []struct {
		pattern, rateLimitedModel, verdict, wantAnswer string
		wantCalls                                      []string
	}{
		{"solo", "solver", "", "b/editor", []string{"a/plan", "a/solver", "b/plan", "b/editor"}},
		{"cascade", "solver", `{"score":2,"rationale":"Needs an example"}`, "b/solver", []string{"a/plan", "a/solver", "b/plan", "b/editor", "b/reviewer", "b/solver"}},
		{"critique", "solver", fusionRevise, "b/solver", []string{"a/plan", "a/solver", "b/plan", "b/editor", "b/reviewer", "b/solver"}},
		{"cascade", "reviewer", "", "a/editor", []string{"a/plan", "a/solver", "a/reviewer", "a/editor"}},
		{"critique", "reviewer", "", "a/solver", []string{"a/plan", "a/solver", "a/reviewer"}},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/%s/stream=%t", tc.pattern, tc.rateLimitedModel, stream), func(t *testing.T) {
				var calls []string
				h := newCopilotAutoHarness(t, func(w http.ResponseWriter, c copilotAutoCall) {
					owner := strings.TrimPrefix(c.header.Get("Authorization"), "Bearer cpa-test-")
					token := "plan-grant-" + owner
					if c.path == "/model/fusion" {
						calls = append(calls, owner+"/plan")
						w.Header().Set("Copilot-Session-Token", token)
						firstModel, lastModel := "solver", "editor"
						if owner == "b" {
							firstModel, lastModel = "editor", "solver"
						}
						fusionTestPlan(w, copilot.HydraFusion, tc.pattern, firstModel, "reviewer", lastModel)
						return
					}
					model := c.body.Get("model").String()
					calls = append(calls, owner+"/"+model)
					if got := c.header.Get("Copilot-Session-Token"); got != token {
						t.Errorf("account %s ran %s with token %q, want %q", owner, model, got, token)
					}
					if owner == "a" && model == tc.rateLimitedModel {
						w.WriteHeader(http.StatusTooManyRequests)
						return
					}
					if model == "reviewer" {
						fusionChatReply(w, c, tc.verdict, "")
						return
					}
					fusionChatReply(w, c, owner+"/"+model, "")
				}, fusionTestCatalog)
				h.addAccount("a")
				h.addAccount("b")
				h.manager.SetSelector(&coreauth.FillFirstSelector{})
				h.manager.SetRetryConfig(0, 0, 2)
				out := h.request("/v1/chat/completions", "", "caller", "plan-owner", "", fusionConversation(copilot.FusionHighModel, stream).Bytes())
				if out.Code != http.StatusOK || !slices.Equal(calls, tc.wantCalls) {
					t.Fatalf("HTTP %d %s, calls=%v; want %v", out.Code, out.Body, calls, tc.wantCalls)
				}
				if got := fusionChatAnswer(t, out, stream); got != tc.wantAnswer {
					t.Errorf("answer = %q, want %q", got, tc.wantAnswer)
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
