package cliproxy

import (
	"context"
	"errors"
	"math/rand/v2"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	claudeauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/claude"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	sdkAuth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
	log "github.com/sirupsen/logrus"
)

const (
	// claudeModelsRefreshInterval exceeds the hour for which Claude Code reuses its
	// own list, so no login is asked more often than the CLI would ask.
	claudeModelsRefreshInterval = 3 * time.Hour
	claudeModelsRetryDelay      = 5 * time.Minute
	// claudeModelsStartGap keeps the requests of different logins from leaving at once.
	claudeModelsStartGap = time.Second
)

// claudeModelRefresher keeps the model list of every Claude Code login current.
type claudeModelRefresher struct {
	service *Service
	fetch   func(ctx context.Context, auth *coreauth.Auth, previous *sdkAuth.ClaudeCodeModelList) (*sdkAuth.ClaudeCodeModelList, error)

	mu     sync.Mutex
	logins map[string]*claudeLoginModels // by auth ID
}

// claudeLoginModels is what one login's model list said last.
type claudeLoginModels struct {
	// request is the latest one. answered tells that it brought a list.
	request  claudeModelsRequest
	answered bool
	// list outlives failed refreshes and is revalidated by the next one.
	list *sdkAuth.ClaudeCodeModelList
	// registered holds the listed models that the login's latest registration got.
	registered []sdkAuth.ClaudeCodeModel
	dueAt      time.Time
	// cancel ends the open request. It is nil while there is none.
	cancel context.CancelFunc
}

// claudeModelsRequest is what the answer to a list request may depend on.
type claudeModelsRequest struct {
	organization, token, proxyURL string
}

func claudeModelsRequestFor(cfg *config.Config, auth *coreauth.Auth) claudeModelsRequest {
	proxyURL := strings.TrimSpace(auth.ProxyURL)
	if proxyURL == "" {
		proxyURL = strings.TrimSpace(cfg.ProxyURL)
	}
	return claudeModelsRequest{
		organization: sdkAuth.ClaudeOrganizationUUID(auth),
		token:        claudeauth.ReadMetadataString(&auth.Metadata, "access_token"),
		proxyURL:     proxyURL,
	}
}

// sameLogin reports whether next asks for the login that q asked for. An organization
// that only became known does not make it another login.
func (q claudeModelsRequest) sameLogin(next claudeModelsRequest) bool {
	return q.organization == "" || q.organization == next.organization
}

// abort ends the open request, if there is one, and makes the login due again.
func (l *claudeLoginModels) abort() {
	if l.cancel == nil {
		return
	}
	l.cancel()
	l.cancel = nil
	l.dueAt = time.Time{}
}

func (s *Service) startClaudeModelRefresh(ctx context.Context) {
	if s.coreManager == nil {
		return
	}
	r := &claudeModelRefresher{
		service: s,
		logins:  make(map[string]*claudeLoginModels),
		fetch: func(ctx context.Context, auth *coreauth.Auth, previous *sdkAuth.ClaudeCodeModelList) (*sdkAuth.ClaudeCodeModelList, error) {
			cfg := s.currentConfig()
			return sdkAuth.FetchClaudeCodeModels(ctx, cfg, auth, helps.DefaultClaudeUserAgent(cfg), previous)
		},
	}
	s.claudeModels.Store(r)
	go r.run(ctx)
}

func (r *claudeModelRefresher) run(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		wait := ticker.C
		if refresh := r.nextRefresh(ctx, time.Now()); refresh != nil {
			go refresh()
			wait = time.After(claudeModelsStartGap)
		}
		select {
		case <-ctx.Done():
			return
		case <-wait:
		}
	}
}

