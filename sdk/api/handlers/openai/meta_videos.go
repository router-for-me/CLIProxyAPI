package openai

import (
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/kvstore"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	sdkauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

func metaVideoError(c *gin.Context, status int, message string) {
	c.AbortWithStatusJSON(status, handlers.ErrorResponse{Error: handlers.ErrorDetail{Message: message, Type: "video_error"}})
}

func (h *OpenAIAPIHandler) createMetaVideo(c *gin.Context, body []byte) {
	if h.AuthManager == nil || h.AuthManager.HomeEnabled() || h.metaVideos == nil {
		metaVideoError(c, http.StatusServiceUnavailable, "Meta video requires a local Meta provider")
		return
	}
	ctx, cancel := h.GetContextWithCancel(h, c, c.Request.Context())
	defer cancel()
	var authID string
	ctx = handlers.WithSelectedAuthIDCallback(ctx, func(id string) { authID = id })
	res, fail := h.ExecuteProtocolWithAuthManager(ctx, handlers.ProtocolExecutionRequest{
		EntryProtocol: "meta-video", ExitProtocol: "meta-video", ForcedProvider: "meta",
		Model: registry.MetaVideoModelID, Body: body, Path: videosPath,
	})
	if fail != nil {
		h.WriteErrorResponse(c, fail)
		return
	}
	id := ojson.GetBytesNoCopy(res.Body, "id")
	if authID == "" || !json.Valid(res.Body) || id.Type != ojson.String || !validMetaVideoID(id.String()) {
		metaVideoError(c, http.StatusBadGateway, "invalid Meta video job receipt")
		return
	}
	// A job can only be read by its creating client and on the original upstream account.
	h.metaVideos.setForOwner(strings.Clone(id.String()), authID, registry.MetaVideoModelID, kvstore.HashKeyPart(c.GetString("userApiKey")), h.videoAuthBindingTTL())
	handlers.WriteUpstreamHeaders(c.Writer.Header(), res.Headers)
	c.Header("Cache-Control", "private, no-store")
	c.Data(http.StatusOK, "application/json", res.Body)
}

func validMetaVideoID(id string) bool {
	return id != "" && id != "." && id != ".." && strings.TrimSpace(id) == id && url.PathEscape(id) == id
}

// MetaVideoContent streams an MP4 from the bound Meta account, never a client-supplied URL.
func (h *OpenAIAPIHandler) MetaVideoContent(c *gin.Context) {
	h.serveMetaVideo(c, c.Param("request_id"), true)
}

func (h *OpenAIAPIHandler) serveMetaVideo(c *gin.Context, id string, content bool) bool {
	binding, ok := h.metaVideos.getBinding(id)
	if !ok && !content {
		// Keep xAI and Home lookups intact, but do not send expired Meta job IDs to xAI.
		if !strings.HasPrefix(id, "video_") || h.AuthManager.HomeEnabled() ||
			!slices.Contains(registry.GetGlobalRegistry().GetModelProviders(registry.MetaVideoModelID), "meta") {
			return false
		}
		if _, knownXAI := videoAuthBindings.get(id); knownXAI {
			return false
		}
	}
	if !ok || !validMetaVideoID(id) || binding.owner != kvstore.HashKeyPart(c.GetString("userApiKey")) {
		metaVideoError(c, http.StatusNotFound, "unknown or expired Meta video job")
		return true
	}
	selected, exists := h.AuthManager.GetByID(binding.authID)
	if !exists || selected == nil || selected.Disabled || selected.Status != coreauth.StatusActive ||
		selected.Provider != "meta" || !registry.GetGlobalRegistry().ClientSupportsModel(binding.authID, binding.model) {
		metaVideoError(c, http.StatusServiceUnavailable, "original Meta video account is unavailable")
		return true
	}
	base, _ := sdkauth.MetaCredentials(selected)
	target := strings.TrimRight(base, "/") + "/videos/" + url.PathEscape(id)
	if content {
		target += "/content"
	}
	ctx := c.Request.Context()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		metaVideoError(c, http.StatusBadGateway, "invalid Meta video URL")
		return true
	}
	if content {
		req.Header.Set("Accept", "video/mp4")
		if value := c.GetHeader("Range"); value != "" {
			req.Header.Set("Range", value)
		}
	} else {
		req.Header.Set("Accept", "application/json")
	}
	resp, err := h.AuthManager.HttpRequest(ctx, selected, req)
	if err != nil {
		metaVideoError(c, http.StatusBadGateway, "could not retrieve Meta video")
		return true
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.Errorf("meta video: close response: %v", errClose)
		}
	}()
	copyVideoContentHeaders(c.Writer.Header(), resp.Header)
	for _, key := range []string{"Content-Range", "Accept-Ranges", "Retry-After"} {
		if v := resp.Header.Get(key); v != "" {
			c.Header(key, v)
		}
	}
	c.Header("Cache-Control", "private, no-store")
	c.Status(resp.StatusCode)
	if _, errCopy := io.Copy(c.Writer, resp.Body); errCopy != nil {
		_ = c.Error(errCopy)
	}
	return true
}
