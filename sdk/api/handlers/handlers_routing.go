package handlers

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"

	. "github.com/router-for-me/CLIProxyAPI/v8/internal/constant"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/interfaces"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"golang.org/x/net/context"
)

// PluginModelRouterHost routes matching requests to a plugin executor, the router's own executor,
// or a built-in provider before model-to-provider resolution and auth selection.
type PluginModelRouterHost interface {
	RouteModel(context.Context, pluginapi.ModelRouteRequest) (pluginapi.ModelRouteResponse, bool)
}

type pluginModelRouterSkipHost interface {
	RouteModelExcept(context.Context, pluginapi.ModelRouteRequest, string) (pluginapi.ModelRouteResponse, bool)
}

type modelRouterDetector interface {
	HasModelRouters() bool
}

type modelRouterSkipDetector interface {
	HasModelRoutersExcept(string) bool
}

func preferExecutionProvider(providers []string, preferred string) []string {
	preferred = strings.ToLower(strings.TrimSpace(preferred))
	if preferred == "" || len(providers) < 2 {
		return providers
	}
	preferredIndex := -1
	for i := range providers {
		if strings.ToLower(strings.TrimSpace(providers[i])) == preferred {
			preferredIndex = i
			break
		}
	}
	if preferredIndex <= 0 {
		return providers
	}
	out := make([]string, 0, len(providers))
	out = append(out, providers[preferredIndex])
	out = append(out, providers[:preferredIndex]...)
	out = append(out, providers[preferredIndex+1:]...)
	return out
}

func adjustExecutionProvidersForEntryProtocol(entryProtocol string, providers []string) []string {
	if entryProtocol == Interactions {
		return preferExecutionProvider(providers, GeminiInteractions)
	}
	if supportsNativeInteractionsEntryProtocol(entryProtocol) {
		return providers
	}
	return excludeExecutionProvider(providers, GeminiInteractions)
}

func filterExecutionProvidersForOpenAIImage(entryProtocol, normalizedModel, originalRequestedModel string, providers []string, explicitProvider bool) ([]string, *interfaces.ErrorMessage) {
	if !strings.EqualFold(strings.TrimSpace(entryProtocol), registry.OpenAIImageModelType) || explicitProvider || len(providers) == 0 {
		return providers, nil
	}
	filtered := make([]string, 0, len(providers))
	for _, provider := range providers {
		if isProviderEligibleForOpenAIImage(provider, normalizedModel, originalRequestedModel) {
			filtered = append(filtered, provider)
		}
	}
	if len(filtered) == 0 {
		displayModel := strings.TrimSpace(originalRequestedModel)
		if displayModel == "" {
			displayModel = strings.TrimSpace(normalizedModel)
		}
		return nil, &interfaces.ErrorMessage{
			StatusCode: http.StatusBadRequest,
			Error:      fmt.Errorf("model %s does not have an image-capable provider", displayModel),
		}
	}
	return filtered, nil
}

func isProviderEligibleForOpenAIImage(provider, normalizedModel, originalRequestedModel string) bool {
	lowerProvider := strings.ToLower(strings.TrimSpace(provider))
	if lowerProvider == "" {
		return false
	}
	if lowerProvider == "home" {
		return true
	}
	if helps.IsGeminiImageProviderType(lowerProvider) {
		return helps.IsGeminiGenerateContentImageModelForProvider(lowerProvider, normalizedModel, originalRequestedModel)
	}
	if providerHasOpenAIImageModelInfo(lowerProvider, normalizedModel, originalRequestedModel) {
		return true
	}
	switch lowerProvider {
	case "codex":
		return isCodexNativeOpenAIImageModel(normalizedModel, originalRequestedModel)
	case "xai":
		return isXAINativeOpenAIImageModel(normalizedModel, originalRequestedModel)
	}
	if strings.HasPrefix(lowerProvider, "openai-compatible-") || lowerProvider == "openai-compatibility" {
		return false
	}
	switch lowerProvider {
	case "claude", "kimi", "devin", "meta", "copilot", "gemini-interactions", "google-ultra",
		"iflow", "qwen", "cline", "kiro", "github-copilot", "musecode":
		return false
	}
	// Custom/test providers that do not declare Type=openai-image remain eligible
	// only for native OpenAI/xAI image model IDs.
	return isCodexNativeOpenAIImageModel(normalizedModel, originalRequestedModel) ||
		isXAINativeOpenAIImageModel(normalizedModel, originalRequestedModel)
}

