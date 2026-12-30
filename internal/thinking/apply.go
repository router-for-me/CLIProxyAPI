// Package thinking provides unified thinking configuration processing.
package thinking

import (
	"context"
	"strconv"
	"strings"
	"sync"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/antigravitycatalog"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	log "github.com/sirupsen/logrus"
)

func thinkingLogWithFields(ctx context.Context, fields log.Fields) *log.Entry {
	return util.LogWithRequestID(ctx).WithFields(fields)
}

type pluginProviderApplier struct {
	owner    string
	priority int
	applier  ProviderApplier
}

var providerAppliersMu sync.RWMutex

// nativeProviderAppliers maps built-in provider names to their implementations.
var nativeProviderAppliers = map[string]ProviderApplier{
	"gemini":      nil,
	"claude":      nil,
	"openai":      nil,
	"codex":       nil,
	"antigravity": nil,
	"kimi":        nil,
	"kimi-ai":     nil,
	"kimi.ai":     nil,
	"kimi.com":    nil,
	"xai":         nil,
}

// pluginProviderAppliers maps plugin-owned provider names to their implementations.
var pluginProviderAppliers = map[string]pluginProviderApplier{}

// GetProviderApplier returns the ProviderApplier for the given provider name.
// Returns nil if the provider is not registered.
func GetProviderApplier(provider string) ProviderApplier {
	provider = normalizedProviderName(provider)
	if provider == "" {
		return nil
	}
	providerAppliersMu.RLock()
	defer providerAppliersMu.RUnlock()
	if nativeApplier, okNative := nativeProviderAppliers[provider]; okNative {
		return nativeApplier
	}
	return pluginProviderAppliers[provider].applier
}

func getPluginProviderApplier(provider string) ProviderApplier {
	provider = normalizedProviderName(provider)
	if provider == "" {
		return nil
	}
	providerAppliersMu.RLock()
	defer providerAppliersMu.RUnlock()
	return pluginProviderAppliers[provider].applier
}

func resolveProviderApplier(providerFormat, providerKey string) (ProviderApplier, bool) {
	if applier := getPluginProviderApplier(providerKey); applier != nil {
		return applier, true
	}
	if applier := getPluginProviderApplier(providerFormat); applier != nil {
		return applier, true
	}
	return GetProviderApplier(providerFormat), false
}

// RegisterProvider registers a provider applier by name.
func RegisterProvider(name string, applier ProviderApplier) {
	name = normalizedProviderName(name)
	if name == "" {
		return
	}
	providerAppliersMu.Lock()
	defer providerAppliersMu.Unlock()
	nativeProviderAppliers[name] = applier
}

// RegisterPluginProvider registers a plugin-owned provider applier.
func RegisterPluginProvider(owner string, name string, priority int, applier ProviderApplier) bool {
	owner = strings.TrimSpace(owner)
	name = normalizedProviderName(name)
	if owner == "" || name == "" || applier == nil {
		return false
	}
	providerAppliersMu.Lock()
	defer providerAppliersMu.Unlock()
	if _, native := nativeProviderAppliers[name]; native {
		return false
	}
	current, exists := pluginProviderAppliers[name]
	if exists && (current.priority > priority || (current.priority == priority && current.owner <= owner)) {
		return false
	}
	pluginProviderAppliers[name] = pluginProviderApplier{
		owner:    owner,
		priority: priority,
		applier:  applier,
	}
	return true
}

// UnregisterPluginProviders removes all provider appliers owned by one plugin.
func UnregisterPluginProviders(owner string) {
	owner = strings.TrimSpace(owner)
	if owner == "" {
		return
	}
	providerAppliersMu.Lock()
	defer providerAppliersMu.Unlock()
	for provider, record := range pluginProviderAppliers {
		if record.owner == owner {
			delete(pluginProviderAppliers, provider)
		}
	}
}

// ClearPluginProviders removes all plugin-owned provider appliers.
func ClearPluginProviders() {
	providerAppliersMu.Lock()
	defer providerAppliersMu.Unlock()
	pluginProviderAppliers = map[string]pluginProviderApplier{}
}

func normalizedProviderName(provider string) string {
	return strings.ToLower(strings.TrimSpace(provider))
}

// IsUserDefinedModel reports whether the model is a user-defined model that should
// have thinking configuration passed through without validation.
func IsUserDefinedModel(modelInfo *registry.ModelInfo) bool {
	if modelInfo == nil {
		return true
	}
	return modelInfo.UserDefined
}

// ApplyThinking applies thinking configuration to a request body.
func ApplyThinking(body []byte, model string, fromFormat string, toFormat string, providerKey string) ([]byte, error) {
	return ApplyThinkingContext(context.Background(), body, model, fromFormat, toFormat, providerKey)
}

// ApplyThinkingContext applies thinking configuration to a request body while
// tagging logs with the request ID from ctx.
func ApplyThinkingContext(ctx context.Context, body []byte, model string, fromFormat string, toFormat string, providerKey string) ([]byte, error) {
	summaryConfig := ExtractSummaryConfig(body, toFormat)
	return applyThinking(ctx, body, nil, model, fromFormat, toFormat, providerKey, nil, false, summaryConfig)
}

// ApplyThinkingDoc applies thinking configuration to doc in place.
func ApplyThinkingDoc(doc *ojson.Doc, model, fromFormat, toFormat, providerKey string) error {
	return ApplyThinkingDocContext(context.Background(), doc, model, fromFormat, toFormat, providerKey)
}

// ApplyThinkingDocContext applies thinking configuration to doc in place while
// tagging logs with the request ID from ctx.
func ApplyThinkingDocContext(ctx context.Context, doc *ojson.Doc, model, fromFormat, toFormat, providerKey string) error {
	if doc == nil {
		return nil
	}
	summaryConfig := ExtractSummaryConfigDoc(doc, toFormat)
	_, _, err := applyThinkingDocCore(ctx, doc, doc.Len() > 0, nil, nil, model, fromFormat, toFormat, providerKey, nil, false, summaryConfig)
	return err
}

// ApplyThinkingWithSummary applies canonical thinking effort while preserving
// summary visibility extracted from the original source request.
func ApplyThinkingWithSummary(body []byte, model string, fromFormat string, toFormat string, providerKey string, summaryConfig SummaryConfig) ([]byte, error) {
	return ApplyThinkingWithSummaryContext(context.Background(), body, model, fromFormat, toFormat, providerKey, summaryConfig)
}

// ApplyThinkingWithSummaryContext applies canonical thinking effort while
// tagging logs with the request ID from ctx.
func ApplyThinkingWithSummaryContext(ctx context.Context, body []byte, model string, fromFormat string, toFormat string, providerKey string, summaryConfig SummaryConfig) ([]byte, error) {
	return applyThinking(ctx, body, nil, model, fromFormat, toFormat, providerKey, nil, false, summaryConfig)
}

// ApplyThinkingWithSummaryDoc applies canonical thinking effort onto doc in place
// while preserving summary visibility extracted from the original source request.
func ApplyThinkingWithSummaryDoc(doc *ojson.Doc, model, fromFormat, toFormat, providerKey string, summaryConfig SummaryConfig) error {
	return ApplyThinkingWithSummaryDocContext(context.Background(), doc, model, fromFormat, toFormat, providerKey, summaryConfig)
}

// ApplyThinkingWithSummaryDocContext applies canonical thinking effort onto doc
// in place while tagging logs with the request ID from ctx.
func ApplyThinkingWithSummaryDocContext(ctx context.Context, doc *ojson.Doc, model, fromFormat, toFormat, providerKey string, summaryConfig SummaryConfig) error {
	if doc == nil {
		return nil
	}
	_, _, err := applyThinkingDocCore(ctx, doc, doc.Len() > 0, nil, nil, model, fromFormat, toFormat, providerKey, nil, false, summaryConfig)
	return err
}

