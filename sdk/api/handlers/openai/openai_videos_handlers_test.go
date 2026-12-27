package openai

import (
	"bytes"
	"context"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/kvstore"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	apihandlers "github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

func performVideosEndpointRequest(t *testing.T, method string, endpointPath string, contentType string, body io.Reader, handler gin.HandlerFunc) *httptest.ResponseRecorder {
	t.Helper()

	gin.SetMode(gin.TestMode)
	router := gin.New()
	switch method {
	case http.MethodGet:
		router.GET(endpointPath, handler)
	default:
		router.POST(endpointPath, handler)
	}

	req := httptest.NewRequest(method, endpointPath, body)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp := httptest.NewRecorder()
	router.ServeHTTP(resp, req)
	return resp
}

func performVideosRouteRequest(t *testing.T, method string, routePath string, requestPath string, contentType string, body io.Reader, handler gin.HandlerFunc) *httptest.ResponseRecorder {
	t.Helper()

	gin.SetMode(gin.TestMode)
	router := gin.New()
	switch method {
	case http.MethodGet:
		router.GET(routePath, handler)
	default:
		router.POST(routePath, handler)
	}

	req := httptest.NewRequest(method, requestPath, body)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp := httptest.NewRecorder()
	router.ServeHTTP(resp, req)
	return resp
}

type videoAuthCaptureExecutor struct {
	mu                 sync.Mutex
	requestID          string
	contentURL         string
	authIDs            []string
	models             []string
	payloadModels      []string
	payloadResolutions []string
}

func (e *videoAuthCaptureExecutor) Identifier() string { return "xai" }

func (e *videoAuthCaptureExecutor) Execute(_ context.Context, auth *coreauth.Auth, req coreexecutor.Request, _ coreexecutor.Options) (coreexecutor.Response, error) {
	authID := ""
	if auth != nil {
		authID = auth.ID
	}
	e.mu.Lock()
	e.authIDs = append(e.authIDs, authID)
	e.models = append(e.models, req.Model)
	e.payloadModels = append(e.payloadModels, strings.TrimSpace(ojson.GetBytesNoCopy(req.Payload, "model").String()))
	e.payloadResolutions = append(e.payloadResolutions, ojson.GetBytesNoCopy(req.Payload, "resolution").String())
	e.mu.Unlock()

	requestID := strings.TrimSpace(ojson.GetBytesNoCopy(req.Payload, "request_id").String())
	if requestID == "" {
		requestID = e.requestID
	}
	contentURL := strings.TrimSpace(e.contentURL)
	if contentURL == "" {
		contentURL = "https://vidgen.x.ai/video.mp4"
	}
	payload := []byte(`{"request_id":` + strconv.Quote(requestID) + `,"status":"completed","progress":100,"video":{"url":` + strconv.Quote(contentURL) + `,"duration":4}}`)
	return coreexecutor.Response{Payload: payload}, nil
}

func (e *videoAuthCaptureExecutor) ExecuteStream(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (*coreexecutor.StreamResult, error) {
	return nil, &coreauth.Error{Code: "not_implemented", Message: "ExecuteStream not implemented"}
}

func (e *videoAuthCaptureExecutor) Refresh(_ context.Context, auth *coreauth.Auth) (*coreauth.Auth, error) {
	return auth, nil
}

func (e *videoAuthCaptureExecutor) CountTokens(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (coreexecutor.Response, error) {
	return coreexecutor.Response{}, &coreauth.Error{Code: "not_implemented", Message: "CountTokens not implemented"}
}

func (e *videoAuthCaptureExecutor) HttpRequest(context.Context, *coreauth.Auth, *http.Request) (*http.Response, error) {
	return nil, &coreauth.Error{Code: "not_implemented", Message: "HttpRequest not implemented"}
}

func (e *videoAuthCaptureExecutor) AuthIDs() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]string, len(e.authIDs))
	copy(out, e.authIDs)
	return out
}

func (e *videoAuthCaptureExecutor) Models() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]string, len(e.models))
	copy(out, e.models)
	return out
}

func (e *videoAuthCaptureExecutor) PayloadModels() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]string, len(e.payloadModels))
	copy(out, e.payloadModels)
	return out
}

func resetVideoAuthBindingsForTest(t *testing.T) {
	t.Helper()
	previous := videoAuthBindings
	videoAuthBindings = newVideoAuthBindingStore()
	t.Cleanup(func() {
		videoAuthBindings = previous
	})
}

func newVideoAuthBindingTestHandler(t *testing.T, executor *videoAuthCaptureExecutor) *OpenAIAPIHandler {
	t.Helper()

	manager := coreauth.NewManager(nil, &coreauth.RoundRobinSelector{}, nil)
	manager.RegisterExecutor(executor)

	authIDs := []string{executor.requestID + "-auth-a", executor.requestID + "-auth-b"}
	for _, authID := range authIDs {
		auth := &coreauth.Auth{
			ID:       authID,
			Provider: "xai",
			Status:   coreauth.StatusActive,
		}
		if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
			t.Fatalf("manager.Register(%s): %v", authID, errRegister)
		}
		registry.GetGlobalRegistry().RegisterClient(authID, auth.Provider, []*registry.ModelInfo{{ID: defaultXAIVideosModel}, {ID: xaiVideos15Model}})
		manager.RefreshSchedulerEntry(authID)
	}
	t.Cleanup(func() {
		for _, authID := range authIDs {
			registry.GetGlobalRegistry().UnregisterClient(authID)
		}
	})

	base := apihandlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, manager)
	return NewOpenAIAPIHandler(base)
}

func TestVideosModelValidationAllowsXAIVideoModel(t *testing.T) {
	for _, model := range []string{
		"grok-imagine-video",
		"xai/grok-imagine-video",
		"x-ai/grok-imagine-video",
		"grok/grok-imagine-video",
		"grok-imagine-video-1.5",
		"xai/grok-imagine-video-1.5",
		"x-ai/grok-imagine-video-1.5",
		"grok/grok-imagine-video-1.5",
		"grok-imagine-video-1.5-preview",
		"xai/grok-imagine-video-1.5-preview",
		"x-ai/grok-imagine-video-1.5-preview",
		"grok/grok-imagine-video-1.5-preview",
		"grok-imagine-video-1.5-lite",
		"xai/grok-imagine-video-1.5-lite",
		"x-ai/grok-imagine-video-1.5-lite",
		"grok/grok-imagine-video-1.5-lite",
	} {
		if !isSupportedVideosModel(model) {
			t.Fatalf("expected %s to be supported", model)
		}
	}
	if !isSupportedVideosModel("sora-2") {
		t.Fatal("expected sora-2 to be supported by the OpenAI video wrapper")
	}
	if isXAIVideosModel("sora-2") {
		t.Fatal("expected sora-2 not to be treated as a native xAI video model")
	}
	if isSupportedVideosModel("codex/grok-imagine-video") {
		t.Fatal("expected codex/grok-imagine-video to be rejected")
	}
	if isSupportedVideosModel("codex/grok-imagine-video-1.5") {
		t.Fatal("expected codex/grok-imagine-video-1.5 to be rejected")
	}
	if isSupportedVideosModel("codex/grok-imagine-video-1.5-preview") {
		t.Fatal("expected codex/grok-imagine-video-1.5-preview to be rejected")
	}
	if isSupportedVideosModel("codex/grok-imagine-video-1.5-lite") {
		t.Fatal("expected codex/grok-imagine-video-1.5-lite to be rejected")
	}
}

func TestBuildXAIVideosCreateRequestMapsSoraModelToXAIBackend(t *testing.T) {
	rawJSON := []byte(`{"model":"sora-2","prompt":"a cat playing piano","seconds":"8"}`)

	req, meta, err := buildXAIVideosCreateRequest(rawJSON, "sora-2")
	if err != nil {
		t.Fatalf("buildXAIVideosCreateRequest() error = %v", err)
	}

	if got := ojson.GetBytesNoCopy(req, "model").String(); got != defaultXAIVideosModel {
		t.Fatalf("upstream model = %q, want %s", got, defaultXAIVideosModel)
	}
	if meta.Model != defaultXAIVideosModel {
		t.Fatalf("response model = %q, want %s", meta.Model, defaultXAIVideosModel)
	}
}

