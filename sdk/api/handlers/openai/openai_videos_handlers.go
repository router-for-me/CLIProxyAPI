package openai

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/clienterror"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/interfaces"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/kvstore"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

const (
	videosPath               = "/v1/videos"
	openAIVideosPath         = "/openai/v1/videos"
	xaiVideosGenerationsAPI  = "/v1/videos/generations"
	xaiVideosEditsAPI        = "/v1/videos/edits"
	xaiVideosExtensionsAPI   = "/v1/videos/extensions"
	defaultOpenAIVideosModel = "sora-2"
	defaultXAIVideosModel    = "grok-imagine-video"
	xaiVideos15Model         = "grok-imagine-video-1.5"
	xaiVideos15LiteModel     = "grok-imagine-video-1.5-lite"
	xaiVideos15PreviewAlias  = "grok-imagine-video-1.5-preview"
	xaiVideosHandlerType     = "openai-video"
	defaultVideosSeconds     = "4"
	defaultVideosSize        = "720x1280"
	defaultVideosResolution  = "720p"
	maxXAIVideoReferences    = 7
)

const defaultVideoAuthBindingTTL = 3 * time.Hour

var videoAuthBindings = newVideoAuthBindingStore()

type xaiVideoCreateMetadata struct {
	Model        string
	RoutingModel string
	Prompt       string
	Seconds      string
	Size         string
	CreatedAt    int64
}

type videoAuthBinding struct {
	owner     string
	authID    string
	model     string
	expiresAt time.Time
}

type videoAuthBindingStore struct {
	mu      sync.RWMutex
	entries map[string]videoAuthBinding
}

func newVideoAuthBindingStore() *videoAuthBindingStore {
	return &videoAuthBindingStore{
		entries: make(map[string]videoAuthBinding),
	}
}

func (s *videoAuthBindingStore) set(videoID string, authID string, ttl time.Duration) {
	s.setWithModel(videoID, authID, "", ttl)
}

func (s *videoAuthBindingStore) setWithModel(videoID string, authID string, model string, ttl time.Duration) {
	s.setForOwner(videoID, authID, model, "", ttl)
}

func (s *videoAuthBindingStore) setForOwner(videoID, authID, model, owner string, ttl time.Duration) {
	if s == nil {
		return
	}
	videoID = strings.TrimSpace(videoID)
	authID = strings.TrimSpace(authID)
	if videoID == "" || authID == "" {
		return
	}
	if ttl <= 0 {
		ttl = defaultVideoAuthBindingTTL
	}
	now := time.Now()
	s.mu.Lock()
	s.cleanupExpiredLocked(now)
	s.entries[videoID] = videoAuthBinding{
		owner:     owner,
		authID:    authID,
		model:     strings.TrimSpace(model),
		expiresAt: now.Add(ttl),
	}
	s.mu.Unlock()
}

func (s *videoAuthBindingStore) get(videoID string) (string, bool) {
	binding, ok := s.getBinding(videoID)
	if !ok {
		return "", false
	}
	return binding.authID, true
}

func (s *videoAuthBindingStore) getBinding(videoID string) (videoAuthBinding, bool) {
	if s == nil {
		return videoAuthBinding{}, false
	}
	videoID = strings.TrimSpace(videoID)
	if videoID == "" {
		return videoAuthBinding{}, false
	}
	now := time.Now()
	s.mu.RLock()
	entry, ok := s.entries[videoID]
	s.mu.RUnlock()
	if !ok {
		return videoAuthBinding{}, false
	}
	if now.After(entry.expiresAt) {
		s.mu.Lock()
		if current, exists := s.entries[videoID]; exists && now.After(current.expiresAt) {
			delete(s.entries, videoID)
		}
		s.mu.Unlock()
		return videoAuthBinding{}, false
	}
	return entry, true
}

func (s *videoAuthBindingStore) cleanupExpiredLocked(now time.Time) {
	for videoID, entry := range s.entries {
		if now.After(entry.expiresAt) {
			delete(s.entries, videoID)
		}
	}
}

func videosModelBase(model string) string {
	_, baseModel := imagesModelParts(model)
	return strings.ToLower(strings.TrimSpace(baseModel))
}

func isXAIVideosModel(model string) bool {
	prefix, baseModel := imagesModelParts(model)
	baseModel = strings.ToLower(strings.TrimSpace(baseModel))
	if baseModel != defaultXAIVideosModel && baseModel != xaiVideos15Model && baseModel != xaiVideos15LiteModel && baseModel != xaiVideos15PreviewAlias {
		return false
	}

	prefix = strings.ToLower(strings.TrimSpace(prefix))
	return prefix == "" || prefix == "xai" || prefix == "x-ai" || prefix == "grok"
}

func isSoraVideosModel(model string) bool {
	_, baseModel := imagesModelParts(model)
	baseModel = strings.ToLower(strings.TrimSpace(baseModel))
	return baseModel == defaultOpenAIVideosModel || strings.HasPrefix(baseModel, defaultOpenAIVideosModel+"-")
}

func isSupportedVideosModel(model string) bool {
	return isXAIVideosModel(model) || isSoraVideosModel(model)
}

