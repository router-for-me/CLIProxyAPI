package cliproxy

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	opencodeauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/opencode"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

type openCodeCatalogTransport func(*http.Request) (*http.Response, error)

func (f openCodeCatalogTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func openCodeCatalogTestAuth(t *testing.T, manager *coreauth.Manager) *coreauth.Auth {
	t.Helper()
	auth := &coreauth.Auth{
		ID:       "opencode-catalog-auth",
		Provider: opencodeauth.ProviderID,
		Status:   coreauth.StatusActive,
		Metadata: map[string]any{
			"type":          opencodeauth.ProviderID,
			"auth_kind":     "oauth",
			"access_token":  "token",
			"refresh_token": "refresh",
			"org_id":        "org-a",
			"server":        "https://opencode.ai/console",
			"expired":       time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
		},
		Attributes: map[string]string{"auth_kind": "oauth", "server": "https://opencode.ai/console", "org_id": "org-a"},
	}
	if _, err := manager.Register(t.Context(), auth); err != nil {
		t.Fatalf("register auth: %v", err)
	}
	current, ok := manager.GetByID(auth.ID)
	if !ok || current == nil {
		t.Fatal("registered auth missing")
	}
	return current
}

func TestOpenCodeCatalogFetchCommitsUnavailableAndThrottles(t *testing.T) {
	manager := coreauth.NewManager(nil, &coreauth.RoundRobinSelector{}, nil)
	auth := openCodeCatalogTestAuth(t, manager)
	svc := &Service{cfg: &config.Config{}, coreManager: manager}
	refresher := &openCodeCatalogRefresher{
		service:  svc,
		states:   make(map[string]*openCodeCatalogState),
		inFlight: make(map[string]*openCodeCatalogJob),
	}
	ctxFor := func(handler func(*http.Request) (*http.Response, error)) (context.Context, context.CancelFunc) {
		jobCtx, cancel := context.WithCancel(t.Context())
		return context.WithValue(jobCtx, "cliproxy.roundtripper", openCodeCatalogTransport(handler)), cancel
	}
	response := func(status int, headers map[string]string, body string) *http.Response {
		header := make(http.Header)
		for key, value := range headers {
			header.Set(key, value)
		}
		return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(strings.NewReader(body)), Request: &http.Request{}}
	}

	ctx, cancel := ctxFor(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/console/api/v2/config" || req.Header.Get("Authorization") != "Bearer token" || req.Header.Get("x-org-id") != "org-a" || req.Header.Get("User-Agent") != opencodeauth.UserAgent {
			t.Errorf("catalog request = %s headers=%v", req.URL, req.Header)
		}
		return response(http.StatusOK, nil, `{"providers":{"opencode":{"settings":{"baseURL":"https://zen.example/zen/v1"},"models":{"chat":{}}},"opencode-go":{"settings":{"baseURL":"https://go.example/inference/go/v1"},"models":{"kimi-k2.5":{}}}}}`), nil
	})
	job := &openCodeCatalogJob{ctx: ctx, cancel: cancel, auth: auth, identity: openCodeCatalogIdentityFor(auth)}
	if err := refresher.fetch(job); err != nil {
		t.Fatalf("fetch() error = %v", err)
	}
	cancel()
	current, _ := manager.GetByID(auth.ID)
	catalog := openCodeCatalogSnapshot(current)
	if catalog == nil || catalog == opencodeauth.UnavailableCatalog {
		t.Fatalf("catalog not committed: %#v", current.OpenCodeCatalog)
	}
	if _, ok := catalog.Route("opencode-go/kimi-k2.5"); !ok {
		t.Fatal("go route missing from committed catalog")
	}
	if job.retry {
		t.Fatal("successful fetch should not mark retry")
	}

	// 401/403 records an authoritative unavailable snapshot and schedules retry.
	deniedAuth := current
	ctx, cancel = ctxFor(func(*http.Request) (*http.Response, error) {
		return response(http.StatusForbidden, nil, `{}`), nil
	})
	deniedJob := &openCodeCatalogJob{ctx: ctx, cancel: cancel, auth: deniedAuth, identity: openCodeCatalogIdentityFor(deniedAuth)}
	if err := refresher.fetch(deniedJob); err != nil {
		t.Fatalf("fetch 403 error = %v", err)
	}
	cancel()
	current, _ = manager.GetByID(auth.ID)
	if openCodeCatalogSnapshot(current) != opencodeauth.UnavailableCatalog {
		t.Fatalf("403 catalog = %#v", current.OpenCodeCatalog)
	}
	if !deniedJob.retry || deniedJob.retryDelay != openCodeCatalogRetryDelay {
		t.Fatalf("403 retry = %v delay=%v", deniedJob.retry, deniedJob.retryDelay)
	}

	// Re-seed a catalog, then 429 FreeLimitGoActiveError keeps it and honors Retry-After.
	restored, errParse := opencodeauth.ParseCatalog([]byte(`{"providers":{"opencode":{"settings":{"baseURL":"https://zen.example/zen/v1"},"models":{"chat":{}}}}}`), time.Now())
	if errParse != nil {
		t.Fatal(errParse)
	}
	if _, _, errModify := manager.Modify(t.Context(), auth.ID, 0, func(a *coreauth.Auth) error {
		a.OpenCodeCatalog = restored
		return nil
	}); errModify != nil {
		t.Fatal(errModify)
	}
	throttledAuth, _ := manager.GetByID(auth.ID)
	ctx, cancel = ctxFor(func(*http.Request) (*http.Response, error) {
		return response(http.StatusTooManyRequests, map[string]string{"Retry-After": "30"}, `{"error":{"name":"FreeLimitGoActiveError"}}`), nil
	})
	throttledJob := &openCodeCatalogJob{ctx: ctx, cancel: cancel, auth: throttledAuth, identity: openCodeCatalogIdentityFor(throttledAuth)}
	errThrottle := refresher.fetch(throttledJob)
	cancel()
	var throttle *opencodeauth.ThrottleError
	if !errors.As(errThrottle, &throttle) {
		t.Fatalf("throttle error = %#v", errThrottle)
	}
	if !throttledJob.retry || throttledJob.retryDelay != 30*time.Second {
		t.Fatalf("throttle retry = %v delay=%v", throttledJob.retry, throttledJob.retryDelay)
	}
	current, _ = manager.GetByID(auth.ID)
	if openCodeCatalogSnapshot(current) != restored {
		t.Fatal("throttle overwrote the previous catalog")
	}
}

