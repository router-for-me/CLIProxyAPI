package cliproxy

import (
	"context"
	"fmt"
	"net/url"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

const (
	// liveModelSyncInterval is how often a credential's model list is read again.
	liveModelSyncInterval = time.Hour
	// liveModelSyncRetryBackoff is the wait before a failed read is retried.
	liveModelSyncRetryBackoff = 10 * time.Minute
	// liveModelSyncTick is how often credentials are checked for a due read,
	// which is also the longest a newly added credential waits for its first.
	liveModelSyncTick = 5 * time.Minute
	// liveModelSyncStartDelay lets the first auth load and token refresh finish.
	liveModelSyncStartDelay = 15 * time.Second
	// claudeModelListPageSize is the largest page Anthropic's model list serves.
	claudeModelListPageSize = 1000
	// claudeModelListMaxPages bounds how many pages one read follows.
	claudeModelListMaxPages = 20
)

// Default provider addresses. A credential's base_url attribute takes their
// place, as it does for the executors, so its token goes only where its model
// requests go.
var (
	liveModelsClaudeBaseURL = "https://api.anthropic.com"
	liveModelsCodexBaseURL  = "https://chatgpt.com/backend-api/codex"
)

// liveModel is one model a provider reports for a credential.
type liveModel struct {
	id                  string
	displayName         string
	description         string
	created             int64
	contextLength       int
	maxCompletionTokens int
	thinkingLevels      []string
	inputModalities     []string
	plans               []string
}

// liveModelState holds, per live model key, the models the provider reported
// that the catalog does not list, when the key is next due to be read, and the
// reads still running. Its zero value is ready to use.
type liveModelState struct {
	mu        sync.Mutex
	additions map[string][]*ModelInfo
	next      map[string]time.Time
	// running maps the key of each read in progress to a channel that is
	// closed when the read ends.
	running map[string]chan struct{}
}

func (st *liveModelState) get(key string) []*ModelInfo {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.additions[key]
}

// set stores the additions for a key and reports whether they changed, in
// which models they are or in any model's definition.
func (st *liveModelState) set(key string, additions []*ModelInfo) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	previous := st.additions[key]
	if len(additions) == 0 {
		delete(st.additions, key)
		return len(previous) > 0
	}
	if st.additions == nil {
		st.additions = make(map[string][]*ModelInfo)
	}
	st.additions[key] = additions
	return !reflect.DeepEqual(previous, additions)
}

// begin reports whether the key is due and no earlier read of it is still
// running. When it is, the read is recorded as running.
func (st *liveModelState) begin(key string, now time.Time) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	if _, running := st.running[key]; running {
		return false
	}
	if next, scheduled := st.next[key]; scheduled && now.Before(next) {
		return false
	}
	if st.running == nil {
		st.running = make(map[string]chan struct{})
	}
	st.running[key] = make(chan struct{})
	return true
}

// finish records that the key's read ended and when the key is due again.
func (st *liveModelState) finish(key string, next time.Time) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if done, ok := st.running[key]; ok {
		close(done)
		delete(st.running, key)
	}
	if st.next == nil {
		st.next = make(map[string]time.Time)
	}
	st.next[key] = next
}

// readDone returns a channel that is closed when no read of the key is
// running.
func (st *liveModelState) readDone(key string) <-chan struct{} {
	st.mu.Lock()
	defer st.mu.Unlock()
	if done, ok := st.running[key]; ok {
		return done
	}
	done := make(chan struct{})
	close(done)
	return done
}

// forget drops the key's additions and schedule, and reports whether it had
// additions.
func (st *liveModelState) forget(key string) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	_, had := st.additions[key]
	delete(st.additions, key)
	delete(st.next, key)
	return had
}

// retain drops the additions and schedule of every key not in active.
func (st *liveModelState) retain(active map[string]struct{}) {
	st.mu.Lock()
	defer st.mu.Unlock()
	for key := range st.additions {
		if _, ok := active[key]; !ok {
			delete(st.additions, key)
		}
	}
	for key := range st.next {
		if _, ok := active[key]; !ok {
			delete(st.next, key)
		}
	}
}

