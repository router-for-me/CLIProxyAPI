package helps

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"mime"
	"mime/multipart"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/antigravitycatalog"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	log "github.com/sirupsen/logrus"
)

const (
	openAIImageSourceFormat    = "openai-image"
	geminiImageMultipartMemory = int64(32 << 20)
)

var geminiImageProviderChannels = []string{
	"gemini",
	"vertex",
	"aistudio",
	"antigravity",
	"gemini-cli",
}

type geminiImageStatusErr struct {
	code            int
	msg             string
	requestScoped   bool
	streamTruncated bool
}

func (e geminiImageStatusErr) Error() string {
	return e.msg
}

func (e geminiImageStatusErr) StatusCode() int {
	return e.code
}

func (e geminiImageStatusErr) IsRequestScoped() bool {
	return e.requestScoped
}

func (e geminiImageStatusErr) IsStreamTruncated() bool {
	return e.streamTruncated
}

type geminiImageTruncatedWrapErr struct {
	cause error
}

func (e geminiImageTruncatedWrapErr) Error() string {
	if e.cause == nil {
		return "stream truncated"
	}
	return e.cause.Error()
}

func (e geminiImageTruncatedWrapErr) Unwrap() error {
	return e.cause
}

func (e geminiImageTruncatedWrapErr) StatusCode() int {
	var statusErr interface{ StatusCode() int }
	if errors.As(e.cause, &statusErr) && statusErr != nil && statusErr.StatusCode() > 0 {
		return statusErr.StatusCode()
	}
	return http.StatusBadGateway
}

func (e geminiImageTruncatedWrapErr) IsStreamTruncated() bool {
	return true
}

func wrapGeminiImageStreamChunkErr(err error, sawPayload bool) error {
	if err == nil {
		return nil
	}
	if sawPayload {
		return geminiImageTruncatedWrapErr{cause: err}
	}
	var statusErr interface{ StatusCode() int }
	if errors.As(err, &statusErr) && statusErr != nil && statusErr.StatusCode() > 0 {
		// Preserve pre-payload bootstrap HTTP status errors (e.g. async 429/503 before upstream acceptance).
		return err
	}
	return geminiImageTruncatedWrapErr{cause: err}
}

type geminiImageFormatHolder struct {
	mu    sync.RWMutex
	value string
}

func newGeminiImageFormatHolder(initial string) *geminiImageFormatHolder {
	return &geminiImageFormatHolder{value: initial}
}

func (h *geminiImageFormatHolder) Get() string {
	if h == nil {
		return "b64_json"
	}
	h.mu.RLock()
	v := h.value
	h.mu.RUnlock()
	return v
}

func (h *geminiImageFormatHolder) Set(v string) {
	if h == nil {
		return
	}
	h.mu.Lock()
	h.value = v
	h.mu.Unlock()
}

type geminiImageCallResult struct {
	Result        string
	RevisedPrompt string
	OutputFormat  string
	Size          string
	Background    string
	Quality       string
}

type geminiOpenAIImagePrepared struct {
	InnerReq        cliproxyexecutor.Request
	InnerOpts       cliproxyexecutor.Options
	ResponseFormat  *geminiImageFormatHolder
	NotifyFinalized func(string)
	StreamPrefix    string
}

// IsOpenAIImageRequest reports whether opts targets the OpenAI Images API entry protocol.
func IsOpenAIImageRequest(opts cliproxyexecutor.Options) bool {
	return strings.EqualFold(strings.TrimSpace(opts.SourceFormat.String()), openAIImageSourceFormat)
}

// IsGeminiImageProviderType reports whether modelType or provider belongs to the Gemini family.
func IsGeminiImageProviderType(modelType string) bool {
	switch strings.ToLower(strings.TrimSpace(modelType)) {
	case "gemini", "vertex", "aistudio", "antigravity", "gemini-cli":
		return true
	default:
		return false
	}
}

// IsGeminiGenerateContentImageModelInfo reports whether info describes a Gemini-family
// model that produces images via generateContent (excluding Imagen predict models).
func IsGeminiGenerateContentImageModelInfo(info *registry.ModelInfo) bool {
	if info == nil || !IsGeminiImageProviderType(info.Type) {
		return false
	}
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(info.ID)), "imagen-") {
		return false
	}
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(info.MetadataModelID)), "imagen-") {
		return false
	}
	hasImageOutput := false
	for _, mod := range info.SupportedOutputModalities {
		if strings.EqualFold(strings.TrimSpace(mod), "image") {
			hasImageOutput = true
			break
		}
	}
	if !hasImageOutput {
		return false
	}
	if len(info.SupportedGenerationMethods) > 0 {
		supportsGenerateContent := false
		for _, method := range info.SupportedGenerationMethods {
			if strings.EqualFold(strings.TrimSpace(method), "generateContent") {
				supportsGenerateContent = true
				break
			}
		}
		if !supportsGenerateContent {
			return false
		}
	}
	return true
}

type geminiImageModelMatch uint8

const (
	geminiImageMatchUnknown geminiImageModelMatch = iota
	geminiImageMatchYes
	geminiImageMatchExplicitNo
)

func stripGeminiModelsPrefixFold(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) >= len("models/") && strings.EqualFold(trimmed[:len("models/")], "models/") {
		return strings.TrimSpace(trimmed[len("models/"):])
	}
	return trimmed
}

func appendUniqueGeminiModelCandidate(dst []string, raw string) []string {
	cand := strings.TrimSpace(raw)
	if cand == "" {
		return dst
	}
	for _, existing := range dst {
		if existing == cand {
			return dst
		}
	}
	return append(dst, cand)
}

func appendUniqueGeminiModelCandidateWithLower(dst []string, raw string) []string {
	dst = appendUniqueGeminiModelCandidate(dst, raw)
	if lower := strings.ToLower(strings.TrimSpace(raw)); lower != "" {
		dst = appendUniqueGeminiModelCandidate(dst, lower)
	}
	return dst
}