func TestOpenCodeCatalogPreservedAcrossRefreshTokenRotation(t *testing.T) {
	manager := coreauth.NewManager(nil, &coreauth.RoundRobinSelector{}, nil)
	auth := openCodeCatalogTestAuth(t, manager)
	catalog, errParse := opencodeauth.ParseCatalog([]byte(`{"providers":{"opencode":{"settings":{"baseURL":"https://zen.example/zen/v1"},"models":{"chat":{}}}}}`), time.Now())
	if errParse != nil {
		t.Fatal(errParse)
	}
	if _, _, errModify := manager.Modify(t.Context(), auth.ID, 0, func(current *coreauth.Auth) error {
		current.OpenCodeCatalog = catalog
		return nil
	}); errModify != nil {
		t.Fatal(errModify)
	}
	current, _ := manager.GetByID(auth.ID)
	if helps.ActiveOpenCodeCatalog(current, time.Now()) == nil {
		t.Fatal("catalog was not active before rotation")
	}

	incoming := current.Clone()
	incoming.OpenCodeCatalog = nil
	incoming.Metadata["access_token"] = "rotated-access"
	incoming.Metadata["refresh_token"] = "rotated-refresh"
	updated, errUpdate := manager.Update(t.Context(), incoming)
	if errUpdate != nil {
		t.Fatalf("Update() error = %v", errUpdate)
	}
	if helps.ActiveOpenCodeCatalog(updated, time.Now()) == nil {
		t.Fatal("Update with rotated refresh token dropped the active OpenCode catalog")
	}

	prepared, errPrepare := manager.PrepareRequestAuth(t.Context(), openCodeCatalogRotatePreparer{}, updated)
	if errPrepare != nil {
		t.Fatalf("PrepareRequestAuth() error = %v", errPrepare)
	}
	if prepared.Metadata["refresh_token"] != "prepared-refresh" {
		t.Fatalf("prepared refresh token = %v", prepared.Metadata["refresh_token"])
	}
	if helps.ActiveOpenCodeCatalog(prepared, time.Now()) == nil {
		t.Fatal("PrepareRequestAuth with rotated refresh token dropped the active OpenCode catalog")
	}
}

type openCodeCatalogRotatePreparer struct{}

func (openCodeCatalogRotatePreparer) ShouldPrepareRequestAuth(auth *coreauth.Auth) bool {
	return auth != nil
}

func (openCodeCatalogRotatePreparer) PrepareRequestAuth(_ context.Context, auth *coreauth.Auth) (*coreauth.Auth, error) {
	next := auth.Clone()
	next.OpenCodeCatalog = nil
	next.Metadata["access_token"] = "prepared-access"
	next.Metadata["refresh_token"] = "prepared-refresh"
	return next, nil
}

