package cliproxy

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/pluginhost"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	_ "github.com/router-for-me/CLIProxyAPI/v8/internal/thinking/provider/claude"
	sdkAuth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

type claudeModelsFixture struct {
	t         *testing.T
	service   *Service
	refresher *claudeModelRefresher
	now       time.Time

	// The next response.
	list *sdkAuth.ClaudeCodeModelList
	err  error
	// The requests so far, by auth ID, and the list each of them revalidated.
	requested  []string
	revalidate []*sdkAuth.ClaudeCodeModelList
}

func newClaudeModelsFixture(t *testing.T, auths ...*coreauth.Auth) *claudeModelsFixture {
	t.Helper()
	f := &claudeModelsFixture{t: t, now: time.Now(), service: &Service{cfg: &config.Config{}, coreManager: coreauth.NewManager(nil, nil, nil)}}
	f.refresher = &claudeModelRefresher{
		service: f.service,
		logins:  make(map[string]*claudeLoginModels),
		fetch: func(_ context.Context, auth *coreauth.Auth, previous *sdkAuth.ClaudeCodeModelList) (*sdkAuth.ClaudeCodeModelList, error) {
			f.requested = append(f.requested, auth.ID)
			f.revalidate = append(f.revalidate, previous)
			return f.list, f.err
		},
	}
	f.service.claudeModels.Store(f.refresher)
	for _, auth := range auths {
		registered, errRegister := f.service.coreManager.Register(coreauth.WithSkipPersist(t.Context()), auth)
		if errRegister != nil {
			t.Fatal(errRegister)
		}
		t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(auth.ID) })
		f.service.registerModelsForAuth(t.Context(), registered)
	}
	return f
}

// refresh runs every refresh due after the given delay and returns how many there were.
func (f *claudeModelsFixture) refresh(after time.Duration) int {
	f.t.Helper()
	f.now = f.now.Add(after)
	count := 0
	for refresh := f.refresher.nextRefresh(f.t.Context(), f.now); refresh != nil; refresh = f.refresher.nextRefresh(f.t.Context(), f.now) {
		refresh()
		count++
	}
	return count
}

// update changes a login and registers it again, like the service does.
func (f *claudeModelsFixture) update(id string, edit func(auth *coreauth.Auth)) {
	f.t.Helper()
	auth, _ := f.service.coreManager.GetByID(id)
	edit(auth)
	updated, errUpdate := f.service.coreManager.Update(coreauth.WithSkipPersist(f.t.Context()), auth)
	if errUpdate != nil {
		f.t.Fatal(errUpdate)
	}
	f.service.registerModelsForAuth(f.t.Context(), updated)
}

// open sends the request due after the given delay and leaves it open. finish lets it
// answer with the current list, even if it was cancelled, and waits until it is handled.
func (f *claudeModelsFixture) open(after time.Duration) (request context.Context, finish func()) {
	f.t.Helper()
	fetch, list := f.refresher.fetch, f.list
	started, answer := make(chan context.Context), make(chan struct{})
	f.refresher.fetch = func(ctx context.Context, _ *coreauth.Auth, _ *sdkAuth.ClaudeCodeModelList) (*sdkAuth.ClaudeCodeModelList, error) {
		started <- ctx
		<-answer
		return list, nil
	}
	f.now = f.now.Add(after)
	refresh := f.refresher.nextRefresh(f.t.Context(), f.now)
	if refresh == nil {
		f.t.Fatal("no request is due")
	}
	handled := make(chan struct{})
	go func() {
		defer close(handled)
		refresh()
	}()
	request = <-started
	f.refresher.fetch = fetch
	finish = sync.OnceFunc(func() {
		close(answer)
		<-handled
	})
	f.t.Cleanup(finish)
	return request, finish
}

// added returns the registered model IDs that the static catalog lacks, and fails
// if a catalog model is missing.
func (f *claudeModelsFixture) added(authID string) []string {
	f.t.Helper()
	registered := make(map[string]bool)
	for _, model := range registry.GetGlobalRegistry().GetModelsForClient(authID) {
		registered[model.ID] = true
	}
	for _, model := range registry.GetClaudeModels() {
		if !registered[model.ID] {
			f.t.Fatalf("catalog model %s is no longer registered for %s", model.ID, authID)
		}
		delete(registered, model.ID)
	}
	var added []string
	for id := range registered {
		added = append(added, id)
	}
	slices.Sort(added)
	return added
}