func TestBuildXAIVideosCreateRequest(t *testing.T) {
	rawJSON := []byte(`{"model":"xai/grok-imagine-video","prompt":"a cat playing piano","seconds":"8","size":"1280x720","input_reference":{"image_url":"https://example.com/cat.png"}}`)

	req, meta, err := buildXAIVideosCreateRequest(rawJSON, "xai/grok-imagine-video")
	if err != nil {
		t.Fatalf("buildXAIVideosCreateRequest() error = %v", err)
	}

	if got := ojson.GetBytesNoCopy(req, "model").String(); got != defaultXAIVideosModel {
		t.Fatalf("model = %q, want %s", got, defaultXAIVideosModel)
	}
	if got := ojson.GetBytesNoCopy(req, "prompt").String(); got != "a cat playing piano" {
		t.Fatalf("prompt = %q", got)
	}
	if got := ojson.GetBytesNoCopy(req, "duration").Int(); got != 8 {
		t.Fatalf("duration = %d, want 8", got)
	}
	if got := ojson.GetBytesNoCopy(req, "aspect_ratio").String(); got != "16:9" {
		t.Fatalf("aspect_ratio = %q, want 16:9", got)
	}
	if got := ojson.GetBytesNoCopy(req, "resolution").String(); got != "720p" {
		t.Fatalf("resolution = %q, want 720p", got)
	}
	if got := ojson.GetBytesNoCopy(req, "image.url").String(); got != "https://example.com/cat.png" {
		t.Fatalf("image.url = %q", got)
	}
	if meta.Seconds != "8" || meta.Size != "1280x720" || meta.Prompt != "a cat playing piano" {
		t.Fatalf("unexpected meta: %+v", meta)
	}
}

func TestBuildXAIVideosCreateRequestAllowsVideo15Model(t *testing.T) {
	rawJSON := []byte(`{"model":"xai/grok-imagine-video-1.5","prompt":"a cat playing piano","seconds":"8"}`)

	req, meta, err := buildXAIVideosCreateRequest(rawJSON, "xai/grok-imagine-video-1.5")
	if err != nil {
		t.Fatalf("buildXAIVideosCreateRequest() error = %v", err)
	}

	if got := ojson.GetBytesNoCopy(req, "model").String(); got != xaiVideos15Model {
		t.Fatalf("model = %q, want %s", got, xaiVideos15Model)
	}
	if meta.Model != xaiVideos15Model {
		t.Fatalf("meta model = %q, want %s", meta.Model, xaiVideos15Model)
	}
	if meta.RoutingModel != xaiVideos15Model {
		t.Fatalf("routing model = %q, want %s", meta.RoutingModel, xaiVideos15Model)
	}
}

func TestBuildXAIVideosCreateRequestNormalizesVideo15PreviewAlias(t *testing.T) {
	rawJSON := []byte(`{"model":"xai/grok-imagine-video-1.5-preview","prompt":"a cat playing piano","seconds":"8"}`)

	req, meta, err := buildXAIVideosCreateRequest(rawJSON, "xai/grok-imagine-video-1.5-preview")
	if err != nil {
		t.Fatalf("buildXAIVideosCreateRequest() error = %v", err)
	}

	if got := ojson.GetBytesNoCopy(req, "model").String(); got != xaiVideos15Model {
		t.Fatalf("model = %q, want %s", got, xaiVideos15Model)
	}
	if meta.Model != xaiVideos15Model {
		t.Fatalf("meta model = %q, want %s", meta.Model, xaiVideos15Model)
	}
	if meta.RoutingModel != xaiVideos15PreviewAlias {
		t.Fatalf("routing model = %q, want %s", meta.RoutingModel, xaiVideos15PreviewAlias)
	}
}

func TestBuildXAIVideosCreateRequestAllowsCustomSeconds(t *testing.T) {
	rawJSON := []byte(`{"model":"grok-imagine-video","prompt":"a cat playing piano","seconds":"6"}`)

	req, meta, err := buildXAIVideosCreateRequest(rawJSON, "grok-imagine-video")
	if err != nil {
		t.Fatalf("buildXAIVideosCreateRequest() error = %v", err)
	}

	if got := ojson.GetBytesNoCopy(req, "duration").Int(); got != 6 {
		t.Fatalf("duration = %d, want 6", got)
	}
	if meta.Seconds != "6" {
		t.Fatalf("meta seconds = %q, want 6", meta.Seconds)
	}
}

func TestBuildXAIVideosCreateRequestPreservesMultiReferenceSeconds(t *testing.T) {
	tests := []struct {
		seconds  string
		duration int64
	}{
		{seconds: "1", duration: 1},
		{seconds: "6", duration: 6},
		{seconds: "10", duration: 10},
		{seconds: "11", duration: 11},
		{seconds: "15", duration: 15},
	}

	for _, tt := range tests {
		t.Run("seconds_"+tt.seconds, func(t *testing.T) {
			rawJSON := []byte(`{"prompt":"animate","seconds":"` + tt.seconds + `","reference_images":["https://example.com/first.png","https://example.com/second.png"]}`)

			req, meta, err := buildXAIVideosCreateRequest(rawJSON, defaultXAIVideosModel)
			if err != nil {
				t.Fatalf("buildXAIVideosCreateRequest() error = %v", err)
			}

			if got := ojson.GetBytesNoCopy(req, "duration").Int(); got != tt.duration {
				t.Fatalf("duration = %d, want %d", got, tt.duration)
			}
			if meta.Seconds != tt.seconds {
				t.Fatalf("meta seconds = %q, want %q", meta.Seconds, tt.seconds)
			}
			if got := ojson.GetBytesNoCopy(req, "reference_images.#").Int(); got != 2 {
				t.Fatalf("reference image count = %d, want 2", got)
			}
		})
	}
}

func TestBuildXAIVideosCreateRequestRejectsFileIDReference(t *testing.T) {
	rawJSON := []byte(`{"prompt":"animate","input_reference":{"file_id":"file_123"}}`)

	_, _, err := buildXAIVideosCreateRequest(rawJSON, defaultXAIVideosModel)
	if err == nil || !strings.Contains(err.Error(), "input_reference.file_id is not supported") {
		t.Fatalf("error = %v, want unsupported file_id error", err)
	}
}

func TestBuildVideosCreateAPIResponseFromXAI(t *testing.T) {
	meta := xaiVideoCreateMetadata{
		Model:     defaultXAIVideosModel,
		Prompt:    "animate",
		Seconds:   "4",
		Size:      "720x1280",
		CreatedAt: 123,
	}
	out, err := buildVideosCreateAPIResponseFromXAI([]byte(`{"request_id":"vid_123"}`), meta)
	if err != nil {
		t.Fatalf("buildVideosCreateAPIResponseFromXAI() error = %v", err)
	}

	if got := ojson.GetBytesNoCopy(out, "id").String(); got != "vid_123" {
		t.Fatalf("id = %q, want vid_123", got)
	}
	if got := ojson.GetBytesNoCopy(out, "object").String(); got != "video" {
		t.Fatalf("object = %q, want video", got)
	}
	if got := ojson.GetBytesNoCopy(out, "status").String(); got != "queued" {
		t.Fatalf("status = %q, want queued", got)
	}
	if got := ojson.GetBytesNoCopy(out, "created_at").Int(); got != 123 {
		t.Fatalf("created_at = %d, want 123", got)
	}
}

func TestBuildVideosRetrieveAPIResponseFromXAI(t *testing.T) {
	payload := []byte(`{"object":"video","id":"91989464-273f-95df-8197-703b4fefd40e","model":"grok-imagine-video","status":"completed","progress":100,"seconds":"4","video":{"url":"https://vidgen.x.ai/xai-vidgen-bucket/xai-video-08609066-e7e9-43ba-bd8d-bd29cb6221d9.mp4","duration":4,"respect_moderation":true},"usage":{"cost_in_usd_ticks":2800000000}}`)

	out, err := buildVideosRetrieveAPIResponseFromXAI("91989464-273f-95df-8197-703b4fefd40e", payload, defaultOpenAIVideosModel)
	if err != nil {
		t.Fatalf("buildVideosRetrieveAPIResponseFromXAI() error = %v", err)
	}

	if got := ojson.GetBytesNoCopy(out, "id").String(); got != "91989464-273f-95df-8197-703b4fefd40e" {
		t.Fatalf("id = %q", got)
	}
	if got := ojson.GetBytesNoCopy(out, "object").String(); got != "video" {
		t.Fatalf("object = %q, want video", got)
	}
	if got := ojson.GetBytesNoCopy(out, "model").String(); got != defaultXAIVideosModel {
		t.Fatalf("model = %q, want %s", got, defaultXAIVideosModel)
	}
	if got := ojson.GetBytesNoCopy(out, "status").String(); got != "completed" {
		t.Fatalf("status = %q, want completed", got)
	}
	if got := ojson.GetBytesNoCopy(out, "progress").Int(); got != 100 {
		t.Fatalf("progress = %d, want 100", got)
	}
	if got := ojson.GetBytesNoCopy(out, "seconds").String(); got != "4" {
		t.Fatalf("seconds = %q, want 4", got)
	}
	if got := ojson.GetBytesNoCopy(out, "video_url").String(); got != "https://vidgen.x.ai/xai-vidgen-bucket/xai-video-08609066-e7e9-43ba-bd8d-bd29cb6221d9.mp4" {
		t.Fatalf("video_url = %q", got)
	}
	if ojson.GetBytesNoCopy(out, "video").Exists() {
		t.Fatalf("video field must not be exposed in OpenAI retrieve response: %s", string(out))
	}
	if ojson.GetBytesNoCopy(out, "usage").Exists() {
		t.Fatalf("usage field must not be exposed in OpenAI retrieve response: %s", string(out))
	}
}