func rejectUnsupportedVideosModel(c *gin.Context, model string) bool {
	if isSupportedVideosModel(model) {
		return false
	}

	path := strings.TrimSpace(c.Request.URL.Path)
	if path == "" {
		path = openAIVideosPath
	}
	writeVideosFailedError(c, http.StatusBadRequest, model, "invalid_request_error", fmt.Sprintf("Model %s is not supported on %s. Use %s.", model, path, defaultOpenAIVideosModel))
	return true
}

func rejectUnsupportedNativeVideosModel(c *gin.Context, model string) bool {
	if isXAIVideosModel(model) {
		return false
	}

	c.JSON(http.StatusBadRequest, handlers.ErrorResponse{
		Error: handlers.ErrorDetail{
			Message: fmt.Sprintf("Model %s is not supported on %s, %s, or %s. Use %s.", model, xaiVideosGenerationsAPI, xaiVideosEditsAPI, xaiVideosExtensionsAPI, defaultXAIVideosModel),
			Type:    "invalid_request_error",
		},
	})
	return true
}

func canonicalXAIVideosModel(model string) string {
	if isSoraVideosModel(model) {
		return defaultXAIVideosModel
	}
	switch videosModelBase(model) {
	case defaultXAIVideosModel:
		return defaultXAIVideosModel
	case xaiVideos15Model, xaiVideos15PreviewAlias:
		return xaiVideos15Model
	case xaiVideos15LiteModel:
		return xaiVideos15LiteModel
	}
	return defaultXAIVideosModel
}

func routingXAIVideosModel(model string) string {
	if isSoraVideosModel(model) {
		return defaultXAIVideosModel
	}
	switch videosModelBase(model) {
	case defaultXAIVideosModel:
		return defaultXAIVideosModel
	case xaiVideos15Model:
		return xaiVideos15Model
	case xaiVideos15LiteModel:
		return xaiVideos15LiteModel
	case xaiVideos15PreviewAlias:
		return xaiVideos15PreviewAlias
	}
	return defaultXAIVideosModel
}

func responseVideosModel(model string) string {
	return canonicalXAIVideosModel(model)
}

func readVideosCreateRequest(c *gin.Context) ([]byte, error) {
	contentType := strings.ToLower(strings.TrimSpace(c.ContentType()))
	switch contentType {
	case "multipart/form-data", "application/x-www-form-urlencoded":
		return videosCreateRequestFromForm(c)
	default:
		rawJSON, err := handlers.ReadRequestBody(c)
		if err != nil {
			return nil, err
		}
		if !json.Valid(rawJSON) {
			return nil, fmt.Errorf("body must be valid JSON")
		}
		return rawJSON, nil
	}
}

func readXAIVideosNativeRequest(c *gin.Context) ([]byte, error) {
	rawJSON, err := handlers.ReadRequestBody(c)
	if err != nil {
		return nil, err
	}
	if !json.Valid(rawJSON) {
		return nil, fmt.Errorf("body must be valid JSON")
	}
	return rawJSON, nil
}

func videosCreateRequestFromForm(c *gin.Context) ([]byte, error) {
	if strings.EqualFold(strings.TrimSpace(c.ContentType()), "multipart/form-data") {
		if _, errForm := c.MultipartForm(); errForm != nil {
			return nil, errForm
		}
	} else if c != nil && c.Request != nil {
		if errForm := c.Request.ParseForm(); errForm != nil {
			return nil, errForm
		}
	}
	rawDoc := ojson.NewDoc([]byte(`{}`))
	for _, field := range []string{"model", "prompt", "seconds", "size", "aspect_ratio", "resolution"} {
		if value := strings.TrimSpace(c.PostForm(field)); value != "" {
			_ = rawDoc.Set(field, value)
		}
	}
	if value := strings.TrimSpace(firstPostForm(c, "input_reference[image_url]", "input_reference.image_url", "image_url")); value != "" {
		_ = rawDoc.Set("input_reference.image_url", value)
	}
	if value := strings.TrimSpace(firstPostForm(c, "input_reference[file_id]", "input_reference.file_id", "file_id")); value != "" {
		_ = rawDoc.Set("input_reference.file_id", value)
	}
	refValues := append([]string(nil), c.PostFormArray("reference_image_urls")...)
	refValues = append(refValues, c.PostFormArray("reference_image_urls[]")...)
	for _, rawRef := range refValues {
		for _, ref := range parseReferenceImageURLFormValue(rawRef) {
			_ = rawDoc.Set("reference_image_urls.-1", ref)
		}
	}
	return rawDoc.Bytes(), nil
}