// ApplyThinkingWithSourceAndSummary applies thinking using the original source
// request when translation has already changed the target protocol.
func ApplyThinkingWithSourceAndSummary(body, sourceBody []byte, model, fromFormat, toFormat, providerKey string, summaryConfig SummaryConfig, normalizedUpdatesChanged ...bool) ([]byte, error) {
	return ApplyThinkingWithSourceAndSummaryContext(context.Background(), body, sourceBody, model, fromFormat, toFormat, providerKey, summaryConfig, normalizedUpdatesChanged...)
}

// ApplyThinkingWithSourceAndSummaryContext applies thinking using the original
// source request while tagging logs with the request ID from ctx.
func ApplyThinkingWithSourceAndSummaryContext(ctx context.Context, body, sourceBody []byte, model, fromFormat, toFormat, providerKey string, summaryConfig SummaryConfig, normalizedUpdatesChanged ...bool) ([]byte, error) {
	return applyThinking(ctx, body, sourceBody, model, fromFormat, toFormat, providerKey, nil, false, summaryConfig, normalizedUpdatesChanged...)
}

// ApplyThinkingWithSourceAndSummaryDoc applies thinking onto doc in place using
// the original source request.
func ApplyThinkingWithSourceAndSummaryDoc(doc *ojson.Doc, sourceBody []byte, model, fromFormat, toFormat, providerKey string, summaryConfig SummaryConfig, normalizedUpdatesChanged ...bool) error {
	return ApplyThinkingWithSourceAndSummaryDocContext(context.Background(), doc, sourceBody, model, fromFormat, toFormat, providerKey, summaryConfig, normalizedUpdatesChanged...)
}

// ApplyThinkingWithSourceAndSummaryDocContext applies thinking onto doc in place
// using the original source request while tagging logs with the request ID from ctx.
func ApplyThinkingWithSourceAndSummaryDocContext(ctx context.Context, doc *ojson.Doc, sourceBody []byte, model, fromFormat, toFormat, providerKey string, summaryConfig SummaryConfig, normalizedUpdatesChanged ...bool) error {
	if doc == nil {
		return nil
	}
	_, _, err := applyThinkingDocCore(ctx, doc, doc.Len() > 0, nil, sourceBody, model, fromFormat, toFormat, providerKey, nil, false, summaryConfig, normalizedUpdatesChanged...)
	return err
}

// ApplyThinkingWithFallbackModelInfoAndSummary applies thinking using the global
// registry first and falls back to fallbackModelInfo when the registry has no
// entry for the model.
func ApplyThinkingWithFallbackModelInfoAndSummary(body, sourceBody []byte, model, fromFormat, toFormat, providerKey string, fallbackModelInfo *registry.ModelInfo, summaryConfig SummaryConfig, normalizedUpdatesChanged ...bool) ([]byte, error) {
	return ApplyThinkingWithFallbackModelInfoAndSummaryContext(context.Background(), body, sourceBody, model, fromFormat, toFormat, providerKey, fallbackModelInfo, summaryConfig, normalizedUpdatesChanged...)
}

// ApplyThinkingWithFallbackModelInfoAndSummaryContext applies thinking using the
// global registry with fallbackModelInfo while tagging logs with the request ID from ctx.
func ApplyThinkingWithFallbackModelInfoAndSummaryContext(ctx context.Context, body, sourceBody []byte, model, fromFormat, toFormat, providerKey string, fallbackModelInfo *registry.ModelInfo, summaryConfig SummaryConfig, normalizedUpdatesChanged ...bool) ([]byte, error) {
	return applyThinking(ctx, body, sourceBody, model, fromFormat, toFormat, providerKey, fallbackModelInfo, false, summaryConfig, normalizedUpdatesChanged...)
}

// ApplyThinkingWithFallbackModelInfoAndSummaryDoc applies thinking onto doc in place
// using the global registry first and falling back to fallbackModelInfo.
func ApplyThinkingWithFallbackModelInfoAndSummaryDoc(doc *ojson.Doc, sourceBody []byte, model, fromFormat, toFormat, providerKey string, fallbackModelInfo *registry.ModelInfo, summaryConfig SummaryConfig, normalizedUpdatesChanged ...bool) error {
	_, err := ApplyThinkingWithFallbackModelInfoAndSummaryDocWithInputItems(doc, nil, sourceBody, model, fromFormat, toFormat, providerKey, fallbackModelInfo, summaryConfig, normalizedUpdatesChanged...)
	return err
}

// ApplyThinkingWithFallbackModelInfoAndSummaryDocContext applies thinking onto doc
// in place while tagging logs with the request ID from ctx.
func ApplyThinkingWithFallbackModelInfoAndSummaryDocContext(ctx context.Context, doc *ojson.Doc, sourceBody []byte, model, fromFormat, toFormat, providerKey string, fallbackModelInfo *registry.ModelInfo, summaryConfig SummaryConfig, normalizedUpdatesChanged ...bool) error {
	_, err := ApplyThinkingWithFallbackModelInfoAndSummaryDocWithInputItemsContext(ctx, doc, nil, sourceBody, model, fromFormat, toFormat, providerKey, fallbackModelInfo, summaryConfig, normalizedUpdatesChanged...)
	return err
}

// ApplyThinkingWithFallbackModelInfoAndSummaryDocWithInputItems applies thinking
// onto doc in place while reusing a caller-supplied input items slice.
func ApplyThinkingWithFallbackModelInfoAndSummaryDocWithInputItems(doc *ojson.Doc, inputItems []ojson.Result, sourceBody []byte, model, fromFormat, toFormat, providerKey string, fallbackModelInfo *registry.ModelInfo, summaryConfig SummaryConfig, normalizedUpdatesChanged ...bool) ([]ojson.Result, error) {
	return ApplyThinkingWithFallbackModelInfoAndSummaryDocWithInputItemsContext(context.Background(), doc, inputItems, sourceBody, model, fromFormat, toFormat, providerKey, fallbackModelInfo, summaryConfig, normalizedUpdatesChanged...)
}

// ApplyThinkingWithFallbackModelInfoAndSummaryDocWithInputItemsContext applies
// thinking onto doc in place while reusing inputItems and tagging logs with ctx.
func ApplyThinkingWithFallbackModelInfoAndSummaryDocWithInputItemsContext(ctx context.Context, doc *ojson.Doc, inputItems []ojson.Result, sourceBody []byte, model, fromFormat, toFormat, providerKey string, fallbackModelInfo *registry.ModelInfo, summaryConfig SummaryConfig, normalizedUpdatesChanged ...bool) ([]ojson.Result, error) {
	if doc == nil {
		return inputItems, nil
	}
	updatedItems, _, err := applyThinkingDocCore(ctx, doc, doc.Len() > 0, inputItems, sourceBody, model, fromFormat, toFormat, providerKey, fallbackModelInfo, false, summaryConfig, normalizedUpdatesChanged...)
	return updatedItems, err
}

// ApplyThinkingWithModelInfo applies thinking with the exact configured model
// definition selected for an API-key execution attempt while preserving summary
// visibility from the original source body.
func ApplyThinkingWithModelInfo(body, sourceBody []byte, model string, fromFormat string, toFormat string, providerKey string, modelInfo *registry.ModelInfo) ([]byte, error) {
	summaryConfig := ExtractSummaryConfig(sourceBody, fromFormat)
	if len(sourceBody) == 0 {
		summaryConfig = ExtractSummaryConfig(body, toFormat)
	}
	return ApplyThinkingWithModelInfoAndSummary(body, sourceBody, model, fromFormat, toFormat, providerKey, modelInfo, summaryConfig)
}

// ApplyThinkingWithModelInfoDoc applies thinking onto doc in place with the exact
// configured model definition.
func ApplyThinkingWithModelInfoDoc(doc *ojson.Doc, sourceBody []byte, model string, fromFormat string, toFormat string, providerKey string, modelInfo *registry.ModelInfo) error {
	if doc == nil {
		return nil
	}
	summaryConfig := ExtractSummaryConfig(sourceBody, fromFormat)
	if len(sourceBody) == 0 {
		summaryConfig = ExtractSummaryConfigDoc(doc, toFormat)
	}
	return ApplyThinkingWithModelInfoAndSummaryDoc(doc, sourceBody, model, fromFormat, toFormat, providerKey, modelInfo, summaryConfig)
}