func geminiImageModelLookupCandidates(models ...string) []string {
	candidates := make([]string, 0, len(models)*8)
	for _, raw := range models {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		parsedFull := strings.TrimSpace(thinking.ParseSuffix(trimmed).ModelName)
		plain := trimmed
		if idx := strings.LastIndex(plain, "/"); idx >= 0 && idx < len(plain)-1 {
			plain = strings.TrimSpace(plain[idx+1:])
		}
		plainNoPrefix := stripGeminiModelsPrefixFold(plain)
		parsedPlain := strings.TrimSpace(thinking.ParseSuffix(plainNoPrefix).ModelName)

		candidates = appendUniqueGeminiModelCandidateWithLower(candidates, trimmed)
		candidates = appendUniqueGeminiModelCandidateWithLower(candidates, parsedFull)
		candidates = appendUniqueGeminiModelCandidateWithLower(candidates, plain)
		candidates = appendUniqueGeminiModelCandidateWithLower(candidates, plainNoPrefix)
		candidates = appendUniqueGeminiModelCandidateWithLower(candidates, parsedPlain)
	}
	return candidates
}

func geminiImageModelLookupCandidatesForAuth(auth *cliproxyauth.Auth, models ...string) []string {
	if auth == nil || strings.TrimSpace(auth.Prefix) == "" {
		return geminiImageModelLookupCandidates(models...)
	}
	prefix := strings.TrimSpace(auth.Prefix)
	expanded := make([]string, 0, len(models)*2)
	for _, raw := range models {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		if !strings.Contains(trimmed, "/") {
			expanded = append(expanded, prefix+"/"+trimmed)
		}
		expanded = append(expanded, trimmed)
	}
	return geminiImageModelLookupCandidates(expanded...)
}

func lookupGeminiStaticImageInfoInChannel(parsed, channel string) *registry.ModelInfo {
	if info := registry.LookupStaticModelInfoByChannel(parsed, channel); IsGeminiGenerateContentImageModelInfo(info) {
		return info
	}
	if lower := strings.ToLower(parsed); lower != parsed {
		if info := registry.LookupStaticModelInfoByChannel(lower, channel); IsGeminiGenerateContentImageModelInfo(info) {
			return info
		}
	}
	if channel == "antigravity" {
		if family, _, ok := antigravitycatalog.BareGeminiFamilyID(parsed); ok && family != "" {
			if info := registry.LookupStaticModelInfoByChannel(family, channel); IsGeminiGenerateContentImageModelInfo(info) {
				return info
			}
		}
	}
	return nil
}

func lookupGeminiStaticImageInfo(modelID, provider string) *registry.ModelInfo {
	modelID = strings.TrimSpace(modelID)
	if modelID == "" {
		return nil
	}
	parsed := strings.TrimSpace(thinking.ParseSuffix(modelID).ModelName)
	if parsed == "" {
		parsed = modelID
	}
	if provider != "" && IsGeminiImageProviderType(provider) {
		return lookupGeminiStaticImageInfoInChannel(parsed, provider)
	}
	for _, channel := range geminiImageProviderChannels {
		if info := lookupGeminiStaticImageInfoInChannel(parsed, channel); info != nil {
			return info
		}
	}
	return nil
}

func classifyRegisteredGeminiImageModelInfo(info *registry.ModelInfo, provider string) geminiImageModelMatch {
	if info == nil {
		return geminiImageMatchUnknown
	}
	if IsGeminiGenerateContentImageModelInfo(info) {
		return geminiImageMatchYes
	}
	if len(info.SupportedOutputModalities) > 0 {
		return geminiImageMatchExplicitNo
	}
	if IsGeminiImageProviderType(info.Type) && strings.TrimSpace(info.MetadataModelID) != "" {
		lookupProvider := provider
		if lookupProvider == "" {
			lookupProvider = strings.ToLower(strings.TrimSpace(info.Type))
		}
		if lookupGeminiStaticImageInfo(info.MetadataModelID, lookupProvider) != nil {
			return geminiImageMatchYes
		}
	}
	return geminiImageMatchUnknown
}

func classifyGeminiImageModelForAuth(auth *cliproxyauth.Auth, provider string, modelCandidates ...string) geminiImageModelMatch {
	provider = strings.ToLower(strings.TrimSpace(provider))
	candidates := geminiImageModelLookupCandidatesForAuth(auth, modelCandidates...)
	if len(candidates) == 0 {
		return geminiImageMatchUnknown
	}

	modelRegistry := registry.GetGlobalRegistry()
	if auth != nil && strings.TrimSpace(auth.ID) != "" {
		clientModels := modelRegistry.GetModelsForClient(strings.TrimSpace(auth.ID))
		if len(clientModels) > 0 {
			explicitNonImage := false
			matchSlice := func(matchID bool) geminiImageModelMatch {
				for _, cand := range candidates {
					for _, info := range clientModels {
						if info == nil {
							continue
						}
						target := info.ID
						if !matchID {
							target = info.SourceModelID
						}
						if target == "" || !strings.EqualFold(strings.TrimSpace(target), cand) {
							continue
						}
						switch classifyRegisteredGeminiImageModelInfo(info, provider) {
						case geminiImageMatchYes:
							return geminiImageMatchYes
						case geminiImageMatchExplicitNo:
							explicitNonImage = true
						}
					}
				}
				return geminiImageMatchUnknown
			}
			if matchSlice(true) == geminiImageMatchYes {
				return geminiImageMatchYes
			}
			if explicitNonImage {
				return geminiImageMatchExplicitNo
			}
			if matchSlice(false) == geminiImageMatchYes {
				return geminiImageMatchYes
			}
			if explicitNonImage {
				return geminiImageMatchExplicitNo
			}
		}
		if provider != "" && !IsGeminiImageProviderType(provider) {
			return geminiImageMatchUnknown
		}
		for _, cand := range candidates {
			if lookupGeminiStaticImageInfo(cand, provider) != nil {
				return geminiImageMatchYes
			}
		}
		return geminiImageMatchUnknown
	}

	if provider != "" {
		explicitNonImage := false
		for _, cand := range candidates {
			if info := modelRegistry.GetModelInfo(cand, provider); info != nil {
				switch classifyRegisteredGeminiImageModelInfo(info, provider) {
				case geminiImageMatchYes:
					return geminiImageMatchYes
				case geminiImageMatchExplicitNo:
					explicitNonImage = true
				}
			}
		}
		if explicitNonImage {
			return geminiImageMatchExplicitNo
		}
		if !IsGeminiImageProviderType(provider) {
			return geminiImageMatchUnknown
		}
		for _, cand := range candidates {
			if lookupGeminiStaticImageInfo(cand, provider) != nil {
				return geminiImageMatchYes
			}
		}
		return geminiImageMatchUnknown
	}

	vetoedChannels := make(map[string]bool)
	explicitExactPrefixedVeto := false
	for _, cand := range candidates {
		providers := modelRegistry.GetModelProviders(cand)
		if len(providers) == 0 {
			continue
		}
		allExplicitNo := true
		for _, regProvider := range providers {
			info := modelRegistry.GetModelInfo(cand, regProvider)
			switch classifyRegisteredGeminiImageModelInfo(info, regProvider) {
			case geminiImageMatchYes:
				return geminiImageMatchYes
			case geminiImageMatchExplicitNo:
				vetoedChannels[strings.ToLower(strings.TrimSpace(regProvider))] = true
			default:
				allExplicitNo = false
			}
		}
		if allExplicitNo && strings.Contains(cand, "/") {
			explicitExactPrefixedVeto = true
		}
	}
	if explicitExactPrefixedVeto {
		return geminiImageMatchExplicitNo
	}
	for _, cand := range candidates {
		parsed := strings.TrimSpace(thinking.ParseSuffix(cand).ModelName)
		if parsed == "" {
			parsed = cand
		}
		for _, channel := range geminiImageProviderChannels {
			if vetoedChannels[channel] {
				continue
			}
			if lookupGeminiStaticImageInfoInChannel(parsed, channel) != nil {
				return geminiImageMatchYes
			}
		}
	}
	if len(vetoedChannels) > 0 {
		return geminiImageMatchExplicitNo
	}
	return geminiImageMatchUnknown
}

