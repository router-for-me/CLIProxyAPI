package auth

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/antigravitycatalog"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/antigravity"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/proxyutil"
	log "github.com/sirupsen/logrus"
)

const (
	// AntigravityModelBaseURLDaily is the default Cloud Code endpoint for Antigravity model discovery.
	AntigravityModelBaseURLDaily = antigravity.DailyAPIEndpoint
	// AntigravityModelsPath is the upstream path for per-account model capability discovery.
	AntigravityModelsPath         = antigravity.AvailableModelsPath
	AntigravityLoadCodeAssistPath = antigravity.LoadCodeAssistPath
	AntigravityQuotaSummaryPath   = antigravity.QuotaSummaryPath
	// AntigravityAICodeBaseURL is the default endpoint for aicode.googleapis.com v1alpha probes.
	AntigravityAICodeBaseURL = antigravity.AICodeAPIEndpoint
	// AntigravityAICodePreprodBaseURL is selected by the preproduction experiment.
	AntigravityAICodePreprodBaseURL = antigravity.AICodePreprodAPIEndpoint
	// AntigravityAICodeFetchLicensesPath is the GET path for v1alpha license/tier discovery.
	AntigravityAICodeFetchLicensesPath = "/v1alpha:fetchLicenses"
	// AntigravityAICodeFetchQuotaStatusPath is the GET path for v1alpha quota and credit discovery.
	AntigravityAICodeFetchQuotaStatusPath = "/v1alpha:fetchQuotaStatus"
	// AntigravityAICodeFetchConfigPath is the GET path for unified v1alpha config, models, and experiences.
	AntigravityAICodeFetchConfigPath = "/v1alpha:fetchConfig"
	// AntigravityAICodeClaimBankedQuotaResetPath is the POST path for v1alpha banked quota reset claims.
	AntigravityAICodeClaimBankedQuotaResetPath = antigravity.AICodeClaimBankedQuotaResetPath
	// AntigravityPersistedHintsMetaKey is the auth metadata key storing persisted model capability hints.
	AntigravityPersistedHintsMetaKey = "antigravity_capability_hints"

	// Synthesized Antigravity Orchestrator model IDs and enums (Hub 2.35.2 / agy 1.5.18).
	AntigravityOrchestratorBaseProModelID   = "gemini-4-carbon-high"
	AntigravityOrchestratorBaseFlashModelID = "gemini-4-hydrogen-high"
	AntigravityOrchestratorProModelID       = "gemini-pro-orchestrator"
	AntigravityOrchestratorProG1ModelID     = "gemini-pro-orchestrator-g1-pro"
	AntigravityOrchestratorWorkerModelID    = "gemini-flash-worker-agy"
	AntigravityOrchestratorProModelEnum     = "MODEL_PLACEHOLDER_M667"
	AntigravityOrchestratorWorkerModelEnum  = "MODEL_PLACEHOLDER_M669"

	antigravityMaxCatalogModels = 1024
	antigravityMaxModelIDBytes  = 256
)

// AntigravityProbeStatus classifies the outcome of an Antigravity model discovery request.
type AntigravityProbeStatus int

const (
	AntigravityProbeStatusSuccess AntigravityProbeStatus = iota
	AntigravityProbeStatusAuthError
	AntigravityProbeStatusTransientError
	AntigravityProbeStatusForbidden
	AntigravityProbeStatusRateLimited
	AntigravityProbeStatusScopeInsufficient
	AntigravityProbeStatusLocationNotEligible
	AntigravityProbeStatusBackendPermissionDenied
	AntigravityProbeStatusUnsupported

	// Descriptive aliases preserving backward compatibility with existing callers.
	AntigravityProbeStatusUnauthorized = AntigravityProbeStatusAuthError
	AntigravityProbeStatusError        = AntigravityProbeStatusTransientError
)

// AntigravityTieredModelConfig holds the normalized flashLite, flash, and pro
// model ID tiers from FetchAvailableModelsResponse.tieredModelIds (field 14).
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

// AntigravityCatalogModel describes a model explicitly listed by the upstream catalog.
type AntigravityCatalogModel struct {
	DisplayName      string
	Description      string
	InputTokenLimit  int
	OutputTokenLimit int
	InputModalities  []string
	OutputModalities []string
	ThinkingLevels   []string
}

// AntigravityModelCapabilityHints holds normalized per-account model IDs and web-search capability IDs.
type AntigravityModelCapabilityHints struct {
	WebSearchModelIDs   map[string]struct{}
	CatalogModels       map[string]AntigravityCatalogModel
	UnavailableModelIDs map[string]struct{}
	// Nil means unknown; an empty non-nil set is an authoritative empty catalog.
	ModelIDs map[string]struct{}
	// ModelEnums maps upstream model IDs to their advertised model enum strings.
	ModelEnums map[string]string
	// ThinkingGroups maps catalog group IDs and declared variant suffixes to output token limits.
	ThinkingGroups map[string]map[string]int
	// ThinkingWebSearch contains only grouped upstream IDs that advertise web search.
	ThinkingWebSearch map[string]bool
	// DeprecatedModelReroutes maps normalized deprecated model IDs to replacement model IDs.
	DeprecatedModelReroutes map[string]string
	// DeprecatedModelEnums maps normalized deprecated model IDs to replacement model enum strings.
	DeprecatedModelEnums map[string]string
	// AdaptiveThinkingModelIDs records normalized model IDs advertising supportsAdaptiveThinking.
	AdaptiveThinkingModelIDs map[string]struct{}
	// ThoughtCirculationModelIDs records normalized model IDs advertising supportsThoughtCirculation.
	ThoughtCirculationModelIDs map[string]struct{}
	// DeferredToolLoadingModelIDs records normalized model IDs advertising supportsDeferredToolLoading.
	DeferredToolLoadingModelIDs map[string]struct{}
	// MidConversationDeveloperInstructionsModelIDs records normalized model IDs advertising
	// ModelDetails field 48 supportsMidConversationDeveloperInstructions.
	MidConversationDeveloperInstructionsModelIDs map[string]struct{}
	// ModelThinkingLevels maps normalized model IDs to their canonical thinking level
	// parsed from ModelDetails.thinkingLevel (including THINKING_LEVEL_MAX = 6 -> "max").
	ModelThinkingLevels map[string]string
	// TieredModelIDs holds parsed flashLite/flash/pro tier lists from
	// FetchAvailableModelsResponse.tieredModelIds (field 14).
	TieredModelIDs *AntigravityTieredModelConfig
	// AICodeExperiences maps normalized model IDs/names to v1alpha experience names.
	AICodeExperiences map[string]string
	// AICodeSurfaceConfig holds parsed agySurfaceConfig routing groups from v1alpha:fetchConfig.
	AICodeSurfaceConfig *AICodeSurfaceConfig
	// AICodeUserTier holds the primary userTier discovered from v1alpha:fetchLicenses.
	AICodeUserTier string
	// AICodeUserTierEndpoint records the non-reversible SHA-256 provenance fingerprint ("sha256:<hex>")
	// of the resolved AICode endpoint from which AICodeUserTier originated.
	AICodeUserTierEndpoint string
	AICodeCatalogEndpoint  string
	// AICodeExperimentFlags holds boolean Mendel flags parsed from v1alpha:fetchConfig.
	AICodeExperimentFlags map[string]bool
	// AICodeFlagsLoaded indicates whether v1alpha Mendel flags have been loaded.
	AICodeFlagsLoaded bool
	UpdatedAt         time.Time
	ExpiresAt         time.Time
	RouteFingerprint  string
	// GrantFingerprint is a non-reversible SHA-256 fingerprint of the credential refresh grant
	// used to scope persisted capability hints across account updates.
	GrantFingerprint string
}

// Clone returns a deep copy of the capability hints.
func (h AntigravityModelCapabilityHints) Clone() AntigravityModelCapabilityHints {
	catalog := maps.Clone(h.CatalogModels)
	for id, model := range catalog {
		model.InputModalities = slices.Clone(model.InputModalities)
		model.OutputModalities = slices.Clone(model.OutputModalities)
		model.ThinkingLevels = slices.Clone(model.ThinkingLevels)
		catalog[id] = model
	}
	groups := maps.Clone(h.ThinkingGroups)
	for group, levels := range groups {
		groups[group] = maps.Clone(levels)
	}
	return AntigravityModelCapabilityHints{
		CatalogModels:               catalog,
		UnavailableModelIDs:         maps.Clone(h.UnavailableModelIDs),
		WebSearchModelIDs:           maps.Clone(h.WebSearchModelIDs),
		ModelIDs:                    maps.Clone(h.ModelIDs),
		ModelEnums:                  maps.Clone(h.ModelEnums),
		ThinkingGroups:              groups,
		ThinkingWebSearch:           maps.Clone(h.ThinkingWebSearch),
		DeprecatedModelReroutes:     maps.Clone(h.DeprecatedModelReroutes),
		DeprecatedModelEnums:        maps.Clone(h.DeprecatedModelEnums),
		AdaptiveThinkingModelIDs:    maps.Clone(h.AdaptiveThinkingModelIDs),
		ThoughtCirculationModelIDs:  maps.Clone(h.ThoughtCirculationModelIDs),
		DeferredToolLoadingModelIDs: maps.Clone(h.DeferredToolLoadingModelIDs),
		MidConversationDeveloperInstructionsModelIDs: maps.Clone(h.MidConversationDeveloperInstructionsModelIDs),
		ModelThinkingLevels:                          maps.Clone(h.ModelThinkingLevels),
		TieredModelIDs:                               h.TieredModelIDs.Clone(),
		AICodeExperiences:                            maps.Clone(h.AICodeExperiences),
		AICodeSurfaceConfig:                          h.AICodeSurfaceConfig.Clone(),
		AICodeUserTier:                               h.AICodeUserTier,
		AICodeUserTierEndpoint:                       h.AICodeUserTierEndpoint,
		AICodeCatalogEndpoint:                        h.AICodeCatalogEndpoint,
		AICodeExperimentFlags:                        maps.Clone(h.AICodeExperimentFlags),
		AICodeFlagsLoaded:                            h.AICodeFlagsLoaded,
		UpdatedAt:                                    h.UpdatedAt,
		ExpiresAt:                                    h.ExpiresAt,
		RouteFingerprint:                             h.RouteFingerprint,
		GrantFingerprint:                             h.GrantFingerprint,
	}
}

// ResolveDeprecatedModel resolves a deprecated Antigravity model ID through the server-provided
// deprecation reroute map using case-insensitive normalized lookup while guarding against
// self-reroutes and cycles.
func (h AntigravityModelCapabilityHints) ResolveDeprecatedModel(modelID string) (newModelID, newModelEnum string, ok bool) {
	startNorm := NormalizeAntigravityModelID(modelID)
	if startNorm == "" || len(h.DeprecatedModelReroutes) == 0 {
		return "", "", false
	}
	currentNorm := startNorm
	visited := map[string]struct{}{startNorm: {}}
	resolvedID := ""
	resolvedEnum := ""
	for {
		target, exists := h.DeprecatedModelReroutes[currentNorm]
		if !exists {
			break
		}
		target = strings.TrimSpace(target)
		targetNorm := NormalizeAntigravityModelID(target)
		if targetNorm == "" {
			return "", "", false
		}
		if _, seen := visited[targetNorm]; seen {
			return "", "", false
		}
		visited[targetNorm] = struct{}{}
		resolvedID = strings.Clone(target)
		if enum := strings.TrimSpace(h.DeprecatedModelEnums[currentNorm]); enum != "" {
			resolvedEnum = strings.Clone(enum)
		} else {
			resolvedEnum = ""
		}
		currentNorm = targetNorm
	}
	if resolvedID == "" {
		return "", "", false
	}
	if resolvedEnum == "" && len(h.ModelEnums) > 0 {
		if enum := strings.TrimSpace(h.ModelEnums[resolvedID]); enum != "" {
			resolvedEnum = strings.Clone(enum)
		} else if enumNorm := strings.TrimSpace(h.ModelEnums[currentNorm]); enumNorm != "" {
			resolvedEnum = strings.Clone(enumNorm)
		}
	}
	return resolvedID, resolvedEnum, true
}

// AntigravityCapabilityRouteFingerprint computes a credential-free SHA-256
// fingerprint of the effective proxy URL and client User-Agent used to fetch
// capability hints.
func AntigravityCapabilityRouteFingerprint(proxyURL, userAgent string) string {
	return coreauth.AntigravityCatalogRouteFingerprint(proxyURL, userAgent)
}

// AntigravityCapabilityGrantFingerprint computes a non-reversible SHA-256
// fingerprint of the credential grant (preferring refreshGrant, falling back to accessToken)
// for scoping persisted capability hints.
func AntigravityCapabilityGrantFingerprint(refreshGrant, accessToken string) string {
	return coreauth.AntigravityCredentialGrantFingerprint(refreshGrant, accessToken)
}

// AntigravityCloudCodeProbeRequest builds Cloud Code requests for custom probe transports.
type AntigravityCloudCodeProbeRequest = antigravity.CloudCodeProbeRequest

// AntigravityModelProbeRequest configures a single-shot fetchAvailableModels probe.
type AntigravityModelProbeRequest struct {
	HTTPClient   *http.Client
	BaseURLs     []string
	ProxyURL     string
	AccessToken  string
	ProjectID    string
	UserAgent    string
	AccountTrack string
}

// NewRequest creates the catalog POST without sending it. The caller controls
// transport and response handling and must not forward credentials on redirects.
func (req AntigravityModelProbeRequest) NewRequest(ctx context.Context) (*http.Request, error) {
	baseURL := ""
	for _, candidate := range req.BaseURLs {
		if trimmed := strings.TrimRight(strings.TrimSpace(candidate), "/"); trimmed != "" {
			baseURL = trimmed
			break
		}
	}
	if baseURL == "" {
		return nil, errors.New("antigravity: missing model endpoint")
	}
	probe := AntigravityCloudCodeProbeRequest{AccessToken: req.AccessToken, ProjectID: req.ProjectID, UserAgent: req.UserAgent, AccountTrack: req.AccountTrack}
	return probe.NewRequest(ctx, AntigravityModelsPath, baseURL+AntigravityModelsPath)
}

// FetchAntigravityAvailableModels performs a single-shot POST /v1internal:fetchAvailableModels request
// and parses the returned per-account model catalog and webSearchModelIds.
func FetchAntigravityAvailableModels(ctx context.Context, req AntigravityModelProbeRequest) (AntigravityModelCapabilityHints, AntigravityProbeStatus) {
	httpReq, errReq := req.NewRequest(ctx)
	if errReq != nil {
		if strings.TrimSpace(req.AccessToken) == "" {
			return AntigravityModelCapabilityHints{}, AntigravityProbeStatusAuthError
		}
		return AntigravityModelCapabilityHints{}, AntigravityProbeStatusTransientError
	}
	client := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	if req.HTTPClient != nil {
		borrowed := *req.HTTPClient
		borrowed.CheckRedirect = client.CheckRedirect
		client = &borrowed
	} else {
		transport, errProxy := newAntigravityProbeTransport(req.ProxyURL)
		if errProxy != nil {
			return AntigravityModelCapabilityHints{}, AntigravityProbeStatusTransientError
		}
		if transport != nil {
			client.Transport = transport
			defer transport.CloseIdleConnections()
		}
	}

	resp, errDo := client.Do(httpReq)
	if errDo != nil {
		return AntigravityModelCapabilityHints{}, AntigravityProbeStatusTransientError
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.Debug("antigravity model fetch: response close failed")
		}
	}()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		const maxErrBytes = 64 << 10
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrBytes))
		rpcErr, hasRPC := antigravity.ParseGoogleInBandRPCError(errBody)
		if hasRPC && rpcErr.HasStrictDenial {
			return AntigravityModelCapabilityHints{}, classifyStrictDenialProbeStatus(resp.StatusCode, rpcErr)
		}
		isScope := hasRPC && rpcErr.IsScopeInsufficientForHTTPStatus(resp.StatusCode)
		if !isScope && !hasRPC && resp.StatusCode == http.StatusForbidden &&
			strings.Contains(strings.ToUpper(string(errBody)), "ACCESS_TOKEN_SCOPE_INSUFFICIENT") {
			isScope = true
		}
		if resp.StatusCode == http.StatusForbidden && hasRPC && rpcErr.IsLocationNotEligible {
			return AntigravityModelCapabilityHints{}, AntigravityProbeStatusLocationNotEligible
		}
		return AntigravityModelCapabilityHints{}, classifyGoogleRPCProbeStatus(resp.StatusCode, rpcErr.Code, rpcErr.Status, isScope)
	}
	const maxCatalogBytes = 8 << 20
	data, errRead := io.ReadAll(io.LimitReader(resp.Body, maxCatalogBytes+1))
	if errRead != nil || len(data) > maxCatalogBytes {
		return AntigravityModelCapabilityHints{}, AntigravityProbeStatusTransientError
	}
	if rpcErr, hasErr := antigravity.ParseGoogleInBandRPCError(data); hasErr {
		if rpcErr.HasStrictDenial {
			return AntigravityModelCapabilityHints{}, classifyStrictDenialProbeStatus(0, rpcErr)
		}
		isScope := false
		if rpcErr.IsScopeInsufficient {
			mappedStatus := antigravity.MapGoogleRPCErrorToHTTPCode(rpcErr.Code, rpcErr.Status, rpcErr.IsScopeInsufficient)
			isScope = rpcErr.IsScopeInsufficientForHTTPStatus(mappedStatus)
		}
		if rpcErr.IsLocationNotEligible && (rpcErr.Code == http.StatusForbidden || rpcErr.Code == 7 || strings.EqualFold(rpcErr.Status, "PERMISSION_DENIED")) {
			return AntigravityModelCapabilityHints{}, AntigravityProbeStatusLocationNotEligible
		}
		return AntigravityModelCapabilityHints{}, classifyGoogleRPCProbeStatus(0, rpcErr.Code, rpcErr.Status, isScope)
	}
	hints, ok := ParseAntigravityModelCapabilityHints(data)
	if !ok {
		return AntigravityModelCapabilityHints{}, AntigravityProbeStatusTransientError
	}
	return hints, AntigravityProbeStatusSuccess
}