func TestBuildVideosRetrieveAPIResponseFromXAINormalizesTopLevelError(t *testing.T) {
	payload := []byte(`{"code":"invalid-argument","error":"1080p video resolution is not available for your team."}`)

	out, err := buildVideosRetrieveAPIResponseFromXAI("video_123", payload, defaultOpenAIVideosModel)
	if err != nil {
		t.Fatalf("buildVideosRetrieveAPIResponseFromXAI() error = %v", err)
	}

	if got := ojson.GetBytesNoCopy(out, "status").String(); got != "failed" {
		t.Fatalf("status = %q, want failed", got)
	}
	if got := ojson.GetBytesNoCopy(out, "progress").Int(); got != 0 {
		t.Fatalf("progress = %d, want 0", got)
	}
	if got := ojson.GetBytesNoCopy(out, "error.code").String(); got != "invalid-argument" {
		t.Fatalf("error.code = %q, want invalid-argument", got)
	}
	if got := ojson.GetBytesNoCopy(out, "error.message").String(); got != "1080p video resolution is not available for your team." {
		t.Fatalf("error.message = %q", got)
	}
}

func TestBuildVideosRetrieveAPIResponseFromXAINormalizesNestedError(t *testing.T) {
	payload := []byte(`{"status":"failed","error":{"message":"The request was rejected by the safety system.","type":"invalid_request_error","code":"content_policy_violation"}}`)

	out, err := buildVideosRetrieveAPIResponseFromXAI("video_123", payload, defaultOpenAIVideosModel)
	if err != nil {
		t.Fatalf("buildVideosRetrieveAPIResponseFromXAI() error = %v", err)
	}

	if got := ojson.GetBytesNoCopy(out, "error.code").String(); got != "content_policy_violation" {
		t.Fatalf("error.code = %q, want content_policy_violation", got)
	}
	if got := ojson.GetBytesNoCopy(out, "error.message").String(); got != "The request was rejected by the safety system." {
		t.Fatalf("error.message = %q", got)
	}
	if ojson.GetBytesNoCopy(out, "error.type").Exists() {
		t.Fatalf("error.type must not be present: %s", string(out))
	}
}

func TestXAIVideoContentURLFromPayload(t *testing.T) {
	payload := []byte(`{"status":"done","video":{"url":"https://vidgen.x.ai/video.mp4","duration":6}}`)

	got, err := xaiVideoContentURLFromPayload(payload)
	if err != nil {
		t.Fatalf("xaiVideoContentURLFromPayload() error = %v", err)
	}
	if got != "https://vidgen.x.ai/video.mp4" {
		t.Fatalf("url = %q, want https://vidgen.x.ai/video.mp4", got)
	}
}

func TestWriteVideoContentFromURL(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "video/mp4")
		w.Header().Set("Content-Disposition", `attachment; filename="video.mp4"`)
		_, _ = w.Write([]byte("video-bytes"))
	}))
	defer upstream.Close()

	gin.SetMode(gin.TestMode)
	resp := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(resp)
	ctx.Request = httptest.NewRequest(http.MethodGet, "/openai/v1/videos/video_123/content", nil)

	base := apihandlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, nil)
	handler := NewOpenAIAPIHandler(base)
	if err := handler.writeVideoContentFromURL(ctx, upstream.URL+"/video.mp4"); err != nil {
		t.Fatalf("writeVideoContentFromURL() error = %v", err)
	}

	if resp.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d body=%s", resp.Code, http.StatusOK, resp.Body.String())
	}
	if got := resp.Header().Get("Content-Type"); got != "video/mp4" {
		t.Fatalf("Content-Type = %q, want video/mp4", got)
	}
	if got := resp.Header().Get("Content-Disposition"); got != `attachment; filename="video.mp4"` {
		t.Fatalf("Content-Disposition = %q", got)
	}
	if got := resp.Body.String(); got != "video-bytes" {
		t.Fatalf("body = %q, want video-bytes", got)
	}
}

func TestWriteVideoContentFromURLUsesPinnedAuthProxy(t *testing.T) {
	resetVideoAuthBindingsForTest(t)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "video/mp4")
		_, _ = w.Write([]byte("video-bytes"))
	}))
	defer upstream.Close()

	manager := coreauth.NewManager(nil, &coreauth.RoundRobinSelector{}, nil)
	authID := "video-content-auth"
	auth := &coreauth.Auth{
		ID:       authID,
		Provider: "xai",
		Status:   coreauth.StatusActive,
		ProxyURL: "direct",
	}
	if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
		t.Fatalf("manager.Register() error = %v", errRegister)
	}

	base := apihandlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{ProxyURL: "http://global-proxy.example.com:8080"}, manager)
	handler := NewOpenAIAPIHandler(base)
	videoAuthBindings.set("video_123", authID, time.Hour)

	gin.SetMode(gin.TestMode)
	resp := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(resp)
	ctx.Params = gin.Params{{Key: "video_id", Value: "video_123"}}
	ctx.Request = httptest.NewRequest(http.MethodGet, "/openai/v1/videos/video_123/content", nil)

	if err := handler.writeVideoContentFromURL(ctx, upstream.URL+"/video.mp4"); err != nil {
		t.Fatalf("writeVideoContentFromURL() error = %v", err)
	}

	client := handler.videoContentHTTPClient(ctx)
	transport, ok := client.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("transport type = %T, want *http.Transport", client.Transport)
	}
	if transport.Proxy != nil {
		t.Fatal("expected pinned auth direct proxy to bypass global proxy")
	}
	if resp.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d body=%s", resp.Code, http.StatusOK, resp.Body.String())
	}
}

func TestWriteVideoContentFromURLFallsBackToGlobalProxy(t *testing.T) {
	resetVideoAuthBindingsForTest(t)

	base := apihandlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{ProxyURL: "http://global-proxy.example.com:8080"}, nil)
	handler := NewOpenAIAPIHandler(base)

	gin.SetMode(gin.TestMode)
	resp := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(resp)
	ctx.Params = gin.Params{{Key: "video_id", Value: "video_456"}}
	ctx.Request = httptest.NewRequest(http.MethodGet, "/openai/v1/videos/video_456/content", nil)

	client := handler.videoContentHTTPClient(ctx)
	transport, ok := client.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("transport type = %T, want *http.Transport", client.Transport)
	}

	req, errRequest := http.NewRequest(http.MethodGet, "https://example.com/video.mp4", nil)
	if errRequest != nil {
		t.Fatalf("http.NewRequest() error = %v", errRequest)
	}
	proxyURL, errProxy := transport.Proxy(req)
	if errProxy != nil {
		t.Fatalf("transport.Proxy() error = %v", errProxy)
	}
	if proxyURL == nil || proxyURL.String() != "http://global-proxy.example.com:8080" {
		t.Fatalf("proxy URL = %v, want http://global-proxy.example.com:8080", proxyURL)
	}
}

func TestVideosContentUsesSelectedAuthProxyForDownload(t *testing.T) {
	resetVideoAuthBindingsForTest(t)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "video/mp4")
		_, _ = w.Write([]byte("video-bytes"))
	}))
	defer upstream.Close()

	var proxyMu sync.Mutex
	proxyHits := 0
	globalProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		proxyMu.Lock()
		proxyHits++
		proxyMu.Unlock()
		http.Error(w, "unexpected proxy", http.StatusBadGateway)
	}))
	defer globalProxy.Close()

	videoID := "video-content-selected"
	authID := "video-content-selected-auth"
	executor := &videoAuthCaptureExecutor{
		requestID:  videoID,
		contentURL: upstream.URL + "/video.mp4",
	}
	manager := coreauth.NewManager(nil, &coreauth.RoundRobinSelector{}, nil)
	manager.RegisterExecutor(executor)
	auth := &coreauth.Auth{
		ID:       authID,
		Provider: "xai",
		Status:   coreauth.StatusActive,
		ProxyURL: "direct",
	}
	if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
		t.Fatalf("manager.Register() error = %v", errRegister)
	}
	registry.GetGlobalRegistry().RegisterClient(authID, auth.Provider, []*registry.ModelInfo{{ID: defaultXAIVideosModel}})
	t.Cleanup(func() {
		registry.GetGlobalRegistry().UnregisterClient(authID)
	})

	base := apihandlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{ProxyURL: globalProxy.URL}, manager)
	handler := NewOpenAIAPIHandler(base)

	resp := performVideosRouteRequest(t, http.MethodGet, openAIVideosPath+"/:video_id/content", openAIVideosPath+"/"+videoID+"/content", "", nil, handler.VideosContent)
	if resp.Code != http.StatusOK {
		t.Fatalf("content status = %d, want %d: %s", resp.Code, http.StatusOK, resp.Body.String())
	}
	if got := resp.Body.String(); got != "video-bytes" {
		t.Fatalf("content body = %q, want video-bytes", got)
	}
	authIDs := executor.AuthIDs()
	if len(authIDs) != 1 || authIDs[0] != authID {
		t.Fatalf("authIDs = %v, want [%s]", authIDs, authID)
	}
	if boundAuthID, ok := videoAuthBindings.get(videoID); !ok || boundAuthID != authID {
		t.Fatalf("bound auth = %q ok=%v, want %s", boundAuthID, ok, authID)
	}
	proxyMu.Lock()
	gotProxyHits := proxyHits
	proxyMu.Unlock()
	if gotProxyHits != 0 {
		t.Fatalf("global proxy hits = %d, want 0", gotProxyHits)
	}
}