// IsGeminiGenerateContentImageModelForAuth checks whether any of modelCandidates
// supports Gemini generateContent image output for auth/provider, scoping registry
// lookups to auth.ID when present so credentials never cross-pollute each other.
func IsGeminiGenerateContentImageModelForAuth(auth *cliproxyauth.Auth, provider string, modelCandidates ...string) bool {
	return classifyGeminiImageModelForAuth(auth, provider, modelCandidates...) == geminiImageMatchYes
}

// IsGeminiGenerateContentImageModelForProvider checks whether any of modelCandidates
// supports Gemini generateContent image output for provider (or across Gemini-family
// providers/static channels when provider is empty), without using unscoped global lookups.
func IsGeminiGenerateContentImageModelForProvider(provider string, modelCandidates ...string) bool {
	return classifyGeminiImageModelForAuth(nil, provider, modelCandidates...) == geminiImageMatchYes
}

// ExecuteGeminiOpenAIImage bridges a non-streaming OpenAI Images API request through
// a Gemini-family executor using its OpenAI Responses translation pipeline.
func ExecuteGeminiOpenAIImage(
	ctx context.Context,
	provider string,
	auth *cliproxyauth.Auth,
	req cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
	execFn func(context.Context, *cliproxyauth.Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error),
) (cliproxyexecutor.Response, error) {
	if !IsGeminiGenerateContentImageModelForAuth(auth, provider, req.Model, PayloadRequestedModel(opts, req.Model)) {
		return cliproxyexecutor.Response{}, geminiImageStatusErr{
			code:          http.StatusBadRequest,
			msg:           fmt.Sprintf("model %s does not support Gemini image generation", strings.TrimSpace(req.Model)),
			requestScoped: true,
		}
	}
	prepared, errPrepare := prepareGeminiOpenAIImageRequest(req, opts, false)
	if errPrepare != nil {
		return cliproxyexecutor.Response{}, errPrepare
	}
	resp, errExec := execFn(ctx, auth, prepared.InnerReq, prepared.InnerOpts)
	if errExec != nil {
		return cliproxyexecutor.Response{}, errExec
	}
	finalFormat := prepared.ResponseFormat.Get()
	out, errBuild := convertGeminiResponsesToOpenAIImagesResponse(resp.Payload, finalFormat)
	if errBuild != nil {
		return cliproxyexecutor.Response{}, errBuild
	}
	if prepared.NotifyFinalized != nil {
		prepared.NotifyFinalized(finalFormat)
	}
	return cliproxyexecutor.Response{Payload: out, Headers: resp.Headers}, nil
}

// ExecuteGeminiOpenAIImageStream bridges a streaming OpenAI Images API request through
// a Gemini-family executor using its OpenAI Responses streaming translation pipeline.
func ExecuteGeminiOpenAIImageStream(
	ctx context.Context,
	provider string,
	auth *cliproxyauth.Auth,
	req cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
	execStreamFn func(context.Context, *cliproxyauth.Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error),
) (*cliproxyexecutor.StreamResult, error) {
	if !IsGeminiGenerateContentImageModelForAuth(auth, provider, req.Model, PayloadRequestedModel(opts, req.Model)) {
		return nil, geminiImageStatusErr{
			code:          http.StatusBadRequest,
			msg:           fmt.Sprintf("model %s does not support Gemini image generation", strings.TrimSpace(req.Model)),
			requestScoped: true,
		}
	}
	prepared, errPrepare := prepareGeminiOpenAIImageRequest(req, opts, true)
	if errPrepare != nil {
		return nil, errPrepare
	}
	streamRes, errExec := execStreamFn(ctx, auth, prepared.InnerReq, prepared.InnerOpts)
	if errExec != nil {
		return nil, errExec
	}
	if streamRes == nil || streamRes.Chunks == nil {
		return nil, geminiImageStatusErr{
			code:            http.StatusBadGateway,
			msg:             "upstream returned empty image stream",
			streamTruncated: true,
		}
	}
	return wrapGeminiResponsesStreamToOpenAIImages(ctx, streamRes, prepared.ResponseFormat, prepared.StreamPrefix), nil
}