func parseReferenceImageURLFormValue(raw string) []string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	if strings.HasPrefix(trimmed, "[") && ojson.Valid(trimmed) {
		parsed := ojson.Parse(trimmed)
		if parsed.IsArray() {
			var out []string
			parsed.ForEach(func(_, item ojson.Result) bool {
				var value string
				switch {
				case item.Type == ojson.String:
					value = strings.TrimSpace(item.String())
				case item.IsObject():
					if directURL := item.Get("url"); directURL.Type == ojson.String {
						value = strings.TrimSpace(directURL.String())
					}
					if value == "" {
						if nestedURL := item.Get("image_url.url"); nestedURL.Type == ojson.String {
							value = strings.TrimSpace(nestedURL.String())
						}
					}
				}
				if value != "" {
					out = append(out, value)
				}
				return true
			})
			return out
		}
	}

	parts := strings.Split(trimmed, ",")
	out := make([]string, 0, len(parts))
	for i := 0; i < len(parts); i++ {
		part := strings.TrimSpace(parts[i])
		if part == "" {
			continue
		}
		if isReferenceURLBoundary(part) {
			var b strings.Builder
			b.WriteString(part)
			if hasDataURLPrefix(part) && i+1 < len(parts) {
				b.WriteByte(',')
				b.WriteString(strings.TrimLeft(parts[i+1], " \t\r\n"))
				i++
			}
			for i+1 < len(parts) {
				nextIdx := i + 1
				for nextIdx < len(parts) && strings.TrimSpace(parts[nextIdx]) == "" {
					nextIdx++
				}
				if nextIdx >= len(parts) {
					i = len(parts) - 1
					break
				}
				if isReferenceURLBoundary(strings.TrimSpace(parts[nextIdx])) {
					i = nextIdx - 1
					break
				}
				for j := i + 1; j <= nextIdx; j++ {
					b.WriteByte(',')
					b.WriteString(parts[j])
				}
				i = nextIdx
			}
			out = append(out, strings.TrimSpace(b.String()))
			continue
		}
		out = append(out, part)
	}
	return out
}

func hasDataURLPrefix(value string) bool {
	return len(value) >= len("data:") && strings.EqualFold(value[:len("data:")], "data:")
}

func isReferenceURLBoundary(value string) bool {
	return hasDataURLPrefix(value) ||
		(len(value) >= len("http://") && strings.EqualFold(value[:len("http://")], "http://")) ||
		(len(value) >= len("https://") && strings.EqualFold(value[:len("https://")], "https://"))
}

