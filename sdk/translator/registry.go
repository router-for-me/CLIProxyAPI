package translator

import (
	"context"
	"strings"
	"sync"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	log "github.com/sirupsen/logrus"
)

type registeredResponse struct {
	ResponseTransform
	modelOnly          bool
	modelOnlyNonStream bool
}

// Registry manages translation functions across schemas.
type Registry struct {
	mu              sync.RWMutex
	requests        map[Format]map[Format]RequestEnvelopeTransform
	requestDocs     map[Format]map[Format]RequestDocTransform
	responses       map[Format]map[Format]registeredResponse
	hooks           PluginHooks
	useDefaultHooks bool
}

// NewRegistry constructs an empty translator registry.
func NewRegistry() *Registry {
	return &Registry{
		requests:    make(map[Format]map[Format]RequestEnvelopeTransform),
		requestDocs: make(map[Format]map[Format]RequestDocTransform),
		responses:   make(map[Format]map[Format]registeredResponse),
	}
}

// NewRegistryWithDefaultPluginHooks creates a private transform table that uses
// the live default plugin hooks without advertising its formats to other callers.
func NewRegistryWithDefaultPluginHooks() *Registry {
	r := NewRegistry()
	r.useDefaultHooks = true
	return r
}

// The caller holds r.mu. Only a private registry can delegate to the default
// one, so the locks are always acquired in that order.
func (r *Registry) pluginHooksLocked() PluginHooks {
	if r.useDefaultHooks {
		defaultRegistry.mu.RLock()
		defer defaultRegistry.mu.RUnlock()
		return defaultRegistry.hooks
	}
	return r.hooks
}

// Register stores request/response transforms between two formats.
func (r *Registry) Register(from, to Format, request RequestTransform, response ResponseTransform) {
	r.register(from, to, request, registeredResponse{ResponseTransform: response})
}

// RegisterModelOnlyStream is like Register, but permits the stream transform
// to receive nil request bodies when given the resolved request model.
func (r *Registry) RegisterModelOnlyStream(from, to Format, request RequestTransform, response ResponseTransform) {
	r.register(from, to, request, registeredResponse{ResponseTransform: response, modelOnly: true})
}

// RegisterModelOnlyResponse is like Register, but permits both stream and
// non-stream response transforms to receive nil request bodies when given the
// resolved request model.
func (r *Registry) RegisterModelOnlyResponse(from, to Format, request RequestTransform, response ResponseTransform) {
	r.register(from, to, request, registeredResponse{ResponseTransform: response, modelOnly: true, modelOnlyNonStream: true})
}

func (r *Registry) register(from, to Format, request RequestTransform, response registeredResponse) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if _, ok := r.requests[from]; !ok {
		r.requests[from] = make(map[Format]RequestEnvelopeTransform)
	}
	if request != nil {
		r.requests[from][to] = func(_ context.Context, req RequestEnvelope) RequestEnvelope {
			req.Body, req.Err = request(req.Model, req.Body, req.Stream)
			return req
		}
		if byTarget, ok := r.requestDocs[from]; ok {
			delete(byTarget, to)
			if len(byTarget) == 0 {
				delete(r.requestDocs, from)
			}
		}
	}

	if _, ok := r.responses[from]; !ok {
		r.responses[from] = make(map[Format]registeredResponse)
	}
	r.responses[from][to] = response
}

// RegisterRequestEnvelope stores a request transform that consumes the complete
// request envelope, including request-scoped model metadata.
func (r *Registry) RegisterRequestEnvelope(from, to Format, request RequestEnvelopeTransform) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.requests[from]; !ok {
		r.requests[from] = make(map[Format]RequestEnvelopeTransform)
	}
	if request != nil {
		r.requests[from][to] = request
		if byTarget, ok := r.requestDocs[from]; ok {
			delete(byTarget, to)
			if len(byTarget) == 0 {
				delete(r.requestDocs, from)
			}
		}
	}
}