// liveModelKey identifies what a credential's live models are read for: the
// credential, its provider, and the account, organization, and plan it signs in
// with. Codex logins name the account in account_id, and Claude logins in
// account_uuid and organization_uuid. A token refresh keeps the key. A credential replaced in place by another account's
// or another provider's login gets a new key, so nothing read for the previous
// one applies to it.
func liveModelKey(auth *coreauth.Auth) string {
	if auth == nil {
		return ""
	}
	parts := []string{auth.ID, strings.ToLower(strings.TrimSpace(auth.Provider))}
	for _, field := range []string{"email", "account_id", "account_uuid", "organization_uuid"} {
		value, _ := auth.Metadata[field].(string)
		parts = append(parts, strings.ToLower(strings.TrimSpace(value)))
	}
	return strings.Join(append(parts, liveModelPlan(auth)), "\x00")
}

func liveModelPlan(auth *coreauth.Auth) string {
	if auth == nil {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(auth.Attributes["plan_type"]))
}

func liveModelAccessToken(auth *coreauth.Auth) string {
	if auth == nil {
		return ""
	}
	token, _ := auth.Metadata["access_token"].(string)
	return strings.TrimSpace(token)
}

// liveModelProvider returns the provider whose model list can be read with the
// credential: an enabled Claude or Codex OAuth credential with an access token.
func liveModelProvider(auth *coreauth.Auth) (string, bool) {
	if auth == nil || auth.Disabled || strings.TrimSpace(auth.ID) == "" {
		return "", false
	}
	provider := strings.ToLower(strings.TrimSpace(auth.Provider))
	if provider != "claude" && provider != "codex" {
		return "", false
	}
	if auth.AuthKind() != coreauth.AuthKindOAuth || strings.TrimSpace(auth.Attributes["api_key"]) != "" {
		return "", false
	}
	if liveModelAccessToken(auth) == "" {
		return "", false
	}
	return provider, true
}

// liveModelsEnabled reports whether live model discovery is on for the provider.
// Home mode never reads them: its credentials are not held by this process.
func liveModelsEnabled(cfg *config.Config, provider string) bool {
	if cfg == nil || cfg.Home.Enabled {
		return false
	}
	switch provider {
	case "claude":
		return cfg.Claude.LiveModels
	case "codex":
		return cfg.Codex.LiveModels
	default:
		return false
	}
}

// withLiveModels appends the models the provider reported for the credential
// that the catalog list does not carry. A catalog entry always wins for a model
// both know, so curated metadata is never replaced. That includes a Codex model
// another plan's catalog has come to list, or has changed, since it was found:
// the definition stored with the read gives way to the catalog's current one.
func (s *Service) withLiveModels(cfg *config.Config, auth *coreauth.Auth, models []*ModelInfo) []*ModelInfo {
	if s == nil {
		return models
	}
	provider, ok := liveModelProvider(auth)
	if !ok || !liveModelsEnabled(cfg, provider) {
		return models
	}
	additions := s.liveModels.get(liveModelKey(auth))
	if len(additions) == 0 {
		return models
	}
	known := make(map[string]struct{}, len(models))
	for _, model := range models {
		if model != nil {
			known[model.ID] = struct{}{}
		}
	}
	curated := codexCatalogDefinitions(provider)
	for _, addition := range additions {
		if _, listed := known[addition.ID]; listed {
			continue
		}
		if definition := curated[addition.ID]; definition != nil {
			addition = definition
		}
		models = append(models, registry.CloneModelInfo(addition))
	}
	return models
}

// startLiveModelSync keeps the models of Claude and Codex OAuth credentials in
// step with what the provider reports for each account until ctx ends.
func (s *Service) startLiveModelSync(ctx context.Context) {
	if s == nil || s.coreManager == nil {
		return
	}
	go func() {
		timer := time.NewTimer(liveModelSyncStartDelay)
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
			}
			s.syncLiveModels(ctx, time.Now())
			timer.Reset(liveModelSyncTick)
		}
	}()
}