// nextRefresh returns the refresh of one login that is due, or nil if none is. Logins
// that are not due only have their known list published again if that changed.
func (r *claudeModelRefresher) nextRefresh(ctx context.Context, now time.Time) func() {
	var ids []string
	if r.service.currentConfig().Claude.FetchModelListEnabled() {
		ids = r.service.coreManager.IDsByProvider("claude")
	}
	usable := make(map[string]bool) // has every login, and whether it can be asked now
	var askable []*coreauth.Auth
	for _, id := range ids {
		auth, found := r.service.coreManager.GetByID(id)
		if !found || !sdkAuth.IsClaudeCodeLogin(auth) {
			continue
		}
		usable[id] = !auth.Disabled && auth.Status != coreauth.StatusDisabled && auth.HasValidAccessToken(now)
		if usable[id] {
			askable = append(askable, auth)
		}
	}

	// Clean up first: the loop below ends at the first login that is due.
	var dropped []string
	r.mu.Lock()
	for id, login := range r.logins {
		canAsk, present := usable[id]
		if !canAsk {
			login.abort()
		}
		if !present {
			delete(r.logins, id)
			dropped = append(dropped, id)
		}
	}
	r.mu.Unlock()
	for _, id := range dropped {
		// Withdraws the listed models if the login still exists or was added again.
		r.register(ctx, id)
	}

	for _, auth := range askable {
		if refresh := r.beginRefresh(ctx, auth, now); refresh != nil {
			return refresh
		}
		r.publish(ctx, auth.ID)
	}
	return nil
}

// beginRefresh returns nil while the login need not be asked. A request that is still
// open when the login is due again is replaced, so a stalled connection cannot keep a
// list from refreshing and the request needs no timeout.
func (r *claudeModelRefresher) beginRefresh(ctx context.Context, auth *coreauth.Auth, now time.Time) func() {
	request := claudeModelsRequestFor(r.service.currentConfig(), auth)
	r.mu.Lock()
	defer r.mu.Unlock()
	login := r.logins[auth.ID]
	if login == nil {
		login = &claudeLoginModels{}
		r.logins[auth.ID] = login
	}
	sameLogin := login.request.sameLogin(request)
	// The list of an organization stays good whatever token and proxy it came through.
	// A refused or open request only tells about its own, and without an organization
	// another token may belong to another login.
	unchanged := login.request == request || login.answered && request.organization != ""
	if sameLogin && unchanged && now.Before(login.dueAt) {
		login.request = request
		return nil
	}
	login.abort()
	if !sameLogin {
		// publish withdraws the models of the previous organization.
		login.list = nil
	}
	login.request, login.answered = request, false
	requestCtx, cancel := context.WithCancel(ctx)
	login.cancel = cancel
	login.dueAt = now.Add(claudeModelsRefreshInterval + rand.N(claudeModelsRefreshInterval/10))
	previous := login.list
	return func() {
		defer cancel()
		r.refresh(requestCtx, auth, login, previous, now)
	}
}

func (r *claudeModelRefresher) refresh(ctx context.Context, auth *coreauth.Auth, login *claudeLoginModels, previous *sdkAuth.ClaudeCodeModelList, startedAt time.Time) {
	list, errFetch := r.fetch(ctx, auth, previous)
	// A client error repeats until the account changes. Anything else may pass.
	var status sdkAuth.ClaudeCodeModelListStatusError
	rejected := errors.As(errFetch, &status) && status >= 400 && status < 500 && status != http.StatusTooManyRequests

	r.mu.Lock()
	if ctx.Err() != nil {
		// Aborted, so login may already have another request.
		r.mu.Unlock()
		return
	}
	login.cancel = nil
	if errFetch == nil {
		login.list, login.answered = list, true
	} else if !rejected {
		login.dueAt = startedAt.Add(claudeModelsRetryDelay)
	}
	r.mu.Unlock()

	entry := log.WithField("auth_id", auth.ID)
	if errFetch != nil {
		if previous == nil {
			entry.WithError(errFetch).Warn("failed to load the Claude Code model list, using the static catalog")
		} else {
			entry.WithError(errFetch).Debug("failed to refresh the Claude Code model list, keeping the previous one")
		}
		return
	}
	if previous == nil {
		entry.Infof("loaded the Claude Code model list: %d models", len(list.Models))
	}
	r.publish(ctx, auth.ID)
}

