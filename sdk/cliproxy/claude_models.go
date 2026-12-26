package cliproxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

const (
	claudeModelsDefaultBaseURL       = "https://api.anthropic.com"
	claudeModelsMaxResponseBytes     = 8 << 20
	claudeModelDiscoveryInterval     = registry.ModelsRefreshInterval
	claudeModelDiscoveryRetryDelay   = 10 * time.Minute
	claudeModelDiscoveryScanInterval = time.Minute
	// claudeModelOnDemandInterval is the least time between reads of one login
	// that requests for unknown models can cause.
	claudeModelOnDemandInterval = 5 * time.Minute
	// claudeModelOnDemandWait bounds how long such a request waits for its answer.
	// It never cancels the read itself.
	claudeModelOnDemandWait = 10 * time.Second
)

// errClaudeModelsDenied marks a credential that may not list models, such as a
// token without the required scope. Reading again soon would not help.
var errClaudeModelsDenied = errors.New("claude models: listing denied")

// claudeModelDiscovery holds the models Anthropic lists for each Claude OAuth
// login. The catalog stays authoritative: registration only adds listed models
// that the catalog does not define yet.
type claudeModelDiscovery struct {
	mu      sync.Mutex
	entries map[string]*claudeModelDiscoveryEntry
}

type claudeModelDiscoveryEntry struct {
	identity     claudeModelIdentity
	models       []*ModelInfo
	nextRead     time.Time
	nextOnDemand time.Time
	read         *claudeModelRead // Non-nil until a running read is registered.
}

type claudeModelRead struct {
	ctx     context.Context
	cancel  context.CancelFunc
	started time.Time
	done    chan struct{}
}

// claudeModelIdentity binds a model list to an account, not to an auth ID, because
// a credential file can be overwritten in place by another account's login.
type claudeModelIdentity struct {
	registration                     uint64
	email, account, org, base, token string
}

func claudeModelIdentityFor(auth *coreauth.Auth) claudeModelIdentity {
	read := func(key string) string {
		value, _ := auth.Metadata[key].(string)
		return strings.TrimSpace(value)
	}
	return claudeModelIdentity{
		registration: auth.RegistrationEpoch,
		email:        read("email"),
		account:      read("account_uuid"),
		org:          read("organization_uuid"),
		base:         claudeModelsBaseURL(auth),
		token:        read("access_token"),
	}
}

// sameAccount accepts a refreshed token of a known account, and account details
// that a first request adds to an unchanged token.
func (i claudeModelIdentity) sameAccount(next claudeModelIdentity) bool {
	if i.registration != next.registration || i.base != next.base {
		return false
	}
	if i.token == next.token {
		return true
	}
	return (i.email != "" || i.account != "") && i.email == next.email && i.account == next.account && i.org == next.org
}

func claudeModelsBaseURL(auth *coreauth.Auth) string {
	if base := strings.TrimRight(strings.TrimSpace(auth.Attributes["base_url"]), "/"); base != "" {
		return base
	}
	return claudeModelsDefaultBaseURL
}

// claudeModelDiscoveryEligible limits discovery to Claude OAuth logins that use
// Anthropic directly and the official catalog. Custom or embedded catalogs and
// configured model lists are deliberate choices that discovery must not extend.
func claudeModelDiscoveryEligible(cfg *config.Config, auth *coreauth.Auth) bool {
	if cfg == nil || auth == nil || auth.Disabled || auth.Status == coreauth.StatusDisabled ||
		!strings.EqualFold(strings.TrimSpace(auth.Provider), "claude") || auth.AuthKind() != coreauth.AuthKindOAuth {
		return false
	}
	if !registry.UsesOfficialModelCatalog(cfg.Models, cfg.Home.Enabled) || resolveConfigClaudeKeyForConfig(cfg, auth) != nil {
		return false
	}
	base, errParse := url.Parse(claudeModelsBaseURL(auth))
	return errParse == nil && helps.IsAnthropicUpstreamURL(base)
}