// ApplyThinkingWithModelInfoAndSummary applies the exact configured model
// definition with a summary intent already resolved across source translation
// and plugin normalization.
func ApplyThinkingWithModelInfoAndSummary(body, sourceBody []byte, model string, fromFormat string, toFormat string, providerKey string, modelInfo *registry.ModelInfo, summaryConfig SummaryConfig, normalizedUpdatesChanged ...bool) ([]byte, error) {
	return ApplyThinkingWithModelInfoAndSummaryContext(context.Background(), body, sourceBody, model, fromFormat, toFormat, providerKey, modelInfo, summaryConfig, normalizedUpdatesChanged...)
}

// ApplyThinkingWithModelInfoAndSummaryContext applies the exact configured model
// definition with a pre-resolved summary intent while tagging logs with ctx.
func ApplyThinkingWithModelInfoAndSummaryContext(ctx context.Context, body, sourceBody []byte, model string, fromFormat string, toFormat string, providerKey string, modelInfo *registry.ModelInfo, summaryConfig SummaryConfig, normalizedUpdatesChanged ...bool) ([]byte, error) {
	return applyThinking(ctx, body, sourceBody, model, fromFormat, toFormat, providerKey, modelInfo, true, summaryConfig, normalizedUpdatesChanged...)
}

// ApplyThinkingWithModelInfoAndSummaryDoc applies the exact configured model
// definition onto doc in place with a pre-resolved summary intent.
func ApplyThinkingWithModelInfoAndSummaryDoc(doc *ojson.Doc, sourceBody []byte, model string, fromFormat string, toFormat string, providerKey string, modelInfo *registry.ModelInfo, summaryConfig SummaryConfig, normalizedUpdatesChanged ...bool) error {
	_, err := ApplyThinkingWithModelInfoAndSummaryDocWithInputItems(doc, nil, sourceBody, model, fromFormat, toFormat, providerKey, modelInfo, summaryConfig, normalizedUpdatesChanged...)
	return err
}

// ApplyThinkingWithModelInfoAndSummaryDocContext applies the exact configured model
// definition onto doc in place while tagging logs with the request ID from ctx.
func ApplyThinkingWithModelInfoAndSummaryDocContext(ctx context.Context, doc *ojson.Doc, sourceBody []byte, model string, fromFormat string, toFormat string, providerKey string, modelInfo *registry.ModelInfo, summaryConfig SummaryConfig, normalizedUpdatesChanged ...bool) error {
	_, err := ApplyThinkingWithModelInfoAndSummaryDocWithInputItemsContext(ctx, doc, nil, sourceBody, model, fromFormat, toFormat, providerKey, modelInfo, summaryConfig, normalizedUpdatesChanged...)
	return err
}

// ApplyThinkingWithModelInfoAndSummaryDocWithInputItems applies the exact
// configured model definition onto doc in place while reusing inputItems.
func ApplyThinkingWithModelInfoAndSummaryDocWithInputItems(doc *ojson.Doc, inputItems []ojson.Result, sourceBody []byte, model string, fromFormat string, toFormat string, providerKey string, modelInfo *registry.ModelInfo, summaryConfig SummaryConfig, normalizedUpdatesChanged ...bool) ([]ojson.Result, error) {
	return ApplyThinkingWithModelInfoAndSummaryDocWithInputItemsContext(context.Background(), doc, inputItems, sourceBody, model, fromFormat, toFormat, providerKey, modelInfo, summaryConfig, normalizedUpdatesChanged...)
}

// ApplyThinkingWithModelInfoAndSummaryDocWithInputItemsContext applies the exact
// configured model definition onto doc in place while reusing inputItems and tagging logs with ctx.
func ApplyThinkingWithModelInfoAndSummaryDocWithInputItemsContext(ctx context.Context, doc *ojson.Doc, inputItems []ojson.Result, sourceBody []byte, model string, fromFormat string, toFormat string, providerKey string, modelInfo *registry.ModelInfo, summaryConfig SummaryConfig, normalizedUpdatesChanged ...bool) ([]ojson.Result, error) {
	if doc == nil {
		return inputItems, nil
	}
	updatedItems, _, err := applyThinkingDocCore(ctx, doc, doc.Len() > 0, inputItems, sourceBody, model, fromFormat, toFormat, providerKey, modelInfo, true, summaryConfig, normalizedUpdatesChanged...)
	return updatedItems, err
}

func applyThinking(ctx context.Context, body, sourceBody []byte, model string, fromFormat string, toFormat string, providerKey string, resolvedModelInfo *registry.ModelInfo, modelInfoResolved bool, summaryConfig SummaryConfig, normalizedUpdatesChanged ...bool) ([]byte, error) {
	docValid := len(body) > 0 && ojson.ValidBytes(body)
	doc := ojson.NewDoc(body)
	_, modified, err := applyThinkingDocCore(ctx, doc, docValid, nil, sourceBody, model, fromFormat, toFormat, providerKey, resolvedModelInfo, modelInfoResolved, summaryConfig, normalizedUpdatesChanged...)
	if !modified {
		return body, err
	}
	return doc.Bytes(), err
}