// publish registers a login again if the listed models it can use are not those of its
// latest registration: the list changed, the proxy advertises another Claude Code
// version, or the login moved to another organization.
func (r *claudeModelRefresher) publish(ctx context.Context, id string) {
	r.mu.Lock()
	login := r.logins[id]
	if login == nil {
		r.mu.Unlock()
		return
	}
	added := addedClaudeModels(r.service.currentConfig(), login.list)
	changed := !reflect.DeepEqual(login.registered, added)
	login.registered = added
	r.mu.Unlock()
	if !changed {
		return
	}
	ids := make([]string, 0, len(added))
	for _, model := range added {
		ids = append(ids, model.ID)
	}
	log.WithField("auth_id", id).Infof("models Claude Code lists beyond the catalog: %v", ids)
	r.register(ctx, id)
}

func (r *claudeModelRefresher) register(ctx context.Context, id string) {
	if auth, found := r.service.coreManager.GetByID(id); found {
		r.service.refreshModelRegistrationForAuthWithContext(ctx, auth, nil)
	}
}

// addedClaudeModels returns the rows that the static catalog lacks and that the Claude
// Code version advertised under cfg may use.
func addedClaudeModels(cfg *config.Config, list *sdkAuth.ClaudeCodeModelList) []sdkAuth.ClaudeCodeModel {
	if list == nil {
		return nil
	}
	known := make(map[string]bool)
	for _, model := range registry.GetClaudeModels() {
		known[model.ID] = true
	}
	var added []sdkAuth.ClaudeCodeModel
	for _, model := range list.Models {
		offered := len(model.OfferedOn) == 0 || slices.Contains(model.OfferedOn, "first_party")
		if offered && !model.Disabled && !known[model.ID] && helps.DefaultClaudeVersionAtLeast(cfg, model.MinClaudeCodeVersion) {
			added = append(added, model)
		}
	}
	return added
}

// claudeCodeModels returns the models Claude Code lists for auth in addition to the
// static catalog. The list is a picker rather than a list of entitlements, so a
// catalog model it does not mention stays available. The list is judged under cfg, so
// a reload that changes the advertised version applies to the models at once.
func (s *Service) claudeCodeModels(cfg *config.Config, auth *coreauth.Auth) []*ModelInfo {
	r := s.claudeModels.Load()
	if r == nil || !cfg.Claude.FetchModelListEnabled() || !sdkAuth.IsClaudeCodeLogin(auth) {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	login := r.logins[auth.ID]
	if login == nil {
		return nil
	}
	login.registered = nil
	if login.request.sameLogin(claudeModelsRequestFor(cfg, auth)) {
		login.registered = addedClaudeModels(cfg, login.list)
	}
	models := make([]*ModelInfo, 0, len(login.registered))
	for _, model := range login.registered {
		models = append(models, claudeCodeModelInfo(model))
	}
	return models
}

func claudeCodeModelInfo(model sdkAuth.ClaudeCodeModel) *ModelInfo {
	info := &ModelInfo{
		ID:                        model.ID,
		Object:                    "model",
		OwnedBy:                   "anthropic",
		Type:                      "claude",
		DisplayName:               model.Name,
		Description:               model.Description,
		ContextLength:             model.Runtime.MaxInputTokens,
		MaxCompletionTokens:       model.Runtime.MaxOutputTokens,
		SupportedInputModalities:  []string{"text"},
		SupportedOutputModalities: []string{"text"},
	}
	if model.Name != "" && !strings.HasPrefix(model.Name, "Claude") {
		info.DisplayName = "Claude " + model.Name
	}
	if slices.Contains(model.Runtime.Capabilities, "mm_images") {
		info.SupportedInputModalities = append(info.SupportedInputModalities, "image")
	}
	if len(model.Runtime.EffortLevels) > 0 {
		// The list leaves out rejects_disabled_thinking for some models that do
		// reject it, so do not claim that thinking can be turned off.
		info.Thinking = &registry.ThinkingSupport{DynamicAllowed: true, Levels: slices.Clone(model.Runtime.EffortLevels)}
	} else {
		// The model may still think, so pass the caller's settings on unchecked
		// instead of removing them.
		info.UserDefined = true
	}
	return info
}