// discoveredClaudeModels returns the models listed for this login that the
// catalog does not define.
func (s *Service) discoveredClaudeModels(cfg *config.Config, auth *coreauth.Auth) []*ModelInfo {
	if s == nil || !claudeModelDiscoveryEligible(cfg, auth) {
		return nil
	}
	s.claudeModels.mu.Lock()
	defer s.claudeModels.mu.Unlock()
	entry := s.claudeModels.entries[auth.ID]
	identity := claudeModelIdentityFor(auth)
	if entry == nil || !entry.identity.sameAccount(identity) {
		return nil
	}
	entry.identity = identity
	return claudeModelsMissingFromCatalog(entry.models)
}

func claudeModelsMissingFromCatalog(models []*ModelInfo) []*ModelInfo {
	if len(models) == 0 {
		return nil
	}
	known := make(map[string]struct{})
	for _, model := range registry.GetClaudeModels() {
		known[model.ID] = struct{}{}
	}
	var missing []*ModelInfo
	for _, model := range models {
		if _, exists := known[model.ID]; exists {
			continue
		}
		clone := cloneModelInfoForCatalogRoute(model)
		missing = append(missing, &clone)
	}
	return missing
}

func (s *Service) runClaudeModelDiscovery(ctx context.Context) {
	ticker := time.NewTicker(claudeModelDiscoveryScanInterval)
	defer ticker.Stop()
	for {
		s.discoverClaudeModels(ctx, time.Now())
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// discoverClaudeModels keeps every login's list current, starting with the first
// scan after startup or login.
func (s *Service) discoverClaudeModels(ctx context.Context, now time.Time) []*claudeModelRead {
	if s == nil || s.coreManager == nil {
		return nil
	}
	reads, eligible := s.startClaudeModelReads(now, false)
	// A login can become ineligible without re-registering, for example when
	// models.catalog changes, so withdraw its discovered models here.
	for _, id := range s.claudeModels.retain(eligible) {
		if auth, found := s.coreManager.GetByID(id); found && !auth.Disabled {
			s.refreshModelRegistrationForAuthWithContext(ctx, auth, nil)
		}
	}
	return reads
}

// discoverUnknownClaudeModel runs before a request for an unknown model is refused.
// It reads the account lists again, so a model released since the last read becomes
// routable for the request that asks for it. The caller must resolve the model again.
func (s *Service) discoverUnknownClaudeModel(ctx context.Context, model string) {
	if s == nil || s.coreManager == nil || ctx == nil || !strings.Contains(strings.ToLower(model), "claude-") {
		return
	}
	reads, _ := s.startClaudeModelReads(time.Now(), true)
	waitCtx, cancel := context.WithTimeout(ctx, claudeModelOnDemandWait)
	defer cancel()
	awaitClaudeModel(waitCtx, model, reads)
}

// awaitClaudeModel returns once a read makes the model routable, all reads end, or
// ctx ends. One slow login therefore cannot delay a model that another login lists.
func awaitClaudeModel(ctx context.Context, model string, reads []*claudeModelRead) {
	finished := make(chan struct{}, len(reads))
	for _, read := range reads {
		go func() {
			select {
			case <-read.done:
				finished <- struct{}{}
			case <-ctx.Done():
			}
		}()
	}
	for range reads {
		if claudeModelRoutable(model) {
			return
		}
		select {
		case <-finished:
		case <-ctx.Done():
			return
		}
	}
}

func claudeModelRoutable(model string) bool {
	return len(util.GetProviderName(model)) > 0 || len(util.GetProviderName(strings.TrimSpace(thinking.ParseSuffix(model).ModelName))) > 0
}

// startClaudeModelReads starts a read for every login that is due and returns the
// running reads worth waiting for, plus the eligible logins. Reads have no deadline,
// so each runs on its own goroutine and belongs to the service, not to a request.
func (s *Service) startClaudeModelReads(now time.Time, onDemand bool) ([]*claudeModelRead, map[string]struct{}) {
	s.cfgMu.RLock()
	cfg, lifetime := s.cfg, s.antigravityContext
	s.cfgMu.RUnlock()
	if lifetime == nil {
		lifetime = context.Background()
	}
	var reads []*claudeModelRead
	eligible := make(map[string]struct{})
	for _, id := range s.coreManager.IDsByProvider("claude") {
		auth, found := s.coreManager.GetByID(id)
		if !found || !claudeModelDiscoveryEligible(cfg, auth) {
			continue
		}
		eligible[id] = struct{}{}
		if !auth.HasValidAccessToken(now) {
			continue
		}
		entry, read, started := s.claudeModels.begin(lifetime, auth, now, onDemand)
		if started {
			go s.refreshDiscoveredClaudeModels(auth, entry, read)
		}
		// A read that already outlasted the wait is stalled. Do not queue behind it.
		if read != nil && now.Sub(read.started) < claudeModelOnDemandWait {
			reads = append(reads, read)
		}
	}
	return reads, eligible
}

func (s *Service) refreshDiscoveredClaudeModels(auth *coreauth.Auth, entry *claudeModelDiscoveryEntry, read *claudeModelRead) {
	// Waiting requests resume only after the models below are registered.
	defer s.claudeModels.release(entry, read)
	models, errFetch := s.fetchClaudeModels(read.ctx, auth)
	added, changed := s.claudeModels.store(auth.ID, entry, models, errFetch, read.started)
	if errFetch != nil {
		if read.ctx.Err() == nil {
			log.WithField("auth_id", auth.ID).Debugf("Claude model discovery failed; keeping known models: %v", errFetch)
		}
		return
	}
	if !changed {
		return
	}
	if len(added) > 0 {
		log.Infof("discovered Claude models missing from the model catalog: %s", strings.Join(added, ", "))
	}
	if latest, found := s.latestAuthForModelRegistration(auth.ID); found && !latest.Disabled {
		s.refreshModelRegistrationForAuthWithContext(read.ctx, latest, nil)
	}
}

// begin returns the login's running read, starting one if it is due. Requests for
// unknown models may read earlier than the schedule, within their own limit.
func (d *claudeModelDiscovery) begin(lifetime context.Context, auth *coreauth.Auth, now time.Time, onDemand bool) (*claudeModelDiscoveryEntry, *claudeModelRead, bool) {
	identity := claudeModelIdentityFor(auth)
	d.mu.Lock()
	defer d.mu.Unlock()
	entry := d.entries[auth.ID]
	if entry == nil || !entry.identity.sameAccount(identity) {
		if entry != nil && entry.read != nil {
			entry.read.cancel()
		}
		entry = &claudeModelDiscoveryEntry{identity: identity}
		if d.entries == nil {
			d.entries = make(map[string]*claudeModelDiscoveryEntry)
		}
		d.entries[auth.ID] = entry
	}
	entry.identity = identity
	due := entry.nextRead
	if onDemand {
		due = entry.nextOnDemand
	}
	if entry.read != nil || now.Before(due) {
		return entry, entry.read, false
	}
	read := &claudeModelRead{started: now, done: make(chan struct{})}
	read.ctx, read.cancel = context.WithCancel(lifetime)
	entry.read = read
	return entry, read, true
}

func (d *claudeModelDiscovery) release(entry *claudeModelDiscoveryEntry, read *claudeModelRead) {
	d.mu.Lock()
	entry.read = nil
	d.mu.Unlock()
	read.cancel()
	close(read.done)
}

// store keeps a successful read and reports the IDs it adds to the catalog and
// whether they changed. Failures keep the last list; replaced entries are ignored.
func (d *claudeModelDiscovery) store(id string, entry *claudeModelDiscoveryEntry, models []*ModelInfo, errFetch error, started time.Time) ([]string, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.entries[id] != entry {
		return nil, false
	}
	entry.nextRead = started.Add(claudeModelDiscoveryInterval)
	entry.nextOnDemand = started.Add(claudeModelOnDemandInterval)
	if errors.Is(errFetch, errClaudeModelsDenied) {
		entry.nextOnDemand = entry.nextRead
		return nil, false
	}
	if errFetch != nil {
		entry.nextRead = started.Add(claudeModelDiscoveryRetryDelay)
		return nil, false
	}
	previous, current := claudeModelsMissingFromCatalog(entry.models), claudeModelsMissingFromCatalog(models)
	entry.models = models
	added := make([]string, 0, len(current))
	for _, model := range current {
		added = append(added, model.ID)
	}
	return added, !reflect.DeepEqual(previous, current)
}

// retain drops entries of logins that are no longer eligible and returns the IDs
// that had models.
func (d *claudeModelDiscovery) retain(eligible map[string]struct{}) []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	var dropped []string
	for id, entry := range d.entries {
		if _, keep := eligible[id]; keep {
			continue
		}
		if entry.read != nil {
			entry.read.cancel()
		}
		if len(entry.models) > 0 {
			dropped = append(dropped, id)
		}
		delete(d.entries, id)
	}
	return dropped
}

type claudeModelSupport struct {
	Supported bool `json:"supported"`
}

type claudeModelCapabilities struct {
	Effort struct {
		Low    claudeModelSupport `json:"low"`
		Medium claudeModelSupport `json:"medium"`
		High   claudeModelSupport `json:"high"`
		XHigh  claudeModelSupport `json:"xhigh"`
		Max    claudeModelSupport `json:"max"`
	} `json:"effort"`
	ImageInput  claudeModelSupport `json:"image_input"`
	ServerTools struct {
		WebSearch *claudeModelSupport `json:"web_search"`
	} `json:"server_tools"`
	Thinking struct {
		Supported bool `json:"supported"`
		Types     struct {
			Adaptive     claudeModelSupport `json:"adaptive"`
			BetweenTools claudeModelSupport `json:"between_tools"`
			Disabled     claudeModelSupport `json:"disabled"`
			Enabled      claudeModelSupport `json:"enabled"`
		} `json:"types"`
	} `json:"thinking"`
}

type claudeListedModel struct {
	ID             string                   `json:"id"`
	DisplayName    string                   `json:"display_name"`
	CreatedAt      string                   `json:"created_at"`
	Lifecycle      string                   `json:"lifecycle"`
	MaxInputTokens int                      `json:"max_input_tokens"`
	MaxTokens      int                      `json:"max_tokens"`
	Capabilities   *claudeModelCapabilities `json:"capabilities"`
}

type claudeModelsPage struct {
	Data    *[]claudeListedModel `json:"data"`
	HasMore bool                 `json:"has_more"`
	LastID  string               `json:"last_id"`
}

// fetchClaudeModels reads the complete model list for one login. A partial list
// is an error, so it can never withdraw models from later pages.
func (s *Service) fetchClaudeModels(ctx context.Context, auth *coreauth.Auth) ([]*ModelInfo, error) {
	exec, found := s.coreManager.Executor("claude")
	if !found || exec == nil {
		return nil, errors.New("claude models: executor is not registered")
	}
	ctx = s.coreManager.WithAuthTransport(ctx, auth)
	var models []*ModelInfo
	seen := make(map[string]struct{})
	for cursor := ""; ; {
		page, errPage := s.fetchClaudeModelsPage(ctx, exec, auth, cursor)
		if errPage != nil {
			return nil, errPage
		}
		for i := range *page.Data {
			model := (*page.Data)[i].modelInfo()
			if model == nil {
				continue
			}
			if _, duplicate := seen[model.ID]; !duplicate {
				seen[model.ID] = struct{}{}
				models = append(models, model)
			}
		}
		if !page.HasMore {
			return models, nil
		}
		if page.LastID == "" || page.LastID == cursor {
			return nil, errors.New("claude models: pagination did not advance")
		}
		cursor = page.LastID
	}
}

func (s *Service) fetchClaudeModelsPage(ctx context.Context, exec coreauth.ProviderExecutor, auth *coreauth.Auth, cursor string) (*claudeModelsPage, error) {
	query := url.Values{"limit": {"1000"}}
	if cursor != "" {
		query.Set("after_id", cursor)
	}
	req, errRequest := http.NewRequestWithContext(ctx, http.MethodGet, claudeModelsBaseURL(auth)+"/v1/models?"+query.Encode(), nil)
	if errRequest != nil {
		return nil, fmt.Errorf("claude models: create request: %w", errRequest)
	}
	helps.ApplyClaudeDefaultDeviceProfileHeaders(req, s.currentConfig())
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Accept-Encoding", "identity")
	req.Header.Set("Anthropic-Version", "2023-06-01")
	req.Header.Set("Anthropic-Beta", "oauth-2025-04-20")

	resp, errDo := exec.HttpRequest(ctx, auth, req)
	if errDo != nil {
		return nil, fmt.Errorf("claude models: request failed: %w", errDo)
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.Errorf("claude models: close response body: %v", errClose)
		}
	}()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusForbidden:
		return nil, fmt.Errorf("%w: status %d", errClaudeModelsDenied, resp.StatusCode)
	default:
		return nil, fmt.Errorf("claude models: unexpected status %d", resp.StatusCode)
	}
	body, errRead := io.ReadAll(io.LimitReader(resp.Body, claudeModelsMaxResponseBytes))
	if errRead != nil {
		return nil, fmt.Errorf("claude models: read response: %w", errRead)
	}
	var page claudeModelsPage
	if errUnmarshal := json.Unmarshal(body, &page); errUnmarshal != nil {
		return nil, fmt.Errorf("claude models: parse response: %w", errUnmarshal)
	}
	if page.Data == nil {
		return nil, errors.New("claude models: response has no model list")
	}
	return &page, nil
}