// syncLiveModels starts a read of the provider model list for every credential
// that is due. Each read runs on its own goroutine, and a credential whose last
// read is still running is skipped, so a provider that is slow to answer holds
// up only its own credential. The reads carry no deadline of their own; ctx
// ends them when the service stops.
func (s *Service) syncLiveModels(ctx context.Context, now time.Time) {
	if s == nil || s.coreManager == nil {
		return
	}
	cfg := s.currentConfig()
	active := make(map[string]struct{})
	type read struct {
		auth     *coreauth.Auth
		provider string
		key      string
	}
	var reads []read
	for _, auth := range s.coreManager.List() {
		provider, ok := liveModelProvider(auth)
		if !ok {
			continue
		}
		key := liveModelKey(auth)
		if !liveModelsEnabled(cfg, provider) {
			if s.liveModels.forget(key) {
				s.refreshModelRegistrationForAuth(auth)
			}
			continue
		}
		active[key] = struct{}{}
		if s.liveModels.begin(key, now) {
			reads = append(reads, read{auth: auth, provider: provider, key: key})
		}
	}
	// Credentials removed, disabled, or replaced by another login lose what
	// was read for them, and are read afresh if they come back.
	s.liveModels.retain(active)
	for _, r := range reads {
		go s.readLiveModels(ctx, r.provider, r.auth, r.key, now)
	}
}

// readLiveModels reads one credential's model list and re-registers the
// credential when the models the catalog does not list changed. key is the
// credential's live model key when the read started. The read counts as
// running until the registration is done.
func (s *Service) readLiveModels(ctx context.Context, provider string, auth *coreauth.Auth, key string, now time.Time) {
	next := now.Add(liveModelSyncInterval)
	defer func() { s.liveModels.finish(key, next) }()
	discovered, errFetch := s.fetchLiveModels(ctx, provider, auth)
	if errFetch != nil {
		next = now.Add(liveModelSyncRetryBackoff)
		log.WithFields(log.Fields{"provider": provider, "auth_id": auth.ID}).Debugf("live models: read failed, keeping the models found before: %v", errFetch)
		return
	}

	// Discovery may have been turned off while the read ran, or the credential
	// removed, disabled, or replaced; what was read then belongs to no one.
	current, ok := s.coreManager.GetByID(auth.ID)
	if !ok {
		return
	}
	if currentProvider, eligible := liveModelProvider(current); !eligible || currentProvider != provider || liveModelKey(current) != key {
		return
	}
	if !liveModelsEnabled(s.currentConfig(), provider) {
		return
	}
	additions := liveModelAdditionsFor(provider, current, discovered)
	if !s.liveModels.set(key, additions) {
		return
	}
	ids := make([]string, 0, len(additions))
	for _, addition := range additions {
		ids = append(ids, addition.ID)
	}
	log.WithFields(log.Fields{"provider": provider, "auth_id": auth.ID}).Infof("live models: credential adds %d model(s) the catalog does not list: %s", len(ids), strings.Join(ids, ", "))
	s.refreshModelRegistrationForAuth(current)
}

// fetchLiveModels reads the provider model list for one credential.
func (s *Service) fetchLiveModels(ctx context.Context, provider string, auth *coreauth.Auth) ([]liveModel, error) {
	cfg := s.currentConfig()
	token := liveModelAccessToken(auth)
	switch provider {
	case "claude":
		endpoint := liveModelsEndpoint(auth, liveModelsClaudeBaseURL) + "/v1/models"
		var models []liveModel
		afterID := ""
		for page := 0; page < claudeModelListMaxPages; page++ {
			query := url.Values{"limit": {fmt.Sprint(claudeModelListPageSize)}}
			if afterID != "" {
				query.Set("after_id", afterID)
			}
			req, errRequest := helps.NewClaudeModelListRequest(ctx, cfg, endpoint+"?"+query.Encode(), token)
			if errRequest != nil {
				return nil, errRequest
			}
			body, errFetch := helps.FetchModelList(ctx, cfg, auth, req)
			if errFetch != nil {
				return nil, errFetch
			}
			pageModels, nextID, errParse := parseClaudeLiveModels(body)
			if errParse != nil {
				return nil, errParse
			}
			models = append(models, pageModels...)
			if nextID == "" {
				return models, nil
			}
			if nextID == afterID {
				return nil, fmt.Errorf("model list page after %q did not advance", afterID)
			}
			afterID = nextID
		}
		return nil, fmt.Errorf("model list has more than %d pages", claudeModelListMaxPages)
	case "codex":
		endpoint := liveModelsEndpoint(auth, liveModelsCodexBaseURL) + "/models?" + url.Values{"client_version": {helps.CodexClientVersion}}.Encode()
		req, errRequest := helps.NewCodexModelListRequest(ctx, cfg, auth, endpoint, token)
		if errRequest != nil {
			return nil, errRequest
		}
		body, errFetch := helps.FetchModelList(ctx, cfg, auth, req)
		if errFetch != nil {
			return nil, errFetch
		}
		return parseCodexLiveModels(body)
	default:
		return nil, fmt.Errorf("provider %s has no model list", provider)
	}
}