func prepareGeminiOpenAIImageRequest(req cliproxyexecutor.Request, opts cliproxyexecutor.Options, stream bool) (geminiOpenAIImagePrepared, error) {
	path := strings.TrimSpace(PayloadRequestPath(opts))
	isEdit := strings.HasSuffix(path, "/images/edits")
	action := "generate"
	streamPrefix := "image_generation"
	if isEdit {
		action = "edit"
		streamPrefix = "image_edit"
	}

	imageModel := strings.TrimSpace(PayloadRequestedModel(opts, req.Model))
	if imageModel == "" {
		imageModel = strings.TrimSpace(req.Model)
	}
	var (
		prompt         string
		images         []string
		maskDataURL    *string
		responseFormat string
		toolJSON       []byte
		errTool        error
	)

	if json.Valid(req.Payload) {
		prompt = strings.TrimSpace(ojson.GetBytesNoCopy(req.Payload, "prompt").String())
		if prompt == "" {
			return geminiOpenAIImagePrepared{}, geminiImageStatusErr{
				code:          http.StatusBadRequest,
				msg:           "Invalid request: prompt is required",
				requestScoped: true,
			}
		}
		responseFormat = strings.Clone(strings.TrimSpace(ojson.GetBytesNoCopy(req.Payload, "response_format").String()))
		if isEdit {
			images = collectGeminiEditImagesFromJSON(req.Payload)
			if len(images) == 0 {
				return geminiOpenAIImagePrepared{}, geminiImageStatusErr{
					code:          http.StatusBadRequest,
					msg:           "Invalid request: images[].image_url is required (file_id is not supported)",
					requestScoped: true,
				}
			}
			var errMask error
			maskDataURL, errMask = extractGeminiEditMaskFromJSON(req.Payload)
			if errMask != nil {
				return geminiOpenAIImagePrepared{}, errMask
			}
		}
		toolJSON, errTool = buildGeminiImageToolJSONFromJSON(action, imageModel, req.Payload, maskDataURL)
		if errTool != nil {
			return geminiOpenAIImagePrepared{}, errTool
		}
	} else {
		var errParse error
		prompt, images, maskDataURL, responseFormat, toolJSON, errParse = parseGeminiMultipartImageEditRequest(req.Payload, opts.Headers.Get("Content-Type"), action, imageModel)
		if errParse != nil {
			return geminiOpenAIImagePrepared{}, errParse
		}
	}

	if responseFormat == "" {
		responseFormat = "b64_json"
	}
	responsesReq := buildGeminiImageResponsesRequest(imageModel, prompt, images, toolJSON, stream)

	innerReq := req
	innerReq.Payload = responsesReq

	innerOpts := opts
	innerOpts.SourceFormat = sdktranslator.FormatOpenAIResponse
	innerOpts.ResponseFormat = sdktranslator.FormatOpenAIResponse
	innerOpts.OriginalRequest = responsesReq
	innerOpts.Stream = stream

	headers := http.Header{}
	if opts.Headers != nil {
		headers = opts.Headers.Clone()
	}
	headers.Set("Content-Type", "application/json")
	innerOpts.Headers = headers

	formatHolder := newGeminiImageFormatHolder(responseFormat)
	var notifyFinalized func(string)
	if len(opts.Metadata) > 0 {
		metaCopy := maps.Clone(opts.Metadata)
		prevCallback, _ := metaCopy[cliproxyexecutor.FinalizedResponseFormatCallbackMetadataKey].(func(string))
		notifyFinalized = prevCallback
		metaCopy[cliproxyexecutor.FinalizedResponseFormatCallbackMetadataKey] = func(finalized string) {
			if trimmed := strings.TrimSpace(finalized); trimmed != "" {
				formatHolder.Set(trimmed)
			}
		}
		innerOpts.Metadata = metaCopy
	}

	return geminiOpenAIImagePrepared{
		InnerReq:        innerReq,
		InnerOpts:       innerOpts,
		ResponseFormat:  formatHolder,
		NotifyFinalized: notifyFinalized,
		StreamPrefix:    streamPrefix,
	}, nil
}

func collectGeminiEditImagesFromJSON(rawJSON []byte) []string {
	var images []string
	appendImage := func(url string) {
		url = strings.TrimSpace(url)
		if url != "" {
			images = append(images, url)
		}
	}

	if image := ojson.GetBytesNoCopy(rawJSON, "image"); image.Exists() {
		if image.Type == ojson.String {
			appendImage(image.String())
		} else if image.Type == ojson.JSON {
			appendImage(image.Get("image_url.url").String())
			if imageURL := image.Get("image_url"); imageURL.Type == ojson.String {
				appendImage(imageURL.String())
			}
			appendImage(image.Get("url").String())
		}
	}
	if imagesResult := ojson.GetBytesNoCopy(rawJSON, "images"); imagesResult.IsArray() {
		for _, img := range imagesResult.Array() {
			if img.Type == ojson.String {
				appendImage(img.String())
				continue
			}
			appendImage(img.Get("image_url.url").String())
			if imageURL := img.Get("image_url"); imageURL.Type == ojson.String {
				appendImage(imageURL.String())
			}
			appendImage(img.Get("url").String())
		}
	}
	return images
}

func extractGeminiEditMaskFromJSON(rawJSON []byte) (*string, error) {
	maskField := ojson.GetBytesNoCopy(rawJSON, "mask")
	if !maskField.Exists() || maskField.Type == ojson.Null {
		return nil, nil
	}
	if maskField.IsObject() && maskField.Get("file_id").Exists() {
		return nil, geminiImageStatusErr{
			code:          http.StatusBadRequest,
			msg:           "Invalid request: mask.file_id is not supported (use mask.image_url instead)",
			requestScoped: true,
		}
	}
	var url string
	if maskField.Type == ojson.String {
		url = strings.TrimSpace(maskField.String())
	} else if maskField.IsObject() {
		imgURL := maskField.Get("image_url")
		if imgURL.Type == ojson.String {
			url = strings.TrimSpace(imgURL.String())
		} else if imgURL.IsObject() {
			if nested := imgURL.Get("url"); nested.Exists() && nested.Type == ojson.String {
				url = strings.TrimSpace(nested.String())
			}
		}
	}
	if url == "" {
		return nil, geminiImageStatusErr{
			code:          http.StatusBadRequest,
			msg:           "Invalid request: mask.image_url must be a non-empty image URL or data URL",
			requestScoped: true,
		}
	}
	return &url, nil
}

