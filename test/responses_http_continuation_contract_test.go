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

// TestResponsesHTTPContinuationRequiresFullReplayOnNativeRoutes drives the real
// Responses handler and Claude executor. A pointer-only continuation must fail
// before any upstream call, since the native executor would drop
// previous_response_id, while a full replay reaches Claude with the complete
// history.
func TestResponsesHTTPContinuationRequiresFullReplayOnNativeRoutes(t *testing.T) {
	const (
		alias            = "fixture-claude-alias"
		claudeModel      = "claude-opus-5-5"
		claudeKey        = "fixture-claude-key"
		claudeResponseID = "msg_fixture_claude"
		priorUser        = "fixture-prior-user"
		priorAssistant   = "fixture-prior-assistant"
		delta            = "fixture-delta"
	)
	type claudeRequest struct {
		messages                                       int
		modelMatched, priorUser, priorAssistant, delta bool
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

	var upstreamCalls atomic.Int32
	var lastClaude atomic.Pointer[claudeRequest]
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls.Add(1)
		if r.URL.Path != "/v1/messages" {
			t.Error("unexpected fixture upstream endpoint")
			w.WriteHeader(http.StatusNotFound)
			return
		}
		payload, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error("could not read the fixture upstream request")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		request := ojson.NewDoc(payload)
		messages := request.Get("messages").Array()
		capture := &claudeRequest{
			messages:     len(messages),
			modelMatched: request.Get("model").String() == claudeModel,
		}
		if len(messages) == 3 {
			capture.priorUser = hasMessage(messages[0], "user", priorUser)
			capture.priorAssistant = hasMessage(messages[1], "assistant", priorAssistant)
			capture.delta = hasMessage(messages[2], "user", delta)
		}
		lastClaude.Store(capture)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintf(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":%q,\"type\":\"message\",\"model\":%q,\"role\":\"assistant\",\"content\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":0}}}\n\n", claudeResponseID, claudeModel)
		_, _ = io.WriteString(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":1}}\n\n"+
			"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	}))
	t.Cleanup(provider.Close)

	// Keep the executor on the fixture transport even if request routing regresses.
	dialer := &net.Dialer{}
	transport := &http.Transport{DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
		if address != provider.Listener.Addr().String() {
			return nil, errors.New("only the loopback fixture upstream is allowed")
		}
		return dialer.DialContext(ctx, network, address)
	}}
	t.Cleanup(transport.CloseIdleConnections)

	cfg := &config.Config{
		ClaudeKey: []config.ClaudeKey{{APIKey: claudeKey, BaseURL: provider.URL, Models: []config.ClaudeModel{{Name: claudeModel, Alias: alias}}}},
	}
	claudeAuth := &coreauth.Auth{
		ID: "fixture-http-continuation-claude", Provider: "claude", Status: coreauth.StatusActive,
		Attributes: map[string]string{"api_key": claudeKey, "base_url": provider.URL},
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(claudeAuth.ID, claudeAuth.Provider, []*registry.ModelInfo{{ID: alias}})
	t.Cleanup(func() { reg.UnregisterClient(claudeAuth.ID) })

	prevGinMode := gin.Mode()
	gin.SetMode(gin.TestMode)
	t.Cleanup(func() { gin.SetMode(prevGinMode) })
	manager := coreauth.NewManager(nil, nil, nil)
	manager.SetConfig(cfg)
	manager.SetRetryConfig(0, 0, 0)
	manager.SetRoundTripperProvider(responsesContinuationTransport{transport: transport})
	manager.RegisterExecutor(runtimeexecutor.NewClaudeExecutor(cfg))
	if _, err := manager.Register(context.Background(), claudeAuth.Clone()); err != nil {
		t.Fatal("could not register the fixture credential")
	}
	router := gin.New()
	router.POST("/v1/responses", openaihandlers.NewOpenAIResponsesAPIHandler(handlers.NewBaseAPIHandlers(&cfg.SDKConfig, manager)).Responses)

	post := func(payload string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(payload))
		request.Header.Set("Content-Type", "application/json")
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, request)
		return recorder
	}
	completed := func(recorder *httptest.ResponseRecorder) bool {
		if ojson.GetBytesNoCopy(recorder.Body.Bytes(), "id").String() == claudeResponseID {
			return true
		}
		for _, line := range strings.Split(recorder.Body.String(), "\n") {
			if payload, ok := strings.CutPrefix(line, "data: "); ok {
				event := ojson.NewDocString(payload)
				if event.Get("type").String() == "response.completed" && event.Get("response.id").String() == claudeResponseID {
					return true
				}
			}
		}
		return false
	}
	userItem := fmt.Sprintf(`{"type":"message","role":"user","content":[{"type":"input_text","text":%q}]}`, priorUser)
	assistantItem := fmt.Sprintf(`{"type":"message","role":"assistant","content":[{"type":"output_text","text":%q}]}`, priorAssistant)
	deltaItem := fmt.Sprintf(`{"type":"message","role":"user","content":[{"type":"input_text","text":%q}]}`, delta)

	for _, stream := range []bool{true, false} {
		t.Run(fmt.Sprintf("pointer_only/stream_%t", stream), func(t *testing.T) {
			before := upstreamCalls.Load()
			response := post(fmt.Sprintf(`{"model":%q,"stream":%t,"previous_response_id":"resp_fixture_prior","input":[%s]}`, alias, stream, deltaItem))
			calls := upstreamCalls.Load() - before
			errorCode := ojson.GetBytesNoCopy(response.Body.Bytes(), "error.code").String()
			if response.Code != http.StatusBadRequest || errorCode != "full_replay_required" || calls != 0 {
				t.Fatalf("want full_replay_required HTTP 400 before any upstream call (HTTP %d, error code %q, upstream calls %d)", response.Code, errorCode, calls)
			}
		})
	}

	for _, stream := range []bool{true, false} {
		t.Run(fmt.Sprintf("complete_history/stream_%t", stream), func(t *testing.T) {
			lastClaude.Store(nil)
			before := upstreamCalls.Load()
			response := post(fmt.Sprintf(`{"model":%q,"stream":%t,"input":[%s,%s,%s]}`, alias, stream, userItem, assistantItem, deltaItem))
			calls := upstreamCalls.Load() - before
			receipt := lastClaude.Load()
			if response.Code != http.StatusOK || calls != 1 || !completed(response) || receipt == nil ||
				!receipt.modelMatched || receipt.messages != 3 || !receipt.priorUser || !receipt.priorAssistant || !receipt.delta {
				t.Fatalf("full replay did not complete through Claude with all three items (HTTP %d, upstream calls %d, completed %t, request %+v)",
					response.Code, calls, completed(response), receipt)
			}
		})
	}
}
