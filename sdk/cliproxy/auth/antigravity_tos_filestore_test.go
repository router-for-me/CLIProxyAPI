package auth_test

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	sdkauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

type filestoreTOSTestExecutor struct {
	mu        sync.Mutex
	callsByID map[string]int
	notifyCh  chan string
}

func newFilestoreTOSTestExecutor() *filestoreTOSTestExecutor {
	return &filestoreTOSTestExecutor{
		callsByID: make(map[string]int),
		notifyCh:  make(chan string, 16),
	}
}

func (e *filestoreTOSTestExecutor) Identifier() string { return "antigravity" }

func (e *filestoreTOSTestExecutor) Execute(context.Context, *coreauth.Auth, executor.Request, executor.Options) (executor.Response, error) {
	return executor.Response{}, nil
}

func (e *filestoreTOSTestExecutor) ExecuteStream(context.Context, *coreauth.Auth, executor.Request, executor.Options) (*executor.StreamResult, error) {
	return nil, nil
}

func (e *filestoreTOSTestExecutor) Refresh(_ context.Context, a *coreauth.Auth) (*coreauth.Auth, error) {
	e.mu.Lock()
	e.callsByID[a.ID]++
	e.mu.Unlock()
	select {
	case e.notifyCh <- a.ID:
	default:
	}
	out := a.Clone()
	if out.Metadata == nil {
		out.Metadata = make(map[string]any)
	}
	out.Metadata["access_token"] = "refreshed-access-token"
	out.Metadata["expired"] = time.Now().Add(2 * time.Hour).UTC().Format(time.RFC3339)
	return out, nil
}

func (e *filestoreTOSTestExecutor) CountTokens(context.Context, *coreauth.Auth, executor.Request, executor.Options) (executor.Response, error) {
	return executor.Response{}, nil
}

func (e *filestoreTOSTestExecutor) HttpRequest(context.Context, *coreauth.Auth, *http.Request) (*http.Response, error) {
	return nil, nil
}

func (e *filestoreTOSTestExecutor) callsFor(id string) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.callsByID[id]
}

func writeAntigravityAuthFile(t *testing.T, dir, filename, email string, expired time.Time) string {
	t.Helper()
	path := filepath.Join(dir, filename)
	doc := ojson.NewDoc([]byte("{}"))
	_ = doc.Set("type", "antigravity")
	_ = doc.Set("email", email)
	_ = doc.Set("access_token", "expired-token")
	_ = doc.Set("refresh_token", "refresh-token-"+filename)
	_ = doc.Set("expired", expired.UTC().Format(time.RFC3339))
	if errWrite := os.WriteFile(path, doc.Bytes(), 0o600); errWrite != nil {
		t.Fatalf("write auth file %s: %v", path, errWrite)
	}
	return path
}