func TestVideosCreateRejectsUnsupportedModel(t *testing.T) {
	handler := &OpenAIAPIHandler{}
	body := strings.NewReader(`{"model":"not-a-video-model","prompt":"make a video"}`)

	resp := performVideosEndpointRequest(t, http.MethodPost, openAIVideosPath, "application/json", body, handler.VideosCreate)

	if resp.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d: %s", resp.Code, http.StatusBadRequest, resp.Body.String())
	}
	if got := ojson.GetBytesNoCopy(resp.Body.Bytes(), "object").String(); got != "video" {
		t.Fatalf("object = %q, want video", got)
	}
	if got := ojson.GetBytesNoCopy(resp.Body.Bytes(), "model").String(); got != "not-a-video-model" {
		t.Fatalf("model = %q, want not-a-video-model", got)
	}
	if got := ojson.GetBytesNoCopy(resp.Body.Bytes(), "status").String(); got != "failed" {
		t.Fatalf("status = %q, want failed", got)
	}
	if got := ojson.GetBytesNoCopy(resp.Body.Bytes(), "progress").Int(); got != 0 {
		t.Fatalf("progress = %d, want 0", got)
	}
	if got := ojson.GetBytesNoCopy(resp.Body.Bytes(), "error.code").String(); got != "invalid_request_error" {
		t.Fatalf("error.code = %q, want invalid_request_error", got)
	}
	expectedMessage := "Model not-a-video-model is not supported on " + openAIVideosPath + ". Use " + defaultOpenAIVideosModel + "."
	if got := ojson.GetBytesNoCopy(resp.Body.Bytes(), "error.message").String(); got != expectedMessage {
		t.Fatalf("error.message = %q, want %q", got, expectedMessage)
	}
	if ojson.GetBytesNoCopy(resp.Body.Bytes(), "error.type").Exists() {
		t.Fatalf("error.type must not be present: %s", resp.Body.String())
	}
	if id := ojson.GetBytesNoCopy(resp.Body.Bytes(), "id").String(); !strings.HasPrefix(id, "video_") {
		t.Fatalf("id = %q, want video_ prefix", id)
	}
}

func TestVideosCreateInvalidSizeReturnsFailedVideoResource(t *testing.T) {
	handler := &OpenAIAPIHandler{}
	body := strings.NewReader(`{"model":"sora-2","prompt":"make a video","size":"1080x1920"}`)

	resp := performVideosEndpointRequest(t, http.MethodPost, openAIVideosPath, "application/json", body, handler.VideosCreate)

	if resp.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d: %s", resp.Code, http.StatusBadRequest, resp.Body.String())
	}
	if got := ojson.GetBytesNoCopy(resp.Body.Bytes(), "object").String(); got != "video" {
		t.Fatalf("object = %q, want video", got)
	}
	if got := ojson.GetBytesNoCopy(resp.Body.Bytes(), "model").String(); got != defaultXAIVideosModel {
		t.Fatalf("model = %q, want %s", got, defaultXAIVideosModel)
	}
	if got := ojson.GetBytesNoCopy(resp.Body.Bytes(), "status").String(); got != "failed" {
		t.Fatalf("status = %q, want failed", got)
	}
	if got := ojson.GetBytesNoCopy(resp.Body.Bytes(), "progress").Int(); got != 0 {
		t.Fatalf("progress = %d, want 0", got)
	}
	if got := ojson.GetBytesNoCopy(resp.Body.Bytes(), "error.code").String(); got != "invalid_request_error" {
		t.Fatalf("error.code = %q, want invalid_request_error", got)
	}
	expectedMessage := "Invalid request: size must be one of 720x1280, 1280x720, 1024x1792, or 1792x1024"
	if got := ojson.GetBytesNoCopy(resp.Body.Bytes(), "error.message").String(); got != expectedMessage {
		t.Fatalf("error.message = %q, want %q", got, expectedMessage)
	}
	if ojson.GetBytesNoCopy(resp.Body.Bytes(), "error.type").Exists() {
		t.Fatalf("error.type must not be present: %s", resp.Body.String())
	}
}

func TestXAIVideosNativeRejectsUnsupportedModel(t *testing.T) {
	handler := &OpenAIAPIHandler{}
	body := strings.NewReader(`{"model":"sora-2","prompt":"make a video"}`)

	resp := performVideosEndpointRequest(t, http.MethodPost, xaiVideosGenerationsAPI, "application/json", body, handler.XAIVideosGenerations)

	if resp.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d: %s", resp.Code, http.StatusBadRequest, resp.Body.String())
	}
	message := ojson.GetBytesNoCopy(resp.Body.Bytes(), "error.message").String()
	expectedMessage := "Model sora-2 is not supported on " + xaiVideosGenerationsAPI + ", " + xaiVideosEditsAPI + ", or " + xaiVideosExtensionsAPI + ". Use " + defaultXAIVideosModel + "."
	if message != expectedMessage {
		t.Fatalf("error message = %q, want %q", message, expectedMessage)
	}
}

func TestXAIVideosNativeRejectsInvalidJSON(t *testing.T) {
	handler := &OpenAIAPIHandler{}
	body := strings.NewReader(`{"model":`)

	resp := performVideosEndpointRequest(t, http.MethodPost, xaiVideosEditsAPI, "application/json", body, handler.XAIVideosEdits)

	if resp.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d: %s", resp.Code, http.StatusBadRequest, resp.Body.String())
	}
	if got := ojson.GetBytesNoCopy(resp.Body.Bytes(), "error.type").String(); got != "invalid_request_error" {
		t.Fatalf("error type = %q, want invalid_request_error", got)
	}
}

func TestVideosCreateBindsRetrieveToSelectedAuth(t *testing.T) {
	resetVideoAuthBindingsForTest(t)
	executor := &videoAuthCaptureExecutor{requestID: "video-openai-bound"}
	handler := newVideoAuthBindingTestHandler(t, executor)

	createResp := performVideosEndpointRequest(t, http.MethodPost, openAIVideosPath, "application/json", strings.NewReader(`{"model":"sora-2","prompt":"make a video"}`), handler.VideosCreate)
	if createResp.Code != http.StatusOK {
		t.Fatalf("create status = %d, want %d: %s", createResp.Code, http.StatusOK, createResp.Body.String())
	}
	videoID := ojson.GetBytesNoCopy(createResp.Body.Bytes(), "id").String()
	if videoID != executor.requestID {
		t.Fatalf("created video id = %q, want %q", videoID, executor.requestID)
	}
	if got := ojson.GetBytesNoCopy(createResp.Body.Bytes(), "model").String(); got != defaultXAIVideosModel {
		t.Fatalf("created model = %q, want %s", got, defaultXAIVideosModel)
	}

	retrieveResp := performVideosRouteRequest(t, http.MethodGet, openAIVideosPath+"/:video_id", openAIVideosPath+"/"+videoID, "", nil, handler.VideosRetrieve)
	if retrieveResp.Code != http.StatusOK {
		t.Fatalf("retrieve status = %d, want %d: %s", retrieveResp.Code, http.StatusOK, retrieveResp.Body.String())
	}

	authIDs := executor.AuthIDs()
	if len(authIDs) != 2 {
		t.Fatalf("authIDs = %v, want two calls", authIDs)
	}
	if authIDs[1] != authIDs[0] {
		t.Fatalf("retrieve auth = %q, want create auth %q; sequence=%v", authIDs[1], authIDs[0], authIDs)
	}
}