func TestOpenCodeCatalogReconcileUnregistersExpiredRoutesAndRepublishes(t *testing.T) {
	manager := coreauth.NewManager(nil, &coreauth.RoundRobinSelector{}, nil)
	auth := openCodeCatalogTestAuth(t, manager)
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(auth.ID) })
	cfg := &config.Config{}
	svc := &Service{cfg: cfg, coreManager: manager}
	refresher := &openCodeCatalogRefresher{
		service: svc, wake: make(chan struct{}, 1),
		jobs: make(chan *openCodeCatalogJob, 4), states: make(map[string]*openCodeCatalogState), inFlight: make(map[string]*openCodeCatalogJob),
	}
	t.Cleanup(func() {
		for _, job := range refresher.inFlight {
			job.cancel()
		}
	})
	raw := `{"providers":{"opencode":{"settings":{"baseURL":"https://zen.example/zen/v1"},"models":{"chat":{}}}}}`
	fresh, errParse := opencodeauth.ParseCatalog([]byte(raw), time.Now())
	if errParse != nil {
		t.Fatal(errParse)
	}
	if _, _, errModify := manager.Modify(t.Context(), auth.ID, 0, func(current *coreauth.Auth) error {
		current.OpenCodeCatalog = fresh
		return nil
	}); errModify != nil {
		t.Fatal(errModify)
	}
	refresher.reconcileID(t.Context(), auth.ID, time.Now())
	if !registry.GetGlobalRegistry().ClientSupportsModel(auth.ID, "opencode/chat") {
		t.Fatal("fresh catalog routes were not published")
	}

	expiredFetchedAt := time.Now().Add(-opencodeauth.CatalogMaxAge - time.Minute)
	expired, errParse := opencodeauth.ParseCatalog([]byte(raw), expiredFetchedAt)
	if errParse != nil {
		t.Fatal(errParse)
	}
	if _, _, errModify := manager.Modify(t.Context(), auth.ID, 0, func(current *coreauth.Auth) error {
		current.OpenCodeCatalog = expired
		return nil
	}); errModify != nil {
		t.Fatal(errModify)
	}
	expiredAt := expired.ExpiresAt()
	if expiredAt.After(time.Now()) {
		t.Fatal("test catalog is not expired in real time")
	}
	refresher.reconcileID(t.Context(), auth.ID, expiredAt)
	if models := registry.GetGlobalRegistry().GetModelsForClient(auth.ID); len(models) != 0 {
		t.Fatalf("expired catalog routes were not unregistered: %v", models)
	}
	if job := refresher.inFlight[auth.ID]; job != nil {
		job.cancel()
		refresher.finish(job, expiredAt)
	}

	recovered, errParse := opencodeauth.ParseCatalog([]byte(raw), time.Now())
	if errParse != nil {
		t.Fatal(errParse)
	}
	if _, _, errModify := manager.Modify(t.Context(), auth.ID, 0, func(current *coreauth.Auth) error {
		current.OpenCodeCatalog = recovered
		return nil
	}); errModify != nil {
		t.Fatal(errModify)
	}
	refresher.reconcileID(t.Context(), auth.ID, time.Now())
	if !registry.GetGlobalRegistry().ClientSupportsModel(auth.ID, "opencode/chat") {
		t.Fatal("recovered catalog routes were not republished")
	}
}

func TestOpenCodeModelRegistrationPublishesBothNamespaces(t *testing.T) {
	manager := coreauth.NewManager(nil, &coreauth.RoundRobinSelector{}, nil)
	auth := openCodeCatalogTestAuth(t, manager)
	catalog, errParse := opencodeauth.ParseCatalog([]byte(`{"providers":{"opencode":{"settings":{"baseURL":"https://zen.example/zen/v1"},"models":{"chat":{}}},"opencode-go":{"settings":{"baseURL":"https://go.example/inference/go/v1"},"models":{"kimi-k2.5":{}}}}}`), time.Now())
	if errParse != nil {
		t.Fatal(errParse)
	}
	if _, _, errModify := manager.Modify(t.Context(), auth.ID, 0, func(a *coreauth.Auth) error {
		a.OpenCodeCatalog = catalog
		return nil
	}); errModify != nil {
		t.Fatal(errModify)
	}
	current, _ := manager.GetByID(auth.ID)
	svc := &Service{cfg: &config.Config{}, coreManager: manager}
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(current.ID) })
	if published := svc.registerModelsForAuth(t.Context(), current); !published {
		t.Fatal("registerModelsForAuth() reported superseded")
	}
	models := registry.GetGlobalRegistry().GetModelsForClient(current.ID)
	byID := make(map[string]*registry.ModelInfo, len(models))
	for _, model := range models {
		byID[model.ID] = model
	}
	for _, id := range []string{"opencode/chat", "opencode-go/kimi-k2.5"} {
		model := byID[id]
		if model == nil {
			t.Fatalf("missing registered model %q in %v", id, byID)
		}
		if model.SourceModelID != id {
			t.Fatalf("%s SourceModelID = %q", id, model.SourceModelID)
		}
		if providers := registry.GetGlobalRegistry().GetModelProviders(id); len(providers) != 1 || providers[0] != opencodeauth.ProviderID {
			t.Fatalf("%s providers = %v", id, providers)
		}
	}
}