func TestAntigravityTOSViolationFilestoreReloadPreservesSkipAndClearsOnReenable(t *testing.T) {
	ctx := context.Background()
	authDir := t.TempDir()
	expiredAt := time.Now().UTC().Add(-10 * time.Minute)
	tosPath := writeAntigravityAuthFile(t, authDir, "antigravity-tos.json", "tos@example.com", expiredAt)
	writeAntigravityAuthFile(t, authDir, "antigravity-healthy.json", "healthy@example.com", expiredAt)

	// Phase 1: load from real filestore and deactivate for TOS_VIOLATION without appeal metadata.
	store1 := sdkauth.NewFileTokenStore()
	store1.SetBaseDir(authDir)
	m1 := coreauth.NewManager(store1, nil, nil)
	cfgOn := &internalconfig.Config{}
	cfgOn.Antigravity.SkipRefreshOnTOSViolation = true
	m1.SetConfigSnapshot(cfgOn)
	if errLoad := m1.Load(ctx); errLoad != nil {
		t.Fatalf("m1.Load() error = %v", errLoad)
	}

	m1.MarkResult(ctx, coreauth.Result{
		AuthID:   "antigravity-tos.json",
		Provider: "antigravity",
		Model:    "gemini-2.5-pro",
		Success:  false,
		Error: &coreauth.Error{
			HTTPStatus: http.StatusForbidden,
			Code:       "tos_violation",
			Message:    "TOS_VIOLATION",
		},
	})

	rawAfterTOS, errReadTOS := os.ReadFile(tosPath)
	if errReadTOS != nil {
		t.Fatalf("read persisted TOS file: %v", errReadTOS)
	}
	if !ojson.GetBytes(rawAfterTOS, "disabled").Bool() {
		t.Fatalf("persisted JSON disabled = false, want true: %s", string(rawAfterTOS))
	}
	if gotReason := ojson.GetBytes(rawAfterTOS, "disabled_reason").String(); gotReason != "TOS_VIOLATION" {
		t.Fatalf("persisted JSON disabled_reason = %q, want TOS_VIOLATION: %s", gotReason, string(rawAfterTOS))
	}
	if ojson.GetBytes(rawAfterTOS, "tos_appeal_url").Exists() {
		t.Fatalf("unexpected tos_appeal_url in test fixture without appeal metadata: %s", string(rawAfterTOS))
	}

	// Phase 2: simulate process restart with a fresh FileTokenStore and Manager.
	store2 := sdkauth.NewFileTokenStore()
	store2.SetBaseDir(authDir)
	m2 := coreauth.NewManager(store2, nil, nil)
	m2.SetConfigSnapshot(cfgOn)
	exec2 := newFilestoreTOSTestExecutor()
	m2.RegisterExecutor(exec2)
	if errLoad := m2.Load(ctx); errLoad != nil {
		t.Fatalf("m2.Load() error = %v", errLoad)
	}

	reloadedTOS, okReload := m2.GetByID("antigravity-tos.json")
	if !okReload || reloadedTOS == nil {
		t.Fatal("reloaded TOS auth not found after restart")
	}
	if !reloadedTOS.Disabled || reloadedTOS.Status != coreauth.StatusDisabled {
		t.Fatalf("reloaded TOS auth disabled=%v status=%q, want disabled", reloadedTOS.Disabled, reloadedTOS.Status)
	}
	if reloadedTOS.StatusMessage != "" || reloadedTOS.LastError != nil {
		t.Fatalf("expected filestore reload to drop transient status/error, got statusMessage=%q lastError=%#v", reloadedTOS.StatusMessage, reloadedTOS.LastError)
	}

	stopAutoRefresh := func(m *coreauth.Manager, cancel context.CancelFunc) {
		cancel()
		stopCtx, stopCancel := context.WithTimeout(ctx, 5*time.Second)
		defer stopCancel()
		if errStop := m.StopAutoRefreshContext(stopCtx); errStop != nil {
			t.Fatalf("StopAutoRefreshContext() error = %v", errStop)
		}
	}

	// Start periodic auto-refresh: the co-loaded expired healthy auth must be refreshed
	// while the reloaded TOS-disabled auth stays excluded (0 refresh calls).
	loopCtx2, cancel2 := context.WithCancel(ctx)
	m2.StartAutoRefresh(loopCtx2, 15*time.Minute)
	select {
	case refreshedID := <-exec2.notifyCh:
		if refreshedID != "antigravity-healthy.json" {
			stopAutoRefresh(m2, cancel2)
			t.Fatalf("unexpected periodic refresh for %q, want only antigravity-healthy.json", refreshedID)
		}
	case <-time.After(5 * time.Second):
		stopAutoRefresh(m2, cancel2)
		t.Fatal("timed out waiting for healthy control credential periodic refresh")
	}
	stopAutoRefresh(m2, cancel2)
	if got := exec2.callsFor("antigravity-tos.json"); got != 0 {
		t.Fatalf("periodic refresh calls for reloaded TOS auth = %d, want 0", got)
	}

	// Phase 3: operator re-enables the credential -> disabled_reason must be cleared on disk,
	// and a subsequent restart resumes periodic background refresh.
	reenabled := reloadedTOS.Clone()
	reenabled.Disabled = false
	reenabled.Status = coreauth.StatusActive
	reenabled.Metadata["disabled"] = false
	if _, errUpdate := m2.Update(ctx, reenabled); errUpdate != nil {
		t.Fatalf("m2.Update(reenabled) error = %v", errUpdate)
	}

	rawAfterReenable, errReadReenable := os.ReadFile(tosPath)
	if errReadReenable != nil {
		t.Fatalf("read re-enabled auth file: %v", errReadReenable)
	}
	if ojson.GetBytes(rawAfterReenable, "disabled").Bool() {
		t.Fatalf("persisted JSON disabled = true after re-enable: %s", string(rawAfterReenable))
	}
	if ojson.GetBytes(rawAfterReenable, "disabled_reason").Exists() {
		t.Fatalf("persisted JSON still contains disabled_reason after re-enable: %s", string(rawAfterReenable))
	}

	store3 := sdkauth.NewFileTokenStore()
	store3.SetBaseDir(authDir)
	m3 := coreauth.NewManager(store3, nil, nil)
	m3.SetConfigSnapshot(cfgOn)
	exec3 := newFilestoreTOSTestExecutor()
	m3.RegisterExecutor(exec3)
	if errLoad := m3.Load(ctx); errLoad != nil {
		t.Fatalf("m3.Load() error = %v", errLoad)
	}

	loopCtx3, cancel3 := context.WithCancel(ctx)
	m3.StartAutoRefresh(loopCtx3, 15*time.Minute)
	defer stopAutoRefresh(m3, cancel3)
	deadline := time.After(5 * time.Second)
	for exec3.callsFor("antigravity-tos.json") == 0 {
		select {
		case <-exec3.notifyCh:
		case <-deadline:
			t.Fatal("timed out waiting for periodic refresh after re-enable and reload")
		}
	}
}