func parseGeminiMultipartImageEditRequest(payload []byte, contentType, action, imageModel string) (prompt string, images []string, maskDataURL *string, responseFormat string, toolJSON []byte, err error) {
	mediaType, params, errParse := mime.ParseMediaType(strings.TrimSpace(contentType))
	if errParse != nil || !strings.HasPrefix(strings.ToLower(strings.TrimSpace(mediaType)), "multipart/") {
		return "", nil, nil, "", nil, geminiImageStatusErr{
			code:          http.StatusBadRequest,
			msg:           fmt.Sprintf("Invalid request: unsupported Content-Type %q", contentType),
			requestScoped: true,
		}
	}
	boundary := strings.TrimSpace(params["boundary"])
	if boundary == "" {
		return "", nil, nil, "", nil, geminiImageStatusErr{
			code:          http.StatusBadRequest,
			msg:           "Invalid request: multipart boundary is missing",
			requestScoped: true,
		}
	}
	reader := multipart.NewReader(bytes.NewReader(payload), boundary)
	form, errRead := reader.ReadForm(geminiImageMultipartMemory)
	if errRead != nil {
		return "", nil, nil, "", nil, geminiImageStatusErr{
			code:          http.StatusBadRequest,
			msg:           fmt.Sprintf("Invalid request: %v", errRead),
			requestScoped: true,
		}
	}
	defer func() {
		if errRemove := form.RemoveAll(); errRemove != nil {
			log.Errorf("gemini images: remove multipart form files error: %v", errRemove)
		}
	}()

	formValue := func(key string) (string, bool) {
		if vals, ok := form.Value[key]; ok && len(vals) > 0 {
			return vals[0], true
		}
		return "", false
	}

	rawPrompt, _ := formValue("prompt")
	prompt = strings.TrimSpace(rawPrompt)
	if prompt == "" {
		return "", nil, nil, "", nil, geminiImageStatusErr{
			code:          http.StatusBadRequest,
			msg:           "Invalid request: prompt is required",
			requestScoped: true,
		}
	}
	rawRF, _ := formValue("response_format")
	responseFormat = strings.TrimSpace(rawRF)

	var imageFiles []*multipart.FileHeader
	if files := form.File["image[]"]; len(files) > 0 {
		imageFiles = files
	} else if files := form.File["image"]; len(files) > 0 {
		imageFiles = files
	}
	if len(imageFiles) == 0 {
		return "", nil, nil, "", nil, geminiImageStatusErr{
			code:          http.StatusBadRequest,
			msg:           "Invalid request: image is required",
			requestScoped: true,
		}
	}
	images = make([]string, 0, len(imageFiles))
	for _, fh := range imageFiles {
		dataURL, errImg := geminiMultipartFileToDataURL(fh)
		if errImg != nil {
			return "", nil, nil, "", nil, geminiImageStatusErr{
				code:          http.StatusBadRequest,
				msg:           fmt.Sprintf("Invalid request: %v", errImg),
				requestScoped: true,
			}
		}
		images = append(images, dataURL)
	}
	if maskFiles := form.File["mask"]; len(maskFiles) > 0 && maskFiles[0] != nil {
		dataURL, errMask := geminiMultipartFileToDataURL(maskFiles[0])
		if errMask != nil {
			return "", nil, nil, "", nil, geminiImageStatusErr{
				code:          http.StatusBadRequest,
				msg:           fmt.Sprintf("Invalid request: %v", errMask),
				requestScoped: true,
			}
		}
		maskDataURL = &dataURL
	}

	toolJSON, err = buildGeminiImageToolJSONFromForm(action, imageModel, formValue, maskDataURL)
	if err != nil {
		return "", nil, nil, "", nil, err
	}
	return prompt, images, maskDataURL, responseFormat, toolJSON, nil
}

func geminiMultipartFileToDataURL(fileHeader *multipart.FileHeader) (string, error) {
	if fileHeader == nil {
		return "", fmt.Errorf("upload file is nil")
	}
	f, errOpen := fileHeader.Open()
	if errOpen != nil {
		return "", fmt.Errorf("open upload file failed: %w", errOpen)
	}
	defer func() {
		if errClose := f.Close(); errClose != nil {
			log.Errorf("gemini images: close upload file error: %v", errClose)
		}
	}()
	data, errRead := io.ReadAll(f)
	if errRead != nil {
		return "", fmt.Errorf("read upload file failed: %w", errRead)
	}
	mediaType := strings.TrimSpace(fileHeader.Header.Get("Content-Type"))
	if mediaType == "" || strings.EqualFold(mediaType, "application/octet-stream") {
		mediaType = http.DetectContentType(data)
	}
	return base64.EncodeDataURL(mediaType, data), nil
}

var (
	geminiImageToolStringFields = []string{
		"size", "quality", "background", "output_format", "input_fidelity", "moderation",
		"aspect_ratio", "image_size", "resolution", "task", "output_mime_type",
	}
	geminiImageToolIntFields = []string{
		"output_compression", "partial_images", "width", "height", "n",
	}
	geminiImageToolObjectFields = []string{
		"image_config", "imageConfig", "image_output_options", "imageOutputOptions",
	}
)

func buildGeminiImageToolJSONFromJSON(action, imageModel string, rawJSON []byte, maskDataURL *string) ([]byte, error) {
	toolDoc := ojson.NewDoc([]byte(`{"type":"image_generation","action":""}`))
	_ = toolDoc.Set("action", action)
	_ = toolDoc.Set("model", imageModel)

	for _, field := range geminiImageToolStringFields {
		if v := strings.TrimSpace(ojson.GetBytesNoCopy(rawJSON, field).String()); v != "" {
			_ = toolDoc.Set(field, v)
		}
	}
	for _, field := range geminiImageToolIntFields {
		if v := ojson.GetBytesNoCopy(rawJSON, field); v.Exists() && v.Type == ojson.Number {
			_ = toolDoc.Set(field, v.Int())
		}
	}
	for _, objField := range geminiImageToolObjectFields {
		if v := ojson.GetBytesNoCopy(rawJSON, objField); v.Exists() && v.IsObject() {
			_ = toolDoc.SetRaw(objField, v.Raw)
		}
	}
	if maskDataURL != nil && strings.TrimSpace(*maskDataURL) != "" {
		_ = toolDoc.Set("input_image_mask.image_url", strings.TrimSpace(*maskDataURL))
	}
	return toolDoc.Bytes(), nil
}