func openAIImageBaseModel(model string) string {
	trimmed := strings.TrimSpace(model)
	if trimmed == "" {
		return ""
	}
	if idx := strings.LastIndex(trimmed, "/"); idx >= 0 && idx < len(trimmed)-1 {
		trimmed = strings.TrimSpace(trimmed[idx+1:])
	}
	base := strings.TrimSpace(thinking.ParseSuffix(trimmed).ModelName)
	if base != "" {
		trimmed = base
	}
	return strings.ToLower(trimmed)
}

func isCodexNativeOpenAIImageModel(models ...string) bool {
	for _, m := range models {
		switch openAIImageBaseModel(m) {
		case "gpt-image-1.5", "gpt-image-2", "gpt-image-2.5-flare", "gpt-image-2.5-sunburst",
			"gpt-image-2.5", "gpt-image-2.6-flare", "gpt-image-2.6-sunburst", "gpt-image-2.6":
			return true
		}
	}
	return false
}

func isXAINativeOpenAIImageModel(models ...string) bool {
	for _, m := range models {
		switch openAIImageBaseModel(m) {
		case "grok-imagine-image", "grok-imagine-image-quality", "grok-imagine-image-2.0",
			"grok-imagine-image-pro", "grok-2-image", "grok-2-image-1212":
			return true
		}
	}
	return false
}

func providerHasOpenAIImageModelInfo(provider, normalizedModel, originalRequestedModel string) bool {
	modelRegistry := registry.GetGlobalRegistry()
	rawCandidates := []string{
		strings.TrimSpace(normalizedModel),
		strings.TrimSpace(thinking.ParseSuffix(normalizedModel).ModelName),
		strings.TrimSpace(originalRequestedModel),
		strings.TrimSpace(thinking.ParseSuffix(originalRequestedModel).ModelName),
	}
	for _, cand := range rawCandidates {
		if cand == "" {
			continue
		}
		if info := modelRegistry.GetModelInfo(cand, provider); info != nil && info.Type == registry.OpenAIImageModelType {
			return true
		}
	}
	return false
}

func supportsNativeInteractionsEntryProtocol(entryProtocol string) bool {
	switch entryProtocol {
	case Interactions, OpenAI, OpenaiResponse, Claude, Gemini:
		return true
	default:
		return false
	}
}

func excludeExecutionProvider(providers []string, excluded string) []string {
	excluded = strings.ToLower(strings.TrimSpace(excluded))
	if excluded == "" || len(providers) == 0 {
		return providers
	}
	excludedIndex := -1
	for i := range providers {
		if strings.ToLower(strings.TrimSpace(providers[i])) == excluded {
			excludedIndex = i
			break
		}
	}
	if excludedIndex == -1 {
		return providers
	}
	out := make([]string, 0, len(providers)-1)
	out = append(out, providers[:excludedIndex]...)
	out = append(out, providers[excludedIndex+1:]...)
	return out
}

func (h *BaseAPIHandler) getRequestDetails(modelName string) (providers []string, normalizedModel string, err *interfaces.ErrorMessage) {
	return h.getRequestDetailsWithOptions(modelName, false, false)
}

func (h *BaseAPIHandler) validateDecisionsModel(model string) *interfaces.ErrorMessage {
	if errMsg := h.validateImageOnlyModel(model, false); errMsg != nil {
		return errMsg
	}
	return h.validateSpeechOnlyModel(model, false)
}

func (h *BaseAPIHandler) decisionsModelProviders(model, forcedProvider string) ([]string, *interfaces.ErrorMessage) {
	if errMsg := h.validateDecisionsModel(model); errMsg != nil {
		return nil, errMsg
	}
	if h.AuthManager.HomeEnabled() {
		return []string{"home"}, nil
	}
	if provider := strings.ToLower(strings.TrimSpace(forcedProvider)); provider != "" {
		// Auth selection checks Decisions support within the forced provider.
		return []string{provider}, nil
	}
	if providers := h.AuthManager.DecisionsProvidersForModel(model); len(providers) != 0 {
		return providers, nil
	}
	return nil, &interfaces.ErrorMessage{StatusCode: http.StatusNotFound, Error: errors.New("no account supports /v1/decisions for the requested model")}
}

