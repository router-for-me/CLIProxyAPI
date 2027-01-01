package management

import (
	"context"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/codex"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/pluginhost"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	sdkauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

type daybreakSessionExecutor struct {
	failingRefreshManagementExecutor
	closed chan string
}

func (e *daybreakSessionExecutor) CloseAuthExecutionSessions(id string) { e.closed <- id }

const blueFile = "eligible.json"

type blueCredential struct {
	t        *testing.T
	path     string
	store    *sdkauth.FileTokenStore
	manager  *coreauth.Manager
	handler  *Handler
	router   *gin.Engine
	sessions *daybreakSessionExecutor
	ifMatch  string
}

func newBlueCredential(t *testing.T, data string) *blueCredential {
	t.Helper()
	dir := t.TempDir()
	cfg := &config.Config{AuthDir: dir}
	f := &blueCredential{t: t, path: filepath.Join(dir, blueFile), store: sdkauth.NewFileTokenStore(), sessions: &daybreakSessionExecutor{closed: make(chan string, 4)}}
	f.store.SetBaseDir(dir)
	f.manager = coreauth.NewManager(f.store, nil, nil)
	f.manager.SetConfig(cfg)
	f.sessions.provider = "codex"
	f.manager.RegisterExecutor(f.sessions)
	f.load(data)
	f.handler = NewHandlerWithoutConfigFilePath(cfg, f.manager)
	f.handler.tokenStore = f.store
	f.router = newV8UntargetedOAuthRouter(f.handler)
	f.router.PATCH("/v8/management/credentials/fields", f.handler.PatchAuthFileFields)
	return f
}

func (f *blueCredential) load(data string) {
	f.t.Helper()
	f.write(data)
	if err := f.manager.Load(f.t.Context()); err != nil {
		f.t.Fatal(err)
	}
}

func (f *blueCredential) write(data string) {
	f.t.Helper()
	if err := os.WriteFile(f.path, []byte(data), 0600); err != nil {
		f.t.Fatal(err)
	}
}

func (f *blueCredential) current() *coreauth.Auth {
	return mustGetAuthByID(f.t, f.manager, blueFile)
}

func (f *blueCredential) challenge() {
	a := f.current()
	f.manager.MarkResult(f.t.Context(), coreauth.Result{AuthID: a.ID, Provider: a.Provider, CredentialVersion: a.CredentialVersion, RegistrationEpoch: a.RegistrationEpoch, Model: "gpt-6-sol",
		Error: &coreauth.Error{HTTPStatus: 400, Message: `{"error":{"code":"cyberPolicy","message":"Daybreak Blue. This session was not authenticated with a hardware key."}}`}})
}

func (f *blueCredential) discover() string {
	f.t.Helper()
	catalog, err := coreauth.ParseCodexCatalog([]byte(`{"models":[{"slug":"gpt-6-sol","available_access_programs":{"cyber":["standard","daybreak_blue"]}}]}`), time.Now())
	if err != nil {
		f.t.Fatal(err)
	}
	if _, ok, err := f.manager.Modify(coreauth.WithSkipPersist(f.t.Context()), blueFile, 0, func(a *coreauth.Auth) error {
		a.CodexCatalog = catalog
		return nil
	}); err != nil || !ok {
		f.t.Fatalf("publish catalog: %v", err)
	}
	list := f.list()
	if ojson.Get(list, "files.0.daybreak_blue_models.0").String() != "gpt-6-sol" || ojson.Get(list, "files.0.daybreak_revision").String() != catalog.BlueRevision() {
		f.t.Fatal("missing model or wrong eligibility revision")
	}
	f.ifMatch = `"` + catalog.BlueRevision() + `"`
	return f.ifMatch
}

func (f *blueCredential) list() string {
	return f.request("GET", "credentials?name="+blueFile, "", 200)
}

func (f *blueCredential) request(method, path, body string, want int) string {
	f.t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(method, "/v8/management/"+path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if method == "PATCH" && f.ifMatch != "" {
		req.Header.Set("If-Match", f.ifMatch)
	}
	f.router.ServeHTTP(rec, req)
	if rec.Code != want {
		f.t.Fatalf("%s %s returned %d, want %d", method, path, rec.Code, want)
	}
	return rec.Body.String()
}

func TestCodexDaybreakLoginDuringRefresh(t *testing.T) {
	for _, order := range []string{"refresh_first", "watcher_first", "access_only", "renewal"} {
		t.Run(order, func(t *testing.T) {
			record := func(token string) string {
				if order == "access_only" && token == "new" {
					return `{"type":"codex","account_id":"same","access_token":"new","expired":"2099-01-01T00:00:00Z"}`
				}
				return fmt.Sprintf(`{"type":"codex","account_id":"same","access_token":%q,"refresh_token":%q,"expired":"2099-01-01T00:00:00Z"}`, token, token)
			}
			f := newBlueCredential(t, record("old"))
			f.challenge()
			base := f.current()
			if !base.DaybreakKeyRequired {
				t.Fatal("missing initial challenge")
			}
			var refreshed *coreauth.Auth
			if order == "renewal" {
				refreshed = base.Clone()
				refreshed.Metadata["access_token"] = "new"
				refreshed.CodexRefreshPatch = codex.NewCredentialRefreshPatch(base.Metadata, refreshed.Metadata, true, false)
			} else {
				f.write(record("new"))
				var err error
				refreshed, err = executor.NewCodexExecutor(f.handler.cfg).Refresh(t.Context(), base.Clone())
				if err != nil || refreshed.CodexRefreshPatch.UpstreamRefreshed() {
					t.Fatalf("expected disk-only adoption, err=%v", err)
				}
			}
			watch := func() {
				t.Helper()
				files, err := f.store.List(t.Context())
				if err != nil || len(files) != 1 {
					t.Fatal("failed to reload credential")
				}
				if _, err = f.manager.Update(coreauth.WithSkipPersist(t.Context()), files[0]); err != nil {
					t.Fatal(err)
				}
			}
			if order == "watcher_first" {
				watch()
			}
			if _, err := f.manager.UpdateRefreshedAuth(t.Context(), base, refreshed); err != nil {
				t.Fatal(err)
			}
			if order == "refresh_first" {
				watch()
			}
			got := f.current()
			if got.Metadata["access_token"] != "new" || got.DaybreakKeyRequired != (order == "renewal") {
				t.Error("recovery must clear only for an adopted login")
			}
			if order != "renewal" && (len(f.sessions.closed) != 1 || <-f.sessions.closed != blueFile) {
				t.Error("expected exactly one session invalidation for the replaced login")
			}
			if order == "access_only" {
				data, errRead := os.ReadFile(f.path)
				if errRead != nil || ojson.GetBytes(data, "refresh_token").Exists() || got.Metadata["refresh_token"] != nil {
					t.Error("refresh restored a secret from the old login")
				}
			}
		})
	}
}

type daybreakWriteFailure struct{ coreauth.Store }

func (daybreakWriteFailure) Save(context.Context, *coreauth.Auth) (string, error) {
	return "", errors.New("private store diagnostic")
}

func TestCodexDaybreakPendingRefresh(t *testing.T) {
	ctx := t.Context()
	f := newBlueCredential(t, `{"type":"codex","access_token":"old","refresh_token":"initial"}`)
	base := f.current()
	next := base.Clone()
	next.Metadata["access_token"], next.Metadata["refresh_token"] = "new", "rotated"
	next.CodexRefreshPatch = codex.NewCredentialRefreshPatch(base.Metadata, next.Metadata, true, false)
	f.manager.SetStore(daybreakWriteFailure{Store: f.store})
	if _, err := f.manager.UpdateRefreshedAuth(ctx, base, next); err != nil {
		t.Fatal(err)
	}
	f.manager.SetStore(f.store)
	f.discover()
	const body = `{"name":"eligible.json","daybreak_blue":true}`
	f.request("PATCH", "credentials/fields", body, 500)
	if got := f.current(); !got.CodexRefreshPatch.Pending() || got.Metadata["access_token"] != "new" || got.Metadata["daybreak_blue"] == true {
		t.Fatal("rejected settings edit reloaded the old grant")
	}
	f.manager.MarkResult(ctx, coreauth.Result{AuthID: blueFile, Provider: "codex", CredentialVersion: f.current().CredentialVersion, Success: true})
	f.request("PATCH", "credentials/fields", body, 200)
	if data, err := os.ReadFile(f.path); err != nil || ojson.GetBytes(data, "refresh_token").String() != "rotated" || !ojson.GetBytes(data, "daybreak_blue").Bool() {
		t.Fatal("retry lost the rotation or preference")
	}
}

func TestCodexDaybreakWriteFailure(t *testing.T) {
	for _, initial := range []bool{false, true} {
		data := fmt.Sprintf(`{"type":"codex","access_token":"fixture","daybreak_blue":%t}`, initial)
		f := newBlueCredential(t, data)
		f.manager.SetStore(daybreakWriteFailure{Store: f.store})
		f.discover()
		body := fmt.Sprintf(`{"name":"eligible.json","daybreak_blue":%t,"note":"edited"}`, !initial)
		response := f.request("PATCH", "credentials/fields", body, 500)
		current := f.current()
		if strings.Contains(response, "private store diagnostic") || current.Metadata["daybreak_blue"] != initial || current.Metadata["note"] != nil {
			t.Fatal("failed save must leave runtime unchanged and return a safe error")
		}
	}
}

func TestCodexDaybreakCredentialWorkflow(t *testing.T) {
	t.Setenv("MANAGEMENT_PASSWORD", "")
	f := newBlueCredential(t, `{"type":" codex ","access_token":"synthetic","email":"test@example.test","account_id":"example"}`)
	request, list := f.request, f.list
	const enable = `{"name":"eligible.json","daybreak_blue":true}`
	if strings.Contains(list(), "daybreak") {
		t.Fatal("unknown credential advertised Daybreak")
	}
	request("PATCH", "credentials/fields", enable, 409)
	request("PATCH", "credentials/fields", `{"name":"eligible.json","daybreak_blue":"true"}`, 400)
	request("PATCH", "credentials/fields", `{"name":"eligible.json","daybreak_blue.enabled":true}`, 400)
	legacy := gin.New()
	legacy.PATCH("/v0/management/auth-files/fields", f.handler.PatchAuthFileFields)
	rec := httptest.NewRecorder()
	legacy.ServeHTTP(rec, httptest.NewRequest("PATCH", "/v0/management/auth-files/fields", strings.NewReader(`{"name":"eligible.json","daybreak_blue":"legacy"}`)))
	if rec.Code != 200 {
		t.Fatalf("legacy metadata PATCH changed, status %d", rec.Code)
	}
	tag := f.discover()
	if ojson.Get(list(), "files.0.daybreak_blue").Type != ojson.False {
		t.Fatal("eligible credential did not start off")
	}
	f.ifMatch = ""
	request("PATCH", "credentials/fields", enable, 412)
	f.ifMatch = "*"
	request("PATCH", "credentials/fields", enable, 412)
	f.ifMatch = tag
	request("PATCH", "credentials/fields", enable, 200)
	if !ojson.Get(list(), "files.0.daybreak_blue").Bool() {
		t.Fatal("switch did not persist")
	}
	data, errRead := os.ReadFile(f.path)
	if errRead != nil || !ojson.GetBytes(data, "daybreak_blue").Bool() || strings.Contains(string(data), "gpt-6-sol") || strings.Contains(string(data), strings.Trim(tag, "\"")) {
		t.Fatal("file must store the preference alone")
	}
	restarted := coreauth.NewManager(f.store, nil, nil)
	if errLoad := restarted.Load(t.Context()); errLoad != nil {
		t.Fatal(errLoad)
	}
	if restored, ok := restarted.GetByID("eligible.json"); !ok || restored.Metadata["daybreak_blue"] != true || restored.CodexCatalog != nil {
		t.Fatal("restart did not preserve only the preference")
	}
	f.challenge()
	if !ojson.Get(list(), "files.0.daybreak_key_required").Bool() {
		t.Fatal("missing hardware key recovery hint")
	}
	original := newCodexOAuthService
	t.Cleanup(func() { newCodexOAuthService = original })
	svc := &targetedRecoveryTestCodexOAuthService{authDir: filepath.Dir(f.path), email: "test@example.test", accountID: "other"}
	newCodexOAuthService = func(*config.Config) codexOAuthService { return svc }
	login := func() map[string]any {
		response := request("POST", "oauth/auth-url", `{"name":"eligible.json"}`, 200)
		return pollOAuthStatusUntilDone(t, f.router, ojson.Get(response, "state").String())
	}
	if status := login(); status["status"] != "error" || len(f.sessions.closed) != 0 || !ojson.Get(list(), "files.0.daybreak_key_required").Bool() {
		t.Fatal("mismatched sign-in changed the credential")
	}
	svc.accountID = "example"
	if status := login(); status["adopted"] != true {
		t.Fatal("matching grant was not adopted")
	}
	fresh := f.current()
	if fresh.DaybreakKeyRequired || fresh.CodexCatalog != nil || fresh.Metadata["daybreak_blue"] != true || len(f.sessions.closed) != 1 || <-f.sessions.closed != blueFile {
		t.Fatal("recovery must keep preference, revoke old catalog and close only matching sessions")
	}
	// A replacement can reach the file before the watcher updates the card.
	const replacement = `{"type":"codex","account_id":"example","access_token":"other"}`
	f.write(replacement)
	request("POST", "oauth/auth-url", `{"name":"eligible.json"}`, 409)
	if disk, err := os.ReadFile(f.path); err != nil || string(disk) != replacement {
		t.Fatal("recovery overwrote a different grant before the watcher ran")
	}
}

func TestCodexDaybreakStaleDrawer(t *testing.T) {
	const record = `{"type":"codex","account_id":"%s","access_token":"fixture-%s","refresh_token":"fixture"}`
	f := newBlueCredential(t, fmt.Sprintf(record, "first", "first"))
	first := f.discover()
	// A second login took the same filename before the first drawer saved.
	f.load(fmt.Sprintf(record, "second", "second"))
	second := f.discover()
	for _, tc := range []struct {
		revision string
		status   int
	}{{first, 412}, {second, 200}} {
		f.ifMatch = tc.revision
		f.request("PATCH", "credentials/fields", `{"name":"eligible.json","daybreak_blue":true}`, tc.status)
		current := f.current()
		data, err := os.ReadFile(f.path)
		if err != nil || current.Metadata["account_id"] != "second" || (current.Metadata["daybreak_blue"] == true) != (tc.status == 200) || ojson.GetBytes(data, "daybreak_blue").Bool() != (tc.status == 200) {
			t.Fatal("incorrect account preference after drawer save")
		}
	}
}

func TestCodexDaybreakDelayedRecovery(t *testing.T) {
	const original = `{"type":"codex","email":"owner@example.test","account_id":"same","access_token":"old","daybreak_blue":true}`
	const legacy = `{"type":"codex","access_token":"old"}`
	const workspace = `{"type":"codex","account_id":"same","access_token":"old"}`
	for _, tc := range []struct {
		name, start, concurrent string
		adopt                   bool
	}{
		{"other_account", original, strings.Replace(original, "same", "different", 1), false},
		{"other_email", original, strings.Replace(original, "owner@", "different@", 1), false},
		{"other_provider", original, strings.Replace(original, "codex", "claude", 1), false},
		{"lost_account", original, strings.Replace(original, `"account_id":"same",`, "", 1), false},
		{"deleted", original, "", false},
		{"switch_off", original, strings.Replace(original, "true", "false", 1), true},
		{"preference_removed", original, strings.Replace(original, `,"daybreak_blue":true`, "", 1), true},
		{"disabled", original, strings.Replace(original, "true", `false,"disabled":true`, 1), true},
		{"disabled_string", original, strings.Replace(original, "true", `false,"disabled":"true"`, 1), true},
		{"disabled_one", original, strings.Replace(original, "true", `false,"disabled":"1"`, 1), true},
		{"workspace_same", workspace, workspace, true},
		{"workspace_replaced", workspace, strings.Replace(workspace, "old", "different", 1), false},
		{"member_rotation", original, strings.NewReplacer("old", "rotated", "true", "false").Replace(original), true},
		{"legacy_same", legacy, legacy, true},
		{"legacy_replaced", legacy, strings.Replace(legacy, "old", "different", 1), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const name = blueFile
			f := newBlueCredential(t, tc.start)
			path, h := f.path, f.handler
			h.SetPostAuthHook(func(_ context.Context, a *coreauth.Auth) error {
				if tc.start == original && a.Metadata["daybreak_blue"] != true {
					t.Fatal("login did not read the original preference")
				}
				if tc.concurrent == "" {
					return os.Remove(path)
				}
				return os.WriteFile(path, []byte(tc.concurrent), 0600)
			})
			state := "delayed-" + tc.name
			RegisterOAuthSession(state, "codex")
			prior := f.current()
			target, errTarget := sdkauth.PrepareOAuthReauthorization(prior, sdkauth.OAuthFileCompatibility)
			if errTarget != nil {
				t.Fatal(errTarget)
			}
			SetOAuthSessionTarget(state, oauthRecoveryTarget{
				OAuthReauthorizationTarget: target,
				codexFileOwner:             codexOwnerOnDisk(prior.Metadata),
			})
			record := &coreauth.Auth{ID: name, FileName: name, Provider: "codex",
				Storage:  &codex.CodexTokenStorage{AccountID: "same", Email: "owner@example.test", AccessToken: "fresh", RefreshToken: "fixture"},
				Metadata: map[string]any{"account_id": "same", "email": "owner@example.test"}}
			_, ok := h.commitAndCompleteBuiltinOAuthSession(t.Context(), state, "codex", "", record, "Login failed", true)
			data, err := os.ReadFile(path)
			current := f.current()
			if !tc.adopt {
				if ok || string(data) != tc.concurrent || (tc.concurrent == "" && !os.IsNotExist(err)) || current.Metadata["access_token"] != "old" {
					t.Error("delayed login overwrote or recreated a lost target")
				}
				return
			}
			if !ok || err != nil || ojson.GetBytes(data, "access_token").String() != "fresh" || ojson.GetBytes(data, "daybreak_blue").Bool() ||
				record.Metadata["daybreak_blue"] == true || current.Metadata["daybreak_blue"] == true || current.Metadata["access_token"] != "fresh" {
				t.Error("login restored an obsolete preference or failed to adopt the new grant")
			}
			if strings.HasPrefix(tc.name, "disabled") && (!record.Disabled || !current.Disabled || !ojson.GetBytes(data, "disabled").Bool()) {
				t.Error("login re-enabled a disabled credential")
			}
		})
	}
}

func TestCodexDaybreakBrowserLoginOwner(t *testing.T) {
	for _, tc := range []struct{ name, account, member string }{
		{"same", "same", "member@example.test"},
		{"replacement", "replacement", "member@example.test"},
		{"no_account", "", "member@example.test"},
		{"no_member", "same", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			const name = "login.json"
			if err := os.WriteFile(filepath.Join(dir, name), []byte(`{"type":"codex","account_id":"same","email":"member@example.test","access_token":"old","daybreak_blue":true,"note":"keep"}`), 0600); err != nil {
				t.Fatal(err)
			}
			store := sdkauth.NewFileTokenStore()
			h := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: dir}, nil)
			h.tokenStore = store
			record := &coreauth.Auth{ID: name, FileName: name, Provider: "codex",
				Storage:  &codex.CodexTokenStorage{AccountID: tc.account, Email: tc.member, AccessToken: "fresh", RefreshToken: "fixture"},
				Metadata: map[string]any{"account_id": tc.account, "email": tc.member}}
			if _, err := h.saveTokenRecord(t.Context(), record); err != nil {
				t.Fatal(err)
			}
			saved, err := store.List(t.Context())
			if err != nil || len(saved) != 1 {
				t.Fatalf("could not reload login: %v", err)
			}
			for _, a := range []*coreauth.Auth{record, saved[0]} {
				if a.Metadata["account_id"] != tc.account || a.Metadata["note"] != "keep" || a.Metadata["access_token"] != "fresh" || (a.Metadata["daybreak_blue"] == true) != (tc.name == "same") {
					t.Error("login did not keep the preference with its account")
				}
			}
		})
	}
}

