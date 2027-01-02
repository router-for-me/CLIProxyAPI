package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"fmt"
	"maps"
	"net/netip"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/antigravitycatalog"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/antigravity"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/cache"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/home"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/kvstore"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/misc"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/modelconfig"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	log "github.com/sirupsen/logrus"
	"golang.org/x/net/idna"
)

const (
	// AntigravityModelEnumHomeScopeAttribute identifies a credential registration across Home dispatches.
	AntigravityModelEnumHomeScopeAttribute = "antigravity_model_enum_scope"
	// AntigravityAICodeFlagUseJetskiEndpoint is the Mendel flag enabling the AICode Jetski endpoint.
	AntigravityAICodeFlagUseJetskiEndpoint = "use-aicode-jetski-endpoint"
	// AntigravityAICodeFlagUsePreprodEndpoint is the Mendel flag enabling the AICode preprod endpoint.
	AntigravityAICodeFlagUsePreprodEndpoint = "use-aicode-preprod-endpoint"
	// AntigravityAICodeFlagEnableInferenceTrafficMigration is the Mendel flag co-gating AICode inference traffic migration.
	AntigravityAICodeFlagEnableInferenceTrafficMigration = "enable-inference-traffic-migration"
	// AntigravityAICodeFlagSignOutMissingAICodeScope is the Mendel flag indicating legacy credentials missing auth/aicode scope require re-authentication.
	AntigravityAICodeFlagSignOutMissingAICodeScope = "sign-out-missing-aicode-scope"
	// AntigravityAICodeFlagUseAICodeMendel is the upstream experiment-source selector, retained as metadata.
	AntigravityAICodeFlagUseAICodeMendel = "use-aicode-mendel"
	// AntigravityAICodeFlagUseFetchLicenses is the Mendel flag switching tier discovery to GET /v1alpha:fetchLicenses.
	AntigravityAICodeFlagUseFetchLicenses = "use-aicode-fetch-licenses"
	// AntigravityAICodeFlagShadowCallAICodeModels is the Mendel flag enabling shadow-diffing of the AICode model catalog.
	AntigravityAICodeFlagShadowCallAICodeModels = "shadow-call-aicode-models"
	// AntigravityAICodeFlagShadowCallAICodeFetchLicenses is the Mendel flag enabling shadow-diffing of AICode license discovery.
	AntigravityAICodeFlagShadowCallAICodeFetchLicenses = "shadow-call-aicode-fetch-licenses"
	// AntigravityAICodeFlagDarkLaunchQuotaStatus is the Mendel flag enabling dark-launch GET /v1alpha:fetchQuotaStatus refreshes.
	AntigravityAICodeFlagDarkLaunchQuotaStatus = "dark-launch-aicode-quota-status"

	antigravityModelEnumHomeKey          = "antigravity:model-enums:v1:"
	antigravityModelEnumLocalKey         = "antigravity:model-enums:local:v1:"
	antigravityModelEnumTTL              = 7 * 24 * time.Hour
	antigravityModelEnumMaxBytes         = 256
	antigravityModelEnumMaxURLBytes      = 2048
	antigravityModelEnumMaxSnapshotBytes = 2 << 20
	antigravityEndpointFingerprintPrefix = "sha256:"
	antigravityModelEnumKeyLockStripes   = 64
)

// AntigravityAICodeExperienceGroup holds available experience names and the default experience
// for a surface category in FetchConfigResponse.SurfaceConfig.
type AntigravityAICodeExperienceGroup struct {
	ExperienceNames   []string `json:"experienceNames,omitempty"`
	DefaultExperience string   `json:"defaultExperience,omitempty"`
}

// IsEmpty reports whether the experience group carries no experience names or default experience.
func (g *AntigravityAICodeExperienceGroup) IsEmpty() bool {
	if g == nil {
		return true
	}
	if strings.TrimSpace(g.DefaultExperience) != "" {
		return false
	}
	for _, name := range g.ExperienceNames {
		if strings.TrimSpace(name) != "" {
			return false
		}
	}
	return true
}

// Clone returns a deep copy of the experience group.
func (g *AntigravityAICodeExperienceGroup) Clone() *AntigravityAICodeExperienceGroup {
	if g == nil {
		return nil
	}
	var names []string
	if len(g.ExperienceNames) > 0 {
		names = make([]string, len(g.ExperienceNames))
		for i, name := range g.ExperienceNames {
			names[i] = strings.Clone(name)
		}
	}
	return &AntigravityAICodeExperienceGroup{
		ExperienceNames:   names,
		DefaultExperience: strings.Clone(g.DefaultExperience),
	}
}

// Normalize returns a deep copy of the experience group with trimmed values
// and empty experience names removed, or nil if the resulting group is empty.
func (g *AntigravityAICodeExperienceGroup) Normalize() *AntigravityAICodeExperienceGroup {
	if g == nil {
		return nil
	}
	var names []string
	for _, name := range g.ExperienceNames {
		if trimmed := strings.TrimSpace(name); trimmed != "" {
			names = append(names, strings.Clone(trimmed))
		}
	}
	def := strings.Clone(strings.TrimSpace(g.DefaultExperience))
	if len(names) == 0 && def == "" {
		return nil
	}
	return &AntigravityAICodeExperienceGroup{
		ExperienceNames:   names,
		DefaultExperience: def,
	}
}

// AntigravityAICodeSurfaceConfig mirrors FetchConfigResponse.SurfaceConfig (agySurfaceConfig)
// using the exact camelCase proto field names shared with CLIProxyAPIHome.
type AntigravityAICodeSurfaceConfig struct {
	ImageGenerationExperiences    *AntigravityAICodeExperienceGroup `json:"imageGenerationExperiences,omitempty"`
	CommitMessageExperiences      *AntigravityAICodeExperienceGroup `json:"commitMessageExperiences,omitempty"`
	WebSearchExperiences          *AntigravityAICodeExperienceGroup `json:"webSearchExperiences,omitempty"`
	AgentExperiences              *AntigravityAICodeExperienceGroup `json:"agentExperiences,omitempty"`
	TieredFlashLiteExperiences    *AntigravityAICodeExperienceGroup `json:"tieredFlashLiteExperiences,omitempty"`
	TieredFlashExperiences        *AntigravityAICodeExperienceGroup `json:"tieredFlashExperiences,omitempty"`
	TieredProExperiences          *AntigravityAICodeExperienceGroup `json:"tieredProExperiences,omitempty"`
	AudioTranscriptionExperiences *AntigravityAICodeExperienceGroup `json:"audioTranscriptionExperiences,omitempty"`
}

// IsEmpty reports whether all experience groups in the surface config are empty.
func (c *AntigravityAICodeSurfaceConfig) IsEmpty() bool {
	if c == nil {
		return true
	}
	return c.ImageGenerationExperiences.IsEmpty() &&
		c.CommitMessageExperiences.IsEmpty() &&
		c.WebSearchExperiences.IsEmpty() &&
		c.AgentExperiences.IsEmpty() &&
		c.TieredFlashLiteExperiences.IsEmpty() &&
		c.TieredFlashExperiences.IsEmpty() &&
		c.TieredProExperiences.IsEmpty() &&
		c.AudioTranscriptionExperiences.IsEmpty()
}

// Clone returns a deep copy of the surface config.
func (c *AntigravityAICodeSurfaceConfig) Clone() *AntigravityAICodeSurfaceConfig {
	if c == nil {
		return nil
	}
	return &AntigravityAICodeSurfaceConfig{
		ImageGenerationExperiences:    c.ImageGenerationExperiences.Clone(),
		CommitMessageExperiences:      c.CommitMessageExperiences.Clone(),
		WebSearchExperiences:          c.WebSearchExperiences.Clone(),
		AgentExperiences:              c.AgentExperiences.Clone(),
		TieredFlashLiteExperiences:    c.TieredFlashLiteExperiences.Clone(),
		TieredFlashExperiences:        c.TieredFlashExperiences.Clone(),
		TieredProExperiences:          c.TieredProExperiences.Clone(),
		AudioTranscriptionExperiences: c.AudioTranscriptionExperiences.Clone(),
	}
}

// Normalize returns a deep copy of the surface config with every experience group
// normalized (trimmed and empty entries dropped), or nil if all groups are empty.
func (c *AntigravityAICodeSurfaceConfig) Normalize() *AntigravityAICodeSurfaceConfig {
	if c == nil {
		return nil
	}
	out := &AntigravityAICodeSurfaceConfig{
		ImageGenerationExperiences:    c.ImageGenerationExperiences.Normalize(),
		CommitMessageExperiences:      c.CommitMessageExperiences.Normalize(),
		WebSearchExperiences:          c.WebSearchExperiences.Normalize(),
		AgentExperiences:              c.AgentExperiences.Normalize(),
		TieredFlashLiteExperiences:    c.TieredFlashLiteExperiences.Normalize(),
		TieredFlashExperiences:        c.TieredFlashExperiences.Normalize(),
		TieredProExperiences:          c.TieredProExperiences.Normalize(),
		AudioTranscriptionExperiences: c.AudioTranscriptionExperiences.Normalize(),
	}
	if out.IsEmpty() {
		return nil
	}
	return out
}

// DefaultExperienceForRequestType resolves the default experience for a request type,
// falling back to AgentExperiences and then remaining groups in proto field order.
func (c *AntigravityAICodeSurfaceConfig) DefaultExperienceForRequestType(reqType string) string {
	if c == nil {
		return ""
	}
	var target *AntigravityAICodeExperienceGroup
	switch strings.ToLower(strings.TrimSpace(reqType)) {
	case "audio_transcription":
		target = c.AudioTranscriptionExperiences
	case "image_gen":
		target = c.ImageGenerationExperiences
	case "generate_commit_message":
		target = c.CommitMessageExperiences
	case "web_search":
		target = c.WebSearchExperiences
	default:
		target = c.AgentExperiences
	}
	if target != nil {
		if def := strings.TrimSpace(target.DefaultExperience); def != "" {
			return def
		}
	}
	fallbacks := []*AntigravityAICodeExperienceGroup{
		c.AgentExperiences,
		c.ImageGenerationExperiences,
		c.CommitMessageExperiences,
		c.WebSearchExperiences,
		c.TieredFlashLiteExperiences,
		c.TieredFlashExperiences,
		c.TieredProExperiences,
		c.AudioTranscriptionExperiences,
	}
	for _, group := range fallbacks {
		if group == nil {
			continue
		}
		if def := strings.TrimSpace(group.DefaultExperience); def != "" {
			return def
		}
	}
	return ""
}

// AntigravityAICodeCatalogMetadata holds v1alpha AICode control-plane metadata
// persisted alongside credential-scoped model enums.
type AntigravityAICodeCatalogMetadata struct {
	Experiences      map[string]string
	SurfaceConfig    *AntigravityAICodeSurfaceConfig
	UserTier         string
	UserTierEndpoint string
	ExperimentFlags  map[string]bool
	FlagsLoaded      bool
	RouteFingerprint string
}

// IsEmpty reports whether the metadata carries no AICode fields.
func (m AntigravityAICodeCatalogMetadata) IsEmpty() bool {
	return len(m.Experiences) == 0 &&
		m.SurfaceConfig.IsEmpty() &&
		strings.TrimSpace(m.UserTier) == "" &&
		len(m.ExperimentFlags) == 0 &&
		!m.FlagsLoaded
}

// Clone returns a deep copy of the AICode catalog metadata.
func (m AntigravityAICodeCatalogMetadata) Clone() AntigravityAICodeCatalogMetadata {
	return AntigravityAICodeCatalogMetadata{
		Experiences:      maps.Clone(m.Experiences),
		SurfaceConfig:    m.SurfaceConfig.Clone(),
		UserTier:         strings.Clone(m.UserTier),
		UserTierEndpoint: strings.Clone(m.UserTierEndpoint),
		ExperimentFlags:  maps.Clone(m.ExperimentFlags),
		FlagsLoaded:      m.FlagsLoaded,
		RouteFingerprint: strings.Clone(m.RouteFingerprint),
	}
}

func normalizeAntigravityAICodeCatalogMetadata(meta *AntigravityAICodeCatalogMetadata) AntigravityAICodeCatalogMetadata {
	if meta == nil {
		return AntigravityAICodeCatalogMetadata{}
	}
	var experiences map[string]string
	if len(meta.Experiences) > 0 {
		for k, v := range meta.Experiences {
			normKey := strings.ToLower(strings.TrimSpace(k))
			trimmedVal := strings.TrimSpace(v)
			if normKey == "" || len(normKey) > antigravityModelEnumMaxBytes || trimmedVal == "" || len(trimmedVal) > antigravityModelEnumMaxBytes {
				continue
			}
			if experiences == nil {
				experiences = make(map[string]string, len(meta.Experiences))
			}
			experiences[strings.Clone(normKey)] = strings.Clone(trimmedVal)
		}
	}
	surfaceConfig := meta.SurfaceConfig.Normalize()
	var flags map[string]bool
	if len(meta.ExperimentFlags) > 0 {
		for k, v := range meta.ExperimentFlags {
			trimmedKey := strings.TrimSpace(k)
			if trimmedKey == "" || len(trimmedKey) > antigravityModelEnumMaxBytes {
				continue
			}
			if flags == nil {
				flags = make(map[string]bool, len(meta.ExperimentFlags))
			}
			flags[strings.Clone(trimmedKey)] = v
		}
	}
	routeFP := strings.TrimSpace(meta.RouteFingerprint)
	if len(routeFP) > antigravityModelEnumMaxBytes {
		routeFP = ""
	}
	userTier := strings.Clone(strings.TrimSpace(meta.UserTier))
	tierEndpoint := ""
	if rawTierEP := strings.TrimRight(strings.TrimSpace(meta.UserTierEndpoint), "/"); userTier != "" && rawTierEP != "" && len(rawTierEP) <= antigravityModelEnumMaxURLBytes {
		tierEndpoint = AntigravityAICodeEndpointFingerprint(rawTierEP)
	}
	return AntigravityAICodeCatalogMetadata{
		Experiences:      experiences,
		SurfaceConfig:    surfaceConfig,
		UserTier:         userTier,
		UserTierEndpoint: strings.Clone(tierEndpoint),
		ExperimentFlags:  flags,
		FlagsLoaded:      meta.FlagsLoaded,
		RouteFingerprint: strings.Clone(routeFP),
	}
}

// AntigravityTieredModelConfig holds the normalized flashLite, flash, and pro
// model ID tiers persisted alongside credential-scoped model enums in KV snapshots.
type AntigravityTieredModelConfig struct {
	FlashLite []string `json:"flashLite,omitempty"`
	Flash     []string `json:"flash,omitempty"`
	Pro       []string `json:"pro,omitempty"`
}

// IsEmpty reports whether all tier slices are empty.
func (c *AntigravityTieredModelConfig) IsEmpty() bool {
	if c == nil {
		return true
	}
	return len(c.FlashLite) == 0 && len(c.Flash) == 0 && len(c.Pro) == 0
}

// Clone returns a deep copy of the tiered model config.
func (c *AntigravityTieredModelConfig) Clone() *AntigravityTieredModelConfig {
	if c == nil {
		return nil
	}
	cloneSlice := func(in []string) []string {
		if len(in) == 0 {
			return nil
		}
		out := make([]string, len(in))
		for i, v := range in {
			out[i] = strings.Clone(v)
		}
		return out
	}
	return &AntigravityTieredModelConfig{
		FlashLite: cloneSlice(c.FlashLite),
		Flash:     cloneSlice(c.Flash),
		Pro:       cloneSlice(c.Pro),
	}
}

// AntigravityModelCatalogCapabilities holds optional per-model capability
// hints persisted alongside credential-scoped model enums in KV snapshots.
type AntigravityModelCatalogCapabilities struct {
	CatalogModelIDs                              map[string]struct{}
	AdaptiveThinkingModelIDs                     map[string]struct{}
	ThoughtCirculationModelIDs                   map[string]struct{}
	DeferredToolLoadingModelIDs                  map[string]struct{}
	MidConversationDeveloperInstructionsModelIDs map[string]struct{}
	ModelThinkingLevels                          map[string]string
	TieredModelIDs                               *AntigravityTieredModelConfig
}

// IsEmpty reports whether no model capability hints are populated.
func (c AntigravityModelCatalogCapabilities) IsEmpty() bool {
	return len(c.CatalogModelIDs) == 0 &&
		len(c.AdaptiveThinkingModelIDs) == 0 &&
		len(c.ThoughtCirculationModelIDs) == 0 &&
		len(c.DeferredToolLoadingModelIDs) == 0 &&
		len(c.MidConversationDeveloperInstructionsModelIDs) == 0 &&
		len(c.ModelThinkingLevels) == 0 &&
		c.TieredModelIDs.IsEmpty()
}

// Clone returns a deep copy of the catalog capabilities.
func (c AntigravityModelCatalogCapabilities) Clone() AntigravityModelCatalogCapabilities {
	return AntigravityModelCatalogCapabilities{
		CatalogModelIDs:                              maps.Clone(c.CatalogModelIDs),
		AdaptiveThinkingModelIDs:                     maps.Clone(c.AdaptiveThinkingModelIDs),
		ThoughtCirculationModelIDs:                   maps.Clone(c.ThoughtCirculationModelIDs),
		DeferredToolLoadingModelIDs:                  maps.Clone(c.DeferredToolLoadingModelIDs),
		MidConversationDeveloperInstructionsModelIDs: maps.Clone(c.MidConversationDeveloperInstructionsModelIDs),
		ModelThinkingLevels:                          maps.Clone(c.ModelThinkingLevels),
		TieredModelIDs:                               c.TieredModelIDs.Clone(),
	}
}

type normalizedAntigravityModelCatalogCapabilities struct {
	catalogModelIDs                              []string
	adaptiveThinkingModelIDs                     []string
	thoughtCirculationModelIDs                   []string
	deferredToolLoadingModelIDs                  []string
	midConversationDeveloperInstructionsModelIDs []string
	modelThinkingLevels                          map[string]string
	tieredModelIDs                               *AntigravityTieredModelConfig
}