func claudeModelsLogin(id string) *coreauth.Auth {
	return &coreauth.Auth{ID: id, Provider: "claude", Metadata: map[string]any{"access_token": "sk-ant-oat01-" + id, "organization_uuid": "org-1"}}
}

func claudeModelRow(id string, edit func(*sdkAuth.ClaudeCodeModel)) sdkAuth.ClaudeCodeModel {
	row := sdkAuth.ClaudeCodeModel{ID: id, Name: "Opus 9", OfferedOn: []string{"first_party", "bedrock"}}
	row.Runtime.MaxInputTokens, row.Runtime.MaxOutputTokens = 2000000, 256000
	row.Runtime.EffortLevels = []string{"low", "high"}
	row.Runtime.Capabilities = []string{"mm_images"}
	if edit != nil {
		edit(&row)
	}
	return row
}

func TestClaudeModelRefreshAddsUsableModels(t *testing.T) {
	const id = "claude-models-usable"
	f := newClaudeModelsFixture(t, claudeModelsLogin(id))
	f.list = &sdkAuth.ClaudeCodeModelList{Models: []sdkAuth.ClaudeCodeModel{
		claudeModelRow("claude-opus-9", nil),
		claudeModelRow("claude-everywhere-9", func(m *sdkAuth.ClaudeCodeModel) { m.OfferedOn = nil }),
		claudeModelRow("claude-disabled-9", func(m *sdkAuth.ClaudeCodeModel) { m.Disabled = true }),
		claudeModelRow("claude-bedrock-9", func(m *sdkAuth.ClaudeCodeModel) { m.OfferedOn = []string{"bedrock"} }),
		claudeModelRow("claude-future-9", func(m *sdkAuth.ClaudeCodeModel) { m.MinClaudeCodeVersion = "2.1.99999" }),
		claudeModelRow("claude-opus-5-6", func(m *sdkAuth.ClaudeCodeModel) { m.Name = "Renamed" }),
	}}
	if got := f.refresh(0); got != 1 {
		t.Fatalf("refreshes = %d, want 1", got)
	}
	if got, want := f.added(id), []string{"claude-everywhere-9", "claude-opus-9"}; !slices.Equal(got, want) {
		t.Fatalf("added models = %v, want %v", got, want)
	}

	info := registry.GetGlobalRegistry().GetModelInfo("claude-opus-9", "claude")
	if info == nil || info.DisplayName != "Claude Opus 9" || info.ContextLength != 2000000 || info.MaxCompletionTokens != 256000 || !slices.Equal(info.SupportedInputModalities, []string{"text", "image"}) {
		t.Fatalf("model info = %+v", info)
	}
	if info.Thinking == nil || !slices.Equal(info.Thinking.Levels, []string{"low", "high"}) || info.Thinking.ZeroAllowed {
		t.Fatalf("thinking = %+v, want the listed levels without a way to disable thinking", info.Thinking)
	}
	if known := registry.GetGlobalRegistry().GetModelInfo("claude-opus-5-6", "claude"); known == nil || known.DisplayName != "Claude Opus 5.6" {
		t.Fatalf("catalog model info = %+v, want the catalog's own metadata", known)
	}

	f.refresh(4 * time.Hour)
	if got := f.revalidate[1]; got != f.list {
		t.Fatalf("second request revalidated %p, want the first list %p", got, f.list)
	}

	f.list = &sdkAuth.ClaudeCodeModelList{}
	f.refresh(4 * time.Hour)
	if got := f.added(id); len(got) != 0 {
		t.Fatalf("models still added after their withdrawal: %v", got)
	}
}