func TestAntigravityHTTP500Embedded403TOSPayloadDoesNotDisableOrPersist(t *testing.T) {
	ctx := context.Background()
	const embedded403TOS = `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"This service has been disabled for TOS.","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION","metadata":{"appeal_url":"https://forms.gle/example","appeal_url_link_text":"Submit Appeal"}}]}}`

	cases := []struct {
		name      string
		errCode   string
		modelName string
	}{
		{
			name:      "model_scoped_raw_embedded_body",
			errCode:   "",
			modelName: "gemini-2.5-pro",
		},
		{
			name:      "model_scoped_misclassified_code_with_http_500",
			errCode:   "tos_violation",
			modelName: "gemini-2.5-pro",
		},
		{
			name:      "auth_level_misclassified_code_with_http_500",
			errCode:   "tos_violation",
			modelName: "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			authDir := t.TempDir()
			expiredAt := time.Now().UTC().Add(-10 * time.Minute)
			authPath := writeAntigravityAuthFile(t, authDir, "antigravity-500.json", "http500@example.com", expiredAt)

			store := sdkauth.NewFileTokenStore()
			store.SetBaseDir(authDir)
			manager := coreauth.NewManager(store, nil, nil)
			cfgOn := &internalconfig.Config{}
			cfgOn.Antigravity.SkipRefreshOnTOSViolation = true
			manager.SetConfigSnapshot(cfgOn)
			if errLoad := manager.Load(ctx); errLoad != nil {
				t.Fatalf("manager.Load() error = %v", errLoad)
			}

			loaded, okLoaded := manager.GetByID("antigravity-500.json")
			if !okLoaded || loaded == nil {
				t.Fatal("loaded auth missing")
			}

			upstreamErr := &coreauth.Error{
				HTTPStatus: http.StatusInternalServerError,
				Code:       tc.errCode,
				Message:    embedded403TOS,
				Metadata: map[string]string{
					"tos_appeal_url":      "https://forms.gle/example",
					"tos_appeal_url_text": "Submit Appeal",
				},
			}
			res := coreauth.Result{
				AuthID:   loaded.ID,
				Provider: "antigravity",
				Model:    tc.modelName,
				Success:  false,
				Error:    upstreamErr,
			}
			manager.ApplyRequestScopedErrorResult(ctx, loaded, upstreamErr, &res)
			if res.Error != nil && tc.errCode == "" && res.Error.Code == "tos_violation" {
				t.Fatalf("ApplyRequestScopedErrorResult promoted HTTP 500 to tos_violation: %+v", res.Error)
			}
			manager.MarkResult(ctx, res)

			after, okAfter := manager.GetByID(loaded.ID)
			if !okAfter || after == nil {
				t.Fatal("auth missing after MarkResult")
			}
			if after.Disabled || after.Status == coreauth.StatusDisabled {
				t.Fatalf("HTTP 500 disabled credential: disabled=%v status=%q", after.Disabled, after.Status)
			}
			if after.StatusMessage == "tos_violation" {
				t.Fatalf("HTTP 500 set StatusMessage=tos_violation")
			}
			for _, key := range []string{"disabled_reason", "tos_violation", "tos_appeal_url", "tos_appeal_url_text"} {
				if _, exists := after.Metadata[key]; exists {
					t.Fatalf("HTTP 500 unexpectedly populated metadata[%q]=%v", key, after.Metadata[key])
				}
			}

			// Verify disk persistence contains no disabled/TOS metadata.
			rawDisk, errRead := os.ReadFile(authPath)
			if errRead != nil {
				t.Fatalf("read persisted auth file: %v", errRead)
			}
			if ojson.GetBytes(rawDisk, "disabled").Bool() {
				t.Fatalf("persisted JSON unexpectedly set disabled=true: %s", string(rawDisk))
			}
			for _, key := range []string{"disabled_reason", "tos_violation", "tos_appeal_url", "tos_appeal_url_text"} {
				if ojson.GetBytes(rawDisk, key).Exists() {
					t.Fatalf("persisted JSON unexpectedly contains %q: %s", key, string(rawDisk))
				}
			}

			// Simulate reload from FileTokenStore: credential stays active and still refreshes.
			storeReload := sdkauth.NewFileTokenStore()
			storeReload.SetBaseDir(authDir)
			managerReload := coreauth.NewManager(storeReload, nil, nil)
			managerReload.SetConfigSnapshot(cfgOn)
			execReload := newFilestoreTOSTestExecutor()
			managerReload.RegisterExecutor(execReload)
			if errLoad := managerReload.Load(ctx); errLoad != nil {
				t.Fatalf("managerReload.Load() error = %v", errLoad)
			}
			reloaded, okReload := managerReload.GetByID("antigravity-500.json")
			if !okReload || reloaded == nil {
				t.Fatal("reloaded auth missing")
			}
			if reloaded.Disabled || reloaded.Status != coreauth.StatusActive {
				t.Fatalf("reloaded auth disabled=%v status=%q, want false / %q", reloaded.Disabled, reloaded.Status, coreauth.StatusActive)
			}

			loopCtx, cancel := context.WithCancel(ctx)
			managerReload.StartAutoRefresh(loopCtx, 15*time.Minute)
			defer func() {
				cancel()
				stopCtx, stopCancel := context.WithTimeout(ctx, 5*time.Second)
				defer stopCancel()
				if errStop := managerReload.StopAutoRefreshContext(stopCtx); errStop != nil {
					t.Errorf("StopAutoRefreshContext() error = %v", errStop)
				}
			}()
			select {
			case refreshedID := <-execReload.notifyCh:
				if refreshedID != "antigravity-500.json" {
					t.Fatalf("refreshedID = %q, want antigravity-500.json", refreshedID)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for periodic refresh of active credential after HTTP 500")
			}
		})
	}
}