func buildGeminiImageToolJSONFromForm(action, imageModel string, formValue func(string) (string, bool), maskDataURL *string) ([]byte, error) {
	toolDoc := ojson.NewDoc([]byte(`{"type":"image_generation","action":""}`))
	_ = toolDoc.Set("action", action)
	_ = toolDoc.Set("model", imageModel)

	for _, field := range geminiImageToolStringFields {
		if rawVal, exists := formValue(field); exists {
			if v := strings.TrimSpace(rawVal); v != "" {
				_ = toolDoc.Set(field, v)
			}
		}
	}
	for _, field := range geminiImageToolIntFields {
		if rawVal, exists := formValue(field); exists {
			if v := strings.TrimSpace(rawVal); v != "" {
				if parsed, errParse := strconv.ParseInt(v, 10, 64); errParse == nil && parsed > 0 {
					_ = toolDoc.Set(field, parsed)
				}
			}
		}
	}
	for _, objField := range geminiImageToolObjectFields {
		if rawVal, exists := formValue(objField); exists {
			v := strings.TrimSpace(rawVal)
			if v == "" || !json.Valid([]byte(v)) || !ojson.Parse(v).IsObject() {
				return nil, geminiImageStatusErr{
					code:          http.StatusBadRequest,
					msg:           fmt.Sprintf("Invalid request: %s must be a valid JSON object", objField),
					requestScoped: true,
				}
			}
			_ = toolDoc.SetRaw(objField, v)
		}
	}
	if maskDataURL != nil && strings.TrimSpace(*maskDataURL) != "" {
		_ = toolDoc.Set("input_image_mask.image_url", strings.TrimSpace(*maskDataURL))
	}
	return toolDoc.Bytes(), nil
}

func buildGeminiImageResponsesRequest(imageModel, prompt string, images []string, toolJSON []byte, stream bool) []byte {
	reqDoc := ojson.NewDoc([]byte(`{"model":"","stream":false,"store":false,"tool_choice":{"type":"image_generation"}}`))
	_ = reqDoc.Set("model", strings.TrimSpace(imageModel))
	_ = reqDoc.Set("stream", stream)

	inputDoc := ojson.NewDoc([]byte(`[{"type":"message","role":"user","content":[{"type":"input_text","text":""}]}]`))
	_ = inputDoc.Set("0.content.0.text", prompt)
	contentIndex := 1
	for _, img := range images {
		if strings.TrimSpace(img) == "" {
			continue
		}
		_ = inputDoc.Set(fmt.Sprintf("0.content.%d.type", contentIndex), "input_image")
		_ = inputDoc.Set(fmt.Sprintf("0.content.%d.image_url", contentIndex), img)
		contentIndex++
	}
	_ = reqDoc.SetRawBytes("input", inputDoc.Bytes())

	_ = reqDoc.SetRawBytes("tools", []byte(`[]`))
	if len(toolJSON) > 0 && json.Valid(toolJSON) {
		_ = reqDoc.SetRawBytes("tools.-1", toolJSON)
	}
	return reqDoc.Bytes()
}

func geminiImageMimeTypeFromFormat(outputFormat string) string {
	if outputFormat == "" {
		return "image/png"
	}
	if strings.Contains(outputFormat, "/") {
		return outputFormat
	}
	switch strings.ToLower(strings.TrimSpace(outputFormat)) {
	case "png":
		return "image/png"
	case "jpg", "jpeg":
		return "image/jpeg"
	case "webp":
		return "image/webp"
	case "gif":
		return "image/gif"
	case "svg":
		return "image/svg+xml"
	default:
		return "image/png"
	}
}

func geminiNormalizedImageResultFormat(format string) string {
	trimmed := strings.ToLower(strings.TrimSpace(format))
	if trimmed == "" {
		return "png"
	}
	return trimmed
}

func geminiHasMixedImageOutputFormats(results []geminiImageCallResult) bool {
	if len(results) < 2 {
		return false
	}
	first := geminiNormalizedImageResultFormat(results[0].OutputFormat)
	for i := 1; i < len(results); i++ {
		if geminiNormalizedImageResultFormat(results[i].OutputFormat) != first {
			return true
		}
	}
	return false
}

func extractGeminiImagesFromResponsesObject(payload []byte) (results []geminiImageCallResult, createdAt int64, usageRaw []byte, firstMeta geminiImageCallResult, err error) {
	if !json.Valid(payload) {
		return nil, 0, nil, geminiImageCallResult{}, geminiImageStatusErr{
			code: http.StatusBadGateway,
			msg:  "upstream returned invalid response JSON",
		}
	}
	if ojson.GetBytesNoCopy(payload, "type").String() == "response.completed" {
		return extractGeminiImagesFromResponsesCompleted(payload)
	}
	createdAt = ojson.GetBytesNoCopy(payload, "created_at").Int()
	if createdAt <= 0 {
		createdAt = time.Now().Unix()
	}
	output := ojson.GetBytesNoCopy(payload, "output")
	if output.IsArray() {
		for _, item := range output.Array() {
			if item.Get("type").String() != "image_generation_call" {
				continue
			}
			res := strings.TrimSpace(item.Get("result").String())
			if res == "" {
				continue
			}
			entry := geminiImageCallResult{
				Result:        strings.Clone(res),
				RevisedPrompt: strings.Clone(strings.TrimSpace(item.Get("revised_prompt").String())),
				OutputFormat:  strings.Clone(strings.TrimSpace(item.Get("output_format").String())),
				Size:          strings.Clone(strings.TrimSpace(item.Get("size").String())),
				Background:    strings.Clone(strings.TrimSpace(item.Get("background").String())),
				Quality:       strings.Clone(strings.TrimSpace(item.Get("quality").String())),
			}
			if len(results) == 0 {
				firstMeta = entry
			}
			results = append(results, entry)
		}
	}
	if usage := ojson.GetBytesNoCopy(payload, "tool_usage.image_gen"); usage.Exists() && usage.IsObject() {
		usageRaw = bytes.Clone([]byte(usage.Raw))
	} else if usage := ojson.GetBytesNoCopy(payload, "usage"); usage.Exists() && usage.IsObject() {
		usageRaw = bytes.Clone([]byte(usage.Raw))
	}
	return results, createdAt, usageRaw, firstMeta, nil
}