// A model must be offered exactly while the advertised Claude Code version may use it,
// without waiting for the next list.
func TestClaudeModelsFollowAdvertisedVersion(t *testing.T) {
	const id = "claude-models-version"
	f := newClaudeModelsFixture(t, claudeModelsLogin(id))
	f.service.pluginHost = pluginhost.New()
	f.list = &sdkAuth.ClaudeCodeModelList{Models: []sdkAuth.ClaudeCodeModel{
		claudeModelRow("claude-opus-9", func(m *sdkAuth.ClaudeCodeModel) { m.MinClaudeCodeVersion = "2.1.350" }),
		claudeModelRow("claude-future-9", func(m *sdkAuth.ClaudeCodeModel) { m.MinClaudeCodeVersion = "2.1.99999" }),
	}}
	f.refresh(0)
	if got := f.added(id); !slices.Equal(got, []string{"claude-opus-9"}) {
		t.Fatalf("added models = %v, want claude-opus-9", got)
	}

	f.service.applyConfigUpdate(&config.Config{ClaudeHeaderDefaults: internalconfig.ClaudeHeaderDefaults{UserAgent: "claude-cli/2.1.340 (external, cli)"}})
	if got := f.added(id); len(got) != 0 {
		t.Fatalf("models still added after a reload that pinned an older version: %v", got)
	}
	f.service.applyConfigUpdate(&config.Config{})
	if got := f.added(id); !slices.Equal(got, []string{"claude-opus-9"}) {
		t.Fatalf("added models after unpinning = %v, want claude-opus-9", got)
	}

	t.Cleanup(helps.SetClaudeCodeVersionForTest("2.1.99999"))
	if got := f.refresh(time.Minute); got != 0 {
		t.Fatalf("requests after the release channel moved = %d, want 0", got)
	}
	if got, want := f.added(id), []string{"claude-future-9", "claude-opus-9"}; !slices.Equal(got, want) {
		t.Fatalf("added models after the release channel moved = %v, want %v", got, want)
	}
}

func TestClaudeModelRefreshFailuresKeepModels(t *testing.T) {
	const id = "claude-models-failure"
	f := newClaudeModelsFixture(t, claudeModelsLogin(id))
	f.list = &sdkAuth.ClaudeCodeModelList{Models: []sdkAuth.ClaudeCodeModel{claudeModelRow("claude-opus-9", nil)}}
	f.refresh(0)
	if got := f.refresh(2 * time.Hour); got != 0 {
		t.Fatalf("refreshes while the list is fresh = %d, want 0", got)
	}

	for _, testCase := range []struct {
		err       error
		wantRetry bool
	}{
		{err: errors.New("connection reset"), wantRetry: true},
		{err: sdkAuth.ClaudeCodeModelListStatusError(http.StatusServiceUnavailable), wantRetry: true},
		{err: sdkAuth.ClaudeCodeModelListStatusError(http.StatusTooManyRequests), wantRetry: true},
		{err: sdkAuth.ClaudeCodeModelListStatusError(http.StatusForbidden)},
	} {
		f.err = testCase.err
		if got := f.refresh(4 * time.Hour); got != 1 {
			t.Fatalf("%v: due refreshes = %d, want 1", testCase.err, got)
		}
		if got := f.added(id); !slices.Equal(got, []string{"claude-opus-9"}) {
			t.Fatalf("%v: added models = %v, want them kept", testCase.err, got)
		}
		if retried := f.refresh(6*time.Minute) == 1; retried != testCase.wantRetry {
			t.Fatalf("%v: retried = %v, want %v", testCase.err, retried, testCase.wantRetry)
		}
	}
}

func TestClaudeModelRefreshIgnoresOtherCredentials(t *testing.T) {
	gateway := claudeModelsLogin("claude-models-gateway")
	gateway.Attributes = map[string]string{"base_url": "https://gateway.example.com"}
	disabled := claudeModelsLogin("claude-models-disabled")
	disabled.Disabled = true
	f := newClaudeModelsFixture(t,
		&coreauth.Auth{ID: "claude-models-api-key", Provider: "claude", Attributes: map[string]string{"api_key": "sk-ant-api03-test"}},
		&coreauth.Auth{ID: "claude-models-codex", Provider: "codex", Metadata: map[string]any{"access_token": "sk-ant-oat01-test"}},
		gateway, disabled,
	)
	f.list = &sdkAuth.ClaudeCodeModelList{Models: []sdkAuth.ClaudeCodeModel{claudeModelRow("claude-opus-9", nil)}}
	f.refresh(0)
	if len(f.requested) != 0 {
		t.Fatalf("requested model lists for %v, want none", f.requested)
	}
	if got := f.added("claude-models-api-key"); len(got) != 0 {
		t.Fatalf("API key gained models %v", got)
	}
}