func newAntigravityProbeTransport(proxyURL string) (*http.Transport, error) {
	transport, mode, errProxy := proxyutil.BuildHTTPTransport(strings.TrimSpace(proxyURL))
	if errProxy != nil {
		return nil, errProxy
	}
	if transport == nil {
		if mode != proxyutil.ModeInherit || http.DefaultTransport == nil {
			transport = &http.Transport{}
		} else if base, ok := http.DefaultTransport.(*http.Transport); ok {
			if base == nil {
				transport = &http.Transport{}
			} else {
				transport = base.Clone()
			}
		} else {
			// A custom non-*http.Transport RoundTripper installed on http.DefaultTransport
			// owns its own protocol behavior.
			return nil, nil
		}
	}
	return configureAntigravityHTTP11Transport(transport), nil
}

func configureAntigravityHTTP11Transport(transport *http.Transport) *http.Transport {
	if transport == nil {
		return nil
	}
	transport.Protocols = nil
	transport.ForceAttemptHTTP2 = false
	// Wipe TLSNextProto to prevent implicit HTTP/2 upgrade.
	transport.TLSNextProto = make(map[string]func(authority string, c *tls.Conn) http.RoundTripper)
	if transport.TLSClientConfig == nil {
		transport.TLSClientConfig = &tls.Config{}
	} else {
		transport.TLSClientConfig = transport.TLSClientConfig.Clone()
	}
	// Native Antigravity sends no ALPN extension. With HTTP/2 disabled above,
	// an empty NextProtos keeps the wire shape aligned while using HTTP/1.1.
	transport.TLSClientConfig.NextProtos = nil
	return transport
}

// NormalizeAntigravityModelID normalizes an Antigravity model identifier for case-insensitive matching.
func NormalizeAntigravityModelID(modelID string) string {
	trimmed := strings.ToLower(strings.TrimSpace(modelID))
	if len(trimmed) > antigravityMaxModelIDBytes {
		return ""
	}
	return strings.Clone(trimmed)
}

func sanitizeAntigravityPersistedEndpoint(endpoint string) string {
	trimmed := strings.TrimRight(strings.TrimSpace(endpoint), "/")
	if trimmed == "" {
		return ""
	}
	if parsed, errParse := url.Parse(trimmed); errParse == nil && parsed.User != nil {
		parsed.User = nil
		return strings.TrimRight(parsed.String(), "/")
	}
	return trimmed
}

// ParseAntigravityModelCapabilityHints decodes a fetchAvailableModels response payload using ojson.
func ParseAntigravityModelCapabilityHints(body []byte) (AntigravityModelCapabilityHints, bool) {
	if len(body) == 0 || !ojson.ValidBytes(body) {
		return AntigravityModelCapabilityHints{}, false
	}
	top := ojson.ParseBytes(body)
	if !top.IsObject() {
		return AntigravityModelCapabilityHints{}, false
	}

	webSearchResult := top.Get("webSearchModelIds")
	webSearchModels := make(map[string]struct{})
	var webSearchItems []ojson.Result
	if webSearchResult.Exists() && webSearchResult.Type != ojson.Null {
		if !webSearchResult.IsArray() {
			return AntigravityModelCapabilityHints{}, false
		}
		webSearchItems = webSearchResult.Array()
		if len(webSearchItems) > antigravityMaxCatalogModels {
			return AntigravityModelCapabilityHints{}, false
		}
		for _, item := range webSearchItems {
			if item.Type != ojson.String {
				return AntigravityModelCapabilityHints{}, false
			}
			if normalized := NormalizeAntigravityModelID(item.Str); normalized != "" {
				webSearchModels[normalized] = struct{}{}
			}
		}
	}

	modelsResult := top.Get("models")
	var modelIDs map[string]struct{}
	var catalog map[string]AntigravityCatalogModel
	var disabledModels map[string]struct{}
	var modelEnums map[string]string
	var thinkingGroups map[string]map[string]int
	var adaptiveThinkingModels map[string]struct{}
	var thoughtCirculationModels map[string]struct{}
	var deferredToolLoadingModels map[string]struct{}
	var midConvDevInstructionsModels map[string]struct{}
	var modelThinkingLevels map[string]string
	if modelsResult.Exists() && modelsResult.Type != ojson.Null {
		if !modelsResult.IsObject() {
			return AntigravityModelCapabilityHints{}, false
		}
		modelMap := modelsResult.Map()
		if len(modelMap) > antigravityMaxCatalogModels {
			return AntigravityModelCapabilityHints{}, false
		}
		modelIDs = make(map[string]struct{}, len(modelMap))
		modelEnums = make(map[string]string)
		catalog = make(map[string]AntigravityCatalogModel)
		disabledModels = make(map[string]struct{})
		for id, entry := range modelMap {
			if unavailableAntigravityCatalogModel(entry) {
				if normalized := NormalizeAntigravityModelID(id); normalized != "" {
					disabledModels[normalized] = struct{}{}
					delete(webSearchModels, normalized)
				}
			}
		}
		for id, entry := range modelMap {
			if _, denied := disabledModels[NormalizeAntigravityModelID(id)]; denied {
				continue
			}
			if normalized := NormalizeAntigravityModelID(id); normalized != "" {
				modelIDs[normalized] = struct{}{}
				if entry.IsObject() {
					if validAntigravityCatalogID(normalized) {
						catalog[normalized] = parseAntigravityCatalogModel(entry)
					}
					if entry.Get("supportsAdaptiveThinking").Type == ojson.True {
						if adaptiveThinkingModels == nil {
							adaptiveThinkingModels = make(map[string]struct{})
						}
						adaptiveThinkingModels[normalized] = struct{}{}
					}
					if entry.Get("supportsThoughtCirculation").Type == ojson.True {
						if thoughtCirculationModels == nil {
							thoughtCirculationModels = make(map[string]struct{})
						}
						thoughtCirculationModels[normalized] = struct{}{}
					}
					if entry.Get("supportsDeferredToolLoading").Type == ojson.True {
						if deferredToolLoadingModels == nil {
							deferredToolLoadingModels = make(map[string]struct{})
						}
						deferredToolLoadingModels[normalized] = struct{}{}
					}
					if entry.Get("supportsMidConversationDeveloperInstructions").Type == ojson.True ||
						entry.Get("supports_mid_conversation_developer_instructions").Type == ojson.True {
						if midConvDevInstructionsModels == nil {
							midConvDevInstructionsModels = make(map[string]struct{})
						}
						midConvDevInstructionsModels[normalized] = struct{}{}
					}
					if level := parseAntigravityModelThinkingLevel(entry); level != "" {
						if modelThinkingLevels == nil {
							modelThinkingLevels = make(map[string]string)
						}
						modelThinkingLevels[normalized] = level
					}
				}
			}
			if id == "" || len(id) > antigravityMaxModelIDBytes {
				continue
			}
			value := entry.Get("model")
			if value.Type == ojson.String && len(value.Str) <= antigravityMaxModelIDBytes && strings.TrimSpace(value.Str) != "" {
				modelEnums[strings.Clone(id)] = strings.Clone(value.Str)
			}
		}
		thinkingGroups = parseAntigravityThinkingGroups(top.Get("groupedModels"), modelMap, disabledModels)
	}

	deprecatedReroutes, deprecatedEnums, okDeprecated := parseAntigravityDeprecatedModels(top)
	if !okDeprecated {
		return AntigravityModelCapabilityHints{}, false
	}

	tieredModelIDs, okTiered := parseAntigravityTieredModelIDs(top, disabledModels)
	if !okTiered {
		return AntigravityModelCapabilityHints{}, false
	}

	return AntigravityModelCapabilityHints{
		CatalogModels:               catalog,
		UnavailableModelIDs:         disabledModels,
		WebSearchModelIDs:           webSearchModels,
		ModelIDs:                    modelIDs,
		ModelEnums:                  modelEnums,
		ThinkingGroups:              thinkingGroups,
		ThinkingWebSearch:           antigravityThinkingWebSearch(thinkingGroups, webSearchItems, disabledModels),
		DeprecatedModelReroutes:     deprecatedReroutes,
		DeprecatedModelEnums:        deprecatedEnums,
		AdaptiveThinkingModelIDs:    adaptiveThinkingModels,
		ThoughtCirculationModelIDs:  thoughtCirculationModels,
		DeferredToolLoadingModelIDs: deferredToolLoadingModels,
		MidConversationDeveloperInstructionsModelIDs: midConvDevInstructionsModels,
		ModelThinkingLevels:                          modelThinkingLevels,
		TieredModelIDs:                               tieredModelIDs,
	}, true
}

// NormalizeAntigravityThinkingLevel converts an Antigravity ModelDetails /
// genai.ThinkingLevel numeric enum or string enum name into its canonical
// lowercase thinking level ("minimal", "low", "medium", "high", "xhigh", "max").
// Numeric 6 and "THINKING_LEVEL_MAX"/"MAX" map to "max" per Hub 2.36.0
// aiplatform_master_content.proto and genai_interactions_thinking.proto.
func NormalizeAntigravityThinkingLevel(raw any) string {
	switch v := raw.(type) {
	case string:
		return antigravitycatalog.NormalizeThinkingLevelString(v)
	case int:
		return antigravitycatalog.NormalizeThinkingLevelInt(int64(v))
	case int32:
		return antigravitycatalog.NormalizeThinkingLevelInt(int64(v))
	case int64:
		return antigravitycatalog.NormalizeThinkingLevelInt(v)
	case float64:
		if math.Trunc(v) != v {
			return ""
		}
		return antigravitycatalog.NormalizeThinkingLevelInt(int64(v))
	default:
		return ""
	}
}

func normalizeAntigravityThinkingLevelInt(v int64) string {
	return antigravitycatalog.NormalizeThinkingLevelInt(v)
}

func parseAntigravityModelThinkingLevel(entry ojson.Result) string {
	node := entry.Get("thinkingLevel")
	if !node.Exists() || node.Type == ojson.Null {
		node = entry.Get("thinking_level")
	}
	if !node.Exists() || node.Type == ojson.Null {
		return ""
	}
	switch node.Type {
	case ojson.String:
		return NormalizeAntigravityThinkingLevel(node.Str)
	case ojson.Number:
		if v, ok := parseOJSONInt64(node); ok {
			return normalizeAntigravityThinkingLevelInt(v)
		}
	}
	return ""
}

func parseAntigravityTieredModelIDList(obj ojson.Result, camelKey, snakeKey string, disabledModels map[string]struct{}) ([]string, bool) {
	field := obj.Get(camelKey)
	if !field.Exists() && snakeKey != "" {
		field = obj.Get(snakeKey)
	}
	if !field.Exists() || field.Type == ojson.Null {
		return nil, true
	}
	if !field.IsArray() {
		return nil, false
	}
	items := field.Array()
	if len(items) > antigravityMaxCatalogModels {
		return nil, false
	}
	var out []string
	seen := make(map[string]struct{}, len(items))
	for _, item := range items {
		if item.Type != ojson.String {
			return nil, false
		}
		norm := NormalizeAntigravityModelID(item.Str)
		if norm == "" {
			continue
		}
		if _, isDisabled := disabledModels[norm]; isDisabled {
			continue
		}
		if _, dup := seen[norm]; dup {
			continue
		}
		seen[norm] = struct{}{}
		out = append(out, norm)
	}
	return out, true
}

func parseAntigravityTieredModelIDs(top ojson.Result, disabledModels map[string]struct{}) (*AntigravityTieredModelConfig, bool) {
	tiered := top.Get("tieredModelIds")
	if !tiered.Exists() {
		tiered = top.Get("tiered_model_ids")
	}
	if !tiered.Exists() || tiered.Type == ojson.Null {
		return nil, true
	}
	if !tiered.IsObject() {
		return nil, false
	}
	flashLite, okFL := parseAntigravityTieredModelIDList(tiered, "flashLite", "flash_lite", disabledModels)
	if !okFL {
		return nil, false
	}
	flash, okF := parseAntigravityTieredModelIDList(tiered, "flash", "", disabledModels)
	if !okF {
		return nil, false
	}
	pro, okP := parseAntigravityTieredModelIDList(tiered, "pro", "", disabledModels)
	if !okP {
		return nil, false
	}
	cfg := &AntigravityTieredModelConfig{
		FlashLite: flashLite,
		Flash:     flash,
		Pro:       pro,
	}
	if cfg.IsEmpty() {
		return nil, true
	}
	return cfg, true
}

func buildPersistedAntigravityTieredModelIDs(cfg *AntigravityTieredModelConfig) map[string]any {
	if cfg.IsEmpty() {
		return nil
	}
	encodeList := func(in []string) []any {
		if len(in) == 0 {
			return nil
		}
		out := make([]any, 0, len(in))
		seen := make(map[string]struct{}, len(in))
		for _, id := range in {
			norm := NormalizeAntigravityModelID(id)
			if norm == "" {
				continue
			}
			if _, dup := seen[norm]; dup {
				continue
			}
			seen[norm] = struct{}{}
			out = append(out, norm)
		}
		return out
	}
	m := make(map[string]any, 3)
	if fl := encodeList(cfg.FlashLite); len(fl) > 0 {
		m["flashLite"] = fl
	}
	if f := encodeList(cfg.Flash); len(f) > 0 {
		m["flash"] = f
	}
	if p := encodeList(cfg.Pro); len(p) > 0 {
		m["pro"] = p
	}
	if len(m) == 0 {
		return nil
	}
	return m
}

func parsePersistedAntigravityTieredModelIDs(raw any) *AntigravityTieredModelConfig {
	rawMap, ok := raw.(map[string]any)
	if !ok || len(rawMap) == 0 {
		return nil
	}
	decodeList := func(val any) []string {
		var out []string
		seen := make(map[string]struct{})
		add := func(s string) {
			norm := NormalizeAntigravityModelID(s)
			if norm == "" {
				return
			}
			if _, dup := seen[norm]; dup {
				return
			}
			seen[norm] = struct{}{}
			out = append(out, norm)
		}
		switch items := val.(type) {
		case []any:
			for _, item := range items {
				if s, okStr := item.(string); okStr {
					add(s)
				}
			}
		case []string:
			for _, s := range items {
				add(s)
			}
		}
		return out
	}
	rawFL := rawMap["flashLite"]
	if rawFL == nil {
		rawFL = rawMap["flash_lite"]
	}
	cfg := &AntigravityTieredModelConfig{
		FlashLite: decodeList(rawFL),
		Flash:     decodeList(rawMap["flash"]),
		Pro:       decodeList(rawMap["pro"]),
	}
	if cfg.IsEmpty() {
		return nil
	}
	return cfg
}

func parseAntigravityDeprecatedModels(top ojson.Result) (map[string]string, map[string]string, bool) {
	deprecatedResult := top.Get("deprecatedModelIds")
	if !deprecatedResult.Exists() {
		deprecatedResult = top.Get("deprecated_model_ids")
	}
	if !deprecatedResult.Exists() || deprecatedResult.Type == ojson.Null {
		return nil, nil, true
	}
	if !deprecatedResult.IsObject() {
		return nil, nil, false
	}
	depMap := deprecatedResult.Map()
	if len(depMap) > antigravityMaxCatalogModels {
		return nil, nil, false
	}
	var reroutes map[string]string
	var enums map[string]string
	for oldID, entry := range depMap {
		if !entry.IsObject() {
			continue
		}
		normOld := NormalizeAntigravityModelID(oldID)
		if normOld == "" {
			continue
		}
		newIDVal := entry.Get("newModelId")
		if !newIDVal.Exists() {
			newIDVal = entry.Get("new_model_id")
		}
		if newIDVal.Type != ojson.String {
			continue
		}
		newID := strings.TrimSpace(newIDVal.Str)
		normNew := NormalizeAntigravityModelID(newID)
		if normNew == "" || normNew == normOld {
			continue
		}
		if reroutes == nil {
			reroutes = make(map[string]string)
		}
		reroutes[normOld] = strings.Clone(newID)
		newEnumVal := entry.Get("newModelEnum")
		if !newEnumVal.Exists() {
			newEnumVal = entry.Get("new_model_enum")
		}
		if newEnumVal.Type == ojson.String {
			newEnum := strings.TrimSpace(newEnumVal.Str)
			if newEnum != "" && len(newEnum) <= antigravityMaxModelIDBytes {
				if enums == nil {
					enums = make(map[string]string)
				}
				enums[normOld] = strings.Clone(newEnum)
			}
		}
	}
	return reroutes, enums, true
}

func antigravityThinkingWebSearch(groups map[string]map[string]int, items []ojson.Result, disabledModels map[string]struct{}) map[string]bool {
	if len(groups) == 0 || len(items) == 0 {
		return nil
	}
	// Grouped variants use exact upstream IDs, unlike registration hints.
	declared := make(map[string]struct{}, len(items))
	for _, item := range items {
		if _, isDisabled := disabledModels[NormalizeAntigravityModelID(item.Str)]; isDisabled {
			continue
		}
		declared[item.Str] = struct{}{}
	}
	var supported map[string]bool
	for group, levels := range groups {
		for level := range levels {
			id := group + "-" + level
			if _, isDisabled := disabledModels[NormalizeAntigravityModelID(id)]; isDisabled {
				continue
			}
			if _, ok := declared[id]; ok {
				if supported == nil {
					supported = make(map[string]bool)
				}
				supported[id] = true
			}
		}
	}
	return supported
}

func parseAntigravityThinkingGroups(groupedModels ojson.Result, models map[string]ojson.Result, disabledModels map[string]struct{}) map[string]map[string]int {
	if !groupedModels.IsObject() || len(models) == 0 {
		return nil
	}
	var groups map[string]map[string]int
	groupedModels.ForEach(func(key, entry ojson.Result) bool {
		group := key.Str
		if group == "" || len(group) >= antigravityMaxModelIDBytes || !entry.IsObject() {
			return true
		}
		declared := entry.Get("supportedThinkingLevels")
		if !declared.IsArray() {
			return true
		}
		var levels map[string]int
		declared.ForEach(func(_, item ojson.Result) bool {
			if !item.IsObject() {
				return true
			}
			suffix := item.Get("thinkingSuffix")
			if suffix.Type != ojson.String || len(group)+1+len(suffix.Str) > antigravityMaxModelIDBytes || !antigravitycatalog.ValidThinkingSuffix(suffix.Str) {
				return true
			}
			level := strings.ToLower(suffix.Str)
			memberID := group + "-" + level
			if _, isDisabled := disabledModels[NormalizeAntigravityModelID(memberID)]; isDisabled {
				return true
			}
			member := models[memberID]
			if !member.IsObject() || member.Get("disabled").Type == ojson.True {
				return true
			}
			// Zero records a declared member that is not eligible as a switch target.
			limit := 0
			if value := member.Get("maxOutputTokens"); value.Type == ojson.Number {
				if n, errLimit := strconv.Atoi(value.Raw); errLimit == nil && n > 0 {
					limit = n
				}
			}
			if levels == nil {
				levels = make(map[string]int)
			}
			levels[strings.Clone(level)] = limit
			return true
		})
		if len(levels) > 0 {
			if groups == nil {
				groups = make(map[string]map[string]int)
			}
			groups[strings.Clone(group)] = levels
		}
		return true
	})
	return groups
}

