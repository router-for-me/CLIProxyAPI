package test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	runtimeexecutor "github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	_ "github.com/router-for-me/CLIProxyAPI/v8/internal/translator"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	openaihandlers "github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers/openai"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

type responsesContinuationTransport struct {
	transport http.RoundTripper
}

func (p responsesContinuationTransport) RoundTripperFor(*coreauth.Auth) http.RoundTripper {
	return p.transport
}

func TestResponsesHTTPContinuationAfterAffinityLossRequiresFullReplay(t *testing.T) {
	const (
		sessionID        = "fixture-continuation-session"
		alias            = "fixture-codex-claude"
		codexModel       = "gpt-5.4"
		claudeModel      = "claude-opus-5-5"
		codexKey         = "fixture-codex-key"
		claudeKey        = "fixture-claude-key"
		priorResponseID  = "resp_fixture_prior"
		claudeResponseID = "msg_fixture_claude"
		priorUser        = "fixture-prior-user"
		priorAssistant   = "fixture-prior-assistant"
		delta            = "fixture-delta"
	)
	type claudeRequest struct {
		messages                                                int
		modelMatched, priorUser, priorAssistant, delta, pointer bool
	}

	hasMessage := func(message ojson.Result, role, text string) bool {
		if message.Get("role").String() != role {
			return false
		}
		content := message.Get("content")
		if content.Type == ojson.String {
			return content.String() == text
		}
		for _, block := range content.Array() {
			if block.Get("type").String() == "text" && block.Get("text").String() == text {
				return true
			}
		}
		return false
	}

	var codexCalls, claudeCalls atomic.Int32
	var lastClaude atomic.Pointer[claudeRequest]
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		payload, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error("could not read the fixture upstream request")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		request := ojson.NewDoc(payload)
		switch r.URL.Path {
		case "/responses":
			codexCalls.Add(1)
			if request.Get("model").String() != codexModel || request.Get("input.0.content.0.text").String() != priorUser {
				t.Error("initial Codex request did not carry the fixture model and prior user item")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			_, _ = fmt.Fprintf(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":%q,\"status\":\"completed\",\"output\":[{\"type\":\"message\",\"id\":\"msg_fixture_prior\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":%q}]}],\"usage\":{\"input_tokens\":1,\"output_tokens\":1,\"total_tokens\":2}}}\n\n",
				priorResponseID, priorAssistant)
		case "/v1/messages":
			messages := request.Get("messages").Array()
			capture := &claudeRequest{
				messages:     len(messages),
				modelMatched: request.Get("model").String() == claudeModel,
				pointer:      request.Get("previous_response_id").Exists(),
			}
			if len(messages) > 0 {
				capture.delta = hasMessage(messages[len(messages)-1], "user", delta)
			}
			if len(messages) == 3 {
				capture.priorUser = hasMessage(messages[0], "user", priorUser)
				capture.priorAssistant = hasMessage(messages[1], "assistant", priorAssistant)
			}
			lastClaude.Store(capture)
			claudeCalls.Add(1)
			_, _ = fmt.Fprintf(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":%q,\"type\":\"message\",\"model\":%q,\"role\":\"assistant\",\"content\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":0}}}\n\n", claudeResponseID, claudeModel)
			_, _ = io.WriteString(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":1}}\n\n"+
				"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
		default:
			t.Error("unexpected fixture upstream endpoint")
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(provider.Close)

	// Keep both executors on the fixture transport even if request routing regresses.
	dialer := &net.Dialer{}
	transport := &http.Transport{DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
		if address != provider.Listener.Addr().String() {
			return nil, errors.New("only the loopback fixture upstream is allowed")
		}
		return dialer.DialContext(ctx, network, address)
	}}
	t.Cleanup(transport.CloseIdleConnections)

	cfg := &config.Config{
		Routing:   config.RoutingConfig{SessionAffinity: true},
		CodexKey:  []config.CodexKey{{APIKey: codexKey, BaseURL: provider.URL, Models: []config.CodexModel{{Name: codexModel, Alias: alias}}}},
		ClaudeKey: []config.ClaudeKey{{APIKey: claudeKey, BaseURL: provider.URL, Models: []config.ClaudeModel{{Name: claudeModel, Alias: alias}}}},
	}
	codexAuth := &coreauth.Auth{
		ID: "fixture-http-continuation-codex", Provider: "codex", Status: coreauth.StatusActive,
		Attributes: map[string]string{"api_key": codexKey, "base_url": provider.URL, "priority": "10"},
	}
	claudeAuth := &coreauth.Auth{
		ID: "fixture-http-continuation-claude", Provider: "claude", Status: coreauth.StatusActive,
		Attributes: map[string]string{"api_key": claudeKey, "base_url": provider.URL},
	}
	reg := registry.GetGlobalRegistry()
	for _, auth := range []*coreauth.Auth{codexAuth, claudeAuth} {
		reg.RegisterClient(auth.ID, auth.Provider, []*registry.ModelInfo{{ID: alias}})
		t.Cleanup(func() { reg.UnregisterClient(auth.ID) })
	}

	prevGinMode := gin.Mode()
	gin.SetMode(gin.TestMode)
	t.Cleanup(func() { gin.SetMode(prevGinMode) })
	newRouter := func(t *testing.T, auths ...*coreauth.Auth) (*gin.Engine, *coreauth.SessionAffinitySelector) {
		t.Helper()
		affinity := coreauth.NewSessionAffinitySelector(nil)
		t.Cleanup(affinity.Stop)
		manager := coreauth.NewManager(nil, affinity, nil)
		manager.SetConfig(cfg)
		manager.SetRetryConfig(0, 0, 0)
		manager.SetRoundTripperProvider(responsesContinuationTransport{transport: transport})
		manager.RegisterExecutor(runtimeexecutor.NewCodexExecutor(cfg))
		manager.RegisterExecutor(runtimeexecutor.NewClaudeExecutor(cfg))
		for _, auth := range auths {
			if _, err := manager.Register(context.Background(), auth.Clone()); err != nil {
				t.Fatal("could not register the fixture credential")
			}
		}
		router := gin.New()
		handler := openaihandlers.NewOpenAIResponsesAPIHandler(handlers.NewBaseAPIHandlers(&cfg.SDKConfig, manager))
		router.POST("/v1/responses", handler.Responses)
		return router, affinity
	}
	post := func(router *gin.Engine, payload string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(payload))
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("X-Session-ID", sessionID)
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, request)
		return recorder
	}
	completed := func(recorder *httptest.ResponseRecorder, responseID string) bool {
		if ojson.GetBytesNoCopy(recorder.Body.Bytes(), "id").String() == responseID {
			return true
		}
		for _, line := range strings.Split(recorder.Body.String(), "\n") {
			if payload, ok := strings.CutPrefix(line, "data: "); ok {
				event := ojson.NewDocString(payload)
				if event.Get("type").String() == "response.completed" && event.Get("response.id").String() == responseID {
					return true
				}
			}
		}
		return false
	}
	claudeCompletedWithReplay := func(recorder *httptest.ResponseRecorder, calls int32) bool {
		receipt := lastClaude.Load()
		return calls == 1 && receipt != nil && receipt.modelMatched && receipt.messages == 3 &&
			receipt.priorUser && receipt.priorAssistant && receipt.delta && !receipt.pointer &&
			recorder.Code == http.StatusOK && completed(recorder, claudeResponseID)
	}

	original, affinity := newRouter(t, codexAuth, claudeAuth)
	userItem := fmt.Sprintf(`{"type":"message","role":"user","content":[{"type":"input_text","text":%q}]}`, priorUser)
	assistantItem := fmt.Sprintf(`{"type":"message","role":"assistant","content":[{"type":"output_text","text":%q}]}`, priorAssistant)
	deltaItem := fmt.Sprintf(`{"type":"message","role":"user","content":[{"type":"input_text","text":%q}]}`, delta)
	first := post(original, fmt.Sprintf(`{"model":%q,"stream":true,"input":[%s]}`, alias, userItem))
	if first.Code != http.StatusOK || !completed(first, priorResponseID) || codexCalls.Load() != 1 || claudeCalls.Load() != 0 {
		t.Fatalf("initial Codex turn did not complete (HTTP %d, Codex calls %d, Claude calls %d)", first.Code, codexCalls.Load(), claudeCalls.Load())
	}
	if owner, state := affinity.LookupAffinity("mixed", alias, sessionID); state != "bound" || owner != codexAuth.ID {
		t.Fatalf("initial turn did not bind the explicit session to Codex (state %s)", state)
	}

	// A fresh manager models process restart with only the Claude pool member healthy.
	for _, stream := range []bool{true, false} {
		t.Run(fmt.Sprintf("pointer_only/stream_%t", stream), func(t *testing.T) {
			restarted, fresh := newRouter(t, claudeAuth)
			if _, state := fresh.LookupAffinity("mixed", alias, sessionID); state != "unbound" {
				t.Fatalf("fresh manager has an unexpected session binding (state %s)", state)
			}
			before := claudeCalls.Load()
			response := post(restarted, fmt.Sprintf(`{"model":%q,"stream":%t,"previous_response_id":%q,"input":[%s]}`, alias, stream, priorResponseID, deltaItem))
			calls := claudeCalls.Load() - before
			errorBody := ojson.NewDoc(response.Body.Bytes())
			if response.Code != http.StatusBadRequest || errorBody.Get("error.code").String() != "full_replay_required" || codexCalls.Load() != 1 || calls != 0 {
				t.Fatalf("want full_replay_required HTTP 400 before provider invocation (HTTP %d, error code %q, Codex calls %d, Claude calls %d)",
					response.Code, errorBody.Get("error.code").String(), codexCalls.Load(), calls)
			}
		})
	}

	for _, stream := range []bool{true, false} {
		t.Run(fmt.Sprintf("complete_history/stream_%t", stream), func(t *testing.T) {
			restarted, _ := newRouter(t, claudeAuth)
			before := claudeCalls.Load()
			response := post(restarted, fmt.Sprintf(`{"model":%q,"stream":%t,"input":[%s,%s,%s]}`, alias, stream, userItem, assistantItem, deltaItem))
			calls := claudeCalls.Load() - before
			if !claudeCompletedWithReplay(response, calls) || codexCalls.Load() != 1 {
				t.Fatalf("same-alias full replay did not complete through Claude with all three items (HTTP %d, Codex calls %d, Claude calls %d, completed %t, request %+v)",
					response.Code, codexCalls.Load(), calls, completed(response, claudeResponseID), lastClaude.Load())
			}
		})
	}
}