// RegisterRequestDoc stores a doc-native request transform and updates the
// byte-returning request table so both TranslateRequestEnvelope and
// TranslateRequestEnvelopeDoc remain consistent.
func (r *Registry) RegisterRequestDoc(from, to Format, requestDoc RequestDocTransform) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if requestDoc == nil {
		return
	}
	if _, ok := r.requestDocs[from]; !ok {
		r.requestDocs[from] = make(map[Format]RequestDocTransform)
	}
	r.requestDocs[from][to] = requestDoc

	if _, ok := r.requests[from]; !ok {
		r.requests[from] = make(map[Format]RequestEnvelopeTransform)
	}
	r.requests[from][to] = func(ctx context.Context, req RequestEnvelope) RequestEnvelope {
		docEnv := requestDoc(ctx, req)
		if docEnv.Model != "" {
			req.Model = docEnv.Model
		}
		if docEnv.ModelInfo != nil {
			req.ModelInfo = docEnv.ModelInfo
		}
		if docEnv.Err != nil {
			req.Err = docEnv.Err
		}
		req.ConfigurationUpdatesChanged = req.ConfigurationUpdatesChanged || docEnv.ConfigurationUpdatesChanged
		if docEnv.Doc != nil {
			req.Body = docEnv.Doc.Bytes()
		}
		return req
	}
}

// Unregister removes the request and response transforms for one format pair.
// Empty parent maps are dropped so a temporary registration can be restored.
func (r *Registry) Unregister(from, to Format) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if byTarget, ok := r.requests[from]; ok {
		delete(byTarget, to)
		if len(byTarget) == 0 {
			delete(r.requests, from)
		}
	}
	if byTarget, ok := r.requestDocs[from]; ok {
		delete(byTarget, to)
		if len(byTarget) == 0 {
			delete(r.requestDocs, from)
		}
	}
	if byTarget, ok := r.responses[from]; ok {
		delete(byTarget, to)
		if len(byTarget) == 0 {
			delete(r.responses, from)
		}
	}
}

// SetPluginHooks stores translator plugin hooks for this registry.
func (r *Registry) SetPluginHooks(hooks PluginHooks) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.useDefaultHooks = false
	r.hooks = hooks
}

// HasPluginHooks reports whether request or response translation hooks are installed.
func (r *Registry) HasPluginHooks() bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.pluginHooksLocked() != nil
}

// TranslateRequest converts a payload between schemas, returning the original payload
// if no translator is registered. When falling back to the original payload, the
// "model" field is still updated to match the resolved model name so that
// client-side prefixes (e.g. "copilot/gpt-5-mini") are not leaked upstream.
func (r *Registry) TranslateRequest(from, to Format, model string, rawJSON []byte, stream bool) []byte {
	req := r.TranslateRequestEnvelope(context.Background(), from, to, RequestEnvelope{
		Format: from,
		Model:  model,
		Stream: stream,
		Body:   rawJSON,
	})
	return req.Body
}

// TranslateRequestEnvelope translates a complete request envelope while preserving
// request-scoped metadata for the selected transform.
func (r *Registry) TranslateRequestEnvelope(ctx context.Context, from, to Format, req RequestEnvelope) RequestEnvelope {
	if ctx == nil {
		ctx = context.Background()
	}
	r.mu.RLock()
	var fn RequestEnvelopeTransform
	if byTarget, ok := r.requests[from]; ok {
		fn = byTarget[to]
	}
	hooks := r.pluginHooksLocked()
	r.mu.RUnlock()

	if fn != nil {
		summaryConfig := thinking.ExtractTranslatedSummaryConfig(req.Body, from.String(), to.String())
		req = fn(ctx, req)
		req.Body = thinking.ApplySummaryConfigForModel(req.Body, to.String(), req.Model, summaryConfig)
		if hasActiveRequestNormalizer(hooks) {
			// Request normalizers run after native translation and own the final
			// provider payload, including any summary field they remove.
			before := configurationUpdates(req.Body)
			req.Body = hooks.NormalizeRequest(ctx, from, to, req.Model, req.Body, req.Stream)
			req.ConfigurationUpdatesChanged = req.ConfigurationUpdatesChanged || updatesChanged(before, configurationUpdates(req.Body))
		}
		req.Format = to
		return req
	}

	if req.Model != "" && ojson.GetBytesNoCopy(req.Body, "model").String() != req.Model {
		if updated, err := ojson.SetBytes(req.Body, "model", req.Model); err != nil {
			log.Warnf("translator: failed to normalize model in request fallback: %v", err)
		} else {
			req.Body = updated
		}
	}
	requestNormalizerActive := hasActiveRequestNormalizer(hooks)
	requestTranslatorActive := hasActiveRequestTranslator(hooks)
	if !requestNormalizerActive && !requestTranslatorActive {
		// No translation occurred. Preserve the documented fallback shape instead
		// of mixing target-protocol summary fields into the source payload.
		req.Format = to
		return req
	}

	if requestNormalizerActive {
		// Plugin request normalizers canonicalize the source before a plugin request
		// translator gets a chance to handle a missing native route. Extract summary
		// intent from that normalized source so a normalizer can remove or rewrite it.
		before := configurationUpdates(req.Body)
		req.Body = hooks.NormalizeRequest(ctx, from, to, req.Model, req.Body, req.Stream)
		req.ConfigurationUpdatesChanged = req.ConfigurationUpdatesChanged || updatesChanged(before, configurationUpdates(req.Body))
	}
	if requestTranslatorActive {
		summaryConfig := thinking.ExtractTranslatedSummaryConfig(req.Body, from.String(), to.String())
		if translated, ok := hooks.TranslateRequest(ctx, from, to, req.Model, req.Body, req.Stream); ok {
			req.Body = thinking.ApplySummaryConfigForModel(translated, to.String(), req.Model, summaryConfig)
		}
	}
	req.Format = to
	return req
}

