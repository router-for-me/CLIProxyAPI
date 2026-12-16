package openai

import (
	"net/http"
	"slices"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/codexvideo"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
)

func (h *OpenAIResponsesAPIHandler) videoEnabled() bool {
	cfg := h.CurrentConfig()
	return cfg != nil && cfg.CodexVideo && h.videos != nil
}

func (h *OpenAIResponsesAPIHandler) UploadVideo(c *gin.Context) {
	if !h.videoEnabled() {
		c.AbortWithStatus(http.StatusNotFound)
		return
	}
	h.videos.Upload(c)
}

func (h *OpenAIResponsesAPIHandler) DeleteVideo(c *gin.Context) {
	if !h.videoEnabled() {
		c.AbortWithStatus(http.StatusNotFound)
		return
	}
	h.videos.Delete(c)
}

func (h *OpenAIResponsesAPIHandler) handleVideo(c *gin.Context, body []byte) bool {
	if !h.videoEnabled() {
		return false
	}
	fileID, matched, err := codexvideo.Reference(body)
	if !matched {
		return false
	}
	reject := func(code int, message string) {
		c.AbortWithStatusJSON(code, gin.H{"error": gin.H{"type": "invalid_request_error", "message": message}})
	}
	if err != nil {
		reject(http.StatusBadRequest, err.Error())
		return true
	}
	data, ok := h.videos.Lookup(c, fileID)
	if !ok {
		reject(http.StatusNotFound, "Video file not found")
		return true
	}
	model := ojson.GetBytesNoCopy(body, "model").String()
	baseModel := strings.TrimSpace(thinking.ParseSuffix(model).ModelName)
	if h.AuthManager == nil || h.AuthManager.HomeEnabled() || !slices.Contains(handlers.RegisteredModelProviders(model, baseModel), "codex") {
		reject(http.StatusBadRequest, "Video requires a locally registered Codex OAuth model")
		return true
	}
	c.Header("Content-Type", "application/json")
	ctx, cancel := h.GetContextWithCancel(h, c, c.Request.Context())
	stopKeepAlive := h.StartNonStreamingKeepAlive(c, ctx)
	res, failure := h.ExecuteProtocolWithAuthManager(codexvideo.WithFile(ctx, fileID, data), handlers.ProtocolExecutionRequest{
		EntryProtocol: h.HandlerType(), ExitProtocol: h.HandlerType(), ForcedProvider: "codex", Model: model, Body: body,
	})
	stopKeepAlive()
	if failure != nil {
		h.WriteErrorResponse(c, failure)
		cancel(failure.Error)
		return true
	}
	handlers.WriteUpstreamHeaders(c.Writer.Header(), res.Headers)
	_, _ = c.Writer.Write(res.Body)
	cancel()
	return true
}
