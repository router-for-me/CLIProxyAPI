package live

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executionregistry"
)

const skydiveOffer = `{"session":{"type":"skydive","computer":{"platform":"macos"},"context":"ctx"},"transport":{"type":"webrtc","dcid":0,"sdp":"v=0\r\na=setup:actpass"}}`

const skydiveAnswer = `{"session":{"id":"sess_123"},"transport":{"type":"answer","sdp":"v=0\r\na=ice-lite\r\n"}}`

func newSkydiveTestRouter(t *testing.T, executor *captureExecutor) (*Handler, *gin.Engine) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	manager := auth.NewManager(nil, &apiKeyFirstSelector{}, nil)
	manager.RegisterExecutor(executor)
	registerCredential(t, manager, &auth.Auth{
		ID:         "codex-api-key",
		Provider:   "codex",
		Status:     auth.StatusActive,
		Attributes: map[string]string{auth.AttributeAPIKey: "must-not-be-used"},
	})
	registerCredential(t, manager, &auth.Auth{
		ID:       "codex-oauth",
		Provider: "codex",
		Status:   auth.StatusActive,
		Metadata: map[string]any{
			"access_token": "oauth-token",
			"account_id":   "account-123",
		},
	})
	handler := NewHandler(manager, nil)
	router := gin.New()
	router.POST("/v1/skydive", handler.HandleSkydive)
	return handler, router
}

func TestHandleSkydiveForwardsSignalingWithOAuth(t *testing.T) {
	responseBody := &trackedResponseBody{Reader: strings.NewReader(skydiveAnswer)}
	executor := &captureExecutor{responseBody: responseBody, statusCode: http.StatusOK}
	handler, router := newSkydiveTestRouter(t, executor)

	req := httptest.NewRequest(http.MethodPost, "/v1/skydive", strings.NewReader(skydiveOffer))
	req.Header.Set("Authorization", "Bearer downstream-api-key")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "PocketAgent/1.0 (Android)")
	req.Header.Set("Chatgpt-Account-Id", "downstream-account")
	req.Header.Set("Cookie", "session=downstream")
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, req)

	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body=%s", recorder.Code, http.StatusOK, recorder.Body.String())
	}
	if executor.request == nil || executor.selectedAuth == nil {
		t.Fatal("Codex executor did not receive a Skydive request")
	}
	if executor.selectedAuth.ID != "codex-oauth" {
		t.Fatalf("selected auth = %q, want codex-oauth", executor.selectedAuth.ID)
	}
	if got := executor.request.URL.String(); got != upstreamSkydiveURL {
		t.Fatalf("upstream URL = %q, want %q", got, upstreamSkydiveURL)
	}
	if got := string(executor.body); got != skydiveOffer {
		t.Fatalf("upstream body = %q, want the offer unchanged", got)
	}
	for header, want := range map[string]string{
		"Authorization":      "Bearer oauth-token",
		"Chatgpt-Account-Id": "account-123",
		"Content-Type":       "application/json",
		"User-Agent":         defaultSkydiveUserAgent,
		"OAI-Client-Version": defaultSkydiveClientVersion,
	} {
		if got := executor.request.Header.Get(header); got != want {
			t.Errorf("%s = %q, want %q", header, got, want)
		}
	}
	if got := executor.request.Header.Get("Cookie"); got != "" {
		t.Errorf("downstream Cookie leaked upstream as %q", got)
	}
	if got := recorder.Body.String(); got != skydiveAnswer {
		t.Fatalf("response body = %q, want the answer unchanged", got)
	}
	for _, blocked := range []string{"Location", "Set-Cookie", "X-Connection-Secret", "X-Live-Session"} {
		if got := recorder.Header().Get(blocked); got != "" {
			t.Errorf("blocked response header %s leaked as %q", blocked, got)
		}
	}
	if !responseBody.closed.Load() {
		t.Fatal("upstream response body was not closed")
	}
	if _, ok := handler.sessions.peek("sess_123"); ok {
		t.Fatal("Skydive signaling must not store a live session")
	}
}

func TestHandleSkydiveKeepsSkydiveClientIdentity(t *testing.T) {
	executor := &captureExecutor{responseBody: &trackedResponseBody{Reader: strings.NewReader(skydiveAnswer)}, statusCode: http.StatusOK}
	_, router := newSkydiveTestRouter(t, executor)

	req := httptest.NewRequest(http.MethodPost, "/v1/skydive", strings.NewReader(skydiveOffer))
	req.Header.Set("User-Agent", "Skydive/1.2 (Windows) SkydiveEvents/1")
	req.Header.Set("OAI-Client-Version", "27.1.1")
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, req)

	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body=%s", recorder.Code, http.StatusOK, recorder.Body.String())
	}
	if got := executor.request.Header.Get("User-Agent"); got != "Skydive/1.2 (Windows) SkydiveEvents/1" {
		t.Errorf("User-Agent = %q, want the client's", got)
	}
	if got := executor.request.Header.Get("OAI-Client-Version"); got != "27.1.1" {
		t.Errorf("OAI-Client-Version = %q, want the client's", got)
	}
}