func firstPostForm(c *gin.Context, keys ...string) string {
	for _, key := range keys {
		if value := c.PostForm(key); strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func (h *OpenAIAPIHandler) videoAuthBindingTTL() time.Duration {
	if h != nil {
		if cfg := h.CurrentConfig(); cfg != nil {
			raw := strings.TrimSpace(cfg.VideoResultAuthCacheTTL)
			if raw != "" {
				if ttl, err := time.ParseDuration(raw); err == nil && ttl > 0 {
					return ttl
				}
			}
		}
	}
	return defaultVideoAuthBindingTTL
}

func videoIDFromPayload(payload []byte) string {
	videoID := strings.TrimSpace(ojson.GetBytesNoCopy(payload, "request_id").String())
	if videoID == "" {
		videoID = strings.TrimSpace(ojson.GetBytesNoCopy(payload, "id").String())
	}
	return strings.Clone(videoID)
}

type sharedVideoBinding struct {
	AuthID string `json:"auth_id"`
	Model  string `json:"model"`
}

func videoBindingKey(videoID string) string {
	return "cpa:video:binding:v1:" + kvstore.HashKeyPart(videoID)
}

func (h *OpenAIAPIHandler) bindVideoAuthID(ctx context.Context, videoID, authID, model string) {
	videoID = strings.TrimSpace(videoID)
	authID = strings.TrimSpace(authID)
	if videoID == "" || authID == "" {
		return
	}
	ttl := h.videoAuthBindingTTL()
	model = routingXAIVideosModel(model)
	videoAuthBindings.setWithModel(videoID, authID, model, ttl)

	// Keep the upstream result usable locally even when Home cannot persist it.
	client, active, err := kvstore.CurrentHomeKVClient()
	if !active {
		return
	}
	if err != nil {
		log.Warn("video: Home KV unavailable; using local binding")
		return
	}
	raw, errMarshal := json.Marshal(sharedVideoBinding{AuthID: authID, Model: model})
	if errMarshal != nil {
		log.Warn("video: failed to encode binding for Home KV")
		return
	}
	written, errSet := client.KVSet(ctx, videoBindingKey(videoID), raw, kvstore.KVSetOptions{PX: ttl})
	if errSet != nil || !written {
		log.Warn("video: failed to save binding to Home KV; using local binding")
	}
}

func lookupVideoBinding(ctx context.Context, videoID string) (videoAuthBinding, error) {
	if binding, ok := videoAuthBindings.getBinding(videoID); ok {
		return binding, nil
	}
	client, active, err := kvstore.CurrentHomeKVClient()
	if !active || err != nil {
		return videoAuthBinding{}, err
	}
	raw, found, errGet := client.KVGet(ctx, videoBindingKey(videoID))
	if errGet != nil || !found {
		return videoAuthBinding{}, errGet
	}
	var shared sharedVideoBinding
	if json.Unmarshal(raw, &shared) != nil || strings.TrimSpace(shared.AuthID) == "" || !isXAIVideosModel(shared.Model) {
		return videoAuthBinding{}, fmt.Errorf("invalid video binding")
	}
	return videoAuthBinding{authID: strings.TrimSpace(shared.AuthID), model: routingXAIVideosModel(shared.Model)}, nil
}

// Resolve the model and credential together before dispatching any video lookup.
func (h *OpenAIAPIHandler) executeVideoRetrieve(ctx context.Context, videoID string) ([]byte, http.Header, string, *interfaces.ErrorMessage) {
	binding, err := lookupVideoBinding(ctx, videoID)
	if err != nil {
		// A failed lookup is not a cache miss: never guess a different account.
		return nil, nil, "", &interfaces.ErrorMessage{StatusCode: http.StatusServiceUnavailable, Error: fmt.Errorf("video binding unavailable")}
	}
	if binding.authID != "" {
		ctx = handlers.WithPinnedAuthID(ctx, binding.authID)
	}
	if binding.model == "" {
		binding.model = defaultXAIVideosModel
	}
	ctx = handlers.WithSelectedAuthIDCallback(ctx, func(authID string) {
		binding.authID = authID
	})
	doc := ojson.NewDocString("{}")
	_ = doc.Set("request_id", videoID)
	resp, headers, errMsg := h.ExecuteWithAuthManager(ctx, xaiVideosHandlerType, binding.model, doc.Bytes(), "")
	if errMsg == nil {
		h.bindVideoAuthID(ctx, videoID, binding.authID, binding.model)
	}
	return resp, headers, binding.model, errMsg
}

func buildXAIVideosCreateRequest(rawJSON []byte, model string) ([]byte, xaiVideoCreateMetadata, error) {
	var fieldsBuf [5]ojson.Result
	fields := ojson.GetManyBytesNoCopy(fieldsBuf[:0], rawJSON, "prompt", "seconds", "size", "aspect_ratio", "resolution")
	prompt := strings.Clone(strings.TrimSpace(fields[0].String()))
	if prompt == "" {
		return nil, xaiVideoCreateMetadata{}, fmt.Errorf("prompt is required")
	}

	seconds, duration, err := normalizeXAIVideosSeconds(fields[1].String())
	if err != nil {
		return nil, xaiVideoCreateMetadata{}, err
	}

	size, aspectRatio, resolution, err := xaiVideosSizeOptions(fields[2].String())
	if err != nil {
		return nil, xaiVideoCreateMetadata{}, err
	}
	size = strings.Clone(size)
	if value := xaiVideosAspectRatio(fields[3].String(), ""); value != "" {
		aspectRatio = value
	}
	if value := xaiVideosResolution(fields[4].String(), ""); value != "" {
		resolution = value
	}

	imageURL, err := xaiVideosInputImageURL(rawJSON)
	if err != nil {
		return nil, xaiVideoCreateMetadata{}, err
	}
	referenceImages := collectXAIVideoReferenceImages(rawJSON)
	if len(referenceImages) > maxXAIVideoReferences {
		return nil, xaiVideoCreateMetadata{}, fmt.Errorf("reference_images supports at most %d images on xAI", maxXAIVideoReferences)
	}
	if imageURL != "" && len(referenceImages) > 0 {
		return nil, xaiVideoCreateMetadata{}, fmt.Errorf("image and reference_images cannot be combined on xAI")
	}

	videoModel := canonicalXAIVideosModel(model)
	reqDoc := ojson.NewDoc([]byte(`{}`))
	_ = reqDoc.Set("model", videoModel)
	_ = reqDoc.Set("prompt", prompt)
	_ = reqDoc.SetRawBytes("duration", []byte(strconv.FormatInt(duration, 10)))
	_ = reqDoc.Set("aspect_ratio", aspectRatio)
	_ = reqDoc.Set("resolution", resolution)
	if imageURL != "" {
		_ = reqDoc.Set("image.url", imageURL)
	}
	for _, image := range referenceImages {
		_ = reqDoc.Set("reference_images.-1.url", image)
	}

	meta := xaiVideoCreateMetadata{
		Model:        responseVideosModel(model),
		RoutingModel: routingXAIVideosModel(model),
		Prompt:       prompt,
		Seconds:      seconds,
		Size:         size,
		CreatedAt:    time.Now().Unix(),
	}
	return reqDoc.Bytes(), meta, nil
}

func normalizeXAIVideosSeconds(raw string) (string, int64, error) {
	seconds := strings.TrimSpace(raw)
	if seconds == "" {
		seconds = defaultVideosSeconds
	}
	duration, err := strconv.ParseInt(seconds, 10, 64)
	if err != nil {
		return "", 0, fmt.Errorf("seconds must be an integer")
	}
	if duration < 1 {
		duration = 1
	}
	if duration > 15 {
		duration = 15
	}
	return strconv.FormatInt(duration, 10), duration, nil
}

func xaiVideosSizeOptions(raw string) (size string, aspectRatio string, resolution string, err error) {
	size = strings.TrimSpace(raw)
	if size == "" {
		size = defaultVideosSize
	}
	switch size {
	case "720x1280", "1024x1792":
		return size, "9:16", defaultVideosResolution, nil
	case "1280x720", "1792x1024":
		return size, "16:9", defaultVideosResolution, nil
	default:
		return "", "", "", fmt.Errorf("size must be one of 720x1280, 1280x720, 1024x1792, or 1792x1024")
	}
}

func xaiVideosAspectRatio(raw string, fallback string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1:1", "square":
		return "1:1"
	case "16:9", "landscape":
		return "16:9"
	case "9:16", "portrait":
		return "9:16"
	case "4:3":
		return "4:3"
	case "3:4":
		return "3:4"
	case "3:2":
		return "3:2"
	case "2:3":
		return "2:3"
	default:
		return fallback
	}
}

func xaiVideosResolution(raw string, fallback string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "480p":
		return "480p"
	case "720p":
		return "720p"
	case "1080p":
		return "1080p"
	default:
		return fallback
	}
}