func applyThinkingDocCore(ctx context.Context, doc *ojson.Doc, docValid bool, inputItems []ojson.Result, sourceBody []byte, model string, fromFormat string, toFormat string, providerKey string, resolvedModelInfo *registry.ModelInfo, modelInfoResolved bool, summaryConfig SummaryConfig, normalizedUpdatesChanged ...bool) ([]ojson.Result, bool, error) {
	if doc == nil {
		return inputItems, false, nil
	}
	modified := false
	providerFormat := strings.ToLower(strings.TrimSpace(toFormat))
	if providerFormat == "openai-response" {
		providerFormat = "codex"
	}
	providerKey = strings.ToLower(strings.TrimSpace(providerKey))
	if providerKey == "" {
		providerKey = providerFormat
	}
	fromFormat = strings.ToLower(strings.TrimSpace(fromFormat))
	if fromFormat == "" {
		fromFormat = providerFormat
	}
	// 1. Parse suffix and get modelInfo
	suffixResult := ParseSuffix(model)
	baseModel := suffixResult.ModelName
	modelInfo := resolvedModelInfo
	if !modelInfoResolved {
		if lookedUp := registry.LookupModelInfo(baseModel, providerKey); lookedUp != nil {
			modelInfo = lookedUp
		}
	}

	// Resolve source intent before stripping unsupported target input items.
	updatesChanged := len(normalizedUpdatesChanged) > 0 && normalizedUpdatesChanged[0]
	var sourceConfig ThinkingConfig
	if isResponsesFormat(fromFormat) {
		if !updatesChanged || providerFormat == "codex" || providerFormat == "xai" {
			if !updatesChanged && len(sourceBody) > 0 {
				sourceConfig = extractCodexUsageConfig(sourceBody)
			} else {
				sourceConfig = extractCodexUsageConfigDocWithItems(doc, docValid, inputItems)
			}
		}
	}
	responseTarget := providerFormat == "codex" || providerFormat == "xai"
	supportsUpdates := modelInfo != nil && modelInfo.SupportConfigurationUpdate
	if responseTarget && !supportsUpdates {
		var stripped bool
		inputItems, stripped = stripConfigurationUpdatesDocWithItems(doc, docValid, inputItems)
		if stripped {
			modified = true
		}
	}
	nativeResponses := responseTarget && isResponsesFormat(fromFormat) && supportsUpdates

	// 2. Route check: Get provider applier after target cleanup.
	applier, isPluginApplier := resolveProviderApplier(providerFormat, providerKey)
	if applier == nil {
		thinkingLogWithFields(ctx, log.Fields{
			"provider": providerFormat,
			"model":    model,
		}).Debug("thinking: unknown provider, passthrough |")
		return inputItems, modified, nil
	}

	// 3. Model capability check
	if (isOpenAIFamily(providerFormat) || providerFormat == "xai") && !isPluginApplier && detectModelCapability(modelInfo) == CapabilityHybrid {
		// OpenAI Chat/Responses and xAI appliers accept effort levels only.
		// Keep the original budget range in the model catalog.
		levelModel, levelSupport := *modelInfo, *modelInfo.Thinking
		levelSupport.Min, levelSupport.Max = 0, 0
		levelModel.Thinking = &levelSupport
		modelInfo = &levelModel
	}
	if nativeResponses {
		var normalized bool
		var errNormalize error
		inputItems, normalized, errNormalize = normalizeNativeResponsesEffortDocWithItems(ctx, doc, docValid, inputItems, modelInfo, applier, fromFormat, providerFormat, HasThinkingSuffix(model))
		modified = modified || normalized
		if errNormalize != nil {
			return inputItems, modified, errNormalize
		}
	}
	if !suffixResult.HasSuffix && len(sourceBody) > 0 && isResponsesFormat(fromFormat) && !docValid && hasThinkingConfig(extractConfigurationUpdateConfig(sourceBody)) {
		// Do not rebuild a malformed target from a separate source update.
		return inputItems, modified, nil
	}
	if nativeResponses && !suffixResult.HasSuffix {
		// Native Responses preserves the baseline and update timeline after validation.
		if log.IsLevelEnabled(log.DebugLevel) && (modelInfo.Thinking != nil || modelInfo.UserDefined) {
			if config := extractCodexUsageConfigDocWithItems(doc, docValid, inputItems); hasThinkingConfig(config) {
				fields := log.Fields{
					"provider": providerKey,
					"model":    modelInfo.ID,
					"mode":     config.Mode,
					"budget":   config.Budget,
					"level":    config.Level,
				}
				if baseline := extractCodexConfigFromGetter(doc.Get); baseline.Mode == ModeLevel {
					fields["baseline_level"] = baseline.Level
				}
				entry := thinkingLogWithFields(ctx, fields)
				entry.Debug("thinking: original config from request |")
				entry.Debug("thinking: processed config to apply |")
			}
		}
		return inputItems, modified, nil
	}
	if !isPluginApplier && fromFormat == "claude" && providerFormat == "claude" && !suffixResult.HasSuffix && (!docValid || !doc.Get("thinking").Exists() || doc.Get("thinking").Type == ojson.Null) {
		// Native Claude effort is independent of thinking activation.
		if applySummaryConfigForProviderDoc(doc, docValid, providerFormat, baseModel, providerKey, modelInfo, summaryConfig) {
			modified = true
		}
		return inputItems, modified, nil
	}
	if IsUserDefinedModel(modelInfo) || (isPluginApplier && modelInfo.Thinking == nil) {
		var userMod bool
		var errUser error
		inputItems, userMod, errUser = applyUserDefinedModelDocWithItems(ctx, doc, docValid, inputItems, modelInfo, fromFormat, providerFormat, providerKey, suffixResult, sourceConfig, nativeResponses, summaryConfig)
		return inputItems, modified || userMod, errUser
	}
	if modelInfo.Thinking == nil {
		if responseTarget {
			if stripResponsesEffortDoc(doc, docValid) {
				thinkingLogWithFields(ctx, log.Fields{
					"model":    baseModel,
					"provider": providerFormat,
				}).Debug("thinking: model does not support thinking, stripping config |")
				return inputItems, true, nil
			}
			thinkingLogWithFields(ctx, log.Fields{
				"provider": providerFormat,
				"model":    baseModel,
			}).Debug("thinking: model does not support thinking, passthrough |")
			return inputItems, modified, nil
		}
		config := extractThinkingConfigDoc(doc, docValid, providerFormat)
		hasRawThinkingField := docValid && ((providerFormat == "claude" && doc.Get("thinking").Exists()) ||
			(providerFormat == "openai" && doc.Get("reasoning_effort").Exists()))
		if hasThinkingConfig(config) || summaryConfig.Mode != SummaryUnspecified || hasRawThinkingField {
			thinkingLogWithFields(ctx, log.Fields{
				"model":    baseModel,
				"provider": providerFormat,
			}).Debug("thinking: model does not support thinking, stripping config |")
			if docValid && stripThinkingFieldsDoc(doc, providerFormat) {
				modified = true
			}
			return inputItems, modified, nil
		}
		if docValid && (providerFormat == "gemini" || providerFormat == "antigravity" || providerFormat == "interactions") && stripThinkingFieldsDoc(doc, providerFormat) {
			thinkingLogWithFields(ctx, log.Fields{
				"model":    baseModel,
				"provider": providerFormat,
			}).Debug("thinking: model does not support thinking, stripping config |")
			return inputItems, true, nil
		}
		thinkingLogWithFields(ctx, log.Fields{
			"provider": providerFormat,
			"model":    baseModel,
		}).Debug("thinking: model does not support thinking, passthrough |")
		return inputItems, modified, nil
	}

	// 4. Get config: suffix priority over body
	var config ThinkingConfig
	if suffixResult.HasSuffix {
		config = parseSuffixToConfigContext(ctx, suffixResult.RawSuffix, providerFormat, model)
		if !hasThinkingConfig(config) && !nativeResponses && strings.TrimSpace(suffixResult.RawSuffix) != "" && !strings.EqualFold(strings.TrimSpace(modelInfo.ID), strings.TrimSpace(model)) {
			config = ThinkingConfig{Mode: ModeLevel, Level: ThinkingLevel(strings.TrimSpace(suffixResult.RawSuffix))}
		}
		thinkingLogWithFields(ctx, log.Fields{
			"provider": providerKey,
			"model":    model,
			"mode":     config.Mode,
			"budget":   config.Budget,
			"level":    config.Level,
		}).Debug("thinking: config from model suffix |")
	} else {
		config = sourceConfig
		if !hasThinkingConfig(config) && !updatesChanged && modelInfoResolved && len(sourceBody) > 0 {
			config = extractSourceThinkingConfig(sourceBody, fromFormat)
		}
		if !hasThinkingConfig(config) {
			config = extractThinkingConfigDoc(doc, docValid, providerFormat)
		}
		if !hasThinkingConfig(config) && fromFormat != providerFormat {
			config = extractThinkingConfigDoc(doc, docValid, fromFormat)
		}
		if hasThinkingConfig(config) {
			thinkingLogWithFields(ctx, log.Fields{
				"provider": providerKey,
				"model":    modelInfo.ID,
				"mode":     config.Mode,
				"budget":   config.Budget,
				"level":    config.Level,
			}).Debug("thinking: original config from request |")
		}
	}

	if !hasThinkingConfig(config) {
		thinkingLogWithFields(ctx, log.Fields{
			"provider": providerFormat,
			"model":    modelInfo.ID,
		}).Debug("thinking: no config found, passthrough |")
		if nativeResponses {
			return inputItems, modified, nil
		}
		if modelInfoResolved && providerFormat == "claude" && fromFormat != providerFormat && ExtractSummaryConfig(sourceBody, fromFormat).Mode == SummaryEnabled {
			if stripInferredClaudeSummaryActivationDoc(doc, docValid, modelInfo) {
				modified = true
			}
		}
		if applySummaryConfigForProviderDoc(doc, docValid, providerFormat, baseModel, providerKey, modelInfo, summaryConfig) {
			modified = true
		}
		return inputItems, modified, nil
	}
	if modelInfoResolved && config.Mode == ModeLevel && modelInfo != nil && modelInfo.Thinking != nil && shouldMapConfiguredHighIntent(fromFormat, providerFormat, modelInfo) {
		config.Level = mapConfiguredHighIntent(config.Level, modelInfo)
	}

	// 5. Validate and normalize configuration
	validated, err := validateConfig(ctx, config, modelInfo, fromFormat, providerFormat, suffixResult.HasSuffix)
	if err != nil {
		thinkingLogWithFields(ctx, log.Fields{
			"provider": providerFormat,
			"model":    modelInfo.ID,
			"error":    err.Error(),
		}).Warn("thinking: validation failed |")
		return inputItems, modified, err
	}

	if validated == nil {
		thinkingLogWithFields(ctx, log.Fields{
			"provider": providerFormat,
			"model":    modelInfo.ID,
		}).Warn("thinking: ValidateConfig returned nil config without error, passthrough |")
		return inputItems, modified, nil
	}

	thinkingLogWithFields(ctx, log.Fields{
		"provider": providerKey,
		"model":    modelInfo.ID,
		"mode":     validated.Mode,
		"budget":   validated.Budget,
		"level":    validated.Level,
	}).Debug("thinking: processed config to apply |")

	// 6. Apply configuration using provider-specific applier, then restore the
	// target summary intent that was explicit before suffix processing.
	_, isDocApplier := applier.(ProviderDocApplier)
	appliedMod, errApply := invokeProviderApplierOnDoc(applier, doc, &docValid, *validated, modelInfo)
	if appliedMod {
		modified = true
		if !isDocApplier {
			inputItems = nil
		}
	}
	if errApply != nil {
		return inputItems, modified, errApply
	}
	if thinkingIsFullyDisabled(*validated) || nativeResponses || (!isPluginApplier && thinkingConfigRemovedByApplierDoc(providerFormat, doc, docValid)) {
		return inputItems, modified, nil
	}
	if providerFormat == "claude" && thinkingRequestedOff(config) {
		if doc.Get("thinking.block_binding").Exists() && util.DeleteJSONDocIfExists(doc, "thinking.block_binding") == nil {
			modified = true
		}
		summaryConfig = SummaryConfig{Mode: SummaryDisabled}
	}
	if applySummaryConfigForProviderDoc(doc, docValid, providerFormat, baseModel, providerKey, modelInfo, summaryConfig) {
		modified = true
	}
	return inputItems, modified, nil
}