// BuildPersistedAntigravityCapabilityHints serializes capability hints for storage in auth metadata.
// It returns nil when hints.ModelIDs is nil so unknown catalogs are never persisted as authoritative empty sets.
func BuildPersistedAntigravityCapabilityHints(project, endpoint string, hints AntigravityModelCapabilityHints) map[string]any {
	if hints.ModelIDs == nil {
		return nil
	}
	modelIDs := make([]string, 0, len(hints.ModelIDs))
	for id := range hints.ModelIDs {
		if normalized := NormalizeAntigravityModelID(id); normalized != "" {
			modelIDs = append(modelIDs, normalized)
		}
	}
	slices.Sort(modelIDs)
	modelItems := make([]any, len(modelIDs))
	for i, id := range modelIDs {
		modelItems[i] = id
	}
	value := map[string]any{
		"model_ids": modelItems,
	}
	if len(hints.UnavailableModelIDs) > 0 {
		unavailableIDs := make([]string, 0, len(hints.UnavailableModelIDs))
		for id := range hints.UnavailableModelIDs {
			if normalized := NormalizeAntigravityModelID(id); normalized != "" {
				unavailableIDs = append(unavailableIDs, normalized)
			}
		}
		slices.Sort(unavailableIDs)
		if len(unavailableIDs) > 0 {
			unavailableItems := make([]any, len(unavailableIDs))
			for i, id := range unavailableIDs {
				unavailableItems[i] = id
			}
			value["unavailable_model_ids"] = unavailableItems
		}
	}
	if project = strings.TrimSpace(project); project != "" {
		value["project_id"] = project
	}
	if endpoint = sanitizeAntigravityPersistedEndpoint(endpoint); endpoint != "" {
		value["endpoint"] = endpoint
	}
	if routeFingerprint := strings.TrimSpace(hints.RouteFingerprint); routeFingerprint != "" {
		value["route_fingerprint"] = routeFingerprint
	}
	if grantFingerprint := strings.TrimSpace(hints.GrantFingerprint); grantFingerprint != "" {
		value["grant_fingerprint"] = grantFingerprint
	}
	if !hints.UpdatedAt.IsZero() {
		value["updated_at"] = hints.UpdatedAt.UTC().Format(time.RFC3339)
	}
	if !hints.ExpiresAt.IsZero() {
		value["expires_at"] = hints.ExpiresAt.UTC().Format(time.RFC3339)
	}
	if len(hints.WebSearchModelIDs) > 0 {
		webSearchIDs := make([]string, 0, len(hints.WebSearchModelIDs))
		for id := range hints.WebSearchModelIDs {
			if normalized := NormalizeAntigravityModelID(id); normalized != "" {
				webSearchIDs = append(webSearchIDs, normalized)
			}
		}
		slices.Sort(webSearchIDs)
		if len(webSearchIDs) > 0 {
			webSearchItems := make([]any, len(webSearchIDs))
			for i, id := range webSearchIDs {
				webSearchItems[i] = id
			}
			value["web_search_model_ids"] = webSearchItems
		}
	}
	if len(hints.ThinkingWebSearch) > 0 {
		thinkingWS := make(map[string]any, len(hints.ThinkingWebSearch))
		for id, enabled := range hints.ThinkingWebSearch {
			if normalized := NormalizeAntigravityModelID(id); normalized != "" {
				thinkingWS[normalized] = enabled
			}
		}
		if len(thinkingWS) > 0 {
			value["thinking_web_search"] = thinkingWS
		}
	}
	if len(hints.DeprecatedModelReroutes) > 0 {
		reroutes := make(map[string]any, len(hints.DeprecatedModelReroutes))
		for oldID, newID := range hints.DeprecatedModelReroutes {
			normOld := NormalizeAntigravityModelID(oldID)
			trimmedNew := strings.TrimSpace(newID)
			normNew := NormalizeAntigravityModelID(trimmedNew)
			if normOld != "" && normNew != "" && normNew != normOld {
				reroutes[normOld] = trimmedNew
			}
		}
		if len(reroutes) > 0 {
			value["deprecated_model_reroutes"] = reroutes
		}
	}
	if len(hints.DeprecatedModelEnums) > 0 {
		enums := make(map[string]any, len(hints.DeprecatedModelEnums))
		for oldID, newEnum := range hints.DeprecatedModelEnums {
			normOld := NormalizeAntigravityModelID(oldID)
			trimmedEnum := strings.TrimSpace(newEnum)
			if normOld != "" && trimmedEnum != "" && len(trimmedEnum) <= antigravityMaxModelIDBytes {
				enums[normOld] = trimmedEnum
			}
		}
		if len(enums) > 0 {
			value["deprecated_model_enums"] = enums
		}
	}
	if items := buildPersistedAntigravityModelSet(hints.AdaptiveThinkingModelIDs); len(items) > 0 {
		value["adaptiveThinkingModelIds"] = items
	}
	if items := buildPersistedAntigravityModelSet(hints.ThoughtCirculationModelIDs); len(items) > 0 {
		value["thoughtCirculationModelIds"] = items
	}
	if items := buildPersistedAntigravityModelSet(hints.DeferredToolLoadingModelIDs); len(items) > 0 {
		value["deferredToolLoadingModelIds"] = items
	}
	if items := buildPersistedAntigravityModelSet(hints.MidConversationDeveloperInstructionsModelIDs); len(items) > 0 {
		value["midConversationDeveloperInstructionsModelIds"] = items
	}
	if len(hints.ModelThinkingLevels) > 0 {
		levels := make(map[string]any, len(hints.ModelThinkingLevels))
		for k, v := range hints.ModelThinkingLevels {
			normKey := NormalizeAntigravityModelID(k)
			normVal := NormalizeAntigravityThinkingLevel(v)
			if normKey != "" && normVal != "" {
				levels[normKey] = normVal
			}
		}
		if len(levels) > 0 {
			value["modelThinkingLevels"] = levels
		}
	}
	if len(hints.AICodeExperiences) > 0 {
		exps := make(map[string]any, len(hints.AICodeExperiences))
		for k, v := range hints.AICodeExperiences {
			normKey := NormalizeAntigravityModelID(k)
			trimmedVal := strings.TrimSpace(v)
			if normKey != "" && trimmedVal != "" && len(trimmedVal) <= antigravityMaxModelIDBytes {
				exps[normKey] = trimmedVal
			}
		}
		if len(exps) > 0 {
			value["aicode_experiences"] = exps
		}
	}
	if tier := strings.TrimSpace(hints.AICodeUserTier); tier != "" {
		value["aicode_user_tier"] = tier
		if tierEP := coreauth.AntigravityAICodeEndpointFingerprint(hints.AICodeUserTierEndpoint); tierEP != "" {
			value["aicode_user_tier_endpoint"] = tierEP
		}
	}
	if len(hints.AICodeExperimentFlags) > 0 {
		flags := make(map[string]any, len(hints.AICodeExperimentFlags))
		for k, v := range hints.AICodeExperimentFlags {
			if trimmedKey := strings.TrimSpace(k); trimmedKey != "" {
				flags[trimmedKey] = v
			}
		}
		if len(flags) > 0 {
			value["aicode_experiment_flags"] = flags
		}
	}
	if endpointFP := coreauth.AntigravityAICodeEndpointFingerprint(hints.AICodeCatalogEndpoint); endpointFP != "" {
		value["aicode_catalog_endpoint"] = endpointFP
	}
	if hints.AICodeFlagsLoaded {
		value["aicode_flags_loaded"] = true
	}
	if !hints.TieredModelIDs.IsEmpty() {
		if persistedTiered := buildPersistedAntigravityTieredModelIDs(hints.TieredModelIDs); len(persistedTiered) > 0 {
			value["tieredModelIds"] = persistedTiered
		}
	}
	if !hints.AICodeSurfaceConfig.IsEmpty() {
		if persistedSC := buildPersistedAICodeSurfaceConfig(hints.AICodeSurfaceConfig); len(persistedSC) > 0 {
			value["aicode_surface_config"] = persistedSC
		}
	}
	if persistedCatalog := buildPersistedAntigravityCatalogModels(hints.CatalogModels, hints.ModelIDs); len(persistedCatalog) > 0 {
		value["catalog_models"] = persistedCatalog
	}
	if items := buildPersistedAntigravityModelSet(hints.UnavailableModelIDs); len(items) > 0 {
		value["unavailable_model_ids"] = items
	}
	return value
}