func xaiVideosInputImageURL(rawJSON []byte) (string, error) {
	inputRef := ojson.GetBytesNoCopy(rawJSON, "input_reference")
	if inputRef.Exists() {
		imageURL := strings.TrimSpace(inputRef.Get("image_url").String())
		fileID := strings.TrimSpace(inputRef.Get("file_id").String())
		if imageURL != "" && fileID != "" {
			return "", fmt.Errorf("input_reference must provide exactly one of image_url or file_id")
		}
		if fileID != "" {
			return "", fmt.Errorf("input_reference.file_id is not supported for xAI video generation; use input_reference.image_url")
		}
		if imageURL != "" {
			return imageURL, nil
		}
	}

	image := ojson.GetBytesNoCopy(rawJSON, "image")
	if image.Exists() {
		if image.Type == ojson.String {
			return strings.TrimSpace(image.String()), nil
		}
		if value := strings.TrimSpace(image.Get("url").String()); value != "" {
			return value, nil
		}
		if value := strings.TrimSpace(image.Get("image_url.url").String()); value != "" {
			return value, nil
		}
	}

	return strings.TrimSpace(ojson.GetBytesNoCopy(rawJSON, "image_url").String()), nil
}

func collectXAIVideoReferenceImages(rawJSON []byte) []string {
	out := make([]string, 0)
	appendRef := func(value string) {
		value = strings.TrimSpace(value)
		if value != "" {
			out = append(out, value)
		}
	}
	collectArray := func(result ojson.Result) {
		if !result.IsArray() {
			return
		}
		result.ForEach(func(_, item ojson.Result) bool {
			if item.Type == ojson.String {
				appendRef(item.String())
				return true
			}
			if value := item.Get("url").String(); value != "" {
				appendRef(value)
				return true
			}
			if value := item.Get("image_url.url").String(); value != "" {
				appendRef(value)
			}
			return true
		})
	}
	collectArray(ojson.GetBytesNoCopy(rawJSON, "reference_images"))
	collectArray(ojson.GetBytesNoCopy(rawJSON, "reference_image_urls"))
	return out
}

func buildVideosCreateAPIResponseFromXAI(payload []byte, meta xaiVideoCreateMetadata) ([]byte, error) {
	requestID := strings.TrimSpace(ojson.GetBytesNoCopy(payload, "request_id").String())
	if requestID == "" {
		requestID = strings.TrimSpace(ojson.GetBytesNoCopy(payload, "id").String())
	}
	if requestID == "" {
		return nil, fmt.Errorf("xAI video response did not include request_id")
	}

	outDoc := ojson.NewDoc([]byte(`{"object":"video","progress":0,"status":"queued"}`))
	_ = outDoc.Set("id", requestID)
	_ = outDoc.Set("model", meta.Model)
	_ = outDoc.Set("prompt", meta.Prompt)
	_ = outDoc.Set("seconds", meta.Seconds)
	_ = outDoc.Set("size", meta.Size)
	_ = outDoc.Set("created_at", meta.CreatedAt)
	if status := openAIVideoStatus(ojson.GetBytesNoCopy(payload, "status").String()); status != "" {
		_ = outDoc.Set("status", status)
	}
	if progress := ojson.GetBytesNoCopy(payload, "progress"); progress.Exists() {
		_ = outDoc.SetRawBytes("progress", []byte(progress.Raw))
	}
	return outDoc.Bytes(), nil
}

func buildVideosFailedAPIResponse(model string, code string, message string) []byte {
	model = strings.TrimSpace(model)
	if model == "" {
		model = defaultXAIVideosModel
	}
	code = strings.TrimSpace(code)
	if code == "" {
		code = "invalid_request_error"
	}
	message = strings.TrimSpace(message)
	if message == "" {
		message = "Video generation failed"
	}

	outDoc := ojson.NewDoc([]byte(`{"object":"video","status":"failed","progress":0}`))
	_ = outDoc.Set("id", "video_"+strings.ReplaceAll(uuid.NewString(), "-", ""))
	_ = outDoc.Set("model", model)
	_ = outDoc.Set("error.code", code)
	_ = outDoc.Set("error.message", message)
	return outDoc.Bytes()
}

func writeVideosFailedError(c *gin.Context, status int, model string, code string, message string) {
	if status <= 0 {
		status = http.StatusBadRequest
	}
	c.Data(status, "application/json", buildVideosFailedAPIResponse(model, code, message))
}

func buildVideosRetrieveAPIResponseFromXAI(videoID string, payload []byte, fallbackModel string) ([]byte, error) {
	outDoc := ojson.NewDoc([]byte(`{"object":"video"}`))
	_ = outDoc.Set("id", videoID)
	model := strings.TrimSpace(ojson.GetBytesNoCopy(payload, "model").String())
	if model == "" {
		model = responseVideosModel(fallbackModel)
	}
	_ = outDoc.Set("model", model)

	for _, field := range []string{"created_at", "completed_at", "expires_at", "prompt", "remixed_from_video_id", "size"} {
		if value := ojson.GetBytesNoCopy(payload, field); value.Exists() {
			_ = outDoc.SetRawBytes(field, []byte(value.Raw))
		}
	}

	if status := openAIVideoStatus(ojson.GetBytesNoCopy(payload, "status").String()); status != "" {
		_ = outDoc.Set("status", status)
	}
	if progress := ojson.GetBytesNoCopy(payload, "progress"); progress.Exists() {
		_ = outDoc.SetRawBytes("progress", []byte(progress.Raw))
	}
	if seconds := ojson.GetBytesNoCopy(payload, "seconds"); seconds.Exists() {
		_ = outDoc.SetRawBytes("seconds", []byte(seconds.Raw))
	} else if duration := ojson.GetBytesNoCopy(payload, "video.duration"); duration.Exists() {
		_ = outDoc.Set("seconds", duration.String())
	}
	if videoURL := strings.TrimSpace(ojson.GetBytesNoCopy(payload, "video.url").String()); videoURL != "" {
		_ = outDoc.Set("video_url", videoURL)
	}
	setOpenAIVideoErrorFromXAIDoc(outDoc, payload)
	return outDoc.Bytes(), nil
}

