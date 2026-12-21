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
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

const (
	claudeModelsDefaultBaseURL       = "https://api.anthropic.com"
	claudeModelsMaxResponseBytes     = 8 << 20
	claudeModelDiscoveryInterval     = time.Hour
	claudeModelDiscoveryRetryDelay   = 10 * time.Minute
	claudeModelDiscoveryScanInterval = time.Minute
)

// errClaudeModelsDenied marks a credential that may not list models, such as a
// token without the required scope. It is not worth the faster failure retry.
var errClaudeModelsDenied = errors.New("claude models: listing denied")

// claudeModelDiscovery holds the models Anthropic lists for each Claude OAuth
// login. The catalog stays authoritative: registration only adds listed models
// that the catalog does not define yet.
type claudeModelDiscovery struct {
	mu      sync.Mutex
	entries map[string]*claudeModelDiscoveryEntry
}

type claudeModelDiscoveryEntry struct {
	identity    claudeModelIdentity
	models      []*ModelInfo
	nextAttempt time.Time
	cancel      context.CancelFunc // Set before each read starts and never cleared.
	reading     bool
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
	identity := claudeModelIdentity{
		registration: auth.RegistrationEpoch,
		email:        read("email"),
		account:      read("account_uuid"),
		org:          read("organization_uuid"),
		base:         claudeModelsBaseURL(auth),
	}
	// Refreshed tokens rotate, so they only identify logins that have nothing better.
	if read("refresh_token") == "" || (identity.email == "" && identity.account == "") {
		identity.token = read("access_token")
	}
	return identity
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
	if entry == nil || entry.identity != claudeModelIdentityFor(auth) {
		return nil
	}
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

// discoverClaudeModels starts a read for every login that is due. Reads have no
// deadline, so each runs on its own goroutine and can only delay its own login.
func (s *Service) discoverClaudeModels(ctx context.Context, now time.Time) {
	if s == nil || s.coreManager == nil {
		return
	}
	cfg := s.currentConfig()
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
		if readCtx, entry := s.claudeModels.begin(ctx, auth, now); entry != nil {
			go s.refreshDiscoveredClaudeModels(readCtx, auth, entry, now)
		}
	}
	// A login can become ineligible without re-registering, for example when
	// models.catalog changes, so withdraw its discovered models here.
	for _, id := range s.claudeModels.retain(eligible) {
		if auth, found := s.coreManager.GetByID(id); found && !auth.Disabled {
			s.refreshModelRegistrationForAuthWithContext(ctx, auth, nil)
		}
	}
}

func (s *Service) refreshDiscoveredClaudeModels(ctx context.Context, auth *coreauth.Auth, entry *claudeModelDiscoveryEntry, now time.Time) {
	// Release this read's context. Replacing the entry can cancel it earlier.
	defer entry.cancel()
	models, errFetch := s.fetchClaudeModels(ctx, auth)
	added, changed := s.claudeModels.finish(auth.ID, entry, models, errFetch, now)
	if errFetch != nil {
		if ctx.Err() == nil {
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
		s.refreshModelRegistrationForAuthWithContext(ctx, latest, nil)
	}
}

// begin returns a nil entry when the login is not due or is already being read.
func (d *claudeModelDiscovery) begin(ctx context.Context, auth *coreauth.Auth, now time.Time) (context.Context, *claudeModelDiscoveryEntry) {
	identity := claudeModelIdentityFor(auth)
	d.mu.Lock()
	defer d.mu.Unlock()
	entry := d.entries[auth.ID]
	if entry == nil || entry.identity != identity {
		if entry != nil && entry.reading {
			entry.cancel()
		}
		entry = &claudeModelDiscoveryEntry{identity: identity}
		if d.entries == nil {
			d.entries = make(map[string]*claudeModelDiscoveryEntry)
		}
		d.entries[auth.ID] = entry
	}
	if entry.reading || now.Before(entry.nextAttempt) {
		return nil, nil
	}
	readCtx, cancel := context.WithCancel(ctx)
	entry.cancel, entry.reading = cancel, true
	return readCtx, entry
}

// finish stores a successful read and reports the IDs it adds to the catalog and
// whether they changed. Failures keep the last list; replaced entries are ignored.
func (d *claudeModelDiscovery) finish(id string, entry *claudeModelDiscoveryEntry, models []*ModelInfo, errFetch error, now time.Time) ([]string, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	entry.reading = false
	if d.entries[id] != entry {
		return nil, false
	}
	if errFetch != nil {
		entry.nextAttempt = now.Add(claudeModelDiscoveryRetryDelay)
		if errors.Is(errFetch, errClaudeModelsDenied) {
			entry.nextAttempt = now.Add(claudeModelDiscoveryInterval)
		}
		return nil, false
	}
	entry.nextAttempt = now.Add(claudeModelDiscoveryInterval)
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
		if entry.reading {
			entry.cancel()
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