func buildPersistedAntigravityModelSet(set map[string]struct{}) []any {
	if len(set) == 0 {
		return nil
	}
	ids := make([]string, 0, len(set))
	for id := range set {
		if normalized := NormalizeAntigravityModelID(id); normalized != "" {
			ids = append(ids, normalized)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	slices.Sort(ids)
	items := make([]any, len(ids))
	for i, id := range ids {
		items[i] = id
	}
	return items
}

// ParsePersistedAntigravityCapabilityHints extracts and validates persisted capability hints from auth metadata.
func ParsePersistedAntigravityCapabilityHints(metadata map[string]any, expectedProject, expectedEndpoint string) (AntigravityModelCapabilityHints, bool) {
	if metadata == nil {
		return AntigravityModelCapabilityHints{}, false
	}
	raw, ok := metadata[AntigravityPersistedHintsMetaKey]
	if !ok || raw == nil {
		return AntigravityModelCapabilityHints{}, false
	}
	rawMap, ok := raw.(map[string]any)
	if !ok {
		return AntigravityModelCapabilityHints{}, false
	}
	persistedProject, _ := rawMap["project_id"].(string)
	persistedEndpoint, _ := rawMap["endpoint"].(string)
	if strings.TrimSpace(persistedProject) != strings.TrimSpace(expectedProject) {
		return AntigravityModelCapabilityHints{}, false
	}
	if sanitizeAntigravityPersistedEndpoint(persistedEndpoint) != sanitizeAntigravityPersistedEndpoint(expectedEndpoint) {
		return AntigravityModelCapabilityHints{}, false
	}
	rawModels, hasModels := rawMap["model_ids"]
	if !hasModels || rawModels == nil {
		return AntigravityModelCapabilityHints{}, false
	}
	modelIDs, ok := parsePersistedAntigravityModelSet(rawModels)
	if !ok {
		return AntigravityModelCapabilityHints{}, false
	}
	webSearchModels := make(map[string]struct{})
	if rawWebSearch, hasWebSearch := rawMap["web_search_model_ids"]; hasWebSearch && rawWebSearch != nil {
		parsedWebSearch, okWebSearch := parsePersistedAntigravityModelSet(rawWebSearch)
		if !okWebSearch {
			return AntigravityModelCapabilityHints{}, false
		}
		webSearchModels = parsedWebSearch
	}
	routeFingerprint, _ := rawMap["route_fingerprint"].(string)
	grantFingerprint, _ := rawMap["grant_fingerprint"].(string)
	var thinkingWebSearch map[string]bool
	if rawThinkingWS := parsePersistedAntigravityBoolMap(rawMap["thinking_web_search"]); len(rawThinkingWS) > 0 {
		thinkingWebSearch = make(map[string]bool, len(rawThinkingWS))
		for id, enabled := range rawThinkingWS {
			if normalized := NormalizeAntigravityModelID(id); normalized != "" {
				thinkingWebSearch[normalized] = enabled
			}
		}
		if len(thinkingWebSearch) == 0 {
			thinkingWebSearch = nil
		}
	}
	unavailableModelIDs := parsePersistedOptionalAntigravityModelSet(rawMap, "unavailableModelIds", "unavailable_model_ids")
	deprecatedReroutes := parsePersistedAntigravityStringMap(rawMap["deprecated_model_reroutes"], true)
	deprecatedEnums := parsePersistedAntigravityStringMap(rawMap["deprecated_model_enums"], false)
	adaptiveThinking := parsePersistedOptionalAntigravityModelSet(rawMap, "adaptiveThinkingModelIds", "adaptive_thinking_model_ids")
	thoughtCirculation := parsePersistedOptionalAntigravityModelSet(rawMap, "thoughtCirculationModelIds", "thought_circulation_model_ids")
	deferredToolLoading := parsePersistedOptionalAntigravityModelSet(rawMap, "deferredToolLoadingModelIds", "deferred_tool_loading_model_ids")
	midConvDevInstructions := parsePersistedOptionalAntigravityModelSet(rawMap, "midConversationDeveloperInstructionsModelIds", "mid_conversation_developer_instructions_model_ids")
	rawThinkingLevels := rawMap["modelThinkingLevels"]
	if rawThinkingLevels == nil {
		rawThinkingLevels = rawMap["model_thinking_levels"]
	}
	modelThinkingLevels := parsePersistedAntigravityThinkingLevelMap(rawThinkingLevels)
	rawTieredModelIDs := rawMap["tieredModelIds"]
	if rawTieredModelIDs == nil {
		rawTieredModelIDs = rawMap["tiered_model_ids"]
	}
	tieredModelIDs := parsePersistedAntigravityTieredModelIDs(rawTieredModelIDs)
	aicodeExperiences := parsePersistedAntigravityStringMap(rawMap["aicode_experiences"], false)
	aicodeUserTier, _ := rawMap["aicode_user_tier"].(string)
	aicodeUserTierEndpoint, _ := rawMap["aicode_user_tier_endpoint"].(string)
	aicodeFlags := parsePersistedAntigravityBoolMap(rawMap["aicode_experiment_flags"])
	aicodeFlagsLoaded, _ := rawMap["aicode_flags_loaded"].(bool)
	aicodeSurfaceConfig := parsePersistedAICodeSurfaceConfig(rawMap["aicode_surface_config"])
	persistedAICodeCatalogEndpoint, _ := rawMap["aicode_catalog_endpoint"].(string)
	catalogModels := parsePersistedAntigravityCatalogModels(rawMap["catalog_models"], modelIDs)
	unavailableModelIDs := parsePersistedOptionalAntigravityModelSet(rawMap, "unavailable_model_ids", "unavailableModelIds")
	return AntigravityModelCapabilityHints{
		CatalogModels:                                catalogModels,
		UnavailableModelIDs:                          unavailableModelIDs,
		ModelIDs:                                     modelIDs,
		UnavailableModelIDs:                          unavailableModelIDs,
		WebSearchModelIDs:                            webSearchModels,
		ThinkingWebSearch:                            thinkingWebSearch,
		DeprecatedModelReroutes:                      deprecatedReroutes,
		DeprecatedModelEnums:                         deprecatedEnums,
		AdaptiveThinkingModelIDs:                     adaptiveThinking,
		ThoughtCirculationModelIDs:                   thoughtCirculation,
		DeferredToolLoadingModelIDs:                  deferredToolLoading,
		MidConversationDeveloperInstructionsModelIDs: midConvDevInstructions,
		ModelThinkingLevels:                          modelThinkingLevels,
		TieredModelIDs:                               tieredModelIDs,
		AICodeExperiences:                            aicodeExperiences,
		AICodeSurfaceConfig:                          aicodeSurfaceConfig,
		AICodeUserTier:                               strings.TrimSpace(aicodeUserTier),
		AICodeUserTierEndpoint:                       coreauth.AntigravityAICodeEndpointFingerprint(aicodeUserTierEndpoint),
		AICodeCatalogEndpoint:                        coreauth.AntigravityAICodeEndpointFingerprint(persistedAICodeCatalogEndpoint),
		AICodeExperimentFlags:                        aicodeFlags,
		AICodeFlagsLoaded:                            aicodeFlagsLoaded,
		UpdatedAt:                                    parsePersistedAntigravityTime(rawMap["updated_at"]),
		ExpiresAt:                                    parsePersistedAntigravityTime(rawMap["expires_at"]),
		RouteFingerprint:                             strings.TrimSpace(routeFingerprint),
		GrantFingerprint:                             strings.TrimSpace(grantFingerprint),
	}, true
}

func parsePersistedAntigravityThinkingLevelMap(raw any) map[string]string {
	if raw == nil {
		return nil
	}
	var out map[string]string
	add := func(k string, v any) {
		normKey := NormalizeAntigravityModelID(k)
		normLevel := NormalizeAntigravityThinkingLevel(v)
		if normKey == "" || normLevel == "" {
			return
		}
		if out == nil {
			out = make(map[string]string)
		}
		out[normKey] = normLevel
	}
	switch entries := raw.(type) {
	case map[string]any:
		for k, v := range entries {
			add(k, v)
		}
	case map[string]string:
		for k, v := range entries {
			add(k, v)
		}
	}
	return out
}

func parsePersistedAntigravityStringMap(raw any, rejectSelfReroute bool) map[string]string {
	if raw == nil {
		return nil
	}
	var out map[string]string
	add := func(k, v string) {
		normKey := NormalizeAntigravityModelID(k)
		trimmedVal := strings.TrimSpace(v)
		if normKey == "" || trimmedVal == "" || len(trimmedVal) > antigravityMaxModelIDBytes {
			return
		}
		if rejectSelfReroute {
			normVal := NormalizeAntigravityModelID(trimmedVal)
			if normVal == "" || normVal == normKey {
				return
			}
		}
		if out == nil {
			out = make(map[string]string)
		}
		out[normKey] = strings.Clone(trimmedVal)
	}
	switch entries := raw.(type) {
	case map[string]any:
		for k, v := range entries {
			if s, ok := v.(string); ok {
				add(k, s)
			}
		}
	case map[string]string:
		for k, v := range entries {
			add(k, v)
		}
	}
	return out
}

func parsePersistedAntigravityTime(raw any) time.Time {
	value, ok := raw.(string)
	if !ok {
		return time.Time{}
	}
	value = strings.TrimSpace(value)
	if value == "" {
		return time.Time{}
	}
	parsed, errParse := time.Parse(time.RFC3339Nano, value)
	if errParse != nil {
		return time.Time{}
	}
	return parsed.UTC()
}

func parsePersistedAntigravityModelSet(raw any) (map[string]struct{}, bool) {
	switch items := raw.(type) {
	case []any:
		set := make(map[string]struct{}, len(items))
		for _, item := range items {
			s, ok := item.(string)
			if !ok {
				return nil, false
			}
			if normalized := NormalizeAntigravityModelID(s); normalized != "" {
				set[normalized] = struct{}{}
			}
		}
		return set, true
	case []string:
		set := make(map[string]struct{}, len(items))
		for _, s := range items {
			if normalized := NormalizeAntigravityModelID(s); normalized != "" {
				set[normalized] = struct{}{}
			}
		}
		return set, true
	default:
		return nil, false
	}
}

func buildPersistedAntigravityCatalogModels(catalog map[string]AntigravityCatalogModel, modelIDs map[string]struct{}) map[string]any {
	if len(catalog) == 0 || len(modelIDs) == 0 {
		return nil
	}
	allowed := make(map[string]struct{}, len(modelIDs))
	for id := range modelIDs {
		if normalized := NormalizeAntigravityModelID(id); normalized != "" {
			allowed[normalized] = struct{}{}
		}
	}
	keys := make([]string, 0, len(catalog))
	byNorm := make(map[string]AntigravityCatalogModel, len(catalog))
	for id, model := range catalog {
		normID := NormalizeAntigravityModelID(id)
		if normID == "" || !validAntigravityCatalogID(normID) {
			continue
		}
		if _, ok := allowed[normID]; !ok {
			continue
		}
		if _, exists := byNorm[normID]; !exists {
			keys = append(keys, normID)
		}
		byNorm[normID] = model
	}
	if len(keys) == 0 {
		return nil
	}
	slices.Sort(keys)
	if len(keys) > antigravityMaxCatalogModels {
		keys = keys[:antigravityMaxCatalogModels]
	}
	out := make(map[string]any, len(keys))
	for _, id := range keys {
		model := byNorm[id]
		entry := make(map[string]any)
		if displayName := catalogText(model.DisplayName); displayName != "" {
			entry["display_name"] = displayName
		}
		if description := catalogText(model.Description); description != "" {
			entry["description"] = description
		}
		if limit := catalogLimit(int64(model.InputTokenLimit)); limit > 0 {
			entry["input_token_limit"] = limit
		}
		if limit := catalogLimit(int64(model.OutputTokenLimit)); limit > 0 {
			entry["output_token_limit"] = limit
		}
		if modalities := sanitizePersistedCatalogModalities(model.InputModalities); len(modalities) > 0 {
			entry["input_modalities"] = stringsToAnySlice(modalities)
		}
		if modalities := sanitizePersistedCatalogModalities(model.OutputModalities); len(modalities) > 0 {
			entry["output_modalities"] = stringsToAnySlice(modalities)
		}
		if levels := sanitizePersistedCatalogThinkingLevels(model.ThinkingLevels); len(levels) > 0 {
			entry["thinking_levels"] = stringsToAnySlice(levels)
		}
		out[id] = entry
	}
	return out
}

func parsePersistedAntigravityCatalogModels(raw any, modelIDs map[string]struct{}) map[string]AntigravityCatalogModel {
	if raw == nil || len(modelIDs) == 0 {
		return nil
	}
	rawMap, ok := raw.(map[string]any)
	if !ok || len(rawMap) == 0 || len(rawMap) > antigravityMaxCatalogModels {
		return nil
	}
	var out map[string]AntigravityCatalogModel
	for id, rawEntry := range rawMap {
		normID := NormalizeAntigravityModelID(id)
		if normID == "" || !validAntigravityCatalogID(normID) {
			continue
		}
		if _, ok := modelIDs[normID]; !ok {
			continue
		}
		entryMap, ok := rawEntry.(map[string]any)
		if !ok {
			continue
		}
		displayName, _ := entryMap["display_name"].(string)
		description, _ := entryMap["description"].(string)
		inLimit, _ := parsePersistedAntigravityInt64(entryMap["input_token_limit"])
		outLimit, _ := parsePersistedAntigravityInt64(entryMap["output_token_limit"])
		model := AntigravityCatalogModel{
			DisplayName:      catalogText(displayName),
			Description:      catalogText(description),
			InputTokenLimit:  catalogLimit(inLimit),
			OutputTokenLimit: catalogLimit(outLimit),
			InputModalities:  sanitizePersistedCatalogModalities(parsePersistedAntigravityStringSlice(entryMap["input_modalities"])),
			OutputModalities: sanitizePersistedCatalogModalities(parsePersistedAntigravityStringSlice(entryMap["output_modalities"])),
			ThinkingLevels:   sanitizePersistedCatalogThinkingLevels(parsePersistedAntigravityStringSlice(entryMap["thinking_levels"])),
		}
		if out == nil {
			out = make(map[string]AntigravityCatalogModel, len(rawMap))
		}
		out[normID] = model
	}
	return out
}

func parsePersistedAntigravityInt64(raw any) (int64, bool) {
	switch v := raw.(type) {
	case int:
		return int64(v), true
	case int64:
		return v, true
	case int32:
		return int64(v), true
	case uint:
		if uint64(v) > math.MaxInt64 {
			return 0, false
		}
		return int64(v), true
	case uint64:
		if v > math.MaxInt64 {
			return 0, false
		}
		return int64(v), true
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) || math.Trunc(v) != v || v < math.MinInt64 || v > float64(math.MaxInt64) {
			return 0, false
		}
		return int64(v), true
	case string:
		parsed, errParse := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		if errParse != nil {
			return 0, false
		}
		return parsed, true
	case interface{ Int64() (int64, error) }:
		parsed, errParse := v.Int64()
		if errParse != nil {
			return 0, false
		}
		return parsed, true
	default:
		return 0, false
	}
}

func stringsToAnySlice(items []string) []any {
	out := make([]any, len(items))
	for i, item := range items {
		out[i] = item
	}
	return out
}

func parsePersistedAntigravityStringSlice(raw any) []string {
	switch items := raw.(type) {
	case []any:
		out := make([]string, 0, len(items))
		for _, item := range items {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	case []string:
		return items
	default:
		return nil
	}
}

func sanitizePersistedCatalogModalities(modalities []string) []string {
	if len(modalities) == 0 {
		return nil
	}
	var out []string
	for _, raw := range modalities {
		kind := strings.ToLower(strings.TrimSpace(raw))
		switch kind {
		case "image", "audio", "video", "text", "document":
		default:
			continue
		}
		if !slices.Contains(out, kind) {
			out = append(out, kind)
		}
	}
	slices.Sort(out)
	return out
}

func sanitizePersistedCatalogThinkingLevels(levels []string) []string {
	if len(levels) == 0 {
		return nil
	}
	var out []string
	for _, raw := range levels {
		if level := NormalizeAntigravityThinkingLevel(raw); level != "" && !slices.Contains(out, level) {
			out = append(out, level)
		}
	}
	return out
}

// AICodeProbeRequest configures a single-shot GET /v1alpha:fetch* control-plane probe
// against aicode.googleapis.com using a downscoped auth/aicode Bearer token.
type AICodeProbeRequest struct {
	EndpointURL   string // Optional complete target URL, overriding BaseURL and the operation path.
	BaseURL       string
	ProxyURL      string
	AccessToken   string
	QuotaProject  string
	UserAgent     string
	RequestReason string
	AuthMode      string
	HTTPClient    *http.Client
}

// AICodeUpgradeSubscription holds subscription upgrade metadata from FetchLicenses.
type AICodeUpgradeSubscription struct {
	Text       string
	URL        string
	ButtonText string
}

// AICodeLicense represents one license entry returned by GET /v1alpha:fetchLicenses.
type AICodeLicense struct {
	UserTier            string
	TierDisplayName     string
	UpgradeSubscription *AICodeUpgradeSubscription
}

// AICodeLicensesResponse holds the parsed response from GET /v1alpha:fetchLicenses.
type AICodeLicensesResponse struct {
	UserTier string
	Licenses []AICodeLicense
	RawBody  []byte
}

// PrimaryUserTier returns the first non-empty userTier across Licenses,
// falling back to the top-level UserTier field.
func (r *AICodeLicensesResponse) PrimaryUserTier() string {
	if r == nil {
		return ""
	}
	for _, lic := range r.Licenses {
		if tier := strings.TrimSpace(lic.UserTier); tier != "" {
			return tier
		}
	}
	return strings.TrimSpace(r.UserTier)
}

// AICodeQuotaBucket represents a quota summary bucket from GET /v1alpha:fetchQuotaStatus.
type AICodeQuotaBucket struct {
	BucketID             string
	DisplayName          string
	Description          string
	RefreshWindowLabel   string
	Window               string
	RemainingFraction    float64
	HasRemainingFraction bool
	RemainingAmount      *int64
	Disabled             bool
	ResetTime            string
}

// AICodeQuotaGroup groups quota summary buckets from GET /v1alpha:fetchQuotaStatus.
type AICodeQuotaGroup struct {
	DisplayName string
	Description string
	Buckets     []AICodeQuotaBucket
}

// AICodeOverageInfo represents overageInfo in business FetchQuotaStatusResponse.
type AICodeOverageInfo struct {
	Enabled bool
}

// AICodeBankedQuotaReset represents a banked quota reset entry from GET /v1alpha:fetchQuotaStatus.
type AICodeBankedQuotaReset struct {
	ResetID          string
	DisplayLabel     string
	ExpireTime       string
	Claimable        bool
	IneligibleReason string
	RemainingCount   int
	BucketIDs        []string
}

// AICodeQuotaSummary represents quotaSummary in FetchQuotaStatusResponse.
type AICodeQuotaSummary struct {
	Description  string
	Groups       []AICodeQuotaGroup
	BankedResets []AICodeBankedQuotaReset
}

// AICodeCredit represents a credit balance entry in FetchQuotaStatusResponse.
type AICodeCredit struct {
	CreditType             string
	CreditAmount           int64
	MinimumUsableCreditAmt int64
}

// AICodeModelBucketInfo represents a per-model bucket entry in FetchQuotaStatusResponse.
type AICodeModelBucketInfo struct {
	RemainingFraction float64
	ResetTime         string
	QuotaType         string
	ModelID           string
	DisplayName       string
}

// AICodeQuotaStatusResponse holds the parsed response from GET /v1alpha:fetchQuotaStatus
// for both consumer (aicode) and business (businessaicode) schemas.
type AICodeQuotaStatusResponse struct {
	Buckets          []AICodeModelBucketInfo
	QuotaSummary     *AICodeQuotaSummary
	AvailableCredits []AICodeCredit
	Groups           []AICodeQuotaGroup
	Description      string
	OverageInfo      *AICodeOverageInfo
	RawBody          []byte
}

// AICodeClaimBankedQuotaResetResponse holds the parsed response from POST /v1alpha:claimBankedQuotaReset.
type AICodeClaimBankedQuotaResetResponse struct {
	QuotaSummary *AICodeQuotaSummary
	RawBody      []byte
}

// AICodeExperienceGroup holds available experience names and the default experience
// for a surface category in FetchConfigResponse.SurfaceConfig.
type AICodeExperienceGroup = coreauth.AntigravityAICodeExperienceGroup

// AICodeSurfaceConfig holds the request surface defaults from fetchConfig.
type AICodeSurfaceConfig = coreauth.AntigravityAICodeSurfaceConfig

type AICodeExperimentFlag struct {
	Name            string
	BoolValue       *bool
	FloatValue      *float64
	IntValue        *int64
	StringValue     *string
	Int32ListValue  []int32
	Int64ListValue  []int64
	StringListValue []string
}

// AICodeConfigModel represents a model entry in FetchConfigResponse.
// AICodeCatalogGenerationConfig holds advertised defaults, not request overrides.
type AICodeCatalogGenerationConfig struct {
	MaxOutputTokens int
	ThinkingLevel   string
	ThinkingBudget  *int32
	IncludeThoughts *bool
}

type AICodeConfigModel struct {
	GenerationConfig                             *AICodeCatalogGenerationConfig
	ClientModelEnumName                          string
	Unavailable                                  bool
	ModelID                                      string
	Name                                         string
	DisplayName                                  string
	BaseModelID                                  string
	Version                                      string
	Description                                  string
	InputTokenLimit                              int
	OutputTokenLimit                             int
	SupportedThinkingLevels                      []string
	SupportedFeatures                            []string
	ModelProvider                                string
	AgySupportedMimeTypes                        []string
	Disabled                                     bool
	SupportsAdaptiveThinking                     bool
	SupportsThoughtCirculation                   bool
	SupportsDeferredToolLoading                  bool
	SupportsMidConversationDeveloperInstructions bool
}

// AICodeExperience represents an available experience in FetchConfigResponse.
type AICodeExperience struct {
	Name                string
	Model               AICodeConfigModel
	ClientModelEnumName string
	Disabled            bool
	HasSurfaceConfig    bool
}

// AICodeConfigResponse holds the parsed response from GET /v1alpha:fetchConfig.
type AICodeConfigResponse struct {
	EnabledExperimentIDs []int32
	ExperimentFlags      []AICodeExperimentFlag
	BoolFlags            map[string]bool
	AvailableExperiences []AICodeExperience
	AvailableModels      []AICodeConfigModel
	SurfaceConfig        *AICodeSurfaceConfig
	ModelToExperience    map[string]string
	RawBody              []byte
}

// canonicalizeAICodeBoolFlags normalizes boolean experiment flags into a single
// canonical map. Duplicate entries with conflicting boolean values return ok=false
// so contradictory payloads are rejected as parse/transient errors.
func canonicalizeAICodeBoolFlags(flags []AICodeExperimentFlag) (map[string]bool, bool) {
	if len(flags) == 0 {
		return nil, true
	}
	var out map[string]bool
	for _, flag := range flags {
		name := strings.TrimSpace(flag.Name)
		if name == "" {
			continue
		}
		var (
			val bool
			ok  bool
		)
		if flag.BoolValue != nil {
			val, ok = *flag.BoolValue, true
		} else if flag.StringValue != nil {
			val, ok = parseStrictBoolString(*flag.StringValue)
		}
		if !ok {
			continue
		}
		if out == nil {
			out = make(map[string]bool)
		}
		if existing, exists := out[name]; exists && existing != val {
			return nil, false
		}
		out[name] = val
	}
	return out, true
}

func (r *AICodeConfigResponse) resolvedBoolFlags() map[string]bool {
	if r == nil {
		return nil
	}
	if r.BoolFlags != nil {
		return r.BoolFlags
	}
	canonical, ok := canonicalizeAICodeBoolFlags(r.ExperimentFlags)
	if !ok {
		return nil
	}
	return canonical
}

// BoolFlag returns the boolean value of an exact-name Mendel experiment flag.
func (r *AICodeConfigResponse) BoolFlag(name string) (bool, bool) {
	trimmedName := strings.TrimSpace(name)
	if trimmedName == "" {
		return false, false
	}
	flags := r.resolvedBoolFlags()
	if len(flags) == 0 {
		return false, false
	}
	val, ok := flags[trimmedName]
	return val, ok
}

// IntFlag returns the int64 value of an exact-name Mendel experiment flag.
func (r *AICodeConfigResponse) IntFlag(name string) (int64, bool) {
	if r == nil {
		return 0, false
	}
	trimmedName := strings.TrimSpace(name)
	if trimmedName == "" {
		return 0, false
	}
	for _, flag := range r.ExperimentFlags {
		if flag.Name != trimmedName {
			continue
		}
		if flag.IntValue != nil {
			return *flag.IntValue, true
		}
		if flag.StringValue != nil {
			if v, errParse := strconv.ParseInt(strings.TrimSpace(*flag.StringValue), 10, 64); errParse == nil {
				return v, true
			}
		}
	}
	return 0, false
}

// StringFlag returns the string value of an exact-name Mendel experiment flag.
func (r *AICodeConfigResponse) StringFlag(name string) (string, bool) {
	if r == nil {
		return "", false
	}
	trimmedName := strings.TrimSpace(name)
	if trimmedName == "" {
		return "", false
	}
	for _, flag := range r.ExperimentFlags {
		if flag.Name != trimmedName {
			continue
		}
		if flag.StringValue != nil {
			return *flag.StringValue, true
		}
	}
	return "", false
}

// SetBoolFlag sets or updates an exact-name boolean Mendel experiment flag.
func (r *AICodeConfigResponse) SetBoolFlag(name string, value bool) {
	if r == nil {
		return
	}
	trimmedName := strings.TrimSpace(name)
	if trimmedName == "" {
		return
	}
	v := value
	replacement := AICodeExperimentFlag{
		Name:      trimmedName,
		BoolValue: &v,
	}
	replaced := false
	filtered := r.ExperimentFlags[:0]
	for _, flag := range r.ExperimentFlags {
		if strings.TrimSpace(flag.Name) == trimmedName {
			if !replaced {
				filtered = append(filtered, replacement)
				replaced = true
			}
			continue
		}
		filtered = append(filtered, flag)
	}
	if !replaced {
		filtered = append(filtered, replacement)
	}
	r.ExperimentFlags = filtered
	if r.BoolFlags != nil {
		r.BoolFlags[trimmedName] = value
	}
}

// ExperimentBoolFlags extracts all boolean experiment flags into a freshly allocated map,
// returning nil when no boolean flags are present.
func (r *AICodeConfigResponse) ExperimentBoolFlags() map[string]bool {
	flags := r.resolvedBoolFlags()
	if len(flags) == 0 {
		return nil
	}
	return maps.Clone(flags)
}

func (req AICodeProbeRequest) endpointURL(path string) string {
	if target := strings.TrimSpace(req.EndpointURL); target != "" {
		return target
	}
	base := strings.TrimRight(strings.TrimSpace(req.BaseURL), "/")
	if base == "" {
		base = AntigravityAICodeBaseURL
	}
	return base + path
}

// NewRequest builds the selected AICode operation without sending it. A full
// endpoint override is useful for hosts with separate per-operation routes.
func (req AICodeProbeRequest) NewRequest(ctx context.Context, path string, body []byte) (*http.Request, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	accessToken := strings.TrimSpace(req.AccessToken)
	if accessToken == "" {
		return nil, errors.New("aicode: missing access token")
	}
	method := http.MethodGet
	switch path {
	case AntigravityAICodeFetchConfigPath, AntigravityAICodeFetchLicensesPath, AntigravityAICodeFetchQuotaStatusPath:
	case AntigravityAICodeClaimBankedQuotaResetPath:
		method = http.MethodPost
	default:
		return nil, errors.New("aicode: unknown operation")
	}
	target := req.endpointURL(path)
	var bodyReader io.Reader
	if len(body) > 0 {
		bodyReader = bytes.NewReader(body)
	}
	httpReq, errReq := http.NewRequestWithContext(ctx, method, target, bodyReader)
	if errReq != nil {
		return nil, errReq
	}
	userAgent := strings.TrimSpace(req.UserAgent)
	if userAgent == "" {
		userAgent = AntigravityUserAgent()
	}
	httpReq.Header.Set("Authorization", "Bearer "+accessToken)
	httpReq.Header.Set("User-Agent", userAgent)
	if method == http.MethodPost {
		httpReq.Header.Set("Content-Type", "application/json")
	}
	if path == AntigravityAICodeClaimBankedQuotaResetPath {
		httpReq.Header.Set("X-Goog-Api-Client", antigravity.AICodeGoogAPIClientHeader())
	}
	if project := antigravity.NormalizeQuotaProjectID(req.QuotaProject); project != "" {
		if path == AntigravityAICodeFetchQuotaStatusPath && IsBusinessAICodeBaseURL(target) {
			query := httpReq.URL.Query()
			query.Set("parent", "projects/"+project)
			httpReq.URL.RawQuery = query.Encode()
		}
		if !antigravity.ShouldOmitAntigravityUserProjectHeader(req.AuthMode, target) {
			httpReq.Header.Set("X-Goog-User-Project", project)
		}
	}
	if reason := strings.TrimSpace(req.RequestReason); reason != "" && !strings.ContainsAny(reason, "\r\n") {
		httpReq.Header.Set("X-Goog-Request-Reason", reason)
	}

	return httpReq, nil
}

func doAICodeProbeRequest(ctx context.Context, req AICodeProbeRequest, path string, body []byte) ([]byte, AntigravityProbeStatus, error) {
	httpReq, errReq := req.NewRequest(ctx, path, body)
	if errReq != nil {
		if strings.TrimSpace(req.AccessToken) == "" {
			return nil, AntigravityProbeStatusUnauthorized, fmt.Errorf("aicode probe %s: missing access token", path)
		}
		return nil, AntigravityProbeStatusTransientError, fmt.Errorf("aicode probe %s: create request: %w", path, errReq)
	}

	client := req.HTTPClient
	if client == nil {
		transport, errProxy := newAntigravityProbeTransport(req.ProxyURL)
		if errProxy != nil {
			return nil, AntigravityProbeStatusTransientError, fmt.Errorf("aicode probe %s: build transport: %w", path, errProxy)
		}
		client = &http.Client{
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
		if transport != nil {
			client.Transport = transport
			defer transport.CloseIdleConnections()
		}
	} else {
		// Copy caller options but never forward a credential to a redirect target.
		copyClient := *client
		copyClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		client = &copyClient
	}

	resp, errDo := client.Do(httpReq)
	if errDo != nil {
		return nil, AntigravityProbeStatusTransientError, fmt.Errorf("aicode probe %s: execute request: %w", path, errDo)
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.Debugf("aicode probe %s: response close failed: %v", path, errClose)
		}
	}()

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		const maxErrBytes = 64 << 10
		errBody, errRead := io.ReadAll(io.LimitReader(resp.Body, maxErrBytes))
		if errRead != nil {
			return nil, classifyGoogleRPCProbeStatus(resp.StatusCode, 0, "", false), fmt.Errorf("aicode probe %s: read error response: %w", path, errRead)
		}
		rpcErr, hasRPC := antigravity.ParseGoogleInBandRPCError(errBody)
		status := ClassifyAntigravityAICodeProbe(resp.StatusCode, rpcErr, hasRPC, errBody)
		return nil, status, &antigravity.HTTPStatusError{
			StatusCodeValue: resp.StatusCode,
			Message:         fmt.Sprintf("aicode probe %s failed with status %d: %s", path, resp.StatusCode, strings.TrimSpace(string(errBody))),
			Body:            append([]byte(nil), errBody...),
		}
	}

	const maxProbeBytes = 8 << 20
	data, errRead := io.ReadAll(io.LimitReader(resp.Body, maxProbeBytes+1))
	if errRead != nil || len(data) > maxProbeBytes {
		return nil, AntigravityProbeStatusTransientError, fmt.Errorf("aicode probe %s: read response body failed", path)
	}
	if rpcErr, hasErr := antigravity.ParseGoogleInBandRPCError(data); hasErr {
		status := ClassifyAntigravityAICodeProbe(0, rpcErr, true, data)
		return nil, status, &antigravity.HTTPStatusError{
			StatusCodeValue: antigravity.MapGoogleRPCErrorToHTTPCode(rpcErr.Code, rpcErr.Status, rpcErr.IsScopeInsufficient),
			Message:         fmt.Sprintf("aicode probe %s returned in-band RPC error (%s)", path, rpcErr.Summary()),
			Body:            append([]byte(nil), data...),
		}
	}
	return data, AntigravityProbeStatusSuccess, nil
}

// FetchAICodeLicenses invokes GET /v1alpha:fetchLicenses to discover the account's userTier and licenses.
func FetchAICodeLicenses(ctx context.Context, req AICodeProbeRequest) (*AICodeLicensesResponse, AntigravityProbeStatus, error) {
	data, status, errGet := doAICodeProbeRequest(ctx, req, AntigravityAICodeFetchLicensesPath, nil)
	if errGet != nil {
		return nil, status, errGet
	}
	parsed, ok := ParseAICodeLicenses(data)
	if !ok {
		return nil, AntigravityProbeStatusTransientError, fmt.Errorf("aicode fetchLicenses: invalid JSON response")
	}
	if parsed.PrimaryUserTier() == "" {
		return nil, AntigravityProbeStatusTransientError, fmt.Errorf("AI Code FetchLicenses response is missing userTier")
	}
	return parsed, AntigravityProbeStatusSuccess, nil
}

// ParseAICodeLicenses decodes a GET /v1alpha:fetchLicenses JSON payload using ojson.
func ParseAICodeLicenses(body []byte) (*AICodeLicensesResponse, bool) {
	if len(body) == 0 || !ojson.ValidBytes(body) {
		return nil, false
	}
	top := ojson.ParseBytes(body)
	if !top.IsObject() {
		return nil, false
	}
	out := &AICodeLicensesResponse{
		RawBody: bytes.Clone(body),
	}
	if licenses := top.Get("licenses"); licenses.Exists() {
		if !licenses.IsArray() {
			return nil, false
		}
		for _, item := range licenses.Array() {
			if !item.IsObject() {
				return nil, false
			}
			userTier, _, okTier := parseAICodeProtoFieldPair(item, "userTier", "user_tier", parseOJSONStringValue)
			if !okTier {
				return nil, false
			}
			tierDisplayName, _, okDisplay := parseAICodeProtoFieldPair(item, "tierDisplayName", "tier_display_name", parseOJSONStringValue)
			if !okDisplay {
				return nil, false
			}
			lic := AICodeLicense{
				UserTier:        userTier,
				TierDisplayName: tierDisplayName,
			}
			if up := firstAntigravityField(item, "upgradeSubscription", "upgrade_subscription"); up.Exists() && up.IsObject() {
				lic.UpgradeSubscription = &AICodeUpgradeSubscription{
					Text:       strings.TrimSpace(up.Get("text").String()),
					URL:        strings.TrimSpace(up.Get("url").String()),
					ButtonText: strings.TrimSpace(firstOJSONString(up, "buttonText", "button_text")),
				}
			}
			if out.UserTier == "" && lic.UserTier != "" {
				out.UserTier = lic.UserTier
			}
			out.Licenses = append(out.Licenses, lic)
		}
	}
	return out, out.PrimaryUserTier() != ""
}

// FetchAICodeQuotaStatus invokes GET /v1alpha:fetchQuotaStatus to retrieve quota summary and credit balances.
func FetchAICodeQuotaStatus(ctx context.Context, req AICodeProbeRequest) (*AICodeQuotaStatusResponse, AntigravityProbeStatus, error) {
	data, status, errGet := doAICodeProbeRequest(ctx, req, AntigravityAICodeFetchQuotaStatusPath, nil)
	if errGet != nil {
		return nil, status, errGet
	}
	parsed, ok := ParseAICodeQuotaStatus(data)
	if !ok {
		return nil, AntigravityProbeStatusTransientError, fmt.Errorf("aicode fetchQuotaStatus: invalid JSON response")
	}
	hasBusinessBuckets := false
	for _, grp := range parsed.Groups {
		if len(grp.Buckets) > 0 {
			hasBusinessBuckets = true
			break
		}
	}
	hasBusinessOverage := parsed.OverageInfo != nil && IsBusinessAICodeBaseURL(req.endpointURL(AntigravityAICodeFetchQuotaStatusPath))
	if parsed.QuotaSummary == nil && !hasBusinessBuckets && !hasBusinessOverage {
		return nil, AntigravityProbeStatusTransientError, fmt.Errorf("AICode FetchQuotaStatus response is missing quotaSummary")
	}
	return parsed, AntigravityProbeStatusSuccess, nil
}

func firstOJSONString(node ojson.Result, keys ...string) string {
	for _, key := range keys {
		if res := node.Get(key); res.Exists() && res.Type != ojson.Null {
			return res.String()
		}
	}
	return ""
}

func parseOptionalOJSONInt64Field(node ojson.Result, keys ...string) (int64, bool) {
	for _, key := range keys {
		res := node.Get(key)
		if !res.Exists() || res.Type == ojson.Null {
			continue
		}
		return parseOJSONInt64(res)
	}
	return 0, true
}

func parseOJSONFloat64(res ojson.Result) (float64, bool) {
	if !res.Exists() || res.Type == ojson.Null {
		return 0, false
	}
	switch res.Type {
	case ojson.Number:
		f, errParse := strconv.ParseFloat(strings.TrimSpace(res.Raw), 64)
		if errParse != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return 0, false
		}
		return f, true
	case ojson.String:
		trimmed := strings.TrimSpace(res.Str)
		if trimmed == "" {
			return 0, false
		}
		f, errParse := strconv.ParseFloat(trimmed, 64)
		if errParse != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return 0, false
		}
		return f, true
	default:
		return 0, false
	}
}

