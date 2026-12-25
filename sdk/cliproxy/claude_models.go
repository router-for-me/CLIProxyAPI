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
	organization string
	// list outlives failed refreshes and is revalidated by the next one.
	list *sdkAuth.ClaudeCodeModelList
	// added holds the usable rows the static catalog lacks. It is replaced as a
	// whole, so a slice taken under the lock can be read without it.
	added []sdkAuth.ClaudeCodeModel
	dueAt time.Time
	// cancel ends the latest request.
	cancel context.CancelFunc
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

// nextRefresh returns the refresh of one login that is due, or nil if none is.
func (r *claudeModelRefresher) nextRefresh(ctx context.Context, now time.Time) func() {
	var ids []string
	if r.service.currentConfig().Claude.FetchModelListEnabled() {
		ids = r.service.coreManager.IDsByProvider("claude")
	}
	present := make(map[string]bool)
	for _, id := range ids {
		auth, found := r.service.coreManager.GetByID(id)
		if !found || !sdkAuth.IsClaudeCodeLogin(auth) {
			continue
		}
		present[id] = true
		if auth.Disabled || auth.Status == coreauth.StatusDisabled || !auth.HasValidAccessToken(now) {
			continue
		}
		if refresh := r.beginRefresh(ctx, auth, now); refresh != nil {
			return refresh
		}
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	for id, login := range r.logins {
		if !present[id] {
			login.cancel()
			delete(r.logins, id)
		}
	}
	return nil
}

// beginRefresh returns nil while the login's list is still fresh. A request that is
// still open when the login is due again is replaced, so a stalled connection cannot
// keep a list from refreshing and the request needs no timeout.
func (r *claudeModelRefresher) beginRefresh(ctx context.Context, auth *coreauth.Auth, now time.Time) func() {
	organization := sdkAuth.ClaudeOrganizationUUID(auth)
	r.mu.Lock()
	defer r.mu.Unlock()
	login := r.logins[auth.ID]
	if login != nil && login.organization == organization && now.Before(login.dueAt) {
		return nil
	}
	if login != nil {
		login.cancel()
	}
	if login == nil || login.organization != organization {
		next := &claudeLoginModels{organization: organization}
		if login != nil {
			// Still registered for this login, so still the baseline for changes.
			next.added = login.added
		}
		login = next
		r.logins[auth.ID] = login
	}
	requestCtx, cancel := context.WithCancel(ctx)
	login.cancel = cancel
	login.dueAt = now.Add(claudeModelsRefreshInterval + rand.N(claudeModelsRefreshInterval/10))
	previous := login.list
	return func() { r.refresh(requestCtx, auth, login, previous, now) }
}

func (r *claudeModelRefresher) refresh(ctx context.Context, auth *coreauth.Auth, login *claudeLoginModels, previous *sdkAuth.ClaudeCodeModelList, startedAt time.Time) {
	list, errFetch := r.fetch(ctx, auth, previous)
	if ctx.Err() != nil {
		return
	}
	entry := log.WithField("auth_id", auth.ID)
	if errFetch != nil {
		// A client error repeats until the account changes. Anything else may pass.
		var status sdkAuth.ClaudeCodeModelListStatusError
		rejected := errors.As(errFetch, &status) && status >= 400 && status < 500 && status != http.StatusTooManyRequests
		if !rejected {
			r.mu.Lock()
			login.dueAt = startedAt.Add(claudeModelsRetryDelay)
			r.mu.Unlock()
		}
		if previous == nil {
			entry.WithError(errFetch).Warn("failed to load the Claude Code model list, using the static catalog")
		} else {
			entry.WithError(errFetch).Debug("failed to refresh the Claude Code model list, keeping the previous one")
		}
		return
	}

	added := r.addedModels(list)
	r.mu.Lock()
	changed := !reflect.DeepEqual(login.added, added)
	login.list, login.added = list, added
	r.mu.Unlock()
	if changed {
		if current, found := r.service.coreManager.GetByID(auth.ID); found {
			r.service.refreshModelRegistrationForAuthWithContext(ctx, current, nil)
		}
	}
	if changed || previous == nil {
		ids := make([]string, 0, len(added))
		for _, model := range added {
			ids = append(ids, model.ID)
		}
		entry.Infof("loaded the Claude Code model list: %d models, added to the catalog: %v", len(list.Models), ids)
	}
}

// addedModels returns the rows this proxy can use that the static catalog lacks.
func (r *claudeModelRefresher) addedModels(list *sdkAuth.ClaudeCodeModelList) []sdkAuth.ClaudeCodeModel {
	cfg := r.service.currentConfig()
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
// catalog model it does not mention stays available.
func (s *Service) claudeCodeModels(cfg *config.Config, auth *coreauth.Auth) []*ModelInfo {
	r := s.claudeModels.Load()
	if r == nil || !cfg.Claude.FetchModelListEnabled() || !sdkAuth.IsClaudeCodeLogin(auth) {
		return nil
	}
	r.mu.Lock()
	var added []sdkAuth.ClaudeCodeModel
	if login := r.logins[auth.ID]; login != nil {
		added = login.added
	}
	r.mu.Unlock()
	models := make([]*ModelInfo, 0, len(added))
	for _, model := range added {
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
	}
	return info
}
