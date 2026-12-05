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
	"sync"
	"sync/atomic"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	runtimeexecutor "github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	_ "github.com/router-for-me/CLIProxyAPI/v8/internal/translator"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	openaihandlers "github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers/openai"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

type responsesContinuationTransport struct {
	transport http.RoundTripper
}

func (p responsesContinuationTransport) RoundTripperFor(*coreauth.Auth) http.RoundTripper {
	return p.transport
}

// attemptCounter counts executor attempts per credential.
type attemptCounter struct {
	mu       sync.Mutex
	attempts map[string]int
}

func (c *attemptCounter) record(auth *coreauth.Auth) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.attempts == nil {
		c.attempts = map[string]int{}
	}
	if auth != nil {
		c.attempts[auth.ID]++
	}
}

func (c *attemptCounter) total() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, count := range c.attempts {
		n += count
	}
	return n
}

// attemptCountingClaudeExecutor is the real Claude executor, counting how many
// times the conductor hands it a request.
type attemptCountingClaudeExecutor struct {
	*runtimeexecutor.ClaudeExecutor
	counter *attemptCounter
}

// ForAPIKey keeps counting on the API-key scoped copy the conductor executes.
func (e *attemptCountingClaudeExecutor) ForAPIKey() coreauth.ProviderExecutor {
	scoped := e.ClaudeExecutor.ForAPIKey().(*runtimeexecutor.ClaudeExecutor)
	return &attemptCountingClaudeExecutor{ClaudeExecutor: scoped, counter: e.counter}
}

func (e *attemptCountingClaudeExecutor) Execute(ctx context.Context, auth *coreauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	e.counter.record(auth)
	return e.ClaudeExecutor.Execute(ctx, auth, req, opts)
}

func (e *attemptCountingClaudeExecutor) ExecuteStream(ctx context.Context, auth *coreauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	e.counter.record(auth)
	return e.ClaudeExecutor.ExecuteStream(ctx, auth, req, opts)
}

// credentialPenalty describes any failure state recorded on a credential, or
// returns "" when the credential is still fully healthy.
func credentialPenalty(auth *coreauth.Auth) string {
	if auth == nil {
		return "credential missing"
	}
	if auth.Status != coreauth.StatusActive || auth.Unavailable || !auth.NextRetryAfter.IsZero() || auth.LastError != nil || auth.Quota.Exceeded {
		return fmt.Sprintf("status %q, unavailable %t, next retry %v, last error %v, quota exceeded %t",
			auth.Status, auth.Unavailable, auth.NextRetryAfter, auth.LastError, auth.Quota.Exceeded)
	}
	for model, state := range auth.ModelStates {
		if state != nil && (state.Unavailable || !state.NextRetryAfter.IsZero() || state.LastError != nil || state.Quota.Exceeded) {
			return fmt.Sprintf("model %q: unavailable %t, next retry %v, last error %v, quota exceeded %t",
				model, state.Unavailable, state.NextRetryAfter, state.LastError, state.Quota.Exceeded)
		}
	}
	return ""
}