func parseAICodeQuotaBucket(bItem ojson.Result) AICodeQuotaBucket {
	bucket := AICodeQuotaBucket{
		BucketID:           strings.TrimSpace(firstOJSONString(bItem, "bucketId", "bucket_id")),
		DisplayName:        strings.TrimSpace(firstOJSONString(bItem, "displayName", "display_name")),
		Description:        strings.TrimSpace(bItem.Get("description").String()),
		RefreshWindowLabel: strings.TrimSpace(firstOJSONString(bItem, "refreshWindowLabel", "refresh_window_label")),
		Window:             strings.TrimSpace(bItem.Get("window").String()),
		Disabled:           bItem.Get("disabled").Bool(),
		ResetTime:          strings.TrimSpace(firstOJSONString(bItem, "resetTime", "reset_time")),
	}
	bItem.ForEach(func(key, val ojson.Result) bool {
		if val.Type == ojson.Null {
			return true
		}
		switch key.Str {
		case "remainingFraction", "remaining_fraction":
			if frac, okFrac := parseOJSONFloat64(val); okFrac {
				bucket.RemainingFraction = frac
				bucket.HasRemainingFraction = true
				bucket.RemainingAmount = nil
			}
		case "remainingAmount", "remaining_amount":
			if amt, okAmt := parseOJSONInt64(val); okAmt {
				v := amt
				bucket.RemainingAmount = &v
				bucket.HasRemainingFraction = false
				bucket.RemainingFraction = 0
			}
		}
		return true
	})
	return bucket
}

func parseAICodeQuotaGroups(groups ojson.Result) []AICodeQuotaGroup {
	if !groups.Exists() || !groups.IsArray() {
		return nil
	}
	var out []AICodeQuotaGroup
	for _, gItem := range groups.Array() {
		if !gItem.IsObject() {
			continue
		}
		group := AICodeQuotaGroup{
			DisplayName: strings.TrimSpace(firstOJSONString(gItem, "displayName", "display_name")),
			Description: strings.TrimSpace(gItem.Get("description").String()),
		}
		if gBuckets := gItem.Get("buckets"); gBuckets.Exists() && gBuckets.IsArray() {
			for _, bItem := range gBuckets.Array() {
				if !bItem.IsObject() {
					continue
				}
				bucket := parseAICodeQuotaBucket(bItem)
				if bucket.BucketID != "" || bucket.DisplayName != "" || bucket.ResetTime != "" || bucket.HasRemainingFraction || bucket.RemainingAmount != nil {
					group.Buckets = append(group.Buckets, bucket)
				}
			}
		}
		out = append(out, group)
	}
	return out
}

func parseAICodeQuotaSummary(summary ojson.Result) *AICodeQuotaSummary {
	if !summary.Exists() || !summary.IsObject() {
		return nil
	}
	qs := &AICodeQuotaSummary{
		Description: strings.TrimSpace(summary.Get("description").String()),
		Groups:      parseAICodeQuotaGroups(summary.Get("groups")),
	}
	resets := summary.Get("bankedResets")
	if !resets.Exists() {
		resets = summary.Get("banked_resets")
	}
	if resets.Exists() && resets.IsArray() {
		for _, rItem := range resets.Array() {
			if !rItem.IsObject() {
				continue
			}
			countNode := rItem.Get("remainingCount")
			if !countNode.Exists() {
				countNode = rItem.Get("remaining_count")
			}
			remainingCount, _ := parseOJSONInt64(countNode)
			br := AICodeBankedQuotaReset{
				ResetID:          strings.TrimSpace(firstOJSONString(rItem, "resetId", "reset_id")),
				DisplayLabel:     strings.TrimSpace(firstOJSONString(rItem, "displayLabel", "display_label")),
				ExpireTime:       strings.TrimSpace(firstOJSONString(rItem, "expireTime", "expire_time")),
				Claimable:        rItem.Get("claimable").Bool(),
				IneligibleReason: parseCatalogEnum(firstAntigravityField(rItem, "ineligibleReason", "ineligible_reason"), "BANKED_QUOTA_RESET_INELIGIBLE_REASON_UNSPECIFIED", "USAGE_BELOW_THRESHOLD"),
				RemainingCount:   int(remainingCount),
			}
			bIDs := rItem.Get("bucketIds")
			if !bIDs.Exists() {
				bIDs = rItem.Get("bucket_ids")
			}
			if bIDs.Exists() && bIDs.IsArray() {
				for _, bID := range bIDs.Array() {
					if trimmed := strings.TrimSpace(bID.String()); trimmed != "" {
						br.BucketIDs = append(br.BucketIDs, trimmed)
					}
				}
			}
			if br.ResetID != "" {
				qs.BankedResets = append(qs.BankedResets, br)
			}
		}
	}
	if len(qs.BankedResets) > 0 || slices.ContainsFunc(qs.Groups, func(g AICodeQuotaGroup) bool { return len(g.Buckets) > 0 }) {
		return qs
	}
	return nil
}

// ParseAICodeQuotaStatus decodes a GET /v1alpha:fetchQuotaStatus JSON payload using ojson,
// supporting both consumer (quotaSummary/buckets/availableCredits) and business
// (groups/description/overageInfo) schemas.
func ParseAICodeQuotaStatus(body []byte) (*AICodeQuotaStatusResponse, bool) {
	if len(body) == 0 || !ojson.ValidBytes(body) {
		return nil, false
	}
	top := ojson.ParseBytes(body)
	if !top.IsObject() {
		return nil, false
	}
	out := &AICodeQuotaStatusResponse{
		RawBody: bytes.Clone(body),
	}
	if buckets := top.Get("buckets"); buckets.Exists() && buckets.IsArray() {
		for _, item := range buckets.Array() {
			if !item.IsObject() {
				continue
			}
			remaining, hasRemaining := parseOJSONFloat64(firstAntigravityField(item, "remainingFraction", "remaining_fraction"))
			model := item.Get("model")
			if !hasRemaining && !model.IsObject() && firstOJSONString(item, "resetTime", "reset_time") == "" {
				continue
			}
			out.Buckets = append(out.Buckets, AICodeModelBucketInfo{
				RemainingFraction: remaining,
				ResetTime:         strings.TrimSpace(firstOJSONString(item, "resetTime", "reset_time")),
				QuotaType:         parseCatalogEnum(firstAntigravityField(item, "quotaType", "quota_type"), "QUOTA_TYPE_UNSPECIFIED", "REQUESTS"),
				ModelID:           strings.TrimSpace(firstOJSONString(model, "modelId", "model_id")),
				DisplayName:       strings.TrimSpace(firstOJSONString(model, "displayName", "display_name")),
			})
		}
	}
	summary := top.Get("quotaSummary")
	if !summary.Exists() {
		summary = top.Get("quota_summary")
	}
	if summary.Exists() && summary.IsObject() {
		out.QuotaSummary = parseAICodeQuotaSummary(summary)
	}
	credits := top.Get("availableCredits")
	if !credits.Exists() || credits.Type == ojson.Null {
		credits = top.Get("available_credits")
	}
	if credits.Exists() && credits.IsArray() {
		for _, cItem := range credits.Array() {
			if !cItem.IsObject() {
				continue
			}
			creditAmt, okCreditAmt := parseOptionalOJSONInt64Field(cItem, "creditAmount", "credit_amount")
			if !okCreditAmt {
				return nil, false
			}
			minUsableAmt, okMinUsable := parseOptionalOJSONInt64Field(cItem, "minimumUsableCreditAmount", "minimum_usable_credit_amount")
			if !okMinUsable {
				return nil, false
			}
			creditType := parseCatalogEnum(firstAntigravityField(cItem, "creditType", "credit_type"), "CREDIT_TYPE_UNSPECIFIED", "GOOGLE_ONE_AI")
			if creditType == "" {
				continue
			}
			out.AvailableCredits = append(out.AvailableCredits, AICodeCredit{
				CreditType:             creditType,
				CreditAmount:           creditAmt,
				MinimumUsableCreditAmt: minUsableAmt,
			})
		}
	}
	if groups := top.Get("groups"); groups.Exists() && groups.IsArray() {
		out.Groups = parseAICodeQuotaGroups(groups)
	}
	if desc := top.Get("description"); desc.Exists() && desc.Type != ojson.Null {
		out.Description = strings.TrimSpace(desc.String())
	}
	overage := top.Get("overageInfo")
	if !overage.Exists() {
		overage = top.Get("overage_info")
	}
	if enabled := overage.Get("enabled"); enabled.Type == ojson.True || enabled.Type == ojson.False {
		out.OverageInfo = &AICodeOverageInfo{
			Enabled: enabled.Bool(),
		}
	}
	if len(out.Buckets) == 0 && len(out.AvailableCredits) == 0 && out.QuotaSummary == nil && out.OverageInfo == nil {
		for _, group := range out.Groups {
			if len(group.Buckets) > 0 {
				return out, true
			}
		}
		return nil, false
	}
	return out, true
}