func setOpenAIVideoErrorFromXAIDoc(outDoc *ojson.Doc, payload []byte) {
	if errPayload := ojson.GetBytesNoCopy(payload, "error"); errPayload.Exists() {
		markOpenAIVideoFailedDoc(outDoc)
		if errPayload.Type == ojson.JSON && json.Valid([]byte(errPayload.Raw)) {
			message := strings.TrimSpace(errPayload.Get("message").String())
			if message != "" {
				code := strings.TrimSpace(ojson.GetBytesNoCopy(payload, "code").String())
				if code == "" {
					code = strings.TrimSpace(errPayload.Get("code").String())
				}
				if code == "" {
					code = "video_generation_failed"
				}
				_ = outDoc.Set("error.code", code)
				_ = outDoc.Set("error.message", message)
			}
			return
		}
		message := strings.TrimSpace(errPayload.String())
		if message != "" {
			code := strings.TrimSpace(ojson.GetBytesNoCopy(payload, "code").String())
			if code == "" {
				code = "video_generation_failed"
			}
			_ = outDoc.Set("error.code", code)
			_ = outDoc.Set("error.message", message)
		}
		return
	}

	code := strings.TrimSpace(ojson.GetBytesNoCopy(payload, "code").String())
	if code != "" {
		markOpenAIVideoFailedDoc(outDoc)
		_ = outDoc.Set("error.code", code)
		_ = outDoc.Set("error.message", code)
	}
}

func markOpenAIVideoFailedDoc(outDoc *ojson.Doc) {
	if !outDoc.Get("status").Exists() {
		_ = outDoc.Set("status", "failed")
	}
	if !outDoc.Get("progress").Exists() {
		_ = outDoc.SetRawBytes("progress", []byte("0"))
	}
}

func xaiVideoContentURLFromPayload(payload []byte) (string, error) {
	rawURL := strings.TrimSpace(ojson.GetBytesNoCopy(payload, "video.url").String())
	if rawURL == "" {
		return "", fmt.Errorf("xAI video response did not include video.url")
	}
	parsed, err := url.Parse(rawURL)
	if err != nil || parsed == nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return "", fmt.Errorf("xAI video response included invalid video.url")
	}
	return rawURL, nil
}

func openAIVideoStatus(status string) string {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "queued", "pending":
		return "queued"
	case "in_progress", "processing", "running":
		return "in_progress"
	case "completed", "done", "succeeded", "success":
		return "completed"
	case "failed", "error", "expired", "cancelled", "canceled":
		return "failed"
	default:
		return ""
	}
}

func (h *OpenAIAPIHandler) VideosCreate(c *gin.Context) {
	rawJSON, err := readVideosCreateRequest(c)
	if err != nil {
		writeVideosFailedError(c, clienterror.HTTPStatusFromErrorOr(err, http.StatusBadRequest), defaultXAIVideosModel, "invalid_request_error", fmt.Sprintf("Invalid request: %v", err))
		return
	}

	videoModel := strings.Clone(strings.TrimSpace(ojson.GetBytesNoCopy(rawJSON, "model").String()))
	if videoModel == "" {
		videoModel = defaultXAIVideosModel
	}
	if rejectUnsupportedVideosModel(c, videoModel) {
		return
	}

	xaiReq, meta, err := buildXAIVideosCreateRequest(rawJSON, videoModel)
	if err != nil {
		writeVideosFailedError(c, http.StatusBadRequest, responseVideosModel(videoModel), "invalid_request_error", fmt.Sprintf("Invalid request: %v", err))
		return
	}

	h.collectXAIVideosCreate(c, xaiReq, meta)
}

func (h *OpenAIAPIHandler) XAIVideosGenerations(c *gin.Context) {
	h.handleXAIVideosNativePost(c)
}

func (h *OpenAIAPIHandler) XAIVideosEdits(c *gin.Context) {
	h.handleXAIVideosNativePost(c)
}

func (h *OpenAIAPIHandler) XAIVideosExtensions(c *gin.Context) {
	h.handleXAIVideosNativePost(c)
}

func (h *OpenAIAPIHandler) handleXAIVideosNativePost(c *gin.Context) {
	rawJSON, err := readXAIVideosNativeRequest(c)
	if err != nil {
		c.JSON(clienterror.HTTPStatusFromErrorOr(err, http.StatusBadRequest), handlers.ErrorResponse{
			Error: handlers.ErrorDetail{
				Message: fmt.Sprintf("Invalid request: %v", err),
				Type:    "invalid_request_error",
			},
		})
		return
	}

	videoModel := strings.Clone(strings.TrimSpace(ojson.GetBytesNoCopy(rawJSON, "model").String()))
	if videoModel == "" {
		videoModel = defaultXAIVideosModel
	}
	if c.FullPath() == videosPath && videoModel == registry.MetaVideoModelID {
		h.createMetaVideo(c, rawJSON)
		return
	}
	if rejectUnsupportedNativeVideosModel(c, videoModel) {
		return
	}

	routingModel := routingXAIVideosModel(videoModel)
	doc := ojson.NewDoc(rawJSON)
	_ = doc.Set("model", canonicalXAIVideosModel(videoModel))
	h.collectXAIVideosNative(c, doc.Bytes(), routingModel)
}