// ApplyDecisionsModelCapabilities marks eligible entries in the pi model list.
// A nil Home route map uses the local account manager.
func (h *BaseAPIHandler) ApplyDecisionsModelCapabilities(c *gin.Context, catalog map[string]any, homeRoutes map[string]bool) {
	if c.Request.Method != http.MethodGet || c.Request.URL.Path != "/v1/models" || c.Query("client_version") != "pi" {
		return
	}
	models, _ := catalog["models"].([]map[string]any)
	for _, model := range models {
		slug, _ := model["slug"].(string)
		if h.validateDecisionsModel(slug) != nil {
			continue
		}
		supported := homeRoutes[slug]
		if homeRoutes == nil && h != nil {
			supported = len(h.AuthManager.DecisionsProvidersForModel(slug)) != 0
		}
		if supported {
			model["supports_decisions"] = true
		}
	}
}

// Check explicit provider constraints before dispatching a routed plugin executor.
func validateForcedProviderRoute(entryProtocol string, execOptions modelExecutionOptions, routeDecision modelRouteDecision) *interfaces.ErrorMessage {
	forcedProvider := strings.ToLower(strings.TrimSpace(execOptions.ForcedProvider))
	routeProvider := strings.ToLower(strings.TrimSpace(routeDecision.Provider))
	if forcedProvider == "" || (routeDecision.ExecutorPluginID == "" && (routeProvider == "" || routeProvider == forcedProvider)) {
		return nil
	}
	if entryProtocol == Interactions {
		return nativeInteractionsExecutionError()
	}
	return &interfaces.ErrorMessage{StatusCode: http.StatusBadRequest, Error: fmt.Errorf("this request requires direct %s execution", forcedProvider)}
}

func nativeInteractionsExecutionError() *interfaces.ErrorMessage {
	return &interfaces.ErrorMessage{
		StatusCode: http.StatusBadRequest,
		Error:      fmt.Errorf("agent is only supported for native interactions execution"),
	}
}

// providersForExecution resolves the providers and normalized model for a request. When a model
// router selected a built-in provider, it skips model->provider resolution and uses the router's
// provider (with an optional target model); otherwise it falls back to the registry-based path.
func (h *BaseAPIHandler) providersForExecution(modelName, originalRequestedModel string, allowImageModel bool, routeDecision modelRouteDecision, execOptions modelExecutionOptions, requestContexts ...context.Context) ([]string, string, *interfaces.ErrorMessage) {
	providers, normalizedModel, errMsg := h.providersForExecutionUnfiltered(modelName, originalRequestedModel, allowImageModel, routeDecision, execOptions, requestContexts...)
	if errMsg != nil || strings.TrimSpace(execOptions.UpstreamPath) == "" {
		return providers, normalizedModel, errMsg
	}
	// Only the OpenAI-compatible executor understands a declared upstream path.
	// Another executor would silently translate the payload and post it to its
	// own endpoint, so refuse rather than route it somewhere else.
	if routeDecision.ExecutorPluginID != "" {
		return nil, "", pluginUpstreamPathUnsupportedError(originalRequestedModel)
	}
	filtered := make([]string, 0, len(providers))
	for _, provider := range providers {
		if isOpenAICompatibilityProvider(provider) {
			filtered = append(filtered, provider)
		}
	}
	if len(filtered) == 0 {
		return nil, "", pluginUpstreamPathUnsupportedError(originalRequestedModel)
	}
	return filtered, normalizedModel, nil
}

// isOpenAICompatibilityProvider reports whether the provider is served by the
// OpenAI-compatible executor. Configured compatibility providers are prefixed,
// and "openai-compatibility" is the executor identifier used when a caller
// forces the provider directly.
func isOpenAICompatibilityProvider(provider string) bool {
	name := strings.ToLower(strings.TrimSpace(provider))
	if name == "" {
		return false
	}
	if name == "openai-compatibility" {
		return true
	}
	return strings.HasPrefix(name, "openai-compatible-")
}

