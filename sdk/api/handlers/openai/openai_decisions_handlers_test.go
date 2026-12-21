package openai

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/copilot"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

const decisionsKeepAliveResponse = `{"model":"gpt-6-luna","answers":[{"type":"predicate","name":"urgent","probability":0.96}]}`

type decisionsKeepAliveExecutor struct {
	started chan struct{}
	release <-chan struct{}
	err     error
}

func (*decisionsKeepAliveExecutor) Identifier() string { return copilot.Provider }

func (e *decisionsKeepAliveExecutor) Execute(ctx context.Context, _ *coreauth.Auth, _ coreexecutor.Request, _ coreexecutor.Options) (coreexecutor.Response, error) {
	close(e.started)
	select {
	case <-ctx.Done():
		return coreexecutor.Response{}, ctx.Err()
	case <-e.release:
	}
	if e.err != nil {
		return coreexecutor.Response{}, e.err
	}
	return coreexecutor.Response{Payload: []byte(decisionsKeepAliveResponse)}, nil
}

func (*decisionsKeepAliveExecutor) ExecuteStream(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (*coreexecutor.StreamResult, error) {
	return nil, errors.New("unexpected streaming execution")
}

func (*decisionsKeepAliveExecutor) Refresh(_ context.Context, auth *coreauth.Auth) (*coreauth.Auth, error) {
	return auth, nil
}

func (*decisionsKeepAliveExecutor) CountTokens(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (coreexecutor.Response, error) {
	return coreexecutor.Response{}, errors.New("unexpected token count")
}

func (*decisionsKeepAliveExecutor) HttpRequest(context.Context, *coreauth.Auth, *http.Request) (*http.Response, error) {
	return nil, errors.New("unexpected HTTP execution")
}

type decisionsKeepAliveRecorder struct {
	*httptest.ResponseRecorder
	flushed chan struct{}
	once    sync.Once
}

func (r *decisionsKeepAliveRecorder) Flush() {
	r.ResponseRecorder.Flush()
	r.once.Do(func() { close(r.flushed) })
}

func TestDecisionsNonStreamingKeepAlive(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct {
		name     string
		interval int
		fail     bool
	}{
		{name: "enabled success", interval: 1},
		{name: "enabled error", interval: 1, fail: true},
		{name: "disabled success"},
		{name: "disabled error", fail: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			t.Cleanup(cancel)
			release := make(chan struct{})
			executor := &decisionsKeepAliveExecutor{started: make(chan struct{}), release: release}
			if tc.fail {
				executor.err = errors.New("Decisions upstream failed")
			}
			manager := coreauth.NewManager(nil, nil, nil)
			manager.RegisterExecutor(executor)
			const native = "gpt-6-luna-decisions"
			const model = copilot.ModelPrefix + native
			auth := &coreauth.Auth{
				ID: t.Name(), Provider: copilot.Provider, Status: coreauth.StatusActive,
				CopilotCatalog: copilot.NewCatalog([]copilot.Model{{ID: native, Endpoints: []string{copilot.Decisions}}}, time.Now()),
			}
			if _, errRegister := manager.Register(ctx, auth); errRegister != nil {
				t.Fatalf("register auth: %v", errRegister)
			}
			registry.GetGlobalRegistry().RegisterClient(auth.ID, auth.Provider, []*registry.ModelInfo{{ID: model, SourceModelID: model}})
			t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(auth.ID) })
			base := handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{NonStreamKeepAliveInterval: tc.interval}, manager)
			handler := NewOpenAIAPIHandler(base)
			router := gin.New()
			router.POST(copilot.Decisions, handler.Decisions)
			request := httptest.NewRequest(http.MethodPost, copilot.Decisions, strings.NewReader(`{"model":"`+model+`","input":"urgent ticket","questions":[{"type":"predicate","name":"urgent","instructions":"Is it urgent?"}]}`)).WithContext(ctx)
			request.Header.Set("Content-Type", "application/json")
			recorder := &decisionsKeepAliveRecorder{ResponseRecorder: httptest.NewRecorder(), flushed: make(chan struct{})}
			done := make(chan struct{})
			go func() {
				defer close(done)
				router.ServeHTTP(recorder, request)
			}()
			t.Cleanup(func() {
				cancel()
				select {
				case <-done:
				case <-time.After(5 * time.Second):
					t.Error("Decisions handler did not stop after cancellation")
				}
			})
			select {
			case <-executor.started:
			case <-done:
				t.Fatalf("handler returned before execution: %s", recorder.Body.String())
			case <-time.After(5 * time.Second):
				t.Fatal("execution did not start")
			}
			if tc.interval > 0 {
				select {
				case <-recorder.flushed:
				case <-time.After(5 * time.Second):
					t.Fatal("missing keepalive while waiting for Decisions")
				}
			}
			close(release)
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("handler did not finish after upstream execution")
			}
			wantStatus := http.StatusOK
			if tc.fail && tc.interval == 0 {
				wantStatus = http.StatusInternalServerError
			}
			// A flushed keepalive commits HTTP 200, but upstream errors must remain JSON errors.
			if recorder.Code != wantStatus {
				t.Fatalf("status = %d, want %d; body=%s", recorder.Code, wantStatus, recorder.Body.String())
			}
			if got := recorder.Result().Header.Get("Content-Type"); got != "application/json" {
				t.Errorf("Content-Type = %q, want application/json", got)
			}
			body := recorder.Body.String()
			if strings.HasPrefix(body, "\n") != (tc.interval > 0) || !strings.HasSuffix(body, "}") {
				t.Errorf("unexpected keepalive framing: %q", body)
			}
			var result struct {
				Error *struct {
					Message string `json:"message"`
				} `json:"error"`
			}
			if errDecode := json.Unmarshal([]byte(body), &result); errDecode != nil {
				t.Fatalf("decode Decisions response: %v", errDecode)
			}
			if tc.fail {
				if result.Error == nil || !strings.Contains(result.Error.Message, "Decisions upstream failed") {
					t.Fatalf("upstream error was lost: %s", body)
				}
			} else if result.Error != nil || strings.TrimSpace(body) != decisionsKeepAliveResponse {
				t.Fatalf("unexpected Decisions response: %s", body)
			}
		})
	}
}
