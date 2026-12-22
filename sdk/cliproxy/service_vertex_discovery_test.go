package cliproxy

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

type vertexListTransport func(*http.Request) (*http.Response, error)

func (f vertexListTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestVertexModelDiscovery(t *testing.T) {
	synctest.Test(t, testVertexModelDiscovery)
}

func newVertexDiscoveryService(t *testing.T) (*Service, *coreauth.Auth) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	a := &coreauth.Auth{ID: t.Name(), Provider: "vertex", Status: coreauth.StatusActive,
		Attributes: map[string]string{"auth_kind": "oauth", "excluded_models": "gemini-9.0-flash-lite"},
		Metadata: map[string]any{"project_id": "test", "location": "us-central1", "models": "custom",
			"service_account": map[string]any{"type": "service_account", "client_email": "test@example.org",
				"private_key": string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))}}}
	s := &Service{cfg: &config.Config{}, coreManager: coreauth.NewManager(nil, nil, nil)}
	a, err = s.coreManager.Register(context.Background(), a)
	if err != nil {
		t.Fatal(err)
	}
	reg := GlobalModelRegistry()
	t.Cleanup(func() { reg.UnregisterClient(a.ID) })
	return s, a
}

func testVertexModelDiscovery(t *testing.T) {
	s, a := newVertexDiscoveryService(t)
	reg := GlobalModelRegistry()
	calls, pages := 0, 0
	fail := false
	blocked := make(chan struct{})
	rt := vertexListTransport(func(r *http.Request) (*http.Response, error) {
		status := 200
		body := ""
		switch r.URL.Host {
		case "oauth2.googleapis.com":
			calls++
			body = `{"access_token":"test-token","expires_in":3600,"token_type":"Bearer"}`
		case "us-central1-aiplatform.googleapis.com":
			pages++
			<-blocked
			if r.Method != "GET" || r.URL.Path != "/v1beta1/publishers/google/models" || r.Header.Get("Authorization") != "Bearer test-token" {
				t.Errorf("unexpected request %s", r.URL)
			}
			switch r.URL.Query().Get("pageToken") {
			case "":
				body = `{"publisherModels":[{"name":"publishers/google/models/gemini-9.0-pro"},{"name":"publishers/google/models/gemini-9.0-flash-lite"}],"nextPageToken":"a+b/="}`
			case "a+b/=":
				if fail {
					status = 403
				}
				body = `{"publisherModels":[{"name":"publishers/google/models/gemini-9.0-pro"},{"name":"publishers/google/models/gemini-9.0-flash"}]}`
			default:
				t.Errorf("unexpected page %s", r.URL)
			}
		default:
			t.Errorf("unexpected host %s", r.URL.Host)
		}
		return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", rt)
	s.registerModelsForAuth(ctx, a)
	s.registerModelsForAuth(ctx, a)
	synctest.Wait()
	static := registry.GetGeminiVertexModels()
	if calls != 1 || pages != 1 || !reg.ClientSupportsModel(a.ID, "custom") || !reg.ClientSupportsModel(a.ID, static[0].ID) {
		t.Fatal("stalled discovery must not block registration or trigger duplicate requests")
	}
	close(blocked)
	synctest.Wait()
	if !reg.ClientSupportsModel(a.ID, "gemini-9.0-pro") {
		t.Fatal("completed discovery did not publish models")
	}
	s.registerModelsForAuth(ctx, a)
	if calls != 1 || pages != 2 {
		t.Fatalf("got %d token exchanges and %d pages", calls, pages)
	}
	if len(reg.GetModelsForClient(a.ID)) != len(static)+3 || !reg.ClientSupportsModel(a.ID, "gemini-9.0-flash") || !reg.ClientSupportsModel(a.ID, "gemini-9.0-pro") || reg.ClientSupportsModel(a.ID, "gemini-9.0-flash-lite") {
		t.Fatal("incorrect merged catalog")
	}
	// Advance the synctest clock to expiry, then stall the refresh.
	time.Sleep(registry.ModelsRefreshInterval)
	fail = true
	blocked = make(chan struct{})
	s.registerModelsForAuth(ctx, a)
	synctest.Wait()
	s.registerModelsForAuth(ctx, a)
	synctest.Wait()
	if calls != 2 || pages != 3 || !reg.ClientSupportsModel(a.ID, "gemini-9.0-pro") {
		t.Fatal("refresh must retain the previous catalog and share one lookup")
	}
	close(blocked)
	synctest.Wait()
	if pages != 4 || reg.ClientSupportsModel(a.ID, "gemini-9.0-pro") || !reg.ClientSupportsModel(a.ID, "custom") || !reg.ClientSupportsModel(a.ID, static[0].ID) {
		t.Fatal("failed page should retain only static and custom models")
	}
	s.registerModelsForAuth(ctx, a)
	synctest.Wait()
	if calls != 2 {
		t.Fatal("failed refresh did not install a negative cache entry")
	}
	fail = false
	updated := a.Clone()
	updated.Metadata["service_account"].(map[string]any)["private_key_id"] = "replacement"
	updated, err := s.coreManager.Update(ctx, updated)
	if err != nil || updated.RegistrationEpoch != a.RegistrationEpoch || updated.CredentialVersion != a.CredentialVersion {
		t.Fatalf("expected unchanged counters after replacing service account: %v", err)
	}
	s.registerModelsForAuth(ctx, updated)
	synctest.Wait()
	if calls != 3 || pages != 6 || !reg.ClientSupportsModel(a.ID, "gemini-9.0-pro") {
		t.Fatal("replacement service account must bypass the cached failure")
	}
	// Rotate twice while the first replacement is still waiting for a page.
	blocked = make(chan struct{})
	stale := blocked
	rotate := func(keyID string) {
		next := updated.Clone()
		next.Metadata["service_account"].(map[string]any)["private_key_id"] = keyID
		next, errUpdate := s.coreManager.Update(ctx, next)
		if errUpdate != nil {
			t.Fatal(errUpdate)
		}
		s.registerModelsForAuth(ctx, next)
		synctest.Wait()
	}
	rotate("old")
	if calls != 4 || reg.ClientSupportsModel(a.ID, "gemini-9.0-pro") {
		t.Fatal("reused previous account catalog")
	}
	blocked = make(chan struct{})
	close(blocked)
	fail = true
	rotate("current")
	fail = false
	close(stale)
	synctest.Wait()
	if calls != 5 || reg.ClientSupportsModel(a.ID, "gemini-9.0-pro") {
		t.Fatal("stale discovery overwrote current catalog")
	}
	blocked = make(chan struct{})
	rotate("removed")
	s.applyCoreAuthRemoval(ctx, a.ID)
	close(blocked)
	synctest.Wait()
	if s.vertexCatalog(a.ID) != nil || len(reg.GetModelsForClient(a.ID)) != 0 {
		t.Fatal("removed credential retained discovery state")
	}
}

func TestVertexDiscoveredHeliumThinking(t *testing.T) {
	s, a := newVertexDiscoveryService(t)
	s.coreManager.RegisterExecutor(executor.NewGeminiVertexExecutor(s.currentConfig()))
	var upstream []byte
	rt := vertexListTransport(func(r *http.Request) (*http.Response, error) {
		var body string
		switch {
		case r.URL.Host == "oauth2.googleapis.com":
			body = `{"access_token":"test-token","expires_in":3600,"token_type":"Bearer"}`
		case r.URL.Path == "/v1beta1/publishers/google/models":
			body = `{"publisherModels":[{"name":"publishers/google/models/gemini-helium"},{"name":"publishers/google/models/gemini-future"}]}`
		case strings.HasSuffix(r.URL.Path, "/publishers/google/models/gemini-helium:generateContent"):
			data, errRead := io.ReadAll(r.Body)
			if errRead != nil {
				return nil, errRead
			}
			upstream = data
			body = `{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}],"modelVersion":"gemini-helium"}`
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
			return nil, context.Canceled
		}
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", rt)
	s.registerModelsForAuth(ctx, a)
	s.vertexWorkers.Wait()
	catalog := s.vertexCatalog(a.ID)
	if catalog == nil || !slices.Contains(catalog.ids, "gemini-helium") || !GlobalModelRegistry().ClientSupportsModel(a.ID, "gemini-helium") {
		t.Fatal("Helium was not discovered and registered")
	}
	if other := registry.LookupModelInfo("gemini-future", "vertex"); other == nil || other.UserDefined || other.Thinking != nil {
		t.Fatalf("unexpected capabilities for unknown model: %+v", other)
	}
	info := registry.LookupModelInfo("gemini-helium", "vertex")
	want := []string{"minimal", "low", "medium", "high", "xhigh"}
	if info == nil || info.UserDefined || info.Thinking == nil || !slices.Equal(info.Thinking.Levels, want) {
		t.Fatalf("unexpected Helium capabilities: %+v", info)
	}
	for _, tc := range []struct {
		model  string
		format translator.Format
		body   string
	}{
		{"gemini-helium", translator.FormatOpenAI, `{"messages":[{"role":"user","content":"hi"}],"reasoning_effort":"minimal"}`},
		{"gemini-helium(minimal)", translator.FormatGemini, `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`},
	} {
		upstream = nil
		req := coreexecutor.Request{Model: tc.model, Payload: []byte(tc.body)}
		if _, errExecute := s.coreManager.Execute(ctx, []string{"vertex"}, req, coreexecutor.Options{SourceFormat: tc.format}); errExecute != nil {
			t.Fatal(errExecute)
		}
		thinkingConfig := ojson.GetBytes(upstream, "generationConfig.thinkingConfig")
		if thinkingConfig.Get("thinkingLevel").String() != "minimal" || thinkingConfig.Get("thinkingBudget").Exists() {
			t.Fatalf("%s: unexpected upstream thinking config: %s", tc.model, thinkingConfig.Raw)
		}
	}
}

func TestVertexUnknownGeminiThinkingPassthrough(t *testing.T) {
	const id = "gemini-future-preview"
	models := appendVertexServiceAccountModels(nil, &coreauth.Auth{}, nil, []string{id, "imagen-9.0-generate-001"})
	if len(models) != 2 || models[0].UserDefined || models[0].Thinking != nil || !models[0].ThinkingUnknown || models[1].ThinkingUnknown {
		t.Fatalf("unexpected discovered capabilities: %+v", models)
	}
	reg := GlobalModelRegistry()
	reg.RegisterClient(t.Name(), "vertex", models)
	t.Cleanup(func() { reg.UnregisterClient(t.Name()) })
	for _, field := range []string{`"thinkingBudget":0`, `"thinkingBudget":2048`, `"thinkingLevel":"high"`} {
		body := []byte(`{"generationConfig":{"thinkingConfig":{` + field + `}}}`)
		got, errApply := thinking.ApplyThinking(body, id, "gemini", "gemini", "vertex")
		if errApply != nil || ojson.GetBytes(got, "generationConfig.thinkingConfig").Raw != "{"+field+"}" {
			t.Fatalf("lost explicit %s: got %s, err=%v", field, got, errApply)
		}
	}
}

func TestVertexDiscoveredModelMetadata(t *testing.T) {
	const known = "gemini-2.5-pro"
	static := registry.LookupStaticModelInfo(known)
	if static == nil || static.InputTokenLimit == 0 {
		t.Fatalf("missing static model %q", known)
	}
	a := &coreauth.Auth{Metadata: map[string]any{"models": "custom"}}
	models := appendVertexServiceAccountModels(nil, a, nil, []string{"CUSTOM", known, "gemini-9.0-pro", "GEMINI-9.0-PRO", "imagen-4.0-generate-001"})
	if len(models) != 4 || !models[0].UserDefined || models[0].Thinking == nil {
		t.Fatalf("configured model lost priority or defaults: %+v", models)
	}
	if m := models[1]; m.UserDefined || m.Type != "vertex" || m.InputTokenLimit != static.InputTokenLimit ||
		m.OutputTokenLimit != static.OutputTokenLimit || !slices.Equal(m.SupportedInputModalities, static.SupportedInputModalities) ||
		!reflect.DeepEqual(m.Thinking, static.Thinking) {
		t.Fatalf("lost static capabilities: %+v", m)
	}
	if m := models[2]; m.UserDefined || m.Thinking != nil || m.ID != "gemini-9.0-pro" || m.OwnedBy != "google" {
		t.Fatalf("unexpected inferred capabilities: %+v", m)
	}
	if m := models[3]; m.UserDefined || m.ThinkingUnknown || m.Thinking != nil || !slices.Contains(m.SupportedGenerationMethods, "predict") {
		t.Fatalf("non-thinking model lost its capabilities: %+v", m)
	}
}

func TestVertexDiscoveryLimitsConcurrentLookups(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, template := newVertexDiscoveryService(t)
		const limit = modelRegistrationMaxWorkersPerCategory
		var tokens, lists atomic.Int32
		release := make(chan struct{})
		rt := vertexListTransport(func(r *http.Request) (*http.Response, error) {
			body := `{}`
			if r.URL.Host == "oauth2.googleapis.com" {
				tokens.Add(1)
				body = `{"access_token":"mock","expires_in":3600,"token_type":"Bearer"}`
			} else {
				lists.Add(1)
				select {
				case <-r.Context().Done():
					return nil, r.Context().Err()
				case <-release:
				}
			}
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
		})
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", rt)
		register := func(ctx context.Context, n int) string {
			a := template.Clone()
			a.ID = fmt.Sprintf("%s-%d", template.ID, n)
			registered, errRegister := s.coreManager.Register(ctx, a)
			if errRegister != nil {
				t.Fatal(errRegister)
			}
			t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(a.ID) })
			s.registerModelsForAuth(ctx, registered)
			return a.ID
		}
		for i := range limit {
			register(ctx, i)
		}
		synctest.Wait()
		queued, cancel := context.WithCancel(ctx)
		cancelledID := register(queued, limit)
		nextID := register(ctx, limit+1)
		synctest.Wait()
		if tokens.Load() != limit || lists.Load() != limit || !GlobalModelRegistry().ClientSupportsModel(nextID, "custom") {
			t.Fatalf("expected bounded discovery and immediate registration, tokens=%d lists=%d", tokens.Load(), lists.Load())
		}
		cancel()
		synctest.Wait()
		if s.vertexCatalog(cancelledID) != nil {
			t.Fatal("cancelled lookup still waiting for a slot")
		}
		close(release)
		synctest.Wait()
		if tokens.Load() != limit+1 || lists.Load() != limit+1 {
			t.Fatalf("expected only the remaining queued lookup to run, tokens=%d lists=%d", tokens.Load(), lists.Load())
		}
	})
}