func TestXAIVideosNativeCreateBindsRetrieveToSelectedAuth(t *testing.T) {
	resetVideoAuthBindingsForTest(t)
	executor := &videoAuthCaptureExecutor{requestID: "video-xai-bound"}
	handler := newVideoAuthBindingTestHandler(t, executor)

	createResp := performVideosEndpointRequest(t, http.MethodPost, xaiVideosGenerationsAPI, "application/json", strings.NewReader(`{"model":"grok-imagine-video","prompt":"make a video"}`), handler.XAIVideosGenerations)
	if createResp.Code != http.StatusOK {
		t.Fatalf("create status = %d, want %d: %s", createResp.Code, http.StatusOK, createResp.Body.String())
	}
	videoID := ojson.GetBytesNoCopy(createResp.Body.Bytes(), "request_id").String()
	if videoID != executor.requestID {
		t.Fatalf("created request_id = %q, want %q", videoID, executor.requestID)
	}

	retrieveResp := performVideosRouteRequest(t, http.MethodGet, videosPath+"/:request_id", videosPath+"/"+videoID, "", nil, handler.XAIVideosRetrieve)
	if retrieveResp.Code != http.StatusOK {
		t.Fatalf("retrieve status = %d, want %d: %s", retrieveResp.Code, http.StatusOK, retrieveResp.Body.String())
	}

	authIDs := executor.AuthIDs()
	if len(authIDs) != 2 {
		t.Fatalf("authIDs = %v, want two calls", authIDs)
	}
	if authIDs[1] != authIDs[0] {
		t.Fatalf("retrieve auth = %q, want create auth %q; sequence=%v", authIDs[1], authIDs[0], authIDs)
	}
}

func TestXAIVideosNativeRetrieveUsesCanonicalBoundModel(t *testing.T) {
	resetVideoAuthBindingsForTest(t)
	executor := &videoAuthCaptureExecutor{requestID: "video-xai-1.5-bound"}
	manager := coreauth.NewManager(nil, &coreauth.RoundRobinSelector{}, nil)
	manager.RegisterExecutor(executor)

	authModels := []struct {
		authID string
		model  string
	}{
		{authID: "video-xai-1.5-default-auth", model: defaultXAIVideosModel},
		{authID: "video-xai-1.5-auth", model: xaiVideos15Model},
	}
	for _, entry := range authModels {
		auth := &coreauth.Auth{
			ID:       entry.authID,
			Provider: "xai",
			Status:   coreauth.StatusActive,
		}
		if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
			t.Fatalf("manager.Register(%s): %v", entry.authID, errRegister)
		}
		registry.GetGlobalRegistry().RegisterClient(entry.authID, auth.Provider, []*registry.ModelInfo{{ID: entry.model}})
		manager.RefreshSchedulerEntry(entry.authID)
	}
	t.Cleanup(func() {
		for _, entry := range authModels {
			registry.GetGlobalRegistry().UnregisterClient(entry.authID)
		}
	})

	base := apihandlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, manager)
	handler := NewOpenAIAPIHandler(base)

	createResp := performVideosEndpointRequest(t, http.MethodPost, xaiVideosGenerationsAPI, "application/json", strings.NewReader(`{"model":"grok-imagine-video-1.5","prompt":"make a video"}`), handler.XAIVideosGenerations)
	if createResp.Code != http.StatusOK {
		t.Fatalf("create status = %d, want %d: %s", createResp.Code, http.StatusOK, createResp.Body.String())
	}
	videoID := ojson.GetBytesNoCopy(createResp.Body.Bytes(), "request_id").String()
	if videoID != executor.requestID {
		t.Fatalf("created request_id = %q, want %q", videoID, executor.requestID)
	}

	retrieveResp := performVideosRouteRequest(t, http.MethodGet, videosPath+"/:request_id", videosPath+"/"+videoID, "", nil, handler.XAIVideosRetrieve)
	if retrieveResp.Code != http.StatusOK {
		t.Fatalf("retrieve status = %d, want %d: %s", retrieveResp.Code, http.StatusOK, retrieveResp.Body.String())
	}

	authIDs := executor.AuthIDs()
	if len(authIDs) != 2 {
		t.Fatalf("authIDs = %v, want two calls", authIDs)
	}
	if authIDs[0] != "video-xai-1.5-auth" || authIDs[1] != authIDs[0] {
		t.Fatalf("authIDs = %v, want both calls to use video-xai-1.5-auth", authIDs)
	}
	models := executor.Models()
	if len(models) != 2 {
		t.Fatalf("models = %v, want two calls", models)
	}
	if models[0] != xaiVideos15Model || models[1] != xaiVideos15Model {
		t.Fatalf("models = %v, want both calls to use %s", models, xaiVideos15Model)
	}
	payloadModels := executor.PayloadModels()
	if len(payloadModels) != 2 || payloadModels[0] != xaiVideos15Model {
		t.Fatalf("payload models = %v, want create payload model %s", payloadModels, xaiVideos15Model)
	}
	binding, ok := videoAuthBindings.getBinding(videoID)
	if !ok {
		t.Fatal("video auth binding was not stored")
	}
	if binding.authID != "video-xai-1.5-auth" || binding.model != xaiVideos15Model {
		t.Fatalf("binding = {authID:%q model:%q}, want {authID:%q model:%q}", binding.authID, binding.model, "video-xai-1.5-auth", xaiVideos15Model)
	}
}

func TestVideosLiteCreatePreservesResolution(t *testing.T) {
	resetVideoAuthBindingsForTest(t)
	executor := &videoAuthCaptureExecutor{requestID: "video-lite-resolution"}
	manager := coreauth.NewManager(nil, &coreauth.RoundRobinSelector{}, nil)
	manager.RegisterExecutor(executor)
	auth := &coreauth.Auth{ID: "video-lite-resolution-auth", Provider: "xai", Status: coreauth.StatusActive}
	if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
		t.Fatalf("manager.Register(): %v", errRegister)
	}
	registry.GetGlobalRegistry().RegisterClient(auth.ID, auth.Provider, []*registry.ModelInfo{{ID: xaiVideos15LiteModel}})
	manager.RefreshSchedulerEntry(auth.ID)
	t.Cleanup(func() {
		registry.GetGlobalRegistry().UnregisterClient(auth.ID)
	})
	handler := NewOpenAIAPIHandler(apihandlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, manager))

	for _, tc := range []struct {
		name       string
		resolution string
		want       string
	}{
		{name: "1080p", resolution: "1080p", want: "1080p"},
		{name: "480p", resolution: "480p", want: "480p"},
		{name: "720p", resolution: "720p", want: "720p"},
		{name: "default", want: "720p"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := `{"model":"grok-imagine-video-1.5-lite","prompt":"make a video"`
			if tc.resolution != "" {
				body += `,"resolution":` + strconv.Quote(tc.resolution)
			}
			body += `}`
			executor.mu.Lock()
			before := len(executor.payloadResolutions)
			executor.mu.Unlock()
			resp := performVideosEndpointRequest(t, http.MethodPost, openAIVideosPath, "application/json", strings.NewReader(body), handler.VideosCreate)
			if resp.Code != http.StatusOK {
				t.Fatalf("create status = %d, want %d: %s", resp.Code, http.StatusOK, resp.Body.String())
			}
			executor.mu.Lock()
			defer executor.mu.Unlock()
			if len(executor.payloadResolutions) != before+1 {
				t.Fatalf("upstream calls = %d, want %d", len(executor.payloadResolutions), before+1)
			}
			if got := executor.payloadResolutions[before]; got != tc.want {
				t.Fatalf("upstream resolution = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestVideosLiteCreateRetrievePreservesModelAndAuth(t *testing.T) {
	const liteModel = "grok-imagine-video-1.5-lite"
	for _, route := range []string{openAIVideosPath, xaiVideosGenerationsAPI, xaiVideosEditsAPI, xaiVideosExtensionsAPI} {
		t.Run(route, func(t *testing.T) {
			for _, model := range []string{liteModel, "xai/" + liteModel, "x-ai/" + liteModel, "grok/" + liteModel} {
				t.Run(model, func(t *testing.T) {
					resetVideoAuthBindingsForTest(t)
					executor := &videoAuthCaptureExecutor{requestID: "video-lite-bound"}
					manager := coreauth.NewManager(nil, &coreauth.RoundRobinSelector{}, nil)
					manager.RegisterExecutor(executor)
					authModels := []struct {
						authID string
						model  string
					}{
						{authID: "video-lite-default-auth", model: defaultXAIVideosModel},
						{authID: "video-lite-auth-a", model: liteModel},
						{authID: "video-lite-auth-b", model: liteModel},
					}
					for _, entry := range authModels {
						auth := &coreauth.Auth{ID: entry.authID, Provider: "xai", Status: coreauth.StatusActive}
						if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
							t.Fatalf("manager.Register(%s): %v", entry.authID, errRegister)
						}
						registry.GetGlobalRegistry().RegisterClient(entry.authID, auth.Provider, []*registry.ModelInfo{{ID: entry.model}})
						manager.RefreshSchedulerEntry(entry.authID)
					}
					t.Cleanup(func() {
						for _, entry := range authModels {
							registry.GetGlobalRegistry().UnregisterClient(entry.authID)
						}
					})
					handler := NewOpenAIAPIHandler(apihandlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, manager))
					createHandler := handler.VideosCreate
					retrieveHandler := handler.VideosRetrieve
					idField, retrieveRoute := "id", openAIVideosPath+"/:video_id"
					retrievePath := openAIVideosPath + "/" + executor.requestID
					if route != openAIVideosPath {
						switch route {
						case xaiVideosGenerationsAPI:
							createHandler = handler.XAIVideosGenerations
						case xaiVideosEditsAPI:
							createHandler = handler.XAIVideosEdits
						case xaiVideosExtensionsAPI:
							createHandler = handler.XAIVideosExtensions
						}
						retrieveHandler = handler.XAIVideosRetrieve
						idField, retrieveRoute = "request_id", videosPath+"/:request_id"
						retrievePath = videosPath + "/" + executor.requestID
					}

					body := strings.NewReader(`{"model":` + strconv.Quote(model) + `,"prompt":"make a video"}`)
					createResp := performVideosEndpointRequest(t, http.MethodPost, route, "application/json", body, createHandler)
					if createResp.Code != http.StatusOK {
						t.Fatalf("create status = %d, want %d: %s", createResp.Code, http.StatusOK, createResp.Body.String())
					}
					if got := ojson.GetBytesNoCopy(createResp.Body.Bytes(), idField).String(); got != executor.requestID {
						t.Fatalf("created %s = %q, want %q", idField, got, executor.requestID)
					}
					retrieveResp := performVideosRouteRequest(t, http.MethodGet, retrieveRoute, retrievePath, "", nil, retrieveHandler)
					if retrieveResp.Code != http.StatusOK {
						t.Fatalf("retrieve status = %d, want %d: %s", retrieveResp.Code, http.StatusOK, retrieveResp.Body.String())
					}
					if route == openAIVideosPath {
						for _, resp := range []*httptest.ResponseRecorder{createResp, retrieveResp} {
							if got := ojson.GetBytesNoCopy(resp.Body.Bytes(), "model").String(); got != liteModel {
								t.Fatalf("response model = %q, want %s", got, liteModel)
							}
						}
					}
					authIDs := executor.AuthIDs()
					if len(authIDs) != 2 || (authIDs[0] != "video-lite-auth-a" && authIDs[0] != "video-lite-auth-b") || authIDs[1] != authIDs[0] {
						t.Fatalf("authIDs = %v, want both calls to use the same Lite auth", authIDs)
					}
					models := executor.Models()
					if len(models) != 2 || models[0] != liteModel || models[1] != liteModel {
						t.Fatalf("models = %v, want both calls to route with %s", models, liteModel)
					}
					payloadModels := executor.PayloadModels()
					if len(payloadModels) != 2 || payloadModels[0] != liteModel {
						t.Fatalf("payload models = %v, want create payload model %s", payloadModels, liteModel)
					}
				})
			}
		})
	}
}

func TestVideosLiteRejectsForeignProviderPrefix(t *testing.T) {
	handler := &OpenAIAPIHandler{}
	for _, route := range []struct {
		path    string
		handler gin.HandlerFunc
	}{
		{openAIVideosPath, handler.VideosCreate},
		{xaiVideosGenerationsAPI, handler.XAIVideosGenerations},
		{xaiVideosEditsAPI, handler.XAIVideosEdits},
		{xaiVideosExtensionsAPI, handler.XAIVideosExtensions},
	} {
		t.Run(route.path, func(t *testing.T) {
			body := strings.NewReader(`{"model":"codex/grok-imagine-video-1.5-lite","prompt":"make a video"}`)
			resp := performVideosEndpointRequest(t, http.MethodPost, route.path, "application/json", body, route.handler)
			if resp.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want %d: %s", resp.Code, http.StatusBadRequest, resp.Body.String())
			}
			errorField := "error.type"
			if route.path == openAIVideosPath {
				errorField = "error.code"
			}
			if got := ojson.GetBytesNoCopy(resp.Body.Bytes(), errorField).String(); got != "invalid_request_error" {
				t.Fatalf("%s = %q, want invalid_request_error", errorField, got)
			}
		})
	}
}