func TestCodexDaybreakDeletedCredential(t *testing.T) {
	f := newBlueCredential(t, `{"type":"codex","access_token":"fixture"}`)
	f.discover()
	if err := os.Remove(f.path); err != nil {
		t.Fatal(err)
	}
	f.request("PATCH", "credentials/fields", `{"name":"eligible.json","daybreak_blue":true,"disabled":true}`, 409)
	current := f.current()
	if _, err := os.Stat(f.path); !os.IsNotExist(err) || current.Disabled || current.Metadata["daybreak_blue"] != nil {
		t.Error("a skipped save recreated the file or published uncommitted fields")
	}
}

func TestCodexDaybreakConflictUsesV8Parser(t *testing.T) {
	const replacement = `{"type":"codex","account_id":"second","access_token":"replacement"}`
	claimed := pluginapi.AuthData{ID: "claimed", Provider: "codex", Metadata: map[string]any{"access_token": "plugin"}}
	for _, tc := range []struct {
		name   string
		result pluginapi.AuthParseResponse
		err    error
		want   string
	}{
		{"decline", pluginapi.AuthParseResponse{}, nil, blueFile},
		{"claim", pluginapi.AuthParseResponse{Handled: true, Auth: claimed}, nil, claimed.ID},
		{"multiple", pluginapi.AuthParseResponse{Handled: true, Auths: []pluginapi.AuthData{claimed, {ID: "other", Provider: "codex"}}}, nil, "claimed,other"},
		{"empty", pluginapi.AuthParseResponse{Handled: true}, nil, ""},
		{"error", pluginapi.AuthParseResponse{}, errors.New("plugin unavailable"), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newBlueCredential(t, `{"type":"codex","account_id":"first","access_token":"original"}`)
			f.discover()
			var synced []string
			f.handler.SetPostAuthPersistHook(func(_ context.Context, a *coreauth.Auth) error {
				synced = append(synced, a.ID)
				return nil
			})
			host := pluginhost.New()
			host.RegisterPluginForTest("fixture", pluginapi.Plugin{Capabilities: pluginapi.Capabilities{AuthProvider: &v8UploadTestAuthProvider{
				testAuthProvider: testAuthProvider{identifier: "codex"},
				parseFn: func(context.Context, pluginapi.AuthParseRequest) (pluginapi.AuthParseResponse, error) {
					if f.handler.v8AuthUploadMu.TryLock() {
						f.handler.v8AuthUploadMu.Unlock()
						t.Error("a newer upload could complete during conflict parsing")
					}
					return tc.result, tc.err
				},
			}}})
			f.handler.SetPluginHost(host)
			f.write(replacement)
			f.request("PATCH", "credentials/fields", `{"name":"eligible.json","daybreak_blue":true}`, 409)
			if data, err := os.ReadFile(f.path); err != nil || string(data) != replacement {
				t.Fatal("conflicting save changed the replacement file")
			}
			if got := strings.Join(managerAuthIDs(f.manager), ","); got != tc.want {
				t.Fatalf("reloaded IDs = %q, want %q", got, tc.want)
			}
			if got := strings.Join(synced, ","); got != tc.want {
				t.Errorf("watcher notified for %q, want %q", got, tc.want)
			}
			for _, a := range f.manager.List() {
				if a.CanDiscoverCodexModels(time.Now()) != (tc.name == "decline") || a.CodexCatalog != nil || a.Metadata["daybreak_blue"] != nil {
					t.Error("reloaded credential has incorrect ownership or inherited the rejected settings")
				}
			}
		})
	}
}