// ClaimAICodeBankedQuotaReset invokes POST /v1alpha:claimBankedQuotaReset against
// the AICode endpoint to redeem a banked quota reset.
func ClaimAICodeBankedQuotaReset(ctx context.Context, req AICodeProbeRequest, resetID, requestID string) (*AICodeClaimBankedQuotaResetResponse, AntigravityProbeStatus, error) {
	trimmedResetID := strings.TrimSpace(resetID)
	if trimmedResetID == "" {
		return nil, AntigravityProbeStatusError, fmt.Errorf("aicode claimBankedQuotaReset: missing reset id")
	}
	doc := ojson.NewDocString("{}")
	_ = doc.Set("resetId", trimmedResetID)
	if trimmedReqID := strings.TrimSpace(requestID); trimmedReqID != "" {
		_ = doc.Set("requestId", trimmedReqID)
	}
	data, status, errPost := doAICodeProbeRequest(ctx, req, AntigravityAICodeClaimBankedQuotaResetPath, doc.Bytes())
	if errPost != nil {
		return nil, status, errPost
	}
	parsed, ok := ParseAICodeClaimBankedQuotaReset(data)
	if !ok {
		return nil, AntigravityProbeStatusTransientError, fmt.Errorf("aicode claimBankedQuotaReset: invalid JSON response")
	}
	return parsed, AntigravityProbeStatusSuccess, nil
}

// ParseAICodeClaimBankedQuotaReset decodes a POST /v1alpha:claimBankedQuotaReset JSON payload using ojson.
func ParseAICodeClaimBankedQuotaReset(body []byte) (*AICodeClaimBankedQuotaResetResponse, bool) {
	if len(body) == 0 || !ojson.ValidBytes(body) {
		return nil, false
	}
	top := ojson.ParseBytes(body)
	if !top.IsObject() {
		return nil, false
	}
	summary := parseAICodeQuotaSummary(firstAntigravityField(top, "quotaSummary", "quota_summary"))
	if summary == nil {
		return nil, false
	}
	return &AICodeClaimBankedQuotaResetResponse{
		QuotaSummary: summary,
		RawBody:      bytes.Clone(body),
	}, true
}

// FetchAICodeConfig invokes GET /v1alpha:fetchConfig to discover available experiences,
// models, and Mendel experiment flags.
func FetchAICodeConfig(ctx context.Context, req AICodeProbeRequest) (*AICodeConfigResponse, AntigravityProbeStatus, error) {
	data, status, errGet := doAICodeProbeRequest(ctx, req, AntigravityAICodeFetchConfigPath, nil)
	if errGet != nil {
		return nil, status, errGet
	}
	parsed, ok := ParseAICodeConfig(data)
	if !ok {
		return nil, AntigravityProbeStatusTransientError, fmt.Errorf("aicode fetchConfig: invalid JSON response")
	}
	return parsed, AntigravityProbeStatusSuccess, nil
}

func parseOptionalOJSONString(parent ojson.Result, key string) (string, bool) {
	node := parent.Get(key)
	if !node.Exists() || node.Type == ojson.Null {
		return "", true
	}
	if node.Type != ojson.String {
		return "", false
	}
	return strings.TrimSpace(node.String()), true
}

func parseOptionalOJSONBool(parent ojson.Result, key string) (bool, bool) {
	node := parent.Get(key)
	if !node.Exists() || node.Type == ojson.Null {
		return false, true
	}
	if node.Type != ojson.True && node.Type != ojson.False {
		return false, false
	}
	return node.Type == ojson.True, true
}

func parseOJSONInt32(res ojson.Result) (int32, bool) {
	v, ok := parseOJSONInt64(res)
	if !ok || v < math.MinInt32 || v > math.MaxInt32 {
		return 0, false
	}
	return int32(v), true
}

func canonicalizeAICodeModelProviderEnum(v int64) string {
	switch v {
	case 0:
		return "MODEL_PROVIDER_UNSPECIFIED"
	case 1:
		return "GOOGLE"
	case 2:
		return "ANTHROPIC"
	case 3:
		return "OTHER"
	case 4:
		return "OPENAI"
	default:
		return strconv.FormatInt(v, 10)
	}
}

func canonicalizeAICodeThinkingLevelEnum(v int64) string {
	switch v {
	case 0:
		return "THINKING_LEVEL_UNSPECIFIED"
	case 1:
		return "MINIMAL"
	case 2:
		return "LOW"
	case 3:
		return "MEDIUM"
	case 4:
		return "HIGH"
	case 5:
		return "EXTRA_HIGH"
	case 6:
		return "XHIGH"
	default:
		return strconv.FormatInt(v, 10)
	}
}

func canonicalizeAICodeModelFeatureEnum(v int64) string {
	switch v {
	case 0:
		return "FEATURE_UNSPECIFIED"
	case 1:
		return "IMAGE_INPUT"
	case 2:
		return "IMAGE_OUTPUT"
	case 3:
		return "JSON_SCHEMA_OUTPUT"
	case 4:
		return "BROWSE_AS_A_TOOL"
	case 5:
		return "SEARCH_AS_A_TOOL"
	case 6:
		return "TOP_P"
	case 7:
		return "AUDIO_INPUT"
	case 8:
		return "AUDIO_OUTPUT"
	case 9:
		return "CODE_EXECUTION"
	case 10:
		return "FUNCTION_CALLING"
	case 11:
		return "THINKING"
	case 12:
		return "THINKING_LEVEL"
	case 13:
		return "VIDEO_INPUT"
	case 14:
		return "DOCUMENT_INPUT"
	default:
		return strconv.FormatInt(v, 10)
	}
}

func parseOJSONEnumValue(node ojson.Result, canonicalize func(int64) string) (string, bool) {
	if !node.Exists() || node.Type == ojson.Null {
		return "", false
	}
	switch node.Type {
	case ojson.String:
		name := strings.TrimSpace(node.Str)
		if v, err := strconv.ParseInt(name, 10, 32); err == nil && canonicalize != nil {
			return canonicalize(v), true
		}
		return name, true
	case ojson.Number:
		v, ok := parseOJSONInt64(node)
		if !ok || v < math.MinInt32 || v > math.MaxInt32 {
			return "", false
		}
		if canonicalize != nil {
			return canonicalize(v), true
		}
		return strconv.FormatInt(v, 10), true
	default:
		return "", false
	}
}

// parseAICodeProtoFieldPair parses both the ProtoJSON camelCase field name and
// its proto snake_case alias using parseNode. When both are present and
// non-null, both are validated so a malformed snake_case field can never hide
// behind an absent or valid camelCase field, and camelCase takes precedence.
func parseAICodeProtoFieldPair[T any](obj ojson.Result, camelName, snakeName string, parseNode func(ojson.Result) (T, bool)) (T, bool, bool) {
	var zero T
	camelNode := obj.Get(camelName)
	snakeNode := obj.Get(snakeName)
	hasCamel := camelNode.Exists() && camelNode.Type != ojson.Null
	hasSnake := snakeNode.Exists() && snakeNode.Type != ojson.Null
	if !hasCamel && !hasSnake {
		return zero, false, true
	}
	var snakeVal T
	if hasSnake {
		v, okSnake := parseNode(snakeNode)
		if !okSnake {
			return zero, false, false
		}
		snakeVal = v
	}
	if hasCamel {
		v, okCamel := parseNode(camelNode)
		if !okCamel {
			return zero, false, false
		}
		return v, true, true
	}
	return snakeVal, true, true
}

func parseOJSONStringValue(node ojson.Result) (string, bool) {
	if node.Type != ojson.String {
		return "", false
	}
	return strings.TrimSpace(node.String()), true
}

func parseOJSONRawStringValue(node ojson.Result) (string, bool) {
	if node.Type != ojson.String {
		return "", false
	}
	return strings.Clone(node.String()), true
}

func parseOJSONBoolValue(node ojson.Result) (bool, bool) {
	if node.Type != ojson.True && node.Type != ojson.False {
		return false, false
	}
	return node.Type == ojson.True, true
}

func parseOJSONFlagBoolValue(node ojson.Result) (bool, bool) {
	switch node.Type {
	case ojson.True:
		return true, true
	case ojson.False:
		return false, true
	case ojson.String:
		return parseStrictBoolString(node.Str)
	default:
		return false, false
	}
}

func parseOJSONFlagFloatValue(node ojson.Result) (float64, bool) {
	switch node.Type {
	case ojson.Number:
		v, errFloat := strconv.ParseFloat(strings.TrimSpace(node.Raw), 64)
		if errFloat != nil {
			return 0, false
		}
		return v, true
	case ojson.String:
		v, errFloat := strconv.ParseFloat(strings.TrimSpace(node.Str), 64)
		if errFloat != nil {
			return 0, false
		}
		return v, true
	default:
		return 0, false
	}
}

func parseOptionalOJSONStringArray(node ojson.Result, trimAndDropEmpty bool) ([]string, bool) {
	if !node.Exists() || node.Type == ojson.Null {
		return nil, true
	}
	if !node.IsArray() {
		return nil, false
	}
	var out []string
	for _, item := range node.Array() {
		if item.Type != ojson.String {
			return nil, false
		}
		if trimAndDropEmpty {
			if s := strings.TrimSpace(item.String()); s != "" {
				out = append(out, strings.Clone(s))
			}
			continue
		}
		out = append(out, strings.Clone(item.String()))
	}
	return out, true
}

func parseOptionalOJSONEnumArray(node ojson.Result, canonicalize func(int64) string) ([]string, bool) {
	if !node.Exists() || node.Type == ojson.Null {
		return nil, true
	}
	if !node.IsArray() {
		return nil, false
	}
	var out []string
	for _, item := range node.Array() {
		val, okVal := parseOJSONEnumValue(item, canonicalize)
		if !okVal {
			return nil, false
		}
		if val != "" {
			out = append(out, strings.Clone(val))
		}
	}
	return out, true
}

func parseAICodeInt32Array(node ojson.Result) ([]int32, bool) {
	if !node.IsArray() {
		return nil, false
	}
	var out []int32
	for _, item := range node.Array() {
		parsedID, okID := parseOJSONInt32(item)
		if !okID {
			return nil, false
		}
		out = append(out, parsedID)
	}
	return out, true
}

func parseAICodeInt32ListValue(node ojson.Result) ([]int32, bool) {
	if !node.IsObject() {
		return nil, false
	}
	vals := node.Get("values")
	if !vals.Exists() || vals.Type == ojson.Null {
		return nil, true
	}
	return parseAICodeInt32Array(vals)
}

func parseAICodeInt64ListValue(node ojson.Result) ([]int64, bool) {
	if !node.IsObject() {
		return nil, false
	}
	vals := node.Get("values")
	if !vals.Exists() || vals.Type == ojson.Null {
		return nil, true
	}
	if !vals.IsArray() {
		return nil, false
	}
	var out []int64
	for _, elem := range vals.Array() {
		parsedInt, okInt := parseOJSONInt64(elem)
		if !okInt {
			return nil, false
		}
		out = append(out, parsedInt)
	}
	return out, true
}

func parseAICodeStringListValue(node ojson.Result) ([]string, bool) {
	if !node.IsObject() {
		return nil, false
	}
	return parseOptionalOJSONStringArray(node.Get("values"), false)
}

func parseAICodeExperimentFlags(node ojson.Result) ([]AICodeExperimentFlag, bool) {
	if !node.IsArray() {
		return nil, false
	}
	var out []AICodeExperimentFlag
	for _, fItem := range node.Array() {
		if !fItem.IsObject() {
			return nil, false
		}
		flagName, okFlagName := parseOptionalOJSONString(fItem, "name")
		if !okFlagName {
			return nil, false
		}
		flag := AICodeExperimentFlag{
			Name: flagName,
		}
		if bv, hasBV, okBV := parseAICodeProtoFieldPair(fItem, "boolValue", "bool_value", parseOJSONFlagBoolValue); !okBV {
			return nil, false
		} else if hasBV {
			v := bv
			flag.BoolValue = &v
		}
		if fv, hasFV, okFV := parseAICodeProtoFieldPair(fItem, "floatValue", "float_value", parseOJSONFlagFloatValue); !okFV {
			return nil, false
		} else if hasFV {
			v := fv
			flag.FloatValue = &v
		}
		intVal, hasIntVal, okIntVal := parseAICodeProtoFieldPair(fItem, "intValue", "int_value", parseOJSONInt64)
		if !okIntVal {
			return nil, false
		}
		int32Val, hasInt32Val, okInt32Val := parseAICodeProtoFieldPair(fItem, "int32Value", "int32_value", parseOJSONInt32)
		if !okInt32Val {
			return nil, false
		}
		int64Val, hasInt64Val, okInt64Val := parseAICodeProtoFieldPair(fItem, "int64Value", "int64_value", parseOJSONInt64)
		if !okInt64Val {
			return nil, false
		}
		if hasIntVal {
			v := intVal
			flag.IntValue = &v
		} else if hasInt64Val {
			v := int64Val
			flag.IntValue = &v
		} else if hasInt32Val {
			v := int64(int32Val)
			flag.IntValue = &v
		}
		if sv, hasSV, okSV := parseAICodeProtoFieldPair(fItem, "stringValue", "string_value", parseOJSONRawStringValue); !okSV {
			return nil, false
		} else if hasSV {
			v := sv
			flag.StringValue = &v
		}
		if ilVals, hasIL, okIL := parseAICodeProtoFieldPair(fItem, "int32ListValue", "int32_list_value", parseAICodeInt32ListValue); !okIL {
			return nil, false
		} else if hasIL {
			flag.Int32ListValue = ilVals
		}
		if i64Vals, hasI64L, okI64L := parseAICodeProtoFieldPair(fItem, "int64ListValue", "int64_list_value", parseAICodeInt64ListValue); !okI64L {
			return nil, false
		} else if hasI64L {
			flag.Int64ListValue = i64Vals
		}
		if strVals, hasSL, okSL := parseAICodeProtoFieldPair(fItem, "stringListValue", "string_list_value", parseAICodeStringListValue); !okSL {
			return nil, false
		} else if hasSL {
			flag.StringListValue = strVals
		}
		out = append(out, flag)
	}
	return out, true
}

type parsedAICodeExperimentConfig struct {
	enabledExperimentIDs []int32
	experimentFlags      []AICodeExperimentFlag
}

func parseAICodeExperimentConfig(node ojson.Result) (parsedAICodeExperimentConfig, bool) {
	if !node.IsObject() {
		return parsedAICodeExperimentConfig{}, false
	}
	ids, _, okIDs := parseAICodeProtoFieldPair(node, "enabledExperimentIds", "enabled_experiment_ids", parseAICodeInt32Array)
	if !okIDs {
		return parsedAICodeExperimentConfig{}, false
	}
	flags, _, okFlags := parseAICodeProtoFieldPair(node, "experimentFlags", "experiment_flags", parseAICodeExperimentFlags)
	if !okFlags {
		return parsedAICodeExperimentConfig{}, false
	}
	return parsedAICodeExperimentConfig{
		enabledExperimentIDs: ids,
		experimentFlags:      flags,
	}, true
}

type parsedAICodeExperienceSurfaceConfig struct {
	clientModelEnumName string
	disabled            bool
}

func parseAICodeExperienceSurfaceConfig(node ojson.Result) (parsedAICodeExperienceSurfaceConfig, bool) {
	if !node.IsObject() {
		return parsedAICodeExperienceSurfaceConfig{}, false
	}
	scEnum, _, okSCEnum := parseAICodeProtoFieldPair(node, "clientModelEnumName", "client_model_enum_name", parseOJSONRawStringValue)
	scDisabled, okSCDisabled := parseOptionalOJSONBool(node, "disabled")
	if !okSCEnum || !okSCDisabled {
		return parsedAICodeExperienceSurfaceConfig{}, false
	}
	return parsedAICodeExperienceSurfaceConfig{
		clientModelEnumName: scEnum,
		disabled:            scDisabled,
	}, true
}

func parseAICodeAvailableExperiences(node ojson.Result) ([]AICodeExperience, bool) {
	if !node.IsArray() {
		return nil, false
	}
	var out []AICodeExperience
	items := node.Array()
	if len(items) > antigravityMaxCatalogModels {
		return nil, false
	}
	for _, eItem := range items {
		if !eItem.IsObject() {
			return nil, false
		}
		expName, okExpName := parseOptionalOJSONString(eItem, "name")
		topDisabled, okTopDisabled := parseOptionalOJSONBool(eItem, "disabled")
		topEnum, _, okTopEnum := parseAICodeProtoFieldPair(eItem, "clientModelEnumName", "client_model_enum_name", parseOJSONRawStringValue)
		if !okExpName || !okTopDisabled || !okTopEnum {
			return nil, false
		}
		parsedModel, okModel := parseAICodeConfigModel(eItem.Get("model"))
		if !okModel {
			return nil, false
		}
		sc, hasSC, okSC := parseAICodeProtoFieldPair(eItem, "surfaceConfig", "surface_config", parseAICodeExperienceSurfaceConfig)
		if !okSC {
			return nil, false
		}
		clientEnum := sc.clientModelEnumName
		if clientEnum == "" {
			clientEnum = topEnum
		}
		out = append(out, AICodeExperience{
			Name:                expName,
			Model:               parsedModel,
			ClientModelEnumName: clientEnum,
			Disabled:            topDisabled || sc.disabled || unavailableAntigravityCatalogModel(eItem),
			HasSurfaceConfig:    hasSC,
		})
	}
	return out, true
}