func normalizeAntigravityModelIDSet(set map[string]struct{}) []string {
	if len(set) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(set))
	out := make([]string, 0, len(set))
	for rawID := range set {
		normID := strings.ToLower(strings.TrimSpace(rawID))
		if normID == "" || len(normID) > antigravityModelEnumMaxBytes {
			continue
		}
		if _, dup := seen[normID]; dup {
			continue
		}
		seen[normID] = struct{}{}
		out = append(out, strings.Clone(normID))
	}
	slices.Sort(out)
	return out
}

func normalizeAntigravityTieredModelSlice(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, rawID := range in {
		normID := strings.ToLower(strings.TrimSpace(rawID))
		if normID == "" || len(normID) > antigravityModelEnumMaxBytes {
			continue
		}
		if _, dup := seen[normID]; dup {
			continue
		}
		seen[normID] = struct{}{}
		out = append(out, strings.Clone(normID))
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func normalizeAntigravityTieredModelConfig(cfg *AntigravityTieredModelConfig) *AntigravityTieredModelConfig {
	if cfg.IsEmpty() {
		return nil
	}
	out := &AntigravityTieredModelConfig{
		FlashLite: normalizeAntigravityTieredModelSlice(cfg.FlashLite),
		Flash:     normalizeAntigravityTieredModelSlice(cfg.Flash),
		Pro:       normalizeAntigravityTieredModelSlice(cfg.Pro),
	}
	if out.IsEmpty() {
		return nil
	}
	return out
}

func normalizeAntigravityModelCatalogCapabilities(caps *AntigravityModelCatalogCapabilities) normalizedAntigravityModelCatalogCapabilities {
	if caps == nil || caps.IsEmpty() {
		return normalizedAntigravityModelCatalogCapabilities{}
	}
	var thinkingLevels map[string]string
	if len(caps.ModelThinkingLevels) > 0 {
		for rawID, rawLevel := range caps.ModelThinkingLevels {
			normID := strings.ToLower(strings.TrimSpace(rawID))
			if normID == "" || len(normID) > antigravityModelEnumMaxBytes {
				continue
			}
			level := antigravitycatalog.NormalizeThinkingLevelString(rawLevel)
			if level == "" {
				continue
			}
			if thinkingLevels == nil {
				thinkingLevels = make(map[string]string, len(caps.ModelThinkingLevels))
			}
			thinkingLevels[strings.Clone(normID)] = level
		}
	}
	return normalizedAntigravityModelCatalogCapabilities{
		catalogModelIDs:                              normalizeAntigravityModelIDSet(caps.CatalogModelIDs),
		adaptiveThinkingModelIDs:                     normalizeAntigravityModelIDSet(caps.AdaptiveThinkingModelIDs),
		thoughtCirculationModelIDs:                   normalizeAntigravityModelIDSet(caps.ThoughtCirculationModelIDs),
		deferredToolLoadingModelIDs:                  normalizeAntigravityModelIDSet(caps.DeferredToolLoadingModelIDs),
		midConversationDeveloperInstructionsModelIDs: normalizeAntigravityModelIDSet(caps.MidConversationDeveloperInstructionsModelIDs),
		modelThinkingLevels:                          thinkingLevels,
		tieredModelIDs:                               normalizeAntigravityTieredModelConfig(caps.TieredModelIDs),
	}
}

type antigravityModelEnumSnapshot struct {
	Scope                                        string                          `json:"scope"`
	Registration                                 string                          `json:"registration"`
	RouteFingerprint                             string                          `json:"routeFingerprint,omitempty"`
	Models                                       map[string]string               `json:"models"`
	CatalogModelIDs                              []string                        `json:"catalogModelIds,omitempty"`
	ThinkingGroups                               map[string]map[string]int       `json:"thinkingGroups,omitempty"`
	ThinkingWebSearch                            map[string]bool                 `json:"thinkingWebSearch,omitempty"`
	DeprecatedReroutes                           map[string]string               `json:"deprecatedReroutes,omitempty"`
	DeprecatedEnums                              map[string]string               `json:"deprecatedEnums,omitempty"`
	AdaptiveThinkingModelIDs                     []string                        `json:"adaptiveThinkingModelIds,omitempty"`
	ThoughtCirculationModelIDs                   []string                        `json:"thoughtCirculationModelIds,omitempty"`
	DeferredToolLoadingModelIDs                  []string                        `json:"deferredToolLoadingModelIds,omitempty"`
	MidConversationDeveloperInstructionsModelIDs []string                        `json:"midConversationDeveloperInstructionsModelIds,omitempty"`
	ModelThinkingLevels                          map[string]string               `json:"modelThinkingLevels,omitempty"`
	TieredModelIDs                               *AntigravityTieredModelConfig   `json:"tieredModelIds,omitempty"`
	AICodeExperiences                            map[string]string               `json:"aicodeExperiences,omitempty"`
	AICodeSurfaceConfig                          *AntigravityAICodeSurfaceConfig `json:"aicodeSurfaceConfig,omitempty"`
	AICodeUserTier                               string                          `json:"aicodeUserTier,omitempty"`
	AICodeUserTierEndpoint                       string                          `json:"aicodeUserTierEndpoint,omitempty"`
	AICodeExperimentFlags                        map[string]bool                 `json:"aicodeExperimentFlags,omitempty"`
	AICodeFlagsLoaded                            bool                            `json:"aicodeFlagsLoaded,omitempty"`
}

var antigravityModelEnums = cache.NewBoundedLRU[string, *atomic.Pointer[antigravityModelEnumSnapshot]](4096, nil)

type antigravitySuppressionToken struct {
	ownerID   uint64
	managerID uint64
	epoch     uint64
}

var (
	nextAntigravitySuppressionOwnerID atomic.Uint64
	nextAntigravityEnumRegistrationID atomic.Uint64
	antigravityAICodeSuppressedMu     sync.RWMutex
	antigravityAICodeSuppressedKeys   = make(map[string]map[antigravitySuppressionToken]uint64)
)

// NextAntigravitySuppressionOwnerID allocates a unique non-zero owner ID for
// scoping in-memory Antigravity AICode metadata suppression entries.
func NextAntigravitySuppressionOwnerID() uint64 {
	return nextAntigravitySuppressionOwnerID.Add(1)
}

// SetAntigravityAICodeMetadataSuppressed marks or clears unscoped in-memory
// AICode metadata suppression for a local credential key (owner 0, epoch 0)
// while a forced AICode KV clear or clean snapshot write is still pending.
func SetAntigravityAICodeMetadataSuppressed(key string, suppressed bool) {
	SetAntigravityAICodeMetadataSuppressedScoped(0, 0, key, suppressed)
}

// SetAntigravityAICodeMetadataSuppressedScoped marks or clears in-memory AICode
// metadata suppression for a local credential key scoped to (ownerID, epoch).
func SetAntigravityAICodeMetadataSuppressedScoped(ownerID, epoch uint64, key string, suppressed bool) {
	SetAntigravityAICodeMetadataSuppressedForManager(ownerID, 0, epoch, key, suppressed)
}

// SetAntigravityAICodeMetadataSuppressedForManager marks or clears in-memory
// AICode metadata suppression for a local credential key scoped to
// (ownerID, managerID, epoch).
func SetAntigravityAICodeMetadataSuppressedForManager(ownerID, managerID, epoch uint64, key string, suppressed bool) {
	key = strings.TrimSpace(key)
	if key == "" {
		return
	}
	tok := antigravitySuppressionToken{ownerID: ownerID, managerID: managerID, epoch: epoch}
	antigravityAICodeSuppressedMu.Lock()
	if suppressed {
		tokens := antigravityAICodeSuppressedKeys[key]
		if tokens == nil {
			tokens = make(map[antigravitySuppressionToken]uint64, 1)
			antigravityAICodeSuppressedKeys[key] = tokens
		}
		activeEpoch := epoch
		if epoch != 0 {
			for existingTok, existingActive := range tokens {
				if existingTok.ownerID == ownerID && existingTok.managerID == managerID &&
					existingTok.epoch != 0 && existingTok.epoch <= epoch && existingActive > activeEpoch {
					activeEpoch = existingActive
				}
			}
		}
		if existing, exists := tokens[tok]; !exists || activeEpoch > existing {
			tokens[tok] = activeEpoch
		}
	} else if tokens := antigravityAICodeSuppressedKeys[key]; len(tokens) > 0 {
		if epoch == 0 {
			delete(tokens, tok)
		} else {
			for existingTok, activeEpoch := range tokens {
				if existingTok.ownerID == ownerID && existingTok.managerID == managerID &&
					((existingTok.epoch != 0 && existingTok.epoch <= epoch) || (activeEpoch != 0 && activeEpoch <= epoch)) {
					delete(tokens, existingTok)
				}
			}
		}
		if len(tokens) == 0 {
			delete(antigravityAICodeSuppressedKeys, key)
		}
	}
	antigravityAICodeSuppressedMu.Unlock()
}

// AdvanceAntigravityAICodeMetadataSuppressedForManager widens any existing
// active suppression token for (ownerID, managerID, key) with origin epoch <=
// newEpoch up to newEpoch while keeping its origin epoch intact so in-flight
// Auth pointers across in-place reloads remain suppressed. If no matching
// prior token exists, it inserts a token at newEpoch.
func AdvanceAntigravityAICodeMetadataSuppressedForManager(ownerID, managerID, newEpoch uint64, key string) {
	key = strings.TrimSpace(key)
	if key == "" {
		return
	}
	if newEpoch == 0 {
		SetAntigravityAICodeMetadataSuppressedForManager(ownerID, managerID, 0, key, true)
		return
	}
	antigravityAICodeSuppressedMu.Lock()
	tokens := antigravityAICodeSuppressedKeys[key]
	if tokens == nil {
		tokens = make(map[antigravitySuppressionToken]uint64, 1)
		antigravityAICodeSuppressedKeys[key] = tokens
	}
	widened := false
	for existingTok, existingActive := range tokens {
		if existingTok.ownerID == ownerID && existingTok.managerID == managerID &&
			existingTok.epoch != 0 && existingTok.epoch <= newEpoch {
			if newEpoch > existingActive {
				tokens[existingTok] = newEpoch
			}
			widened = true
		}
	}
	if !widened {
		tok := antigravitySuppressionToken{ownerID: ownerID, managerID: managerID, epoch: newEpoch}
		tokens[tok] = newEpoch
	}
	antigravityAICodeSuppressedMu.Unlock()
}

// carryForwardAntigravityAICodeMetadataSuppression advances any active
// suppression token matching (managerID, key, oldEpoch) to newEpoch while
// preserving its ownerID and origin epoch so in-place Manager.Load reloads
// keep suppression active and subsequent cleanup clears cleanly.
func carryForwardAntigravityAICodeMetadataSuppression(managerID uint64, key string, oldEpoch, newEpoch uint64) {
	key = strings.TrimSpace(key)
	if key == "" || managerID == 0 || oldEpoch == 0 || newEpoch == 0 || newEpoch <= oldEpoch {
		return
	}
	antigravityAICodeSuppressedMu.Lock()
	if tokens := antigravityAICodeSuppressedKeys[key]; len(tokens) > 0 {
		for tok, activeEpoch := range tokens {
			matchesManager := tok.managerID == managerID || (tok.managerID == 0 && tok.ownerID == managerID)
			if matchesManager && (activeEpoch == oldEpoch || tok.epoch == oldEpoch) && newEpoch > activeEpoch {
				tokens[tok] = newEpoch
			}
		}
	}
	antigravityAICodeSuppressedMu.Unlock()
}

// ClearAntigravityAICodeMetadataSuppressedOwner removes all in-memory AICode
// metadata suppression entries owned by ownerID without affecting other owners.
func ClearAntigravityAICodeMetadataSuppressedOwner(ownerID uint64) {
	if ownerID == 0 {
		return
	}
	antigravityAICodeSuppressedMu.Lock()
	for key, tokens := range antigravityAICodeSuppressedKeys {
		for tok := range tokens {
			if tok.ownerID == ownerID {
				delete(tokens, tok)
			}
		}
		if len(tokens) == 0 {
			delete(antigravityAICodeSuppressedKeys, key)
		}
	}
	antigravityAICodeSuppressedMu.Unlock()
}

// clearAntigravityAICodeMetadataSuppressedForManagerEpoch removes suppression
// entries for key belonging to managerID at registration epochs <= maxEpoch
// (plus any legacy unscoped entry), without touching entries owned by other
// managers or strictly newer registration epochs.
func clearAntigravityAICodeMetadataSuppressedForManagerEpoch(managerID uint64, key string, maxEpoch uint64) {
	key = strings.TrimSpace(key)
	if key == "" {
		return
	}
	antigravityAICodeSuppressedMu.Lock()
	if tokens := antigravityAICodeSuppressedKeys[key]; len(tokens) > 0 {
		for tok, activeEpoch := range tokens {
			if tok.ownerID == 0 && tok.managerID == 0 && tok.epoch == 0 {
				delete(tokens, tok)
				continue
			}
			matchesManager := managerID != 0 && (tok.managerID == managerID || (tok.managerID == 0 && tok.ownerID == managerID))
			matchesEpoch := activeEpoch == 0 || maxEpoch == 0 || activeEpoch <= maxEpoch
			if matchesManager && matchesEpoch {
				delete(tokens, tok)
			}
		}
		if len(tokens) == 0 {
			delete(antigravityAICodeSuppressedKeys, key)
		}
	}
	antigravityAICodeSuppressedMu.Unlock()
}

// IsAntigravityAICodeMetadataSuppressed reports whether any stale KV AICode
// metadata suppression entry is active for the given local credential key.
func IsAntigravityAICodeMetadataSuppressed(key string) bool {
	key = strings.TrimSpace(key)
	if key == "" {
		return false
	}
	antigravityAICodeSuppressedMu.RLock()
	suppressed := len(antigravityAICodeSuppressedKeys[key]) > 0
	antigravityAICodeSuppressedMu.RUnlock()
	return suppressed
}

func isAntigravityAICodeMetadataSuppressedForAuth(auth *Auth) bool {
	if auth == nil {
		return false
	}
	key := strings.TrimSpace(auth.ID)
	if key == "" {
		return false
	}
	antigravityAICodeSuppressedMu.RLock()
	defer antigravityAICodeSuppressedMu.RUnlock()
	tokens := antigravityAICodeSuppressedKeys[key]
	if len(tokens) == 0 {
		return false
	}
	for tok, activeEpoch := range tokens {
		managerMatches := tok.managerID == 0 || auth.antigravitySuppressionOwner == 0 || tok.managerID == auth.antigravitySuppressionOwner
		epochMatches := activeEpoch == 0 || auth.RegistrationEpoch == 0 || (tok.epoch <= auth.RegistrationEpoch && auth.RegistrationEpoch <= activeEpoch)
		if managerMatches && epochMatches {
			return true
		}
	}
	return false
}

var antigravityModelEnumKeyLocks [antigravityModelEnumKeyLockStripes]sync.Mutex

func antigravityModelEnumKeyStripe(key string) int {
	var h uint32 = 2166136261
	for i := 0; i < len(key); i++ {
		h ^= uint32(key[i])
		h *= 16777619
	}
	return int(h % antigravityModelEnumKeyLockStripes)
}

func lockAntigravityModelEnumKey(key string) func() {
	mu := &antigravityModelEnumKeyLocks[antigravityModelEnumKeyStripe(key)]
	mu.Lock()
	return mu.Unlock
}

func lockAntigravityModelEnumKeys(keys []string) func() {
	if len(keys) == 0 {
		return func() {}
	}
	var stripes [antigravityModelEnumKeyLockStripes]bool
	for _, key := range keys {
		stripes[antigravityModelEnumKeyStripe(key)] = true
	}
	acquired := make([]int, 0, len(keys))
	for idx, needed := range stripes {
		if needed {
			antigravityModelEnumKeyLocks[idx].Lock()
			acquired = append(acquired, idx)
		}
	}
	return func() {
		for i := len(acquired) - 1; i >= 0; i-- {
			antigravityModelEnumKeyLocks[acquired[i]].Unlock()
		}
	}
}

func isAntigravityEndpointFingerprint(value string) bool {
	if !strings.HasPrefix(value, antigravityEndpointFingerprintPrefix) {
		return false
	}
	hexPart := value[len(antigravityEndpointFingerprintPrefix):]
	if len(hexPart) != sha256.Size*2 {
		return false
	}
	for i := 0; i < len(hexPart); i++ {
		c := hexPart[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// AntigravityAICodeEndpointFingerprint returns a non-reversible SHA-256 provenance
// fingerprint ("sha256:<hex>") for an AICode endpoint URL so raw URLs and embedded
// userinfo credentials are never persisted into auth metadata or KV snapshots.
// Inputs already in "sha256:<hex>" form are returned normalized as-is.
func AntigravityAICodeEndpointFingerprint(rawURL string) string {
	trimmed := strings.TrimRight(strings.TrimSpace(rawURL), "/")
	if trimmed == "" {
		return ""
	}
	if lower := strings.ToLower(trimmed); isAntigravityEndpointFingerprint(lower) {
		return strings.Clone(lower)
	}
	normalized := trimmed
	if parsed, errParse := url.Parse(trimmed); errParse == nil && parsed != nil && parsed.User != nil {
		parsed.User = nil
		normalized = strings.TrimRight(parsed.String(), "/")
	}
	sum := sha256.Sum256([]byte(normalized))
	return fmt.Sprintf("%s%x", antigravityEndpointFingerprintPrefix, sum)
}

func newAntigravityEnumRegistration() string { return rand.Text() }

func newAntigravityEnumRegistrationID() uint64 {
	return nextAntigravityEnumRegistrationID.Add(1)
}

// AntigravityEnumRegistrationID returns the monotonic in-memory snapshot
// registration identity for a managed Antigravity credential. It stays
// unchanged across in-place Manager.Update and Manager.Load reloads that
// preserve the existing snapshot, and changes on replacement or re-registration.
func (a *Auth) AntigravityEnumRegistrationID() uint64 {
	if a == nil {
		return 0
	}
	return a.antigravityEnumRegistrationID
}

// HasAntigravityTOSViolation reports whether an Antigravity credential is
// currently suspended or in error due to 403 TOS_VIOLATION.
func HasAntigravityTOSViolation(auth *Auth) bool {
	return hasAntigravityTOSViolation(auth)
}

// AntigravityCredentialGrantFingerprint computes a non-reversible SHA-256 fingerprint
// for an Antigravity credential, preferring refreshGrant and falling back to accessToken.
// Domain-separated prefixes prevent refresh_token and access_token values from colliding.
func AntigravityCredentialGrantFingerprint(refreshGrant, accessToken string) string {
	if grant := strings.TrimSpace(refreshGrant); grant != "" {
		sum := sha256.Sum256([]byte("refresh:" + grant))
		return fmt.Sprintf("%x", sum)
	}
	if tok := strings.TrimSpace(accessToken); tok != "" {
		sum := sha256.Sum256([]byte("access:" + tok))
		return fmt.Sprintf("%x", sum)
	}
	return ""
}

// AntigravityRefreshGrant reads the standard authentication field aliases without modifying the credential.
func AntigravityRefreshGrant(auth *Auth) string {
	if auth == nil || auth.AuthKind() == AuthKindAPIKey {
		return ""
	}
	return antigravityCredentialField(auth, "refresh_token", "refreshToken")
}

// AntigravityAccessToken returns the access token stored for catalog authentication.
func AntigravityAccessToken(auth *Auth) string {
	if token := antigravityCredentialField(auth, "access_token", "accessToken"); token != "" {
		return token
	}
	if auth != nil && auth.AuthKind() == AuthKindAPIKey {
		if key := strings.TrimSpace(auth.Attributes[AttributeAPIKey]); key != "" {
			return key
		}
		return antigravityCredentialField(auth, "api_key", "apiKey")
	}
	return ""
}

func antigravityCredentialField(auth *Auth, keys ...string) string {
	if auth == nil {
		return ""
	}
	for _, source := range []any{auth.Metadata, auth.Metadata["token"], auth.Metadata["Token"]} {
		for _, key := range keys {
			var raw string
			switch values := source.(type) {
			case map[string]any:
				switch v := values[key].(type) {
				case string:
					raw = v
				case []byte:
					raw = string(v)
				}
			case map[string]string:
				raw = values[key]
			}
			if token := strings.TrimSpace(raw); token != "" {
				return token
			}
		}
	}
	return ""
}

// ProjectAntigravityTokens exposes legacy token aliases to top-level readers.
// Only the SDK view is changed. Its original metadata map remains untouched.
func ProjectAntigravityTokens(view *Auth) {
	if view == nil || len(view.Metadata) == 0 {
		return
	}
	access, _ := view.Metadata["access_token"].(string)
	refresh, _ := view.Metadata["refresh_token"].(string)
	raw := antigravityCredentialField(view, "access_token", "accessToken")
	grant := AntigravityRefreshGrant(view)
	var key string
	if view.AuthKind() == AuthKindAPIKey && raw == "" && strings.TrimSpace(view.Attributes[AttributeAPIKey]) == "" {
		key = antigravityCredentialField(view, "api_key", "apiKey")
		if key == view.Metadata[AttributeAPIKey] {
			key = ""
		}
	}
	if (raw == "" || raw == access) && (grant == "" || grant == refresh) && key == "" {
		return
	}
	view.Metadata = maps.Clone(view.Metadata)
	if raw != "" {
		view.Metadata["access_token"] = raw
	}
	if grant != "" {
		view.Metadata["refresh_token"] = grant
	}
	if key != "" {
		view.Metadata[AttributeAPIKey] = key
	}
}

// AntigravityAuthGrantFingerprint returns the unified credential grant fingerprint for auth,
// preferring refresh_token and falling back to access_token.
func AntigravityAuthGrantFingerprint(auth *Auth) string {
	if auth == nil {
		return ""
	}
	return AntigravityCredentialGrantFingerprint(AntigravityRefreshGrant(auth), AntigravityAccessToken(auth))
}

// AntigravityAuthMode resolves a credential's account mode, preferring administrator attributes.
func AntigravityAuthMode(auth *Auth) string {
	if auth != nil {
		for _, key := range []string{"auth_mode", "authMode"} {
			if mode := strings.TrimSpace(auth.Attributes[key]); mode != "" {
				return mode
			}
		}
		for _, key := range []string{"auth_mode", "authMode"} {
			if mode, ok := auth.Metadata[key].(string); ok && strings.TrimSpace(mode) != "" {
				return strings.TrimSpace(mode)
			}
		}
	}
	return ""
}

// AntigravityProjectID returns the project used for catalog lookup and storage.
// A local placeholder is still part of the identity but is not sent upstream.
func AntigravityProjectID(auth *Auth) string {
	if auth == nil {
		return ""
	}
	keys := [...]string{"project_id", "projectId", "project"}
	for _, key := range keys {
		if raw, ok := auth.Metadata[key].(string); ok && strings.TrimSpace(raw) != "" {
			return strings.TrimSpace(raw)
		}
	}
	for _, key := range keys {
		if raw := strings.TrimSpace(auth.Attributes[key]); raw != "" {
			return raw
		}
	}
	return ""
}

// AntigravityUserAgentOverride resolves a credential or platform override.
// An empty result uses the host's current client version.
func AntigravityUserAgentOverride(auth *Auth, platform string) string {
	if auth != nil {
		ua := strings.TrimSpace(auth.Attributes["user_agent"])
		if ua == "" {
			ua = authMetadataString(auth, "user_agent")
		}
		if ua != "" {
			return misc.AntigravityRequestUserAgent(ua)
		}
	}
	if platform != "" {
		return misc.AntigravityUserAgentForPlatform(platform)
	}
	return ""
}

// ResolveAntigravityUserAgent returns the effective User-Agent for probes and cache keys.
func ResolveAntigravityUserAgent(auth *Auth, platform string) string {
	if ua := AntigravityUserAgentOverride(auth, platform); ua != "" {
		return ua
	}
	return misc.AntigravityUserAgent()
}

// ResolveAntigravityAICodeMode resolves the live environment override and provider setting.
func ResolveAntigravityAICodeMode(configured string) string {
	// Preserve the boolean spellings accepted by older Home quota collectors.
	switch strings.ToLower(strings.TrimSpace(os.Getenv("USE_AICODE"))) {
	case "1", "t", "true", "yes", "on":
		return config.AntigravityAICodeEndpointModeV1Alpha
	case "0", "f", "false", "no", "off":
		return config.AntigravityAICodeEndpointModeV1Internal
	}
	if mode, ok := config.NormalizeAntigravityAICodeEndpointMode(configured); ok && mode != "" {
		return mode
	}
	return config.AntigravityAICodeEndpointModeV1Internal
}

func resolveAntigravityAICodeModeForSnapshot(cfg *config.Config) string {
	var mode string
	if cfg != nil {
		mode = cfg.Antigravity.AICodeEndpointMode
	}
	return ResolveAntigravityAICodeMode(mode)
}

// NormalizeAntigravityQuotaProjectID validates a single candidate without falling back to other fields.
func NormalizeAntigravityQuotaProjectID(raw string) string {
	return antigravity.NormalizeQuotaProjectID(raw)
}

var antigravityQuotaProjectFields = [...]string{"quota_project", "project_id", "quotaProject", "projectId", "project"}

// SanitizeAntigravityProjects validates each project field independently on an
// owned dispatch view. Older nodes can read different aliases, so a valid
// fallback must not hide an invalid value in another field.
func SanitizeAntigravityProjects(view *Auth) {
	if view == nil {
		return
	}
	if raw, exists := view.Attributes["quota_project"]; exists {
		if project := NormalizeAntigravityQuotaProjectID(raw); project != "" {
			view.Attributes["quota_project"] = project
		} else {
			delete(view.Attributes, "quota_project")
		}
	}
	for _, key := range antigravityQuotaProjectFields {
		raw, ok := view.Metadata[key].(string)
		if !ok {
			continue
		}
		if project := NormalizeAntigravityQuotaProjectID(raw); project == "" {
			delete(view.Metadata, key)
		} else if key == "quota_project" {
			view.Metadata[key] = project
		}
	}
}

// ResolveAntigravityAICodeQuotaProject resolves the normalized quota project ID
// for an Antigravity credential in strict priority order aligned with Home:
// Attributes["quota_project"] -> Metadata["quota_project"] -> Metadata["project_id"] ->
// Metadata["quotaProject"] -> Metadata["projectId"] -> Metadata["project"],
// validating each raw string and skipping empty or invalid candidates.
func ResolveAntigravityAICodeQuotaProject(auth *Auth) string {
	if auth == nil {
		return ""
	}
	if auth.Attributes != nil {
		if qp := antigravity.NormalizeQuotaProjectID(auth.Attributes["quota_project"]); qp != "" {
			return qp
		}
	}
	if auth.Metadata != nil {
		for _, key := range antigravityQuotaProjectFields {
			if raw, ok := auth.Metadata[key].(string); ok {
				if qp := antigravity.NormalizeQuotaProjectID(raw); qp != "" {
					return qp
				}
			}
		}
	}
	return ""
}

func resolveAntigravityAICodeQuotaProjectForSnapshot(auth *Auth) string {
	return ResolveAntigravityAICodeQuotaProject(auth)
}

// NormalizeAntigravityAdminEndpoint validates the syntax of an administrator-configured
// origin. Plain HTTP is accepted only for loopback services.
func NormalizeAntigravityAdminEndpoint(raw string) string {
	if strings.ContainsAny(raw, "\r\n\t") {
		return ""
	}
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return ""
	}
	if u.Scheme != "https" {
		addr, _ := netip.ParseAddr(u.Hostname())
		if u.Scheme != "http" || (!addr.IsLoopback() && !strings.EqualFold(u.Hostname(), "localhost")) {
			return ""
		}
	}
	return strings.TrimRight(u.String(), "/")
}

func antigravityAdminEndpointCandidates(auth *Auth, preferList bool) []string {
	if auth == nil {
		return nil
	}
	keys := []string{"base_url", "baseUrl", "base_urls", "baseUrls"}
	if preferList {
		keys = []string{"base_urls", "baseUrls", "base_url", "baseUrl"}
	}
	var out []string
	for _, key := range keys {
		for raw := range strings.SplitSeq(auth.Attributes[key], ",") {
			if endpoint := NormalizeAntigravityAdminEndpoint(raw); endpoint != "" && !slices.Contains(out, endpoint) {
				out = append(out, endpoint)
			}
		}
	}
	return out
}

// ResolveAntigravityCustomAICodeBaseURL accepts only validated AICode endpoints
// from administrator attributes, never endpoints from OAuth credential metadata.
func ResolveAntigravityCustomAICodeBaseURL(auth *Auth) (string, bool) {
	for _, candidate := range antigravityAdminEndpointCandidates(auth, false) {
		if validated, ok := antigravity.ValidateAntigravityCustomAICodeBaseURL(candidate); ok {
			return validated, true
		}
	}
	return "", false
}

func resolveAntigravityExplicitAICodeBaseURL(auth *Auth) (baseURL string, explicit bool) {
	if endpoint := NormalizeAntigravityAdminEndpoint(os.Getenv("AICODE_ENDPOINT_URL")); endpoint != "" {
		return endpoint, true
	}
	return ResolveAntigravityCustomAICodeBaseURL(auth)
}

// AntigravityCatalogRouteFingerprint binds a persisted catalog to its actual route.
func AntigravityCatalogRouteFingerprint(proxyURL, userAgent string) string {
	if userAgent = strings.TrimSpace(userAgent); userAgent == "" {
		return ""
	}
	return fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprintf("%q/%q", strings.TrimSpace(proxyURL), userAgent))))
}

// ResolveAntigravityAICodeEndpoint selects the administrator override, credential
// override, or the host's default endpoint, in that order.
func ResolveAntigravityAICodeEndpoint(auth *Auth, fallback string) (string, bool) {
	if base, explicit := resolveAntigravityExplicitAICodeBaseURL(auth); explicit {
		return base, true
	}
	if base := strings.TrimRight(strings.TrimSpace(fallback), "/"); base != "" {
		return base, false
	}
	return antigravity.AICodeAPIEndpoint, false
}

// AntigravityProbeRoute binds persisted hints to the exact proxy, client,
// endpoint and quota project used to probe the account.
func AntigravityProbeRoute(auth *Auth, proxy, ua, mode, fallback string) (route, endpoint string) {
	if mode != "" && mode != config.AntigravityAICodeEndpointModeV1Internal {
		base, explicit := ResolveAntigravityAICodeEndpoint(auth, fallback)
		proxy = fmt.Sprintf("%s|aicode=%s|%s|%t|%s", proxy, mode, base, explicit, ResolveAntigravityAICodeQuotaProject(auth))
		endpoint = base
	}
	return AntigravityCatalogRouteFingerprint(proxy, ua), endpoint
}

func antigravityPersistedCatalogRoute(auth *Auth, cfg *config.Config) (route, endpoint string) {
	proxy := strings.TrimSpace(auth.ProxyURL)
	var platform string
	if cfg != nil {
		platform = cfg.Antigravity.UserAgentPlatform
		if proxy == "" {
			proxy = strings.TrimSpace(cfg.ProxyURL)
		}
	}
	return AntigravityProbeRoute(auth, proxy, ResolveAntigravityUserAgent(auth, platform), resolveAntigravityAICodeModeForSnapshot(cfg), "")
}

// AntigravitySnapshotRouteFingerprint computes the canonical route fingerprint for
// an Antigravity catalog snapshot from the effective AICode endpoint mode, explicit
// AICode base URL override (if any), and normalized quota project.
func AntigravitySnapshotRouteFingerprint(auth *Auth, cfg *config.Config) string {
	return AntigravitySnapshotRouteFingerprintForMode(auth, resolveAntigravityAICodeModeForSnapshot(cfg))
}

// AntigravitySnapshotRouteFingerprintForMode computes the canonical route fingerprint
// for a resolved AICode endpoint mode.
func AntigravitySnapshotRouteFingerprintForMode(auth *Auth, aicodeMode string) string {
	mode := strings.TrimSpace(aicodeMode)
	if mode == "" {
		mode = config.AntigravityAICodeEndpointModeV1Internal
	}
	if mode == config.AntigravityAICodeEndpointModeV1Internal {
		sum := sha256.Sum256([]byte(fmt.Sprintf("mode=%q", mode)))
		return fmt.Sprintf("%x", sum)
	}
	explicitBase, explicit := resolveAntigravityExplicitAICodeBaseURL(auth)
	quotaProject := resolveAntigravityAICodeQuotaProjectForSnapshot(auth)
	sum := sha256.Sum256([]byte(fmt.Sprintf("mode=%q|base=%q|explicit=%t|quota=%q", mode, explicitBase, explicit, quotaProject)))
	return fmt.Sprintf("%x", sum)
}

func antigravityLocalModelEnumScope(auth *Auth) string {
	// File Synthesizer and FileTokenStore can assign different CreatedAt values
	// to the same OAuth grant. Local epochs also have no meaning after restart.
	return kvstore.HashKeyPart(fmt.Sprintf("%q/%q/%q", AntigravityAuthGrantFingerprint(auth), AntigravityProjectID(auth), AntigravityEffectiveModelProbeBaseURLs(auth)[0]))
}

// antigravityLegacyLocalModelEnumScope computes the pre-domain-separation local KV scope
// using the raw refresh token so pre-existing local KV snapshots remain readable across upgrades.
// Access-token-only credentials return "" and never match legacy refresh-grant snapshots.
// When the raw primary probe URL was filtered out as an AICode host, returns "" so legacy
// fallback cannot cross-match snapshots across different effective CCPA endpoints.
func antigravityLegacyLocalModelEnumScope(auth *Auth) string {
	grant := authRefreshToken(auth)
	if grant == "" {
		return ""
	}
	rawURLs := AntigravityModelProbeBaseURLs(auth)
	effectiveURLs := AntigravityEffectiveModelProbeBaseURLs(auth)
	if len(rawURLs) == 0 || len(effectiveURLs) == 0 {
		return ""
	}
	rawFirst := strings.TrimRight(strings.TrimSpace(rawURLs[0]), "/")
	effectiveFirst := strings.TrimRight(strings.TrimSpace(effectiveURLs[0]), "/")
	if rawFirst == "" || rawFirst != effectiveFirst {
		return ""
	}
	return kvstore.HashKeyPart(fmt.Sprintf("%q/%q/%q", grant, AntigravityProjectID(auth), effectiveFirst))
}

func antigravityModelEnumSnapshotLocation(auth *Auth) (key, scope, legacyScope, registration, homeScope string, ok bool) {
	if !validAntigravityModelEnumAuth(auth) {
		return "", "", "", "", "", false
	}
	id := kvstore.HashKeyPart(auth.ID)
	homeScope = auth.Attributes[AntigravityModelEnumHomeScopeAttribute]
	if homeScope != "" || home.Current() != nil {
		if len(homeScope) != 64 {
			return "", "", "", "", homeScope, false
		}
		return antigravityModelEnumHomeKey + id + ":" + homeScope, homeScope, "", "", homeScope, true
	}
	return antigravityModelEnumLocalKey + id, antigravityLocalModelEnumScope(auth), antigravityLegacyLocalModelEnumScope(auth), auth.antigravityEnumRegistration, "", true
}

func evictLocalAntigravityModelEnums(auth *Auth) {
	if auth == nil || home.Current() != nil || auth.Attributes[AntigravityModelEnumHomeScopeAttribute] != "" {
		return
	}
	antigravityModelEnums.Delete(antigravityModelEnumLocalKey + kvstore.HashKeyPart(auth.ID))
}

type antigravityEnumInvalidation struct {
	auth     *Auth
	maxEpoch uint64
}

func invalidateLocalAntigravityModelEnums(ctx context.Context, managerID uint64, targets ...antigravityEnumInvalidation) error {
	if len(targets) == 0 || home.Current() != nil {
		return nil
	}
	var keys []string
	var cleared []antigravityEnumInvalidation
	for _, target := range targets {
		if target.auth != nil && target.auth.Attributes[AntigravityModelEnumHomeScopeAttribute] == "" {
			keys = append(keys, antigravityModelEnumLocalKey+kvstore.HashKeyPart(target.auth.ID))
			cleared = append(cleared, target)
		}
	}
	if len(keys) == 0 {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	unlockKeys := lockAntigravityModelEnumKeys(keys)
	defer unlockKeys()
	_, _, errDelete := kvstore.KVDelRequired(ctx, keys...)
	if errDelete == nil {
		for _, target := range cleared {
			clearAntigravityAICodeMetadataSuppressedForManagerEpoch(managerID, target.auth.ID, target.maxEpoch)
		}
	}
	return errDelete
}

// StoreAntigravityModelEnums publishes a managed credential's local snapshot
// only while its registration and probe scope are current.
func (m *Manager) StoreAntigravityModelEnums(ctx context.Context, auth *Auth, models map[string]string) bool {
	return m.StoreAntigravityModelCatalog(ctx, auth, models, nil, nil)
}

// StoreAntigravityModelCatalog publishes enums and thinking groups for the same managed registration.
func (m *Manager) StoreAntigravityModelCatalog(ctx context.Context, auth *Auth, models map[string]string, groups map[string]map[string]int, webSearch map[string]bool) bool {
	return m.StoreAntigravityModelCatalogWithDeprecations(ctx, auth, models, groups, webSearch, nil, nil)
}

// StoreAntigravityModelCatalogWithDeprecations publishes enums, thinking groups, and deprecation
// reroutes for the same managed registration.
func (m *Manager) StoreAntigravityModelCatalogWithDeprecations(ctx context.Context, auth *Auth, models map[string]string, groups map[string]map[string]int, webSearch map[string]bool, deprecatedReroutes, deprecatedEnums map[string]string) bool {
	return m.StoreAntigravityModelCatalogFull(ctx, auth, models, groups, webSearch, deprecatedReroutes, deprecatedEnums, nil)
}

// StoreAntigravityModelCatalogFull publishes enums, thinking groups, deprecation reroutes,
// and v1alpha AICode metadata for the same managed registration.
func (m *Manager) StoreAntigravityModelCatalogFull(ctx context.Context, auth *Auth, models map[string]string, groups map[string]map[string]int, webSearch map[string]bool, deprecatedReroutes, deprecatedEnums map[string]string, aicodeMeta *AntigravityAICodeCatalogMetadata) bool {
	return m.StoreAntigravityModelCatalogWithCapabilities(ctx, auth, models, groups, webSearch, deprecatedReroutes, deprecatedEnums, aicodeMeta, nil)
}

// StoreAntigravityModelCatalogWithCapabilities publishes enums, thinking groups,
// deprecation reroutes, v1alpha AICode metadata, and per-model capability hints
// for the same managed registration.
func (m *Manager) StoreAntigravityModelCatalogWithCapabilities(ctx context.Context, auth *Auth, models map[string]string, groups map[string]map[string]int, webSearch map[string]bool, deprecatedReroutes, deprecatedEnums map[string]string, aicodeMeta *AntigravityAICodeCatalogMetadata, capabilities *AntigravityModelCatalogCapabilities) bool {
	if !validAntigravityModelEnumAuth(auth) || home.Current() != nil || auth.Attributes[AntigravityModelEnumHomeScopeAttribute] != "" {
		return false
	}
	releaseMutation, errMutation := m.lockAuthMutationContext(ctx, auth.ID)
	if errMutation != nil {
		return false
	}
	defer releaseMutation()
	current, exists := m.GetByID(auth.ID)
	if !exists || !validAntigravityModelEnumAuth(current) || current.RegistrationEpoch != auth.RegistrationEpoch ||
		antigravityLocalModelEnumScope(current) != antigravityLocalModelEnumScope(auth) {
		return false
	}
	return StoreAntigravityModelCatalogWithCapabilities(ctx, current, models, groups, webSearch, deprecatedReroutes, deprecatedEnums, aicodeMeta, capabilities)
}

// StoreAntigravityModelEnums replaces the local snapshot after a successful
// catalog probe. A nil map only renews an existing matching KV snapshot. A
// non-nil map is immutable after publication. False indicates a write failure.
func StoreAntigravityModelEnums(ctx context.Context, auth *Auth, models map[string]string) bool {
	return StoreAntigravityModelCatalogFull(ctx, auth, models, nil, nil, nil, nil, nil)
}

// StoreAntigravityModelCatalog stores immutable enums and grouped capabilities as one local snapshot.
// A nil enum map only renews an existing matching snapshot.
func StoreAntigravityModelCatalog(ctx context.Context, auth *Auth, models map[string]string, groups map[string]map[string]int, webSearch map[string]bool) bool {
	return StoreAntigravityModelCatalogFull(ctx, auth, models, groups, webSearch, nil, nil, nil)
}

// StoreAntigravityModelCatalogWithDeprecations stores immutable enums, grouped capabilities, and
// deprecated model reroutes as one local snapshot. A nil enum map only renews an existing matching snapshot.
func StoreAntigravityModelCatalogWithDeprecations(ctx context.Context, auth *Auth, models map[string]string, groups map[string]map[string]int, webSearch map[string]bool, deprecatedReroutes, deprecatedEnums map[string]string) bool {
	return StoreAntigravityModelCatalogFull(ctx, auth, models, groups, webSearch, deprecatedReroutes, deprecatedEnums, nil)
}

// StoreAntigravityModelCatalogFull stores immutable enums, grouped capabilities, deprecated model
// reroutes, and v1alpha AICode control-plane metadata as one local snapshot.
// A nil enum map only renews an existing matching snapshot.
func StoreAntigravityModelCatalogFull(ctx context.Context, auth *Auth, models map[string]string, groups map[string]map[string]int, webSearch map[string]bool, deprecatedReroutes, deprecatedEnums map[string]string, aicodeMeta *AntigravityAICodeCatalogMetadata) bool {
	return StoreAntigravityModelCatalogWithCapabilities(ctx, auth, models, groups, webSearch, deprecatedReroutes, deprecatedEnums, aicodeMeta, nil)
}

// StoreAntigravityModelCatalogWithCapabilities stores immutable enums, grouped capabilities,
// deprecated model reroutes, v1alpha AICode control-plane metadata, and per-model capability
// hints (midConversationDeveloperInstructionsModelIds, modelThinkingLevels) as one local snapshot.
// A nil enum map only renews an existing matching snapshot.
func StoreAntigravityModelCatalogWithCapabilities(ctx context.Context, auth *Auth, models map[string]string, groups map[string]map[string]int, webSearch map[string]bool, deprecatedReroutes, deprecatedEnums map[string]string, aicodeMeta *AntigravityAICodeCatalogMetadata, capabilities *AntigravityModelCatalogCapabilities) bool {
	if ctx == nil {
		ctx = context.Background()
	}
	if !validAntigravityModelEnumAuth(auth) || home.Current() != nil || auth.Attributes[AntigravityModelEnumHomeScopeAttribute] != "" || ctx.Err() != nil {
		return false
	}
	key := antigravityModelEnumLocalKey + kvstore.HashKeyPart(auth.ID)
	scope := antigravityLocalModelEnumScope(auth)
	legacyScope := antigravityLegacyLocalModelEnumScope(auth)
	unlockKey := lockAntigravityModelEnumKey(key)
	defer unlockKey()
	client, active, errClient := kvstore.CurrentKVClient()
	if active {
		if errClient != nil {
			return false
		}
		if models == nil {
			snapshot, errRead := readAntigravityModelEnumDoc(ctx, client, key)
			if errRead != nil || !antigravityModelEnumDocMatches(snapshot, scope, legacyScope, auth.antigravityEnumRegistration) {
				return false
			}
			kept, errExpire := client.KVExpire(ctx, key, antigravityModelEnumTTL)
			return kept && errExpire == nil
		}
		aicode := normalizeAntigravityAICodeCatalogMetadata(aicodeMeta)
		normCaps := normalizeAntigravityModelCatalogCapabilities(capabilities)
		doc := ojson.NewDocString("{}")
		if errSet := doc.Set("scope", scope); errSet != nil {
			return false
		}
		if errSet := doc.Set("registration", auth.antigravityEnumRegistration); errSet != nil {
			return false
		}
		if errSet := doc.Set("models", models); errSet != nil {
			return false
		}
		if len(groups) > 0 {
			if errSet := doc.Set("thinkingGroups", groups); errSet != nil {
				return false
			}
			if len(webSearch) > 0 {
				if errSet := doc.Set("thinkingWebSearch", webSearch); errSet != nil {
					return false
				}
			}
		}
		if len(deprecatedReroutes) > 0 {
			if errSet := doc.Set("deprecatedReroutes", deprecatedReroutes); errSet != nil {
				return false
			}
		}
		if len(deprecatedEnums) > 0 {
			if errSet := doc.Set("deprecatedEnums", deprecatedEnums); errSet != nil {
				return false
			}
		}
		if len(normCaps.catalogModelIDs) > 0 {
			if errSet := doc.Set("catalogModelIds", normCaps.catalogModelIDs); errSet != nil {
				return false
			}
		}
		if len(normCaps.adaptiveThinkingModelIDs) > 0 {
			if errSet := doc.Set("adaptiveThinkingModelIds", normCaps.adaptiveThinkingModelIDs); errSet != nil {
				return false
			}
		}
		if len(normCaps.thoughtCirculationModelIDs) > 0 {
			if errSet := doc.Set("thoughtCirculationModelIds", normCaps.thoughtCirculationModelIDs); errSet != nil {
				return false
			}
		}
		if len(normCaps.deferredToolLoadingModelIDs) > 0 {
			if errSet := doc.Set("deferredToolLoadingModelIds", normCaps.deferredToolLoadingModelIDs); errSet != nil {
				return false
			}
		}
		if len(normCaps.midConversationDeveloperInstructionsModelIDs) > 0 {
			if errSet := doc.Set("midConversationDeveloperInstructionsModelIds", normCaps.midConversationDeveloperInstructionsModelIDs); errSet != nil {
				return false
			}
		}
		if len(normCaps.modelThinkingLevels) > 0 {
			if errSet := doc.Set("modelThinkingLevels", normCaps.modelThinkingLevels); errSet != nil {
				return false
			}
		}
		if !normCaps.tieredModelIDs.IsEmpty() {
			if errSet := doc.Set("tieredModelIds", normCaps.tieredModelIDs); errSet != nil {
				return false
			}
		}
		if len(aicode.Experiences) > 0 {
			if errSet := doc.Set("aicodeExperiences", aicode.Experiences); errSet != nil {
				return false
			}
		}
		if !aicode.SurfaceConfig.IsEmpty() {
			if errSet := doc.Set("aicodeSurfaceConfig", aicode.SurfaceConfig); errSet != nil {
				return false
			}
		}
		if aicode.UserTier != "" {
			if errSet := doc.Set("aicodeUserTier", aicode.UserTier); errSet != nil {
				return false
			}
			if aicode.UserTierEndpoint != "" {
				if errSet := doc.Set("aicodeUserTierEndpoint", aicode.UserTierEndpoint); errSet != nil {
					return false
				}
			}
		}
		if len(aicode.ExperimentFlags) > 0 {
			if errSet := doc.Set("aicodeExperimentFlags", aicode.ExperimentFlags); errSet != nil {
				return false
			}
		}
		if aicode.FlagsLoaded {
			if errSet := doc.Set("aicodeFlagsLoaded", true); errSet != nil {
				return false
			}
		}
		if aicode.RouteFingerprint != "" {
			if errSet := doc.Set("routeFingerprint", aicode.RouteFingerprint); errSet != nil {
				return false
			}
		}
		payload := doc.Bytes()
		if len(payload) > antigravityModelEnumMaxSnapshotBytes {
			log.Warnf("antigravity model enum snapshot exceeds max size (%d > %d bytes); keeping existing KV snapshot", len(payload), antigravityModelEnumMaxSnapshotBytes)
			return false
		}
		written, errSet := client.KVSet(ctx, key, payload, kvstore.KVSetOptions{PX: antigravityModelEnumTTL})
		return written && errSet == nil
	}
	if models != nil {
		aicode := normalizeAntigravityAICodeCatalogMetadata(aicodeMeta)
		normCaps := normalizeAntigravityModelCatalogCapabilities(capabilities)
		clonedGroups := cloneAntigravityThinkingGroups(groups)
		entry := antigravityModelEnums.GetOrAdd(key, func() *atomic.Pointer[antigravityModelEnumSnapshot] {
			return new(atomic.Pointer[antigravityModelEnumSnapshot])
		})
		entry.Store(&antigravityModelEnumSnapshot{
			Scope:                       scope,
			Registration:                auth.antigravityEnumRegistration,
			RouteFingerprint:            aicode.RouteFingerprint,
			Models:                      maps.Clone(models),
			CatalogModelIDs:             normCaps.catalogModelIDs,
			ThinkingGroups:              clonedGroups,
			ThinkingWebSearch:           maps.Clone(webSearch),
			DeprecatedReroutes:          maps.Clone(deprecatedReroutes),
			DeprecatedEnums:             maps.Clone(deprecatedEnums),
			AdaptiveThinkingModelIDs:    normCaps.adaptiveThinkingModelIDs,
			ThoughtCirculationModelIDs:  normCaps.thoughtCirculationModelIDs,
			DeferredToolLoadingModelIDs: normCaps.deferredToolLoadingModelIDs,
			MidConversationDeveloperInstructionsModelIDs: normCaps.midConversationDeveloperInstructionsModelIDs,
			ModelThinkingLevels:                          normCaps.modelThinkingLevels,
			TieredModelIDs:                               normCaps.tieredModelIDs,
			AICodeExperiences:                            aicode.Experiences,
			AICodeSurfaceConfig:                          aicode.SurfaceConfig,
			AICodeUserTier:                               aicode.UserTier,
			AICodeUserTierEndpoint:                       aicode.UserTierEndpoint,
			AICodeExperimentFlags:                        aicode.ExperimentFlags,
			AICodeFlagsLoaded:                            aicode.FlagsLoaded,
		})
	}
	return true
}

func cloneAntigravityThinkingGroups(groups map[string]map[string]int) map[string]map[string]int {
	if len(groups) == 0 {
		return nil
	}
	out := make(map[string]map[string]int, len(groups))
	for group, levels := range groups {
		out[group] = maps.Clone(levels)
	}
	return out
}

// ClearStaleRouteAntigravityModelEnumSnapshot deletes a managed credential's local snapshot
// if and only if an existing matching snapshot belongs to a different routeFingerprint than
// expectedRouteFingerprint. Returns true when a stale-route snapshot was cleared.
func (m *Manager) ClearStaleRouteAntigravityModelEnumSnapshot(ctx context.Context, auth *Auth, expectedRouteFingerprint string) bool {
	cleared, _ := m.ClearStaleRouteAntigravityModelEnumSnapshotWithStatus(ctx, auth, expectedRouteFingerprint, false)
	return cleared
}

func antigravityModelEnumClearAuthMatches(current, expected *Auth) bool {
	if current == nil || expected == nil || !validAntigravityModelEnumAuth(current) {
		return false
	}
	if current.RegistrationEpoch != expected.RegistrationEpoch {
		return false
	}
	if expected.Generation > 0 && current.Generation != expected.Generation {
		return false
	}
	if strings.TrimSpace(current.ProxyURL) != strings.TrimSpace(expected.ProxyURL) {
		return false
	}
	return antigravityLocalModelEnumScope(current) == antigravityLocalModelEnumScope(expected)
}

// ClearStaleRouteAntigravityModelEnumSnapshotWithStatus deletes a managed credential's local
// snapshot in KV and/or in-memory LRU when an existing matching snapshot belongs to a different
// routeFingerprint than expectedRouteFingerprint, or unconditionally (for the matching scope
// and registration) when forceInvalidate is true. Returns (cleared, err) where err is non-nil
// if acquiring the auth lock, context cancellation, or a KV client/read/delete error prevented
// confirming or completing KV snapshot removal.
func (m *Manager) ClearStaleRouteAntigravityModelEnumSnapshotWithStatus(ctx context.Context, auth *Auth, expectedRouteFingerprint string, forceInvalidate bool) (bool, error) {
	cleared, _, err := m.ClearStaleRouteAntigravityModelEnumSnapshotIfCurrent(ctx, auth, expectedRouteFingerprint, forceInvalidate, nil)
	return cleared, err
}

// ClearStaleRouteAntigravityModelEnumSnapshotIfCurrent behaves like
// ClearStaleRouteAntigravityModelEnumSnapshotWithStatus while re-validating the live
// managed auth (registration epoch, generation, proxy URL, scope) under the auth mutation
// lock and again inside the per-key KV/LRU lock. When guardDelete is non-nil, it validates
// route currency (with deleteFn == nil for pre-checks) and wraps the local KV/LRU delete
// execution so callers can hold locks (such as a Service config read lock) continuously
// across route verification and deletion. deleteFn reports deletedPublished=true only when
// the active publishing backend's snapshot was actually deleted (KV when KV is active, or
// in-memory LRU when memory-only) and never calls Manager.GetByID or acquires m.mu so
// callers may safely hold cfgMu.RLock inside guardDelete without inverting m.mu -> cfgMu.RLock.
// Lock order: authMutationLock -> lockAntigravityModelEnumKey -> m.mu (released) -> guardDelete -> KV/LRU.
// Returns superseded=true without touching KV or LRU when the auth or active route has moved on.
func (m *Manager) ClearStaleRouteAntigravityModelEnumSnapshotIfCurrent(ctx context.Context, auth *Auth, expectedRouteFingerprint string, forceInvalidate bool, guardDelete func(current *Auth, deleteFn func() (deletedPublished bool, err error)) (superseded bool, err error)) (bool, bool, error) {
	if !validAntigravityModelEnumAuth(auth) || home.Current() != nil || auth.Attributes[AntigravityModelEnumHomeScopeAttribute] != "" {
		return false, false, nil
	}
	releaseMutation, errMutation := m.lockAuthMutationContext(ctx, auth.ID)
	if errMutation != nil {
		return false, false, errMutation
	}
	defer releaseMutation()
	revalidate := func() (*Auth, bool) {
		current, exists := m.GetByID(auth.ID)
		if !exists || !antigravityModelEnumClearAuthMatches(current, auth) {
			return nil, false
		}
		return current, true
	}
	current, ok := revalidate()
	if !ok {
		return false, true, nil
	}
	if guardDelete != nil {
		superseded, errGuard := guardDelete(current, nil)
		if superseded {
			return false, true, nil
		}
		if errGuard != nil {
			return false, false, errGuard
		}
	}
	return clearStaleRouteAntigravityModelEnumSnapshot(ctx, current, expectedRouteFingerprint, forceInvalidate, revalidate, guardDelete)
}

// ClearStaleRouteAntigravityModelEnumSnapshot deletes the local snapshot in KV and/or in-memory LRU
// when an existing matching snapshot belongs to a different routeFingerprint than expectedRouteFingerprint.
// Returns true when a stale-route snapshot was deleted; same-route or missing snapshots are untouched.
func ClearStaleRouteAntigravityModelEnumSnapshot(ctx context.Context, auth *Auth, expectedRouteFingerprint string) bool {
	cleared, _ := ClearStaleRouteAntigravityModelEnumSnapshotWithStatus(ctx, auth, expectedRouteFingerprint, false)
	return cleared
}

// ClearStaleRouteAntigravityModelEnumSnapshotWithStatus deletes the local snapshot in KV and/or
// in-memory LRU when an existing matching snapshot belongs to a different routeFingerprint than
// expectedRouteFingerprint, or unconditionally (for the matching scope and registration) when
// forceInvalidate is true. Returns (cleared, err) where err is non-nil when context cancellation
// or a KV client/read/delete error prevented confirming or completing KV snapshot removal.
func ClearStaleRouteAntigravityModelEnumSnapshotWithStatus(ctx context.Context, auth *Auth, expectedRouteFingerprint string, forceInvalidate bool) (bool, error) {
	cleared, _, err := clearStaleRouteAntigravityModelEnumSnapshot(ctx, auth, expectedRouteFingerprint, forceInvalidate, nil, nil)
	return cleared, err
}

func clearStaleRouteAntigravityModelEnumSnapshot(ctx context.Context, auth *Auth, expectedRouteFingerprint string, forceInvalidate bool, revalidate func() (*Auth, bool), guardDelete func(current *Auth, deleteFn func() (deletedPublished bool, err error)) (superseded bool, err error)) (bool, bool, error) {
	expectedRouteFingerprint = strings.TrimSpace(expectedRouteFingerprint)
	if (!forceInvalidate && expectedRouteFingerprint == "") || !validAntigravityModelEnumAuth(auth) || home.Current() != nil || auth.Attributes[AntigravityModelEnumHomeScopeAttribute] != "" {
		return false, false, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return false, false, ctx.Err()
	}
	key := antigravityModelEnumLocalKey + kvstore.HashKeyPart(auth.ID)
	unlockKey := lockAntigravityModelEnumKey(key)
	defer unlockKey()
	// Re-validate inside the per-key lock immediately before touching KV or LRU so a
	// concurrent switch back to another proxy/route or newer generation cannot lose its
	// valid snapshot to a delayed stale-route clear.
	target := auth
	if revalidate != nil {
		current, ok := revalidate()
		if !ok || current == nil {
			return false, true, nil
		}
		target = current
	}
	if guardDelete != nil {
		superseded, errGuard := guardDelete(target, nil)
		if superseded {
			return false, true, nil
		}
		if errGuard != nil {
			return false, false, errGuard
		}
	}
	scope := antigravityLocalModelEnumScope(target)
	legacyScope := antigravityLegacyLocalModelEnumScope(target)
	var kvErr error
	needKVDel := false
	client, active, errClient := kvstore.CurrentKVClient()
	if errClient != nil {
		kvErr = errClient
	} else if active && client != nil {
		snapshot, errRead := readAntigravityModelEnumDoc(ctx, client, key)
		if errRead != nil {
			kvErr = errRead
		} else if antigravityModelEnumDocMatches(snapshot, scope, legacyScope, target.antigravityEnumRegistration) {
			storedRouteFP := strings.TrimSpace(snapshot.Get("routeFingerprint").Str)
			if forceInvalidate || (storedRouteFP != "" && storedRouteFP != expectedRouteFingerprint) {
				needKVDel = true
			}
		}
	}
	needLRUDel := false
	if entry, found := antigravityModelEnums.Get(key); found {
		if snapshot := entry.Load(); snapshot.matches(scope, target.antigravityEnumRegistration) {
			if forceInvalidate || (snapshot.RouteFingerprint != "" && snapshot.RouteFingerprint != expectedRouteFingerprint) {
				needLRUDel = true
			}
		}
	}
	if !needKVDel && !needLRUDel {
		return false, false, kvErr
	}
	// Re-validate managed auth currency immediately before entering guardDelete,
	// never inside deleteFn: guardDelete may hold Service.cfgMu.RLock and calling
	// Manager.GetByID inside deleteFn would invert the mgr.mu -> cfgMu.RLock order.
	if revalidate != nil {
		current, ok := revalidate()
		if !ok || current == nil {
			return false, true, nil
		}
		target = current
	}
	cleared := false
	deleteFn := func() (bool, error) {
		var delErr error
		deletedKV := false
		deletedLRU := false
		if needKVDel {
			if _, errDel := client.KVDel(ctx, key); errDel != nil {
				delErr = errDel
			} else {
				deletedKV = true
				cleared = true
			}
		}
		if needLRUDel {
			if entry, found := antigravityModelEnums.Get(key); found {
				if snapshot := entry.Load(); snapshot.matches(scope, target.antigravityEnumRegistration) {
					if forceInvalidate || (snapshot.RouteFingerprint != "" && snapshot.RouteFingerprint != expectedRouteFingerprint) {
						entry.Store(nil)
						antigravityModelEnums.Delete(key)
						deletedLRU = true
						cleared = true
					}
				}
			}
		}
		deletedPublished := deletedLRU
		if active {
			deletedPublished = deletedKV
		}
		return deletedPublished, delErr
	}
	if guardDelete != nil {
		superseded, errGuard := guardDelete(target, deleteFn)
		if superseded {
			return false, true, nil
		}
		if errGuard != nil {
			kvErr = errGuard
		}
		return cleared, false, kvErr
	}
	if _, errDel := deleteFn(); errDel != nil {
		kvErr = errDel
	}
	return cleared, false, kvErr
}

// LookupAntigravityAICodeSnapshot returns the persisted v1alpha AICode control-plane metadata
// for a managed credential while its registration and scope match.
func (m *Manager) LookupAntigravityAICodeSnapshot(ctx context.Context, auth *Auth) (AntigravityAICodeCatalogMetadata, bool) {
	if auth == nil {
		return AntigravityAICodeCatalogMetadata{}, false
	}
	target := auth
	if m != nil && auth.ID != "" && auth.Attributes[AntigravityModelEnumHomeScopeAttribute] == "" {
		current, exists := m.GetByID(auth.ID)
		if !exists || !validAntigravityModelEnumAuth(current) {
			return AntigravityAICodeCatalogMetadata{}, false
		}
		if auth.RegistrationEpoch != 0 && current.RegistrationEpoch != auth.RegistrationEpoch {
			return AntigravityAICodeCatalogMetadata{}, false
		}
		if antigravityLocalModelEnumScope(current) != antigravityLocalModelEnumScope(auth) {
			return AntigravityAICodeCatalogMetadata{}, false
		}
		target = current
	}
	return LookupAntigravityAICodeSnapshot(ctx, target)
}

// LookupAntigravityAICodeSnapshot reads credential-level v1alpha AICode control-plane metadata
// from the current KV or standalone in-memory snapshot without needing a model ID.
func LookupAntigravityAICodeSnapshot(ctx context.Context, auth *Auth) (AntigravityAICodeCatalogMetadata, bool) {
	key, scope, legacyScope, registration, homeScope, ok := antigravityModelEnumSnapshotLocation(auth)
	if !ok {
		return AntigravityAICodeCatalogMetadata{}, false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	client, active, errClient := kvstore.CurrentKVClient()
	if active {
		if errClient != nil {
			return AntigravityAICodeCatalogMetadata{}, false
		}
		snapshot, errRead := readAntigravityModelEnumDoc(ctx, client, key)
		if errRead != nil || !antigravityModelEnumDocMatches(snapshot, scope, legacyScope, registration) {
			return AntigravityAICodeCatalogMetadata{}, false
		}
		return parseAntigravityAICodeMetadataFromResult(snapshot), true
	}
	if homeScope != "" {
		return AntigravityAICodeCatalogMetadata{}, false
	}
	entry, found := antigravityModelEnums.Get(key)
	if !found {
		return AntigravityAICodeCatalogMetadata{}, false
	}
	snapshot := entry.Load()
	if !snapshot.matches(scope, registration) {
		return AntigravityAICodeCatalogMetadata{}, false
	}
	return snapshot.aicodeMetadata(), true
}

// LookupAntigravityModelCapabilities returns the persisted per-model capability
// hints (midConversationDeveloperInstructionsModelIds and modelThinkingLevels)
// for a managed credential while its registration and scope match.
func (m *Manager) LookupAntigravityModelCapabilities(ctx context.Context, auth *Auth) (AntigravityModelCatalogCapabilities, bool) {
	if auth == nil {
		return AntigravityModelCatalogCapabilities{}, false
	}
	target := auth
	if m != nil && auth.ID != "" && auth.Attributes[AntigravityModelEnumHomeScopeAttribute] == "" {
		current, exists := m.GetByID(auth.ID)
		if !exists || !validAntigravityModelEnumAuth(current) {
			return AntigravityModelCatalogCapabilities{}, false
		}
		if auth.RegistrationEpoch != 0 && current.RegistrationEpoch != auth.RegistrationEpoch {
			return AntigravityModelCatalogCapabilities{}, false
		}
		if antigravityLocalModelEnumScope(current) != antigravityLocalModelEnumScope(auth) {
			return AntigravityModelCatalogCapabilities{}, false
		}
		target = current
	}
	return LookupAntigravityModelCapabilities(ctx, target)
}

// LookupAntigravityModelCapabilities reads per-model capability hints
// (midConversationDeveloperInstructionsModelIds and modelThinkingLevels) from
// the current Home/local KV or standalone in-memory snapshot.
func LookupAntigravityModelCapabilities(ctx context.Context, auth *Auth) (AntigravityModelCatalogCapabilities, bool) {
	key, scope, legacyScope, registration, homeScope, ok := antigravityModelEnumSnapshotLocation(auth)
	if !ok {
		return AntigravityModelCatalogCapabilities{}, false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	client, active, errClient := kvstore.CurrentKVClient()
	if active {
		if errClient != nil {
			return AntigravityModelCatalogCapabilities{}, false
		}
		snapshot, errRead := readAntigravityModelEnumDoc(ctx, client, key)
		if errRead != nil || !antigravityModelEnumDocMatches(snapshot, scope, legacyScope, registration) {
			return AntigravityModelCatalogCapabilities{}, false
		}
		return parseAntigravityModelCatalogCapabilitiesFromResult(snapshot), true
	}
	if homeScope != "" {
		return AntigravityModelCatalogCapabilities{}, false
	}
	entry, found := antigravityModelEnums.Get(key)
	if !found {
		return AntigravityModelCatalogCapabilities{}, false
	}
	snapshot := entry.Load()
	if !snapshot.matches(scope, registration) {
		return AntigravityModelCatalogCapabilities{}, false
	}
	return snapshot.catalogCapabilities(), true
}

// AntigravityModelEnumSnapshotMissing reports a confirmed local snapshot miss.
// It is used when a persisted model catalog would otherwise suppress discovery.
func AntigravityModelEnumSnapshotMissing(ctx context.Context, auth *Auth) (bool, error) {
	if !validAntigravityModelEnumAuth(auth) || home.Current() != nil || auth.Attributes[AntigravityModelEnumHomeScopeAttribute] != "" {
		return false, nil
	}
	key := antigravityModelEnumLocalKey + kvstore.HashKeyPart(auth.ID)
	scope := antigravityLocalModelEnumScope(auth)
	legacyScope := antigravityLegacyLocalModelEnumScope(auth)
	client, active, errClient := kvstore.CurrentKVClient()
	if errClient != nil {
		return false, errClient
	}
	if !active {
		entry, found := antigravityModelEnums.Get(key)
		if !found {
			return true, nil
		}
		return !entry.Load().matches(scope, auth.antigravityEnumRegistration), nil
	}
	snapshot, errRead := readAntigravityModelEnumDoc(ctx, client, key)
	return errRead == nil && !antigravityModelEnumDocMatches(snapshot, scope, legacyScope, auth.antigravityEnumRegistration), errRead
}

// LookupAntigravityModelEnum returns a previously discovered enum for the exact
// upstream model ID. It never probes the upstream, and misses or unavailable KV
// are reported as unknown.
func LookupAntigravityModelEnum(ctx context.Context, auth *Auth, upstreamModelID string) (string, bool) {
	modelEnum := SelectAntigravityModel(ctx, auth, upstreamModelID, "", nil).Enum
	return modelEnum, modelEnum != ""
}

// AntigravityModelSelection holds an upstream model and its metadata for one attempt.
// A positive MaxOutputTokens indicates a match in the account's thinking groups.
type AntigravityModelSelection struct {
	ID                                           string
	Enum                                         string
	MaxOutputTokens                              int
	BareGeminiResolved                           bool
	WebSearch                                    bool
	WebSearchExplicit                            bool
	AdaptiveThinking                             bool
	ThoughtCirculation                           bool
	DeferredToolLoading                          bool
	MidConversationDeveloperInstructions         bool
	ModelThinkingLevel                           string
	AdaptiveThinkingModelIDs                     map[string]struct{}
	ThoughtCirculationModelIDs                   map[string]struct{}
	DeferredToolLoadingModelIDs                  map[string]struct{}
	MidConversationDeveloperInstructionsModelIDs map[string]struct{}
	ModelThinkingLevels                          map[string]string
	TieredModelIDs                               *AntigravityTieredModelConfig
	AICodeExperience                             string
	AICodeSurfaceConfig                          *AntigravityAICodeSurfaceConfig
	AICodeUserTier                               string
	AICodeExperimentFlags                        map[string]bool
	AICodeJetskiEnabled                          bool
	AICodeTrafficMigrationEnabled                bool
	AICodePreprodEnabled                         bool
	AICodeFlagsLoaded                            bool
}

func (selection *AntigravityModelSelection) applyCatalogCapabilities(caps AntigravityModelCatalogCapabilities) {
	if selection == nil {
		return
	}
	selection.AdaptiveThinkingModelIDs = maps.Clone(caps.AdaptiveThinkingModelIDs)
	selection.ThoughtCirculationModelIDs = maps.Clone(caps.ThoughtCirculationModelIDs)
	selection.DeferredToolLoadingModelIDs = maps.Clone(caps.DeferredToolLoadingModelIDs)
	selection.MidConversationDeveloperInstructionsModelIDs = maps.Clone(caps.MidConversationDeveloperInstructionsModelIDs)
	selection.ModelThinkingLevels = maps.Clone(caps.ModelThinkingLevels)
	selection.TieredModelIDs = caps.TieredModelIDs.Clone()
	selection.AdaptiveThinking = false
	selection.ThoughtCirculation = false
	selection.DeferredToolLoading = false
	selection.MidConversationDeveloperInstructions = false
	selection.ModelThinkingLevel = ""
	if caps.IsEmpty() {
		return
	}
	candidates := make([]string, 0, 4)
	if normID := strings.ToLower(strings.TrimSpace(selection.ID)); normID != "" {
		candidates = append(candidates, normID)
		if stripped := strings.TrimPrefix(normID, "models/"); stripped != normID && stripped != "" {
			candidates = append(candidates, stripped)
		} else {
			candidates = append(candidates, "models/"+normID)
		}
	}
	if normEnum := strings.ToLower(strings.TrimSpace(selection.Enum)); normEnum != "" {
		candidates = append(candidates, normEnum)
	}
	for _, candidate := range candidates {
		if !selection.AdaptiveThinking {
			if _, ok := caps.AdaptiveThinkingModelIDs[candidate]; ok {
				selection.AdaptiveThinking = true
			}
		}
		if !selection.ThoughtCirculation {
			if _, ok := caps.ThoughtCirculationModelIDs[candidate]; ok {
				selection.ThoughtCirculation = true
			}
		}
		if !selection.DeferredToolLoading {
			if _, ok := caps.DeferredToolLoadingModelIDs[candidate]; ok {
				selection.DeferredToolLoading = true
			}
		}
		if !selection.MidConversationDeveloperInstructions {
			if _, ok := caps.MidConversationDeveloperInstructionsModelIDs[candidate]; ok {
				selection.MidConversationDeveloperInstructions = true
			}
		}
		if selection.ModelThinkingLevel == "" {
			if level := strings.TrimSpace(caps.ModelThinkingLevels[candidate]); level != "" {
				selection.ModelThinkingLevel = strings.Clone(level)
			}
		}
	}
}

func (selection *AntigravityModelSelection) applyAICodeMetadata(meta AntigravityAICodeCatalogMetadata) {
	selection.AICodeSurfaceConfig = meta.SurfaceConfig.Clone()
	selection.AICodeUserTier = strings.Clone(meta.UserTier)
	if len(meta.ExperimentFlags) > 0 {
		selection.AICodeExperimentFlags = maps.Clone(meta.ExperimentFlags)
		selection.AICodeJetskiEnabled = selection.AICodeExperimentFlags[AntigravityAICodeFlagUseJetskiEndpoint]
		selection.AICodeTrafficMigrationEnabled = selection.AICodeExperimentFlags[AntigravityAICodeFlagEnableInferenceTrafficMigration]
		selection.AICodePreprodEnabled = selection.AICodeExperimentFlags[AntigravityAICodeFlagUsePreprodEndpoint]
	}
	selection.AICodeFlagsLoaded = meta.FlagsLoaded
}

func lookupAntigravityAICodeExperience(experiences map[string]string, modelID, modelEnum string) string {
	if len(experiences) == 0 {
		return ""
	}
	normID := strings.ToLower(strings.TrimSpace(modelID))
	if normID != "" {
		if exp := strings.TrimSpace(experiences[normID]); exp != "" {
			return strings.Clone(exp)
		}
		if stripped := strings.TrimPrefix(normID, "models/"); stripped != normID && stripped != "" {
			if exp := strings.TrimSpace(experiences[stripped]); exp != "" {
				return strings.Clone(exp)
			}
		} else if exp := strings.TrimSpace(experiences["models/"+normID]); exp != "" {
			return strings.Clone(exp)
		}
	}
	if normEnum := strings.ToLower(strings.TrimSpace(modelEnum)); normEnum != "" {
		if exp := strings.TrimSpace(experiences[normEnum]); exp != "" {
			return strings.Clone(exp)
		}
	}
	return ""
}

// SelectAntigravityModel resolves a thinking variant (or bare Gemini family ID
// to a concrete suffixed variant) and its enum from a single credential-scoped
// catalog snapshot. An unmatched non-family model keeps the original ID.
func SelectAntigravityModel(ctx context.Context, auth *Auth, upstreamModelID, level string, cfg *config.Config) AntigravityModelSelection {
	selection := AntigravityModelSelection{ID: upstreamModelID}
	if upstreamModelID == "" || len(upstreamModelID) > antigravityModelEnumMaxBytes {
		return selection
	}
	key, scope, legacyScope, registration, homeScope, ok := antigravityModelEnumSnapshotLocation(auth)
	if !ok {
		return selection
	}
	if ctx == nil {
		ctx = context.Background()
	}
	level = strings.ToLower(level)
	if !antigravitycatalog.ValidThinkingSuffix(level) {
		level = ""
	}
	excluded := AntigravityExcludedModels(auth, cfg)
	expectedRouteFP := ""
	if cfg != nil {
		expectedRouteFP = AntigravitySnapshotRouteFingerprint(auth, cfg)
	}
	matchedSnapshot := false
	canReadPersisted := true
	suppressedBefore := homeScope == "" && isAntigravityAICodeMetadataSuppressedForAuth(auth)
	client, active, errClient := kvstore.CurrentKVClient()
	if active {
		canReadPersisted = false
		if errClient == nil {
			snapshot, errRead := readAntigravityModelEnumDoc(ctx, client, key)
			matchedSnapshot = errRead == nil && antigravityModelEnumDocMatches(snapshot, scope, legacyScope, registration)
			canReadPersisted = errRead == nil && !matchedSnapshot
			if matchedSnapshot {
				var aicodeMeta AntigravityAICodeCatalogMetadata
				if !suppressedBefore && (homeScope != "" || !isAntigravityAICodeMetadataSuppressedForAuth(auth)) {
					aicodeMeta = parseAntigravityAICodeMetadataFromResult(snapshot)
					if expectedRouteFP != "" && aicodeMeta.RouteFingerprint != "" && aicodeMeta.RouteFingerprint != expectedRouteFP {
						aicodeMeta = AntigravityAICodeCatalogMetadata{}
					}
				}
				selection.applyAICodeMetadata(aicodeMeta)
				models := snapshot.Get("models")
				lookupEnum := func(id string) string {
					if item := models.Get(ojson.Escape(id)); item.Type == ojson.String && validAntigravityModelEnum(item.Str) {
						return strings.Clone(item.Str)
					}
					return ""
				}
				selection.applyDeprecatedRerouteFromResult(snapshot.Get("deprecatedReroutes"), snapshot.Get("deprecatedEnums"), excluded, lookupEnum)
				if selection.Enum == "" {
					selection.Enum = lookupEnum(selection.ID)
				}
				groups := snapshot.Get("thinkingGroups")
				var lookupGroupLimit func(group, level string) (int, bool)
				if groups.IsObject() {
					lookupGroupLimit = func(group, level string) (int, bool) {
						levels := groups.Get(ojson.Escape(group))
						if !levels.IsObject() {
							return -1, false
						}
						value := levels.Get(ojson.Escape(level))
						if value.Type == ojson.Number {
							if limit, errLimit := strconv.Atoi(value.Raw); errLimit == nil && limit >= 0 {
								return limit, true
							}
						}
						return -1, true
					}
				}
				caps := parseAntigravityModelCatalogCapabilitiesFromResult(snapshot)
				hasModel := func(id string) bool {
					if lookupEnum(id) != "" {
						return true
					}
					if len(caps.CatalogModelIDs) == 0 {
						return false
					}
					_, okCatalog := caps.CatalogModelIDs[strings.ToLower(strings.TrimSpace(id))]
					return okCatalog
				}
				var matchedGroup string
				if level != "" && lookupGroupLimit != nil {
					matchedGroup = selection.selectThinkingVariant(level, excluded, lookupEnum, lookupGroupLimit)
				}
				if selection.Enum == "" && !hasModel(selection.ID) {
					if group := selection.selectBareGeminiFamilyVariant(level, excluded, lookupEnum, hasModel, lookupGroupLimit); group != "" {
						matchedGroup = group
					}
				}
				if selection.Enum == "" && lookupEnum(selection.ID) == "" && !antigravitycatalog.IsBareGeminiFamilyID(selection.ID) {
					if parsedLevels := parseAntigravityThinkingGroupLevelsFromResult(groups, selection.ID); len(parsedLevels) > 0 {
						if group := selection.selectDefaultThinkingVariant(excluded, lookupEnum, parsedLevels); group != "" {
							matchedGroup = group
						}
					}
				}
				if explicit, ok := lookupExplicitAntigravityThinkingWebSearchFromResult(snapshot.Get("thinkingWebSearch"), selection.ID); ok {
					selection.WebSearch = explicit
					selection.WebSearchExplicit = true
				} else if matchedGroup != "" && selection.MaxOutputTokens > 0 {
					selection.WebSearch = resolveAntigravityStaticThinkingWebSearchFromResult(matchedGroup, selection.ID, groups.Get(ojson.Escape(matchedGroup)))
				} else if selection.ID != upstreamModelID {
					if group, levels := findAntigravityThinkingGroupFromResult(groups, selection.ID); group != "" {
						selection.WebSearch = resolveAntigravityStaticThinkingWebSearchFromResult(group, selection.ID, levels)
					} else {
						selection.WebSearch = registry.AntigravityStaticModelOrVariantSupportsWebSearch(selection.ID)
					}
				}
				selection.AICodeExperience = lookupAntigravityAICodeExperience(aicodeMeta.Experiences, selection.ID, selection.Enum)
				selection.applyCatalogCapabilities(caps)
			}
		}
	} else if homeScope == "" {
		if entry, found := antigravityModelEnums.Get(key); found {
			if snapshot := entry.Load(); snapshot.matches(scope, registration) {
				matchedSnapshot = true
				var aicodeMeta AntigravityAICodeCatalogMetadata
				if !suppressedBefore && !isAntigravityAICodeMetadataSuppressedForAuth(auth) {
					aicodeMeta = snapshot.aicodeMetadata()
					if expectedRouteFP != "" && aicodeMeta.RouteFingerprint != "" && aicodeMeta.RouteFingerprint != expectedRouteFP {
						aicodeMeta = AntigravityAICodeCatalogMetadata{}
					}
				}
				selection.applyAICodeMetadata(aicodeMeta)
				lookupEnum := func(id string) string {
					if value := snapshot.Models[id]; validAntigravityModelEnum(value) {
						return value
					}
					return ""
				}
				selection.applyDeprecatedReroute(snapshot.DeprecatedReroutes, snapshot.DeprecatedEnums, excluded, lookupEnum)
				if selection.Enum == "" {
					selection.Enum = lookupEnum(selection.ID)
				}
				var lookupGroupLimit func(group, level string) (int, bool)
				if len(snapshot.ThinkingGroups) > 0 {
					lookupGroupLimit = func(group, level string) (int, bool) {
						levels, isGroup := snapshot.ThinkingGroups[group]
						if limit, listed := levels[level]; listed && limit >= 0 {
							return limit, true
						}
						return -1, isGroup
					}
				}
				caps := snapshot.catalogCapabilities()
				hasModel := func(id string) bool {
					if lookupEnum(id) != "" {
						return true
					}
					if len(caps.CatalogModelIDs) == 0 {
						return false
					}
					_, okCatalog := caps.CatalogModelIDs[strings.ToLower(strings.TrimSpace(id))]
					return okCatalog
				}
				var matchedGroup string
				if level != "" && lookupGroupLimit != nil {
					matchedGroup = selection.selectThinkingVariant(level, excluded, lookupEnum, lookupGroupLimit)
				}
				if selection.Enum == "" && !hasModel(selection.ID) {
					if group := selection.selectBareGeminiFamilyVariant(level, excluded, lookupEnum, hasModel, lookupGroupLimit); group != "" {
						matchedGroup = group
					}
				}
				if selection.Enum == "" && lookupEnum(selection.ID) == "" && !antigravitycatalog.IsBareGeminiFamilyID(selection.ID) {
					if groupLevels, ok := snapshot.ThinkingGroups[selection.ID]; ok {
						if group := selection.selectDefaultThinkingVariant(excluded, lookupEnum, groupLevels); group != "" {
							matchedGroup = group
						}
					}
				}
				if explicit, ok := snapshot.ThinkingWebSearch[selection.ID]; ok {
					selection.WebSearch = explicit
					selection.WebSearchExplicit = true
				} else if matchedGroup != "" && selection.MaxOutputTokens > 0 {
					selection.WebSearch = resolveAntigravityStaticThinkingWebSearchFromMap(matchedGroup, selection.ID, snapshot.ThinkingGroups[matchedGroup])
				} else if selection.ID != upstreamModelID {
					if group, levels := findAntigravityThinkingGroupFromMap(snapshot.ThinkingGroups, selection.ID); group != "" {
						selection.WebSearch = resolveAntigravityStaticThinkingWebSearchFromMap(group, selection.ID, levels)
					} else {
						selection.WebSearch = registry.AntigravityStaticModelOrVariantSupportsWebSearch(selection.ID)
					}
				}
				selection.AICodeExperience = lookupAntigravityAICodeExperience(aicodeMeta.Experiences, selection.ID, selection.Enum)
				selection.applyCatalogCapabilities(caps)
			}
		}
	}
	if !matchedSnapshot && canReadPersisted && homeScope == "" && home.Current() == nil && !suppressedBefore && !isAntigravityAICodeMetadataSuppressedForAuth(auth) && ctx.Err() == nil {
		if doc, aicodeEndpoint, ok := matchedPersistedAntigravityCatalog(auth, cfg); ok {
			models := parseAntigravityModelIDSetFromResult(doc, "model_ids", "")
			unavailable := parseAntigravityModelIDSetFromResult(doc, "unavailable_model_ids", "unavailableModelIds")
			selection.applyDeprecatedRerouteFromResult(doc.Get("deprecated_model_reroutes"), doc.Get("deprecated_model_enums"), excluded, func(id string) string { return "" })
			normSelectionID := strings.ToLower(strings.TrimSpace(selection.ID))
			if _, allowed := models[normSelectionID]; !allowed {
				if _, blocked := unavailable[normSelectionID]; blocked {
					return AntigravityModelSelection{ID: upstreamModelID}
				}
				resolved := false
				if resolvedID, okResolved := resolveBareGeminiFamilyFromModelSet(selection.ID, level, models, unavailable, excluded); okResolved {
					selection.ID = resolvedID
					selection.BareGeminiResolved = true
					resolved = true
				} else if groups := doc.Get("thinking_groups"); groups.IsObject() && !antigravitycatalog.IsBareGeminiFamilyID(selection.ID) {
					if parsedLevels := parseAntigravityThinkingGroupLevelsFromResult(groups, normSelectionID); len(parsedLevels) > 0 {
						lookupEnum := func(id string) string {
							normID := strings.ToLower(strings.TrimSpace(id))
							if _, blocked := unavailable[normID]; blocked {
								return ""
							}
							if _, ok := models[normID]; ok {
								return id
							}
							return ""
						}
						if level != "" {
							target := selection.ID + "-" + level
							if lookupEnum(target) != "" && !AntigravityModelExcluded(target, excluded) {
								selection.ID = target
								if limit, okLimit := parsedLevels[level]; okLimit {
									selection.MaxOutputTokens = limit
								}
								resolved = true
							}
						}
						if !resolved && selection.selectDefaultThinkingVariant(excluded, lookupEnum, parsedLevels) != "" {
							selection.Enum = ""
							resolved = true
						}
					}
				}
				if !resolved {
					selection = AntigravityModelSelection{ID: upstreamModelID}
					return selection
				}
			}
			if AntigravityModelExcluded(selection.ID, excluded) {
				return AntigravityModelSelection{ID: upstreamModelID}
			}
			normSelected := strings.ToLower(strings.TrimSpace(selection.ID))
			persistedThinkingWS := doc.Get("thinking_web_search")
			resolvedPersistedWS := false
			if explicit, ok := lookupExplicitAntigravityThinkingWebSearchFromResult(persistedThinkingWS, normSelected); ok {
				resolvedPersistedWS = true
				selection.WebSearch = explicit
				selection.WebSearchExplicit = true
			}
			if !resolvedPersistedWS && selection.ID != upstreamModelID {
				persistedWS := parseAntigravityModelIDSetFromResult(doc, "web_search_model_ids", "")
				if _, hasPersistedWS := persistedWS[normSelected]; hasPersistedWS {
					selection.WebSearch = true
				} else {
					selection.WebSearch = registry.AntigravityStaticModelOrVariantSupportsWebSearch(selection.ID)
				}
			}
			if aicodeEndpoint != "" && doc.Get("aicode_catalog_endpoint").Str == AntigravityAICodeEndpointFingerprint(aicodeEndpoint) {
				meta := parseAntigravityAICodeMetadataFromResult(doc)
				if meta.UserTierEndpoint != AntigravityAICodeEndpointFingerprint(aicodeEndpoint) {
					meta.UserTier, meta.UserTierEndpoint = "", ""
				}
				selection.applyAICodeMetadata(meta)
				selection.AICodeExperience = lookupAntigravityAICodeExperience(meta.Experiences, selection.ID, selection.Enum)
			}
			selection.applyCatalogCapabilities(parseAntigravityModelCatalogCapabilitiesFromResult(doc))
		}
	}
	return selection
}

func antigravityModelIDSetFromSlice(ids []string) map[string]struct{} {
	if len(ids) == 0 {
		return nil
	}
	out := make(map[string]struct{}, len(ids))
	for _, rawID := range ids {
		normID := strings.ToLower(strings.TrimSpace(rawID))
		if normID != "" && len(normID) <= antigravityModelEnumMaxBytes {
			out[strings.Clone(normID)] = struct{}{}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func (snapshot *antigravityModelEnumSnapshot) catalogCapabilities() AntigravityModelCatalogCapabilities {
	if snapshot == nil {
		return AntigravityModelCatalogCapabilities{}
	}
	return AntigravityModelCatalogCapabilities{
		CatalogModelIDs:                              antigravityModelIDSetFromSlice(snapshot.CatalogModelIDs),
		AdaptiveThinkingModelIDs:                     antigravityModelIDSetFromSlice(snapshot.AdaptiveThinkingModelIDs),
		ThoughtCirculationModelIDs:                   antigravityModelIDSetFromSlice(snapshot.ThoughtCirculationModelIDs),
		DeferredToolLoadingModelIDs:                  antigravityModelIDSetFromSlice(snapshot.DeferredToolLoadingModelIDs),
		MidConversationDeveloperInstructionsModelIDs: antigravityModelIDSetFromSlice(snapshot.MidConversationDeveloperInstructionsModelIDs),
		ModelThinkingLevels:                          maps.Clone(snapshot.ModelThinkingLevels),
		TieredModelIDs:                               snapshot.TieredModelIDs.Clone(),
	}
}

func parseAntigravityModelIDSetFromResult(snapshot ojson.Result, camelKey, snakeKey string) map[string]struct{} {
	res := snapshot.Get(camelKey)
	if !res.Exists() && snakeKey != "" {
		res = snapshot.Get(snakeKey)
	}
	var out map[string]struct{}
	if res.IsArray() {
		res.ForEach(func(_, v ojson.Result) bool {
			if v.Type == ojson.String {
				normID := strings.ToLower(strings.TrimSpace(v.Str))
				if normID != "" && len(normID) <= antigravityModelEnumMaxBytes {
					if out == nil {
						out = make(map[string]struct{})
					}
					out[strings.Clone(normID)] = struct{}{}
				}
			}
			return true
		})
	} else if res.IsObject() {
		res.ForEach(func(k, v ojson.Result) bool {
			if v.Type == ojson.True {
				normID := strings.ToLower(strings.TrimSpace(k.Str))
				if normID != "" && len(normID) <= antigravityModelEnumMaxBytes {
					if out == nil {
						out = make(map[string]struct{})
					}
					out[strings.Clone(normID)] = struct{}{}
				}
			}
			return true
		})
	}
	return out
}

func parseAntigravityTieredModelConfigFromResult(snapshot ojson.Result) *AntigravityTieredModelConfig {
	tieredRes := snapshot.Get("tieredModelIds")
	if !tieredRes.Exists() {
		tieredRes = snapshot.Get("tiered_model_ids")
	}
	if !tieredRes.IsObject() {
		return nil
	}
	parseSlice := func(camelKey, snakeKey string) []string {
		arr := tieredRes.Get(camelKey)
		if !arr.Exists() && snakeKey != "" {
			arr = tieredRes.Get(snakeKey)
		}
		if !arr.IsArray() {
			return nil
		}
		var raw []string
		arr.ForEach(func(_, v ojson.Result) bool {
			if v.Type == ojson.String {
				raw = append(raw, v.Str)
			}
			return true
		})
		return normalizeAntigravityTieredModelSlice(raw)
	}
	cfg := &AntigravityTieredModelConfig{
		FlashLite: parseSlice("flashLite", "flash_lite"),
		Flash:     parseSlice("flash", ""),
		Pro:       parseSlice("pro", ""),
	}
	if cfg.IsEmpty() {
		return nil
	}
	return cfg
}

func parseAntigravityModelCatalogCapabilitiesFromResult(snapshot ojson.Result) AntigravityModelCatalogCapabilities {
	catalogModelIDs := parseAntigravityModelIDSetFromResult(snapshot, "catalogModelIds", "catalog_model_ids")
	adaptive := parseAntigravityModelIDSetFromResult(snapshot, "adaptiveThinkingModelIds", "adaptive_thinking_model_ids")
	thoughtCirc := parseAntigravityModelIDSetFromResult(snapshot, "thoughtCirculationModelIds", "thought_circulation_model_ids")
	deferredTool := parseAntigravityModelIDSetFromResult(snapshot, "deferredToolLoadingModelIds", "deferred_tool_loading_model_ids")
	midConv := parseAntigravityModelIDSetFromResult(snapshot, "midConversationDeveloperInstructionsModelIds", "mid_conversation_developer_instructions_model_ids")
	tiered := parseAntigravityTieredModelConfigFromResult(snapshot)

	var thinkingLevels map[string]string
	levelsRes := snapshot.Get("modelThinkingLevels")
	if !levelsRes.Exists() {
		levelsRes = snapshot.Get("model_thinking_levels")
	}
	if levelsRes.IsObject() {
		levelsRes.ForEach(func(k, v ojson.Result) bool {
			normID := strings.ToLower(strings.TrimSpace(k.Str))
			if normID == "" || len(normID) > antigravityModelEnumMaxBytes {
				return true
			}
			var level string
			switch v.Type {
			case ojson.String:
				level = antigravitycatalog.NormalizeThinkingLevelString(v.Str)
			case ojson.Number:
				if num, okInt := antigravity.ParseExactJSONInt64(v); okInt {
					level = antigravitycatalog.NormalizeThinkingLevelInt(num)
				}
			}
			if level != "" {
				if thinkingLevels == nil {
					thinkingLevels = make(map[string]string)
				}
				thinkingLevels[strings.Clone(normID)] = level
			}
			return true
		})
	}

	return AntigravityModelCatalogCapabilities{
		CatalogModelIDs:                              catalogModelIDs,
		AdaptiveThinkingModelIDs:                     adaptive,
		ThoughtCirculationModelIDs:                   thoughtCirc,
		DeferredToolLoadingModelIDs:                  deferredTool,
		MidConversationDeveloperInstructionsModelIDs: midConv,
		ModelThinkingLevels:                          thinkingLevels,
		TieredModelIDs:                               tiered,
	}
}

func (snapshot *antigravityModelEnumSnapshot) aicodeMetadata() AntigravityAICodeCatalogMetadata {
	if snapshot == nil {
		return AntigravityAICodeCatalogMetadata{}
	}
	return AntigravityAICodeCatalogMetadata{
		Experiences:      maps.Clone(snapshot.AICodeExperiences),
		SurfaceConfig:    snapshot.AICodeSurfaceConfig.Clone(),
		UserTier:         strings.Clone(snapshot.AICodeUserTier),
		UserTierEndpoint: strings.Clone(snapshot.AICodeUserTierEndpoint),
		ExperimentFlags:  maps.Clone(snapshot.AICodeExperimentFlags),
		FlagsLoaded:      snapshot.AICodeFlagsLoaded,
		RouteFingerprint: strings.Clone(snapshot.RouteFingerprint),
	}
}

func parseAntigravityAICodeMetadataFromResult(snapshot ojson.Result) AntigravityAICodeCatalogMetadata {
	field := func(camel, snake string) ojson.Result {
		if v := snapshot.Get(camel); v.Exists() {
			return v
		}
		return snapshot.Get(snake)
	}
	var experiences map[string]string
	if expRes := field("aicodeExperiences", "aicode_experiences"); expRes.IsObject() {
		expRes.ForEach(func(k, v ojson.Result) bool {
			if v.Type == ojson.String {
				normKey := strings.ToLower(strings.TrimSpace(k.Str))
				val := strings.TrimSpace(v.Str)
				if normKey != "" && len(normKey) <= antigravityModelEnumMaxBytes && val != "" && len(val) <= antigravityModelEnumMaxBytes {
					if experiences == nil {
						experiences = make(map[string]string)
					}
					experiences[strings.Clone(normKey)] = strings.Clone(val)
				}
			}
			return true
		})
	}
	var userTier string
	if tierRes := field("aicodeUserTier", "aicode_user_tier"); tierRes.Type == ojson.String {
		userTier = strings.Clone(strings.TrimSpace(tierRes.Str))
	}
	var userTierEndpoint string
	if userTier != "" {
		if epRes := field("aicodeUserTierEndpoint", "aicode_user_tier_endpoint"); epRes.Type == ojson.String {
			trimmedEP := strings.TrimRight(strings.TrimSpace(epRes.Str), "/")
			if trimmedEP != "" && len(trimmedEP) <= antigravityModelEnumMaxURLBytes {
				userTierEndpoint = AntigravityAICodeEndpointFingerprint(trimmedEP)
			}
		}
	}
	var flags map[string]bool
	if flagsRes := field("aicodeExperimentFlags", "aicode_experiment_flags"); flagsRes.IsObject() {
		flagsRes.ForEach(func(k, v ojson.Result) bool {
			if v.Type == ojson.True || v.Type == ojson.False {
				trimmedKey := strings.TrimSpace(k.Str)
				if trimmedKey != "" && len(trimmedKey) <= antigravityModelEnumMaxBytes {
					if flags == nil {
						flags = make(map[string]bool)
					}
					flags[strings.Clone(trimmedKey)] = v.Type == ojson.True
				}
			}
			return true
		})
	}
	var routeFP string
	if fpRes := field("routeFingerprint", "route_fingerprint"); fpRes.Type == ojson.String {
		trimmedFP := strings.TrimSpace(fpRes.Str)
		if len(trimmedFP) <= antigravityModelEnumMaxBytes {
			routeFP = strings.Clone(trimmedFP)
		}
	}
	return AntigravityAICodeCatalogMetadata{
		Experiences:      experiences,
		SurfaceConfig:    parseAntigravityAICodeSurfaceConfigFromResult(field("aicodeSurfaceConfig", "aicode_surface_config")),
		UserTier:         userTier,
		UserTierEndpoint: userTierEndpoint,
		ExperimentFlags:  flags,
		FlagsLoaded:      field("aicodeFlagsLoaded", "aicode_flags_loaded").Type == ojson.True,
		RouteFingerprint: routeFP,
	}
}

func parseAntigravityAICodeExperienceGroupFromResult(node ojson.Result) *AntigravityAICodeExperienceGroup {
	if !node.Exists() || !node.IsObject() {
		return nil
	}
	group := &AntigravityAICodeExperienceGroup{}
	defRes := node.Get("defaultExperience")
	if !defRes.Exists() {
		defRes = node.Get("default_experience")
	}
	if defRes.Type == ojson.String {
		group.DefaultExperience = strings.Clone(strings.TrimSpace(defRes.Str))
	}
	namesRes := node.Get("experienceNames")
	if !namesRes.Exists() {
		namesRes = node.Get("experience_names")
	}
	if namesRes.Exists() && namesRes.IsArray() {
		for _, item := range namesRes.Array() {
			if item.Type == ojson.String {
				if trimmed := strings.TrimSpace(item.Str); trimmed != "" {
					group.ExperienceNames = append(group.ExperienceNames, strings.Clone(trimmed))
				}
			}
		}
	}
	if group.IsEmpty() {
		return nil
	}
	return group
}

func parseAntigravityAICodeSurfaceConfigFromResult(node ojson.Result) *AntigravityAICodeSurfaceConfig {
	if !node.Exists() || !node.IsObject() {
		return nil
	}
	getGroup := func(camel, snake string) *AntigravityAICodeExperienceGroup {
		field := node.Get(camel)
		if !field.Exists() {
			field = node.Get(snake)
		}
		return parseAntigravityAICodeExperienceGroupFromResult(field)
	}
	sc := &AntigravityAICodeSurfaceConfig{
		ImageGenerationExperiences:    getGroup("imageGenerationExperiences", "image_generation_experiences"),
		CommitMessageExperiences:      getGroup("commitMessageExperiences", "commit_message_experiences"),
		WebSearchExperiences:          getGroup("webSearchExperiences", "web_search_experiences"),
		AgentExperiences:              getGroup("agentExperiences", "agent_experiences"),
		TieredFlashLiteExperiences:    getGroup("tieredFlashLiteExperiences", "tiered_flash_lite_experiences"),
		TieredFlashExperiences:        getGroup("tieredFlashExperiences", "tiered_flash_experiences"),
		TieredProExperiences:          getGroup("tieredProExperiences", "tiered_pro_experiences"),
		AudioTranscriptionExperiences: getGroup("audioTranscriptionExperiences", "audio_transcription_experiences"),
	}
	if sc.IsEmpty() {
		return nil
	}
	return sc
}

func (selection *AntigravityModelSelection) applyDeprecatedRerouteFromResult(reroutesResult, enumsResult ojson.Result, excluded []string, lookupEnum func(string) string) {
	if !reroutesResult.IsObject() {
		return
	}
	reroutes := make(map[string]string)
	reroutesResult.ForEach(func(k, v ojson.Result) bool {
		if v.Type == ojson.String {
			normKey := strings.ToLower(strings.TrimSpace(k.Str))
			val := strings.TrimSpace(v.Str)
			if normKey != "" && val != "" && len(val) <= antigravityModelEnumMaxBytes {
				reroutes[strings.Clone(normKey)] = strings.Clone(val)
			}
		}
		return true
	})
	var enums map[string]string
	if enumsResult.IsObject() {
		enums = make(map[string]string)
		enumsResult.ForEach(func(k, v ojson.Result) bool {
			if v.Type == ojson.String && validAntigravityModelEnum(v.Str) {
				normKey := strings.ToLower(strings.TrimSpace(k.Str))
				if normKey != "" {
					enums[strings.Clone(normKey)] = strings.Clone(strings.TrimSpace(v.Str))
				}
			}
			return true
		})
	}
	selection.applyDeprecatedReroute(reroutes, enums, excluded, lookupEnum)
}

func (selection *AntigravityModelSelection) applyDeprecatedReroute(reroutes, enums map[string]string, excluded []string, lookupEnum func(string) string) {
	if selection == nil || len(reroutes) == 0 {
		return
	}
	newID, newEnum, ok := resolveAntigravityDeprecatedModel(reroutes, enums, selection.ID)
	if !ok || newID == "" {
		return
	}
	normalizedTarget := strings.ToLower(strings.TrimSpace(newID))
	for _, pattern := range excluded {
		if modelconfig.MatchExcludedModelPattern(strings.ToLower(strings.TrimSpace(pattern)), normalizedTarget) {
			return
		}
	}
	selection.ID = newID
	if lookupEnum != nil {
		if enum := lookupEnum(newID); enum != "" {
			selection.Enum = enum
			return
		}
	}
	if validAntigravityModelEnum(newEnum) {
		selection.Enum = strings.TrimSpace(newEnum)
	}
}

func resolveAntigravityDeprecatedModel(reroutes, enums map[string]string, modelID string) (string, string, bool) {
	startNorm := strings.ToLower(strings.TrimSpace(modelID))
	if startNorm == "" || len(startNorm) > antigravityModelEnumMaxBytes || len(reroutes) == 0 {
		return "", "", false
	}
	currentNorm := startNorm
	visited := map[string]struct{}{startNorm: {}}
	resolvedID := ""
	resolvedEnum := ""
	for {
		target, exists := reroutes[currentNorm]
		if !exists {
			break
		}
		target = strings.TrimSpace(target)
		targetNorm := strings.ToLower(target)
		if targetNorm == "" || len(targetNorm) > antigravityModelEnumMaxBytes {
			return "", "", false
		}
		if _, seen := visited[targetNorm]; seen {
			return "", "", false
		}
		visited[targetNorm] = struct{}{}
		resolvedID = strings.Clone(target)
		if enum := strings.TrimSpace(enums[currentNorm]); validAntigravityModelEnum(enum) {
			resolvedEnum = strings.Clone(enum)
		} else {
			resolvedEnum = ""
		}
		currentNorm = targetNorm
	}
	if resolvedID == "" {
		return "", "", false
	}
	return resolvedID, resolvedEnum, true
}

// matchedPersistedAntigravityCatalog uses the snapshot as context only. The live
// credential must still pass the normal request authentication and scope checks.
func matchedPersistedAntigravityCatalog(auth *Auth, cfg *config.Config) (ojson.Result, string, bool) {
	if auth.RequiresSignIn || HasAntigravityTOSViolation(auth) || HasUnauthorizedAuthFailure(auth) || !auth.HasValidAccessToken(antigravityCatalogNow()) {
		return ojson.Result{}, "", false
	}
	raw, ok := auth.Metadata["antigravity_capability_hints"].(map[string]any)
	if !ok {
		return ojson.Result{}, "", false
	}
	doc := ojson.NewDocString("{}")
	if errSet := doc.Set("catalog", raw); errSet != nil {
		return ojson.Result{}, "", false
	}
	catalog := doc.Get("catalog")
	grant := AntigravityAuthGrantFingerprint(auth)
	route, endpoint := antigravityPersistedCatalogRoute(auth, cfg)
	expiry, errExpiry := time.Parse(time.RFC3339, catalog.Get("expires_at").Str)
	if grant == "" || catalog.Get("grant_fingerprint").Str != grant ||
		route == "" || catalog.Get("route_fingerprint").Str != route ||
		catalog.Get("project_id").Str != AntigravityProjectID(auth) ||
		catalog.Get("endpoint").Str != AntigravityEffectiveModelProbeBaseURLs(auth)[0] ||
		!catalog.Get("model_ids").IsArray() || errExpiry != nil || !antigravityCatalogNow().Before(expiry) {
		return ojson.Result{}, "", false
	}
	if !authMetadataHasAntigravityScope(auth) {
		endpoint = ""
	}
	return catalog, endpoint, true
}

var antigravityCatalogNow = time.Now

func authMetadataHasAntigravityScope(auth *Auth) bool {
	if scope := AntigravityAICodeScope(auth.Metadata); scope != AICodeScopeUnknown {
		return scope == AICodeScopeGranted
	}
	return antigravity.HasAICodeScope(authMetadataString(auth, "scope"))
}

func antigravityModelHasThinkingGroup(ctx context.Context, auth *Auth, upstreamModelID string) bool {
	if upstreamModelID == "" || len(upstreamModelID) > antigravityModelEnumMaxBytes {
		return false
	}
	key, scope, legacyScope, registration, homeScope, ok := antigravityModelEnumSnapshotLocation(auth)
	if !ok {
		return false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	client, active, errClient := kvstore.CurrentKVClient()
	if active {
		if errClient != nil {
			return false
		}
		snapshot, errRead := readAntigravityModelEnumDoc(ctx, client, key)
		if errRead != nil || !antigravityModelEnumDocMatches(snapshot, scope, legacyScope, registration) {
			return false
		}
		groups := snapshot.Get("thinkingGroups")
		if !groups.IsObject() {
			return false
		}
		return antigravityModelMatchesThinkingGroup(upstreamModelID, func(group string) (int, func(level string) int, bool) {
			levels := groups.Get(ojson.Escape(group))
			if !levels.IsObject() {
				return 0, nil, false
			}
			count := 0
			levels.ForEach(func(_, value ojson.Result) bool {
				if value.Type == ojson.Number {
					count++
				}
				return true
			})
			return count, func(level string) int {
				value := levels.Get(ojson.Escape(level))
				if value.Type == ojson.Number {
					if limit, errLimit := strconv.Atoi(value.Raw); errLimit == nil && limit >= 0 {
						return limit
					}
				}
				return -1
			}, true
		})
	}
	if homeScope != "" {
		return false
	}
	entry, found := antigravityModelEnums.Get(key)
	if !found {
		return false
	}
	snapshot := entry.Load()
	if !snapshot.matches(scope, registration) || len(snapshot.ThinkingGroups) == 0 {
		return false
	}
	return antigravityModelMatchesThinkingGroup(upstreamModelID, func(group string) (int, func(level string) int, bool) {
		levels, ok := snapshot.ThinkingGroups[group]
		if !ok {
			return 0, nil, false
		}
		return len(levels), func(level string) int {
			if limit, listed := levels[level]; listed && limit >= 0 {
				return limit
			}
			return -1
		}, true
	})
}

func antigravityModelMatchesThinkingGroup(upstreamModelID string, lookupGroup func(group string) (count int, limitFor func(level string) int, ok bool)) bool {
	if count, _, ok := lookupGroup(upstreamModelID); ok && count > 0 {
		return true
	}
	for end := len(upstreamModelID); end > 0; {
		end = strings.LastIndexByte(upstreamModelID[:end], '-')
		if end <= 0 {
			break
		}
		group := upstreamModelID[:end]
		suffix := upstreamModelID[end+1:]
		if !antigravitycatalog.ValidThinkingSuffix(suffix) {
			continue
		}
		if count, limitFor, ok := lookupGroup(group); ok && limitFor(suffix) >= 0 {
			return count > 1
		}
	}
	return false
}

func validAntigravityModelEnum(value string) bool {
	return len(value) <= antigravityModelEnumMaxBytes && strings.TrimSpace(value) != ""
}

// AntigravityModelExcluded reports whether the configured patterns exclude an upstream model ID.
func AntigravityModelExcluded(id string, patterns []string) bool {
	id = strings.ToLower(strings.TrimSpace(id))
	return slices.ContainsFunc(patterns, func(pattern string) bool {
		return modelconfig.MatchExcludedModelPattern(strings.ToLower(strings.TrimSpace(pattern)), id)
	})
}

// AntigravityExcludedModels returns the effective OAuth exclusion patterns.
func AntigravityExcludedModels(auth *Auth, cfg *config.Config) []string {
	if auth == nil {
		return nil
	}
	if value := strings.TrimSpace(auth.Attributes["excluded_models"]); value != "" {
		return strings.Split(value, ",")
	}
	if cfg != nil {
		return cfg.OAuthExcludedModels[OAuthModelAliasChannel(auth.Provider, auth.AuthKind())]
	}
	return nil
}

// SameAntigravityModelCatalogScope checks whether an access-token refresh can
// reuse the selection and exclusion decision from the original credential.
func SameAntigravityModelCatalogScope(before, after *Auth) bool {
	if !validAntigravityModelEnumAuth(before) || !validAntigravityModelEnumAuth(after) || before.ID != after.ID ||
		before.AuthKind() != after.AuthKind() || before.Attributes["excluded_models"] != after.Attributes["excluded_models"] {
		return false
	}
	beforeScope := before.Attributes[AntigravityModelEnumHomeScopeAttribute]
	afterScope := after.Attributes[AntigravityModelEnumHomeScopeAttribute]
	if beforeScope != "" || afterScope != "" || home.Current() != nil {
		return beforeScope == afterScope
	}
	return before.antigravityEnumRegistration == after.antigravityEnumRegistration &&
		antigravityLocalModelEnumScope(before) == antigravityLocalModelEnumScope(after)
}

func lookupAntigravityThinkingGroupLimitFromResult(groups ojson.Result, group, level string) (int, bool) {
	levels := groups.Get(ojson.Escape(group))
	if !levels.IsObject() {
		return -1, false
	}
	value := levels.Get(ojson.Escape(level))
	if value.Type == ojson.Number {
		if limit, errLimit := strconv.Atoi(value.Raw); errLimit == nil && limit >= 0 {
			return limit, true
		}
	}
	return -1, true
}

func parseAntigravityThinkingGroupLevelsFromResult(groups ojson.Result, group string) map[string]int {
	groupLevels := groups.Get(ojson.Escape(group))
	if !groupLevels.IsObject() {
		return nil
	}
	parsedLevels := make(map[string]int)
	groupLevels.ForEach(func(k, v ojson.Result) bool {
		if v.Type == ojson.Number {
			if limit, errLimit := strconv.Atoi(v.Raw); errLimit == nil && limit >= 0 {
				parsedLevels[k.Str] = limit
			}
		}
		return true
	})
	return parsedLevels
}

// lookupLimit returns -1 for a missing or malformed member and zero for a
// declared member that cannot serve as a target.
func (selection *AntigravityModelSelection) selectThinkingVariant(level string, excluded []string, lookupEnum func(string) string, lookupLimit func(group, level string) (int, bool)) string {
	group := selection.ID
	limit, isGroup := lookupLimit(group, level)
	if !isGroup {
		// Try the longest group first. A shared prefix is not evidence of
		// membership; the complete suffix must be listed in that group.
		for end := len(selection.ID); end > 0; {
			end = strings.LastIndexByte(selection.ID[:end], '-')
			if end <= 0 {
				break
			}
			group = selection.ID[:end]
			suffix := selection.ID[end+1:]
			if !antigravitycatalog.ValidThinkingSuffix(suffix) {
				continue
			}
			if current, _ := lookupLimit(group, suffix); current >= 0 {
				limit, _ = lookupLimit(group, level)
				break
			}
		}
	}
	if limit <= 0 || len(group)+1+len(level) > antigravityModelEnumMaxBytes {
		return ""
	}
	target := group + "-" + level
	normalized := strings.ToLower(strings.TrimSpace(target))
	for _, pattern := range excluded {
		if modelconfig.MatchExcludedModelPattern(strings.ToLower(strings.TrimSpace(pattern)), normalized) {
			return ""
		}
	}
	if enum := lookupEnum(target); enum != "" {
		selection.ID, selection.Enum, selection.MaxOutputTokens = target, enum, limit
		return group
	}
	return ""
}

// selectBareGeminiFamilyVariant resolves a bare Gemini family ID (such as
// "gemini-4-neon" or "gemini-3.8-flash") that is not directly present in the
// upstream catalog to a concrete suffixed variant using the requested thinking
// level or the deterministic default variant priority.
func (selection *AntigravityModelSelection) selectBareGeminiFamilyVariant(level string, excluded []string, lookupEnum func(string) string, hasModel func(string) bool, lookupLimit func(group, level string) (int, bool)) string {
	if !antigravitycatalog.IsBareGeminiFamilyID(selection.ID) {
		return ""
	}
	if hasModel == nil {
		hasModel = func(id string) bool { return lookupEnum(id) != "" }
	}
	if selection.Enum != "" || hasModel(selection.ID) {
		return ""
	}
	family := strings.ToLower(strings.TrimSpace(selection.ID))
	hasGroup := false
	if lookupLimit != nil {
		_, hasGroup = lookupLimit(family, "")
	}
	tryCandidate := func(suffix string, captureLimit bool) (string, bool) {
		if suffix == "" || len(family)+1+len(suffix) > antigravityModelEnumMaxBytes {
			return "", false
		}
		target := family + "-" + suffix
		if AntigravityModelExcluded(target, excluded) {
			return "", false
		}
		limit := 0
		if hasGroup {
			// Respect explicit thinking-group declarations: undeclared or
			// zero-limit members are not eligible target variants.
			groupLimit, _ := lookupLimit(family, suffix)
			if groupLimit <= 0 {
				return "", false
			}
			limit = groupLimit
		}
		if !hasModel(target) {
			return "", false
		}
		selection.ID, selection.Enum, selection.BareGeminiResolved = target, lookupEnum(target), true
		if captureLimit && limit > 0 {
			selection.MaxOutputTokens = limit
		}
		if hasGroup {
			return family, true
		}
		return "", true
	}
	if level != "" {
		// Ungrouped inference only accepts canonical thinking levels; custom
		// suffixes must be backed by an explicit thinking group declaration.
		if hasGroup || antigravitycatalog.NormalizeThinkingLevelString(level) == level {
			if group, ok := tryCandidate(level, true); ok {
				return group
			}
		}
	}
	for _, suffix := range antigravitycatalog.DefaultBareGeminiVariantSuffixes() {
		if group, ok := tryCandidate(suffix, false); ok {
			return group
		}
	}
	return ""
}

func (selection *AntigravityModelSelection) selectDefaultThinkingVariant(excluded []string, lookupEnum func(string) string, levels map[string]int) string {
	if selection == nil || len(levels) == 0 || lookupEnum == nil || lookupEnum(selection.ID) != "" {
		return ""
	}
	group := selection.ID
	level := antigravitycatalog.SelectDefaultThinkingLevel(levels, func(cand string) bool {
		if !antigravitycatalog.ValidThinkingSuffix(cand) || len(group)+1+len(cand) > antigravityModelEnumMaxBytes {
			return false
		}
		target := group + "-" + cand
		normalized := strings.ToLower(strings.TrimSpace(target))
		for _, pattern := range excluded {
			if modelconfig.MatchExcludedModelPattern(strings.ToLower(strings.TrimSpace(pattern)), normalized) {
				return false
			}
		}
		return lookupEnum(target) != ""
	})
	if level == "" {
		return ""
	}
	target := group + "-" + level
	enum := lookupEnum(target)
	if enum == "" {
		return ""
	}
	selection.ID, selection.Enum, selection.MaxOutputTokens = target, enum, levels[level]
	return group
}

func resolveBareGeminiFamilyFromModelSet(modelID, level string, models, unavailable map[string]struct{}, excluded []string) (string, bool) {
	if len(models) == 0 || !antigravitycatalog.IsBareGeminiFamilyID(modelID) {
		return "", false
	}
	family := strings.ToLower(strings.TrimSpace(modelID))
	trySuffix := func(suffix string) (string, bool) {
		if suffix == "" || len(family)+1+len(suffix) > antigravityModelEnumMaxBytes {
			return "", false
		}
		target := family + "-" + suffix
		if _, blocked := unavailable[target]; blocked {
			return "", false
		}
		if AntigravityModelExcluded(target, excluded) {
			return "", false
		}
		if _, ok := models[target]; ok {
			return target, true
		}
		return "", false
	}
	if level != "" && antigravitycatalog.NormalizeThinkingLevelString(level) == level {
		if target, ok := trySuffix(level); ok {
			return target, true
		}
	}
	for _, suffix := range antigravitycatalog.DefaultBareGeminiVariantSuffixes() {
		if target, ok := trySuffix(suffix); ok {
			return target, true
		}
	}
	return "", false
}

func lookupExplicitAntigravityThinkingWebSearchFromResult(webSearch ojson.Result, modelID string) (bool, bool) {
	entry := webSearch.Get(ojson.Escape(modelID))
	if !entry.Exists() || entry.Type == ojson.Null {
		return false, false
	}
	return entry.Type == ojson.True, true
}

func findAntigravityThinkingGroup(modelID string, isMember func(group, suffix string) bool) string {
	for end := len(modelID); end > 0; {
		end = strings.LastIndexByte(modelID[:end], '-')
		if end <= 0 {
			break
		}
		group := modelID[:end]
		suffix := modelID[end+1:]
		if !antigravitycatalog.ValidThinkingSuffix(suffix) {
			continue
		}
		if isMember(group, suffix) {
			return group
		}
	}
	return ""
}

func findAntigravityThinkingGroupFromResult(groups ojson.Result, modelID string) (string, ojson.Result) {
	if !groups.IsObject() || modelID == "" {
		return "", ojson.Result{}
	}
	var matchedLevels ojson.Result
	group := findAntigravityThinkingGroup(modelID, func(candidate, suffix string) bool {
		levels := groups.Get(ojson.Escape(candidate))
		if !levels.IsObject() {
			return false
		}
		value := levels.Get(ojson.Escape(suffix))
		if value.Type != ojson.Number {
			return false
		}
		if limit, errLimit := strconv.Atoi(value.Raw); errLimit == nil && limit >= 0 {
			matchedLevels = levels
			return true
		}
		return false
	})
	return group, matchedLevels
}

func findAntigravityThinkingGroupFromMap(groups map[string]map[string]int, modelID string) (string, map[string]int) {
	if len(groups) == 0 || modelID == "" {
		return "", nil
	}
	var matchedLevels map[string]int
	group := findAntigravityThinkingGroup(modelID, func(candidate, suffix string) bool {
		levels, ok := groups[candidate]
		if !ok {
			return false
		}
		if limit, listed := levels[suffix]; listed && limit >= 0 {
			matchedLevels = levels
			return true
		}
		return false
	})
	return group, matchedLevels
}

func resolveAntigravityStaticThinkingWebSearchFromResult(group, modelID string, groupLevels ojson.Result) bool {
	var memberLevels []string
	if groupLevels.IsObject() {
		groupLevels.ForEach(func(key, _ ojson.Result) bool {
			if key.Str != "" {
				memberLevels = append(memberLevels, key.Str)
			}
			return true
		})
	}
	return registry.AntigravityStaticThinkingVariantSupportsWebSearch(group, modelID, memberLevels...)
}

func resolveAntigravityStaticThinkingWebSearchFromMap(group, modelID string, groupLevels map[string]int) bool {
	var memberLevels []string
	if len(groupLevels) > 0 {
		memberLevels = make([]string, 0, len(groupLevels))
		for level := range groupLevels {
			if level != "" {
				memberLevels = append(memberLevels, level)
			}
		}
	}
	return registry.AntigravityStaticThinkingVariantSupportsWebSearch(group, modelID, memberLevels...)
}

func readAntigravityModelEnumDoc(ctx context.Context, client kvstore.KVClient, key string) (ojson.Result, error) {
	raw, found, errGet := client.KVGet(ctx, key)
	if errGet != nil || !found {
		return ojson.Result{}, errGet
	}
	if len(raw) > antigravityModelEnumMaxSnapshotBytes || !ojson.ValidBytes(raw) {
		return ojson.Result{}, fmt.Errorf("invalid Antigravity catalog snapshot")
	}
	return ojson.ParseBytes(raw), nil
}

func antigravityModelEnumDocMatches(snapshot ojson.Result, scope, legacyScope, registration string) bool {
	docScope := snapshot.Get("scope").Str
	if docScope == "" || (docScope != scope && (legacyScope == "" || docScope != legacyScope)) {
		return false
	}
	return snapshot.Get("models").IsObject() &&
		(registration == "" || snapshot.Get("registration").Str == registration)
}

func (snapshot *antigravityModelEnumSnapshot) matches(scope, registration string) bool {
	return snapshot != nil && snapshot.Models != nil && snapshot.Scope == scope &&
		(registration == "" || registration == snapshot.Registration)
}

func validAntigravityModelEnumAuth(auth *Auth) bool {
	return auth != nil && auth.ID != "" && !auth.Disabled && auth.Status != StatusDisabled &&
		strings.EqualFold(auth.Provider, "antigravity")
}

func antigravityTrustedModelEndpoints(auth *Auth) []string {
	endpoints := antigravityAdminEndpointCandidates(auth, true)
	if len(endpoints) == 0 {
		if endpoint := NormalizeAntigravityAdminEndpoint(os.Getenv("ANTIGRAVITY_MODEL_ENDPOINT_URL")); endpoint != "" {
			endpoints = append(endpoints, endpoint)
		}
	}
	return endpoints
}

// AntigravityAdminModelBaseURL returns the first administrator-configured model endpoint.
func AntigravityAdminModelBaseURL(auth *Auth) string {
	aicodeBase, _ := resolveAntigravityExplicitAICodeBaseURL(auth)
	endpoints := FilterAntigravityNonAICodeBaseURLs(antigravityTrustedModelEndpoints(auth), aicodeBase, "")
	if len(endpoints) != 0 {
		return endpoints[0]
	}
	return ""
}

// AntigravityModelProbeBaseURLs returns discovery endpoints in probe order.
func AntigravityModelProbeBaseURLs(auth *Auth) []string {
	if endpoints := antigravityTrustedModelEndpoints(auth); len(endpoints) != 0 {
		return endpoints
	}
	return []string{antigravity.DailyAPIEndpoint}
}

// IsAntigravityAICodeHost reports whether rawURL targets a known Google AICode host
// after IDNA/Punycode and trailing-dot normalization.
func IsAntigravityAICodeHost(rawURL string) bool {
	host, _, _, isIP := antigravityNormalizedURLHostAndPort(rawURL)
	if host == "" || isIP {
		return false
	}
	switch host {
	case "aicode.googleapis.com",
		"businessaicode.googleapis.com",
		"preprod-aicode.sandbox.googleapis.com":
		return true
	}
	return strings.HasSuffix(host, "-aicode.sandbox.googleapis.com") ||
		strings.HasSuffix(host, ".aicode.googleapis.com") ||
		strings.HasSuffix(host, "-businessaicode.sandbox.googleapis.com") ||
		strings.HasSuffix(host, ".businessaicode.googleapis.com")
}

func antigravityNormalizedURLHostAndPort(rawURL string) (host, port string, loopback, isIP bool) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return "", "", false, false
	}
	candidate := trimmed
	if !strings.Contains(candidate, "://") {
		candidate = "https://" + candidate
	}
	parsed, errParse := url.Parse(candidate)
	if errParse != nil || parsed == nil {
		return "", "", false, false
	}
	rawHost := strings.TrimSpace(parsed.Hostname())
	if rawHost == "" {
		return "", "", false, false
	}
	port = parsed.Port()
	if port == "" {
		switch strings.ToLower(parsed.Scheme) {
		case "http":
			port = "80"
		case "https":
			port = "443"
		}
	} else if parsedPort, errPort := strconv.ParseUint(port, 10, 16); errPort == nil && parsedPort >= 1 {
		port = strconv.FormatUint(parsedPort, 10)
	}
	if addr, errAddr := netip.ParseAddr(rawHost); errAddr == nil {
		addr = addr.Unmap()
		return addr.String(), port, addr.IsLoopback(), true
	}
	trimmedHost := strings.TrimSuffix(rawHost, ".")
	if trimmedHost == "" {
		return "", "", false, false
	}
	if ascii, errIDNA := idna.Lookup.ToASCII(trimmedHost); errIDNA == nil && ascii != "" {
		host = strings.TrimSuffix(strings.ToLower(ascii), ".")
	} else {
		host = strings.TrimSuffix(strings.ToLower(trimmedHost), ".")
	}
	if host == "" {
		return "", "", false, false
	}
	return host, port, host == "localhost", false
}

// MatchesAntigravityAICodeTargetHost reports whether candidateURL targets either a known
// Google AICode host or the resolved custom AICode target host (canonicalizing IPv4/IPv6 literals
// and IDNA/Punycode hostnames).
func MatchesAntigravityAICodeTargetHost(candidateURL, aicodeTargetURL string) bool {
	if IsAntigravityAICodeHost(candidateURL) {
		return true
	}
	candHost, candPort, candLoopback, candIsIP := antigravityNormalizedURLHostAndPort(candidateURL)
	targetHost, targetPort, targetLoopback, targetIsIP := antigravityNormalizedURLHostAndPort(aicodeTargetURL)
	if candHost == "" || targetHost == "" || candHost != targetHost {
		return false
	}
	if (candLoopback && targetLoopback) || (candIsIP && targetIsIP) {
		return candPort == targetPort
	}
	return true
}

// FilterAntigravityNonAICodeBaseURLs strips Google AICode hosts and the resolved custom
// AICode target host from v1internal CCPA candidate URLs, falling back to defaultBaseURL
// when every candidate is excluded.
func FilterAntigravityNonAICodeBaseURLs(baseURLs []string, aicodeTargetURL, defaultBaseURL string) []string {
	var out []string
	for _, raw := range baseURLs {
		if trimmed := strings.TrimRight(strings.TrimSpace(raw), "/"); trimmed != "" && !MatchesAntigravityAICodeTargetHost(trimmed, aicodeTargetURL) {
			out = append(out, trimmed)
		}
	}
	if len(out) == 0 {
		fallback := strings.TrimRight(strings.TrimSpace(defaultBaseURL), "/")
		if fallback != "" && !MatchesAntigravityAICodeTargetHost(fallback, aicodeTargetURL) {
			return []string{fallback}
		}
	}
	return out
}

// AntigravityEffectiveModelProbeBaseURLs returns the effective v1internal CCPA discovery
// base URLs after excluding known and configured custom AICode hosts.
func AntigravityEffectiveModelProbeBaseURLs(auth *Auth) []string {
	aicodeTargetURL, _ := resolveAntigravityExplicitAICodeBaseURL(auth)
	if aicodeTargetURL == "" {
		aicodeTargetURL = antigravity.AICodeAPIEndpoint
	}
	filtered := FilterAntigravityNonAICodeBaseURLs(AntigravityModelProbeBaseURLs(auth), aicodeTargetURL, antigravity.DailyAPIEndpoint)
	if len(filtered) > 0 {
		return filtered
	}
	return []string{antigravity.DailyAPIEndpoint}
}