func TestHandleSkydiveForwardsUpstreamRefusal(t *testing.T) {
	const refusal = `{"error":{"message":"Skydive is not available in your region.","code":"unsupported_country_region_territory"}}`
	executor := &captureExecutor{responseBody: &trackedResponseBody{Reader: strings.NewReader(refusal)}, statusCode: http.StatusForbidden}
	_, router := newSkydiveTestRouter(t, executor)

	req := httptest.NewRequest(http.MethodPost, "/v1/skydive", strings.NewReader(skydiveOffer))
	req.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, req)

	if recorder.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want %d", recorder.Code, http.StatusForbidden)
	}
	if got := recorder.Body.String(); got != refusal {
		t.Fatalf("body = %q, want the upstream refusal %q", got, refusal)
	}
}

func TestHandleSkydiveRejectsInvalidRequestsBeforeScheduling(t *testing.T) {
	for name, testCase := range map[string]struct {
		body        string
		contentType string
	}{
		"not json":          {body: "v=0", contentType: "application/json"},
		"sdp content type":  {body: skydiveOffer, contentType: "application/sdp"},
		"wrong session":     {body: `{"session":{"type":"realtime"},"transport":{"type":"webrtc","sdp":"v=0"}}`, contentType: "application/json"},
		"wrong transport":   {body: `{"session":{"type":"skydive"},"transport":{"type":"websocket","sdp":"v=0"}}`, contentType: "application/json"},
		"missing sdp offer": {body: `{"session":{"type":"skydive"},"transport":{"type":"webrtc","sdp":" "}}`, contentType: "application/json"},
	} {
		t.Run(name, func(t *testing.T) {
			executor := &captureExecutor{}
			_, router := newSkydiveTestRouter(t, executor)

			req := httptest.NewRequest(http.MethodPost, "/v1/skydive", strings.NewReader(testCase.body))
			req.Header.Set("Content-Type", testCase.contentType)
			recorder := httptest.NewRecorder()
			router.ServeHTTP(recorder, req)

			if recorder.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want %d; body=%s", recorder.Code, http.StatusBadRequest, recorder.Body.String())
			}
			if !strings.Contains(recorder.Body.String(), `"code":"skydive_request_failed"`) {
				t.Fatalf("body = %s, want a skydive_request_failed error", recorder.Body.String())
			}
			if executor.httpCalls.Load() != 0 {
				t.Fatalf("upstream calls = %d, want 0", executor.httpCalls.Load())
			}
		})
	}
}

func TestHandleSkydiveWithoutOAuthCredentialIsUnavailable(t *testing.T) {
	gin.SetMode(gin.TestMode)
	manager := auth.NewManager(nil, nil, nil)
	executor := &captureExecutor{}
	manager.RegisterExecutor(executor)
	registerCredential(t, manager, &auth.Auth{
		ID:         "codex-api-key",
		Provider:   "codex",
		Status:     auth.StatusActive,
		Attributes: map[string]string{auth.AttributeAPIKey: "must-not-be-used"},
	})
	handler := NewHandler(manager, nil)
	router := gin.New()
	router.POST("/v1/skydive", handler.HandleSkydive)

	req := httptest.NewRequest(http.MethodPost, "/v1/skydive", strings.NewReader(skydiveOffer))
	req.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, req)

	if recorder.Code < http.StatusBadRequest {
		t.Fatalf("status = %d, want an error; body=%s", recorder.Code, recorder.Body.String())
	}
	if executor.httpCalls.Load() != 0 {
		t.Fatalf("upstream calls = %d, want 0: API-key credentials must not start Skydive", executor.httpCalls.Load())
	}
}

func TestHandleSkydiveReleasesHomeSelectionAfterSignaling(t *testing.T) {
	gin.SetMode(gin.TestMode)
	manager := auth.NewManager(nil, nil, nil)
	manager.SetConfig(&config.Config{Home: config.HomeConfig{Enabled: true}})
	registry := executionregistry.New()
	dispatcher := &homeDispatcher{}
	manager.PublishHomeDispatch(dispatcher, registry, 1)
	executor := &captureExecutor{responseBody: &trackedResponseBody{Reader: strings.NewReader(skydiveAnswer)}, statusCode: http.StatusOK}
	manager.RegisterExecutor(executor)
	handler := NewHandler(manager, nil)
	router := gin.New()
	router.POST("/v1/skydive", handler.HandleSkydive)

	req := httptest.NewRequest(http.MethodPost, "/v1/skydive", strings.NewReader(skydiveOffer))
	req.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, req)

	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body=%s", recorder.Code, http.StatusOK, recorder.Body.String())
	}
	if dispatcher.model != skydiveSchedulingModel {
		t.Fatalf("Home dispatch model = %q, want %q", dispatcher.model, skydiveSchedulingModel)
	}
	if got := executor.request.Header.Get("Authorization"); got != "Bearer home-live-token" {
		t.Fatalf("Authorization = %q, want the Home token", got)
	}
	if errDrain := registry.Drain(context.Background()); errDrain != nil {
		t.Fatalf("Drain() error = %v: the Home selection was not released", errDrain)
	}
}
