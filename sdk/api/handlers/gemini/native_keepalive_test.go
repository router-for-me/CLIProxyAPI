package gemini

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

// nativeKeepAliveExecutor blocks inside Execute until the test releases it, so the
// handler stays in the non-streaming wait window where keepalives must be emitted.
type nativeKeepAliveExecutor struct {
	started   chan struct{}
	startOnce sync.Once
	release   <-chan struct{}
	payload   []byte
}

func (*nativeKeepAliveExecutor) Identifier() string { return "gemini" }

// SupportsGeminiNativeAction marks the test executor as a native Gemini action target.
func (*nativeKeepAliveExecutor) SupportsGeminiNativeAction() bool { return true }

func (e *nativeKeepAliveExecutor) Execute(ctx context.Context, _ *coreauth.Auth, _ coreexecutor.Request, _ coreexecutor.Options) (coreexecutor.Response, error) {
	e.startOnce.Do(func() { close(e.started) })
	select {
	case <-ctx.Done():
		return coreexecutor.Response{}, ctx.Err()
	case <-e.release:
	}
	return coreexecutor.Response{Payload: e.payload}, nil
}

func (*nativeKeepAliveExecutor) ExecuteStream(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (*coreexecutor.StreamResult, error) {
	return nil, errors.New("unexpected streaming execution")
}

func (*nativeKeepAliveExecutor) Refresh(_ context.Context, auth *coreauth.Auth) (*coreauth.Auth, error) {
	return auth, nil
}

func (*nativeKeepAliveExecutor) CountTokens(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (coreexecutor.Response, error) {
	return coreexecutor.Response{}, errors.New("unexpected token count")
}

func (*nativeKeepAliveExecutor) HttpRequest(context.Context, *coreauth.Auth, *http.Request) (*http.Response, error) {
	return nil, errors.New("unexpected HTTP execution")
}

// nativeKeepAliveRecorder records the first flush so a test can assert that the
// handler emitted a keepalive while execution was still blocked.
type nativeKeepAliveRecorder struct {
	*httptest.ResponseRecorder
	flushed chan struct{}
	once    sync.Once
}

func (r *nativeKeepAliveRecorder) Flush() {
	r.ResponseRecorder.Flush()
	r.once.Do(func() { close(r.flushed) })
}

func newNativeKeepAliveRouter(t *testing.T, executor *nativeKeepAliveExecutor, interval int) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	manager := coreauth.NewManager(nil, nil, nil)
	manager.RegisterExecutor(executor)
	auth := &coreauth.Auth{ID: t.Name(), Provider: executor.Identifier(), Status: coreauth.StatusActive}
	if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
		t.Fatalf("register auth: %v", errRegister)
	}
	registry.GetGlobalRegistry().RegisterClient(auth.ID, auth.Provider, []*registry.ModelInfo{
		{ID: decisionsDispatchModel},
		{ID: "gemini-embedding-001"},
	})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(auth.ID) })

	base := handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{NonStreamKeepAliveInterval: interval}, manager)
	handler := NewGeminiAPIHandler(base)
	router := gin.New()
	router.POST("/v1beta/decisions", handler.Decisions)
	router.POST("/v1beta/models/*action", handler.GeminiHandler)
	return router
}

// TestGeminiNativeNonStreamingKeepAlive guards the native embedding and Decisions
// endpoints against ignoring requests.nonstream-keepalive-interval: a slow native
// call must emit keepalives while it waits, like the other non-streaming paths.
func TestGeminiNativeNonStreamingKeepAlive(t *testing.T) {
	for _, tc := range []struct {
		name    string
		path    string
		body    string
		payload string
	}{
		{
			name:    "decisions",
			path:    "/v1beta/decisions",
			body:    `{"model":"gemini-decision-1","input":"hi","questions":{}}`,
			payload: `{"answers":{},"usage":{"total_input_tokens":1,"total_output_tokens":0,"total_tokens":1}}`,
		},
		{
			name:    "embedding",
			path:    "/v1beta/models/gemini-embedding-001:embedContent",
			body:    `{"content":{"parts":[{"text":"hi"}]}}`,
			payload: `{"embedding":{"values":[0.5]},"usageMetadata":{"promptTokenCount":2,"totalTokenCount":2}}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			t.Cleanup(cancel)
			release := make(chan struct{})
			executor := &nativeKeepAliveExecutor{
				started: make(chan struct{}),
				release: release,
				payload: []byte(tc.payload),
			}
			router := newNativeKeepAliveRouter(t, executor, 1)

			request := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body)).WithContext(ctx)
			request.Header.Set("Content-Type", "application/json")
			recorder := &nativeKeepAliveRecorder{ResponseRecorder: httptest.NewRecorder(), flushed: make(chan struct{})}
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
					t.Error("native handler did not stop after cancellation")
				}
			})

			select {
			case <-executor.started:
			case <-done:
				t.Fatalf("handler returned before execution: %s", recorder.Body.String())
			case <-time.After(5 * time.Second):
				t.Fatal("execution did not start")
			}
			select {
			case <-recorder.flushed:
			case <-time.After(5 * time.Second):
				t.Fatalf("missing keepalive while waiting for %s", tc.path)
			}

			close(release)
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("handler did not finish after execution was released")
			}
			if recorder.Code != http.StatusOK {
				t.Fatalf("status = %d, want %d; body=%s", recorder.Code, http.StatusOK, recorder.Body.String())
			}
			if got := recorder.Body.String(); !strings.HasSuffix(got, tc.payload) {
				t.Fatalf("body = %q, want it to end with upstream payload %q", got, tc.payload)
			}
		})
	}
}