func TestVideosCreatePreviewAliasUsesPreviewAuthWithGAPayload(t *testing.T) {
	resetVideoAuthBindingsForTest(t)
	executor := &videoAuthCaptureExecutor{requestID: "video-openai-preview-alias"}
	handler := newVideoSingleModelAuthTestHandler(t, executor, "video-openai-preview-auth", xaiVideos15PreviewAlias)

	createResp := performVideosEndpointRequest(t, http.MethodPost, openAIVideosPath, "application/json", strings.NewReader(`{"model":"grok-imagine-video-1.5-preview","prompt":"make a video"}`), handler.VideosCreate)
	if createResp.Code != http.StatusOK {
		t.Fatalf("create status = %d, want %d: %s", createResp.Code, http.StatusOK, createResp.Body.String())
	}
	videoID := ojson.GetBytesNoCopy(createResp.Body.Bytes(), "id").String()
	if got := ojson.GetBytesNoCopy(createResp.Body.Bytes(), "model").String(); got != xaiVideos15Model {
		t.Fatalf("response model = %q, want %s", got, xaiVideos15Model)
	}

	retrieveResp := performVideosRouteRequest(t, http.MethodGet, openAIVideosPath+"/:video_id", openAIVideosPath+"/"+videoID, "", nil, handler.VideosRetrieve)
	if retrieveResp.Code != http.StatusOK {
		t.Fatalf("retrieve status = %d, want %d: %s", retrieveResp.Code, http.StatusOK, retrieveResp.Body.String())
	}

	assertPreviewAliasRouting(t, executor, videoID, "video-openai-preview-auth")
}

func TestVideosCreatePreviewAliasUsesDefaultXAIModelsWithGAPayload(t *testing.T) {
	resetVideoAuthBindingsForTest(t)
	executor := &videoAuthCaptureExecutor{requestID: "video-openai-preview-default-models"}
	handler := newVideoAuthTestHandler(t, executor, "video-openai-preview-default-auth", registry.GetXAIModels())

	createResp := performVideosEndpointRequest(t, http.MethodPost, openAIVideosPath, "application/json", strings.NewReader(`{"model":"grok-imagine-video-1.5-preview","prompt":"make a video"}`), handler.VideosCreate)
	if createResp.Code != http.StatusOK {
		t.Fatalf("create status = %d, want %d: %s", createResp.Code, http.StatusOK, createResp.Body.String())
	}
	videoID := ojson.GetBytesNoCopy(createResp.Body.Bytes(), "id").String()
	if got := ojson.GetBytesNoCopy(createResp.Body.Bytes(), "model").String(); got != xaiVideos15Model {
		t.Fatalf("response model = %q, want %s", got, xaiVideos15Model)
	}

	retrieveResp := performVideosRouteRequest(t, http.MethodGet, openAIVideosPath+"/:video_id", openAIVideosPath+"/"+videoID, "", nil, handler.VideosRetrieve)
	if retrieveResp.Code != http.StatusOK {
		t.Fatalf("retrieve status = %d, want %d: %s", retrieveResp.Code, http.StatusOK, retrieveResp.Body.String())
	}

	assertPreviewAliasRouting(t, executor, videoID, "video-openai-preview-default-auth")
}

func TestXAIVideosNativePreviewAliasUsesPreviewAuthWithGAPayload(t *testing.T) {
	resetVideoAuthBindingsForTest(t)
	executor := &videoAuthCaptureExecutor{requestID: "video-native-preview-alias"}
	handler := newVideoSingleModelAuthTestHandler(t, executor, "video-native-preview-auth", xaiVideos15PreviewAlias)

	createResp := performVideosEndpointRequest(t, http.MethodPost, xaiVideosGenerationsAPI, "application/json", strings.NewReader(`{"model":"grok-imagine-video-1.5-preview","prompt":"make a video"}`), handler.XAIVideosGenerations)
	if createResp.Code != http.StatusOK {
		t.Fatalf("create status = %d, want %d: %s", createResp.Code, http.StatusOK, createResp.Body.String())
	}
	videoID := ojson.GetBytesNoCopy(createResp.Body.Bytes(), "request_id").String()

	retrieveResp := performVideosRouteRequest(t, http.MethodGet, videosPath+"/:request_id", videosPath+"/"+videoID, "", nil, handler.XAIVideosRetrieve)
	if retrieveResp.Code != http.StatusOK {
		t.Fatalf("retrieve status = %d, want %d: %s", retrieveResp.Code, http.StatusOK, retrieveResp.Body.String())
	}

	assertPreviewAliasRouting(t, executor, videoID, "video-native-preview-auth")
}

func newVideoSingleModelAuthTestHandler(t *testing.T, executor *videoAuthCaptureExecutor, authID string, model string) *OpenAIAPIHandler {
	t.Helper()

	return newVideoAuthTestHandler(t, executor, authID, []*registry.ModelInfo{{ID: model}})
}