func extractGeminiImagesFromResponsesCompleted(payload []byte) (results []geminiImageCallResult, createdAt int64, usageRaw []byte, firstMeta geminiImageCallResult, err error) {
	if ojson.GetBytesNoCopy(payload, "type").String() != "response.completed" {
		return nil, 0, nil, geminiImageCallResult{}, geminiImageStatusErr{
			code: http.StatusBadGateway,
			msg:  "unexpected event type",
		}
	}
	createdAt = ojson.GetBytesNoCopy(payload, "response.created_at").Int()
	if createdAt <= 0 {
		createdAt = time.Now().Unix()
	}
	output := ojson.GetBytesNoCopy(payload, "response.output")
	if output.IsArray() {
		for _, item := range output.Array() {
			if item.Get("type").String() != "image_generation_call" {
				continue
			}
			res := strings.TrimSpace(item.Get("result").String())
			if res == "" {
				continue
			}
			entry := geminiImageCallResult{
				Result:        strings.Clone(res),
				RevisedPrompt: strings.Clone(strings.TrimSpace(item.Get("revised_prompt").String())),
				OutputFormat:  strings.Clone(strings.TrimSpace(item.Get("output_format").String())),
				Size:          strings.Clone(strings.TrimSpace(item.Get("size").String())),
				Background:    strings.Clone(strings.TrimSpace(item.Get("background").String())),
				Quality:       strings.Clone(strings.TrimSpace(item.Get("quality").String())),
			}
			if len(results) == 0 {
				firstMeta = entry
			}
			results = append(results, entry)
		}
	}
	if usage := ojson.GetBytesNoCopy(payload, "response.tool_usage.image_gen"); usage.Exists() && usage.IsObject() {
		usageRaw = bytes.Clone([]byte(usage.Raw))
	} else if usage := ojson.GetBytesNoCopy(payload, "response.usage"); usage.Exists() && usage.IsObject() {
		usageRaw = bytes.Clone([]byte(usage.Raw))
	}
	return results, createdAt, usageRaw, firstMeta, nil
}

func convertGeminiResponsesToOpenAIImagesResponse(payload []byte, responseFormat string) ([]byte, error) {
	results, createdAt, usageRaw, firstMeta, errExtract := extractGeminiImagesFromResponsesObject(payload)
	if errExtract != nil {
		return nil, errExtract
	}
	if len(results) == 0 {
		return nil, geminiImageStatusErr{
			code: http.StatusBadGateway,
			msg:  "upstream did not return image output",
		}
	}
	outDoc := ojson.NewDoc([]byte(`{"created":0,"data":[]}`))
	_ = outDoc.Set("created", createdAt)

	responseFormat = strings.ToLower(strings.TrimSpace(responseFormat))
	if responseFormat == "" {
		responseFormat = "b64_json"
	}
	mixedFormats := geminiHasMixedImageOutputFormats(results)

	for _, img := range results {
		itemDoc := ojson.NewDoc([]byte(`{}`))
		if responseFormat == "url" {
			mt := geminiImageMimeTypeFromFormat(img.OutputFormat)
			_ = itemDoc.Set("url", "data:"+mt+";base64,"+img.Result)
		} else {
			_ = itemDoc.Set("b64_json", img.Result)
		}
		if mixedFormats {
			fmtName := geminiNormalizedImageResultFormat(img.OutputFormat)
			_ = itemDoc.Set("output_format", fmtName)
			_ = itemDoc.Set("mime_type", geminiImageMimeTypeFromFormat(fmtName))
		}
		if img.RevisedPrompt != "" {
			_ = itemDoc.Set("revised_prompt", img.RevisedPrompt)
		}
		_ = outDoc.SetRawBytes("data.-1", itemDoc.Bytes())
	}

	if firstMeta.Background != "" {
		_ = outDoc.Set("background", firstMeta.Background)
	}
	if !mixedFormats && firstMeta.OutputFormat != "" {
		_ = outDoc.Set("output_format", firstMeta.OutputFormat)
	}
	if firstMeta.Quality != "" {
		_ = outDoc.Set("quality", firstMeta.Quality)
	}
	if firstMeta.Size != "" {
		_ = outDoc.Set("size", firstMeta.Size)
	}
	if len(usageRaw) > 0 && json.Valid(usageRaw) {
		_ = outDoc.SetRawBytes("usage", usageRaw)
	}
	return outDoc.Bytes(), nil
}