func parseAICodeAvailableModels(node ojson.Result) ([]AICodeConfigModel, bool) {
	if !node.IsArray() {
		return nil, false
	}
	var out []AICodeConfigModel
	items := node.Array()
	if len(items) > antigravityMaxCatalogModels {
		return nil, false
	}
	for _, mItem := range items {
		if !mItem.IsObject() {
			return nil, false
		}
		parsedModel, okModel := parseAICodeConfigModel(mItem)
		if !okModel {
			return nil, false
		}
		out = append(out, parsedModel)
	}
	return out, true
}

func parseAICodeConfigModel(node ojson.Result) (AICodeConfigModel, bool) {
	if !node.Exists() || node.Type == ojson.Null {
		return AICodeConfigModel{}, true
	}
	if !node.IsObject() {
		return AICodeConfigModel{}, false
	}
	modelID, _, okModelID := parseAICodeProtoFieldPair(node, "modelId", "model_id", parseOJSONStringValue)
	name, okName := parseOptionalOJSONString(node, "name")
	modelName, _, okModelName := parseAICodeProtoFieldPair(node, "modelName", "model_name", parseOJSONStringValue)
	clientEnum, _, okClientEnum := parseAICodeProtoFieldPair(node, "clientModelEnumName", "client_model_enum_name", parseOJSONRawStringValue)
	displayName, _, okDisplayName := parseAICodeProtoFieldPair(node, "displayName", "display_name", parseOJSONStringValue)
	baseModelID, _, okBaseModelID := parseAICodeProtoFieldPair(node, "baseModelId", "base_model_id", parseOJSONStringValue)
	version, okVersion := parseOptionalOJSONString(node, "version")
	description, okDescription := parseOptionalOJSONString(node, "description")
	modelProvider, _, okProvider := parseAICodeProtoFieldPair(node, "modelProvider", "model_provider", func(n ojson.Result) (string, bool) {
		return parseOJSONEnumValue(n, canonicalizeAICodeModelProviderEnum)
	})
	if !okModelID || !okName || !okModelName || !okClientEnum || !okDisplayName || !okBaseModelID || !okVersion || !okDescription || !okProvider {
		return AICodeConfigModel{}, false
	}
	if modelID == "" && modelName != "" {
		modelID = strings.TrimSpace(strings.TrimPrefix(modelName, "models/"))
	}
	if name == "" && modelName != "" {
		name = modelName
	}
	disabled, okDisabled := parseOptionalOJSONBool(node, "disabled")
	adaptiveThinking, _, okAdaptive := parseAICodeProtoFieldPair(node, "supportsAdaptiveThinking", "supports_adaptive_thinking", parseOJSONBoolValue)
	thoughtCirculation, _, okCirculation := parseAICodeProtoFieldPair(node, "supportsThoughtCirculation", "supports_thought_circulation", parseOJSONBoolValue)
	deferredTools, _, okDeferred := parseAICodeProtoFieldPair(node, "supportsDeferredToolLoading", "supports_deferred_tool_loading", parseOJSONBoolValue)
	midConvDev, _, okMidConvDev := parseAICodeProtoFieldPair(node, "supportsMidConversationDeveloperInstructions", "supports_mid_conversation_developer_instructions", parseOJSONBoolValue)
	if !okDisabled || !okAdaptive || !okCirculation || !okDeferred || !okMidConvDev {
		return AICodeConfigModel{}, false
	}
	levels, _, okLevels := parseAICodeProtoFieldPair(node, "supportedThinkingLevels", "supported_thinking_levels", func(n ojson.Result) ([]string, bool) {
		return parseOptionalOJSONEnumArray(n, canonicalizeAICodeThinkingLevelEnum)
	})
	feats, _, okFeats := parseAICodeProtoFieldPair(node, "supportedFeatures", "supported_features", func(n ojson.Result) ([]string, bool) {
		return parseOptionalOJSONEnumArray(n, canonicalizeAICodeModelFeatureEnum)
	})
	mimes, _, okMimes := parseAICodeProtoFieldPair(node, "agySupportedMimeTypes", "agy_supported_mime_types", func(n ojson.Result) ([]string, bool) {
		return parseOptionalOJSONStringArray(n, true)
	})
	if !okLevels || !okFeats || !okMimes {
		return AICodeConfigModel{}, false
	}
	inputLimit, _, okInputLimit := parseAICodeProtoFieldPair(node, "inputTokenLimit", "input_token_limit", parseOJSONInt32)
	outputLimit, _, okOutputLimit := parseAICodeProtoFieldPair(node, "outputTokenLimit", "output_token_limit", parseOJSONInt32)
	generation, _, okGeneration := parseAICodeProtoFieldPair(node, "generationConfig", "generation_config", parseAICodeCatalogGenerationConfig)
	if !okInputLimit || !okOutputLimit || !okGeneration {
		return AICodeConfigModel{}, false
	}
	return AICodeConfigModel{
		GenerationConfig:            generation,
		ClientModelEnumName:         clientEnum,
		Unavailable:                 unavailableAntigravityCatalogModel(node),
		ModelID:                     modelID,
		Name:                        name,
		DisplayName:                 displayName,
		BaseModelID:                 baseModelID,
		Version:                     version,
		Description:                 description,
		InputTokenLimit:             int(inputLimit),
		OutputTokenLimit:            int(outputLimit),
		SupportedThinkingLevels:     levels,
		SupportedFeatures:           feats,
		ModelProvider:               modelProvider,
		AgySupportedMimeTypes:       mimes,
		Disabled:                    disabled,
		SupportsAdaptiveThinking:    adaptiveThinking,
		SupportsThoughtCirculation:  thoughtCirculation,
		SupportsDeferredToolLoading: deferredTools,
		SupportsMidConversationDeveloperInstructions: midConvDev,
	}, true
}

// ParseAICodeConfig decodes a GET /v1alpha:fetchConfig JSON payload using ojson.
func ParseAICodeConfig(body []byte) (*AICodeConfigResponse, bool) {
	if len(body) == 0 || !ojson.ValidBytes(body) {
		return nil, false
	}
	top := ojson.ParseBytes(body)
	if !top.IsObject() {
		return nil, false
	}
	out := &AICodeConfigResponse{
		ModelToExperience: make(map[string]string),
		RawBody:           bytes.Clone(body),
	}
	if expCfg, hasExpCfg, okExpCfg := parseAICodeProtoFieldPair(top, "experimentConfig", "experiment_config", parseAICodeExperimentConfig); !okExpCfg {
		return nil, false
	} else if hasExpCfg {
		out.EnabledExperimentIDs = expCfg.enabledExperimentIDs
		out.ExperimentFlags = expCfg.experimentFlags
	}
	boolFlags, okFlags := canonicalizeAICodeBoolFlags(out.ExperimentFlags)
	if !okFlags {
		return nil, false
	}
	out.BoolFlags = boolFlags
	if exps, hasExps, okExps := parseAICodeProtoFieldPair(top, "availableExperiences", "available_experiences", parseAICodeAvailableExperiences); !okExps {
		return nil, false
	} else if hasExps {
		out.AvailableExperiences = exps
	}
	if models, hasModels, okModels := parseAICodeProtoFieldPair(top, "availableModels", "available_models", parseAICodeAvailableModels); !okModels {
		return nil, false
	} else if hasModels {
		out.AvailableModels = models
	}
	sc, _, okSC := parseAICodeProtoFieldPair(top, "agySurfaceConfig", "agy_surface_config", parseAICodeSurfaceConfig)
	if !okSC {
		return nil, false
	}
	if !sc.IsEmpty() {
		out.SurfaceConfig = sc
	}
	if len(out.AvailableModels) == 0 && len(out.AvailableExperiences) == 0 && len(out.ExperimentFlags) == 0 && len(out.EnabledExperimentIDs) == 0 && out.SurfaceConfig.IsEmpty() {
		return nil, false
	}
	denied, _ := aicodeCatalogDenials(out)
	out.ModelToExperience = aicodeExperienceIndex(out.AvailableExperiences, denied)
	return out, true
}

func parseAICodeExperienceGroup(node ojson.Result) (*AICodeExperienceGroup, bool) {
	if !node.Exists() || node.Type == ojson.Null {
		return nil, true
	}
	if !node.IsObject() {
		return nil, false
	}
	defExp, _, okDef := parseAICodeProtoFieldPair(node, "defaultExperience", "default_experience", parseOJSONStringValue)
	if !okDef {
		return nil, false
	}
	names, _, okNames := parseAICodeProtoFieldPair(node, "experienceNames", "experience_names", func(n ojson.Result) ([]string, bool) {
		return parseOptionalOJSONStringArray(n, true)
	})
	if !okNames {
		return nil, false
	}
	group := &AICodeExperienceGroup{
		DefaultExperience: strings.Clone(defExp),
		ExperienceNames:   names,
	}
	if group.IsEmpty() {
		return nil, true
	}
	return group, true
}

func parseAICodeSurfaceConfig(node ojson.Result) (*AICodeSurfaceConfig, bool) {
	if !node.Exists() || node.Type == ojson.Null {
		return nil, true
	}
	if !node.IsObject() {
		return nil, false
	}
	getGroup := func(camel, snake string) (*AICodeExperienceGroup, bool) {
		group, _, okGroup := parseAICodeProtoFieldPair(node, camel, snake, parseAICodeExperienceGroup)
		return group, okGroup
	}
	imgGen, okImgGen := getGroup("imageGenerationExperiences", "image_generation_experiences")
	commitMsg, okCommitMsg := getGroup("commitMessageExperiences", "commit_message_experiences")
	webSearch, okWebSearch := getGroup("webSearchExperiences", "web_search_experiences")
	agentExp, okAgentExp := getGroup("agentExperiences", "agent_experiences")
	flashLite, okFlashLite := getGroup("tieredFlashLiteExperiences", "tiered_flash_lite_experiences")
	flash, okFlash := getGroup("tieredFlashExperiences", "tiered_flash_experiences")
	pro, okPro := getGroup("tieredProExperiences", "tiered_pro_experiences")
	audio, okAudio := getGroup("audioTranscriptionExperiences", "audio_transcription_experiences")
	if !okImgGen || !okCommitMsg || !okWebSearch || !okAgentExp || !okFlashLite || !okFlash || !okPro || !okAudio {
		return nil, false
	}
	sc := &AICodeSurfaceConfig{
		ImageGenerationExperiences:    imgGen,
		CommitMessageExperiences:      commitMsg,
		WebSearchExperiences:          webSearch,
		AgentExperiences:              agentExp,
		TieredFlashLiteExperiences:    flashLite,
		TieredFlashExperiences:        flash,
		TieredProExperiences:          pro,
		AudioTranscriptionExperiences: audio,
	}
	if sc.IsEmpty() {
		return nil, true
	}
	return sc, true
}

// MergeAICodeConfigIntoCapabilityHints merges v1alpha config and license discovery
// results into a deep copy of base capability hints without clobbering richer
// v1internal metadata unless allowAuthoritativeEmpty revokes stale models.
func MergeAICodeConfigIntoCapabilityHints(base AntigravityModelCapabilityHints, cfg *AICodeConfigResponse, licenses *AICodeLicensesResponse, allowAuthoritativeEmpty bool) AntigravityModelCapabilityHints {
	out := base.Clone()
	if cfg != nil && (len(cfg.AvailableModels) > 0 || len(cfg.AvailableExperiences) > 0 || len(cfg.ExperimentFlags) > 0 || len(cfg.BoolFlags) > 0 || !cfg.SurfaceConfig.IsEmpty()) {
		disabledModelKeys, disabledExpNames := aicodeCatalogDenials(cfg)
		if out.UnavailableModelIDs == nil {
			out.UnavailableModelIDs = make(map[string]struct{})
		}
		maps.Copy(out.UnavailableModelIDs, disabledModelKeys)
		for id := range out.UnavailableModelIDs {
			delete(out.ModelIDs, id)
			delete(out.CatalogModels, id)
			delete(out.WebSearchModelIDs, id)
			delete(out.AdaptiveThinkingModelIDs, id)
			delete(out.ThoughtCirculationModelIDs, id)
			delete(out.DeferredToolLoadingModelIDs, id)
			delete(out.MidConversationDeveloperInstructionsModelIDs, id)
			delete(out.ModelThinkingLevels, id)
		}
		for id := range out.ModelEnums {
			if _, denied := out.UnavailableModelIDs[NormalizeAntigravityModelID(id)]; denied {
				delete(out.ModelEnums, id)
			}
		}
		if out.CatalogModels == nil {
			out.CatalogModels = make(map[string]AntigravityCatalogModel)
		}
		for group, levels := range out.ThinkingGroups {
			for level := range levels {
				if _, denied := out.UnavailableModelIDs[group+"-"+level]; denied {
					delete(levels, level)
					delete(out.ThinkingWebSearch, group+"-"+level)
				}
			}
		}
		enabledModelsAdded := 0
		mergeModel := func(m AICodeConfigModel, clientEnum string) {
			normID := aicodeCatalogModelID(m)
			if _, denied := out.UnavailableModelIDs[normID]; denied || m.Disabled || m.Unavailable || !validAntigravityCatalogID(normID) {
				return
			}
			out.CatalogModels[normID] = fillCatalogModel(out.CatalogModels[normID], catalogModelFromAICode(m))
			if m.GenerationConfig != nil && m.GenerationConfig.ThinkingLevel != "" {
				if out.ModelThinkingLevels == nil {
					out.ModelThinkingLevels = make(map[string]string)
				}
				out.ModelThinkingLevels[normID] = m.GenerationConfig.ThinkingLevel
			}
			if out.ModelIDs == nil {
				out.ModelIDs = make(map[string]struct{})
			}
			out.ModelIDs[normID] = struct{}{}
			enabledModelsAdded++

			trimmedEnum := strings.TrimSpace(clientEnum)
			if trimmedEnum != "" && len(trimmedEnum) <= antigravityMaxModelIDBytes {
				if out.ModelEnums == nil {
					out.ModelEnums = make(map[string]string)
				}
				if strings.TrimSpace(out.ModelEnums[normID]) == "" {
					out.ModelEnums[strings.Clone(normID)] = strings.Clone(trimmedEnum)
				}
			}

			for _, feat := range m.SupportedFeatures {
				if strings.EqualFold(strings.TrimSpace(feat), "SEARCH_AS_A_TOOL") {
					if out.WebSearchModelIDs == nil {
						out.WebSearchModelIDs = make(map[string]struct{})
					}
					out.WebSearchModelIDs[normID] = struct{}{}
					break
				}
			}
			if m.SupportsAdaptiveThinking {
				if out.AdaptiveThinkingModelIDs == nil {
					out.AdaptiveThinkingModelIDs = make(map[string]struct{})
				}
				out.AdaptiveThinkingModelIDs[normID] = struct{}{}
			}
			if m.SupportsThoughtCirculation {
				if out.ThoughtCirculationModelIDs == nil {
					out.ThoughtCirculationModelIDs = make(map[string]struct{})
				}
				out.ThoughtCirculationModelIDs[normID] = struct{}{}
			}
			if m.SupportsDeferredToolLoading {
				if out.DeferredToolLoadingModelIDs == nil {
					out.DeferredToolLoadingModelIDs = make(map[string]struct{})
				}
				out.DeferredToolLoadingModelIDs[normID] = struct{}{}
			}
			if m.SupportsMidConversationDeveloperInstructions {
				if out.MidConversationDeveloperInstructionsModelIDs == nil {
					out.MidConversationDeveloperInstructionsModelIDs = make(map[string]struct{})
				}
				out.MidConversationDeveloperInstructionsModelIDs[normID] = struct{}{}
			}
		}

		hasAvailableExperiences := len(cfg.AvailableExperiences) > 0
		freshExperiences := aicodeExperienceIndex(cfg.AvailableExperiences, out.UnavailableModelIDs)
		for _, model := range cfg.AvailableModels {
			mergeModel(model, model.ClientModelEnumName)
		}
		for _, exp := range cfg.AvailableExperiences {
			if !exp.Disabled {
				mergeModel(exp.Model, exp.ClientModelEnumName)
			}
		}
		mergeAICodeThinkingGroups(&out, cfg)
		for rawKey, rawExp := range cfg.ModelToExperience {
			normKey := NormalizeAntigravityModelID(rawKey)
			expName := strings.TrimSpace(rawExp)
			if normKey == "" || expName == "" {
				continue
			}
			if _, isDisabledExp := disabledExpNames[expName]; isDisabledExp {
				continue
			}
			if _, isDisabledKey := out.UnavailableModelIDs[normKey]; isDisabledKey {
				continue
			}
			if freshExperiences == nil {
				freshExperiences = make(map[string]string)
			}
			if _, exists := freshExperiences[normKey]; !exists {
				freshExperiences[normKey] = strings.Clone(expName)
			}
		}
		if hasAvailableExperiences {
			out.AICodeExperiences = freshExperiences
		} else if len(freshExperiences) > 0 {
			out.AICodeExperiences = freshExperiences
		}
		// A catalog with explicit model entries but no enabled models clears stale capabilities.
		// A flag-only or missing catalog does not make a negative availability assertion.
		if allowAuthoritativeEmpty && enabledModelsAdded == 0 && (hasAvailableExperiences || len(cfg.AvailableModels) > 0) {
			out.ModelIDs = make(map[string]struct{})
			out.ModelEnums = nil
			out.CatalogModels = nil
			out.WebSearchModelIDs = make(map[string]struct{})
			out.ThinkingGroups = nil
			out.ThinkingWebSearch = nil
			out.DeprecatedModelReroutes = nil
			out.DeprecatedModelEnums = nil
			out.TieredModelIDs = nil
			out.AdaptiveThinkingModelIDs = nil
			out.ThoughtCirculationModelIDs = nil
			out.DeferredToolLoadingModelIDs = nil
			out.MidConversationDeveloperInstructionsModelIDs = nil
			out.ModelThinkingLevels = nil
			out.AICodeExperiences = nil
		}
		out.AICodeSurfaceConfig = filterAICodeSurfaceConfig(cfg.SurfaceConfig, disabledExpNames)
		// Only fetchConfig is wired here. The Mendel selector does not
		// change independent settings or authorize another source.
		out.AICodeExperimentFlags = cfg.ExperimentBoolFlags()
		out.AICodeFlagsLoaded = true
	}
	if tier := licenses.PrimaryUserTier(); tier != "" {
		out.AICodeUserTier = tier
	}
	return out
}

