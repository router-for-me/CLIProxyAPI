package management

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/codex"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

type siwcExchangeInput struct {
	code, clientID, redirect, deviceID string
	pkce                               *codex.PKCECodes
}

type testSIWCOAuth struct {
	calls   atomic.Int32
	inputs  chan siwcExchangeInput
	release chan struct{}
	err     error
}

func (s *testSIWCOAuth) GenerateSIWCAuthURL(state, nonce, deviceID, redirect string, pkce *codex.PKCECodes) (string, error) {
	return codex.NewCodexAuth(nil).GenerateSIWCAuthURL(state, nonce, deviceID, redirect, pkce)
}

func (s *testSIWCOAuth) GenerateSIWCReauthURL(clientID, state, nonce, deviceID, redirect string, pkce *codex.PKCECodes) (string, error) {
	return codex.NewCodexAuth(nil).GenerateSIWCReauthURL(clientID, state, nonce, deviceID, redirect, pkce)
}

func (s *testSIWCOAuth) ExchangeSIWCCodeForTokens(ctx context.Context, code, clientID, redirect, deviceID string, pkce *codex.PKCECodes) (*codex.CodexSIWCTokenData, error) {
	s.calls.Add(1)
	s.inputs <- siwcExchangeInput{code, clientID, redirect, deviceID, pkce}
	if s.release != nil {
		// Deliberately ignore cancellation to prove the commit gate rejects a
		// successful but late upstream result after cancellation or expiration.
		<-s.release
	}
	if s.err != nil {
		return nil, s.err
	}
	return &codex.CodexSIWCTokenData{AccessToken: "new-siwc", RefreshToken: "new-siwc-refresh", ClientID: clientID, DeviceID: deviceID, Expire: "2035-01-01T00:00:00Z", ExpiresAt: "2035-01-01T00:00:00Z"}, nil
}

type siwcFixture struct {
	h       *Handler
	router  *gin.Engine
	manager *coreauth.Manager
	auth    *coreauth.Auth
	path    string
	service *testSIWCOAuth
	store   *oauthSessionStore
	unblock func()
}

func setupSIWCFlow(t *testing.T, blocked bool) *siwcFixture {
	t.Helper()
	store := newOAuthSessionStore(time.Minute)
	replaceOAuthSessionStoreForTest(t, store)
	dir := t.TempDir()
	path := filepath.Join(dir, "codex.json")
	metadata := map[string]any{"type": "codex", "access_token": "outer", "refresh_token": "outer-refresh", "account_id": "account", "note": "keep", "siwc": map[string]any{"device_id": "e61bbe28-07ef-466d-8e5d-a344f94ab305"}}
	if errWrite := codex.WriteJSONFileAtomic(path, metadata); errWrite != nil {
		t.Fatal(errWrite)
	}
	cfg := &config.Config{AuthDir: dir}
	manager := coreauth.NewManager(nil, nil, nil)
	manager.SetConfig(cfg)
	auth, errRegister := manager.Register(context.Background(), &coreauth.Auth{ID: "codex.json", FileName: "codex.json", Provider: "codex", Metadata: metadata, Attributes: map[string]string{"path": path}, Status: coreauth.StatusActive})
	if errRegister != nil {
		t.Fatal(errRegister)
	}
	service := &testSIWCOAuth{inputs: make(chan siwcExchangeInput, 4)}
	if blocked {
		service.release = make(chan struct{})
	}
	var once sync.Once
	unblock := func() {
		once.Do(func() {
			if service.release != nil {
				close(service.release)
			}
		})
	}
	h := &Handler{cfg: cfg, authManager: manager, siwcOAuthFactory: func(*config.Config, string) siwcOAuthService { return service }}
	router := gin.New()
	router.POST("/bind", h.StartSIWCBind)
	router.GET("/siwc-status", h.GetSIWCStatus)
	router.POST("/callback", h.PostOAuthCallbackV8)
	router.GET("/callback", h.GetOAuthCallbackV8)
	router.POST("/legacy-callback", h.PostOAuthCallback)
	router.GET("/status", h.GetAuthStatus)
	router.DELETE("/session", h.CancelAuthSession)
	t.Cleanup(func() {
		unblock()
		store.mu.Lock()
		var flows []*siwcBindSession
		for _, session := range store.sessions {
			if session.SIWC != nil {
				flows = append(flows, session.SIWC)
			}
		}
		store.mu.Unlock()
		for _, flow := range flows {
			flow.cancel()
			flow.mu.Lock()
			done := flow.exchangeDone
			flow.mu.Unlock()
			if done != nil {
				<-done
			}
		}
	})
	return &siwcFixture{h, router, manager, auth, path, service, store, unblock}
}

func siwcRequest(t *testing.T, router http.Handler, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	data, errJSON := json.Marshal(body)
	if errJSON != nil {
		t.Fatal(errJSON)
	}
	req := httptest.NewRequest(method, path, strings.NewReader(string(data)))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	return w
}

func (f *siwcFixture) start(t *testing.T) (string, *siwcBindSession) {
	t.Helper()
	w := siwcRequest(t, f.router, http.MethodPost, "/bind", map[string]any{"name": f.auth.FileName})
	if w.Code != http.StatusOK {
		t.Fatalf("start: %d %s", w.Code, w.Body.String())
	}
	var response struct {
		URL, State, Flow string
		ExpiresIn        int `json:"expires_in"`
	}
	if errJSON := json.Unmarshal(w.Body.Bytes(), &response); errJSON != nil {
		t.Fatal(errJSON)
	}
	if response.Flow != "siwc_bind" || response.ExpiresIn != 300 {
		t.Fatalf("unexpected response: %s", w.Body.String())
	}
	u, errURL := url.Parse(response.URL)
	if errURL != nil {
		t.Fatal(errURL)
	}
	session, ok := f.store.Get(response.State)
	if !ok || session.SIWC == nil {
		t.Fatal("missing SIWC session")
	}
	q := u.Query()
	if session.SIWC.savedClientID != "" {
		if q.Get("client_id") != session.SIWC.savedClientID || q.Has("agent_name_hint") {
			t.Fatalf("reauth authorization URL did not reuse saved client_id or kept agent_name_hint: %s", response.URL)
		}
	} else if q.Get("client_id") != codex.SIWCDynamicClientID || q.Get("agent_name_hint") == "" {
		t.Fatalf("initial SIWC authorization URL missing dynamic registration parameters: %s", response.URL)
	}
	if q.Get("redirect_uri") != codex.SIWCRedirectURI || q.Get("nonce") == "" || q.Get("code_challenge") == "" {
		t.Fatal("missing SIWC authorization parameters")
	}
	if strings.Contains(w.Body.String(), session.SIWC.pkce.CodeVerifier) {
		t.Fatal("PKCE verifier exposed")
	}
	return response.State, session.SIWC
}

func siwcCallbackURL(state string) string {
	return codex.SIWCRedirectURI + "?" + url.Values{"state": {state}, "code": {"issued-code"}, "client_id": {"oaiapp_issued"}}.Encode()
}

func waitSIWCExchange(t *testing.T, flow *siwcBindSession) {
	t.Helper()
	flow.mu.Lock()
	done := flow.exchangeDone
	flow.mu.Unlock()
	if done == nil {
		t.Fatal("exchange did not start")
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("exchange did not finish")
	}
}

func TestSIWCBindCallbackFormsAndSummary(t *testing.T) {
	for _, form := range []string{"redirect", "json", "get"} {
		t.Run(form, func(t *testing.T) {
			f := setupSIWCFlow(t, false)
			state, flow := f.start(t)
			var w *httptest.ResponseRecorder
			switch form {
			case "redirect":
				w = siwcRequest(t, f.router, http.MethodPost, "/callback", map[string]any{"provider": "codex", "redirect_url": siwcCallbackURL(state)})
			case "json":
				w = siwcRequest(t, f.router, http.MethodPost, "/callback", map[string]any{"state": state, "code": "issued-code", "client_id": "oaiapp_issued"})
			case "get":
				w = siwcRequest(t, f.router, http.MethodGet, "/callback?"+url.Values{"state": {state}, "code": {"issued-code"}, "client_id": {"oaiapp_issued"}}.Encode(), nil)
			}
			if w.Code != http.StatusOK {
				t.Fatalf("callback: %d %s", w.Code, w.Body.String())
			}
			waitSIWCExchange(t, flow)
			input := <-f.service.inputs
			if input.clientID != "oaiapp_issued" || input.code != "issued-code" || input.redirect != codex.SIWCRedirectURI || input.deviceID != "e61bbe28-07ef-466d-8e5d-a344f94ab305" || input.pkce == nil {
				t.Fatal("exchange lost server context or dynamic client_id")
			}
			if status := performOAuthStatusRequest(t, f.router, state); status.Status != "ok" {
				t.Fatalf("status: %#v", status)
			}
			got, _ := f.manager.GetByID(f.auth.ID)
			if got.Metadata["access_token"] != "outer" || got.Metadata["note"] != "keep" || got.Metadata["use_siwc"] != true {
				t.Fatal("binding corrupted outer credential")
			}
			entry := f.h.buildAuthFileEntry(got, authFileQuotaContext{v8: true})
			if entry["siwc_bound"] != true || entry["use_siwc"] != true || entry["siwc_status"] != "valid" || entry["siwc_bind_supported"] != true || entry["siwc_expires_at"] != "2035-01-01T00:00:00Z" {
				t.Fatalf("missing summary: %#v", entry)
			}
			encoded, _ := json.Marshal(entry)
			if strings.Contains(string(encoded), "new-siwc") || strings.Contains(string(encoded), "oaiapp_issued") {
				t.Fatal("credential secrets exposed in summary")
			}
			legacy := f.h.buildAuthFileEntry(got, authFileQuotaContext{})
			if _, exists := legacy["siwc_bound"]; exists {
				t.Fatal("v0 response changed")
			}
			if CancelOAuthSession(state) {
				t.Fatal("completed binding cancelled")
			}
		})
	}
}

