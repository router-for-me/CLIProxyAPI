package cliproxy

import (
	"context"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/copilot"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/googleultra"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/constant"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/modelconfig"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// registerModelsForAuth (re)binds provider models in the global registry using the core auth ID as client identifier.
func (s *Service) registerModelsForAuth(ctx context.Context, a *coreauth.Auth) bool {
	return s.registerModelsForAuthWithCache(ctx, a, nil)
}

// registerModelsForAuthWithCache reports only whether the publication
// fence rejected this computation: false means a newer auth state
// superseded it mid-computation and a completion pass must reconcile the
// latest auth. True also covers paths that attempt no publication
// (cancellation, plugin errors, invalid input), so it never by itself
// proves that models were published.
func (s *Service) registerModelsForAuthWithCache(ctx context.Context, a *coreauth.Auth, compatCache *openAICompatibilityRegistrationCache) bool {
	return s.registerModelsForAuthWithConfigAndCache(ctx, s.currentConfig(), a, compatCache)
}

func (s *Service) registerModelsForAuthWithConfigAndCache(ctx context.Context, cfg *config.Config, a *coreauth.Auth, compatCache *openAICompatibilityRegistrationCache) bool {
	if a == nil || a.ID == "" {
		return true
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return true
	}
	// Capture the publication fence before any runtime read or model
	// resolution: a registration superseded while it is being computed must
	// not overwrite or remove the newer registration when it finishes last.
	fence := newModelRegistrationFence(a, cfg)
	s.cancelStaleAntigravityProbes(a.ID)
	if a.Disabled {
		if s != nil && s.coreManager != nil {
			if current, ok := s.coreManager.GetByID(a.ID); ok && current != nil && !current.Disabled {
				return false
			}
		}
		return s.unregisterModelsForAuthFenced(a, fence)
	}
	if s != nil && s.coreManager != nil {
		if current, ok := s.coreManager.GetByID(a.ID); !ok || current == nil || current.Disabled {
			return true
		}
	}
	authKind := a.AuthKind()
	// Unregister legacy client ID (if present) to avoid double counting
	if a.Runtime != nil {
		if idGetter, ok := a.Runtime.(interface{ GetClientID() string }); ok {
			if rid := idGetter.GetClientID(); rid != "" && rid != a.ID {
				GlobalModelRegistry().UnregisterClient(rid)
				s.clearAntigravityPublishedSnapshotForAuth(rid, 0, true)
			}
		}
	}
	provider := strings.ToLower(strings.TrimSpace(a.Provider))
	compatProviderKey, compatDisplayName, compatDetected := openAICompatInfoFromAuth(a)
	if compatDetected {
		provider = "openai-compatibility"
	}
	excluded := oauthExcludedModelsForConfig(cfg, provider, authKind)
	// The "excluded_models" attribute holds only the credential's own exclusions.
	// When present it takes priority over the global oauth-excluded-models config;
	// otherwise the current global config applies, so global changes take effect without rewriting credentials.
	if a.Attributes != nil {
		if val, ok := a.Attributes["excluded_models"]; ok && strings.TrimSpace(val) != "" {
			excluded = strings.Split(val, ",")
		}
	}
	if provider == constant.GoogleUltra && !googleultra.IsConfigured(cfg) {
		return s.unregisterModelsForAuthFenced(a, fence)
	}
	if handled, published := s.tryRegisterPluginModelsForAuthWithConfigFenced(ctx, cfg, a, fence, provider, authKind, excluded); handled {
		return published
	}
	if ctx.Err() != nil {
		return true
	}
	published := true
	var models []*ModelInfo
	switch provider {
	case constant.Gemini:
		models = registry.GetGeminiModels()
		if entry := resolveConfigGeminiKeyForConfig(cfg, a); entry != nil {
			if len(entry.Models) > 0 {
				models = buildGeminiConfigModels(entry)
			}
			if authKind == "apikey" {
				excluded = entry.ExcludedModels
			}
		}
	case constant.GeminiInteractions:
		models = registry.GetGeminiModels()
		if entry := resolveConfigInteractionsKeyForConfig(cfg, a); entry != nil {
			if len(entry.Models) > 0 {
				models = buildGeminiConfigModels(entry)
			}
			if authKind == "apikey" {
				excluded = entry.ExcludedModels
			}
		}
	case "vertex":
		// Vertex AI Gemini supports the same model identifiers as Gemini.
		models = registry.GetGeminiVertexModels()
		if entry := resolveConfigVertexCompatKeyForConfig(cfg, a); entry != nil {
			if len(entry.Models) > 0 {
				models = buildVertexCompatConfigModels(entry)
			}
			if authKind == "apikey" {
				excluded = entry.ExcludedModels
			}
		} else {
			models = appendVertexServiceAccountModels(cfg, a, models)
		}
	case "aistudio":
		models = registry.GetAIStudioModels()
	case "antigravity":
		if !(cfg != nil && cfg.Home.Enabled) {
			expectedRegEpoch := GlobalModelRegistry().ClientRegistrationEpoch(a.ID)
			expectedKey := s.antigravityCapabilityKey(a)
			hints := s.cachedAntigravityHints(a)
			if hints.ModelIDs != nil {
				// Publish known catalogs through the same fenced, state-preserving
				// path as refreshes. An expired catalog remains usable while HTTP
				// is pending, including its quota and suspension projections.
				s.applyAntigravityModelHints(ctx, a, provider, hints, expectedKey, a.RegistrationEpoch, expectedRegEpoch)
				s.asyncProbeAntigravityCapabilities(ctx, a, provider)
				return true
			}
		} else {
			models = registry.GetAntigravityModels()
		}
	case "claude":
		models = registry.GetClaudeModels()
		if entry := resolveConfigClaudeKeyForConfig(cfg, a); entry != nil {
			if len(entry.Models) > 0 {
				models = buildClaudeConfigModels(entry)
			}
			if authKind == "apikey" {
				excluded = entry.ExcludedModels
			}
		}
	case "codex":
		if authKind == "apikey" {
			if entry := resolveConfigCodexKeyForConfig(cfg, a); entry != nil {
				models = buildCodexConfigModels(entry)
				excluded = entry.ExcludedModels
			}
			break
		}

		codexPlanType := ""
		if a.Attributes != nil {
			codexPlanType = strings.TrimSpace(a.Attributes["plan_type"])
		}
		switch strings.ToLower(codexPlanType) {
		case "pro":
			models = registry.GetCodexProModels()
		case "plus":
			models = registry.GetCodexPlusModels()
		case "team", "business", "go":
			models = registry.GetCodexTeamModels()
		case "free":
			models = registry.GetCodexFreeModels()
		default:
			models = registry.GetCodexProModels()
		}
		models = appendDistinctModels(models, s.codexLiveModelsForAuth(a))
	case "kimi", "kimi-ai", "kimi.ai", "kimi.com":
		models = registry.GetKimiModels()
	case "xai":
		models = registry.GetXAIModels()
		if entry := resolveConfigXAIKeyForConfig(cfg, a); entry != nil {
			if len(entry.Models) > 0 {
				models = buildXAIConfigModels(entry)
			}
			if authKind == "apikey" {
				excluded = entry.ExcludedModels
			}
		}
	case "copilot", "devin":
		if provider == "copilot" {
			catalog := a.ActiveCopilotCatalog(time.Now())
			for _, route := range catalog.Routes() {
				setCopilotModelDisplayName(route.Info, route.Info.ID)
				models = append(models, route.Info)
			}
			for _, tier := range copilot.FusionModels {
				if catalog.HasTier(tier.Tier) {
					models = append(models, &ModelInfo{ID: strings.TrimPrefix(tier.Model, copilot.ModelPrefix), Object: "model", Type: provider, OwnedBy: provider,
						DisplayName: tier.Name + " (Copilot)", SupportedInputModalities: []string{"TEXT", "IMAGE"}})
				}
			}
		} else {
			models = s.devinModelsForAuth(a)
		}
		for _, model := range models {
			if model != nil {
				applyModelNamespace(model, provider, model.ID, model.ID)
			}
		}
	case "kiro":
		models = kiroModelsForAuth(a)
	case constant.GoogleUltra:
		models = registry.GetGoogleUltraModels()
	case "meta":
		models = registry.GetMetaModels()
		if entry := resolveConfigMetaKeyForConfig(cfg, a); entry != nil {
			if len(entry.Models) > 0 {
				models = buildMetaConfigModels(entry)
			}
			if authKind == "apikey" {
				excluded = entry.ExcludedModels
			}
		}
	default:
		// Handle OpenAI-compatibility providers by name using config
		if cfg != nil {
			providerKey := provider
			compatName := strings.TrimSpace(a.Provider)
			isCompatAuth := false
			if compatDetected {
				if compatProviderKey != "" {
					providerKey = compatProviderKey
				}
				if compatDisplayName != "" {
					compatName = compatDisplayName
				}
				isCompatAuth = true
			}
			if strings.EqualFold(providerKey, "openai-compatibility") {
				isCompatAuth = true
				if a.Attributes != nil {
					if v := strings.TrimSpace(a.Attributes["compat_name"]); v != "" {
						compatName = v
					}
					if v := strings.TrimSpace(a.Attributes["provider_key"]); v != "" {
						providerKey = strings.ToLower(v)
						isCompatAuth = true
					}
				}
				if providerKey == "openai-compatibility" && compatName != "" {
					providerKey = strings.ToLower(compatName)
				}
			} else if a.Attributes != nil {
				if v := strings.TrimSpace(a.Attributes["compat_name"]); v != "" {
					compatName = v
					isCompatAuth = true
				}
				if v := strings.TrimSpace(a.Attributes["provider_key"]); v != "" {
					providerKey = strings.ToLower(v)
					isCompatAuth = true
				}
			}
			registerCompat := func(compat *config.OpenAICompatibility) bool {
				if compat == nil || compat.Disabled {
					return false
				}
				isCompatAuth = true
				ms := buildOpenAICompatibilityConfigModels(compat)
				if providerKey == "" {
					providerKey = "openai-compatibility"
				}
				if len(ms) > 0 {
					ms = s.appendPluginModels(providerKey, ms, nil)
					published = s.registerResolvedModelsForAuthFenced(a, fence, providerKey, applyModelPrefixes(ms, a.Prefix, cfg.ForceModelPrefix))
				} else {
					ms = s.appendPluginModels(providerKey, nil, nil)
					if len(ms) > 0 {
						published = s.registerResolvedModelsForAuthFenced(a, fence, providerKey, applyModelPrefixes(ms, a.Prefix, cfg.ForceModelPrefix))
					} else {
						published = s.unregisterModelsForAuthFenced(a, fence)
					}
				}
				return true
			}
			if compatCache != nil && compatCache.cfg == cfg {
				if cached, ok := compatCache.lookup(a, compatName); ok {
					isCompatAuth = true
					if providerKey == "" {
						providerKey = cached.providerKey
					}
					if providerKey == "" {
						providerKey = "openai-compatibility"
					}
					ms := cached.models
					if len(ms) > 0 {
						ms = s.appendPluginModels(providerKey, ms, nil)
						published = s.registerResolvedModelsForAuthFenced(a, fence, providerKey, applyModelPrefixes(ms, a.Prefix, cfg.ForceModelPrefix))
					} else {
						ms = s.appendPluginModels(providerKey, nil, nil)
						if len(ms) > 0 {
							published = s.registerResolvedModelsForAuthFenced(a, fence, providerKey, applyModelPrefixes(ms, a.Prefix, cfg.ForceModelPrefix))
						} else {
							published = s.unregisterModelsForAuthFenced(a, fence)
						}
					}
					return published
				}
			}
			if indexed := configEntryForAuthIndex(a, cfg.OpenAICompatibility); indexed != nil && openAICompatMatchesAuth(indexed.Name, indexed.BaseURL, compatName, a) && registerCompat(indexed) {
				return published
			}
			var attrBase string
			if a.Attributes != nil {
				attrBase = strings.TrimSpace(a.Attributes["base_url"])
			}
			if attrBase != "" {
				for i := range cfg.OpenAICompatibility {
					compat := &cfg.OpenAICompatibility[i]
					if openAICompatMatchesAuth(compat.Name, compat.BaseURL, compatName, a) && registerCompat(compat) {
						return published
					}
				}
			} else {
				for i := range cfg.OpenAICompatibility {
					compat := &cfg.OpenAICompatibility[i]
					if strings.EqualFold(strings.TrimSpace(compat.Name), strings.TrimSpace(compatName)) && registerCompat(compat) {
						return published
					}
				}
			}
			if isCompatAuth {
				models = s.appendPluginModels(providerKey, nil, nil)
				if len(models) > 0 {
					published = s.registerResolvedModelsForAuthFenced(a, fence, providerKey, applyModelPrefixes(models, a.Prefix, cfg.ForceModelPrefix))
				} else {
					// No matching provider found or models removed entirely; drop any prior registration.
					published = s.unregisterModelsForAuthFenced(a, fence)
				}
				return published
			}
		}
	}
	if ctx.Err() != nil {
		return true
	}
	key := provider
	if key == "" {
		key = strings.ToLower(strings.TrimSpace(a.Provider))
	}
	staticModels := s.pluginModelsForProvider(key)
	if provider == "copilot" {
		// Copilot plugin routes share the account catalog's namespace and OAuth aliases.
		models = appendDistinctModels(models, s.copilotPublicPluginModels(a, staticModels))
		staticModels = nil
	}
	models = applyExcludedModels(models, excluded)
	models = applyOAuthModelAliasForAuth(cfg, provider, authKind, a.Attributes, models)
	if provider == "devin" && cfg != nil && cfg.Devin.BareModelNames {
		models = appendDistinctModels(models, devinBareRoutes(models))
	}
	if ctx.Err() != nil {
		return true
	}
	models = appendDistinctModels(models, applyExcludedModels(staticModels, excluded))
	if len(models) > 0 {
		models = applyOAuthSettingsForAuth(cfg, provider, authKind, models)
		published = s.registerResolvedModelsForAuthFenced(a, fence, key, applyModelPrefixes(models, a.Prefix, cfg != nil && cfg.ForceModelPrefix))
		if strings.EqualFold(strings.TrimSpace(a.Provider), "antigravity") {
			s.asyncProbeAntigravityCapabilities(ctx, a, key)
		}
		return published
	}

	published = s.unregisterModelsForAuthFenced(a, fence)
	if provider == "antigravity" {
		s.asyncProbeAntigravityCapabilities(ctx, a, key)
	}
	return published
}

// refreshModelRegistrationForAuth re-applies the latest model registration for
// one auth and reconciles any concurrent auth changes that race with the
// refresh. Callers are expected to pre-filter provider membership.
//
// Re-registration is deliberate: most providers start a fresh registry snapshot.
// Native Antigravity catalogs instead use fenced replacement to preserve quota
// and suspension state while account entitlement refreshes are pending.
func (s *Service) refreshModelRegistrationForAuth(current *coreauth.Auth) bool {
	return s.refreshModelRegistrationForAuthWithContext(context.Background(), current, nil)
}

func (s *Service) refreshModelRegistrationForAuthWithCache(current *coreauth.Auth, compatCache *openAICompatibilityRegistrationCache) bool {
	return s.refreshModelRegistrationForAuthWithContext(context.Background(), current, compatCache)
}

func (s *Service) refreshModelRegistrationForAuthWithContext(ctx context.Context, current *coreauth.Auth, compatCache *openAICompatibilityRegistrationCache) bool {
	if s == nil || s.coreManager == nil || current == nil || current.ID == "" {
		return false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return false
	}
	if !current.Disabled {
		s.ensureExecutorsForAuthWithContext(ctx, current, false)
	}
	s.registerModelsForAuthWithCache(ctx, current, compatCache)
	s.reconcileRegisteredModelStates(ctx, current)
	if ctx.Err() != nil {
		return false
	}

	latest, ok := s.latestAuthForModelRegistration(current.ID)
	if !ok || latest.Disabled {
		if ok && latest != nil {
			// Conditional cleanup: only remove the registration that
			// still belongs to the disabled snapshot just observed. A
			// concurrent re-enable/re-register advances identity or
			// epoch and must not lose its newer publication.
			s.unregisterModelsForAuthFenced(latest, newModelRegistrationFence(latest, s.currentConfig()))
		}
		// If the auth is absent, applyCoreAuthRemoval owns unregistration;
		// a stale refresh must not delete a later re-registration.
		s.coreManager.RefreshSchedulerEntry(current.ID)
		return false
	}

	// Re-apply the latest auth snapshot so concurrent auth updates cannot leave
	// stale model registrations behind. This may duplicate registration work when
	// no auth fields changed, but keeps the refresh path simple and correct.
	s.ensureExecutorsForAuthWithContext(ctx, latest, false)
	s.registerModelsForAuthWithCache(ctx, latest, compatCache)
	if ctx.Err() != nil {
		return false
	}
	s.reconcileRegisteredModelStates(ctx, latest)
	s.coreManager.RefreshSchedulerEntry(current.ID)
	return true
}

// latestAuthForModelRegistration returns the latest auth snapshot regardless of
// provider membership. Callers use this after a registration attempt to restore
// whichever state currently owns the client ID in the global registry.
func (s *Service) latestAuthForModelRegistration(authID string) (*coreauth.Auth, bool) {
	if s == nil || s.coreManager == nil || authID == "" {
		return nil, false
	}
	auth, ok := s.coreManager.GetByID(authID)
	if !ok || auth == nil || auth.ID == "" {
		return nil, false
	}
	return auth, true
}

func configEntryForAuthIndex[T any](auth *coreauth.Auth, entries []T) *T {
	if auth == nil || auth.AuthSourceKind() != coreauth.AuthSourceConfig || auth.Attributes == nil {
		return nil
	}
	index, errIndex := strconv.Atoi(strings.TrimSpace(auth.Attributes[coreauth.AttributeConfigIndex]))
	if errIndex != nil || index < 0 || index >= len(entries) {
		return nil
	}
	return &entries[index]
}

func authHasConfigIndex(auth *coreauth.Auth) bool {
	if auth == nil || auth.AuthSourceKind() != coreauth.AuthSourceConfig || auth.Attributes == nil {
		return false
	}
	return strings.TrimSpace(auth.Attributes[coreauth.AttributeConfigIndex]) != ""
}

func authAPIKeyCredentials(auth *coreauth.Auth) (apiKey, baseURL string) {
	if auth == nil || auth.Attributes == nil {
		return "", ""
	}
	return strings.TrimSpace(auth.Attributes["api_key"]), strings.TrimSpace(auth.Attributes["base_url"])
}

func configBaseURLsEqual(a, b string) bool {
	a = strings.TrimSpace(a)
	b = strings.TrimSpace(b)
	if a == b {
		return true
	}
	if a == "" || b == "" {
		return false
	}
	parsedA, errA := url.Parse(a)
	parsedB, errB := url.Parse(b)
	if errA != nil || errB != nil || parsedA.Scheme == "" || parsedB.Scheme == "" || parsedA.Host == "" || parsedB.Host == "" {
		return false
	}
	return strings.EqualFold(parsedA.Scheme, parsedB.Scheme) &&
		strings.EqualFold(parsedA.Host, parsedB.Host) &&
		parsedA.User.String() == parsedB.User.String() &&
		parsedA.EscapedPath() == parsedB.EscapedPath() &&
		parsedA.ForceQuery == parsedB.ForceQuery &&
		parsedA.RawQuery == parsedB.RawQuery &&
		parsedA.Fragment == parsedB.Fragment
}

func configAPIKeyMatchesConfigAuth(cfgKey, cfgBase, attrKey, attrBase string) bool {
	cfgKey = strings.TrimSpace(cfgKey)
	cfgBase = strings.TrimSpace(cfgBase)
	if attrKey == "" && attrBase == "" {
		return false
	}
	return cfgKey == attrKey && configBaseURLsEqual(cfgBase, attrBase)
}

func configAPIKeyMatchesLegacyAuth(cfgKey, cfgBase, attrKey, attrBase string) bool {
	cfgKey = strings.TrimSpace(cfgKey)
	cfgBase = strings.TrimSpace(cfgBase)
	if attrKey != "" && attrBase != "" {
		return cfgKey == attrKey && configBaseURLsEqual(cfgBase, attrBase)
	}
	if attrKey != "" {
		return cfgKey == attrKey && cfgBase == ""
	}
	return attrBase != "" && configBaseURLsEqual(cfgBase, attrBase)
}

func openAICompatMatchesAuth(entryName, entryBaseURL, expectedName string, auth *coreauth.Auth) bool {
	entryName = strings.TrimSpace(entryName)
	expectedName = strings.TrimSpace(expectedName)
	var attrBase string
	if auth != nil && auth.Attributes != nil {
		attrBase = strings.TrimSpace(auth.Attributes["base_url"])
	}
	nameMatches := false
	if entryName != "" && expectedName != "" {
		nameMatches = strings.EqualFold(entryName, expectedName)
	} else if entryName == "" && (expectedName == "" || strings.EqualFold(expectedName, "openai-compatibility")) {
		nameMatches = attrBase != ""
	}
	if !nameMatches {
		return false
	}
	if attrBase != "" {
		return configBaseURLsEqual(entryBaseURL, attrBase)
	}
	return true
}

func (s *Service) resolveConfigClaudeKey(auth *coreauth.Auth) *config.ClaudeKey {
	return resolveConfigClaudeKeyForConfig(s.currentConfig(), auth)
}

func resolveConfigClaudeKeyForConfig(cfg *config.Config, auth *coreauth.Auth) *config.ClaudeKey {
	if auth == nil || cfg == nil {
		return nil
	}
	attrKey, attrBase := authAPIKeyCredentials(auth)
	if authHasConfigIndex(auth) {
		if entry := configEntryForAuthIndex(auth, cfg.ClaudeKey); entry != nil && configAPIKeyMatchesConfigAuth(entry.APIKey, entry.BaseURL, attrKey, attrBase) {
			return entry
		}
		for i := range cfg.ClaudeKey {
			entry := &cfg.ClaudeKey[i]
			if configAPIKeyMatchesConfigAuth(entry.APIKey, entry.BaseURL, attrKey, attrBase) {
				return entry
			}
		}
		return nil
	}
	for i := range cfg.ClaudeKey {
		entry := &cfg.ClaudeKey[i]
		if configAPIKeyMatchesLegacyAuth(entry.APIKey, entry.BaseURL, attrKey, attrBase) {
			return entry
		}
	}
	if attrKey != "" {
		for i := range cfg.ClaudeKey {
			entry := &cfg.ClaudeKey[i]
			if strings.TrimSpace(entry.APIKey) == attrKey {
				return entry
			}
		}
	}
	return nil
}

func (s *Service) resolveConfigGeminiKey(auth *coreauth.Auth) *config.GeminiKey {
	return resolveConfigGeminiKeyForConfig(s.currentConfig(), auth)
}

func resolveConfigGeminiKeyForConfig(cfg *config.Config, auth *coreauth.Auth) *config.GeminiKey {
	if cfg == nil {
		return nil
	}
	return resolveConfigGeminiKeyEntryForConfig(cfg, auth, cfg.GeminiKey)
}

func (s *Service) resolveConfigInteractionsKey(auth *coreauth.Auth) *config.GeminiKey {
	return resolveConfigInteractionsKeyForConfig(s.currentConfig(), auth)
}

func resolveConfigInteractionsKeyForConfig(cfg *config.Config, auth *coreauth.Auth) *config.GeminiKey {
	if cfg == nil {
		return nil
	}
	return resolveConfigGeminiKeyEntryForConfig(cfg, auth, cfg.InteractionsKey)
}

func (s *Service) resolveConfigGeminiKeyEntry(auth *coreauth.Auth, entries []config.GeminiKey) *config.GeminiKey {
	return resolveConfigGeminiKeyEntryForConfig(s.currentConfig(), auth, entries)
}

func resolveConfigGeminiKeyEntryForConfig(cfg *config.Config, auth *coreauth.Auth, entries []config.GeminiKey) *config.GeminiKey {
	if auth == nil || cfg == nil {
		return nil
	}
	attrKey, attrBase := authAPIKeyCredentials(auth)
	if authHasConfigIndex(auth) {
		if entry := configEntryForAuthIndex(auth, entries); entry != nil && configAPIKeyMatchesConfigAuth(entry.APIKey, entry.BaseURL, attrKey, attrBase) {
			return entry
		}
		for i := range entries {
			entry := &entries[i]
			if configAPIKeyMatchesConfigAuth(entry.APIKey, entry.BaseURL, attrKey, attrBase) {
				return entry
			}
		}
		return nil
	}
	for i := range entries {
		entry := &entries[i]
		if configAPIKeyMatchesLegacyAuth(entry.APIKey, entry.BaseURL, attrKey, attrBase) {
			return entry
		}
	}
	if attrKey != "" {
		for i := range entries {
			entry := &entries[i]
			if strings.TrimSpace(entry.APIKey) == attrKey && strings.TrimSpace(entry.BaseURL) == "" {
				return entry
			}
		}
	}
	return nil
}

func (s *Service) resolveConfigVertexCompatKey(auth *coreauth.Auth) *config.VertexCompatKey {
	return resolveConfigVertexCompatKeyForConfig(s.currentConfig(), auth)
}

func resolveConfigVertexCompatKeyForConfig(cfg *config.Config, auth *coreauth.Auth) *config.VertexCompatKey {
	if auth == nil || cfg == nil {
		return nil
	}
	attrKey, attrBase := authAPIKeyCredentials(auth)
	if authHasConfigIndex(auth) {
		if entry := configEntryForAuthIndex(auth, cfg.VertexCompatAPIKey); entry != nil && configAPIKeyMatchesConfigAuth(entry.APIKey, entry.BaseURL, attrKey, attrBase) {
			return entry
		}
		for i := range cfg.VertexCompatAPIKey {
			entry := &cfg.VertexCompatAPIKey[i]
			if configAPIKeyMatchesConfigAuth(entry.APIKey, entry.BaseURL, attrKey, attrBase) {
				return entry
			}
		}
		return nil
	}
	for i := range cfg.VertexCompatAPIKey {
		entry := &cfg.VertexCompatAPIKey[i]
		if configAPIKeyMatchesLegacyAuth(entry.APIKey, entry.BaseURL, attrKey, attrBase) {
			return entry
		}
	}
	if attrKey != "" {
		for i := range cfg.VertexCompatAPIKey {
			entry := &cfg.VertexCompatAPIKey[i]
			if strings.TrimSpace(entry.APIKey) == attrKey {
				return entry
			}
		}
	}
	return nil
}

func (s *Service) resolveConfigCodexKey(auth *coreauth.Auth) *config.CodexKey {
	return resolveConfigCodexKeyForConfig(s.currentConfig(), auth)
}

func resolveConfigCodexKeyForConfig(cfg *config.Config, auth *coreauth.Auth) *config.CodexKey {
	if cfg == nil {
		return nil
	}
	return resolveConfigCodexStyleKey(auth, cfg.CodexKey)
}

func (s *Service) resolveConfigXAIKey(auth *coreauth.Auth) *config.XAIKey {
	return resolveConfigXAIKeyForConfig(s.currentConfig(), auth)
}

func resolveConfigXAIKeyForConfig(cfg *config.Config, auth *coreauth.Auth) *config.XAIKey {
	if cfg == nil {
		return nil
	}
	return resolveConfigCodexStyleKey(auth, cfg.XAIKey)
}

func (s *Service) resolveConfigMetaKey(auth *coreauth.Auth) *config.MetaKey {
	return resolveConfigMetaKeyForConfig(s.currentConfig(), auth)
}

func resolveConfigMetaKeyForConfig(cfg *config.Config, auth *coreauth.Auth) *config.MetaKey {
	if cfg == nil {
		return nil
	}
	return resolveConfigCodexStyleKey(auth, cfg.MetaKey)
}

func resolveConfigCodexStyleKey(auth *coreauth.Auth, entries []config.CodexKey) *config.CodexKey {
	if auth == nil {
		return nil
	}
	attrKey, attrBase := authAPIKeyCredentials(auth)
	if authHasConfigIndex(auth) {
		if entry := configEntryForAuthIndex(auth, entries); entry != nil && configAPIKeyMatchesConfigAuth(entry.APIKey, entry.BaseURL, attrKey, attrBase) {
			return entry
		}
		for i := range entries {
			entry := &entries[i]
			if configAPIKeyMatchesConfigAuth(entry.APIKey, entry.BaseURL, attrKey, attrBase) {
				return entry
			}
		}
		return nil
	}
	for i := range entries {
		entry := &entries[i]
		if configAPIKeyMatchesLegacyAuth(entry.APIKey, entry.BaseURL, attrKey, attrBase) {
			return entry
		}
	}
	if attrKey != "" {
		for i := range entries {
			entry := &entries[i]
			if strings.TrimSpace(entry.APIKey) == attrKey && strings.TrimSpace(entry.BaseURL) == "" {
				return entry
			}
		}
	}
	return nil
}

func (s *Service) oauthExcludedModels(provider, authKind string) []string {
	return oauthExcludedModelsForConfig(s.currentConfig(), provider, authKind)
}

func oauthExcludedModelsForConfig(cfg *config.Config, provider, authKind string) []string {
	if cfg == nil {
		return nil
	}
	authKindKey := strings.ToLower(strings.TrimSpace(authKind))
	providerKey := strings.ToLower(strings.TrimSpace(provider))
	if authKindKey == "apikey" {
		return nil
	}
	return cfg.OAuthExcludedModels[providerKey]
}

func applyModelNamespace(model *ModelInfo, provider, nativeID, routeID string) {
	prefix := provider + "/"
	model.ID = prefix + routeID
	model.SourceModelID = prefix + nativeID
	model.MetadataModelID = nativeID
}

// devinBareRoutes returns a <model> route for each published devin/<model>
// route, executing the same Devin model. Excluded models and aliases are
// already applied, so only routes that survived them get a bare twin.
//
// It also returns <model>-<effort> routes ("gemini-4-neon-high") for each
// effort the model supports, because clients such as Antigravity's request
// those names and would otherwise never reach Devin. A variant is published
// only when Devin's own resolver maps <model>(<effort>) to that exact
// upstream UID, so the route runs the effort its name promises.
func devinBareRoutes(models []*ModelInfo) []*ModelInfo {
	var out []*ModelInfo
	for _, model := range models {
		if model == nil {
			continue
		}
		bare, ok := strings.CutPrefix(model.ID, "devin/")
		if !ok || bare == "" {
			continue
		}
		clone := *model
		clone.ID = bare
		out = append(out, &clone)
		if model.Thinking == nil {
			continue
		}
		for _, level := range model.Thinking.Levels {
			if !devinVariantEfforts[level] {
				continue
			}
			variantID := bare + "-" + level
			if helps.ResolveDevinChatModelUID(bare, level, 0) != variantID {
				continue
			}
			variant := *model
			variant.ID = variantID
			variant.SourceModelID = "devin/" + variantID
			variant.MetadataModelID = variantID
			// The name fixes the effort, so the variant takes no thinking config of its own.
			variant.Thinking = nil
			if variant.DisplayName != "" {
				variant.DisplayName += " (" + strings.ToUpper(level[:1]) + level[1:] + ")"
			}
			out = append(out, &variant)
		}
	}
	return out
}

// devinVariantEfforts are the efforts other providers put in model names.
var devinVariantEfforts = map[string]bool{"minimal": true, "low": true, "medium": true, "high": true, "xhigh": true}

func setCopilotModelDisplayName(model *ModelInfo, nativeID string) {
	displayName := strings.TrimSpace(model.DisplayName)
	if displayName == "" {
		displayName = nativeID
	}
	const suffix = " (Copilot)"
	model.DisplayName = strings.TrimSuffix(displayName, suffix) + suffix
}

func (s *Service) copilotPluginExecutes() bool {
	if s.pluginHost == nil || s.coreManager == nil {
		return false
	}
	exec, _ := s.coreManager.Executor("copilot")
	return s.pluginHost.OwnsExecutor(exec)
}

func (s *Service) copilotPublicPluginModels(auth *coreauth.Auth, models []*ModelInfo) []*ModelInfo {
	if len(models) == 0 {
		return nil
	}
	var out []*ModelInfo
	catalog := auth.ActiveCopilotCatalog(time.Now())
	pluginExecutes := s.copilotPluginExecutes()
	for _, model := range models {
		if model == nil {
			continue
		}
		// Plugins can declare either a native ID or an already qualified route.
		// Keep exact route suffixes public, but use the base as the native ID.
		routeID := strings.TrimPrefix(strings.TrimSpace(model.ID), "copilot/")
		nativeID := strings.TrimSpace(thinking.ParseSuffix(routeID).ModelName)
		if nativeID == "" || nativeID == "auto" || copilot.ModelTier(copilot.ModelPrefix+nativeID) != "" {
			continue
		}
		if route, available := catalog.Route(nativeID); pluginExecutes || available {
			clone := *model
			clone.SupportsDecisions = available && route.Info.SupportsDecisions
			setCopilotModelDisplayName(&clone, nativeID)
			applyModelNamespace(&clone, "copilot", nativeID, routeID)
			out = append(out, &clone)
		}
	}
	return out
}

func applyExcludedModels(models []*ModelInfo, excluded []string) []*ModelInfo {
	if len(models) == 0 || len(excluded) == 0 {
		return models
	}

	patterns := make([]string, 0, len(excluded))
	for _, item := range excluded {
		if trimmed := strings.TrimSpace(item); trimmed != "" {
			patterns = append(patterns, strings.ToLower(trimmed))
		}
	}
	if len(patterns) == 0 {
		return models
	}

	filtered := make([]*ModelInfo, 0, len(models))
	for _, model := range models {
		if model == nil {
			continue
		}
		modelID := strings.ToLower(strings.TrimSpace(model.ID))
		sourceID := strings.ToLower(strings.TrimSpace(model.SourceModelID))
		blocked := false
		for _, pattern := range patterns {
			if modelconfig.MatchExcludedModelPattern(pattern, modelID) || (sourceID != "" && sourceID != modelID && modelconfig.MatchExcludedModelPattern(pattern, sourceID)) {
				blocked = true
				break
			}
		}
		if !blocked {
			filtered = append(filtered, model)
		}
	}
	return filtered
}

func cloneModelInfoForCatalogRoute(model *ModelInfo) ModelInfo {
	clone := *model
	if model.NativeCapabilities != nil {
		capabilities := *model.NativeCapabilities
		if model.NativeCapabilities.WebSearch != nil {
			webSearch := *model.NativeCapabilities.WebSearch
			capabilities.WebSearch = &webSearch
		}
		clone.NativeCapabilities = &capabilities
	}
	return clone
}

func applyModelPrefixes(models []*ModelInfo, prefix string, forceModelPrefix bool) []*ModelInfo {
	trimmedPrefix := strings.TrimSpace(prefix)
	if trimmedPrefix == "" || len(models) == 0 {
		return models
	}

	// A published name can already contain the credential prefix. Preserve
	// that route when an optional prefixed copy would have the same name.
	explicitNames := make(map[string]struct{})
	if !forceModelPrefix {
		for _, model := range models {
			if model != nil && model.SourceModelID != "" {
				explicitNames[strings.TrimSpace(model.ID)] = struct{}{}
			}
		}
	}

	out := make([]*ModelInfo, 0, len(models)*2)
	seen := make(map[string]struct{}, len(models)*2)

	addModel := func(model *ModelInfo) {
		if model == nil {
			return
		}
		id := strings.TrimSpace(model.ID)
		if id == "" {
			return
		}
		if _, exists := seen[id]; exists {
			return
		}
		seen[id] = struct{}{}
		out = append(out, model)
	}

	for _, model := range models {
		if model == nil {
			continue
		}
		baseID := strings.TrimSpace(model.ID)
		if baseID == "" {
			continue
		}
		if !forceModelPrefix || trimmedPrefix == baseID {
			addModel(model)
		}
		prefixedID := trimmedPrefix + "/" + baseID
		if _, exists := explicitNames[prefixedID]; exists {
			continue
		}
		clone := cloneModelInfoForCatalogRoute(model)
		clone.ID = prefixedID
		if clone.MetadataModelID == "" {
			clone.MetadataModelID = baseID
		}
		if clone.Name != "" {
			clone.Name = rewriteModelInfoName(clone.Name, baseID, clone.ID)
		}
		addModel(&clone)
	}
	return out
}

type modelEntry interface {
	GetName() string
	GetAlias() string
	GetDisplayName() string
	GetThinking() *registry.ThinkingSupport
}

type modelMaxContextLengthEntry interface {
	GetMaxContextLength() int
}

type modelCompatEntry interface {
	GetIsCompat() bool
}

func buildConfiguredModelInfo(model modelEntry, ownedBy, modelType string, created int64, fallbackDisplayName string, userDefined bool) *ModelInfo {
	name := strings.TrimSpace(model.GetName())
	alias := strings.TrimSpace(model.GetAlias())
	if alias == "" {
		alias = name
	}
	if alias == "" {
		return nil
	}
	displayName := strings.TrimSpace(model.GetDisplayName())
	if displayName == "" {
		displayName = fallbackDisplayName
	}
	if displayName == "" {
		displayName = alias
	}
	metadataModelID := name
	if metadataModelID == "" {
		metadataModelID = alias
	}
	info := &ModelInfo{
		ID:              alias,
		MetadataModelID: metadataModelID,
		Object:          "model",
		Created:         created,
		OwnedBy:         ownedBy,
		Type:            modelType,
		DisplayName:     displayName,
		UserDefined:     userDefined,
	}
	if maxContextModel, okMaxContext := any(model).(modelMaxContextLengthEntry); okMaxContext {
		if maxContextLength := maxContextModel.GetMaxContextLength(); maxContextLength > 0 {
			info.ContextLength = maxContextLength
			info.MaxContextLength = maxContextLength
		}
	}
	if compatModel, okCompat := any(model).(modelCompatEntry); okCompat {
		info.IsCompat = compatModel.GetIsCompat()
	}
	return info
}

func buildOpenAICompatibilityConfigModels(compat *config.OpenAICompatibility) []*ModelInfo {
	if compat == nil || len(compat.Models) == 0 {
		return nil
	}
	now := time.Now().Unix()
	models := make([]*ModelInfo, 0, len(compat.Models))
	for i := range compat.Models {
		model := compat.Models[i]
		modelType := "openai-compatibility"
		if model.Image {
			modelType = registry.OpenAIImageModelType
		}
		info := buildConfiguredModelInfo(model, compat.Name, modelType, now, strings.TrimSpace(model.Alias), false)
		if info == nil {
			continue
		}
		thinkingSupport := model.Thinking
		if thinkingSupport == nil && !model.Image {
			thinkingSupport = &registry.ThinkingSupport{Levels: []string{"low", "medium", "high"}}
		}
		if model.Thinking != nil {
			info.ExplicitThinking = true
		}
		if len(model.InputModalities) > 0 {
			info.ExplicitInputModalities = true
		}
		info.Thinking = modelconfig.NormalizeThinkingSupport(thinkingSupport)
		info.SupportedInputModalities = normalizeCompatConfigModalities(model.InputModalities)
		info.SupportedOutputModalities = normalizeCompatConfigModalities(model.OutputModalities)
		models = append(models, info)
	}
	return models
}

func normalizeCompatConfigModalities(raw []string) []string {
	if len(raw) == 0 {
		return nil
	}
	out := make([]string, 0, len(raw))
	seen := make(map[string]struct{}, len(raw))
	for _, item := range raw {
		modality := strings.ToLower(strings.TrimSpace(item))
		if modality == "" {
			continue
		}
		if _, exists := seen[modality]; exists {
			continue
		}
		seen[modality] = struct{}{}
		out = append(out, modality)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func buildConfigModels[T modelEntry](models []T, ownedBy, modelType, metadataChannel string) []*ModelInfo {
	if len(models) == 0 {
		return nil
	}
	now := time.Now().Unix()
	out := make([]*ModelInfo, 0, len(models))
	seen := make(map[string]struct{}, len(models))
	for i := range models {
		model := models[i]
		name := strings.TrimSpace(model.GetName())
		info := buildConfiguredModelInfo(model, ownedBy, modelType, now, name, true)
		if info == nil {
			continue
		}
		alias := info.ID
		key := strings.ToLower(alias)
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		if model.GetThinking() != nil {
			info.ExplicitThinking = true
		}
		if resolved := modelconfig.ResolveModelInfo(name, modelType, model.GetThinking()); resolved.Thinking != nil {
			info.Thinking = resolved.Thinking
		}
		if staticInfo := registry.LookupStaticModelInfoByChannel(name, metadataChannel); staticInfo != nil {
			info.SupportsDecisions = staticInfo.SupportsDecisions
			info.NativeCapabilities = cloneModelInfoForCatalogRoute(staticInfo).NativeCapabilities
		}
		out = append(out, info)
	}
	return out
}

func buildVertexCompatConfigModels(entry *config.VertexCompatKey) []*ModelInfo {
	if entry == nil {
		return nil
	}
	models := buildConfigModels(entry.Models, "google", "vertex", "vertex")
	for _, info := range models {
		for _, configured := range entry.Models {
			name := strings.TrimSpace(configured.Name)
			id := strings.TrimSpace(configured.Alias)
			if id == "" {
				id = name
			}
			if !strings.EqualFold(info.ID, id) {
				continue
			}
			if publisher, model, ok := strings.Cut(helps.NormalizeVertexOpenAPIModel(name), "/"); ok && strings.TrimSpace(publisher) != "" && strings.TrimSpace(model) != "" && !strings.EqualFold(strings.TrimSpace(publisher), "google") {
				info.OwnedBy = strings.TrimSpace(publisher)
			}
			openAPI := helps.IsVertexOpenAPIModel(name)
			if configured.OpenAPI != nil {
				openAPI = *configured.OpenAPI
			} else if entry.OpenAPI != nil {
				openAPI = *entry.OpenAPI
			}
			if openAPI && info.Thinking == nil {
				info.Thinking = &registry.ThinkingSupport{Levels: []string{"low", "medium", "high"}}
			}
			break
		}
	}
	return models
}

func appendVertexServiceAccountModels(cfg *config.Config, a *coreauth.Auth, baseModels []*ModelInfo) []*ModelInfo {
	if a == nil {
		return baseModels
	}
	seen := make(map[string]struct{}, len(baseModels))
	for _, model := range baseModels {
		if model == nil {
			continue
		}
		if id := strings.ToLower(strings.TrimSpace(model.ID)); id != "" {
			seen[id] = struct{}{}
		}
	}

	var extraNames []string
	addName := func(raw string) {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			return
		}
		key := strings.ToLower(trimmed)
		if _, exists := seen[key]; exists {
			return
		}
		seen[key] = struct{}{}
		extraNames = append(extraNames, trimmed)
	}

	if a.Attributes != nil {
		if raw := strings.TrimSpace(a.Attributes["openapi_models"]); raw != "" {
			for _, part := range strings.Split(raw, ",") {
				addName(part)
			}
		}
	}
	if a.Metadata != nil {
		for _, key := range []string{"openapi_models", "openapi-models", "models"} {
			raw, ok := a.Metadata[key]
			if !ok || raw == nil {
				continue
			}
			switch v := raw.(type) {
			case string:
				for _, part := range strings.Split(v, ",") {
					addName(part)
				}
			case []string:
				for _, item := range v {
					addName(item)
				}
			case []any:
				for _, item := range v {
					switch elem := item.(type) {
					case string:
						addName(elem)
					case map[string]any:
						if name, okName := elem["name"].(string); okName {
							addName(name)
						}
					}
				}
			}
		}
	}

	for _, aliasEntry := range oauthModelAliasesForAuth(cfg, "vertex", a.Attributes) {
		addName(aliasEntry.Name)
	}

	if len(extraNames) == 0 {
		return baseModels
	}

	now := time.Now().Unix()
	out := make([]*ModelInfo, 0, len(baseModels)+len(extraNames))
	out = append(out, baseModels...)
	for _, name := range extraNames {
		ownedBy := "google"
		if publisher, _, ok := strings.Cut(helps.NormalizeVertexOpenAPIModel(name), "/"); ok && strings.TrimSpace(publisher) != "" {
			ownedBy = strings.TrimSpace(publisher)
		}
		info := &ModelInfo{
			ID:              name,
			MetadataModelID: name,
			Object:          "model",
			Created:         now,
			OwnedBy:         ownedBy,
			Type:            "vertex",
			DisplayName:     name,
			UserDefined:     true,
			Thinking:        &registry.ThinkingSupport{Levels: []string{"low", "medium", "high"}},
		}
		if resolved := modelconfig.ResolveModelInfo(name, "vertex", nil); resolved.Thinking != nil {
			info.Thinking = resolved.Thinking
		}
		out = append(out, info)
	}
	return out
}

func buildGeminiConfigModels(entry *config.GeminiKey) []*ModelInfo {
	if entry == nil {
		return nil
	}
	return buildConfigModels(entry.Models, "google", "gemini", "gemini")
}

func buildClaudeConfigModels(entry *config.ClaudeKey) []*ModelInfo {
	if entry == nil {
		return nil
	}
	return buildConfigModels(entry.Models, "anthropic", "claude", "claude")
}

func buildXAIConfigModels(entry *config.XAIKey) []*ModelInfo {
	if entry == nil {
		return nil
	}
	return buildConfigModels(entry.Models, "xai", "xai", "xai")
}

func buildMetaConfigModels(entry *config.MetaKey) []*ModelInfo {
	if entry == nil {
		return nil
	}
	return buildConfigModels(entry.Models, "meta", "meta", "meta")
}

func buildCodexConfigModels(entry *config.CodexKey) []*ModelInfo {
	if entry == nil {
		return nil
	}
	if len(entry.Models) == 0 {
		models := registry.GetCodexProModels()
		for _, model := range models {
			if model != nil {
				model.SupportConfigurationUpdate = false
			}
		}
		return models
	}

	models := buildConfigModels(entry.Models, "openai", "openai", "codex")
	configuredDisplayNames := make(map[string]string, len(entry.Models))
	configuredConfigurationUpdates := make(map[string]bool, len(entry.Models))
	seenConfiguredModels := make(map[string]struct{}, len(entry.Models))
	for i := range entry.Models {
		model := entry.Models[i]
		alias := strings.TrimSpace(model.Alias)
		if alias == "" {
			alias = strings.TrimSpace(model.Name)
		}
		if alias == "" {
			continue
		}
		key := strings.ToLower(alias)
		if _, exists := seenConfiguredModels[key]; exists {
			continue
		}
		seenConfiguredModels[key] = struct{}{}
		configuredConfigurationUpdates[key] = model.SupportConfigurationUpdate

		displayName := strings.TrimSpace(model.DisplayName)
		if displayName != "" {
			configuredDisplayNames[key] = displayName
		}
	}
	for _, model := range models {
		if model == nil {
			continue
		}
		key := strings.ToLower(model.ID)
		if displayName, ok := configuredDisplayNames[key]; ok {
			model.DisplayName = displayName
		}
		model.SupportConfigurationUpdate = configuredConfigurationUpdates[key]
	}
	return models
}

func rewriteModelInfoName(name, oldID, newID string) string {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return name
	}
	oldID = strings.TrimSpace(oldID)
	newID = strings.TrimSpace(newID)
	if oldID == "" || newID == "" {
		return name
	}
	if oldID == newID {
		return name
	}
	if strings.EqualFold(trimmed, oldID) {
		return newID
	}
	if strings.HasSuffix(trimmed, "/"+oldID) {
		prefix := strings.TrimSuffix(trimmed, oldID)
		return prefix + newID
	}
	if trimmed == "models/"+oldID {
		return "models/" + newID
	}
	return name
}

func applyOAuthModelAlias(cfg *config.Config, provider, authKind string, models []*ModelInfo) []*ModelInfo {
	return applyOAuthModelAliasForAuth(cfg, provider, authKind, nil, models)
}

func applyOAuthModelAliasForAuth(cfg *config.Config, provider, authKind string, attributes map[string]string, models []*ModelInfo) []*ModelInfo {
	if len(models) == 0 {
		return models
	}
	channel := coreauth.OAuthModelAliasChannel(provider, authKind)
	if channel == "" {
		return models
	}
	aliases := oauthModelAliasesForAuth(cfg, channel, attributes)
	if len(aliases) == 0 {
		return models
	}
	return applyOAuthModelAliasEntries(aliases, models)
}

func oauthModelAliasesForAuth(cfg *config.Config, channel string, attributes map[string]string) []config.OAuthModelAlias {
	perAuthAliases := coreauth.OAuthModelAliasesFromAttributes(attributes)
	if cfg == nil || len(cfg.OAuthModelAlias) == 0 {
		return perAuthAliases
	}
	globalAliases := cfg.OAuthModelAlias[channel]
	if len(perAuthAliases) == 0 {
		return globalAliases
	}
	if len(globalAliases) == 0 {
		return perAuthAliases
	}
	out := make([]config.OAuthModelAlias, 0, len(perAuthAliases)+len(globalAliases))
	seenAlias := make(map[string]struct{}, len(perAuthAliases)+len(globalAliases))
	add := func(aliases []config.OAuthModelAlias) {
		for _, entry := range aliases {
			alias := strings.TrimSpace(entry.Alias)
			if alias == "" {
				continue
			}
			key := strings.ToLower(alias)
			if _, exists := seenAlias[key]; exists {
				continue
			}
			seenAlias[key] = struct{}{}
			out = append(out, entry)
		}
	}
	add(perAuthAliases)
	add(globalAliases)
	return out
}

func applyOAuthModelAliasEntries(aliases []config.OAuthModelAlias, models []*ModelInfo) []*ModelInfo {
	type aliasEntry struct {
		alias       string
		displayName string
		fork        bool
	}

	forward := make(map[string][]aliasEntry, len(aliases))
	for i := range aliases {
		name := strings.TrimSpace(aliases[i].Name)
		alias := strings.TrimSpace(aliases[i].Alias)
		if name == "" || alias == "" {
			continue
		}
		if name == alias {
			continue
		}
		key := strings.ToLower(name)
		forward[key] = append(forward[key], aliasEntry{
			alias:       alias,
			displayName: strings.TrimSpace(aliases[i].DisplayName),
			fork:        aliases[i].Fork,
		})
	}
	if len(forward) == 0 {
		return models
	}

	out := make([]*ModelInfo, 0, len(models))
	seen := make(map[string]struct{}, len(models))
	for _, model := range models {
		if model == nil {
			continue
		}
		id := strings.TrimSpace(model.ID)
		if id == "" {
			continue
		}
		key := strings.ToLower(id)
		entries := forward[key]
		if len(entries) == 0 {
			if _, exists := seen[id]; exists {
				continue
			}
			seen[id] = struct{}{}
			out = append(out, model)
			continue
		}

		keepOriginal := false
		for _, entry := range entries {
			if entry.fork {
				keepOriginal = true
				break
			}
		}
		if keepOriginal {
			if _, exists := seen[id]; !exists {
				seen[id] = struct{}{}
				out = append(out, model)
			}
		}

		addedAlias := false
		for _, entry := range entries {
			mappedID := strings.TrimSpace(entry.alias)
			if mappedID == "" {
				continue
			}
			if mappedID == id {
				continue
			}
			if _, exists := seen[mappedID]; exists {
				continue
			}
			seen[mappedID] = struct{}{}
			clone := cloneModelInfoForCatalogRoute(model)
			clone.ID = mappedID
			clone.OAuthAlias = mappedID
			clone.OAuthAliasSource = id
			if clone.MetadataModelID == "" {
				clone.MetadataModelID = id
			}
			if entry.displayName != "" {
				clone.DisplayName = entry.displayName
			}
			if clone.Name != "" {
				clone.Name = rewriteModelInfoName(clone.Name, id, mappedID)
			}
			out = append(out, &clone)
			addedAlias = true
		}

		if !keepOriginal && !addedAlias {
			if _, exists := seen[id]; exists {
				continue
			}
			seen[id] = struct{}{}
			out = append(out, model)
		}
	}
	return out
}

func applyOAuthSettings(cfg *config.Config, provider, authKind string, models []*ModelInfo) []*ModelInfo {
	return applyOAuthSettingsForAuth(cfg, provider, authKind, models)
}

func applyOAuthSettingsForAuth(cfg *config.Config, provider, authKind string, models []*ModelInfo) []*ModelInfo {
	if len(models) == 0 {
		return models
	}
	channel := coreauth.OAuthModelAliasChannel(provider, authKind)
	if channel == "" {
		return models
	}
	settings := oauthSettingsForAuth(cfg, channel)
	if len(settings) == 0 {
		return models
	}
	return applyOAuthSettingEntries(settings, models)
}

func oauthSettingsForAuth(cfg *config.Config, channel string) []config.OAuthModelSetting {
	if cfg == nil || len(cfg.OAuthSettings) == 0 {
		return nil
	}
	return cfg.OAuthSettings[channel]
}

func applyOAuthSettingEntries(settings []config.OAuthModelSetting, models []*ModelInfo) []*ModelInfo {
	if len(settings) == 0 || len(models) == 0 {
		return models
	}
	out := make([]*ModelInfo, 0, len(models))
	for _, model := range models {
		if model == nil {
			continue
		}
		setting := config.ResolveOAuthModelSetting(settings, model.ID, model.MetadataModelID, model.Name, model.SourceModelID)
		if setting != nil && setting.MaxContextLength > 0 {
			clone := *model
			clone.ContextLength = setting.MaxContextLength
			clone.MaxContextLength = setting.MaxContextLength
			out = append(out, &clone)
		} else {
			out = append(out, model)
		}
	}
	return out
}

// kiroModelsForAuth prefers the ListAvailableModels snapshot saved at login
// and falls back to the built-in Kiro catalog.
func kiroModelsForAuth(a *coreauth.Auth) []*ModelInfo {
	if a != nil && a.Metadata != nil {
		if entries, ok := a.Metadata["models"].([]any); ok && len(entries) > 0 {
			ids := make([]string, 0, len(entries))
			names := make([]string, 0, len(entries))
			for _, entry := range entries {
				m, okEntry := entry.(map[string]any)
				if !okEntry {
					continue
				}
				id, _ := m["id"].(string)
				name, _ := m["name"].(string)
				ids = append(ids, id)
				names = append(names, name)
			}
			if models := registry.KiroModelsFromCatalog(ids, names); len(models) > 0 {
				return models
			}
		}
	}
	return registry.GetKiroModels()
}