func filterAICodeExperienceGroup(g *AICodeExperienceGroup, disabledExpNames map[string]struct{}) *AICodeExperienceGroup {
	if g == nil {
		return nil
	}
	if len(disabledExpNames) == 0 {
		return g.Clone()
	}
	var names []string
	if len(g.ExperienceNames) > 0 {
		for _, name := range g.ExperienceNames {
			if _, isDisabled := disabledExpNames[strings.TrimSpace(name)]; isDisabled {
				continue
			}
			names = append(names, strings.Clone(name))
		}
	}
	defaultExp := g.DefaultExperience
	if _, isDisabled := disabledExpNames[strings.TrimSpace(defaultExp)]; isDisabled {
		defaultExp = ""
	} else {
		defaultExp = strings.Clone(defaultExp)
	}
	filtered := &AICodeExperienceGroup{
		ExperienceNames:   names,
		DefaultExperience: defaultExp,
	}
	if filtered.IsEmpty() {
		return nil
	}
	return filtered
}

func filterAICodeSurfaceConfig(c *AICodeSurfaceConfig, disabledExpNames map[string]struct{}) *AICodeSurfaceConfig {
	if c == nil {
		return nil
	}
	if len(disabledExpNames) == 0 {
		return c.Clone()
	}
	filtered := &AICodeSurfaceConfig{
		ImageGenerationExperiences:    filterAICodeExperienceGroup(c.ImageGenerationExperiences, disabledExpNames),
		CommitMessageExperiences:      filterAICodeExperienceGroup(c.CommitMessageExperiences, disabledExpNames),
		WebSearchExperiences:          filterAICodeExperienceGroup(c.WebSearchExperiences, disabledExpNames),
		AgentExperiences:              filterAICodeExperienceGroup(c.AgentExperiences, disabledExpNames),
		TieredFlashLiteExperiences:    filterAICodeExperienceGroup(c.TieredFlashLiteExperiences, disabledExpNames),
		TieredFlashExperiences:        filterAICodeExperienceGroup(c.TieredFlashExperiences, disabledExpNames),
		TieredProExperiences:          filterAICodeExperienceGroup(c.TieredProExperiences, disabledExpNames),
		AudioTranscriptionExperiences: filterAICodeExperienceGroup(c.AudioTranscriptionExperiences, disabledExpNames),
	}
	if filtered.IsEmpty() {
		return nil
	}
	return filtered
}

func parseOJSONInt64(res ojson.Result) (int64, bool) {
	return antigravity.ParseExactJSONInt64(res)
}

func parseStrictBoolString(raw string) (bool, bool) {
	trimmed := strings.TrimSpace(raw)
	if strings.EqualFold(trimmed, "true") {
		return true, true
	}
	if strings.EqualFold(trimmed, "false") {
		return false, true
	}
	return false, false
}

// IsBusinessAICodeBaseURL reports whether quota status uses the business API.
func IsBusinessAICodeBaseURL(rawBaseURL string) bool {
	base := strings.TrimSpace(rawBaseURL)
	if base == "" {
		base = AntigravityAICodeBaseURL
	}
	if !strings.Contains(base, "://") {
		base = "https://" + base
	}
	parsed, errParse := url.Parse(base)
	if errParse != nil || parsed == nil {
		return false
	}
	return strings.Contains(strings.ToLower(strings.TrimSpace(parsed.Hostname())), "businessaicode")
}

// parseGoogleInBandRPCError inspects an HTTP response payload for either an object
// ({"error":{...}}) or array-wrapped ([{"error":{...}}]) Google RPC error envelope.
func parseGoogleInBandRPCError(body []byte) (code int, status string, isScopeInsufficient bool, ok bool) {
	rpcErr, found := antigravity.ParseGoogleInBandRPCError(body)
	if !found {
		return 0, "", false, false
	}
	return rpcErr.Code, rpcErr.Status, rpcErr.IsScopeInsufficient, true
}

// ErrAICodeCatalogUnavailable reports that every listed AICode model was explicitly disabled or unavailable.
var ErrAICodeCatalogUnavailable = errors.New("aicode fetchConfig explicitly denied all listed models")

// ValidateAICodeConfigCatalog enforces all 4 Hub 2.36.0 fetchConfig catalog
// gates (0x142d42d00 convertFetchConfigResponseToModels):
//  1. Non-empty agySurfaceConfig
//  2. Non-empty availableExperiences
//  3. At least one experience carrying surfaceConfig
//  4. At least one enabled agent experience resolving to a well-formed non-unspecified MODEL_* enum
func ValidateAICodeConfigCatalog(cfg *AICodeConfigResponse) error {
	if aicodeCatalogExplicitlyUnavailable(cfg) {
		return ErrAICodeCatalogUnavailable
	}
	if cfg == nil || cfg.SurfaceConfig == nil || cfg.SurfaceConfig.IsEmpty() {
		return fmt.Errorf("aicode fetchConfig response missing agySurfaceConfig")
	}
	if len(cfg.AvailableExperiences) == 0 {
		return fmt.Errorf("aicode fetchConfig response has no availableExperiences")
	}
	hasAnySurfaceConfig := false
	for _, exp := range cfg.AvailableExperiences {
		if exp.HasSurfaceConfig {
			hasAnySurfaceConfig = true
			break
		}
	}
	if !hasAnySurfaceConfig {
		return fmt.Errorf("aicode fetchConfig response has no experiences with surfaceConfig")
	}
	agentNames := make(map[string]struct{})
	if ag := cfg.SurfaceConfig.AgentExperiences; ag != nil {
		for _, name := range ag.ExperienceNames {
			if trimmed := strings.TrimSpace(name); trimmed != "" {
				agentNames[trimmed] = struct{}{}
			}
		}
		if def := strings.TrimSpace(ag.DefaultExperience); def != "" {
			agentNames[def] = struct{}{}
		}
	}
	denied, _ := aicodeCatalogDenials(cfg)
	for _, exp := range cfg.AvailableExperiences {
		id := aicodeCatalogModelID(exp.Model)
		if _, blocked := denied[id]; blocked || !validAntigravityCatalogID(id) {
			continue
		}
		if exp.Disabled || exp.Model.Disabled || exp.Model.Unavailable || !exp.HasSurfaceConfig {
			continue
		}
		name := strings.TrimSpace(exp.Name)
		if name == "" {
			continue
		}
		if _, inAgent := agentNames[name]; !inAgent {
			continue
		}
		if isValidAICodeClientModelEnumName(exp.ClientModelEnumName) {
			return nil
		}
	}
	return fmt.Errorf("aicode fetchConfig response has no enabled agent experiences with a valid model enum")
}

// BuildAICodeCatalogHints validates cfg against all 4 Hub 2.36.0 fetchConfig
// catalog gates and constructs capability hints when valid.
func BuildAICodeCatalogHints(cfg *AICodeConfigResponse, licenses *AICodeLicensesResponse) (AntigravityModelCapabilityHints, error) {
	if errVal := ValidateAICodeConfigCatalog(cfg); errVal != nil {
		return AntigravityModelCapabilityHints{}, errVal
	}
	return MergeAICodeConfigIntoCapabilityHints(AntigravityModelCapabilityHints{}, cfg, licenses, true), nil
}

func isValidAICodeClientModelEnumName(raw string) bool {
	const prefix = "MODEL_"
	if !strings.HasPrefix(raw, prefix) || len(raw) <= len(prefix) || len(raw) > antigravityMaxModelIDBytes || raw == "MODEL_UNSPECIFIED" {
		return false
	}
	for i := len(prefix); i < len(raw); i++ {
		c := raw[i]
		if !(c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_') {
			return false
		}
	}
	return true
}

func hasOnlyAccessTokenExpiredStrictDenial(reasons []string) bool {
	hasExpired := false
	for _, reason := range reasons {
		if !antigravity.IsStrictAICodeDenialReason(reason) {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(reason), "ACCESS_TOKEN_EXPIRED") {
			hasExpired = true
			continue
		}
		return false
	}
	return hasExpired
}

func effectiveGoogleRPCProbeHTTPStatus(httpStatus, rpcCode int, rpcStatus string, isScopeInsufficient bool) int {
	if httpStatus == 0 || (httpStatus >= http.StatusOK && httpStatus < http.StatusMultipleChoices) {
		return antigravity.MapGoogleRPCErrorToHTTPCode(rpcCode, rpcStatus, isScopeInsufficient)
	}
	return httpStatus
}

func classifyStrictDenialProbeStatus(httpStatus int, rpcErr antigravity.GoogleInBandRPCError) AntigravityProbeStatus {
	effectiveStatus := effectiveGoogleRPCProbeHTTPStatus(httpStatus, rpcErr.Code, rpcErr.Status, false)
	if effectiveStatus == http.StatusUnauthorized && !rpcErr.HasUntypedDenial &&
		hasOnlyAccessTokenExpiredStrictDenial(rpcErr.ErrorInfoReasons) {
		return AntigravityProbeStatusUnauthorized
	}
	return AntigravityProbeStatusForbidden
}

// ClassifyAntigravityAICodeProbe classifies an observed response without
// controlling the host's transport, retries, caching or persistence.
func ClassifyAntigravityAICodeProbe(httpStatus int, rpcErr AntigravityRPCError, hasRPC bool, body []byte) AntigravityProbeStatus {
	// 1. Strict structured ErrorInfo denials (ACCOUNT_SUSPENDED, USER_DISABLED,
	// TOS_VIOLATION, AI_POLICY_REQUIRED, VALIDATION_REQUIRED, hard-billing and
	// terminal account/policy denials) ALWAYS take highest precedence — even over
	// HTTP 429 / RESOURCE_EXHAUSTED, scope cooldown, location block, or backend
	// permission-denied fallback.
	if hasRPC && rpcErr.HasStrictDenial {
		return classifyStrictDenialProbeStatus(httpStatus, rpcErr)
	}

	isWireInBand := httpStatus == 0 || (httpStatus >= http.StatusOK && httpStatus < http.StatusMultipleChoices)
	effectiveStatus := httpStatus
	if isWireInBand && hasRPC {
		effectiveStatus = antigravity.MapGoogleRPCErrorToHTTPCode(rpcErr.Code, rpcErr.Status, rpcErr.IsScopeInsufficient)
	}

	// 2. Pure ACCESS_TOKEN_SCOPE_INSUFFICIENT / OAuth invalid_scope with exact
	//    HTTP status gating: structured ErrorInfo on 400/403, OAuth invalid_scope
	//    only on 400 (or in-band 0), and unstructured scope text only on 403 (or in-band 0).
	isScope := false
	if hasRPC {
		isScope = rpcErr.IsScopeInsufficientForHTTPStatus(effectiveStatus)
	}
	if !isScope && !hasRPC && (isWireInBand || effectiveStatus == http.StatusForbidden) &&
		strings.Contains(strings.ToUpper(string(body)), "ACCESS_TOKEN_SCOPE_INSUFFICIENT") {
		isScope = true
	}
	if isScope {
		return AntigravityProbeStatusScopeInsufficient
	}

	// 3. LOCATION_NOT_ELIGIBLE (HTTP 403 or HTTP 200 in-band gRPC 7 / 403 / PERMISSION_DENIED).
	if effectiveStatus == http.StatusForbidden && hasRPC && rpcErr.IsLocationNotEligible {
		return AntigravityProbeStatusLocationNotEligible
	}

	// 4. Strict 06 §19.3 zero-ErrorInfo backend 403 PERMISSION_DENIED:
	//    - Actual wire HTTP status MUST be 403 Forbidden (never HTTP 200 in-band)
	//    - Unwrapped JSON error object MUST explicitly declare exact status == "PERMISSION_DENIED"
	//    - Zero type.googleapis.com/google.rpc.ErrorInfo details
	//    - Not a scope-insufficient error (already handled in step 2; ignores non-ErrorInfo DebugInfo.detail)
	if httpStatus == http.StatusForbidden && hasRPC && !rpcErr.HasErrorInfo &&
		rpcErr.RawStatus == "PERMISSION_DENIED" && !isScope {
		return AntigravityProbeStatusBackendPermissionDenied
	}

	if !hasRPC && (httpStatus == http.StatusMethodNotAllowed || httpStatus == http.StatusNotImplemented) {
		return AntigravityProbeStatusUnsupported
	}

	return classifyGoogleRPCProbeStatus(httpStatus, rpcErr.Code, rpcErr.Status, false)
}

func classifyGoogleRPCProbeStatus(httpStatus, rpcCode int, rpcStatus string, isScopeInsufficient bool) AntigravityProbeStatus {
	if isScopeInsufficient {
		return AntigravityProbeStatusScopeInsufficient
	}
	effectiveStatus := effectiveGoogleRPCProbeHTTPStatus(httpStatus, rpcCode, rpcStatus, false)
	switch effectiveStatus {
	case http.StatusUnauthorized:
		return AntigravityProbeStatusUnauthorized
	case http.StatusForbidden:
		return AntigravityProbeStatusForbidden
	case http.StatusTooManyRequests:
		return AntigravityProbeStatusRateLimited
	default:
		return AntigravityProbeStatusError
	}
}

func mapGoogleRPCErrorToHTTPCode(rpcCode int, rpcStatus string, isScopeInsufficient bool) int {
	return antigravity.MapGoogleRPCErrorToHTTPCode(rpcCode, rpcStatus, isScopeInsufficient)
}

func parsePersistedOptionalAntigravityModelSet(rawMap map[string]any, keys ...string) map[string]struct{} {
	for _, key := range keys {
		raw, exists := rawMap[key]
		if !exists || raw == nil {
			continue
		}
		if set, ok := parsePersistedAntigravityModelSet(raw); ok && len(set) > 0 {
			return set
		}
	}
	return nil
}

func parsePersistedAntigravityBoolMap(raw any) map[string]bool {
	if raw == nil {
		return nil
	}
	var out map[string]bool
	switch entries := raw.(type) {
	case map[string]any:
		for k, v := range entries {
			trimmedKey := strings.TrimSpace(k)
			if trimmedKey == "" {
				continue
			}
			if b, ok := v.(bool); ok {
				if out == nil {
					out = make(map[string]bool)
				}
				out[trimmedKey] = b
			}
		}
	case map[string]bool:
		for k, v := range entries {
			trimmedKey := strings.TrimSpace(k)
			if trimmedKey == "" {
				continue
			}
			if out == nil {
				out = make(map[string]bool)
			}
			out[trimmedKey] = v
		}
	}
	return out
}

func buildPersistedAICodeExperienceGroup(g *AICodeExperienceGroup) map[string]any {
	if g.IsEmpty() {
		return nil
	}
	out := make(map[string]any)
	if len(g.ExperienceNames) > 0 {
		names := make([]any, 0, len(g.ExperienceNames))
		for _, name := range g.ExperienceNames {
			if trimmed := strings.TrimSpace(name); trimmed != "" {
				names = append(names, trimmed)
			}
		}
		if len(names) > 0 {
			out["experienceNames"] = names
		}
	}
	if def := strings.TrimSpace(g.DefaultExperience); def != "" {
		out["defaultExperience"] = def
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func buildPersistedAICodeSurfaceConfig(sc *AICodeSurfaceConfig) map[string]any {
	if sc.IsEmpty() {
		return nil
	}
	out := make(map[string]any)
	add := func(key string, g *AICodeExperienceGroup) {
		if persisted := buildPersistedAICodeExperienceGroup(g); len(persisted) > 0 {
			out[key] = persisted
		}
	}
	add("imageGenerationExperiences", sc.ImageGenerationExperiences)
	add("commitMessageExperiences", sc.CommitMessageExperiences)
	add("webSearchExperiences", sc.WebSearchExperiences)
	add("agentExperiences", sc.AgentExperiences)
	add("tieredFlashLiteExperiences", sc.TieredFlashLiteExperiences)
	add("tieredFlashExperiences", sc.TieredFlashExperiences)
	add("tieredProExperiences", sc.TieredProExperiences)
	add("audioTranscriptionExperiences", sc.AudioTranscriptionExperiences)
	if len(out) == 0 {
		return nil
	}
	return out
}

func parsePersistedAICodeExperienceGroup(raw any) *AICodeExperienceGroup {
	rawMap, ok := raw.(map[string]any)
	if !ok || len(rawMap) == 0 {
		return nil
	}
	group := &AICodeExperienceGroup{}
	if def, okDef := rawMap["defaultExperience"].(string); okDef {
		group.DefaultExperience = strings.Clone(strings.TrimSpace(def))
	}
	switch items := rawMap["experienceNames"].(type) {
	case []any:
		for _, item := range items {
			if s, okStr := item.(string); okStr {
				if trimmed := strings.TrimSpace(s); trimmed != "" {
					group.ExperienceNames = append(group.ExperienceNames, strings.Clone(trimmed))
				}
			}
		}
	case []string:
		for _, s := range items {
			if trimmed := strings.TrimSpace(s); trimmed != "" {
				group.ExperienceNames = append(group.ExperienceNames, strings.Clone(trimmed))
			}
		}
	}
	if group.IsEmpty() {
		return nil
	}
	return group
}

func parsePersistedAICodeSurfaceConfig(raw any) *AICodeSurfaceConfig {
	rawMap, ok := raw.(map[string]any)
	if !ok || len(rawMap) == 0 {
		return nil
	}
	sc := &AICodeSurfaceConfig{
		ImageGenerationExperiences:    parsePersistedAICodeExperienceGroup(rawMap["imageGenerationExperiences"]),
		CommitMessageExperiences:      parsePersistedAICodeExperienceGroup(rawMap["commitMessageExperiences"]),
		WebSearchExperiences:          parsePersistedAICodeExperienceGroup(rawMap["webSearchExperiences"]),
		AgentExperiences:              parsePersistedAICodeExperienceGroup(rawMap["agentExperiences"]),
		TieredFlashLiteExperiences:    parsePersistedAICodeExperienceGroup(rawMap["tieredFlashLiteExperiences"]),
		TieredFlashExperiences:        parsePersistedAICodeExperienceGroup(rawMap["tieredFlashExperiences"]),
		TieredProExperiences:          parsePersistedAICodeExperienceGroup(rawMap["tieredProExperiences"]),
		AudioTranscriptionExperiences: parsePersistedAICodeExperienceGroup(rawMap["audioTranscriptionExperiences"]),
	}
	if sc.IsEmpty() {
		return nil
	}
	return sc
}