func newVideoAuthTestHandler(t *testing.T, executor *videoAuthCaptureExecutor, authID string, models []*registry.ModelInfo) *OpenAIAPIHandler {
	t.Helper()

	manager := coreauth.NewManager(nil, &coreauth.RoundRobinSelector{}, nil)
	manager.RegisterExecutor(executor)
	auth := &coreauth.Auth{
		ID:       authID,
		Provider: "xai",
		Status:   coreauth.StatusActive,
	}
	if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
		t.Fatalf("manager.Register(%s): %v", authID, errRegister)
	}
	registry.GetGlobalRegistry().RegisterClient(authID, auth.Provider, models)
	manager.RefreshSchedulerEntry(authID)
	t.Cleanup(func() {
		registry.GetGlobalRegistry().UnregisterClient(authID)
	})

	base := apihandlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, manager)
	return NewOpenAIAPIHandler(base)
}

func assertPreviewAliasRouting(t *testing.T, executor *videoAuthCaptureExecutor, videoID string, authID string) {
	t.Helper()

	authIDs := executor.AuthIDs()
	if len(authIDs) != 2 || authIDs[0] != authID || authIDs[1] != authID {
		t.Fatalf("authIDs = %v, want both calls to use %s", authIDs, authID)
	}
	models := executor.Models()
	if len(models) != 2 || models[0] != xaiVideos15PreviewAlias || models[1] != xaiVideos15PreviewAlias {
		t.Fatalf("models = %v, want both calls to route with %s", models, xaiVideos15PreviewAlias)
	}
	payloadModels := executor.PayloadModels()
	if len(payloadModels) != 2 || payloadModels[0] != xaiVideos15Model {
		t.Fatalf("payload models = %v, want create payload model %s", payloadModels, xaiVideos15Model)
	}
	binding, ok := videoAuthBindings.getBinding(videoID)
	if !ok {
		t.Fatal("video auth binding was not stored")
	}
	if binding.authID != authID || binding.model != xaiVideos15PreviewAlias {
		t.Fatalf("binding = {authID:%q model:%q}, want {authID:%q model:%q}", binding.authID, binding.model, authID, xaiVideos15PreviewAlias)
	}
}

type videoHomeKV struct {
	kvstore.KVClient
	key   string
	value []byte
	ttl   time.Duration
	reads int
	err   error
}

func (s *videoHomeKV) KVSet(_ context.Context, key string, value []byte, opts kvstore.KVSetOptions) (bool, error) {
	if s.err != nil {
		return false, s.err
	}
	s.key, s.value, s.ttl = key, bytes.Clone(value), opts.PX
	return true, nil
}

func (s *videoHomeKV) KVGet(_ context.Context, key string) ([]byte, bool, error) {
	s.reads++
	return s.value, key == s.key, s.err
}

func TestVideosHomeBindingAcrossNodes(t *testing.T) {
	resetVideoAuthBindingsForTest(t)
	store := &videoHomeKV{}
	previous := kvstore.RegisterHomeProvider(func() (kvstore.KVClient, bool, error) { return store, true, nil })
	t.Cleanup(func() { kvstore.RegisterHomeProvider(previous) })
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "video/mp4")
		_, _ = w.Write([]byte("video"))
	}))
	defer upstream.Close()
	executor := &videoAuthCaptureExecutor{requestID: "video-home-bound", contentURL: upstream.URL}
	h := newVideoAuthBindingTestHandler(t, executor)
	h.CurrentConfig().VideoResultAuthCacheTTL = "23m"
	for _, create := range []struct {
		path    string
		handler gin.HandlerFunc
	}{{videosPath, h.XAIVideosGenerations}, {openAIVideosPath, h.VideosCreate}} {
		created := performVideosEndpointRequest(t, http.MethodPost, create.path, "application/json", strings.NewReader(`{"model":"grok-imagine-video-1.5","prompt":"puppy"}`), create.handler)
		if created.Code != http.StatusOK || store.key != videoBindingKey(executor.requestID) || store.ttl != 23*time.Minute {
			t.Fatalf("create %s: status=%d, key=%q, TTL=%v", create.path, created.Code, store.key, store.ttl)
		}
		ids := executor.AuthIDs()
		owner := ids[len(ids)-1]
		for _, route := range []struct {
			path    string
			handler gin.HandlerFunc
		}{{videosPath + "/:request_id", h.XAIVideosRetrieve}, {openAIVideosPath + "/:video_id", h.VideosRetrieve}, {openAIVideosPath + "/:video_id/content", h.VideosContent}} {
			// Simulate a different CPA node with only the shared Home store.
			videoAuthBindings = newVideoAuthBindingStore()
			path := strings.NewReplacer(":request_id", executor.requestID, ":video_id", executor.requestID).Replace(route.path)
			reads := store.reads
			res := performVideosRouteRequest(t, http.MethodGet, route.path, path, "", nil, route.handler)
			if res.Code != http.StatusOK || store.reads != reads+1 {
				t.Fatalf("%s: reads=%d status=%d: %s", path, store.reads-reads, res.Code, res.Body.String())
			}
			ids, models := executor.AuthIDs(), executor.Models()
			if ids[len(ids)-1] != owner || models[len(models)-1] != xaiVideos15Model {
				t.Fatalf("%s: auths=%v models=%v", path, ids, models)
			}
		}
		store.key = ""
	}
}

func TestVideosHomeBindingFailure(t *testing.T) {
	resetVideoAuthBindingsForTest(t)
	store := &videoHomeKV{err: io.ErrUnexpectedEOF}
	previous := kvstore.RegisterHomeProvider(func() (kvstore.KVClient, bool, error) { return store, true, nil })
	t.Cleanup(func() { kvstore.RegisterHomeProvider(previous) })
	executor := &videoAuthCaptureExecutor{requestID: "video-home-error"}
	h := newVideoAuthBindingTestHandler(t, executor)
	created := performVideosEndpointRequest(t, http.MethodPost, videosPath, "application/json", strings.NewReader(`{"model":"grok-imagine-video-1.5","prompt":"puppy"}`), h.XAIVideosGenerations)
	if created.Code != http.StatusOK {
		t.Fatalf("write failure lost created job: %s", created.Body.String())
	}
	local := performVideosRouteRequest(t, http.MethodGet, videosPath+"/:request_id", videosPath+"/"+executor.requestID, "", nil, h.XAIVideosRetrieve)
	if local.Code != http.StatusOK || store.reads != 0 {
		t.Fatalf("local binding: status=%d reads=%d", local.Code, store.reads)
	}
	videoAuthBindings = newVideoAuthBindingStore()
	remote := performVideosRouteRequest(t, http.MethodGet, videosPath+"/:request_id", videosPath+"/"+executor.requestID, "", nil, h.XAIVideosRetrieve)
	if remote.Code != http.StatusServiceUnavailable || len(executor.AuthIDs()) != 2 {
		t.Fatalf("failed lookup: status=%d calls=%v", remote.Code, executor.AuthIDs())
	}
}

func TestVideoAuthBindingTTLUsesConfig(t *testing.T) {
	base := apihandlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{VideoResultAuthCacheTTL: "45m"}, nil)
	handler := NewOpenAIAPIHandler(base)
	if got := handler.videoAuthBindingTTL(); got != 45*time.Minute {
		t.Fatalf("videoAuthBindingTTL() = %v, want 45m", got)
	}

	base = apihandlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{VideoResultAuthCacheTTL: "invalid"}, nil)
	handler = NewOpenAIAPIHandler(base)
	if got := handler.videoAuthBindingTTL(); got != defaultVideoAuthBindingTTL {
		t.Fatalf("invalid videoAuthBindingTTL() = %v, want %v", got, defaultVideoAuthBindingTTL)
	}
}

func TestVideoAuthBindingStoreExpiresEntries(t *testing.T) {
	store := newVideoAuthBindingStore()
	store.entries["video-expired"] = videoAuthBinding{
		authID:    "auth-expired",
		expiresAt: time.Now().Add(-time.Second),
	}

	if authID, ok := store.get("video-expired"); ok {
		t.Fatalf("expired binding returned authID=%q", authID)
	}
	if _, exists := store.entries["video-expired"]; exists {
		t.Fatal("expired binding was not removed")
	}
}

func TestVideosCreateFormRequest(t *testing.T) {
	rawJSON, err := videosCreateRequestFromFormContext("model=grok-imagine-video&prompt=make+a+video&seconds=4&size=720x1280&input_reference%5Bimage_url%5D=https%3A%2F%2Fexample.com%2Fa.png")
	if err != nil {
		t.Fatalf("videosCreateRequestFromFormContext() error = %v", err)
	}

	if got := ojson.GetBytesNoCopy(rawJSON, "input_reference.image_url").String(); got != "https://example.com/a.png" {
		t.Fatalf("input_reference.image_url = %q", got)
	}
}