func liveModelsEndpoint(auth *coreauth.Auth, defaultBaseURL string) string {
	base := defaultBaseURL
	if auth != nil {
		if configured := strings.TrimSpace(auth.Attributes["base_url"]); configured != "" {
			base = configured
		}
	}
	return strings.TrimRight(base, "/")
}

// liveModelList returns the model list at path in a provider answer. An answer
// without one is not an empty list: failing keeps the models found before and
// retries the read after the backoff.
func liveModelList(body []byte, path string) (ojson.Result, error) {
	list := ojson.GetBytes(body, path)
	if !list.IsArray() {
		return ojson.Result{}, fmt.Errorf("model list response has no %s list", path)
	}
	return list, nil
}

// parseClaudeLiveModels reads one page of Anthropic's model list. It returns
// the ID to read the next page after, which is empty on the last page.
func parseClaudeLiveModels(body []byte) ([]liveModel, string, error) {
	list, errList := liveModelList(body, "data")
	if errList != nil {
		return nil, "", errList
	}
	var models []liveModel
	list.ForEach(func(_, entry ojson.Result) bool {
		id := strings.TrimSpace(entry.Get("id").String())
		if !strings.HasPrefix(strings.ToLower(id), "claude") {
			return true
		}
		model := liveModel{
			id:                  id,
			displayName:         strings.TrimSpace(entry.Get("display_name").String()),
			contextLength:       int(entry.Get("max_input_tokens").Int()),
			maxCompletionTokens: int(entry.Get("max_tokens").Int()),
		}
		if createdAt, errTime := time.Parse(time.RFC3339Nano, strings.TrimSpace(entry.Get("created_at").String())); errTime == nil {
			model.created = createdAt.Unix()
		}
		models = append(models, model)
		return true
	})
	nextID := ""
	if ojson.GetBytes(body, "has_more").Bool() {
		nextID = strings.TrimSpace(ojson.GetBytes(body, "last_id").String())
		if nextID == "" {
			return nil, "", fmt.Errorf("model list reports more pages without a last_id")
		}
	}
	return models, nextID, nil
}

// parseCodexLiveModels reads the Codex model list.
func parseCodexLiveModels(body []byte) ([]liveModel, error) {
	list, errList := liveModelList(body, "models")
	if errList != nil {
		return nil, errList
	}
	var models []liveModel
	list.ForEach(func(_, entry ojson.Result) bool {
		slug := strings.TrimSpace(entry.Get("slug").String())
		if slug == "" {
			return true
		}
		model := liveModel{
			id:            slug,
			displayName:   strings.TrimSpace(entry.Get("display_name").String()),
			description:   strings.TrimSpace(entry.Get("description").String()),
			contextLength: int(entry.Get("context_window").Int()),
		}
		entry.Get("supported_reasoning_levels").ForEach(func(_, level ojson.Result) bool {
			if effort := strings.TrimSpace(level.Get("effort").String()); effort != "" {
				model.thinkingLevels = append(model.thinkingLevels, effort)
			}
			return true
		})
		entry.Get("input_modalities").ForEach(func(_, modality ojson.Result) bool {
			if value := strings.TrimSpace(modality.String()); value != "" {
				model.inputModalities = append(model.inputModalities, value)
			}
			return true
		})
		entry.Get("available_in_plans").ForEach(func(_, plan ojson.Result) bool {
			if value := strings.ToLower(strings.TrimSpace(plan.String())); value != "" {
				model.plans = append(model.plans, value)
			}
			return true
		})
		models = append(models, model)
		return true
	})
	return models, nil
}