// TranslateRequestEnvelopeDoc translates a complete request envelope into an
// in-place *ojson.Doc. When a doc-native transform is registered and no plugin
// hooks are installed, intermediate full-body serialization is avoided.
func (r *Registry) TranslateRequestEnvelopeDoc(ctx context.Context, from, to Format, req RequestEnvelope) RequestDocEnvelope {
	if ctx == nil {
		ctx = context.Background()
	}
	r.mu.RLock()
	var fn RequestEnvelopeTransform
	if byTarget, ok := r.requests[from]; ok {
		fn = byTarget[to]
	}
	var fnDoc RequestDocTransform
	if byTarget, ok := r.requestDocs[from]; ok {
		fnDoc = byTarget[to]
	}
	hooks := r.pluginHooksLocked()
	r.mu.RUnlock()

	requestNormalizerActive := hasActiveRequestNormalizer(hooks)
	if fnDoc != nil && !requestNormalizerActive {
		summaryConfig := thinking.ExtractTranslatedSummaryConfig(req.Body, from.String(), to.String())
		out := fnDoc(ctx, req)
		if out.Model == "" {
			out.Model = req.Model
		}
		if out.ModelInfo == nil {
			out.ModelInfo = req.ModelInfo
		}
		if out.Err == nil {
			out.Err = req.Err
		}
		out.Stream = req.Stream
		out.ConfigurationUpdatesChanged = req.ConfigurationUpdatesChanged || out.ConfigurationUpdatesChanged
		if summaryConfig.Mode != thinking.SummaryUnspecified {
			if out.Doc == nil {
				out.Doc = ojson.NewDoc(req.Body)
			}
			if out.Doc.Len() > 0 {
				thinking.ApplySummaryConfigForModelDoc(out.Doc, to.String(), out.Model, summaryConfig)
			}
		}
		if out.Doc == nil {
			out.Doc = ojson.NewDoc(req.Body)
		}
		out.Format = to
		return out
	}

	if fn == nil && fnDoc == nil && !requestNormalizerActive && !hasActiveRequestTranslator(hooks) {
		doc := ojson.NewDoc(req.Body)
		if req.Model != "" && ojson.GetBytesNoCopy(req.Body, "model").String() != req.Model {
			if errSet := doc.Set("model", req.Model); errSet != nil {
				log.Warnf("translator: failed to normalize model in request fallback: %v", errSet)
			}
		}
		return RequestDocEnvelope{
			Format:                      to,
			Model:                       req.Model,
			Stream:                      req.Stream,
			Doc:                         doc,
			ModelInfo:                   req.ModelInfo,
			ConfigurationUpdatesChanged: req.ConfigurationUpdatesChanged,
			Err:                         req.Err,
		}
	}

	translated := r.TranslateRequestEnvelope(ctx, from, to, req)
	return RequestDocEnvelope{
		Format:                      translated.Format,
		Model:                       translated.Model,
		Stream:                      translated.Stream,
		Doc:                         ojson.NewDoc(translated.Body),
		ModelInfo:                   translated.ModelInfo,
		ConfigurationUpdatesChanged: translated.ConfigurationUpdatesChanged,
		Err:                         translated.Err,
	}
}

func hasActiveRequestNormalizer(hooks PluginHooks) bool {
	if hooks == nil {
		return false
	}
	if opt, ok := hooks.(OptionalRequestPluginHooks); ok {
		return opt.HasActiveRequestNormalizer()
	}
	return true
}

func hasActiveRequestTranslator(hooks PluginHooks) bool {
	if hooks == nil {
		return false
	}
	if opt, ok := hooks.(OptionalRequestPluginHooks); ok {
		return opt.HasActiveRequestTranslator()
	}
	return true
}