func videosCreateRequestFromFormContext(body string) ([]byte, error) {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	var rawJSON []byte
	var err error
	router.POST(videosPath, func(c *gin.Context) {
		rawJSON, err = videosCreateRequestFromForm(c)
	})
	req := httptest.NewRequest(http.MethodPost, videosPath, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp := httptest.NewRecorder()
	router.ServeHTTP(resp, req)
	return rawJSON, err
}

type formFieldPair struct {
	key   string
	value string
}

func videosCreateRequestFromMultipartContext(t *testing.T, fields []formFieldPair) ([]byte, error) {
	t.Helper()

	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	for _, field := range fields {
		if errWrite := writer.WriteField(field.key, field.value); errWrite != nil {
			t.Fatalf("WriteField(%q) error = %v", field.key, errWrite)
		}
	}
	if errClose := writer.Close(); errClose != nil {
		t.Fatalf("multipart writer Close() error = %v", errClose)
	}

	gin.SetMode(gin.TestMode)
	router := gin.New()
	var rawJSON []byte
	var err error
	router.POST(videosPath, func(c *gin.Context) {
		rawJSON, err = videosCreateRequestFromForm(c)
	})
	req := httptest.NewRequest(http.MethodPost, videosPath, &body)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	resp := httptest.NewRecorder()
	router.ServeHTTP(resp, req)
	return rawJSON, err
}

func TestVideosCreateFormRequestReferenceImageURLs(t *testing.T) {
	const (
		dataURLPNG  = "data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAAB"
		dataURLJPEG = "data:image/jpeg;base64,/9j/4AAQSkZJRgABAQAAAQABAAD/"
		dataURLSVG  = "data:image/svg+xml,<svg>a,b</svg>"
		httpsURLA   = "https://example.com/a.png"
		httpsURLB   = "https://example.com/b.png"
	)

	tests := []struct {
		name      string
		multipart bool
		fields    []formFieldPair
		want      []string
	}{
		{
			name:      "multipart single base64 data URL",
			multipart: true,
			fields: []formFieldPair{
				{key: "model", value: "grok-imagine-video"},
				{key: "prompt", value: "Animate this scene"},
				{key: "reference_image_urls", value: dataURLPNG},
			},
			want: []string{dataURLPNG},
		},
		{
			name:      "multipart repeated reference_image_urls fields",
			multipart: true,
			fields: []formFieldPair{
				{key: "model", value: "grok-imagine-video"},
				{key: "prompt", value: "Animate this scene"},
				{key: "reference_image_urls", value: httpsURLA},
				{key: "reference_image_urls", value: httpsURLB},
			},
			want: []string{httpsURLA, httpsURLB},
		},
		{
			name:      "multipart bracketed reference_image_urls[] fields with data URL",
			multipart: true,
			fields: []formFieldPair{
				{key: "model", value: "grok-imagine-video"},
				{key: "prompt", value: "Animate this scene"},
				{key: "reference_image_urls[]", value: httpsURLA},
				{key: "reference_image_urls[]", value: dataURLPNG},
			},
			want: []string{httpsURLA, dataURLPNG},
		},
		{
			name:      "urlencoded repeated and bracketed fields",
			multipart: false,
			fields: []formFieldPair{
				{key: "model", value: "grok-imagine-video"},
				{key: "prompt", value: "Animate this scene"},
				{key: "reference_image_urls", value: httpsURLA},
				{key: "reference_image_urls", value: dataURLPNG},
				{key: "reference_image_urls[]", value: httpsURLB},
			},
			want: []string{httpsURLA, dataURLPNG, httpsURLB},
		},
		{
			name:      "multipart JSON array containing https and data URL",
			multipart: true,
			fields: []formFieldPair{
				{key: "model", value: "grok-imagine-video"},
				{key: "prompt", value: "Animate this scene"},
				{key: "reference_image_urls", value: `["` + httpsURLA + `","` + dataURLPNG + `"]`},
			},
			want: []string{httpsURLA, dataURLPNG},
		},
		{
			name:      "urlencoded comma-separated https URLs",
			multipart: false,
			fields: []formFieldPair{
				{key: "model", value: "grok-imagine-video"},
				{key: "prompt", value: "Animate this scene"},
				{key: "reference_image_urls", value: httpsURLA + ", " + httpsURLB},
			},
			want: []string{httpsURLA, httpsURLB},
		},
		{
			name:      "urlencoded comma-separated data URL followed by https URL",
			multipart: false,
			fields: []formFieldPair{
				{key: "model", value: "grok-imagine-video"},
				{key: "prompt", value: "Animate this scene"},
				{key: "reference_image_urls", value: dataURLPNG + "," + httpsURLB},
			},
			want: []string{dataURLPNG, httpsURLB},
		},
		{
			name:      "urlencoded comma-separated https URL followed by data URL",
			multipart: false,
			fields: []formFieldPair{
				{key: "model", value: "grok-imagine-video"},
				{key: "prompt", value: "Animate this scene"},
				{key: "reference_image_urls", value: httpsURLA + "," + dataURLPNG},
			},
			want: []string{httpsURLA, dataURLPNG},
		},
		{
			name:      "urlencoded comma-separated multiple data URLs",
			multipart: false,
			fields: []formFieldPair{
				{key: "model", value: "grok-imagine-video"},
				{key: "prompt", value: "Animate this scene"},
				{key: "reference_image_urls", value: dataURLPNG + "," + dataURLJPEG},
			},
			want: []string{dataURLPNG, dataURLJPEG},
		},
		{
			name:      "multipart single data URL with comma in payload",
			multipart: true,
			fields: []formFieldPair{
				{key: "model", value: "grok-imagine-video"},
				{key: "prompt", value: "Animate this scene"},
				{key: "reference_image_urls", value: dataURLSVG},
			},
			want: []string{dataURLSVG},
		},
		{
			name:      "multipart JSON array ignores non-string entries and extracts object URLs",
			multipart: true,
			fields: []formFieldPair{
				{key: "model", value: "grok-imagine-video"},
				{key: "prompt", value: "Animate this scene"},
				{key: "reference_image_urls", value: `["https://example.com/a.png", null, 123, {"url":"` + dataURLPNG + `"}, {"image_url":{"url":"https://example.com/b.png"}}]`},
			},
			want: []string{httpsURLA, dataURLPNG, httpsURLB},
		},
		{
			name:      "urlencoded comma-separated CDN URL with embedded comma",
			multipart: false,
			fields: []formFieldPair{
				{key: "model", value: "grok-imagine-video"},
				{key: "prompt", value: "Animate this scene"},
				{key: "reference_image_urls", value: "https://cdn.example.com/cdn-cgi/image/w=800,q=80/a.png," + httpsURLB},
			},
			want: []string{"https://cdn.example.com/cdn-cgi/image/w=800,q=80/a.png", httpsURLB},
		},
		{
			name:      "multipart single URL containing consecutive commas stays intact",
			multipart: true,
			fields: []formFieldPair{
				{key: "model", value: "grok-imagine-video"},
				{key: "prompt", value: "Animate this scene"},
				{key: "reference_image_urls", value: "https://cdn.example/a,,b.png"},
			},
			want: []string{"https://cdn.example/a,,b.png"},
		},
		{
			name:      "multipart data URL containing consecutive commas stays intact",
			multipart: true,
			fields: []formFieldPair{
				{key: "model", value: "grok-imagine-video"},
				{key: "prompt", value: "Animate this scene"},
				{key: "reference_image_urls", value: "data:image/svg+xml,<svg>a,,b</svg>"},
			},
			want: []string{"data:image/svg+xml,<svg>a,,b</svg>"},
		},
		{
			name:      "urlencoded consecutive commas between two URLs split at next URL boundary",
			multipart: false,
			fields: []formFieldPair{
				{key: "model", value: "grok-imagine-video"},
				{key: "prompt", value: "Animate this scene"},
				{key: "reference_image_urls", value: httpsURLA + ",," + httpsURLB + ","},
			},
			want: []string{httpsURLA, httpsURLB},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var (
				rawJSON []byte
				err     error
			)
			if tc.multipart {
				rawJSON, err = videosCreateRequestFromMultipartContext(t, tc.fields)
			} else {
				form := url.Values{}
				for _, field := range tc.fields {
					form.Add(field.key, field.value)
				}
				rawJSON, err = videosCreateRequestFromFormContext(form.Encode())
			}
			if err != nil {
				t.Fatalf("videosCreateRequestFromForm() error = %v", err)
			}

			var got []string
			ojson.GetBytesNoCopy(rawJSON, "reference_image_urls").ForEach(func(_, item ojson.Result) bool {
				got = append(got, item.String())
				return true
			})
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("reference_image_urls = %#v, want %#v (raw=%s)", got, tc.want, string(rawJSON))
			}

			xaiPayload, _, errBuild := buildXAIVideosCreateRequest(rawJSON, "grok-imagine-video")
			if errBuild != nil {
				t.Fatalf("buildXAIVideosCreateRequest() error = %v", errBuild)
			}
			var gotUpstream []string
			ojson.GetBytesNoCopy(xaiPayload, "reference_images").ForEach(func(_, item ojson.Result) bool {
				gotUpstream = append(gotUpstream, item.Get("url").String())
				return true
			})
			if !reflect.DeepEqual(gotUpstream, tc.want) {
				t.Fatalf("upstream reference_images = %#v, want %#v", gotUpstream, tc.want)
			}
		})
	}
}