func TestClaudeModelRefreshFollowsOrganization(t *testing.T) {
	for name, errSecond := range map[string]error{
		"listed":  nil,
		"refused": sdkAuth.ClaudeCodeModelListStatusError(http.StatusForbidden),
	} {
		t.Run(name, func(t *testing.T) {
			id := "claude-models-organization-" + name
			f := newClaudeModelsFixture(t, claudeModelsLogin(id))
			f.list = &sdkAuth.ClaudeCodeModelList{ETag: `"org-1"`, Models: []sdkAuth.ClaudeCodeModel{claudeModelRow("claude-opus-9", nil)}}
			f.refresh(0)

			f.update(id, func(auth *coreauth.Auth) { auth.Metadata["organization_uuid"] = "org-2" })
			if got := f.added(id); len(got) != 0 {
				t.Fatalf("the moved login was registered with models of the previous organization: %v", got)
			}
			f.list, f.err = &sdkAuth.ClaudeCodeModelList{ETag: `"org-2"`}, errSecond
			if got := f.refresh(time.Minute); got != 1 {
				t.Fatalf("refreshes after the organization changed = %d, want 1", got)
			}
			if got := f.revalidate[1]; got != nil {
				t.Fatalf("list of another organization was revalidated: %+v", got)
			}
			if got := f.added(id); len(got) != 0 {
				t.Fatalf("models of the previous organization remain: %v", got)
			}
		})
	}
}

// A refusal says nothing about another token or proxy. A list stays good with either.
func TestClaudeModelRefreshAsksAgainAfterCredentialChange(t *testing.T) {
	for name, change := range map[string]func(auth *coreauth.Auth){
		"token": func(auth *coreauth.Auth) { auth.Metadata["access_token"] = "sk-ant-oat01-renewed" },
		"proxy": func(auth *coreauth.Auth) { auth.ProxyURL = "http://127.0.0.1:1" },
	} {
		t.Run(name, func(t *testing.T) {
			id := "claude-models-changed-" + name
			f := newClaudeModelsFixture(t, claudeModelsLogin(id))
			f.err = sdkAuth.ClaudeCodeModelListStatusError(http.StatusUnauthorized)
			f.refresh(0)
			if got := f.refresh(time.Minute); got != 0 {
				t.Fatalf("requests after a refusal = %d, want 0", got)
			}

			f.update(id, change)
			f.list, f.err = &sdkAuth.ClaudeCodeModelList{Models: []sdkAuth.ClaudeCodeModel{claudeModelRow("claude-opus-9", nil)}}, nil
			if got := f.refresh(time.Minute); got != 1 {
				t.Fatalf("requests after the change = %d, want 1", got)
			}
			f.update(id, func(auth *coreauth.Auth) {
				auth.Metadata["access_token"], auth.ProxyURL = "sk-ant-oat01-again", "http://127.0.0.1:2"
			})
			if got := f.refresh(time.Minute); got != 0 {
				t.Fatalf("requests although there is a list = %d, want 0", got)
			}
			if got := f.added(id); !slices.Equal(got, []string{"claude-opus-9"}) {
				t.Fatalf("added models = %v, want claude-opus-9", got)
			}
		})
	}
}

func TestClaudeModelRefreshWithoutOrganization(t *testing.T) {
	const id = "claude-models-no-organization"
	login := claudeModelsLogin(id)
	delete(login.Metadata, "organization_uuid")
	f := newClaudeModelsFixture(t, login)
	f.list = &sdkAuth.ClaudeCodeModelList{Models: []sdkAuth.ClaudeCodeModel{claudeModelRow("claude-opus-9", nil)}}
	f.refresh(0)

	// Another token may belong to another login.
	f.update(id, func(auth *coreauth.Auth) { auth.Metadata["access_token"] = "sk-ant-oat01-other" })
	f.list = &sdkAuth.ClaudeCodeModelList{Models: []sdkAuth.ClaudeCodeModel{claudeModelRow("claude-other-9", nil)}}
	if got := f.refresh(time.Minute); got != 1 {
		t.Fatalf("requests with another token = %d, want 1", got)
	}

	// The first message or token renewal often tells the organization. The list stays.
	f.update(id, func(auth *coreauth.Auth) { auth.Metadata["organization_uuid"] = "org-1" })
	f.err = sdkAuth.ClaudeCodeModelListStatusError(http.StatusForbidden)
	if got := f.refresh(time.Minute); got != 0 {
		t.Fatalf("requests after the organization became known = %d, want 0", got)
	}
	if got := f.added(id); !slices.Equal(got, []string{"claude-other-9"}) {
		t.Fatalf("added models = %v, want claude-other-9", got)
	}

	f.update(id, func(auth *coreauth.Auth) { auth.Metadata["organization_uuid"] = "org-2" })
	if got := f.added(id); len(got) != 0 {
		t.Fatalf("models of org-1 remain in org-2: %v", got)
	}
}