func hasActiveResponseBeforeNormalizer(hooks PluginHooks) bool {
	if hooks == nil {
		return false
	}
	if opt, ok := hooks.(OptionalResponsePluginHooks); ok {
		return opt.HasActiveResponseBeforeNormalizer()
	}
	return true
}

func hasActiveResponseTranslator(hooks PluginHooks) bool {
	if hooks == nil {
		return false
	}
	if opt, ok := hooks.(OptionalResponsePluginHooks); ok {
		return opt.HasActiveResponseTranslator()
	}
	return true
}

func hasActiveResponseAfterNormalizer(hooks PluginHooks) bool {
	if hooks == nil {
		return false
	}
	if opt, ok := hooks.(OptionalResponsePluginHooks); ok {
		return opt.HasActiveResponseAfterNormalizer()
	}
	return true
}

// configurationUpdates captures only Responses update items before and after a plugin
// normalizer. A native cross-protocol translation removing updates is not a plugin edit.
func configurationUpdates(body []byte) []string {
	input := ojson.GetBytesNoCopy(body, "input")
	if !input.IsArray() {
		return nil
	}
	var updates []string
	input.ForEach(func(_, item ojson.Result) bool {
		if item.Get("type").String() == "configuration_update" {
			updates = append(updates, strings.Clone(item.Raw))
		}
		return true
	})
	return updates
}

func updatesChanged(before, after []string) bool {
	if len(before) != len(after) {
		return true
	}
	for i, item := range before {
		if item != after[i] {
			return true
		}
	}
	return false
}

// HasRequestTransformer indicates whether a request translator exists.
func (r *Registry) HasRequestTransformer(from, to Format) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()

	if byTarget, ok := r.requests[from]; ok {
		if fn, isOk := byTarget[to]; isOk && fn != nil {
			return true
		}
	}
	return false
}

// HasResponseTransformer indicates whether a response translator exists.
func (r *Registry) HasResponseTransformer(from, to Format) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()

	if byTarget, ok := r.responses[from]; ok {
		if fn, isOk := byTarget[to]; isOk && hasAnyResponseTransform(fn.ResponseTransform) {
			return true
		}
	}
	return false
}

// HasStreamResponseTransformer indicates whether a streaming response translator exists.
func (r *Registry) HasStreamResponseTransformer(from, to Format) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()

	if byTarget, ok := r.responses[from]; ok {
		if fn, isOk := byTarget[to]; isOk && fn.Stream != nil {
			return true
		}
	}
	return false
}

// HasNonStreamResponseTransformer indicates whether a non-streaming response translator exists.
func (r *Registry) HasNonStreamResponseTransformer(from, to Format) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()

	if byTarget, ok := r.responses[from]; ok {
		if fn, isOk := byTarget[to]; isOk && fn.NonStream != nil {
			return true
		}
	}
	return false
}

// HasTokenCountTransformer indicates whether a token count translator exists.
func (r *Registry) HasTokenCountTransformer(from, to Format) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()

	if byTarget, ok := r.responses[to]; ok {
		if fn, isOk := byTarget[from]; isOk && fn.TokenCount != nil {
			return true
		}
	}
	return false
}

// ModelOnlyStream snapshots a translator that needs no request buffers. Never
// pass reduced input to a custom transform or a hook registered mid-stream.
func (r *Registry) ModelOnlyStream(from, to Format) ResponseStreamTransform {
	r.mu.RLock()
	defer r.mu.RUnlock()
	transform := r.responses[to][from]
	if !transform.modelOnly || r.pluginHooksLocked() != nil {
		return nil
	}
	return transform.Stream
}

// ModelOnlyNonStream snapshots a non-stream response translator that needs no
// request buffers, or an identity passthrough when from == to with no custom
// transform or plugin hooks registered. Never pass reduced input to a custom
// transform or a hook registered mid-request.
func (r *Registry) ModelOnlyNonStream(from, to Format) ResponseNonStreamTransform {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.pluginHooksLocked() != nil {
		return nil
	}
	transform := r.responses[to][from]
	if transform.NonStream != nil {
		if !transform.modelOnlyNonStream {
			return nil
		}
		return transform.NonStream
	}
	if from == to {
		return passthroughNonStreamResponse
	}
	return nil
}

func passthroughNonStreamResponse(_ context.Context, _ string, _, _, rawJSON []byte, _ *any) []byte {
	return rawJSON
}