func (h *OpenAIAPIHandler) XAIVideosRetrieve(c *gin.Context) {
	requestID := strings.TrimSpace(c.Param("request_id"))
	if requestID == "" {
		requestID = strings.TrimSpace(c.Param("video_id"))
	}
	if requestID == "" {
		c.JSON(http.StatusBadRequest, handlers.ErrorResponse{
			Error: handlers.ErrorDetail{
				Message: "Invalid request: request_id is required",
				Type:    "invalid_request_error",
			},
		})
		return
	}

	if h.serveMetaVideo(c, requestID, false) {
		return
	}
	h.collectVideosRetrieve(c, requestID, false)
}

func (h *OpenAIAPIHandler) VideosRetrieve(c *gin.Context) {
	videoID := strings.TrimSpace(c.Param("video_id"))
	if videoID == "" {
		c.JSON(http.StatusBadRequest, handlers.ErrorResponse{
			Error: handlers.ErrorDetail{
				Message: "Invalid request: video_id is required",
				Type:    "invalid_request_error",
			},
		})
		return
	}
	h.collectVideosRetrieve(c, videoID, true)
}

func (h *OpenAIAPIHandler) collectVideosRetrieve(c *gin.Context, videoID string, openAIFormat bool) {
	c.Header("Content-Type", "application/json")
	cliCtx, cliCancel := h.GetContextWithCancel(h, c, context.Background())
	stopKeepAlive := h.StartNonStreamingKeepAlive(c, cliCtx)
	resp, upstreamHeaders, executionModel, errMsg := h.executeVideoRetrieve(cliCtx, videoID)
	stopKeepAlive()
	if errMsg != nil {
		h.WriteErrorResponse(c, errMsg)
		if errMsg.Error != nil {
			cliCancel(errMsg.Error)
		} else {
			cliCancel(nil)
		}
		return
	}

	out := resp
	if openAIFormat {
		var err error
		out, err = buildVideosRetrieveAPIResponseFromXAI(videoID, resp, executionModel)
		if err != nil {
			h.WriteErrorResponse(c, &interfaces.ErrorMessage{StatusCode: http.StatusBadGateway, Error: err})
			cliCancel(err)
			return
		}
	}
	handlers.WriteUpstreamHeaders(c.Writer.Header(), upstreamHeaders)
	_, _ = c.Writer.Write(out)
	cliCancel(nil)
}

func (h *OpenAIAPIHandler) VideosContent(c *gin.Context) {
	videoID := strings.TrimSpace(c.Param("video_id"))
	if videoID == "" {
		c.JSON(http.StatusBadRequest, handlers.ErrorResponse{
			Error: handlers.ErrorDetail{
				Message: "Invalid request: video_id is required",
				Type:    "invalid_request_error",
			},
		})
		return
	}

	variant := strings.TrimSpace(c.Query("variant"))
	if variant == "" {
		variant = "video"
	}
	if variant != "video" {
		c.JSON(http.StatusBadRequest, handlers.ErrorResponse{
			Error: handlers.ErrorDetail{
				Message: fmt.Sprintf("Invalid request: variant %q is not available for xAI video downloads", variant),
				Type:    "invalid_request_error",
			},
		})
		return
	}

	cliCtx, cliCancel := h.GetContextWithCancel(h, c, context.Background())
	stopKeepAlive := h.StartNonStreamingKeepAlive(c, cliCtx)
	resp, _, _, errMsg := h.executeVideoRetrieve(cliCtx, videoID)
	stopKeepAlive()
	if errMsg != nil {
		h.WriteErrorResponse(c, errMsg)
		if errMsg.Error != nil {
			cliCancel(errMsg.Error)
		} else {
			cliCancel(nil)
		}
		return
	}

	contentURL, err := xaiVideoContentURLFromPayload(resp)
	if err != nil {
		errMsg := &interfaces.ErrorMessage{StatusCode: http.StatusBadGateway, Error: err}
		h.WriteErrorResponse(c, errMsg)
		cliCancel(err)
		return
	}

	if errDownload := h.writeVideoContentFromURL(c, contentURL); errDownload != nil {
		cliCancel(errDownload)
		return
	}
	cliCancel(nil)
}