// modelInfo converts a listed model to a catalog definition. Deprecated models
// are skipped: their absence from the catalog is a removal, not a delay.
func (m *claudeListedModel) modelInfo() *ModelInfo {
	id := strings.TrimSpace(m.ID)
	if !strings.HasPrefix(id, "claude-") || (m.Lifecycle != "" && m.Lifecycle != "active") {
		return nil
	}
	info := &ModelInfo{
		ID:                        id,
		Object:                    "model",
		OwnedBy:                   "anthropic",
		Type:                      "claude",
		DisplayName:               strings.TrimSpace(m.DisplayName),
		ContextLength:             max(m.MaxInputTokens, 0),
		MaxCompletionTokens:       max(m.MaxTokens, 0),
		SupportedInputModalities:  []string{"text"},
		SupportedOutputModalities: []string{"text"},
	}
	if info.DisplayName == "" {
		info.DisplayName = id
	}
	if created, errParse := time.Parse(time.RFC3339, m.CreatedAt); errParse == nil {
		info.Created = created.Unix()
	}
	if m.Capabilities == nil {
		// Without capability data, pass thinking through and let Anthropic validate it.
		info.UserDefined = true
		return info
	}
	if m.Capabilities.ImageInput.Supported {
		info.SupportedInputModalities = append(info.SupportedInputModalities, "image")
	}
	if webSearch := m.Capabilities.ServerTools.WebSearch; webSearch != nil {
		supported := webSearch.Supported
		info.NativeCapabilities = &registry.NativeCapabilities{WebSearch: &supported}
	}
	info.Thinking = m.Capabilities.thinkingSupport(info.MaxCompletionTokens)
	return info
}

func (c *claudeModelCapabilities) thinkingSupport(maxTokens int) *registry.ThinkingSupport {
	if !c.Thinking.Supported {
		return nil
	}
	types := c.Thinking.Types
	support := &registry.ThinkingSupport{
		ZeroAllowed:    types.Disabled.Supported || types.BetweenTools.Supported,
		DynamicAllowed: types.Adaptive.Supported,
	}
	if types.BetweenTools.Supported && !types.Disabled.Supported {
		support.DisableType = "between_tools"
	}
	if types.Enabled.Supported {
		support.Min, support.Max = 1024, maxTokens
		if support.Max == 0 {
			support.Max = registry.DefaultClaudeMaxOutputTokens
		}
	}
	if !types.Adaptive.Supported {
		// Levels make translated requests use adaptive thinking, which this model rejects.
		return support
	}
	for _, level := range []struct {
		name      string
		supported bool
	}{
		{"low", c.Effort.Low.Supported},
		{"medium", c.Effort.Medium.Supported},
		{"high", c.Effort.High.Supported},
		{"xhigh", c.Effort.XHigh.Supported},
		{"max", c.Effort.Max.Supported},
	} {
		if level.supported {
			support.Levels = append(support.Levels, level.name)
		}
	}
	return support
}