func invokeProviderApplierOnDoc(applier ProviderApplier, doc *ojson.Doc, docValid *bool, config ThinkingConfig, modelInfo *registry.ModelInfo) (bool, error) {
	if docApplier, ok := applier.(ProviderDocApplier); ok {
		if !*docValid {
			*doc = *ojson.NewDoc([]byte("{}"))
			*docValid = true
		}
		if errApply := docApplier.ApplyDoc(doc, config, modelInfo); errApply != nil {
			return false, errApply
		}
		return true, nil
	}
	raw := doc.Bytes()
	applied, errApply := applier.Apply(raw, config, modelInfo)
	if errApply != nil {
		return false, errApply
	}
	*doc = *ojson.NewDoc(applied)
	*docValid = len(applied) > 0 && ojson.ValidBytes(applied)
	return true, nil
}

func thinkingIsFullyDisabled(config ThinkingConfig) bool {
	return config.Mode == ModeNone && config.Budget == 0 && config.Level == ""
}

func thinkingConfigRemovedByApplierDoc(providerFormat string, doc *ojson.Doc, docValid bool) bool {
	if doc == nil || !docValid {
		return false
	}
	if providerFormat == "antigravity" {
		return !doc.Get("request.generationConfig.thinkingConfig").Exists()
	}
	return false
}

func thinkingRequestedOff(config ThinkingConfig) bool {
	return config.Mode == ModeNone || (config.Mode == ModeBudget && config.Budget == 0)
}

func shouldMapConfiguredHighIntent(fromFormat, toFormat string, modelInfo *registry.ModelInfo) bool {
	fromFormat = strings.ToLower(strings.TrimSpace(fromFormat))
	toFormat = strings.ToLower(strings.TrimSpace(toFormat))
	if fromFormat != toFormat {
		return true
	}
	if modelInfo == nil {
		return false
	}
	modelType := strings.ToLower(strings.TrimSpace(modelInfo.Type))
	return modelType != "" && !isSameProviderFamily(toFormat, modelType)
}

func mapConfiguredHighIntent(level ThinkingLevel, modelInfo *registry.ModelInfo) ThinkingLevel {
	if modelInfo == nil || modelInfo.Thinking == nil || len(modelInfo.Thinking.Levels) == 0 {
		return level
	}
	level = ThinkingLevel(strings.ToLower(strings.TrimSpace(string(level))))
	var candidates []ThinkingLevel
	switch level {
	case LevelXHigh:
		candidates = []ThinkingLevel{LevelXHigh, LevelMax, LevelHigh}
	case LevelMax:
		candidates = []ThinkingLevel{LevelMax, LevelXHigh, LevelHigh}
	default:
		return level
	}
	for _, candidate := range candidates {
		if isLevelSupported(string(candidate), modelInfo.Thinking.Levels) {
			return candidate
		}
	}
	return level
}

func extractSourceThinkingConfig(body []byte, provider string) ThinkingConfig {
	provider = strings.ToLower(strings.TrimSpace(provider))
	if provider == "openai-response" {
		return extractCodexConfig(body)
	}
	return extractThinkingConfig(body, provider)
}

// parseSuffixToConfigSilent parses a raw model suffix without emitting debug logs.
// Use this for pure query helpers that run outside or before request thinking application.
func parseSuffixToConfigSilent(rawSuffix string) ThinkingConfig {
	// 1. Try special values first (none, auto, -1)
	if mode, ok := ParseSpecialSuffix(rawSuffix); ok {
		switch mode {
		case ModeNone:
			return ThinkingConfig{Mode: ModeNone, Budget: 0}
		case ModeAuto:
			return ThinkingConfig{Mode: ModeAuto, Budget: -1}
		}
	}

	// 2. Try level parsing (minimal, low, medium, high, xhigh, max)
	if level, ok := ParseLevelSuffix(rawSuffix); ok {
		return ThinkingConfig{Mode: ModeLevel, Level: level}
	}

	// 3. Try numeric parsing
	if budget, ok := ParseNumericSuffix(rawSuffix); ok {
		if budget == 0 {
			return ThinkingConfig{Mode: ModeNone, Budget: 0}
		}
		return ThinkingConfig{Mode: ModeBudget, Budget: budget}
	}

	return ThinkingConfig{}
}

func parseSuffixToConfigContext(ctx context.Context, rawSuffix, provider, model string) ThinkingConfig {
	if config := parseSuffixToConfigSilent(rawSuffix); hasThinkingConfig(config) {
		return config
	}

	thinkingLogWithFields(ctx, log.Fields{
		"provider":   provider,
		"model":      model,
		"raw_suffix": rawSuffix,
	}).Debug("thinking: unknown suffix format, treating as no config |")
	return ThinkingConfig{}
}