// TestResponsesHTTPContinuationRequiresFullReplayOnNativeRoutes drives the real
// Responses handler, conductor and Claude executor with two credentials. A
// pointer-only continuation must fail with full_replay_required before any
// upstream call, on one attempt only, and without penalizing either
// credential, because the request rather than the credential is at fault. A
// full replay reaches Claude with the complete history.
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

	models := []config.ClaudeModel{{Name: claudeModel, Alias: alias}}
	cfg := &config.Config{ClaudeKey: []config.ClaudeKey{
		{APIKey: claudeKey, BaseURL: provider.URL, Models: models},
		{APIKey: claudeKey + "-second", BaseURL: provider.URL, Models: models},
	}}
	claudeAuths := []*coreauth.Auth{
		{
			ID: "fixture-http-continuation-claude-a", Provider: "claude", Status: coreauth.StatusActive,
			Attributes: map[string]string{"api_key": claudeKey, "base_url": provider.URL},
		},
		{
			ID: "fixture-http-continuation-claude-b", Provider: "claude", Status: coreauth.StatusActive,
			Attributes: map[string]string{"api_key": claudeKey + "-second", "base_url": provider.URL},
		},
	}
	reg := registry.GetGlobalRegistry()
	for _, auth := range claudeAuths {
		reg.RegisterClient(auth.ID, auth.Provider, []*registry.ModelInfo{{ID: alias}})
		id := auth.ID
		t.Cleanup(func() { reg.UnregisterClient(id) })
	}

	prevGinMode := gin.Mode()
	gin.SetMode(gin.TestMode)
	t.Cleanup(func() { gin.SetMode(prevGinMode) })
	manager := coreauth.NewManager(nil, nil, nil)
	manager.SetConfig(cfg)
	// Allow a retry round so a wrongly retried rejection would be observable.
	manager.SetRetryConfig(1, 0, 0)
	manager.SetRoundTripperProvider(responsesContinuationTransport{transport: transport})
	attempts := &attemptCounter{}
	manager.RegisterExecutor(&attemptCountingClaudeExecutor{ClaudeExecutor: runtimeexecutor.NewClaudeExecutor(cfg), counter: attempts})
	for _, auth := range claudeAuths {
		if _, err := manager.Register(context.Background(), auth.Clone()); err != nil {
			t.Fatal("could not register a fixture credential")
		}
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
			before, attemptsBefore := upstreamCalls.Load(), attempts.total()
			response := post(fmt.Sprintf(`{"model":%q,"stream":%t,"previous_response_id":"resp_fixture_prior","input":[%s]}`, alias, stream, deltaItem))
			calls, attemptCount := upstreamCalls.Load()-before, attempts.total()-attemptsBefore
			if attemptCount != 1 {
				t.Fatalf("executor attempts = %d, want 1: the rejection must not be retried on another credential", attemptCount)
			}
			for _, auth := range claudeAuths {
				current, ok := manager.GetByID(auth.ID)
				if !ok {
					t.Fatalf("credential %s is no longer registered", auth.ID)
				}
				if penalty := credentialPenalty(current); penalty != "" {
					t.Fatalf("credential %s was penalized for a request-scoped rejection: %s", auth.ID, penalty)
				}
			}
			errorCode := ojson.GetBytesNoCopy(response.Body.Bytes(), "error.code").String()
			errorParam := ojson.GetBytesNoCopy(response.Body.Bytes(), "error.param").String()
			if response.Code != http.StatusBadRequest || errorCode != "full_replay_required" || errorParam != "previous_response_id" || calls != 0 {
				t.Fatalf("want full_replay_required HTTP 400 on previous_response_id before any upstream call (HTTP %d, error code %q, param %q, upstream calls %d)",
					response.Code, errorCode, errorParam, calls)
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

	// SDK callers reach the executor without a gin context, and after-auth
	// interceptors may rewrite the payload per attempt. The executor must judge
	// the payload it actually receives.
	executeSDK := func(payload string, intercept cliproxyexecutor.RequestAfterAuthInterceptor) error {
		_, err := manager.Execute(context.Background(), []string{"claude"}, cliproxyexecutor.Request{Model: alias, Payload: []byte(payload)}, cliproxyexecutor.Options{
			SourceFormat:                sdktranslator.FormatOpenAIResponse,
			ResponseFormat:              sdktranslator.FormatOpenAIResponse,
			OriginalRequest:             []byte(payload),
			RequestAfterAuthInterceptor: intercept,
		})
		return err
	}
	fullHistory := fmt.Sprintf(`{"model":%q,"input":[%s,%s,%s]}`, alias, userItem, assistantItem, deltaItem)

	t.Run("sdk/after_auth_replays_history", func(t *testing.T) {
		lastClaude.Store(nil)
		replay := func(context.Context, cliproxyexecutor.RequestAfterAuthInterceptRequest) cliproxyexecutor.RequestAfterAuthInterceptResponse {
			return cliproxyexecutor.RequestAfterAuthInterceptResponse{Body: []byte(fullHistory)}
		}
		err := executeSDK(fmt.Sprintf(`{"model":%q,"previous_response_id":"resp_fixture_prior","input":[%s]}`, alias, deltaItem), replay)
		receipt := lastClaude.Load()
		if err != nil || receipt == nil || receipt.messages != 3 {
			t.Fatalf("an interceptor-replayed history must reach Claude (err %v, request %+v)", err, receipt)
		}
	})

	t.Run("sdk/after_auth_adds_pointer", func(t *testing.T) {
		before := upstreamCalls.Load()
		addPointer := func(_ context.Context, req cliproxyexecutor.RequestAfterAuthInterceptRequest) cliproxyexecutor.RequestAfterAuthInterceptResponse {
			doc := ojson.NewDoc(req.Body)
			_ = doc.Set("previous_response_id", "resp_fixture_prior")
			return cliproxyexecutor.RequestAfterAuthInterceptResponse{Body: doc.Bytes()}
		}
		err := executeSDK(fullHistory, addPointer)
		var replayRequired helps.ResponsesFullReplayRequiredError
		if !errors.As(err, &replayRequired) || upstreamCalls.Load() != before {
			t.Fatalf("an interceptor-added pointer must be rejected before any upstream call (err %v, upstream calls %d)", err, upstreamCalls.Load()-before)
		}
	})
}

// forwardingClaudeReplacement stands in for an embedder's executor registered
// under the built-in "claude" identifier that can resolve previous_response_id.
type forwardingClaudeReplacement struct{ sawPointer atomic.Bool }

func (*forwardingClaudeReplacement) Identifier() string { return "claude" }

func (e *forwardingClaudeReplacement) Execute(_ context.Context, _ *coreauth.Auth, req cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	e.sawPointer.Store(ojson.GetBytesNoCopy(req.Payload, "previous_response_id").String() == "resp_fixture_prior")
	return cliproxyexecutor.Response{Payload: []byte(`{"id":"resp_replacement","object":"response","status":"completed","output":[]}`)}, nil
}

func (*forwardingClaudeReplacement) ExecuteStream(context.Context, *coreauth.Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	return nil, errors.New("streaming is not used by this test")
}

func (*forwardingClaudeReplacement) Refresh(_ context.Context, auth *coreauth.Auth) (*coreauth.Auth, error) {
	return auth, nil
}

func (*forwardingClaudeReplacement) CountTokens(context.Context, *coreauth.Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, errors.New("token counting is not used by this test")
}

func (*forwardingClaudeReplacement) HttpRequest(context.Context, *coreauth.Auth, *http.Request) (*http.Response, error) {
	return nil, errors.New("raw HTTP is not used by this test")
}

// TestResponsesHTTPContinuationLeavesReplacementExecutorsAlone proves the
// check belongs to the built-in executors, not to the provider name: an
// embedder's replacement executor receives previous_response_id untouched.
func TestResponsesHTTPContinuationLeavesReplacementExecutorsAlone(t *testing.T) {
	const alias = "fixture-claude-replacement"
	auth := &coreauth.Auth{ID: "fixture-http-continuation-replacement", Provider: "claude", Status: coreauth.StatusActive}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(auth.ID, auth.Provider, []*registry.ModelInfo{{ID: alias}})
	t.Cleanup(func() { reg.UnregisterClient(auth.ID) })

	prevGinMode := gin.Mode()
	gin.SetMode(gin.TestMode)
	t.Cleanup(func() { gin.SetMode(prevGinMode) })
	cfg := &config.Config{}
	manager := coreauth.NewManager(nil, nil, nil)
	manager.SetConfig(cfg)
	replacement := &forwardingClaudeReplacement{}
	manager.RegisterExecutor(replacement)
	if _, err := manager.Register(context.Background(), auth.Clone()); err != nil {
		t.Fatal("could not register the fixture credential")
	}
	router := gin.New()
	router.POST("/v1/responses", openaihandlers.NewOpenAIResponsesAPIHandler(handlers.NewBaseAPIHandlers(&cfg.SDKConfig, manager)).Responses)

	request := httptest.NewRequest(http.MethodPost, "/v1/responses",
		strings.NewReader(fmt.Sprintf(`{"model":%q,"previous_response_id":"resp_fixture_prior","input":"next"}`, alias)))
	request.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, request)

	if recorder.Code != http.StatusOK || !replacement.sawPointer.Load() {
		t.Fatalf("replacement executor must receive previous_response_id (HTTP %d, saw pointer %t, body %s)",
			recorder.Code, replacement.sawPointer.Load(), recorder.Body.String())
	}
}