func TestSIWCBindRejectsInvalidCallbacksWithoutExchange(t *testing.T) {
	f := setupSIWCFlow(t, false)
	state, _ := f.start(t)
	cases := []map[string]any{
		{"state": state, "code": "code"},
		{"state": state, "client_id": "client"},
		{"state": state, "code": "code", "client_id": "client", "provider": "claude"},
		{"state": state, "redirect_url": siwcCallbackURL("other-state")},
		{"state": state, "redirect_url": strings.Replace(siwcCallbackURL(state), "127.0.0.1", "evil.example", 1)},
		{"redirect_url": siwcCallbackURL(state) + "&client_id=other"},
		{"state": state, "client_id": "other", "redirect_url": siwcCallbackURL(state)},
	}
	for _, body := range cases {
		w := siwcRequest(t, f.router, http.MethodPost, "/callback", body)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("invalid callback: %d %s", w.Code, w.Body.String())
		}
	}
	w := siwcRequest(t, f.router, http.MethodGet, "/callback?state="+state+"&code=code&client_id=first&client_id=second", nil)
	if w.Code != http.StatusBadRequest {
		t.Fatal("duplicate GET callback parameters accepted")
	}
	if f.service.calls.Load() != 0 || !f.store.IsPending(state, "codex") {
		t.Fatal("invalid callback consumed pending session")
	}
}

func TestSIWCBindDuplicateAndCancellation(t *testing.T) {
	f := setupSIWCFlow(t, true)
	state, flow := f.start(t)
	duplicate := siwcRequest(t, f.router, http.MethodPost, "/bind", map[string]any{"name": f.auth.FileName})
	if duplicate.Code != http.StatusConflict {
		t.Fatal("parallel binding accepted for same target")
	}
	body := map[string]any{"redirect_url": siwcCallbackURL(state)}
	if w := siwcRequest(t, f.router, http.MethodPost, "/callback", body); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	<-f.service.inputs
	if status := performOAuthStatusRequest(t, f.router, state); status.Status != "wait" {
		t.Fatal("callback acceptance reported success before persistence")
	}
	if w := siwcRequest(t, f.router, http.MethodPost, "/callback", body); w.Code != http.StatusConflict {
		t.Fatal("duplicate callback accepted")
	}
	if !CancelOAuthSession(state) {
		t.Fatal("inflight binding could not be cancelled")
	}
	f.unblock()
	waitSIWCExchange(t, flow)
	got, _ := f.manager.GetByID(f.auth.ID)
	if got.Metadata["use_siwc"] == true || f.service.calls.Load() != 1 {
		t.Fatal("cancelled or duplicate exchange committed")
	}
	if w := siwcRequest(t, f.router, http.MethodPost, "/callback", body); w.Code != http.StatusNotFound {
		t.Fatal("cancelled callback accepted")
	}
}

func TestSIWCBindRejectsLateResults(t *testing.T) {
	for _, change := range []string{"expire", "delete", "reimport", "exchange-error"} {
		t.Run(change, func(t *testing.T) {
			f := setupSIWCFlow(t, true)
			if change == "exchange-error" {
				f.service.err = errors.New("upstream contains secret-token")
			}
			state, flow := f.start(t)
			w := siwcRequest(t, f.router, http.MethodPost, "/callback", map[string]any{"redirect_url": siwcCallbackURL(state)})
			if w.Code != http.StatusOK {
				t.Fatal(w.Body.String())
			}
			<-f.service.inputs
			switch change {
			case "expire":
				f.store.mu.Lock()
				session := f.store.sessions[state]
				session.ExpiresAt = time.Now().Add(-time.Hour)
				f.store.sessions[state] = session
				f.store.mu.Unlock()
			case "delete":
				if errRemove := os.Remove(f.path); errRemove != nil {
					t.Fatal(errRemove)
				}
			case "reimport":
				f.manager.Remove(context.Background(), f.auth.ID)
				if _, errRegister := f.manager.Register(context.Background(), f.auth.Clone()); errRegister != nil {
					t.Fatal(errRegister)
				}
			}
			f.unblock()
			waitSIWCExchange(t, flow)
			got, _ := f.manager.GetByID(f.auth.ID)
			if got.Metadata["use_siwc"] == true {
				t.Fatal("late binding committed")
			}
			status := performOAuthStatusRequest(t, f.router, state)
			if status.Status != "error" || strings.Contains(status.Error, "secret-token") {
				t.Fatalf("unsafe status: %#v", status)
			}
		})
	}
}

func TestSIWCBindCommitSurvivesSessionExpiry(t *testing.T) {
	f := setupSIWCFlow(t, false)
	state, flow := f.start(t)
	if !f.store.claimSIWCCommit(state, flow) {
		t.Fatal("commit could not be claimed")
	}
	f.store.mu.Lock()
	session := f.store.sessions[state]
	session.ExpiresAt = time.Now().Add(-time.Hour)
	f.store.sessions[state] = session
	f.store.mu.Unlock()
	if _, ok := f.store.Get(state); !ok {
		t.Fatal("in-progress commit expired before reporting its outcome")
	}
	if f.store.CompleteProvider("codex", oauthSessionSourceBuiltin) != 0 {
		t.Fatal("ordinary provider completion consumed SIWC binding")
	}
	f.store.Complete(state)
	if status := performOAuthStatusRequest(t, f.router, state); status.Status != "ok" {
		t.Fatalf("committed session lost outcome: %#v", status)
	}
	if session, ok := f.store.Get(state); !ok || session.SIWCCommitting {
		t.Fatal("commit claim was not released")
	}
}

func TestSIWCBindOAuthErrorAndEligibility(t *testing.T) {
	f := setupSIWCFlow(t, false)
	for _, kind := range []string{"config", "runtime", "api-key", "missing-outer", "other-provider"} {
		candidate := f.auth.Clone()
		switch kind {
		case "config":
			candidate.Attributes["source_backend"] = "config"
		case "runtime":
			candidate.Attributes["runtime_only"] = "true"
		case "api-key":
			candidate.Attributes["api_key"] = "key"
		case "missing-outer":
			delete(candidate.Metadata, "refresh_token")
		case "other-provider":
			candidate.Provider = "claude"
		}
		if siwcBindEligible(candidate) {
			t.Fatalf("%s unexpectedly eligible", kind)
		}
	}
	state, _ := f.start(t)
	w := siwcRequest(t, f.router, http.MethodPost, "/callback", map[string]any{"state": state, "error": "access_denied: secret-data"})
	if w.Code != http.StatusOK || f.service.calls.Load() != 0 {
		t.Fatalf("error callback triggered exchange: %d", w.Code)
	}
	if status := performOAuthStatusRequest(t, f.router, state); status.Status != "error" || strings.Contains(status.Error, "secret-data") {
		t.Fatalf("unsafe OAuth error: %#v", status)
	}
}

func TestSIWCBindRejectsLegacyCallback(t *testing.T) {
	f := setupSIWCFlow(t, false)
	state, flow := f.start(t)
	w := siwcRequest(t, f.router, http.MethodPost, "/legacy-callback", map[string]any{"state": state, "code": "issued-code"})
	if w.Code != http.StatusConflict {
		t.Fatalf("legacy callback: %d %s", w.Code, w.Body.String())
	}
	path := filepath.Join(filepath.Dir(f.path), ".oauth-codex-"+state+".oauth")
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("legacy callback created a file: %v", err)
	}
	if !f.store.IsPending(state, "codex") || f.service.calls.Load() != 0 {
		t.Fatal("legacy callback consumed the SIWC session")
	}
	w = siwcRequest(t, f.router, http.MethodPost, "/callback", map[string]any{"redirect_url": siwcCallbackURL(state)})
	if w.Code != http.StatusOK {
		t.Fatalf("v8 retry: %d %s", w.Code, w.Body.String())
	}
	waitSIWCExchange(t, flow)
}

func TestSIWCBindRejectsCredentialSymlinkAtStart(t *testing.T) {
	f := setupSIWCFlow(t, false)
	target := filepath.Join(filepath.Dir(f.path), "target.json")
	if err := os.Rename(f.path, target); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, f.path); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	w := siwcRequest(t, f.router, http.MethodPost, "/bind", map[string]any{"name": f.auth.FileName})
	if w.Code != http.StatusBadRequest {
		t.Fatalf("symlink accepted: %d %s", w.Code, w.Body.String())
	}
	f.store.mu.Lock()
	defer f.store.mu.Unlock()
	if len(f.store.sessions) != 0 || f.service.calls.Load() != 0 {
		t.Fatal("symlink rejection created an OAuth session or exchanged tokens")
	}
}

func TestSIWCBindTargetValidationAndLegacyCallback(t *testing.T) {
	f := setupSIWCFlow(t, false)
	for _, name := range []string{"", "../codex.json", "missing.json", f.path} {
		w := siwcRequest(t, f.router, http.MethodPost, "/bind", map[string]any{"name": name})
		if w.Code != http.StatusBadRequest && w.Code != http.StatusNotFound {
			t.Fatalf("invalid name accepted: %q %d", name, w.Code)
		}
	}
	RegisterOAuthSession("ordinary", "codex")
	w := siwcRequest(t, f.router, http.MethodPost, "/callback", map[string]any{"state": "ordinary", "code": "ordinary-code"})
	if w.Code != http.StatusOK {
		t.Fatalf("ordinary v8 callback regressed: %s", w.Body.String())
	}
	data, errRead := os.ReadFile(filepath.Join(filepath.Dir(f.path), ".oauth-codex-ordinary.oauth"))
	if errRead != nil || !strings.Contains(string(data), "ordinary-code") {
		t.Fatal("ordinary callback file missing")
	}
}