func pluginUpstreamPathUnsupportedError(modelName string) *interfaces.ErrorMessage {
	return &interfaces.ErrorMessage{
		StatusCode: http.StatusBadRequest,
		Error:      fmt.Errorf("a declared upstream path requires an openai-compatibility provider for model %q", strings.TrimSpace(modelName)),
	}
}

func (h *BaseAPIHandler) providersForExecutionUnfiltered(modelName, originalRequestedModel string, allowImageModel bool, routeDecision modelRouteDecision, execOptions modelExecutionOptions, requestContexts ...context.Context) ([]string, string, *interfaces.ErrorMessage) {
	forcedProvider := strings.ToLower(strings.TrimSpace(execOptions.ForcedProvider))
	if forcedProvider != "" {
		if routeDecision.ExecutorPluginID != "" {
			return nil, "", nativeInteractionsExecutionError()
		}
		if routeProvider := strings.ToLower(strings.TrimSpace(routeDecision.Provider)); routeProvider != "" && routeProvider != forcedProvider {
			return nil, "", nativeInteractionsExecutionError()
		}
		normalizedModel := strings.TrimSpace(modelName)
		if normalizedModel == "" {
			normalizedModel = strings.TrimSpace(originalRequestedModel)
		}
		if errMsg := h.validateImageOnlyModel(normalizedModel, allowImageModel); errMsg != nil {
			return nil, "", errMsg
		}
		if errMsg := h.validateSpeechOnlyModel(normalizedModel, execOptions.AllowSpeechModel); errMsg != nil {
			return nil, "", errMsg
		}
		return []string{forcedProvider}, normalizedModel, nil
	}
	if routeDecision.Provider != "" {
		normalizedModel := originalRequestedModel
		if routeDecision.Model != "" {
			normalizedModel = routeDecision.Model
		}
		if errMsg := h.validateImageOnlyModel(normalizedModel, allowImageModel); errMsg != nil {
			return nil, "", errMsg
		}
		if errMsg := h.validateSpeechOnlyModel(normalizedModel, execOptions.AllowSpeechModel); errMsg != nil {
			return nil, "", errMsg
		}
		return []string{routeDecision.Provider}, normalizedModel, nil
	}
	providers, model, errMsg := h.getRequestDetailsWithOptions(modelName, allowImageModel, execOptions.AllowSpeechModel)
	if len(requestContexts) > 0 && h != nil && h.AuthManager != nil && errMsg != nil && errMsg.StatusCode == http.StatusBadRequest && len(RegisteredModelProviders(modelName, thinking.ParseSuffix(modelName).ModelName)) == 0 {
		h.AuthManager.EnsureLazyAntigravityCatalog(requestContexts[0], modelName)
		return h.getRequestDetailsWithOptions(modelName, allowImageModel, execOptions.AllowSpeechModel)
	}
	return providers, model, errMsg
}

// ResolveRequestedModelName resolves the special "auto" model name while respecting
// Home-managed routing and any explicitly registered "auto" (or suffixed "auto(...)") route.
func (h *BaseAPIHandler) ResolveRequestedModelName(modelName string) string {
	if h != nil && h.AuthManager != nil && h.AuthManager.HomeEnabled() {
		return modelName
	}
	initialSuffix := thinking.ParseSuffix(modelName)
	if initialSuffix.ModelName != "auto" {
		return modelName
	}
	if len(RegisteredModelProviders(modelName, initialSuffix.ModelName)) > 0 {
		return modelName
	}
	resolvedBase := util.ResolveAutoModel(initialSuffix.ModelName)
	if initialSuffix.HasSuffix {
		return fmt.Sprintf("%s(%s)", resolvedBase, initialSuffix.RawSuffix)
	}
	return resolvedBase
}