// liveModelAdditionsFor builds definitions for the discovered models that the
// catalog list for this credential does not carry. Codex models not offered on
// the credential's plan are left out. A Codex model another plan's catalog
// lists is registered with that catalog definition unchanged, because the
// registry keeps one definition per model ID and provider for every login.
func liveModelAdditionsFor(provider string, auth *coreauth.Auth, discovered []liveModel) []*ModelInfo {
	if len(discovered) == 0 {
		return nil
	}
	plan := liveModelPlan(auth)
	var catalog []*ModelInfo
	switch provider {
	case "claude":
		catalog = registry.GetClaudeModels()
	case "codex":
		catalog = coreauth.CodexModelsForPlan(plan,
			registry.GetCodexProModels, registry.GetCodexPlusModels, registry.GetCodexTeamModels, registry.GetCodexFreeModels)
	}
	known := make(map[string]struct{}, len(catalog))
	for _, model := range catalog {
		if model != nil {
			known[model.ID] = struct{}{}
		}
	}
	curated := codexCatalogDefinitions(provider)
	var additions []*ModelInfo
	for _, model := range discovered {
		if _, listed := known[model.id]; listed {
			continue
		}
		if provider == "codex" && plan != "" && len(model.plans) > 0 && !slices.Contains(model.plans, plan) {
			continue
		}
		known[model.id] = struct{}{}
		if listed := curated[model.id]; listed != nil {
			additions = append(additions, registry.CloneModelInfo(listed))
			continue
		}
		additions = append(additions, liveModelInfo(provider, model, catalog))
	}
	sort.Slice(additions, func(i, j int) bool { return additions[i].ID < additions[j].ID })
	return additions
}

// codexCatalogDefinitions returns the definition of every model that any Codex
// plan's catalog lists, by model ID, or nil for another provider.
func codexCatalogDefinitions(provider string) map[string]*ModelInfo {
	if provider != "codex" {
		return nil
	}
	definitions := make(map[string]*ModelInfo)
	for _, section := range [][]*ModelInfo{registry.GetCodexProModels(), registry.GetCodexPlusModels(), registry.GetCodexTeamModels(), registry.GetCodexFreeModels()} {
		for _, model := range section {
			if model == nil {
				continue
			}
			if _, seen := definitions[model.ID]; !seen {
				definitions[model.ID] = model
			}
		}
	}
	return definitions
}

// liveModelInfo builds the definition of a model the catalog does not list. It
// starts from a copy of the catalog model with the closest name, which carries
// the capability metadata the provider list does not report, and takes what
// the provider does report.
func liveModelInfo(provider string, model liveModel, catalog []*ModelInfo) *ModelInfo {
	info := registry.CloneModelInfo(closestCatalogModel(model.id, catalog))
	if info == nil {
		info = &ModelInfo{Object: "model", OwnedBy: "openai", Type: "openai"}
		if provider == "claude" {
			info.OwnedBy, info.Type = "anthropic", "claude"
		}
	}
	info.ID = model.id
	info.SourceModelID = ""
	info.MetadataModelID = ""
	info.Name = ""
	info.Version = ""
	info.DisplayName = model.displayName
	if info.DisplayName == "" {
		info.DisplayName = model.id
	}
	info.Description = model.description
	if model.created > 0 {
		info.Created = model.created
	}
	if model.contextLength > 0 {
		info.ContextLength = model.contextLength
	}
	if model.maxCompletionTokens > 0 {
		info.MaxCompletionTokens = model.maxCompletionTokens
	}
	if len(model.thinkingLevels) > 0 {
		if info.Thinking == nil {
			info.Thinking = &registry.ThinkingSupport{}
		}
		info.Thinking.Levels = slices.Clone(model.thinkingLevels)
	}
	if len(model.inputModalities) > 0 {
		info.SupportedInputModalities = slices.Clone(model.inputModalities)
	}
	return info
}

// closestCatalogModel returns the catalog model sharing the longest name prefix
// with id, preferring the newest among equals, or nil when none shares any.
func closestCatalogModel(id string, catalog []*ModelInfo) *ModelInfo {
	var closest *ModelInfo
	longest := 0
	for _, candidate := range catalog {
		if candidate == nil {
			continue
		}
		shared := sharedPrefixLength(id, candidate.ID)
		if shared > longest || (shared == longest && closest != nil && candidate.Created > closest.Created) {
			closest, longest = candidate, shared
		}
	}
	return closest
}

func sharedPrefixLength(a, b string) int {
	limit := min(len(a), len(b))
	for i := 0; i < limit; i++ {
		if a[i] != b[i] {
			return i
		}
	}
	return limit
}
