package cliproxy

import (
	"slices"
	"strings"

	management "github.com/router-for-me/CLIProxyAPI/v8/internal/api/handlers/management"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

// The catalog key covers the grant and discovery route, not local publishing
// options. Recheck the latter during the window before re-registration.
type familyListingSettings struct {
	prefix, kind string
	force        bool
	aliases      []config.OAuthModelAlias
	excluded     []string
}

func currentFamilyListingSettings(a *coreauth.Auth, cfg *config.Config) familyListingSettings {
	kind := a.AuthKind()
	channel := coreauth.OAuthModelAliasChannel(a.Provider, kind)
	return familyListingSettings{prefix: a.Prefix, kind: kind, force: cfg != nil && cfg.ForceModelPrefix, aliases: slices.Clone(oauthModelAliasesForAuth(cfg, channel, a.Attributes)), excluded: slices.Clone(coreauth.AntigravityExcludedModels(a, cfg))}
}
func (f familyListingSettings) matches(g familyListingSettings) bool {
	return f.prefix == g.prefix && f.kind == g.kind && f.force == g.force && slices.Equal(f.aliases, g.aliases) && slices.Equal(f.excluded, g.excluded)
}

// Read only the live probe result already published for these exact registry rows.
// In particular do not start lazy discovery, read Home/KV, or hydrate persisted hints.
func (s *Service) credentialModelMetadata(listed *coreauth.Auth, epoch uint64, models []*ModelInfo) (map[string]management.CredentialModelMetadata, bool) {
	if s == nil || s.coreManager == nil || listed == nil || epoch == 0 {
		return nil, false
	}
	a, ok := s.coreManager.GetByID(listed.ID)
	now := antigravityNowFunc()
	if !ok || !antigravityAuthModelSettingsEqual(a, listed) || !strings.EqualFold(a.Provider, "antigravity") || a.RequiresSignIn || shouldSkipAntigravityModelProbe(a, now) {
		return nil, false
	}
	s.cfgMu.RLock()
	defer s.cfgMu.RUnlock()
	cfg := s.cfg
	if cfg == nil || cfg.Home.Enabled || a.Attributes[coreauth.AntigravityModelEnumHomeScopeAttribute] != "" {
		return nil, false
	}
	mode := resolveAntigravityAICodeModeWithConfig(cfg)
	key := antigravityCapabilityKeyWithConfig(a, cfg)
	if key != antigravityCapabilityKeyWithConfig(listed, cfg) || antigravityCatalogScopeDenied(a, mode) {
		return nil, false
	}
	credKey := helps.AntigravityAICodeCacheKey(a, "")
	if helps.HasAntigravityAICodeBareDenial(credKey, now) || isAntigravityAICodeScopeCooldown(credKey, now) {
		return nil, false
	}
	fp := antigravitySnapshotRouteFingerprint(a, mode)
	antigravityCapabilityMu.RLock()
	defer antigravityCapabilityMu.RUnlock()
	entry := antigravityCapabilityCache[key]
	if s.antigravitySnapshotsClosed || (!entry.hints.familyCatalogObserved && entry.hints.pickerModelIDs == nil) || entry.hints.ModelIDs == nil || entry.hints.strictAICodeDenial || entry.hints.suppressAICodeMetadata {
		return nil, false
	}
	if entry.checkSeededEnums || !now.Before(entry.expiresAt) || entry.appliedEpoch != epoch || entry.hints.revision == 0 || entry.appliedRevision != entry.hints.revision {
		return nil, false
	}
	if !entry.familyListingSettings.matches(currentFamilyListingSettings(a, cfg)) || entry.snapshotEnums == nil || s.antigravitySnapshotNeedsPublishLocked(a, key, entry, fp) || registry.GetGlobalRegistry().ClientRegistrationEpoch(a.ID) != epoch {
		return nil, false
	}
	return projectGeminiCatalog(a, cfg, models, entry)
}

func projectGeminiCatalog(a *coreauth.Auth, cfg *config.Config, models []*ModelInfo, e antigravityCapabilityCacheEntry) (map[string]management.CredentialModelMetadata, bool) {
	h := e.hints
	familyComplete := h.familyCatalogObserved
	excluded := coreauth.AntigravityExcludedModels(a, cfg)
	aliases := buildAntigravityReverseAliasMapWithConfig(a, cfg)
	// A real row owns its name, including after the consumer removes the one local address.
	prefix := strings.TrimSpace(a.Prefix)
	if prefix != "" {
		prefix += "/"
	}
	taken := make(map[string]bool, len(models))
	ambiguous := make(map[string]bool)
	for _, m := range models {
		id := strings.TrimPrefix(m.ID, prefix)
		taken[strings.ToLower(id)] = true
		if m.OAuthAlias != "" || m.OAuthAliasSource != "" || (m.SourceModelID != "" && m.SourceModelID != id) || (m.MetadataModelID != "" && m.MetadataModelID != id) {
			ambiguous[strings.ToLower(id)] = true
		}
	}
	type member struct {
		group, level string
		limit        int
	}
	members := map[string]member{}
	for group, variants := range e.snapshotGroups {
		if !strings.HasPrefix(group, "gemini-") {
			continue
		}
		for level, limit := range variants {
			id := group + "-" + level
			if _, exists := members[id]; exists {
				familyComplete = false
			}
			members[id] = member{group, level, limit}
		}
	}
	roles := make(map[string][]string)
	if t := h.tieredModelIDs; t != nil {
		for _, tier := range []struct {
			role string
			ids  []string
		}{{"flash_lite", t.FlashLite}, {"flash", t.Flash}, {"pro", t.Pro}} {
			for _, id := range tier.ids {
				if !slices.Contains(roles[id], tier.role) {
					roles[id] = append(roles[id], tier.role)
				}
			}
		}
	}
	meta := make(map[string]management.CredentialModelMetadata)
	for _, m := range models {
		id := strings.TrimPrefix(m.ID, prefix)
		address := strings.TrimSuffix(m.ID, id)
		if ambiguous[id] || aliases[id] != "" || aliases[strings.ToLower(m.ID)] != "" || h.deprecatedModelReroutes[id] != "" {
			continue
		}
		if _, ok := h.ModelIDs[id]; !ok {
			continue
		}
		if _, denied := h.unavailableModelIDs[id]; denied || coreauth.AntigravityModelExcluded(id, excluded) {
			continue
		}
		var row management.CredentialModelMetadata
		if h.pickerModelIDs != nil {
			if _, selected := h.pickerModelIDs[id]; selected {
				row.Selectable = "yes"
			} else {
				row.Selectable = "no"
			}
			meta[m.ID] = row
		}
		if !familyComplete || !strings.HasPrefix(id, "gemini-") {
			continue
		}
		row.ThinkingLevel = h.modelThinkingLevels[id]
		row.TierRoles = roles[id]
		if declared, ok := members[id]; ok {
			if declared.limit <= 0 || strings.TrimSpace(e.snapshotEnums[id]) == "" || (row.ThinkingLevel != "" && row.ThinkingLevel != declared.level) {
				familyComplete = false
				continue
			}
			if !taken[declared.group] && aliases[declared.group] == "" && !coreauth.AntigravityModelExcluded(declared.group, excluded) {
				row.FamilyID = address + declared.group
				row.ThinkingLevel = declared.level
			}
		}
		if row.FamilyID != "" || row.ThinkingLevel != "" || len(row.TierRoles) > 0 {
			meta[m.ID] = row
		}
	}
	return meta, familyComplete
}