func wrapGeminiResponsesStreamToOpenAIImages(ctx context.Context, streamRes *cliproxyexecutor.StreamResult, formatHolder *geminiImageFormatHolder, streamPrefix string) *cliproxyexecutor.StreamResult {
	out := make(chan cliproxyexecutor.StreamChunk)
	currentResponseFormat := func() string {
		rf := strings.ToLower(strings.TrimSpace(formatHolder.Get()))
		if rf == "" {
			return "b64_json"
		}
		return rf
	}

	go func() {
		defer close(out)
		sendChunk := func(chunk cliproxyexecutor.StreamChunk) bool {
			select {
			case out <- chunk:
				return true
			case <-ctx.Done():
				return false
			}
		}
		emitSSE := func(eventName string, dataJSON []byte) bool {
			var buf bytes.Buffer
			if strings.TrimSpace(eventName) != "" {
				buf.WriteString("event: ")
				buf.WriteString(eventName)
				buf.WriteByte('\n')
			}
			buf.WriteString("data: ")
			buf.Write(dataJSON)
			buf.WriteString("\n\n")
			return sendChunk(cliproxyexecutor.StreamChunk{Payload: buf.Bytes()})
		}

		completed := false
		processFrame := func(frame []byte) bool {
			eventName, payload, hasData := parseGeminiImageSSEFrame(frame)
			if !hasData || len(payload) == 0 || bytes.Equal(payload, []byte("[DONE]")) {
				return false
			}
			if !json.Valid(payload) {
				sendChunk(cliproxyexecutor.StreamChunk{Err: geminiImageStatusErr{code: http.StatusBadGateway, msg: "invalid SSE data JSON", streamTruncated: true}})
				completed = true
				return true
			}
			payloadType := ojson.GetBytesNoCopy(payload, "type").String()
			if errResp := geminiImageSSEErrorFromPayload(eventName, payloadType, payload); errResp != nil {
				sendChunk(cliproxyexecutor.StreamChunk{Err: errResp})
				completed = true
				return true
			}
			switch payloadType {
			case "response.image_generation_call.partial_image":
				b64 := strings.TrimSpace(ojson.GetBytesNoCopy(payload, "partial_image_b64").String())
				if b64 == "" {
					return false
				}
				outputFormat := strings.TrimSpace(ojson.GetBytesNoCopy(payload, "output_format").String())
				index := ojson.GetBytesNoCopy(payload, "partial_image_index").Int()
				outEvent := streamPrefix + ".partial_image"
				dataDoc := ojson.NewDoc([]byte(`{"type":"","partial_image_index":0}`))
				_ = dataDoc.Set("type", outEvent)
				_ = dataDoc.Set("partial_image_index", index)
				if currentResponseFormat() == "url" {
					mt := geminiImageMimeTypeFromFormat(outputFormat)
					_ = dataDoc.Set("url", "data:"+mt+";base64,"+b64)
				} else {
					_ = dataDoc.Set("b64_json", b64)
				}
				if !emitSSE(outEvent, dataDoc.Bytes()) {
					completed = true
					return true
				}
			case "response.completed":
				results, _, usageRaw, _, errExtract := extractGeminiImagesFromResponsesCompleted(payload)
				if errExtract != nil {
					sendChunk(cliproxyexecutor.StreamChunk{Err: errExtract})
					completed = true
					return true
				}
				if len(results) == 0 {
					sendChunk(cliproxyexecutor.StreamChunk{Err: geminiImageStatusErr{code: http.StatusBadGateway, msg: "upstream did not return image output", streamTruncated: true}})
					completed = true
					return true
				}
				outEvent := streamPrefix + ".completed"
				effectiveRF := currentResponseFormat()
				for _, img := range results {
					dataDoc := ojson.NewDoc([]byte(`{"type":""}`))
					_ = dataDoc.Set("type", outEvent)
					if effectiveRF == "url" {
						mt := geminiImageMimeTypeFromFormat(img.OutputFormat)
						_ = dataDoc.Set("url", "data:"+mt+";base64,"+img.Result)
					} else {
						_ = dataDoc.Set("b64_json", img.Result)
					}
					if img.OutputFormat != "" {
						fmtName := geminiNormalizedImageResultFormat(img.OutputFormat)
						_ = dataDoc.Set("output_format", fmtName)
						_ = dataDoc.Set("mime_type", geminiImageMimeTypeFromFormat(fmtName))
					}
					if len(usageRaw) > 0 && json.Valid(usageRaw) {
						_ = dataDoc.SetRawBytes("usage", usageRaw)
					}
					if !emitSSE(outEvent, dataDoc.Bytes()) {
						completed = true
						return true
					}
				}
				completed = true
				return true
			}
			return false
		}

		var pending []byte
		sawPayload := false
		for {
			select {
			case <-ctx.Done():
				return
			case chunk, ok := <-streamRes.Chunks:
				if !ok {
					if len(bytes.TrimSpace(pending)) > 0 {
						_ = processFrame(pending)
					}
					if !completed {
						sendChunk(cliproxyexecutor.StreamChunk{Err: geminiImageStatusErr{code: http.StatusBadGateway, msg: "stream disconnected before completion", streamTruncated: true}})
					}
					return
				}
				if chunk.Err != nil {
					sendChunk(cliproxyexecutor.StreamChunk{Err: wrapGeminiImageStreamChunkErr(chunk.Err, sawPayload)})
					completed = true
					return
				}
				if len(chunk.Payload) == 0 {
					continue
				}
				sawPayload = true
				pending = append(pending, chunk.Payload...)
				for {
					idx, delimLen := indexGeminiSSEDelimiter(pending)
					if idx < 0 {
						break
					}
					frame := bytes.Clone(pending[:idx])
					pending = pending[idx+delimLen:]
					if processFrame(frame) {
						return
					}
				}
			}
		}
	}()

	return &cliproxyexecutor.StreamResult{
		Headers: streamRes.Headers,
		Chunks:  out,
	}
}

func indexGeminiSSEDelimiter(buf []byte) (int, int) {
	idxLF := bytes.Index(buf, []byte("\n\n"))
	idxCRLF := bytes.Index(buf, []byte("\r\n\r\n"))
	if idxLF >= 0 && (idxCRLF < 0 || idxLF < idxCRLF) {
		return idxLF, 2
	}
	if idxCRLF >= 0 {
		return idxCRLF, 4
	}
	return -1, 0
}

func parseGeminiImageSSEFrame(frame []byte) (eventName string, payload []byte, hasData bool) {
	var dataLines [][]byte
	for _, rawLine := range bytes.Split(frame, []byte("\n")) {
		line := bytes.TrimSuffix(rawLine, []byte("\r"))
		if len(line) == 0 || line[0] == ':' {
			continue
		}
		if bytes.HasPrefix(line, []byte("event:")) {
			eventName = strings.TrimSpace(string(line[len("event:"):]))
			continue
		}
		if bytes.HasPrefix(line, []byte("data:")) {
			val := line[len("data:"):]
			if len(val) > 0 && val[0] == ' ' {
				val = val[1:]
			}
			dataLines = append(dataLines, val)
			hasData = true
		}
	}
	if !hasData {
		return eventName, nil, false
	}
	return eventName, bytes.TrimSpace(bytes.Join(dataLines, []byte("\n"))), true
}

func geminiImageSSEErrorFromPayload(eventName, payloadType string, payload []byte) error {
	isErrorType := func(name string) bool {
		switch strings.ToLower(strings.TrimSpace(name)) {
		case "error", "response.failed", "response.incomplete":
			return true
		default:
			return false
		}
	}
	hasErr := isErrorType(eventName) || isErrorType(payloadType)
	if !hasErr {
		if errObj := ojson.GetBytesNoCopy(payload, "error"); errObj.Exists() && errObj.Type != ojson.Null {
			hasErr = true
		} else if errObj := ojson.GetBytesNoCopy(payload, "response.error"); errObj.Exists() && errObj.Type != ojson.Null {
			hasErr = true
		}
	}
	if !hasErr {
		return nil
	}
	msg := strings.TrimSpace(ojson.GetBytesNoCopy(payload, "error.message").String())
	if msg == "" {
		msg = strings.TrimSpace(ojson.GetBytesNoCopy(payload, "response.error.message").String())
	}
	if msg == "" {
		msg = strings.TrimSpace(ojson.GetBytesNoCopy(payload, "message").String())
	}
	if msg == "" {
		msg = strings.TrimSpace(string(payload))
	}
	if msg == "" {
		msg = "upstream image stream failed"
	}
	return geminiImageStatusErr{code: http.StatusBadGateway, msg: msg, streamTruncated: true}
}