func TestSIWCBindRelativeAuthDirCommit(t *testing.T) {
	t.Chdir(t.TempDir())
	if errMkdir := os.Mkdir("auths", 0o700); errMkdir != nil {
		t.Fatal(errMkdir)
	}
	f := setupSIWCFlow(t, false)
	relPath := filepath.Join("auths", "codex.json")
	raw, errRead := os.ReadFile(f.path)
	if errRead != nil {
		t.Fatal(errRead)
	}
	if errWrite := os.WriteFile(relPath, raw, 0o600); errWrite != nil {
		t.Fatal(errWrite)
	}
	f.h.cfg.AuthDir = "./auths"
	f.manager.SetConfig(f.h.cfg)
	f.auth.Attributes["path"] = relPath
	f.auth.Attributes["source"] = relPath
	if _, errUpdate := f.manager.Update(context.Background(), f.auth); errUpdate != nil {
		t.Fatal(errUpdate)
	}
	state, flow := f.start(t)
	w := siwcRequest(t, f.router, http.MethodPost, "/callback", map[string]any{"provider": "codex", "redirect_url": siwcCallbackURL(state)})
	if w.Code != http.StatusOK {
		t.Fatalf("callback: %d %s", w.Code, w.Body.String())
	}
	waitSIWCExchange(t, flow)
	if status := performOAuthStatusRequest(t, f.router, state); status.Status != "ok" {
		t.Fatalf("status: %#v", status)
	}
}

func TestSIWCBindRejectsReplacedAccount(t *testing.T) {
	for _, mode := range []string{"legacy-upload", "watcher-update"} {
		t.Run(mode, func(t *testing.T) {
			f := setupSIWCFlow(t, false)
			f.router.POST("/legacy", f.h.UploadAuthFile)
			state, flow := f.start(t)
			replacement := map[string]any{
				"type":          "codex",
				"access_token":  "outer-b",
				"refresh_token": "outer-refresh-b",
				"account_id":    "account-b",
			}
			switch mode {
			case "legacy-upload":
				wUpload := siwcRequest(t, f.router, http.MethodPost, "/legacy?name=codex.json", replacement)
				if wUpload.Code != http.StatusOK {
					t.Fatalf("legacy upload: %d %s", wUpload.Code, wUpload.Body.String())
				}
			case "watcher-update":
				if errWrite := codex.WriteJSONFileAtomic(f.path, replacement); errWrite != nil {
					t.Fatal(errWrite)
				}
				replaced := f.auth.Clone()
				replaced.RegistrationEpoch = 0
				replaced.Metadata = replacement
				if _, errUpdate := f.manager.Update(context.Background(), replaced); errUpdate != nil {
					t.Fatal(errUpdate)
				}
			}
			w := siwcRequest(t, f.router, http.MethodPost, "/callback", map[string]any{"provider": "codex", "redirect_url": siwcCallbackURL(state)})
			if w.Code != http.StatusOK {
				t.Fatalf("callback: %d %s", w.Code, w.Body.String())
			}
			waitSIWCExchange(t, flow)
			if status := performOAuthStatusRequest(t, f.router, state); status.Status != "error" {
				t.Fatalf("expected error status for replaced account, got %#v", status)
			}
			got, _ := f.manager.GetByID(f.auth.ID)
			if got.Metadata["account_id"] != "account-b" || got.Metadata["use_siwc"] == true || got.Metadata["siwc"] != nil {
				t.Fatalf("binding mixed SIWC tokens into replaced account in memory: %#v", got.Metadata)
			}
			diskData, errRead := os.ReadFile(f.path)
			if errRead != nil {
				t.Fatal(errRead)
			}
			var disk map[string]any
			if errJSON := json.Unmarshal(diskData, &disk); errJSON != nil {
				t.Fatal(errJSON)
			}
			if disk["account_id"] != "account-b" || disk["use_siwc"] == true || disk["siwc"] != nil {
				t.Fatalf("binding mixed SIWC tokens into replaced account on disk: %#v", disk)
			}
		})
	}
}

type siwcCommitWindowContext struct {
	context.Context
	errCalls atomic.Int32
	onCall   int32
	hook     func()
}

func (c *siwcCommitWindowContext) Err() error {
	if c.errCalls.Add(1) == c.onCall && c.hook != nil {
		c.hook()
	}
	return c.Context.Err()
}

type siwcUploadProgressContext struct {
	context.Context
	valueOnce sync.Once
	valueCh   chan struct{}
	doneOnce  sync.Once
	doneCh    chan struct{}
}

func (c *siwcUploadProgressContext) Value(key any) any {
	c.valueOnce.Do(func() {
		close(c.valueCh)
	})
	return c.Context.Value(key)
}

func (c *siwcUploadProgressContext) Done() <-chan struct{} {
	c.doneOnce.Do(func() {
		close(c.doneCh)
	})
	return c.Context.Done()
}

func TestSIWCBindLegacyUploadDuringCommitWindow(t *testing.T) {
	f := setupSIWCFlow(t, false)
	f.router.POST("/legacy", f.h.UploadAuthFile)
	state, flow := f.start(t)

	uploadedBody := map[string]any{
		"type":          "codex",
		"access_token":  "uploaded-outer",
		"refresh_token": "uploaded-refresh",
		"account_id":    "account",
		"note":          "uploaded-during-commit",
	}
	rawBody, errMarshal := json.Marshal(uploadedBody)
	if errMarshal != nil {
		t.Fatal(errMarshal)
	}

	reachedMutation := make(chan struct{})
	reachedUpsert := make(chan struct{})
	uploadDone := make(chan *httptest.ResponseRecorder, 1)

	flow.mu.Lock()
	flow.ctx = &siwcCommitWindowContext{
		Context: flow.ctx,
		onCall:  6,
		hook: func() {
			go func() {
				req := httptest.NewRequest(http.MethodPost, "/legacy?name=codex.json", strings.NewReader(string(rawBody)))
				req.Header.Set("Content-Type", "application/json")
				req = req.WithContext(&siwcUploadProgressContext{
					Context: req.Context(),
					valueCh: reachedMutation,
					doneCh:  reachedUpsert,
				})
				w := httptest.NewRecorder()
				f.router.ServeHTTP(w, req)
				uploadDone <- w
			}()
			<-reachedMutation
			for range 500 {
				select {
				case <-reachedUpsert:
					return
				default:
					runtime.Gosched()
				}
			}
		},
	}
	flow.mu.Unlock()

	w := siwcRequest(t, f.router, http.MethodPost, "/callback", map[string]any{"provider": "codex", "redirect_url": siwcCallbackURL(state)})
	if w.Code != http.StatusOK {
		t.Fatalf("callback: %d %s", w.Code, w.Body.String())
	}
	waitSIWCExchange(t, flow)
	if status := performOAuthStatusRequest(t, f.router, state); status.Status != "ok" {
		t.Fatalf("expected bind commit to finish before locked upload replaced file, got %#v", status)
	}

	var wUpload *httptest.ResponseRecorder
	select {
	case wUpload = <-uploadDone:
	case <-time.After(5 * time.Second):
		t.Fatal("legacy upload did not finish")
	}
	if wUpload.Code != http.StatusOK {
		t.Fatalf("legacy upload status = %d, body = %s", wUpload.Code, wUpload.Body.String())
	}

	diskData, errRead := os.ReadFile(f.path)
	if errRead != nil {
		t.Fatal(errRead)
	}
	var disk map[string]any
	if errJSON := json.Unmarshal(diskData, &disk); errJSON != nil {
		t.Fatal(errJSON)
	}
	got, ok := f.manager.GetByID(f.auth.ID)
	if !ok || got == nil {
		t.Fatal("missing auth in manager after upload")
	}
	if disk["note"] != "uploaded-during-commit" || disk["access_token"] != "uploaded-outer" {
		t.Fatalf("SIWC bind overwrote legacy upload on disk: %#v", disk)
	}
	if got.Metadata["note"] != "uploaded-during-commit" || got.Metadata["access_token"] != "uploaded-outer" {
		t.Fatalf("unexpected in-memory metadata after upload: %#v", got.Metadata)
	}
	if disk["use_siwc"] != got.Metadata["use_siwc"] {
		t.Fatalf("disk and memory disagree on use_siwc: disk=%v memory=%v", disk["use_siwc"], got.Metadata["use_siwc"])
	}
}