// TranslateStream applies the registered streaming response translator.
func (r *Registry) TranslateStream(ctx context.Context, from, to Format, model string, originalRequestRawJSON, requestRawJSON, rawJSON []byte, param *any) [][]byte {
	r.mu.RLock()
	var stream ResponseStreamTransform
	if byTarget, ok := r.responses[to]; ok {
		stream = byTarget[from].Stream
	}
	hooks := r.pluginHooksLocked()
	r.mu.RUnlock()

	body := rawJSON
	if hasActiveResponseBeforeNormalizer(hooks) {
		body = hooks.NormalizeResponseBefore(ctx, from, to, model, originalRequestRawJSON, requestRawJSON, body, true)
	}

	var outputs [][]byte
	usedNativeTransform := false
	if stream != nil {
		usedNativeTransform = true
		outputs = stream(ctx, model, originalRequestRawJSON, requestRawJSON, body, param)
	} else if hasActiveResponseTranslator(hooks) {
		if translated, ok := hooks.TranslateResponse(ctx, from, to, model, originalRequestRawJSON, requestRawJSON, body, true); ok {
			outputs = [][]byte{translated}
		}
	}
	// Retained tool failures are never recovered by raw fallback or plugin normalization.
	if translationToolInputFailed(param) {
		return outputs
	}
	if outputs == nil && !usedNativeTransform {
		outputs = [][]byte{body}
	}
	if hasActiveResponseAfterNormalizer(hooks) {
		for i, output := range outputs {
			outputs[i] = hooks.NormalizeResponseAfter(ctx, from, to, model, originalRequestRawJSON, requestRawJSON, output, true)
		}
	}
	return outputs
}

// TranslateNonStream applies the registered non-stream response translator.
func (r *Registry) TranslateNonStream(ctx context.Context, from, to Format, model string, originalRequestRawJSON, requestRawJSON, rawJSON []byte, param *any) []byte {
	r.mu.RLock()
	var fn registeredResponse
	if byTarget, ok := r.responses[to]; ok {
		fn = byTarget[from]
	}
	hooks := r.pluginHooksLocked()
	r.mu.RUnlock()

	body := rawJSON
	if hasActiveResponseBeforeNormalizer(hooks) {
		body = hooks.NormalizeResponseBefore(ctx, from, to, model, originalRequestRawJSON, requestRawJSON, body, false)
	}
	if fn.NonStream != nil {
		body = fn.NonStream(ctx, model, originalRequestRawJSON, requestRawJSON, body, param)
	} else if hasActiveResponseTranslator(hooks) {
		if translated, ok := hooks.TranslateResponse(ctx, from, to, model, originalRequestRawJSON, requestRawJSON, body, false); ok {
			body = translated
		}
	}
	if translationToolInputFailed(param) || (fn.NonStream != nil && body == nil) {
		return nil
	}
	if hasActiveResponseAfterNormalizer(hooks) {
		body = hooks.NormalizeResponseAfter(ctx, from, to, model, originalRequestRawJSON, requestRawJSON, body, false)
	}
	return body
}

// translationToolInputFailed consumes only the optional, request-local error contract.
func translationToolInputFailed(param *any) bool {
	if param == nil {
		return false
	}
	state, okState := (*param).(interface{ ToolInputError() error })
	return okState && state.ToolInputError() != nil
}

// TranslateTokenCount applies the registered token count response translator.
func (r *Registry) TranslateTokenCount(ctx context.Context, from, to Format, count int64, rawJSON []byte) []byte {
	r.mu.RLock()
	var tokenCount ResponseTokenCountTransform
	if byTarget, ok := r.responses[to]; ok {
		tokenCount = byTarget[from].TokenCount
	}
	r.mu.RUnlock()

	if tokenCount != nil {
		return tokenCount(ctx, count)
	}
	return rawJSON
}

// NormalizeRequest executes registered plugin request normalizer hooks, returning
// the payload unmodified if no hooks are registered.
func (r *Registry) NormalizeRequest(ctx context.Context, from, to Format, model string, body []byte, stream bool) []byte {
	if ctx == nil {
		ctx = context.Background()
	}
	r.mu.RLock()
	hooks := r.pluginHooksLocked()
	r.mu.RUnlock()

	if hasActiveRequestNormalizer(hooks) {
		return hooks.NormalizeRequest(ctx, from, to, model, body, stream)
	}
	return body
}

var defaultRegistry = NewRegistry()