func TestVertexDiscoveryLifecycle(t *testing.T) {
	for _, action := range []string{"disabled", "provider changed", "home", "already removed", "shutdown"} {
		t.Run(action, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, a := newVertexDiscoveryService(t)
				var calls int
				cancelled, release := make(chan struct{}), make(chan struct{})
				rt := vertexListTransport(func(r *http.Request) (*http.Response, error) {
					// Cover cancellation during both the token exchange and the list request.
					if action != "disabled" && r.URL.Host == "oauth2.googleapis.com" {
						return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}},
							Body: io.NopCloser(strings.NewReader(`{"access_token":"test-token","expires_in":3600,"token_type":"Bearer"}`))}, nil
					}
					calls++
					<-r.Context().Done()
					close(cancelled)
					<-release
					return nil, r.Context().Err()
				})
				ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", rt)
				s.registerModelsForAuth(ctx, a)
				synctest.Wait()
				if calls != 1 {
					t.Fatal("expected a pending discovery")
				}
				stopped := make(chan error, 1)
				switch action {
				case "disabled", "provider changed":
					next := a.Clone()
					if action == "disabled" {
						next.Disabled = true
					} else {
						next.Provider = "google-ultra"
					}
					updated, errUpdate := s.coreManager.Update(ctx, next)
					if errUpdate != nil {
						t.Fatal(errUpdate)
					}
					s.registerModelsForAuth(ctx, updated)
				case "home":
					cfg := &config.Config{}
					cfg.Home.Enabled = true
					s.cfgMu.Lock()
					s.cfg = cfg
					s.cfgMu.Unlock()
					s.registerModelsForAuth(ctx, a)
				case "already removed":
					s.coreManager.Remove(ctx, a.ID)
					s.applyCoreAuthRemoval(ctx, a.ID)
				case "shutdown":
					go func() { stopped <- s.Shutdown(ctx) }()
				}
				synctest.Wait()
				select {
				case <-cancelled:
				default:
					t.Fatal("lookup was not cancelled")
				}
				if len(stopped) != 0 {
					t.Fatal("Shutdown returned before the discovery worker exited")
				}
				close(release)
				if action == "shutdown" {
					if errShutdown := <-stopped; errShutdown != nil {
						t.Fatal(errShutdown)
					}
					s.registerModelsForAuth(ctx, a)
				}
				synctest.Wait()
				if calls != 1 || s.vertexCatalog(a.ID) != nil {
					t.Fatal("discovery restarted or retained a stale entry")
				}
			})
		})
	}
}