func TestCodexDaybreakAccountChange(t *testing.T) {
	const initial = `{"type":"codex","account_id":"first","email":"member@example.test","access_token":"fixture","refresh_token":"original","note":"first","proxy_url":"http://old.example.test","headers":{"X-Test":"first"}}`
	const proxy = `"proxy_url":"http://old.example.test"`
	rotated := strings.NewReplacer("fixture", "rotated", "original", "new").Replace(initial)
	for _, tc := range []struct {
		name, disk string
		status     int
	}{
		{"account_only", "", 0},
		{"disk_rotation", rotated, 200},
		{"other_member", strings.Replace(rotated, "member@", "another@", 1), 409},
		{"unknown_member", strings.NewReplacer(`"email":"member@example.test",`, "", `,"refresh_token":"new"`, "").Replace(rotated), 409},
		{"email_case", strings.Replace(rotated, "member@", "MEMBER@", 1), 200},
		{"access_only_rotation", strings.Replace(rotated, `,"refresh_token":"new"`, "", 1), 200},
		{"disk_replacement", strings.NewReplacer("first", "second", "old.example", "new.example").Replace(rotated), 409},
		{"disable", strings.Replace(initial, proxy, proxy+`,"disabled":true`, 1), 409},
		{"reroute", strings.Replace(initial, "old.example", "new.example", 1), 409},
		{"removed_proxy", strings.Replace(initial, proxy+",", "", 1), 409},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rotation := tc.status == 200
			f := newBlueCredential(t, initial)
			f.discover()
			before := f.current()
			if tc.name == "account_only" {
				_, _, err := f.manager.Modify(coreauth.WithSkipPersist(t.Context()), blueFile, 0, func(a *coreauth.Auth) error {
					a.Metadata["account_id"] = "second"
					return nil
				})
				if err != nil {
					t.Fatal(err)
				}
			} else {
				f.write(tc.disk)
				f.request("PATCH", "credentials/fields", `{"name":"eligible.json","daybreak_blue":true,"note":"edited"}`, tc.status)
				data, errRead := os.ReadFile(f.path)
				if errRead != nil || (!rotation && string(data) != tc.disk) {
					t.Fatal("rejected patch modified the credential")
				}
				if !rotation && tc.name != "disk_replacement" {
					current := f.current()
					if current.Metadata["note"] != "first" ||
						current.Metadata["daybreak_blue"] == true || current.Disabled != (tc.name == "disable") ||
						current.ProxyURL != ojson.Get(tc.disk, "proxy_url").String() {
						t.Error("settings save undid a concurrent change on disk or in runtime")
					}
					return
				}
				if ojson.GetBytes(data, "access_token").String() != "rotated" || ojson.GetBytes(data, "daybreak_blue").Bool() != rotation {
					t.Error("disk credentials or account preference not preserved")
				}
				if tc.name == "access_only_rotation" && ojson.GetBytes(data, "refresh_token").Exists() {
					t.Error("old refresh token restored on disk")
				}
			}
			after := f.current()
			if tc.name == "disk_replacement" && (after.Metadata["note"] != "second" || after.Attributes["header:X-Test"] != "second" || after.ProxyURL != "http://new.example.test") {
				t.Error("stale settings leaked into the replacement account")
			}
			if after.CredentialVersion <= before.CredentialVersion || after.CodexCatalog != nil || after.DaybreakBlueForModel("gpt-6-sol", time.Now()) || len(f.sessions.closed) != 1 || <-f.sessions.closed != blueFile {
				t.Error("credential changed without invalidating the old catalog and socket")
			}
			if rotation && (after.Metadata["access_token"] != "rotated" || (tc.name == "access_only_rotation" && after.Metadata["refresh_token"] != nil)) {
				t.Error("old grant retained in runtime")
			}
			if (after.Metadata["daybreak_blue"] == true) != rotation || (after.Metadata["account_id"] == "first") != rotation {
				t.Error("manager published a preference on the wrong account")
			}
		})
	}
}