func TestWriteAuthFileWaitsForCodexFileLock(t *testing.T) {
	for _, tc := range []struct {
		name         string
		useSymlink   bool
		uploadedBody map[string]any
	}{
		{
			name:       "codex_upload",
			useSymlink: false,
			uploadedBody: map[string]any{
				"type":          "codex",
				"access_token":  "uploaded-outer",
				"refresh_token": "uploaded-refresh",
				"account_id":    "account",
				"note":          "after-lock",
			},
		},
		{
			name:       "non_codex_replacing_existing_codex",
			useSymlink: false,
			uploadedBody: map[string]any{
				"type":          "claude",
				"access_token":  "claude-access",
				"refresh_token": "claude-refresh",
				"note":          "replaced-provider",
			},
		},
		{
			name:       "symlinked_auth_dir_alias",
			useSymlink: true,
			uploadedBody: map[string]any{
				"type":          "codex",
				"access_token":  "uploaded-outer",
				"refresh_token": "uploaded-refresh",
				"account_id":    "account",
				"note":          "via-symlink-dir",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setupSIWCFlow(t, false)
			f.router.POST("/legacy", f.h.UploadAuthFile)

			lockPath := f.path
			if tc.useSymlink {
				aliasDir := filepath.Join(t.TempDir(), "auths-link")
				if errSymlink := os.Symlink(filepath.Dir(f.path), aliasDir); errSymlink != nil {
					t.Skipf("symlinks unavailable: %v", errSymlink)
				}
				f.h.cfg.AuthDir = aliasDir
				if realPath, errEval := filepath.EvalSymlinks(f.path); errEval == nil {
					lockPath = realPath
				}
			}

			rawBody, errMarshal := json.Marshal(tc.uploadedBody)
			if errMarshal != nil {
				t.Fatal(errMarshal)
			}

			locked := make(chan struct{})
			releaseLock := make(chan struct{})
			var releaseOnce sync.Once
			release := func() {
				releaseOnce.Do(func() {
					close(releaseLock)
				})
			}
			t.Cleanup(release)
			lockDone := make(chan error, 1)
			go func() {
				lockDone <- codex.WithFileLock(lockPath, func() error {
					close(locked)
					<-releaseLock
					return nil
				})
			}()
			<-locked

			reachedMutation := make(chan struct{})
			reachedUpsert := make(chan struct{})
			uploadDone := make(chan *httptest.ResponseRecorder, 1)
			go func() {
				req := httptest.NewRequest(http.MethodPost, "/legacy?name=codex.json", strings.NewReader(string(rawBody)))
				req.Header.Set("Content-Type", "application/json")
				req = req.WithContext(&siwcUploadProgressContext{
					Context: req.Context(),
					valueCh: reachedMutation,
					doneCh:  reachedUpsert,
				})
				w := httptest.NewRecorder()
				f.router.ServeHTTP(w, req)
				uploadDone <- w
			}()
			<-reachedMutation
			for range 200 {
				runtime.Gosched()
			}
			select {
			case <-reachedUpsert:
				t.Fatal("writeAuthFile bypassed codex.WithFileLock and reached upsertAuthRecord while lock was held")
			default:
			}
			diskWhileLocked, errRead := os.ReadFile(f.path)
			if errRead != nil {
				t.Fatal(errRead)
			}
			if strings.Contains(string(diskWhileLocked), tc.uploadedBody["note"].(string)) {
				t.Fatalf("writeAuthFile modified disk while codex.WithFileLock was held: %s", string(diskWhileLocked))
			}

			release()
			select {
			case errLock := <-lockDone:
				if errLock != nil {
					t.Fatal(errLock)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("file lock holder did not finish")
			}
			var wUpload *httptest.ResponseRecorder
			select {
			case wUpload = <-uploadDone:
			case <-time.After(5 * time.Second):
				t.Fatal("legacy upload did not finish")
			}
			if wUpload.Code != http.StatusOK {
				t.Fatalf("legacy upload status = %d, body = %s", wUpload.Code, wUpload.Body.String())
			}
			diskAfter, errReadAfter := os.ReadFile(f.path)
			if errReadAfter != nil {
				t.Fatal(errReadAfter)
			}
			if !strings.Contains(string(diskAfter), tc.uploadedBody["note"].(string)) {
				t.Fatalf("expected uploaded content after lock release, got: %s", string(diskAfter))
			}
		})
	}
}

func startSIWCConnectCountingProxy(t *testing.T, hits *atomic.Int32) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.Error(w, "proxy sentinel intercepted request", http.StatusBadGateway)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestSIWCBindUsesAccountProxyPrecedence(t *testing.T) {
	t.Run("account_proxy_overrides_global_proxy", func(t *testing.T) {
		store := newOAuthSessionStore(time.Minute)
		replaceOAuthSessionStoreForTest(t, store)

		var globalHits atomic.Int32
		var accountHits atomic.Int32
		globalProxy := startSIWCConnectCountingProxy(t, &globalHits)
		accountProxy := startSIWCConnectCountingProxy(t, &accountHits)

		dir := t.TempDir()
		path := filepath.Join(dir, "codex.json")
		metadata := map[string]any{
			"type":          "codex",
			"access_token":  "outer",
			"refresh_token": "outer-refresh",
			"account_id":    "account",
			"proxy_url":     accountProxy.URL,
		}
		if errWrite := codex.WriteJSONFileAtomic(path, metadata); errWrite != nil {
			t.Fatal(errWrite)
		}

		cfg := &config.Config{AuthDir: dir}
		cfg.ProxyURL = globalProxy.URL
		manager := coreauth.NewManager(nil, nil, nil)
		manager.SetConfig(cfg)
		auth, errRegister := manager.Register(context.Background(), &coreauth.Auth{
			ID:         "codex.json",
			FileName:   "codex.json",
			Provider:   "codex",
			ProxyURL:   accountProxy.URL,
			Metadata:   metadata,
			Attributes: map[string]string{"path": path},
			Status:     coreauth.StatusActive,
		})
		if errRegister != nil {
			t.Fatal(errRegister)
		}

		h := &Handler{cfg: cfg, authManager: manager}
		router := gin.New()
		router.POST("/bind", h.StartSIWCBind)
		router.POST("/callback", h.PostOAuthCallbackV8)
		router.GET("/status", h.GetAuthStatus)

		wStart := siwcRequest(t, router, http.MethodPost, "/bind", map[string]any{"name": auth.FileName})
		if wStart.Code != http.StatusOK {
			t.Fatalf("start: %d %s", wStart.Code, wStart.Body.String())
		}
		state := ojson.GetBytes(wStart.Body.Bytes(), "state").String()
		session, ok := store.Get(state)
		if !ok || session.SIWC == nil {
			t.Fatal("missing SIWC session")
		}
		t.Cleanup(func() { CancelOAuthSession(state) })

		wCB := siwcRequest(t, router, http.MethodPost, "/callback", map[string]any{
			"provider":     "codex",
			"redirect_url": siwcCallbackURL(state),
		})
		if wCB.Code != http.StatusOK {
			t.Fatalf("callback: %d %s", wCB.Code, wCB.Body.String())
		}
		waitSIWCExchange(t, session.SIWC)

		if accountHits.Load() == 0 {
			t.Fatalf("expected SIWC token exchange to use account proxy %s, got accountHits=%d globalHits=%d", accountProxy.URL, accountHits.Load(), globalHits.Load())
		}
		if globalHits.Load() != 0 {
			t.Fatalf("expected global proxy not to be used when account proxy is set, got globalHits=%d", globalHits.Load())
		}
	})

	t.Run("unreachable_account_proxy_fails_without_global_fallback", func(t *testing.T) {
		for _, scheme := range []string{"http", "socks5h"} {
			t.Run(scheme, func(t *testing.T) {
				store := newOAuthSessionStore(time.Minute)
				replaceOAuthSessionStoreForTest(t, store)

				var globalHits atomic.Int32
				globalProxy := startSIWCConnectCountingProxy(t, &globalHits)

				ln, errListen := net.Listen("tcp", "127.0.0.1:0")
				if errListen != nil {
					t.Fatal(errListen)
				}
				deadProxyURL := scheme + "://" + ln.Addr().String()
				_ = ln.Close()

				dir := t.TempDir()
				path := filepath.Join(dir, "codex.json")
				metadata := map[string]any{
					"type":          "codex",
					"access_token":  "outer",
					"refresh_token": "outer-refresh",
					"account_id":    "account",
					"proxy_url":     deadProxyURL,
				}
				if errWrite := codex.WriteJSONFileAtomic(path, metadata); errWrite != nil {
					t.Fatal(errWrite)
				}

				cfg := &config.Config{AuthDir: dir}
				cfg.ProxyURL = globalProxy.URL
				manager := coreauth.NewManager(nil, nil, nil)
				manager.SetConfig(cfg)
				auth, errRegister := manager.Register(context.Background(), &coreauth.Auth{
					ID:         "codex.json",
					FileName:   "codex.json",
					Provider:   "codex",
					ProxyURL:   deadProxyURL,
					Metadata:   metadata,
					Attributes: map[string]string{"path": path},
					Status:     coreauth.StatusActive,
				})
				if errRegister != nil {
					t.Fatal(errRegister)
				}

				h := &Handler{cfg: cfg, authManager: manager}
				router := gin.New()
				router.POST("/bind", h.StartSIWCBind)
				router.POST("/callback", h.PostOAuthCallbackV8)
				router.GET("/status", h.GetAuthStatus)

				wStart := siwcRequest(t, router, http.MethodPost, "/bind", map[string]any{"name": auth.FileName})
				if wStart.Code != http.StatusOK {
					t.Fatalf("start: %d %s", wStart.Code, wStart.Body.String())
				}
				state := ojson.GetBytes(wStart.Body.Bytes(), "state").String()
				session, ok := store.Get(state)
				if !ok || session.SIWC == nil {
					t.Fatal("missing SIWC session")
				}
				t.Cleanup(func() { CancelOAuthSession(state) })

				wCB := siwcRequest(t, router, http.MethodPost, "/callback", map[string]any{
					"provider":     "codex",
					"redirect_url": siwcCallbackURL(state),
				})
				if wCB.Code != http.StatusOK {
					t.Fatalf("callback: %d %s", wCB.Code, wCB.Body.String())
				}
				waitSIWCExchange(t, session.SIWC)

				status := performOAuthStatusRequest(t, router, state)
				if status.Status != "error" {
					t.Fatalf("expected error status on unreachable %s account proxy, got %#v", scheme, status)
				}
				if globalHits.Load() != 0 {
					t.Fatalf("expected no fallback to global proxy when %s account proxy fails, got globalHits=%d", scheme, globalHits.Load())
				}
			})
		}
	})
}

func TestSIWCBindProxyEndToEndAndValidation(t *testing.T) {
	cases := []struct {
		name               string
		globalProxyMode    string
		accountProxyMode   string
		wantAccountHits    int32
		wantGlobalHits     int32
		wantDirectHits     int32
		wantPreserveProxy  bool
		wantNoDiskProxyKey bool
	}{
		{
			name:              "account_proxy_without_global_proxy",
			globalProxyMode:   "empty",
			accountProxyMode:  "proxy",
			wantAccountHits:   1,
			wantGlobalHits:    0,
			wantDirectHits:    0,
			wantPreserveProxy: true,
		},
		{
			name:              "account_proxy_overrides_different_global_proxy",
			globalProxyMode:   "proxy",
			accountProxyMode:  "proxy",
			wantAccountHits:   1,
			wantGlobalHits:    0,
			wantDirectHits:    0,
			wantPreserveProxy: true,
		},
		{
			name:               "no_account_proxy_inherits_global_proxy",
			globalProxyMode:    "proxy",
			accountProxyMode:   "empty",
			wantAccountHits:    0,
			wantGlobalHits:     1,
			wantDirectHits:     0,
			wantNoDiskProxyKey: true,
		},
		{
			name:              "disk_proxy_url_used_when_memory_proxy_empty",
			globalProxyMode:   "proxy",
			accountProxyMode:  "disk-only",
			wantAccountHits:   1,
			wantGlobalHits:    0,
			wantDirectHits:    0,
			wantPreserveProxy: true,
		},
		{
			name:               "memory_proxy_fallback_when_disk_missing_proxy_url",
			globalProxyMode:    "proxy",
			accountProxyMode:   "memory-only",
			wantAccountHits:    1,
			wantGlobalHits:     0,
			wantDirectHits:     0,
			wantNoDiskProxyKey: true,
		},
		{
			name:              "direct_account_proxy_bypasses_global_proxy",
			globalProxyMode:   "proxy",
			accountProxyMode:  "direct",
			wantAccountHits:   0,
			wantGlobalHits:    0,
			wantDirectHits:    1,
			wantPreserveProxy: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := newOAuthSessionStore(time.Minute)
			replaceOAuthSessionStoreForTest(t, store)

			var directHits atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("X-Via-Session-Proxy") != "1" {
					directHits.Add(1)
				}
				doc := ojson.NewDocString("{}")
				_ = doc.Set("access_token", "bound-siwc-access")
				_ = doc.Set("refresh_token", "bound-siwc-refresh")
				_ = doc.Set("id_token", "bound-siwc-id")
				_ = doc.Set("expires_in", 3600)
				_ = doc.Set("scope", codex.SIWCScope)
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write(doc.Bytes())
			}))
			t.Cleanup(upstream.Close)
			t.Cleanup(codex.OverrideSIWCTokenEndpointURLForTest(upstream.URL))

			var globalHits atomic.Int32
			var globalProxyURL string
			if tc.globalProxyMode == "proxy" {
				gp := startForwardHTTPProxy(t, &globalHits, "", false)
				t.Cleanup(gp.Close)
				globalProxyURL = gp.URL
			}

			var accountHits atomic.Int32
			var diskProxyURL string
			var authProxyURL string
			switch tc.accountProxyMode {
			case "proxy":
				ap := startForwardHTTPProxy(t, &accountHits, "", false)
				t.Cleanup(ap.Close)
				diskProxyURL = ap.URL
				authProxyURL = ap.URL
			case "disk-only":
				ap := startForwardHTTPProxy(t, &accountHits, "", false)
				t.Cleanup(ap.Close)
				diskProxyURL = ap.URL
			case "memory-only":
				ap := startForwardHTTPProxy(t, &accountHits, "", false)
				t.Cleanup(ap.Close)
				authProxyURL = ap.URL
			case "direct":
				diskProxyURL = "direct"
				authProxyURL = "direct"
			}

			dir := t.TempDir()
			path := filepath.Join(dir, "codex.json")
			metadata := map[string]any{
				"type":          "codex",
				"access_token":  "outer",
				"refresh_token": "outer-refresh",
				"account_id":    "account",
				"note":          "keep-me",
			}
			if diskProxyURL != "" {
				metadata["proxy_url"] = diskProxyURL
			}
			if errWrite := codex.WriteJSONFileAtomic(path, metadata); errWrite != nil {
				t.Fatal(errWrite)
			}

			cfg := &config.Config{AuthDir: dir}
			cfg.ProxyURL = globalProxyURL
			manager := coreauth.NewManager(nil, nil, nil)
			manager.SetConfig(cfg)
			auth, errRegister := manager.Register(context.Background(), &coreauth.Auth{
				ID:         "codex.json",
				FileName:   "codex.json",
				Provider:   "codex",
				ProxyURL:   authProxyURL,
				Metadata:   metadata,
				Attributes: map[string]string{"path": path},
				Status:     coreauth.StatusActive,
			})
			if errRegister != nil {
				t.Fatal(errRegister)
			}

			h := &Handler{cfg: cfg, authManager: manager}
			router := gin.New()
			router.POST("/bind", h.StartSIWCBind)
			router.POST("/callback", h.PostOAuthCallbackV8)
			router.GET("/status", h.GetAuthStatus)

			wStart := siwcRequest(t, router, http.MethodPost, "/bind", map[string]any{"name": auth.FileName})
			if wStart.Code != http.StatusOK {
				t.Fatalf("start: %d %s", wStart.Code, wStart.Body.String())
			}
			state := ojson.GetBytes(wStart.Body.Bytes(), "state").String()
			session, ok := store.Get(state)
			if !ok || session.SIWC == nil {
				t.Fatal("missing SIWC session")
			}
			t.Cleanup(func() { CancelOAuthSession(state) })

			wCB := siwcRequest(t, router, http.MethodPost, "/callback", map[string]any{
				"provider":     "codex",
				"redirect_url": siwcCallbackURL(state),
			})
			if wCB.Code != http.StatusOK {
				t.Fatalf("callback: %d %s", wCB.Code, wCB.Body.String())
			}
			waitSIWCExchange(t, session.SIWC)

			status := performOAuthStatusRequest(t, router, state)
			if status.Status != "ok" {
				t.Fatalf("status = %#v, want ok", status)
			}
			if accountHits.Load() != tc.wantAccountHits {
				t.Fatalf("accountHits = %d, want %d", accountHits.Load(), tc.wantAccountHits)
			}
			if globalHits.Load() != tc.wantGlobalHits {
				t.Fatalf("globalHits = %d, want %d", globalHits.Load(), tc.wantGlobalHits)
			}
			if directHits.Load() != tc.wantDirectHits {
				t.Fatalf("directHits = %d, want %d", directHits.Load(), tc.wantDirectHits)
			}

			got, okGot := manager.GetByID(auth.ID)
			if !okGot || got == nil {
				t.Fatal("missing auth after bind")
			}
			if got.Metadata["note"] != "keep-me" || got.Metadata["use_siwc"] != true {
				t.Fatalf("unexpected memory metadata after bind: %#v", got.Metadata)
			}
			diskBytes, errRead := os.ReadFile(path)
			if errRead != nil {
				t.Fatal(errRead)
			}
			if !ojson.ValidBytes(diskBytes) {
				t.Fatalf("invalid disk JSON: %s", string(diskBytes))
			}
			disk := ojson.ParseBytes(diskBytes)
			if disk.Get("note").String() != "keep-me" || !disk.Get("use_siwc").Bool() {
				t.Fatalf("unexpected disk metadata after bind: %s", string(diskBytes))
			}
			if tc.wantPreserveProxy {
				if got.Metadata["proxy_url"] != diskProxyURL || disk.Get("proxy_url").String() != diskProxyURL {
					t.Fatalf("proxy_url not preserved: meta=%v disk=%q want=%q", got.Metadata["proxy_url"], disk.Get("proxy_url").String(), diskProxyURL)
				}
				if authProxyURL != "" && got.ProxyURL != authProxyURL {
					t.Fatalf("auth.ProxyURL not preserved: got=%q want=%q", got.ProxyURL, authProxyURL)
				}
			}
			if tc.wantNoDiskProxyKey {
				if disk.Get("proxy_url").Exists() {
					t.Fatalf("unexpected proxy_url key written to disk: %s", disk.Get("proxy_url").Raw)
				}
				if authProxyURL != "" && got.ProxyURL != authProxyURL {
					t.Fatalf("auth.ProxyURL not preserved: got=%q want=%q", got.ProxyURL, authProxyURL)
				}
			}
		})
	}

	t.Run("rejects_invalid_account_proxy_url", func(t *testing.T) {
		for _, badProxy := range []any{"://bad-proxy", "ftp://127.0.0.1:21", 12345} {
			store := newOAuthSessionStore(time.Minute)
			replaceOAuthSessionStoreForTest(t, store)

			dir := t.TempDir()
			path := filepath.Join(dir, "codex.json")
			metadata := map[string]any{
				"type":          "codex",
				"access_token":  "outer",
				"refresh_token": "outer-refresh",
				"account_id":    "account",
				"proxy_url":     badProxy,
			}
			if errWrite := codex.WriteJSONFileAtomic(path, metadata); errWrite != nil {
				t.Fatal(errWrite)
			}

			cfg := &config.Config{AuthDir: dir}
			manager := coreauth.NewManager(nil, nil, nil)
			manager.SetConfig(cfg)
			auth, errRegister := manager.Register(context.Background(), &coreauth.Auth{
				ID:         "codex.json",
				FileName:   "codex.json",
				Provider:   "codex",
				Metadata:   metadata,
				Attributes: map[string]string{"path": path},
				Status:     coreauth.StatusActive,
			})
			if errRegister != nil {
				t.Fatal(errRegister)
			}

			h := &Handler{cfg: cfg, authManager: manager}
			router := gin.New()
			router.POST("/bind", h.StartSIWCBind)

			wStart := siwcRequest(t, router, http.MethodPost, "/bind", map[string]any{"name": auth.FileName})
			if wStart.Code != http.StatusBadRequest {
				t.Fatalf("bad proxy %v: status = %d, want 400; body = %s", badProxy, wStart.Code, wStart.Body.String())
			}
		}
	})
}