func TestVertexDiscoveryRechecksAuthAfterReservation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, a := newVertexDiscoveryService(t)
		key, ok := vertexKey(a, s.currentConfig())
		if !ok {
			t.Fatal("expected a service account")
		}
		rt := vertexListTransport(func(*http.Request) (*http.Response, error) {
			t.Error("stale registration reached upstream")
			return nil, context.Canceled
		})
		ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", rt)
		// Registration published before removal, but its deferred lookup starts later.
		s.applyCoreAuthRemoval(ctx, a.ID)
		s.startVertexDiscovery(ctx, a.ID, key)
		synctest.Wait()
		if s.vertexCatalog(a.ID) != nil {
			t.Fatal("stale reservation survived removal")
		}
	})
}

func TestVertexDiscoveryProxyChangeBypassesNegativeCache(t *testing.T) {
	for _, source := range []string{"credential", "global"} {
		t.Run(source, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, a := newVertexDiscoveryService(t)
				oldAuth, oldConfig := a.Clone(), &config.Config{}
				if source == "credential" {
					oldAuth.ProxyURL = "http://old.example.org"
				} else {
					oldConfig.ProxyURL = "http://old.example.org"
				}
				key, ok := vertexKey(oldAuth, oldConfig)
				if !ok {
					t.Fatal("expected a service account")
				}
				s.vertexCatalogs = map[string]*vertexCatalog{a.ID: {key: key, expires: time.Now().Add(5 * time.Minute)}}
				calls := 0
				rt := vertexListTransport(func(*http.Request) (*http.Response, error) {
					calls++
					return nil, context.Canceled
				})
				ctx := context.WithValue(context.Background(), "cliproxy.roundtripper", rt)
				s.registerModelsForAuth(ctx, a)
				synctest.Wait()
				if calls != 1 {
					t.Fatalf("expected immediate retry after proxy change, got %d calls", calls)
				}
			})
		})
	}
}