// Reloads and login updates register a login without the refresher, which must still
// notice when the next list lacks what they registered.
func TestClaudeModelRefreshWithdrawsModelsRegisteredElsewhere(t *testing.T) {
	const id = "claude-models-registered-elsewhere"
	f := newClaudeModelsFixture(t, claudeModelsLogin(id))
	f.list = &sdkAuth.ClaudeCodeModelList{Models: []sdkAuth.ClaudeCodeModel{
		claudeModelRow("claude-future-9", func(m *sdkAuth.ClaudeCodeModel) { m.MinClaudeCodeVersion = "2.1.99999" }),
	}}
	f.refresh(0)
	t.Cleanup(helps.SetClaudeCodeVersionForTest("2.1.99999"))
	f.update(id, func(*coreauth.Auth) {})
	if got := f.added(id); !slices.Equal(got, []string{"claude-future-9"}) {
		t.Fatalf("added models at the newer version = %v, want claude-future-9", got)
	}

	f.list = &sdkAuth.ClaudeCodeModelList{}
	f.refresh(4 * time.Hour)
	if got := f.added(id); len(got) != 0 {
		t.Fatalf("models still added after their withdrawal: %v", got)
	}
}

// The refresher itself withdraws the models of a login it no longer follows, even if
// nothing else registers the login again.
func TestClaudeModelRefreshWithdrawsModelsOfDroppedLogin(t *testing.T) {
	const id = "claude-models-dropped"
	f := newClaudeModelsFixture(t, claudeModelsLogin(id))
	f.list = &sdkAuth.ClaudeCodeModelList{Models: []sdkAuth.ClaudeCodeModel{claudeModelRow("claude-opus-9", nil)}}
	f.refresh(0)
	f.service.commitConfigUpdate(&config.Config{Claude: internalconfig.ClaudeConfig{FetchModelList: new(false)}})
	f.refresh(time.Minute)
	if got := f.added(id); len(got) != 0 {
		t.Fatalf("models still added: %v", got)
	}
}

func TestClaudeCodeModelWithoutEffortLevelsKeepsThinking(t *testing.T) {
	f := newClaudeModelsFixture(t, claudeModelsLogin("claude-models-thinking"))
	f.list = &sdkAuth.ClaudeCodeModelList{Models: []sdkAuth.ClaudeCodeModel{
		claudeModelRow("claude-haiku-9", func(m *sdkAuth.ClaudeCodeModel) { m.Runtime.EffortLevels = nil }),
	}}
	f.refresh(0)
	body := []byte(`{"model":"claude-haiku-9","max_tokens":32000,"thinking":{"type":"enabled","budget_tokens":4096},"messages":[]}`)
	out, errThinking := thinking.ApplyThinking(body, "claude-haiku-9", "claude", "claude", "claude")
	if errThinking != nil {
		t.Fatal(errThinking)
	}
	if got := ojson.GetBytes(out, "thinking.budget_tokens").Int(); got != 4096 {
		t.Fatalf("budget_tokens = %d, want the caller's 4096: %s", got, out)
	}
}