func applyUserDefinedModelDocWithItems(ctx context.Context, doc *ojson.Doc, docValid bool, inputItems []ojson.Result, modelInfo *registry.ModelInfo, fromFormat, toFormat, providerKey string, suffixResult SuffixResult, sourceConfig ThinkingConfig, nativeResponses bool, summaryConfig SummaryConfig) ([]ojson.Result, bool, error) {
	modelID := ""
	if modelInfo != nil {
		modelID = modelInfo.ID
	} else {
		modelID = suffixResult.ModelName
	}

	var config ThinkingConfig
	if suffixResult.HasSuffix {
		config = parseSuffixToConfigContext(ctx, suffixResult.RawSuffix, toFormat, modelID)
		thinkingLogWithFields(ctx, log.Fields{
			"provider": providerKey,
			"model":    modelID,
			"mode":     config.Mode,
			"budget":   config.Budget,
			"level":    config.Level,
		}).Debug("thinking: config from model suffix |")
	} else {
		config = sourceConfig
		if !hasThinkingConfig(config) {
			config = extractThinkingConfigDoc(doc, docValid, fromFormat)
		}
		if !hasThinkingConfig(config) && fromFormat != toFormat {
			config = extractThinkingConfigDoc(doc, docValid, toFormat)
		}
		if hasThinkingConfig(config) {
			thinkingLogWithFields(ctx, log.Fields{
				"provider": providerKey,
				"model":    modelID,
				"mode":     config.Mode,
				"budget":   config.Budget,
				"level":    config.Level,
			}).Debug("thinking: original config from request |")
		}
	}

	if !hasThinkingConfig(config) {
		thinkingLogWithFields(ctx, log.Fields{
			"model":    modelID,
			"provider": toFormat,
		}).Debug("thinking: user-defined model, passthrough (no config) |")
		return inputItems, applySummaryConfigForProviderDoc(doc, docValid, toFormat, modelID, providerKey, modelInfo, summaryConfig), nil
	}

	applier, isPluginApplier := resolveProviderApplier(toFormat, providerKey)
	if applier == nil {
		thinkingLogWithFields(ctx, log.Fields{
			"model":    modelID,
			"provider": toFormat,
		}).Debug("thinking: user-defined model, passthrough (unknown provider) |")
		return inputItems, false, nil
	}

	if !isPluginApplier {
		if modelInfo != nil && modelInfo.Thinking != nil {
			if normalized, errValidate := validateConfig(ctx, config, modelInfo, fromFormat, toFormat, suffixResult.HasSuffix); errValidate == nil {
				config = *normalized
			}
		}
		config = normalizeUserDefinedConfig(config, modelInfo, fromFormat, toFormat)
	}
	thinkingLogWithFields(ctx, log.Fields{
		"provider": providerKey,
		"model":    modelID,
		"mode":     config.Mode,
		"budget":   config.Budget,
		"level":    config.Level,
	}).Debug("thinking: processed config to apply |")
	_, isDocApplier := applier.(ProviderDocApplier)
	modified, err := invokeProviderApplierOnDoc(applier, doc, &docValid, config, modelInfo)
	if modified && !isDocApplier {
		inputItems = nil
	}
	if err != nil {
		return inputItems, modified, err
	}
	if thinkingIsFullyDisabled(config) || nativeResponses || (!isPluginApplier && thinkingConfigRemovedByApplierDoc(toFormat, doc, docValid)) {
		return inputItems, modified, nil
	}
	if applySummaryConfigForProviderDoc(doc, docValid, toFormat, modelID, providerKey, modelInfo, summaryConfig) {
		modified = true
	}
	return inputItems, modified, nil
}

func normalizeUserDefinedConfig(config ThinkingConfig, modelInfo *registry.ModelInfo, fromFormat, toFormat string) ThinkingConfig {
	if config.Mode != ModeLevel {
		return config
	}
	if toFormat == "claude" {
		return config
	}
	if !isBudgetCapableProvider(toFormat) {
		return config
	}
	if !strings.EqualFold(string(config.Level), string(LevelNone)) && !strings.EqualFold(string(config.Level), string(LevelAuto)) {
		if isGeminiFamily(fromFormat) || fromFormat == "interactions" || (modelInfo != nil && modelInfo.Thinking != nil && len(modelInfo.Thinking.Levels) > 0) {
			return config
		}
	}
	budget, ok := ConvertLevelToBudget(string(config.Level))
	if !ok {
		return config
	}
	config.Mode = ModeBudget
	config.Budget = budget
	config.Level = ""
	return config
}

// extractThinkingConfig extracts provider-specific thinking config from request body.
func extractThinkingConfig(body []byte, provider string) ThinkingConfig {
	if len(body) == 0 || !ojson.ValidBytes(body) {
		return ThinkingConfig{}
	}
	return extractThinkingConfigFromGetter(func(path string) ojson.Result {
		return ojson.GetBytesNoCopy(body, path)
	}, provider)
}

func extractThinkingConfigDoc(doc *ojson.Doc, docValid bool, provider string) ThinkingConfig {
	if doc == nil || !docValid {
		return ThinkingConfig{}
	}
	return extractThinkingConfigFromGetter(doc.Get, provider)
}

func extractThinkingConfigFromGetter(get func(string) ojson.Result, provider string) ThinkingConfig {
	switch provider {
	case "claude":
		return extractClaudeConfigFromGetter(get)
	case "gemini", "antigravity":
		return extractGeminiConfigFromGetter(get, provider)
	case "interactions":
		return extractInteractionsConfigFromGetter(get)
	case "openai":
		return extractOpenAIConfigFromGetter(get)
	case "codex", "xai":
		return extractCodexConfigFromGetter(get)
	case "kimi", "kimi-ai", "kimi.ai", "kimi.com":
		return extractKimiConfigFromGetter(get)
	default:
		return ThinkingConfig{}
	}
}

func hasThinkingConfig(config ThinkingConfig) bool {
	return config.Mode != ModeBudget || config.Budget != 0 || config.Level != ""
}

// RequestedAntigravityThinkingLevel returns the explicit discrete thinking intent before
// applying model defaults, validation, or clamping. Numeric budgets use the
// canonical budget conversion. An explicit suffix always takes precedence.
func RequestedAntigravityThinkingLevel(body []byte, provider, model string) ThinkingLevel {
	provider = strings.ToLower(strings.TrimSpace(provider))
	var config ThinkingConfig
	if suffix := ParseSuffix(model); suffix.HasSuffix {
		config = parseSuffixToConfigSilent(strings.TrimSpace(suffix.RawSuffix))
		if !hasThinkingConfig(config) {
			// A catalog may advertise a discrete level the static parser does not know yet.
			config = ThinkingConfig{Mode: ModeLevel, Level: ThinkingLevel(suffix.RawSuffix)}
		}
	} else {
		switch provider {
		case "openai":
			config = extractAntigravityOpenAIThinking(body)
		case "interactions":
			config = extractAntigravityInteractionsThinking(body)
		case "codex", "xai", "openai-response":
			config = extractCodexUsageConfig(body)
		default:
			config = extractThinkingConfigForUsage(body, provider)
		}
	}
	switch config.Mode {
	case ModeLevel:
		level := ThinkingLevel(strings.ToLower(strings.TrimSpace(string(config.Level))))
		if level != LevelAuto && level != LevelNone {
			return level
		}
	case ModeBudget:
		if config.Budget > 0 {
			level, _ := ConvertBudgetToLevel(config.Budget)
			return ThinkingLevel(level)
		}
	}
	return ""
}

// ExtractReasoningEffort returns the source request's thinking setting as a
// canonical reasoning_effort label for usage logging.
func ExtractReasoningEffort(body []byte, provider, model string) string {
	provider = strings.ToLower(strings.TrimSpace(provider))
	if isResponsesFormat(provider) {
		if effort := reasoningEffortFromConfig(extractResponsesUsageUpdateConfig(body)); effort != "" {
			return effort
		}
	}
	if effort := reasoningEffortFromSuffix(ParseSuffix(model)); effort != "" {
		return effort
	}

	config := extractThinkingConfigForUsage(body, provider)
	if !hasThinkingConfig(config) {
		switch provider {
		case "openai-response":
			config = extractResponsesUsageConfig(body)
		case "openai":
			config = extractResponsesUsageConfig(body)
		}
	}
	return reasoningEffortFromConfig(config)
}

// ExtractTranslatedReasoningEffort returns the final provider payload's thinking
// setting as a canonical reasoning_effort label for usage logging.
func ExtractTranslatedReasoningEffort(body []byte, provider string) string {
	provider = strings.ToLower(strings.TrimSpace(provider))
	config := extractThinkingConfigForUsage(body, provider)
	if !hasThinkingConfig(config) {
		switch provider {
		case "openai", "openai-response":
			config = extractResponsesUsageConfig(body)
			if !hasThinkingConfig(config) {
				config = extractOpenAIConfig(body)
			}
		}
	}
	return reasoningEffortFromConfig(config)
}