func TestCodexWebUICallbackForwarderRoutesSIWCToV8Callback(t *testing.T) {
	gin.SetMode(gin.TestMode)
	originalNewCodexOAuthService := newCodexOAuthService
	newCodexOAuthService = func(cfg *config.Config) codexOAuthService {
		return &fakeCodexOAuthService{}
	}
	t.Cleanup(func() {
		newCodexOAuthService = originalNewCodexOAuthService
	})

	originalCodexCallbackPort := codexCallbackPort
	codexCallbackPort = 0
	t.Cleanup(func() {
		codexCallbackPort = originalCodexCallbackPort
	})

	f := setupSIWCFlow(t, false)
	f.router.GET("/v8/management/oauth/auth-url", f.h.StartOAuthV8)
	f.router.GET("/v8/management/oauth/callback", f.h.GetOAuthCallbackV8)

	mgmtServer := httptest.NewServer(f.router)
	t.Cleanup(mgmtServer.Close)
	srvPort := mgmtServer.Listener.Addr().(*net.TCPAddr).Port
	f.h.cfg.Port = srvPort

	startReq := httptest.NewRequest(http.MethodGet, "/v8/management/oauth/auth-url?provider=codex&is_webui=true", nil)
	startRec := httptest.NewRecorder()
	f.router.ServeHTTP(startRec, startReq)
	if startRec.Code != http.StatusOK {
		t.Fatalf("start codex webui oauth: status=%d body=%s", startRec.Code, startRec.Body.String())
	}
	var codexStart struct {
		State string `json:"state"`
	}
	if errJSON := json.Unmarshal(startRec.Body.Bytes(), &codexStart); errJSON != nil {
		t.Fatalf("decode codex start response: %v", errJSON)
	}
	if codexStart.State == "" {
		t.Fatalf("missing codex state: %s", startRec.Body.String())
	}

	callbackForwardersMu.Lock()
	forwarder := callbackForwarders[0]
	callbackForwardersMu.Unlock()
	if forwarder == nil || forwarder.port <= 0 {
		t.Fatalf("expected active codex callback forwarder, got %+v", forwarder)
	}
	t.Cleanup(func() {
		CancelOAuthSession(codexStart.State)
		select {
		case <-forwarder.done:
		case <-time.After(3 * time.Second):
			stopCallbackForwarderInstance(0, forwarder)
			t.Errorf("timed out waiting for codex callback forwarder shutdown")
		}
	})

	siwcState, flow := f.start(t)

	noRedirectClient := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	forwarderBase := fmt.Sprintf("http://127.0.0.1:%d/auth/callback", forwarder.port)
	expectedHost := fmt.Sprintf("127.0.0.1:%d", srvPort)

	// 1. Pending SIWC state must be redirected to /v8/management/oauth/callback and complete the bind.
	siwcQuery := url.Values{
		"code":      {"issued-code"},
		"scope":     {"chatgpt.tokens.use.direct email offline_access openid profile resource.invoke"},
		"state":     {siwcState},
		"iss":       {"https://auth.openai.com"},
		"client_id": {"oaiapp_issued"},
	}
	siwcResp, errGetSIWC := noRedirectClient.Get(forwarderBase + "?" + siwcQuery.Encode())
	if errGetSIWC != nil {
		t.Fatalf("GET forwarder with SIWC state: %v", errGetSIWC)
	}
	defer func() {
		if errClose := siwcResp.Body.Close(); errClose != nil {
			t.Errorf("close siwc forwarder response body: %v", errClose)
		}
	}()
	if siwcResp.StatusCode != http.StatusFound {
		t.Fatalf("SIWC forwarder status = %d, want 302", siwcResp.StatusCode)
	}
	if gotCC := siwcResp.Header.Get("Cache-Control"); gotCC != "no-store" {
		t.Fatalf("SIWC forwarder Cache-Control = %q, want no-store", gotCC)
	}
	locRaw := siwcResp.Header.Get("Location")
	loc, errParseLoc := url.Parse(locRaw)
	if errParseLoc != nil {
		t.Fatalf("parse Location %q: %v", locRaw, errParseLoc)
	}
	if loc.Scheme != "http" || loc.Host != expectedHost || loc.Path != "/v8/management/oauth/callback" {
		t.Fatalf("SIWC forwarder Location = %q, want http://%s/v8/management/oauth/callback", locRaw, expectedHost)
	}
	if loc.Query().Get("state") != siwcState || loc.Query().Get("code") != "issued-code" || loc.Query().Get("client_id") != "oaiapp_issued" {
		t.Fatalf("SIWC forwarder dropped callback parameters in Location %q", locRaw)
	}

	// Follow the redirect to /v8/management/oauth/callback and verify SIWC bind succeeds.
	cbResp, errFollow := http.Get(locRaw)
	if errFollow != nil {
		t.Fatalf("follow SIWC redirect %q: %v", locRaw, errFollow)
	}
	defer func() {
		if errClose := cbResp.Body.Close(); errClose != nil {
			t.Errorf("close SIWC callback response body: %v", errClose)
		}
	}()
	if cbResp.StatusCode != http.StatusOK {
		t.Fatalf("v8 callback status = %d, want 200", cbResp.StatusCode)
	}
	waitSIWCExchange(t, flow)
	if status := performOAuthStatusRequest(t, f.router, siwcState); status.Status != "ok" {
		t.Fatalf("SIWC status after forwarded callback = %#v, want ok", status)
	}
	gotAuth, okGot := f.manager.GetByID(f.auth.ID)
	if !okGot || gotAuth == nil || gotAuth.Metadata["use_siwc"] != true {
		t.Fatalf("SIWC binding was not persisted after forwarded callback")
	}

	// 2. Duplicate/completed SIWC callback must still route to /v8/management/oauth/callback, not /codex/callback.
	dupResp, errGetDup := noRedirectClient.Get(forwarderBase + "?" + siwcQuery.Encode())
	if errGetDup != nil {
		t.Fatalf("GET forwarder with completed SIWC state: %v", errGetDup)
	}
	defer func() {
		if errClose := dupResp.Body.Close(); errClose != nil {
			t.Errorf("close duplicate forwarder response body: %v", errClose)
		}
	}()
	if dupResp.StatusCode != http.StatusFound {
		t.Fatalf("duplicate SIWC forwarder status = %d, want 302", dupResp.StatusCode)
	}
	dupLoc, errParseDup := url.Parse(dupResp.Header.Get("Location"))
	if errParseDup != nil {
		t.Fatalf("parse duplicate Location: %v", errParseDup)
	}
	if dupLoc.Scheme != "http" || dupLoc.Host != expectedHost || dupLoc.Path != "/v8/management/oauth/callback" {
		t.Fatalf("duplicate SIWC forwarder Location = %q, want /v8/management/oauth/callback", dupResp.Header.Get("Location"))
	}
	dupFollowResp, errFollowDup := http.Get(dupResp.Header.Get("Location"))
	if errFollowDup != nil {
		t.Fatalf("follow duplicate SIWC redirect: %v", errFollowDup)
	}
	defer func() {
		if errClose := dupFollowResp.Body.Close(); errClose != nil {
			t.Errorf("close duplicate callback response body: %v", errClose)
		}
	}()
	if dupFollowResp.StatusCode != http.StatusConflict {
		t.Fatalf("duplicate SIWC callback status = %d, want 409", dupFollowResp.StatusCode)
	}

	// 3. SIWC error callback must also route to /v8/management/oauth/callback and fail the SIWC session.
	errSIWCState, _ := f.start(t)
	errSIWCQuery := url.Values{
		"error":             {"access_denied"},
		"error_description": {"User denied"},
		"state":             {errSIWCState},
	}
	errSIWCResp, errGetSIWCErr := noRedirectClient.Get(forwarderBase + "?" + errSIWCQuery.Encode())
	if errGetSIWCErr != nil {
		t.Fatalf("GET forwarder with SIWC error state: %v", errGetSIWCErr)
	}
	defer func() {
		if errClose := errSIWCResp.Body.Close(); errClose != nil {
			t.Errorf("close SIWC error forwarder response body: %v", errClose)
		}
	}()
	if errSIWCResp.StatusCode != http.StatusFound {
		t.Fatalf("SIWC error forwarder status = %d, want 302", errSIWCResp.StatusCode)
	}
	errSIWCLoc, errParseSIWCErr := url.Parse(errSIWCResp.Header.Get("Location"))
	if errParseSIWCErr != nil {
		t.Fatalf("parse SIWC error Location: %v", errParseSIWCErr)
	}
	if errSIWCLoc.Scheme != "http" || errSIWCLoc.Host != expectedHost || errSIWCLoc.Path != "/v8/management/oauth/callback" {
		t.Fatalf("SIWC error forwarder Location = %q, want http://%s/v8/management/oauth/callback", errSIWCResp.Header.Get("Location"), expectedHost)
	}
	errFollowResp, errFollowSIWCErr := http.Get(errSIWCResp.Header.Get("Location"))
	if errFollowSIWCErr != nil {
		t.Fatalf("follow SIWC error redirect: %v", errFollowSIWCErr)
	}
	defer func() {
		if errClose := errFollowResp.Body.Close(); errClose != nil {
			t.Errorf("close SIWC error callback response body: %v", errClose)
		}
	}()
	if errFollowResp.StatusCode != http.StatusOK {
		t.Fatalf("SIWC error callback status = %d, want 200", errFollowResp.StatusCode)
	}
	if errStatus := performOAuthStatusRequest(t, f.router, errSIWCState); errStatus.Status != "error" {
		t.Fatalf("SIWC status after forwarded error = %#v, want error", errStatus)
	}

	// 4. Regular Codex WebUI OAuth state, foreign-handler SIWC state, and unknown/empty state must redirect to /codex/callback.
	foreignState := "foreign-siwc-state"
	foreignCtx, foreignCancel := context.WithCancel(context.Background())
	t.Cleanup(foreignCancel)
	if !f.store.registerSIWC(foreignState, &siwcBindSession{owner: &Handler{}, manager: f.manager, targetID: "foreign.json", ctx: foreignCtx, cancel: foreignCancel}) {
		t.Fatal("register foreign SIWC session failed")
	}
	for _, tc := range []struct {
		name  string
		query url.Values
	}{
		{name: "regular_codex_state", query: url.Values{"code": {"codex-code"}, "state": {codexStart.State}}},
		{name: "foreign_handler_siwc_state", query: url.Values{"code": {"issued-code"}, "state": {foreignState}, "client_id": {"oaiapp_issued"}}},
		{name: "unknown_state", query: url.Values{"code": {"codex-code"}, "state": {"unknown-state"}}},
		{name: "empty_state", query: url.Values{"code": {"codex-code"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp, errGet := noRedirectClient.Get(forwarderBase + "?" + tc.query.Encode())
			if errGet != nil {
				t.Fatalf("GET forwarder (%s): %v", tc.name, errGet)
			}
			defer func() {
				if errClose := resp.Body.Close(); errClose != nil {
					t.Errorf("close forwarder response body (%s): %v", tc.name, errClose)
				}
			}()
			if resp.StatusCode != http.StatusFound {
				t.Fatalf("forwarder (%s) status = %d, want 302", tc.name, resp.StatusCode)
			}
			gotLoc, errParse := url.Parse(resp.Header.Get("Location"))
			if errParse != nil {
				t.Fatalf("parse Location (%s): %v", tc.name, errParse)
			}
			if gotLoc.Scheme != "http" || gotLoc.Host != expectedHost || gotLoc.Path != "/codex/callback" {
				t.Fatalf("forwarder (%s) Location = %q, want http://%s/codex/callback", tc.name, resp.Header.Get("Location"), expectedHost)
			}
		})
	}
}

func setupBoundSIWCFlow(t *testing.T, savedSIWC map[string]any, useRealService bool) *siwcFixture {
	t.Helper()
	store := newOAuthSessionStore(time.Minute)
	replaceOAuthSessionStoreForTest(t, store)
	dir := t.TempDir()
	path := filepath.Join(dir, "codex.json")
	metadata := map[string]any{
		"type":          "codex",
		"access_token":  "outer",
		"refresh_token": "outer-refresh",
		"account_id":    "account",
		"note":          "keep",
		"use_siwc":      true,
		"siwc":          savedSIWC,
	}
	if errWrite := codex.WriteJSONFileAtomic(path, metadata); errWrite != nil {
		t.Fatal(errWrite)
	}
	cfg := &config.Config{AuthDir: dir}
	cfg.Codex.SignInWithChatGPTIdentifier = "CustomAgent"
	manager := coreauth.NewManager(nil, nil, nil)
	manager.SetConfig(cfg)
	auth, errRegister := manager.Register(context.Background(), &coreauth.Auth{
		ID:         "codex.json",
		FileName:   "codex.json",
		Provider:   "codex",
		Metadata:   metadata,
		Attributes: map[string]string{"path": path},
		Status:     coreauth.StatusActive,
	})
	if errRegister != nil {
		t.Fatal(errRegister)
	}
	service := &testSIWCOAuth{inputs: make(chan siwcExchangeInput, 4)}
	h := &Handler{cfg: cfg, authManager: manager}
	if !useRealService {
		h.siwcOAuthFactory = func(*config.Config, string) siwcOAuthService { return service }
	}
	router := gin.New()
	router.POST("/bind", h.StartSIWCBind)
	router.POST("/callback", h.PostOAuthCallbackV8)
	router.GET("/callback", h.GetOAuthCallbackV8)
	router.GET("/status", h.GetAuthStatus)
	t.Cleanup(func() {
		store.mu.Lock()
		var flows []*siwcBindSession
		for _, session := range store.sessions {
			if session.SIWC != nil {
				flows = append(flows, session.SIWC)
			}
		}
		store.mu.Unlock()
		for _, flow := range flows {
			flow.cancel()
			flow.mu.Lock()
			done := flow.exchangeDone
			flow.mu.Unlock()
			if done != nil {
				<-done
			}
		}
	})
	return &siwcFixture{h: h, router: router, manager: manager, auth: auth, path: path, service: service, store: store, unblock: func() {}}
}

func TestSIWCBindReusesSavedClientID(t *testing.T) {
	const (
		savedClientID = "oaiapp_saved"
		savedDeviceID = "e61bbe28-07ef-466d-8e5d-a344f94ab305"
	)

	defaultSavedSIWC := func() map[string]any {
		return map[string]any{
			"access_token":  "old-siwc",
			"refresh_token": "old-siwc-refresh",
			"client_id":     " " + savedClientID + " ",
			"device_id":     strings.ToUpper(savedDeviceID),
		}
	}

	startAndAssertReauthURL := func(t *testing.T, f *siwcFixture) (string, *siwcBindSession) {
		t.Helper()
		w := siwcRequest(t, f.router, http.MethodPost, "/bind", map[string]any{"name": f.auth.FileName})
		if w.Code != http.StatusOK {
			t.Fatalf("start reauth: status=%d body=%s", w.Code, w.Body.String())
		}
		var response struct {
			URL, State, Flow string
			ExpiresIn        int `json:"expires_in"`
		}
		if errJSON := json.Unmarshal(w.Body.Bytes(), &response); errJSON != nil {
			t.Fatal(errJSON)
		}
		u, errParse := url.Parse(response.URL)
		if errParse != nil {
			t.Fatal(errParse)
		}
		q := u.Query()
		if q.Get("client_id") != savedClientID {
			t.Fatalf("reauth client_id = %q, want %q (url=%s)", q.Get("client_id"), savedClientID, response.URL)
		}
		if q.Has("agent_name_hint") {
			t.Fatalf("reauth URL unexpectedly included agent_name_hint: %s", response.URL)
		}
		if q.Get("ext_agent_host_id") != "urn:uuid:"+savedDeviceID {
			t.Fatalf("reauth ext_agent_host_id = %q, want urn:uuid:%s", q.Get("ext_agent_host_id"), savedDeviceID)
		}
		if q.Get("redirect_uri") != codex.SIWCRedirectURI || q.Get("nonce") == "" || q.Get("code_challenge") == "" {
			t.Fatalf("reauth URL missing required OAuth parameters: %s", response.URL)
		}
		session, ok := f.store.Get(response.State)
		if !ok || session.SIWC == nil {
			t.Fatal("missing SIWC session")
		}
		return response.State, session.SIWC
	}

	t.Run("real_codex_auth_service_reuses_client_id_and_omits_agent_name_hint", func(t *testing.T) {
		f := setupBoundSIWCFlow(t, defaultSavedSIWC(), true)
		state, _ := startAndAssertReauthURL(t, f)
		CancelOAuthSession(state)
	})

	for _, form := range []string{"redirect", "json", "get"} {
		for _, tc := range []struct {
			name           string
			clientID       string
			includeEmptyID bool
			wantSuccess    bool
		}{
			{name: "omits_client_id", clientID: "", wantSuccess: true},
			{name: "empty_client_id", clientID: "", includeEmptyID: true, wantSuccess: true},
			{name: "matches_saved_client_id", clientID: savedClientID, wantSuccess: true},
			{name: "mismatches_saved_client_id", clientID: "oaiapp_other", wantSuccess: false},
			{name: "dynamic_client_id_rejected", clientID: codex.SIWCDynamicClientID, wantSuccess: false},
		} {
			t.Run(form+"_"+tc.name, func(t *testing.T) {
				f := setupBoundSIWCFlow(t, defaultSavedSIWC(), false)
				initialDisk, errReadInit := os.ReadFile(f.path)
				if errReadInit != nil {
					t.Fatal(errReadInit)
				}
				state, flow := startAndAssertReauthURL(t, f)

				var w *httptest.ResponseRecorder
				switch form {
				case "redirect":
					values := url.Values{"state": {state}, "code": {"reauth-code"}}
					if tc.clientID != "" || tc.includeEmptyID {
						values.Set("client_id", tc.clientID)
					}
					w = siwcRequest(t, f.router, http.MethodPost, "/callback", map[string]any{
						"provider":     "codex",
						"redirect_url": codex.SIWCRedirectURI + "?" + values.Encode(),
					})
				case "json":
					body := map[string]any{"state": state, "code": "reauth-code"}
					if tc.clientID != "" || tc.includeEmptyID {
						body["client_id"] = tc.clientID
					}
					w = siwcRequest(t, f.router, http.MethodPost, "/callback", body)
				case "get":
					values := url.Values{"state": {state}, "code": {"reauth-code"}}
					if tc.clientID != "" || tc.includeEmptyID {
						values.Set("client_id", tc.clientID)
					}
					w = siwcRequest(t, f.router, http.MethodGet, "/callback?"+values.Encode(), nil)
				}

				if tc.wantSuccess {
					if w.Code != http.StatusOK {
						t.Fatalf("callback: status=%d want=200 body=%s", w.Code, w.Body.String())
					}
					waitSIWCExchange(t, flow)
					input := <-f.service.inputs
					if input.clientID != savedClientID || input.code != "reauth-code" || input.deviceID != savedDeviceID {
						t.Fatalf("exchange input = %+v, want clientID=%q code=reauth-code deviceID=%q", input, savedClientID, savedDeviceID)
					}
					if status := performOAuthStatusRequest(t, f.router, state); status.Status != "ok" {
						t.Fatalf("status = %#v, want ok", status)
					}
					rawDisk, errReadDisk := os.ReadFile(f.path)
					if errReadDisk != nil {
						t.Fatal(errReadDisk)
					}
					if ojson.GetBytes(rawDisk, "siwc.client_id").String() != savedClientID ||
						ojson.GetBytes(rawDisk, "siwc.device_id").String() != savedDeviceID ||
						ojson.GetBytes(rawDisk, "siwc.access_token").String() != "new-siwc" ||
						ojson.GetBytes(rawDisk, "siwc.refresh_token").String() != "new-siwc-refresh" ||
						ojson.GetBytes(rawDisk, "note").String() != "keep" {
						t.Fatalf("unexpected persisted credential after reauth: %s", string(rawDisk))
					}
					return
				}

				if w.Code != http.StatusBadRequest {
					t.Fatalf("mismatched callback: status=%d want=400 body=%s", w.Code, w.Body.String())
				}
				if strings.Contains(w.Body.String(), savedClientID) || strings.Contains(w.Body.String(), tc.clientID) {
					t.Fatalf("callback error exposed client_id values: %s", w.Body.String())
				}
				if f.service.calls.Load() != 0 {
					t.Fatalf("mismatched callback triggered token exchange (%d calls)", f.service.calls.Load())
				}
				if !f.store.IsPending(state, "codex") {
					t.Fatal("invalid callback consumed pending SIWC session")
				}
				afterDisk, errReadAfter := os.ReadFile(f.path)
				if errReadAfter != nil {
					t.Fatal(errReadAfter)
				}
				if string(afterDisk) != string(initialDisk) {
					t.Fatalf("mismatched callback modified credential file: got %s, want %s", string(afterDisk), string(initialDisk))
				}
				gotAuth, _ := f.manager.GetByID(f.auth.ID)
				siwcSection, _ := gotAuth.Metadata["siwc"].(map[string]any)
				if siwcSection["access_token"] != "old-siwc" || siwcSection["refresh_token"] != "old-siwc-refresh" {
					t.Fatalf("mismatched callback modified in-memory credential: %#v", siwcSection)
				}
			})
		}
	}

	t.Run("reauth_missing_code_rejected", func(t *testing.T) {
		f := setupBoundSIWCFlow(t, defaultSavedSIWC(), false)
		state, _ := startAndAssertReauthURL(t, f)
		w := siwcRequest(t, f.router, http.MethodPost, "/callback", map[string]any{"state": state, "client_id": savedClientID})
		if w.Code != http.StatusBadRequest {
			t.Fatalf("missing code: status=%d want=400 body=%s", w.Code, w.Body.String())
		}
		if f.service.calls.Load() != 0 {
			t.Fatalf("missing code triggered exchange")
		}
	})

	t.Run("blank_saved_client_id_uses_initial_dynamic_registration", func(t *testing.T) {
		f := setupBoundSIWCFlow(t, map[string]any{
			"device_id": savedDeviceID,
			"client_id": "   ",
		}, false)
		state, flow := f.start(t)
		if flow.savedClientID != "" {
			t.Fatalf("blank saved client_id = %q, want empty", flow.savedClientID)
		}
		wMissing := siwcRequest(t, f.router, http.MethodPost, "/callback", map[string]any{"state": state, "code": "initial-code"})
		if wMissing.Code != http.StatusBadRequest {
			t.Fatalf("initial bind missing client_id: status=%d want=400 body=%s", wMissing.Code, wMissing.Body.String())
		}
		CancelOAuthSession(state)
	})

	t.Run("initial_bind_then_reauth_reuses_first_issued_client_id", func(t *testing.T) {
		f := setupSIWCFlow(t, false)
		state1, flow1 := f.start(t)
		if flow1.savedClientID != "" {
			t.Fatalf("initial flow savedClientID = %q, want empty", flow1.savedClientID)
		}
		w1 := siwcRequest(t, f.router, http.MethodPost, "/callback", map[string]any{
			"provider":     "codex",
			"redirect_url": siwcCallbackURL(state1),
		})
		if w1.Code != http.StatusOK {
			t.Fatalf("initial callback: status=%d body=%s", w1.Code, w1.Body.String())
		}
		waitSIWCExchange(t, flow1)
		<-f.service.inputs
		if status := performOAuthStatusRequest(t, f.router, state1); status.Status != "ok" {
			t.Fatalf("initial bind status = %#v, want ok", status)
		}

		state2, flow2 := f.start(t)
		if flow2.savedClientID != "oaiapp_issued" {
			t.Fatalf("reauth flow savedClientID = %q, want oaiapp_issued", flow2.savedClientID)
		}
		w2 := siwcRequest(t, f.router, http.MethodPost, "/callback", map[string]any{
			"provider":     "codex",
			"redirect_url": codex.SIWCRedirectURI + "?" + url.Values{"state": {state2}, "code": {"reauth-code-2"}}.Encode(),
		})
		if w2.Code != http.StatusOK {
			t.Fatalf("reauth callback: status=%d body=%s", w2.Code, w2.Body.String())
		}
		waitSIWCExchange(t, flow2)
		input2 := <-f.service.inputs
		if input2.clientID != "oaiapp_issued" || input2.deviceID != savedDeviceID || input2.code != "reauth-code-2" {
			t.Fatalf("reauth exchange input = %+v, want clientID=oaiapp_issued deviceID=%s code=reauth-code-2", input2, savedDeviceID)
		}
		if status := performOAuthStatusRequest(t, f.router, state2); status.Status != "ok" {
			t.Fatalf("reauth status = %#v, want ok", status)
		}
		rawDisk, errReadDisk := os.ReadFile(f.path)
		if errReadDisk != nil {
			t.Fatal(errReadDisk)
		}
		if ojson.GetBytes(rawDisk, "siwc.client_id").String() != "oaiapp_issued" ||
			ojson.GetBytes(rawDisk, "siwc.device_id").String() != savedDeviceID ||
			ojson.GetBytes(rawDisk, "access_token").String() != "outer" {
			t.Fatalf("unexpected credential after initial bind + reauth: %s", string(rawDisk))
		}
	})
}

func TestSIWCBindFirstBindRejectsDynamicClientID(t *testing.T) {
	f := setupSIWCFlow(t, false)
	state, flow := f.start(t)
	for _, tc := range []struct {
		name   string
		method string
		path   string
		body   any
	}{
		{
			name:   "redirect_dynamic_client_id",
			method: http.MethodPost,
			path:   "/callback",
			body: map[string]any{
				"provider":     "codex",
				"redirect_url": codex.SIWCRedirectURI + "?" + url.Values{"state": {state}, "code": {"issued-code"}, "client_id": {codex.SIWCDynamicClientID}}.Encode(),
			},
		},
		{
			name:   "json_dynamic_client_id",
			method: http.MethodPost,
			path:   "/callback",
			body:   map[string]any{"state": state, "code": "issued-code", "client_id": codex.SIWCDynamicClientID},
		},
		{
			name:   "get_dynamic_client_id",
			method: http.MethodGet,
			path:   "/callback?" + url.Values{"state": {state}, "code": {"issued-code"}, "client_id": {codex.SIWCDynamicClientID}}.Encode(),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := siwcRequest(t, f.router, tc.method, tc.path, tc.body)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("%s: status=%d want=400 body=%s", tc.name, w.Code, w.Body.String())
			}
			if f.service.calls.Load() != 0 || !f.store.IsPending(state, "codex") {
				t.Fatalf("%s: dynamic client_id exchanged or consumed pending session", tc.name)
			}
		})
	}

	w := siwcRequest(t, f.router, http.MethodPost, "/callback", map[string]any{
		"provider":     "codex",
		"redirect_url": siwcCallbackURL(state),
	})
	if w.Code != http.StatusOK {
		t.Fatalf("valid issued callback after rejection: status=%d body=%s", w.Code, w.Body.String())
	}
	waitSIWCExchange(t, flow)
	if status := performOAuthStatusRequest(t, f.router, state); status.Status != "ok" {
		t.Fatalf("status = %#v, want ok", status)
	}
}

func TestSIWCBindRejectsInvalidSavedClientID(t *testing.T) {
	for _, tc := range []struct {
		name     string
		clientID any
	}{
		{name: "null", clientID: nil},
		{name: "number", clientID: 12345},
		{name: "bool", clientID: true},
		{name: "dynamic_placeholder", clientID: codex.SIWCDynamicClientID},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setupBoundSIWCFlow(t, map[string]any{
				"device_id": "e61bbe28-07ef-466d-8e5d-a344f94ab305",
				"client_id": tc.clientID,
			}, false)
			w := siwcRequest(t, f.router, http.MethodPost, "/bind", map[string]any{"name": f.auth.FileName})
			if w.Code != http.StatusBadRequest {
				t.Fatalf("invalid saved client_id (%s): status=%d want=400 body=%s", tc.name, w.Code, w.Body.String())
			}
			f.store.mu.Lock()
			sessionCount := len(f.store.sessions)
			f.store.mu.Unlock()
			if sessionCount != 0 || f.service.calls.Load() != 0 {
				t.Fatalf("invalid saved client_id (%s) created session (%d) or exchanged tokens", tc.name, sessionCount)
			}
		})
	}
}