func (h *OpenAIAPIHandler) writeVideoContentFromURL(c *gin.Context, contentURL string) error {
	req, err := http.NewRequestWithContext(c.Request.Context(), http.MethodGet, contentURL, nil)
	if err != nil {
		errMsg := &interfaces.ErrorMessage{
			StatusCode: clienterror.HTTPStatusFromErrorOr(err, http.StatusBadGateway),
			Error:      err,
		}
		h.WriteErrorResponse(c, errMsg)
		return err
	}

	httpClient := h.videoContentHTTPClient(c)
	resp, err := httpClient.Do(req)
	if err != nil {
		errMsg := &interfaces.ErrorMessage{
			StatusCode: clienterror.HTTPStatusFromErrorOr(err, http.StatusBadGateway),
			Error:      err,
		}
		h.WriteErrorResponse(c, errMsg)
		return err
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.Errorf("video content body close error: %v", errClose)
		}
	}()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(resp.Body)
		errDownloadStatus := fmt.Errorf("video content download failed: %s", strings.TrimSpace(string(body)))
		if strings.TrimSpace(string(body)) == "" {
			errDownloadStatus = fmt.Errorf("video content download failed: %s", resp.Status)
		}
		errMsg := &interfaces.ErrorMessage{StatusCode: resp.StatusCode, Error: errDownloadStatus}
		h.WriteErrorResponse(c, errMsg)
		return errDownloadStatus
	}

	copyVideoContentHeaders(c.Writer.Header(), resp.Header)
	if c.Writer.Header().Get("Content-Type") == "" {
		c.Writer.Header().Set("Content-Type", "application/octet-stream")
	}
	c.Status(resp.StatusCode)
	_, err = io.Copy(c.Writer, resp.Body)
	return err
}

func (h *OpenAIAPIHandler) videoContentHTTPClient(c *gin.Context) *http.Client {
	ctx := context.Background()
	if c != nil && c.Request != nil {
		ctx = c.Request.Context()
	}
	var cfg *config.Config
	if h != nil {
		if sdkCfg := h.CurrentConfig(); sdkCfg != nil {
			cfg = &config.Config{SDKConfig: *sdkCfg}
		}
	}
	return helps.NewProxyAwareHTTPClient(ctx, cfg, h.videoContentDownloadAuth(c), 0)
}

func (h *OpenAIAPIHandler) videoContentDownloadAuth(c *gin.Context) *coreauth.Auth {
	if h == nil || h.BaseAPIHandler == nil || h.AuthManager == nil || c == nil {
		return nil
	}
	videoID := strings.TrimSpace(c.Param("video_id"))
	if videoID == "" {
		return nil
	}
	authID, ok := videoAuthBindings.get(videoID)
	if !ok {
		return nil
	}
	auth, ok := h.AuthManager.GetByID(authID)
	if !ok {
		return nil
	}
	return auth
}

func copyVideoContentHeaders(dst http.Header, src http.Header) {
	for _, key := range []string{"Content-Type", "Content-Length", "Content-Disposition", "Cache-Control", "ETag", "Last-Modified"} {
		if value := src.Get(key); value != "" {
			dst.Set(key, value)
		}
	}
}

func (h *OpenAIAPIHandler) collectXAIVideosNative(c *gin.Context, rawJSON []byte, executionModel string) {
	c.Header("Content-Type", "application/json")

	cliCtx, cliCancel := h.GetContextWithCancel(h, c, context.Background())
	selectedAuthID := ""
	cliCtx = handlers.WithSelectedAuthIDCallback(cliCtx, func(authID string) {
		selectedAuthID = authID
	})
	stopKeepAlive := h.StartNonStreamingKeepAlive(c, cliCtx)
	resp, upstreamHeaders, errMsg := h.ExecuteWithAuthManager(cliCtx, xaiVideosHandlerType, executionModel, rawJSON, "")
	stopKeepAlive()
	if errMsg != nil {
		h.WriteErrorResponse(c, errMsg)
		if errMsg.Error != nil {
			cliCancel(errMsg.Error)
		} else {
			cliCancel(nil)
		}
		return
	}

	h.bindVideoAuthID(cliCtx, videoIDFromPayload(resp), selectedAuthID, executionModel)
	handlers.WriteUpstreamHeaders(c.Writer.Header(), upstreamHeaders)
	_, _ = c.Writer.Write(resp)
	cliCancel(nil)
}

func (h *OpenAIAPIHandler) collectXAIVideosCreate(c *gin.Context, xaiReq []byte, meta xaiVideoCreateMetadata) {
	c.Header("Content-Type", "application/json")

	cliCtx, cliCancel := h.GetContextWithCancel(h, c, context.Background())
	selectedAuthID := ""
	cliCtx = handlers.WithSelectedAuthIDCallback(cliCtx, func(authID string) {
		selectedAuthID = authID
	})
	routingModel := strings.TrimSpace(meta.RoutingModel)
	if routingModel == "" {
		routingModel = routingXAIVideosModel(meta.Model)
	}
	stopKeepAlive := h.StartNonStreamingKeepAlive(c, cliCtx)
	resp, upstreamHeaders, errMsg := h.ExecuteWithAuthManager(cliCtx, xaiVideosHandlerType, routingModel, xaiReq, "")
	stopKeepAlive()
	if errMsg != nil {
		h.WriteErrorResponse(c, errMsg)
		if errMsg.Error != nil {
			cliCancel(errMsg.Error)
		} else {
			cliCancel(nil)
		}
		return
	}

	out, err := buildVideosCreateAPIResponseFromXAI(resp, meta)
	if err != nil {
		errMsg := &interfaces.ErrorMessage{StatusCode: http.StatusBadGateway, Error: err}
		h.WriteErrorResponse(c, errMsg)
		cliCancel(err)
		return
	}

	h.bindVideoAuthID(cliCtx, videoIDFromPayload(out), selectedAuthID, routingModel)
	handlers.WriteUpstreamHeaders(c.Writer.Header(), upstreamHeaders)
	_, _ = c.Writer.Write(out)
	cliCancel(nil)
}