func (h *BaseAPIHandler) getRequestDetailsWithOptions(modelName string, allowImageModel, allowSpeechModel bool) (providers []string, normalizedModel string, err *interfaces.ErrorMessage) {
	resolvedModelName := h.ResolveRequestedModelName(modelName)

	parsed := thinking.ParseSuffix(resolvedModelName)
	baseModel := strings.TrimSpace(parsed.ModelName)

	if errMsg := h.validateImageOnlyModel(baseModel, allowImageModel); errMsg != nil {
		return nil, "", errMsg
	}
	if errMsg := h.validateSpeechOnlyModel(baseModel, allowSpeechModel); errMsg != nil {
		return nil, "", errMsg
	}

	if h != nil && h.AuthManager != nil && h.AuthManager.HomeEnabled() {
		return []string{"home"}, resolvedModelName, nil
	}

	providers = RegisteredModelProviders(resolvedModelName, baseModel)

	if len(providers) == 0 {
		// The client asked for a model this proxy cannot route. Report it as a request
		// error so streaming clients receive an actionable message instead of a
		// gateway failure they would keep retrying. 400 is used rather than 404 to keep
		// it distinguishable from an unregistered HTTP route.
		// The model name is client supplied, so it is inserted through sjson rather
		// than formatted into the JSON literal: an unescaped quote would otherwise
		// corrupt the body or let the caller overwrite the error code.
		body := `{"error":{"message":"","type":"invalid_request_error","code":"model_not_found","param":"model"}}`
		body, errSet := ojson.Set(body, "error.message", "unknown provider for model "+modelName)
		if errSet != nil {
			body = `{"error":{"message":"unknown provider for model","type":"invalid_request_error","code":"model_not_found","param":"model"}}`
		}
		return nil, "", &interfaces.ErrorMessage{
			StatusCode: http.StatusBadRequest,
			Error:      errors.New(body),
		}
	}

	// The thinking suffix is preserved in the model name itself, so no
	// metadata-based configuration passing is needed.
	return providers, resolvedModelName, nil
}

// RegisteredModelProviders resolves a model and its suffix-free base against
// the registry. Exact Copilot routes take precedence over base-model inference.
func RegisteredModelProviders(modelName, baseModel string) []string {
	providers := util.GetProviderName(baseModel)
	if baseModel != modelName {
		exactProviders := util.GetProviderName(modelName)
		if len(providers) == 0 || slices.Contains(exactProviders, "copilot") {
			return exactProviders
		}
	}
	return providers
}

func (h *BaseAPIHandler) validateImageOnlyModel(modelName string, allowImageModel bool) *interfaces.ErrorMessage {
	baseModel := strings.TrimSpace(thinking.ParseSuffix(modelName).ModelName)
	if baseModel == "" {
		baseModel = strings.TrimSpace(modelName)
	}
	if isOpenAIImageOnlyModel(baseModel) && !allowImageModel {
		return &interfaces.ErrorMessage{
			StatusCode: http.StatusServiceUnavailable,
			Error:      fmt.Errorf("model %s is only supported on /v1/images/generations and /v1/images/edits", routeModelBaseName(baseModel)),
		}
	}
	return nil
}

func isOpenAIImageOnlyModel(model string) bool {
	switch strings.ToLower(strings.TrimSpace(routeModelBaseName(model))) {
	case "gpt-image-1.5", "gpt-image-2", "gpt-image-2.5-flare", "gpt-image-2.5-sunburst", "gpt-image-2.5", "gpt-image-2.6-flare", "gpt-image-2.6-sunburst", "gpt-image-2.6", "grok-imagine-image", "grok-imagine-image-quality", "grok-imagine-image-2.0":
		return true
	default:
		return false
	}
}

// validateSpeechOnlyModel rejects speech-only models outside the speech endpoints so they are
// never sent to a chat upstream.
func (h *BaseAPIHandler) validateSpeechOnlyModel(modelName string, allowSpeechModel bool) *interfaces.ErrorMessage {
	baseModel := strings.TrimSpace(thinking.ParseSuffix(modelName).ModelName)
	if baseModel == "" {
		baseModel = strings.TrimSpace(modelName)
	}
	if isXAISpeechOnlyModel(baseModel) && !allowSpeechModel {
		return &interfaces.ErrorMessage{
			StatusCode: http.StatusBadRequest,
			Error:      fmt.Errorf("model %s is only supported on /v1/audio/speech and /v1/tts", routeModelBaseName(baseModel)),
		}
	}
	return nil
}

func isXAISpeechOnlyModel(model string) bool {
	switch strings.ToLower(strings.TrimSpace(routeModelBaseName(model))) {
	case "grok-tts", "grok-voice-tts-1.0":
		return true
	default:
		return false
	}
}