// Default exposes the package-level registry for shared use.
func Default() *Registry {
	return defaultRegistry
}

// Register attaches transforms to the default registry.
func Register(from, to Format, request RequestTransform, response ResponseTransform) {
	defaultRegistry.Register(from, to, request, response)
}

// Unregister removes transforms for one format pair from the default registry.
func Unregister(from, to Format) {
	defaultRegistry.Unregister(from, to)
}

// RegisterRequestEnvelope stores an envelope-aware transform on the default registry.
func RegisterRequestEnvelope(from, to Format, request RequestEnvelopeTransform) {
	defaultRegistry.RegisterRequestEnvelope(from, to, request)
}

// RegisterRequestDoc stores a doc-native request transform on the default registry.
func RegisterRequestDoc(from, to Format, requestDoc RequestDocTransform) {
	defaultRegistry.RegisterRequestDoc(from, to, requestDoc)
}

// SetPluginHooks stores plugin hooks on the default registry.
func SetPluginHooks(hooks PluginHooks) {
	defaultRegistry.SetPluginHooks(hooks)
}

// HasPluginHooks reports whether hooks are installed on the default registry.
func HasPluginHooks() bool {
	return defaultRegistry.HasPluginHooks()
}

// TranslateRequest is a helper on the default registry.
func TranslateRequest(from, to Format, model string, rawJSON []byte, stream bool) []byte {
	return defaultRegistry.TranslateRequest(from, to, model, rawJSON, stream)
}

// TranslateRequestEnvelope translates a complete request envelope using the default registry.
func TranslateRequestEnvelope(ctx context.Context, from, to Format, req RequestEnvelope) RequestEnvelope {
	return defaultRegistry.TranslateRequestEnvelope(ctx, from, to, req)
}

// TranslateRequestEnvelopeDoc translates a complete request envelope into an
// in-place *ojson.Doc using the default registry.
func TranslateRequestEnvelopeDoc(ctx context.Context, from, to Format, req RequestEnvelope) RequestDocEnvelope {
	return defaultRegistry.TranslateRequestEnvelopeDoc(ctx, from, to, req)
}

// NormalizeRequest executes registered plugin request normalizer hooks on the default registry.
func NormalizeRequest(ctx context.Context, from, to Format, model string, body []byte, stream bool) []byte {
	return defaultRegistry.NormalizeRequest(ctx, from, to, model, body, stream)
}

// HasRequestTransformer inspects the default registry.
func HasRequestTransformer(from, to Format) bool {
	return defaultRegistry.HasRequestTransformer(from, to)
}

// HasResponseTransformer inspects the default registry.
func HasResponseTransformer(from, to Format) bool {
	return defaultRegistry.HasResponseTransformer(from, to)
}

// HasStreamResponseTransformer inspects the default registry for a streaming response translator.
func HasStreamResponseTransformer(from, to Format) bool {
	return defaultRegistry.HasStreamResponseTransformer(from, to)
}

// HasNonStreamResponseTransformer inspects the default registry for a non-streaming response translator.
func HasNonStreamResponseTransformer(from, to Format) bool {
	return defaultRegistry.HasNonStreamResponseTransformer(from, to)
}

// HasTokenCountTransformer inspects the default registry.
func HasTokenCountTransformer(from, to Format) bool {
	return defaultRegistry.HasTokenCountTransformer(from, to)
}

// TranslateStream is a helper on the default registry.
func TranslateStream(ctx context.Context, from, to Format, model string, originalRequestRawJSON, requestRawJSON, rawJSON []byte, param *any) [][]byte {
	return defaultRegistry.TranslateStream(ctx, from, to, model, originalRequestRawJSON, requestRawJSON, rawJSON, param)
}

// TranslateNonStream is a helper on the default registry.
func TranslateNonStream(ctx context.Context, from, to Format, model string, originalRequestRawJSON, requestRawJSON, rawJSON []byte, param *any) []byte {
	return defaultRegistry.TranslateNonStream(ctx, from, to, model, originalRequestRawJSON, requestRawJSON, rawJSON, param)
}

// TranslateTokenCount is a helper on the default registry.
func TranslateTokenCount(ctx context.Context, from, to Format, count int64, rawJSON []byte) []byte {
	return defaultRegistry.TranslateTokenCount(ctx, from, to, count, rawJSON)
}

func hasAnyResponseTransform(fn ResponseTransform) bool {
	return fn.Stream != nil || fn.NonStream != nil || fn.TokenCount != nil
}