func extractThinkingConfigForUsage(body []byte, provider string) ThinkingConfig {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "codex", "xai", "openai-response":
		return extractResponsesUsageConfig(body)
	case "claude":
		if ojson.GetBytesNoCopy(body, "thinking.type").String() == "between_tools" {
			return ThinkingConfig{Mode: ModeNone, Budget: 0}
		}
		config := extractThinkingConfig(body, provider)
		if config.Mode == ModeNone && hasThinkingConfig(config) {
			return config
		}
		// The last effort directive, not the cached top-level placeholder, is the turn's effort.
		if directive := extractClaudeEffortDirectiveConfig(body); hasThinkingConfig(directive) {
			return directive
		}
		return config
	default:
		return extractThinkingConfig(body, provider)
	}
}

func reasoningEffortFromSuffix(suffix SuffixResult) string {
	if !suffix.HasSuffix {
		return ""
	}
	return reasoningEffortFromConfig(parseSuffixToConfigSilent(suffix.RawSuffix))
}

func reasoningEffortFromConfig(config ThinkingConfig) string {
	if !hasThinkingConfig(config) {
		return ""
	}
	switch config.Mode {
	case ModeNone:
		return string(LevelNone)
	case ModeAuto:
		return string(LevelAuto)
	case ModeLevel:
		return strings.Clone(strings.ToLower(strings.TrimSpace(string(config.Level))))
	case ModeBudget:
		level, ok := ConvertBudgetToLevel(config.Budget)
		if !ok {
			return ""
		}
		return level
	default:
		return ""
	}
}

func extractClaudeConfig(body []byte) ThinkingConfig {
	return extractClaudeConfigFromGetter(func(path string) ojson.Result {
		return ojson.GetBytesNoCopy(body, path)
	})
}

func extractClaudeConfigFromGetter(get func(string) ojson.Result) ThinkingConfig {
	thinkingNode := get("thinking")
	thinkingType := get("thinking.type").String()
	if thinkingType == "disabled" {
		return ThinkingConfig{Mode: ModeNone, Budget: 0}
	}
	if !thinkingNode.Exists() || thinkingNode.Type == ojson.Null || thinkingType == "adaptive" || thinkingType == "auto" {
		if effort := get("output_config.effort"); effort.Exists() && effort.Type == ojson.String {
			value := strings.ToLower(strings.TrimSpace(effort.String()))
			if value == "" {
				return ThinkingConfig{}
			}
			switch value {
			case "none":
				return ThinkingConfig{Mode: ModeNone, Budget: 0}
			case "auto":
				return ThinkingConfig{Mode: ModeAuto, Budget: -1}
			default:
				return ThinkingConfig{Mode: ModeLevel, Level: ThinkingLevel(value)}
			}
		}
		return ThinkingConfig{}
	}

	if budget := get("thinking.budget_tokens"); budget.Type == ojson.Number {
		value := int(budget.Int())
		switch value {
		case 0:
			return ThinkingConfig{Mode: ModeNone, Budget: 0}
		case -1:
			return ThinkingConfig{Mode: ModeAuto, Budget: -1}
		default:
			return ThinkingConfig{Mode: ModeBudget, Budget: value}
		}
	}

	if thinkingType == "enabled" {
		if effort := get("output_config.effort"); effort.Exists() && effort.Type == ojson.String {
			value := strings.ToLower(strings.TrimSpace(effort.String()))
			if value != "" {
				switch value {
				case "none":
					return ThinkingConfig{Mode: ModeNone, Budget: 0}
				case "auto":
					return ThinkingConfig{Mode: ModeAuto, Budget: -1}
				default:
					return ThinkingConfig{Mode: ModeLevel, Level: ThinkingLevel(value)}
				}
			}
		}
		return ThinkingConfig{Mode: ModeAuto, Budget: -1}
	}

	return ThinkingConfig{}
}

func extractGeminiConfig(body []byte, provider string) ThinkingConfig {
	return extractGeminiConfigFromGetter(func(path string) ojson.Result {
		return ojson.GetBytesNoCopy(body, path)
	}, provider)
}

func extractGeminiConfigFromGetter(get func(string) ojson.Result, provider string) ThinkingConfig {
	prefixes := []string{
		"generationConfig.thinkingConfig",
		"generationConfig.thinking_config",
		"generation_config.thinking_config",
		"generation_config.thinkingConfig",
	}
	if provider == "antigravity" {
		prefixes = []string{
			"request.generationConfig.thinkingConfig",
			"request.generationConfig.thinking_config",
			"request.generation_config.thinking_config",
			"request.generation_config.thinkingConfig",
		}
	}

	var budget ojson.Result
	for _, prefix := range prefixes {
		if cfg := geminiThinkingLevelConfig(get(prefix + ".thinkingLevel")); hasThinkingConfig(cfg) {
			return cfg
		}
		if cfg := geminiThinkingLevelConfig(get(prefix + ".thinking_level")); hasThinkingConfig(cfg) {
			return cfg
		}
		if budget.Type != ojson.Number {
			if v := get(prefix + ".thinkingBudget"); v.Type == ojson.Number {
				budget = v
			} else if v = get(prefix + ".thinking_budget"); v.Type == ojson.Number {
				budget = v
			}
		}
	}
	return geminiThinkingConfigFromValues(ojson.Result{}, budget)
}

func geminiThinkingLevelConfig(level ojson.Result) ThinkingConfig {
	switch level.Type {
	case ojson.String:
		return thinkingConfigFromLevelString(level.String())
	case ojson.Number:
		code, ok := util.ParseExactJSONInt64(level)
		if !ok {
			return ThinkingConfig{}
		}
		mapped := antigravitycatalog.NormalizeThinkingLevelInt(code)
		if mapped == "" {
			return ThinkingConfig{}
		}
		return ThinkingConfig{Mode: ModeLevel, Level: ThinkingLevel(mapped)}
	default:
		return ThinkingConfig{}
	}
}

func thinkingConfigFromLevelString(raw string) ThinkingConfig {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ThinkingConfig{}
	}
	lower := strings.ToLower(trimmed)
	switch lower {
	case "none":
		return ThinkingConfig{Mode: ModeNone, Budget: 0}
	case "auto":
		return ThinkingConfig{Mode: ModeAuto, Budget: -1}
	}
	if _, ok := ConvertLevelToBudget(lower); ok {
		return ThinkingConfig{Mode: ModeLevel, Level: ThinkingLevel(lower)}
	}
	return ThinkingConfig{Mode: ModeLevel, Level: ThinkingLevel(trimmed)}
}

func geminiThinkingConfigFromValues(level, budget ojson.Result) ThinkingConfig {
	if cfg := geminiThinkingLevelConfig(level); hasThinkingConfig(cfg) {
		return cfg
	}
	if budget.Type == ojson.Number {
		value := int(budget.Int())
		switch value {
		case 0:
			return ThinkingConfig{Mode: ModeNone, Budget: 0}
		case -1:
			return ThinkingConfig{Mode: ModeAuto, Budget: -1}
		default:
			return ThinkingConfig{Mode: ModeBudget, Budget: value}
		}
	}

	return ThinkingConfig{}
}

func extractInteractionsConfig(body []byte) ThinkingConfig {
	return extractInteractionsConfigFromGetter(func(path string) ojson.Result {
		return ojson.GetBytesNoCopy(body, path)
	})
}