func routeModelBaseName(model string) string {
	model = strings.TrimSpace(model)
	if idx := strings.LastIndex(model, "/"); idx >= 0 && idx < len(model)-1 {
		return strings.TrimSpace(model[idx+1:])
	}
	return model
}

func cloneBytes(src []byte) []byte {
	if len(src) == 0 {
		return nil
	}
	dst := make([]byte, len(src))
	copy(dst, src)
	return dst
}

func (h *BaseAPIHandler) modelRouterHost() PluginModelRouterHost {
	if h == nil {
		return nil
	}
	h.runtimeMu.RLock()
	routerHost := h.ModelRouterHost
	pluginHost := h.PluginHost
	h.runtimeMu.RUnlock()
	if !isNilPluginModelRouterHost(routerHost) {
		return routerHost
	}
	if isNilPluginInterceptorHost(pluginHost) {
		return nil
	}
	router, ok := pluginHost.(PluginModelRouterHost)
	if !ok {
		return nil
	}
	return router
}

type modelRouteDecision struct {
	ExecutorPluginID string
	Provider         string
	Model            string
}

func routeModel(ctx context.Context, host PluginModelRouterHost, req pluginapi.ModelRouteRequest, skipPluginID string) (pluginapi.ModelRouteResponse, bool) {
	if host == nil {
		return pluginapi.ModelRouteResponse{}, false
	}
	skipPluginID = strings.TrimSpace(skipPluginID)
	if skipPluginID != "" {
		if skipper, ok := host.(pluginModelRouterSkipHost); ok {
			return skipper.RouteModelExcept(ctx, req, skipPluginID)
		}
		return pluginapi.ModelRouteResponse{}, false
	}
	return host.RouteModel(ctx, req)
}

func modelRoutersEnabled(host PluginModelRouterHost, skipPluginID string) bool {
	if host == nil {
		return false
	}
	skipPluginID = strings.TrimSpace(skipPluginID)
	if skipPluginID != "" {
		if _, ok := host.(pluginModelRouterSkipHost); !ok {
			return false
		}
		if detector, ok := host.(modelRouterSkipDetector); ok {
			return detector.HasModelRoutersExcept(skipPluginID)
		}
	}
	if detector, ok := host.(modelRouterDetector); ok {
		return detector.HasModelRouters()
	}
	// No detector: treat routing as disabled (same conservative default as before any
	// ModelRouter existed). Hosts that route must implement HasModelRouters (pluginhost.Host does).
	return false
}

func (h *BaseAPIHandler) applyModelRouter(ctx context.Context, handlerType, modelName string, rawJSON []byte, stream bool, alt string, execOptions modelExecutionOptions) modelRouteDecision {
	var decision modelRouteDecision
	host := h.modelRouterHost()
	if host == nil || !modelRoutersEnabled(host, execOptions.SkipRouterPluginID) {
		return decision
	}
	meta := requestExecutionMetadata(ctx)
	addCallerScopeMetadata(meta, execOptions.CallerScope)
	meta[coreexecutor.RequestedModelMetadataKey] = modelName
	addModelExecutionSourceMetadata(meta, execOptions.InternalSource)
	resp, ok := routeModel(ctx, host, pluginapi.ModelRouteRequest{
		SourceFormat:   handlerType,
		RequestedModel: modelName,
		Stream:         stream,
		Alt:            alt,
		Headers:        modelExecutionHeaders(ctx, execOptions.Headers),
		Query:          modelExecutionQuery(ctx, execOptions.Query),
		Body:           cloneBytes(rawJSON),
		Metadata:       meta,
	}, execOptions.SkipRouterPluginID)
	if !ok || !resp.Handled {
		return decision
	}
	switch resp.TargetKind {
	case pluginapi.ModelRouteTargetSelf, pluginapi.ModelRouteTargetExecutor:
		decision.ExecutorPluginID = strings.TrimSpace(resp.Target)
		if h.AuthManager != nil && h.AuthManager.HomeEnabled() {
			return modelRouteDecision{}
		}
	case pluginapi.ModelRouteTargetProvider:
		decision.Provider = strings.ToLower(strings.TrimSpace(resp.Target))
		decision.Model = strings.TrimSpace(resp.TargetModel)
	}
	return decision
}