func TestClaudeModelRefreshSwitch(t *testing.T) {
	const id = "claude-models-switch"
	f := newClaudeModelsFixture(t, claudeModelsLogin(id))
	f.service.pluginHost = pluginhost.New()
	f.list = &sdkAuth.ClaudeCodeModelList{Models: []sdkAuth.ClaudeCodeModel{claudeModelRow("claude-opus-9", nil)}}
	f.refresh(0)
	if got := f.added(id); !slices.Equal(got, []string{"claude-opus-9"}) {
		t.Fatalf("added models by default = %v, want claude-opus-9", got)
	}

	request, finish := f.open(4 * time.Hour)
	f.service.applyConfigUpdate(&config.Config{Claude: internalconfig.ClaudeConfig{FetchModelList: new(false)}})
	if got := f.added(id); len(got) != 0 {
		t.Fatalf("models still added after the reload that turned the switch off: %v", got)
	}
	if got := f.refresh(24 * time.Hour); got != 0 {
		t.Fatalf("refreshes while switched off = %d, want 0", got)
	}
	if request.Err() == nil {
		t.Fatal("the open request was not cancelled")
	}
	finish()
	if got := f.added(id); len(got) != 0 {
		t.Fatalf("the open request added models %v after the switch was turned off", got)
	}

	f.service.applyConfigUpdate(&config.Config{})
	if got := f.refresh(time.Minute); got != 1 {
		t.Fatalf("refreshes after switching on again = %d, want 1", got)
	}
	if got := f.added(id); !slices.Equal(got, []string{"claude-opus-9"}) {
		t.Fatalf("added models after switching on again = %v, want claude-opus-9", got)
	}
}

func TestClaudeModelRefreshAbortsForUnusableLogin(t *testing.T) {
	for name, setUsable := range map[string]func(auth *coreauth.Auth, usable bool){
		"disabled": func(auth *coreauth.Auth, usable bool) { auth.Disabled = !usable },
		"expired": func(auth *coreauth.Auth, usable bool) {
			auth.Metadata["expired"] = "2000-01-01T00:00:00Z"
			if usable {
				auth.Metadata["expired"] = "2999-01-01T00:00:00Z"
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			id := "claude-models-unusable-" + name
			f := newClaudeModelsFixture(t, claudeModelsLogin(id))
			f.list = &sdkAuth.ClaudeCodeModelList{}
			update := func(usable bool) { f.update(id, func(auth *coreauth.Auth) { setUsable(auth, usable) }) }

			request, finish := f.open(0)
			update(false)

			// Another login that is due must not delay the cancellation.
			other, errRegister := f.service.coreManager.Register(coreauth.WithSkipPersist(t.Context()), claudeModelsLogin(id+"-other"))
			if errRegister != nil {
				t.Fatal(errRegister)
			}
			t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(other.ID) })
			refreshOther := f.refresher.nextRefresh(t.Context(), f.now)
			if refreshOther == nil {
				t.Fatal("the other login was not due")
			}
			if request.Err() == nil {
				t.Fatal("the open request was not cancelled")
			}
			refreshOther()
			if want := []string{other.ID}; !slices.Equal(f.requested, want) {
				t.Fatalf("requested lists of %v, want %v", f.requested, want)
			}
			finish()
			update(true)
			if got := f.refresh(time.Minute); got != 1 {
				t.Fatalf("requests once the login is usable again = %d, want 1", got)
			}

			// Nothing was open this time, so the list is still fresh.
			update(false)
			f.refresh(time.Minute)
			update(true)
			if got := f.refresh(time.Minute); got != 0 {
				t.Fatalf("requests for a login with a fresh list = %d, want 0", got)
			}
		})
	}
}

func TestClaudeModelRefreshReplacesStalledRequest(t *testing.T) {
	const id = "claude-models-stalled"
	f := newClaudeModelsFixture(t, claudeModelsLogin(id))
	f.list = &sdkAuth.ClaudeCodeModelList{Models: []sdkAuth.ClaudeCodeModel{claudeModelRow("claude-old-9", nil)}}
	stalled, finish := f.open(0)
	f.list = &sdkAuth.ClaudeCodeModelList{Models: []sdkAuth.ClaudeCodeModel{claudeModelRow("claude-new-9", nil)}}
	if got := f.refresh(4 * time.Hour); got != 1 {
		t.Fatalf("refreshes while a request is stalled = %d, want 1", got)
	}
	if stalled.Err() == nil {
		t.Fatal("the stalled request was not cancelled")
	}

	// Its late answer must not replace the newer list.
	finish()
	auth, _ := f.service.coreManager.GetByID(id)
	f.service.registerModelsForAuth(t.Context(), auth)
	if got := f.added(id); !slices.Equal(got, []string{"claude-new-9"}) {
		t.Fatalf("added models = %v, want claude-new-9", got)
	}
}
