package musecode

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	coresession "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/session"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

type captureMuseScheduler struct {
	mu       sync.Mutex
	requests []pluginapi.SchedulerPickRequest
}

func (s *captureMuseScheduler) PickAuth(_ context.Context, req pluginapi.SchedulerPickRequest) (pluginapi.SchedulerPickResponse, bool, error) {
	s.mu.Lock()
	s.requests = append(s.requests, req)
	s.mu.Unlock()
	if len(req.Candidates) == 0 {
		return pluginapi.SchedulerPickResponse{}, false, nil
	}
	return pluginapi.SchedulerPickResponse{
		Handled: true,
		AuthID:  req.Candidates[0].ID,
	}, true, nil
}

func (s *captureMuseScheduler) snapshot() []pluginapi.SchedulerPickRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]pluginapi.SchedulerPickRequest, len(s.requests))
	copy(out, s.requests)
	return out
}

func TestRelayForwardsCallerScopeToPluginScheduler(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	defer upstream.Close()

	cfg := &config.Config{}
	manager := auth.NewManager(nil, nil, nil)
	manager.RegisterExecutor(executor.NewMetaExecutor(cfg))
	scheduler := &captureMuseScheduler{}
	manager.SetPluginScheduler(scheduler)
	cred := &auth.Auth{
		ID:       "meta-caller-scope",
		Provider: "meta",
		Status:   auth.StatusActive,
		Attributes: map[string]string{
			"api_key":  "meta-secret",
			"base_url": upstream.URL + "/api/v1",
		},
	}
	registerMetaTestCred(t, manager, cred, "muse-wonder-1.0")

	handler := NewHandler(manager, cfg)
	gin.SetMode(gin.TestMode)

	wantScope := coresession.CallerScope("muse-caller-principal")
	for _, tc := range []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodGet, "/muse-code/config", ""},
		{http.MethodPost, "/muse-code/search", `{"q":"test"}`},
		{http.MethodPost, "/muse-code/browser_open", `{"url":"https://example.com"}`},
	} {
		router := gin.New()
		router.Any("/muse-code/*path", func(c *gin.Context) {
			c.Set("userApiKey", "muse-caller-principal")
			handler.Handle(c)
		})
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s %s status = %d, want 200; body=%s", tc.method, tc.path, rec.Code, rec.Body.String())
		}
	}

	pickReqs := scheduler.snapshot()
	if got, want := len(pickReqs), 3; got != want {
		t.Fatalf("scheduler pick requests = %d, want %d", got, want)
	}
	for i, pickReq := range pickReqs {
		gotScope, _ := pickReq.Options.Metadata[coreexecutor.CallerScopeMetadataKey].(string)
		if gotScope != wantScope {
			t.Errorf("request %d Options.Metadata[%q] = %q, want %q", i, coreexecutor.CallerScopeMetadataKey, gotScope, wantScope)
		}
	}

	// Unauthenticated request (no userApiKey on gin.Context) must omit caller_scope.
	unauthRouter := newTestRouter(handler)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/muse-code/config", nil)
	unauthRouter.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("unauthenticated status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	pickReqs = scheduler.snapshot()
	if len(pickReqs) != 4 {
		t.Fatalf("scheduler pick requests after unauth = %d, want 4", len(pickReqs))
	}
	if _, exists := pickReqs[3].Options.Metadata[coreexecutor.CallerScopeMetadataKey]; exists {
		t.Errorf("unauthenticated request unexpectedly included %q: %#v", coreexecutor.CallerScopeMetadataKey, pickReqs[3].Options.Metadata[coreexecutor.CallerScopeMetadataKey])
	}
}

type mutatingMuseSelector struct {
	mu     sync.Mutex
	calls  int
	leaked bool
	scopes []string
	models []string
}

func (s *mutatingMuseSelector) Pick(_ context.Context, _ string, model string, opts coreexecutor.Options, auths []*auth.Auth) (*auth.Auth, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	if _, exists := opts.Metadata["leaked_from_prior_model"]; exists {
		s.leaked = true
	}
	scope, _ := opts.Metadata[coreexecutor.CallerScopeMetadataKey].(string)
	s.scopes = append(s.scopes, scope)
	s.models = append(s.models, model)
	opts.Metadata["leaked_from_prior_model"] = model
	if model == "model-a" {
		return nil, &auth.Error{Code: "auth_not_found", Message: "try next model"}
	}
	if len(auths) == 0 {
		return nil, &auth.Error{Code: "auth_not_found", Message: "no auth"}
	}
	return auths[0], nil
}

func TestRelayClonesSelectionMetadataAcrossCandidateModels(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	defer upstream.Close()

	cfg := &config.Config{}
	manager := auth.NewManager(nil, nil, nil)
	manager.RegisterExecutor(executor.NewMetaExecutor(cfg))
	selector := &mutatingMuseSelector{}
	manager.SetSelector(selector)

	cred := &auth.Auth{
		ID:       "meta-multi-model",
		Provider: "meta",
		Status:   auth.StatusActive,
		Attributes: map[string]string{
			"api_key":  "meta-secret",
			"base_url": upstream.URL + "/api/v1",
		},
	}
	registerMetaTestCred(t, manager, cred, "model-a", "model-b")

	handler := NewHandler(manager, cfg)
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.GET("/muse-code/config", func(c *gin.Context) {
		c.Set("userApiKey", "muse-multi-caller")
		handler.Handle(c)
	})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/muse-code/config", nil)
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}

	selector.mu.Lock()
	defer selector.mu.Unlock()
	if selector.calls != 2 {
		t.Fatalf("selector calls = %d, want 2", selector.calls)
	}
	if selector.leaked {
		t.Fatal("mutated metadata leaked across candidate model selections")
	}
	wantScope := coresession.CallerScope("muse-multi-caller")
	for i, gotScope := range selector.scopes {
		if gotScope != wantScope {
			t.Errorf("call %d (model=%s) caller_scope = %q, want %q", i, selector.models[i], gotScope, wantScope)
		}
	}
}