func extractInteractionsConfigFromGetter(get func(string) ojson.Result) ThinkingConfig {
	for _, path := range []string{
		"generation_config.thinking_level",
		"generation_config.thinkingLevel",
		"generation_config.thinking_config.thinking_level",
		"generation_config.thinking_config.thinkingLevel",
		"generation_config.thinkingConfig.thinking_level",
		"generation_config.thinkingConfig.thinkingLevel",
		"generationConfig.thinking_level",
		"generationConfig.thinkingLevel",
		"generationConfig.thinking_config.thinking_level",
		"generationConfig.thinking_config.thinkingLevel",
		"generationConfig.thinkingConfig.thinking_level",
		"generationConfig.thinkingConfig.thinkingLevel",
	} {
		level := get(path)
		if level.Type != ojson.String {
			continue
		}
		value := strings.ToLower(strings.TrimSpace(level.String()))
		if value == "" {
			continue
		}
		switch value {
		case "none":
			return ThinkingConfig{Mode: ModeNone, Budget: 0}
		case "auto":
			return ThinkingConfig{Mode: ModeAuto, Budget: -1}
		default:
			return ThinkingConfig{Mode: ModeLevel, Level: ThinkingLevel(value)}
		}
	}

	for _, path := range []string{
		"generation_config.thinking_budget",
		"generation_config.thinkingBudget",
		"generation_config.thinking_config.thinking_budget",
		"generation_config.thinking_config.thinkingBudget",
		"generation_config.thinkingConfig.thinking_budget",
		"generation_config.thinkingConfig.thinkingBudget",
		"generationConfig.thinking_budget",
		"generationConfig.thinkingBudget",
		"generationConfig.thinking_config.thinking_budget",
		"generationConfig.thinking_config.thinkingBudget",
		"generationConfig.thinkingConfig.thinking_budget",
		"generationConfig.thinkingConfig.thinkingBudget",
	} {
		value, ok := parseInteractionsBudgetValue(get(path))
		if !ok {
			continue
		}
		switch value {
		case 0:
			return ThinkingConfig{Mode: ModeNone, Budget: 0}
		case -1:
			return ThinkingConfig{Mode: ModeAuto, Budget: -1}
		default:
			return ThinkingConfig{Mode: ModeBudget, Budget: value}
		}
	}

	return ThinkingConfig{}
}

func parseInteractionsBudgetValue(budget ojson.Result) (int, bool) {
	switch budget.Type {
	case ojson.Number:
		return int(budget.Int()), true
	case ojson.String:
		raw := strings.TrimSpace(budget.String())
		if raw == "" {
			return 0, false
		}
		value, errParse := strconv.Atoi(raw)
		if errParse != nil {
			return 0, false
		}
		return value, true
	default:
		return 0, false
	}
}

func extractOpenAIConfig(body []byte) ThinkingConfig {
	return extractOpenAIConfigFromGetter(func(path string) ojson.Result {
		return ojson.GetBytesNoCopy(body, path)
	})
}

func extractOpenAIConfigFromGetter(get func(string) ojson.Result) ThinkingConfig {
	if effort := get("reasoning_effort"); effort.Type == ojson.String {
		if cfg := thinkingConfigFromLevelString(effort.String()); hasThinkingConfig(cfg) {
			return cfg
		}
	}
	return extractOpenAIGoogleThinkingFallbackConfigFromGetter(get)
}

func extractKimiConfig(body []byte) ThinkingConfig {
	return extractKimiConfigFromGetter(func(path string) ojson.Result {
		return ojson.GetBytesNoCopy(body, path)
	})
}

func extractKimiConfigFromGetter(get func(string) ojson.Result) ThinkingConfig {
	thinkingType := get("thinking.type")
	if thinkingType.Exists() {
		switch strings.ToLower(strings.TrimSpace(thinkingType.String())) {
		case "disabled":
			return ThinkingConfig{Mode: ModeNone, Budget: 0}
		case "enabled":
			if !get("thinking.effort").Exists() {
				return ThinkingConfig{}
			}
		}
	}

	if effort := get("thinking.effort"); effort.Exists() {
		value := strings.ToLower(strings.TrimSpace(effort.String()))
		switch value {
		case "":
			return ThinkingConfig{}
		case "none":
			return ThinkingConfig{Mode: ModeNone, Budget: 0}
		case "auto":
			return ThinkingConfig{Mode: ModeAuto, Budget: -1}
		default:
			return ThinkingConfig{Mode: ModeLevel, Level: ThinkingLevel(value)}
		}
	}

	if thinkingType.Exists() {
		return ThinkingConfig{}
	}

	return extractOpenAIConfigFromGetter(get)
}

func extractCodexConfig(body []byte) ThinkingConfig {
	return extractCodexConfigFromGetter(func(path string) ojson.Result {
		return ojson.GetBytesNoCopy(body, path)
	})
}

func extractCodexConfigFromGetter(get func(string) ojson.Result) ThinkingConfig {
	if effort := get("reasoning.effort"); effort.Type == ojson.String {
		return thinkingConfigFromLevelString(effort.String())
	}
	return ThinkingConfig{}
}

func extractCodexUsageConfig(body []byte) ThinkingConfig {
	config, _ := codexUsageConfigWithSource(body)
	return config
}

func extractResponsesUsageTopLevelConfigFromGetter(get func(string) ojson.Result) ThinkingConfig {
	if cfg := extractCodexConfigFromGetter(get); hasThinkingConfig(cfg) {
		return cfg
	}
	if dl := get("reasoning.experimental.persistent.deadline"); dl.Type == ojson.String && strings.TrimSpace(dl.String()) != "" {
		return ThinkingConfig{Mode: ModeLevel, Level: ThinkingLevel("persistent")}
	}
	return ThinkingConfig{}
}

func responsesUsageConfigWithSource(body []byte) (ThinkingConfig, bool) {
	if len(body) == 0 || !ojson.ValidBytes(body) {
		return ThinkingConfig{}, false
	}
	if config := extractResponsesUsageUpdateConfigFromInput(ojson.GetBytesNoCopy(body, "input")); hasThinkingConfig(config) {
		return config, true
	}
	return extractResponsesUsageTopLevelConfigFromGetter(func(path string) ojson.Result {
		return ojson.GetBytesNoCopy(body, path)
	}), false
}

func extractResponsesUsageConfig(body []byte) ThinkingConfig {
	config, _ := responsesUsageConfigWithSource(body)
	return config
}

// ExtractCodexUsageEffort distinguishes a persistent update from the request baseline.
func ExtractCodexUsageEffort(body []byte) (effort string, updated bool) {
	config, updated := responsesUsageConfigWithSource(body)
	return reasoningEffortFromConfig(config), updated
}

// ExtractCodexTranslatedReasoningEffortDoc extracts the usage-reported reasoning effort
// from a finalized Codex/Responses doc without materializing a contiguous byte slice.
// When inputItems is nil and scanUpdateEffort is non-nil, scanUpdateEffort supplies
// the last non-empty configuration_update effort found in doc's input array.
func ExtractCodexTranslatedReasoningEffortDoc(doc *ojson.Doc, inputItems []ojson.Result, provider string, scanUpdateEffort func(*ojson.Doc) string) string {
	if doc == nil || doc.Len() == 0 {
		return ""
	}
	var cfg ThinkingConfig
	if inputItems != nil {
		cfg = extractResponsesUsageUpdateConfigFromItems(inputItems)
	} else if scanUpdateEffort != nil {
		cfg = thinkingConfigFromUpdateEffort(scanUpdateEffort(doc))
	}
	if !hasThinkingConfig(cfg) {
		cfg = extractResponsesUsageTopLevelConfigFromGetter(doc.Get)
	}
	if !hasThinkingConfig(cfg) {
		switch strings.ToLower(strings.TrimSpace(provider)) {
		case "openai", "openai-response":
			cfg = extractOpenAIConfigFromGetter(doc.Get)
		}
	}
	return strings.Clone(reasoningEffortFromConfig(cfg))
}

func codexUsageConfigWithSource(body []byte) (ThinkingConfig, bool) {
	if len(body) == 0 || !ojson.ValidBytes(body) {
		return ThinkingConfig{}, false
	}
	if config := extractConfigurationUpdateConfig(body); hasThinkingConfig(config) {
		return config, true
	}
	return extractCodexConfig(body), false
}

func extractCodexUsageConfigDoc(doc *ojson.Doc, docValid bool) ThinkingConfig {
	return extractCodexUsageConfigDocWithItems(doc, docValid, nil)
}

func extractCodexUsageConfigDocWithItems(doc *ojson.Doc, docValid bool, inputItems []ojson.Result) ThinkingConfig {
	if doc == nil || !docValid {
		return ThinkingConfig{}
	}
	if config := extractConfigurationUpdateConfigDocWithItems(doc, docValid, inputItems); hasThinkingConfig(config) {
		return config
	}
	return extractCodexConfigFromGetter(doc.Get)
}
