package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	managementHandlers "github.com/router-for-me/CLIProxyAPI/v8/internal/api/handlers/management"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/api/middleware"
	claudemodels "github.com/router-for-me/CLIProxyAPI/v8/internal/client/claude/models"
	codexlive "github.com/router-for-me/CLIProxyAPI/v8/internal/client/codex/live"
	codexmodels "github.com/router-for-me/CLIProxyAPI/v8/internal/client/codex/models"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/client/grokbuild"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/client/musecode"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/clienterror"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/home"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	responsesclaude "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/claude/openai/responses"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers/claude"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers/gemini"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers/openai"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	log "github.com/sirupsen/logrus"
)

const oauthCallbackSuccessHTML = `<html><head><meta charset="utf-8"><title>Authentication successful</title><script>setTimeout(function(){window.close();},5000);</script></head><body><h1>Authentication successful!</h1><p>You can close this window.</p><p>This window will close automatically in 5 seconds.</p></body></html>`

const codexAlphaSearchSourceFormat = "codex-alpha-search"

// setupRoutes configures the API routes for the server.
// It defines the endpoints and associates them with their respective handlers.
func (s *Server) setupRoutes() {
	healthzHandler := func(c *gin.Context) {
		if c.Request.Method == http.MethodHead {
			c.Status(http.StatusOK)
			return
		}

		c.JSON(http.StatusOK, gin.H{"status": "ok"})
	}
	s.engine.GET("/healthz", healthzHandler)
	s.engine.HEAD("/healthz", healthzHandler)

	s.engine.GET("/management.html", s.serveManagementControlPanel)
	openaiHandlers := openai.NewOpenAIAPIHandler(s.handlers)
	geminiHandlers := gemini.NewGeminiAPIHandler(s.handlers)
	claudeCodeHandlers := claude.NewClaudeCodeAPIHandler(s.handlers)
	openaiResponsesHandlers := openai.NewOpenAIResponsesAPIHandler(s.handlers)
	openaiResponsesHandlers.AccessManager = s.accessManager
	s.codexLiveHandler = codexlive.NewHandler(s.handlers.AuthManager, s.cfg)
	s.museCodeHandler = musecode.NewHandler(s.handlers.AuthManager, s.cfg)
	s.museCodeHandler.SetModelListHooks(s.loadMuseCodeHomeModels, s.writeModelListResponse)

	// OpenAI compatible API routes
	v1 := s.engine.Group("/v1")
	v1.Use(AuthMiddleware(s.accessManager))
	{
		v1.GET("/models", s.unifiedModelsHandler(openaiHandlers, claudeCodeHandlers))
		v1.GET("/models/*model", func(c *gin.Context) {
			c.Set(handlers.ModelDetailIDContextKey, strings.TrimPrefix(c.Param("model"), "/"))
			s.unifiedModelsHandler(openaiHandlers, claudeCodeHandlers)(c)
		})
		v1.POST("/decisions", openaiHandlers.Decisions)
		v1.POST("/files", openaiResponsesHandlers.UploadVideo)
		v1.DELETE("/files/:file_id", openaiResponsesHandlers.DeleteVideo)
		v1.POST("/chat/completions", openaiHandlers.ChatCompletions)
		v1.POST("/completions", openaiHandlers.Completions)
		v1.POST("/images/generations", openaiHandlers.ImagesGenerations)
		v1.POST("/images/edits", openaiHandlers.ImagesEdits)
		v1.POST("/videos", openaiHandlers.XAIVideosGenerations)
		v1.POST("/videos/generations", openaiHandlers.XAIVideosGenerations)
		v1.POST("/videos/edits", openaiHandlers.XAIVideosEdits)
		v1.POST("/videos/extensions", openaiHandlers.XAIVideosExtensions)
		v1.GET("/videos/:request_id", openaiHandlers.XAIVideosRetrieve)
		v1.POST("/audio/speech", openaiHandlers.AudioSpeech)
		v1.POST("/tts", openaiHandlers.XAITTS)
		v1.POST("/messages", claudeCodeHandlers.ClaudeMessages)
		v1.POST("/messages/count_tokens", claudeCodeHandlers.ClaudeCountTokens)
		v1.GET("/responses", openaiResponsesHandlers.ResponsesWebsocket)
		v1.POST("/responses", openaiResponsesHandlers.Responses)
		v1.POST("/responses/compact", openaiResponsesHandlers.Compact)
		v1.POST("/alpha/search", s.codexAlphaSearch)
		v1.POST("/live", s.codexLiveHandler.Handle)
		v1.GET("/live/:call_id", s.codexLiveHandler.HandleSideband)
	}

	s.engine.GET("/v1/tunnel", s.handleWebsocketTunnel)
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodHead, http.MethodTrace, http.MethodConnect} {
		s.engine.Handle(method, "/v1/tunnel", s.handleWebsocketTunnel)
	}

	realtimeAuth := realtimeAuthMiddleware(s.accessManager, s.codexLiveHandler)
	standardAuth := realtimeStandardAuthMiddleware(s.accessManager)
	s.engine.GET("/v1/realtime", realtimeAuth, s.codexLiveHandler.HandleRealtimeWebsocket)
	s.engine.POST("/v1/realtime", realtimeAuth, s.codexLiveHandler.Handle)
	s.engine.POST("/v1/realtime/calls", realtimeAuth, s.codexLiveHandler.Handle)
	s.engine.GET("/v1/realtime/calls/:call_id", realtimeAuth, s.codexLiveHandler.HandleSideband)
	s.engine.POST("/v1/realtime/client_secrets", standardAuth, s.codexLiveHandler.CreateClientSecret)
	s.engine.POST("/v1/realtime/sessions", standardAuth, s.codexLiveHandler.CreateLegacySession)
	s.engine.POST("/v1/realtime/transcription_sessions", standardAuth, s.codexLiveHandler.HandleTranscriptionSession)
	s.engine.GET("/v1/realtime/translations", realtimeAuth, s.codexLiveHandler.HandleTranslation)
	s.engine.POST("/v1/realtime/translations", realtimeAuth, s.codexLiveHandler.HandleTranslation)
	s.engine.POST("/v1/realtime/translations/client_secrets", standardAuth, s.codexLiveHandler.HandleTranslation)
	s.engine.POST("/v1/realtime/calls/:call_id/hangup", standardAuth, s.codexLiveHandler.HandleHangup)
	s.engine.POST("/v1/realtime/calls/:call_id/accept", standardAuth, s.codexLiveHandler.HandleSIPControl)
	s.engine.POST("/v1/realtime/calls/:call_id/reject", standardAuth, s.codexLiveHandler.HandleSIPControl)
	s.engine.POST("/v1/realtime/calls/:call_id/refer", standardAuth, s.codexLiveHandler.HandleSIPControl)

	openaiV1 := s.engine.Group("/openai/v1")
	openaiV1.Use(AuthMiddleware(s.accessManager))
	{
		openaiV1.POST("/videos", openaiHandlers.VideosCreate)
		openaiV1.GET("/videos/:video_id/content", openaiHandlers.VideosContent)
		openaiV1.GET("/videos/:video_id", openaiHandlers.VideosRetrieve)
	}

	// Codex CLI direct route aliases (chatgpt_base_url compatible)
	codexDirect := s.engine.Group("/backend-api/codex")
	codexDirect.Use(AuthMiddleware(s.accessManager))
	{
		codexDirect.GET("/responses", openaiResponsesHandlers.ResponsesWebsocket)
		codexDirect.POST("/responses", openaiResponsesHandlers.Responses)
		codexDirect.POST("/responses/compact", openaiResponsesHandlers.Compact)
		codexDirect.POST("/alpha/search", s.codexAlphaSearch)
	}

	// Muse Code CLI direct endpoints (beside /v1)
	museCode := s.engine.Group("/muse-code")
	museCode.Use(AuthMiddleware(s.accessManager))
	{
		museCode.GET("/models", s.museCodeHandler.HandleModels)
		museCode.GET("/config", s.museCodeHandler.Handle)
		museCode.POST("/search", s.museCodeHandler.Handle)
		museCode.POST("/browser_open", s.museCodeHandler.Handle)
	}

	// Gemini compatible API routes
	v1beta := s.engine.Group("/v1beta")
	v1beta.Use(AuthMiddleware(s.accessManager))
	{
		v1beta.GET("/models", s.geminiModelsHandler(geminiHandlers))
		v1beta.POST("/interactions", geminiHandlers.Interactions)
		v1beta.POST("/decisions", geminiHandlers.Decisions)
		v1beta.POST("/models/*action", geminiHandlers.GeminiHandler)
		v1beta.GET("/models/*action", s.geminiGetHandler(geminiHandlers))
	}

	// Root endpoint
	s.engine.GET("/", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{
			"message": "CLI Proxy API Server",
			"endpoints": []string{
				"POST /v1/chat/completions",
				"POST /v1/completions",
				"GET /v1/models",
			},
		})
	})

	// OAuth callback endpoints (reuse main server port)
	// These endpoints receive provider redirects and persist
	// the short-lived code/state for the waiting goroutine.
	s.engine.GET("/anthropic/callback", func(c *gin.Context) {
		code := c.Query("code")
		state := c.Query("state")
		errStr := c.Query("error")
		if errStr == "" {
			errStr = c.Query("error_description")
		}
		if state != "" {
			if cfg := s.getConfig(); cfg != nil {
				_, _ = managementHandlers.WriteOAuthCallbackFileForPendingSession(cfg.AuthDir, "anthropic", state, code, errStr)
			}
		}
		c.Header("Content-Type", "text/html; charset=utf-8")
		c.String(http.StatusOK, oauthCallbackSuccessHTML)
	})

	s.engine.GET("/codex/callback", func(c *gin.Context) {
		code := c.Query("code")
		state := c.Query("state")
		errStr := c.Query("error")
		if errStr == "" {
			errStr = c.Query("error_description")
		}
		if state != "" {
			if cfg := s.getConfig(); cfg != nil {
				if _, errWrite := managementHandlers.WriteOAuthCallbackFileForPendingSession(cfg.AuthDir, "codex", state, code, errStr); errors.Is(errWrite, managementHandlers.ErrSIWCCallbackRequiresV8) {
					c.JSON(http.StatusConflict, gin.H{"error": "SIWC callbacks require /v8/management/oauth/callback"})
					return
				}
			}
		}
		c.Header("Content-Type", "text/html; charset=utf-8")
		c.String(http.StatusOK, oauthCallbackSuccessHTML)
	})

	s.engine.GET("/antigravity/callback", func(c *gin.Context) {
		code := c.Query("code")
		state := c.Query("state")
		errStr := c.Query("error")
		if errStr == "" {
			errStr = c.Query("error_description")
		}
		if state != "" {
			if cfg := s.getConfig(); cfg != nil {
				_, _ = managementHandlers.WriteOAuthCallbackFileForPendingSession(cfg.AuthDir, "antigravity", state, code, errStr)
			}
		}
		c.Header("Content-Type", "text/html; charset=utf-8")
		c.String(http.StatusOK, oauthCallbackSuccessHTML)
	})

	s.engine.GET("/google-ultra/callback", func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		code := strings.TrimSpace(c.Query("code"))
		state := strings.TrimSpace(c.Query("state"))
		errStr := strings.TrimSpace(c.Query("error"))
		if errStr == "" {
			errStr = strings.TrimSpace(c.Query("error_description"))
		}
		if code == "" && errStr == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "code or error is required"})
			return
		}
		cfg := s.getConfig()
		authDir := ""
		if cfg != nil {
			authDir = cfg.AuthDir
		}
		if _, errWrite := managementHandlers.WriteOAuthCallbackFileForPendingSession(authDir, "google-ultra", state, code, errStr); errWrite != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid or expired OAuth callback"})
			return
		}
		c.Header("Content-Type", "text/html; charset=utf-8")
		c.String(http.StatusOK, oauthCallbackSuccessHTML)
	})

	devinCallbackHandler := func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		code := strings.TrimSpace(c.Query("code"))
		state := strings.TrimSpace(c.Query("state"))
		errStr := strings.TrimSpace(c.Query("error"))
		if errStr == "" {
			errStr = strings.TrimSpace(c.Query("error_description"))
		}
		if code == "" && errStr == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "code or error is required"})
			return
		}
		cfg := s.getConfig()
		authDir := ""
		if cfg != nil {
			authDir = cfg.AuthDir
		}
		if _, errWrite := managementHandlers.WriteOAuthCallbackFileForPendingSession(authDir, "devin", state, code, errStr); errWrite != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid or expired OAuth callback"})
			return
		}
		c.Header("Content-Type", "text/html; charset=utf-8")
		c.String(http.StatusOK, oauthCallbackSuccessHTML)
	}

	s.engine.GET("/callback", devinCallbackHandler)
	s.engine.GET("/devin/callback", devinCallbackHandler)

	// Management routes are registered lazily by registerManagementRoutes when a secret is configured.
}

func (s *Server) codexAlphaSearchModelRouterHost() handlers.PluginModelRouterHost {
	if s == nil {
		return nil
	}
	if s.pluginHost != nil {
		return s.pluginHost
	}
	if s.handlers != nil {
		if host := s.handlers.ModelRouterHostSnapshot(); host != nil {
			return host
		}
	}
	return nil
}

func (s *Server) codexAlphaSearchSelectionModel(ctx context.Context, c *gin.Context, body []byte, model string) (string, error) {
	host := s.codexAlphaSearchModelRouterHost()
	if host == nil {
		return model, nil
	}

	var headers http.Header
	queryValues := make(map[string][]string)
	requestPath := ""
	if c != nil && c.Request != nil {
		headers = c.Request.Header.Clone()
		if c.Request.URL != nil {
			queryValues = c.Request.URL.Query()
			requestPath = c.Request.URL.Path
		}
	}
	metadata := map[string]any{
		coreexecutor.RequestedModelMetadataKey: model,
	}
	if requestPath != "" {
		metadata[coreexecutor.RequestPathMetadataKey] = requestPath
	}
	if callerScope := handlers.RequestCallerScope(c); callerScope != "" {
		metadata[coreexecutor.CallerScopeMetadataKey] = callerScope
	}
	resp, handled := host.RouteModel(ctx, pluginapi.ModelRouteRequest{
		SourceFormat:   codexAlphaSearchSourceFormat,
		RequestedModel: model,
		Headers:        headers,
		Query:          queryValues,
		Body:           body,
		Metadata:       metadata,
	})
	if !handled || !resp.Handled {
		return model, nil
	}
	if resp.TargetKind != pluginapi.ModelRouteTargetProvider || !strings.EqualFold(strings.TrimSpace(resp.Target), "codex") {
		return "", fmt.Errorf("unsupported Codex Alpha Search model route target %q (%q)", resp.TargetKind, resp.Target)
	}
	if targetModel := strings.TrimSpace(resp.TargetModel); targetModel != "" {
		return targetModel, nil
	}
	return model, nil
}

func sanitizeCodexAlphaSearchBody(body []byte) []byte {
	var payload map[string]json.RawMessage
	if errUnmarshal := json.Unmarshal(body, &payload); errUnmarshal != nil || payload == nil {
		return body
	}

	removed := false
	for _, field := range []string{"prompt_cache_key", "prompt_cache_retention"} {
		if _, exists := payload[field]; exists {
			delete(payload, field)
			removed = true
		}
	}
	if !removed {
		return body
	}

	sanitizedBody, errMarshal := json.Marshal(payload)
	if errMarshal != nil {
		return body
	}
	return sanitizedBody
}

// rewriteCodexAlphaSearchModel replaces the top-level model field with the
// credential-resolved upstream model before the request is forwarded.
func rewriteCodexAlphaSearchModel(body []byte, upstreamModel string) []byte {
	upstreamModel = strings.TrimSpace(upstreamModel)
	if upstreamModel == "" {
		return body
	}

	var payload map[string]json.RawMessage
	if errUnmarshal := json.Unmarshal(body, &payload); errUnmarshal != nil || payload == nil {
		return body
	}
	if _, exists := payload["model"]; !exists {
		return body
	}

	modelJSON, errMarshalModel := json.Marshal(upstreamModel)
	if errMarshalModel != nil {
		return body
	}
	if string(payload["model"]) == string(modelJSON) {
		return body
	}

	payload["model"] = modelJSON
	rewrittenBody, errMarshal := json.Marshal(payload)
	if errMarshal != nil {
		return body
	}
	return rewrittenBody
}

func homeSelectionAttemptContext(ctx context.Context, selection *auth.HomeDispatchSelection) (context.Context, func(), error) {
	if selection == nil {
		return nil, func() {}, errors.New("Home dispatch selection is nil")
	}
	return selection.AttemptContext(ctx)
}

// codexAlphaSearch forwards the standalone search endpoint used by current
// Codex clients. Unlike /responses, this payload is already in Codex search
// format and must not pass through a protocol translator.
func (s *Server) codexAlphaSearch(c *gin.Context) {
	if s == nil || s.handlers == nil || s.handlers.AuthManager == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Codex auth manager unavailable"})
		return
	}

	body, err := io.ReadAll(io.LimitReader(c.Request.Body, 16<<20))
	if err != nil {
		c.JSON(clienterror.HTTPStatusFromErrorOr(err, http.StatusBadRequest), gin.H{"error": "Failed to read search request"})
		return
	}

	var routing struct {
		ID    string `json:"id"`
		Model string `json:"model"`
	}
	_ = json.Unmarshal(body, &routing)
	upstreamRequestBody := sanitizeCodexAlphaSearchBody(body)

	selectionHeaders := c.Request.Header.Clone()
	if sessionID := strings.TrimSpace(routing.ID); sessionID != "" {
		selectionHeaders.Set("X-Session-ID", sessionID)
	}
	var selectionMetadata map[string]any
	if callerScope := handlers.RequestCallerScope(c); callerScope != "" {
		selectionMetadata = map[string]any{
			coreexecutor.CallerScopeMetadataKey: callerScope,
		}
	}
	ctx := context.WithValue(c.Request.Context(), "gin", c)
	ctx = handlers.EnrichContextWithSessionHierarchy(ctx, selectionHeaders, body, selectionMetadata)
	selectionModel, errRoute := s.codexAlphaSearchSelectionModel(ctx, c, body, strings.TrimSpace(routing.Model))
	if errRoute != nil {
		log.WithError(errRoute).Warn("codex alpha search: model router returned an unsupported target")
		c.JSON(clienterror.HTTPStatusFromErrorOr(errRoute, http.StatusServiceUnavailable), gin.H{"error": errRoute.Error()})
		return
	}
	selectionOpts := coreexecutor.Options{Headers: selectionHeaders, OriginalRequest: body, Metadata: selectionMetadata}
	var selection *auth.HomeDispatchSelection
	var selected *auth.Auth
	if s.handlers.AuthManager.HomeEnabled() {
		selection, err = s.handlers.AuthManager.SelectHomeAuthWithCredentialPolicy(ctx, "codex", selectionModel, auth.CredentialPolicyCodexAlphaSearchV1, selectionOpts)
		if selection != nil {
			selected = selection.CloneAuth()
		}
	} else {
		selected, err = s.handlers.AuthManager.SelectAuthWithCredentialPolicy(ctx, "codex", selectionModel, auth.CredentialPolicyCodexAlphaSearchV1, selectionOpts)
	}
	if err != nil {
		status := clienterror.HTTPStatusFromErrorOr(err, http.StatusServiceUnavailable)
		for _, value := range auth.SafeResponseHeaders(err).Values("Retry-After") {
			c.Writer.Header().Add("Retry-After", value)
		}
		c.JSON(status, gin.H{"error": err.Error()})
		return
	}
	if selected == nil {
		if selection != nil {
			selection.End("missing_auth")
		}
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Codex auth unavailable"})
		return
	}
	if selection != nil && selection.CanonicalSessionID != "" {
		meta := logging.GetClientRequestMetadata(ctx)
		meta.SessionID = selection.CanonicalSessionID
		if selection.ParentSessionID != "" {
			meta.ParentSessionID = selection.ParentSessionID
		} else {
			meta.ParentSessionID = ""
		}
		if meta.SessionID == meta.ParentSessionID {
			meta.ParentSessionID = ""
		}
		ctx = logging.WithClientRequestMetadata(ctx, meta)
	}
	var releaseAttempt func()
	if selection != nil {
		attemptCtx, release, errBind := homeSelectionAttemptContext(ctx, selection)
		if errBind != nil {
			selection.End("attempt_bind_failed")
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": errBind.Error()})
			return
		}
		ctx = attemptCtx
		releaseAttempt = release
		defer releaseAttempt()
	}
	logging.SetGinCPATraceID(c, selected.EnsureIndex())

	baseHeaders := make(http.Header)
	baseHeaders.Set("Content-Type", "application/json")
	baseHeaders.Set("Accept", "application/json")
	baseHeaders.Set("Originator", "codex_cli_rs")
	for _, name := range []string{"Version", "User-Agent", "Session_id", "X-Client-Request-Id"} {
		if value := strings.TrimSpace(c.GetHeader(name)); value != "" {
			baseHeaders.Set(name, value)
		}
	}

	errMissingBaseURL := errors.New("Codex Alpha Search API key base URL unavailable")
	routeModel := strings.TrimSpace(selectionModel)
	if routeModel == "" {
		routeModel = strings.TrimSpace(routing.Model)
	}
	performRequest := func(current *auth.Auth) (*http.Response, error) {
		headers := baseHeaders.Clone()
		if accountID, ok := current.Metadata["account_id"].(string); ok && strings.TrimSpace(accountID) != "" {
			headers.Set("Chatgpt-Account-Id", accountID)
		}
		upstreamURL := "https://chatgpt.com/backend-api/codex/alpha/search"
		requestBody := upstreamRequestBody
		// API-key Alpha Search reuses normal credential-aware model resolution so
		// CPA routing prefixes and model aliases are not forwarded upstream.
		if current.AuthKind() == auth.AuthKindAPIKey {
			baseURL := ""
			if current.Attributes != nil {
				baseURL = strings.TrimSpace(current.Attributes["base_url"])
			}
			if baseURL == "" {
				return nil, errMissingBaseURL
			}
			upstreamURL = strings.TrimRight(baseURL, "/") + "/alpha/search"
			if upstreamModel := s.handlers.AuthManager.ResolveExecutionModel(current, routeModel); upstreamModel != "" {
				requestBody = rewriteCodexAlphaSearchModel(upstreamRequestBody, upstreamModel)
			}
		}
		req, errRequest := s.handlers.AuthManager.NewHttpRequest(ctx, current, http.MethodPost, upstreamURL, requestBody, headers)
		if errRequest != nil {
			return nil, errRequest
		}
		authType, authValue := current.AccountInfo()
		helps.RecordAPIRequest(ctx, s.getConfig(), helps.UpstreamRequestLog{
			URL:       upstreamURL,
			Method:    http.MethodPost,
			Headers:   req.Header.Clone(),
			Body:      requestBody,
			Provider:  "codex",
			AuthID:    current.ID,
			AuthLabel: current.Label,
			AuthType:  authType,
			AuthValue: authValue,
		})
		return s.handlers.AuthManager.HttpRequest(ctx, current, req)
	}

	if errCtx := ctx.Err(); errCtx != nil {
		if selection != nil {
			selection.End("attempt_canceled")
		}
		c.JSON(clienterror.HTTPStatusFromErrorOr(errCtx, http.StatusRequestTimeout), gin.H{"error": errCtx.Error()})
		return
	}
	cfg := s.getConfig()
	resp, err := performRequest(selected)
	if err != nil {
		if errors.Is(err, errMissingBaseURL) {
			if selection != nil {
				selection.End("missing_base_url")
			}
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": err.Error()})
			return
		}
		if selection != nil {
			selection.End("request_failed")
		}
		helps.RecordAPIResponseError(ctx, cfg, err)
		c.JSON(clienterror.HTTPStatusFromErrorOr(err, http.StatusBadGateway), gin.H{"error": err.Error()})
		return
	}
	closeResponseBody := func() error {
		errClose := resp.Body.Close()
		if errClose != nil {
			log.Errorf("codex alpha search: close response body error: %v", errClose)
		}
		return errClose
	}
	if selection != nil {
		if errBind := selection.Bind(closeResponseBody); errBind != nil {
			if resp.StatusCode == http.StatusUnauthorized {
				s.handlers.AuthManager.ReportHomeUnauthorized(ctx, selected, "codex", selectionModel)
			}
			selection.End("response_bind_failed")
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": errBind.Error()})
			return
		}
		defer selection.End("response_closed")
	} else {
		defer func() { _ = closeResponseBody() }()
	}
	helps.RecordAPIResponseMetadata(ctx, cfg, resp.StatusCode, resp.Header.Clone())
	upstreamBody, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		helps.AppendAPIResponseChunk(ctx, cfg, upstreamBody)
		if selection != nil && resp.StatusCode == http.StatusUnauthorized {
			s.handlers.AuthManager.ReportHomeUnauthorized(ctx, selected, "codex", selectionModel, upstreamBody)
		}
		helps.RecordAPIResponseError(ctx, cfg, err)
		c.JSON(clienterror.HTTPStatusFromErrorOr(err, http.StatusBadGateway), gin.H{"error": "Failed to read Codex search response"})
		return
	}
	helps.AppendAPIResponseChunk(ctx, cfg, upstreamBody)
	if selection != nil && resp.StatusCode == http.StatusUnauthorized {
		s.handlers.AuthManager.ReportHomeUnauthorized(ctx, selected, "codex", selectionModel, upstreamBody)
		log.WithField("status", resp.StatusCode).Warnf("codex alpha search upstream request failed: %s", logging.SafeDiagnosticForLog(string(upstreamBody)))
	}
	if contentType := resp.Header.Get("Content-Type"); contentType != "" {
		c.Header("Content-Type", contentType)
	}
	c.Status(resp.StatusCode)
	_, _ = c.Writer.Write(upstreamBody)
}

// AttachWebsocketRoute registers a websocket upgrade handler on the primary Gin engine.
// Home mode does not support AI Studio and must not expose its websocket gateway.
func (s *Server) AttachWebsocketRoute(path string, handler http.Handler) {
	if s == nil || s.engine == nil || handler == nil {
		return
	}
	if cfg := s.getConfig(); cfg != nil && cfg.Home.Enabled {
		return
	}
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		trimmed = "/v1/ws"
	}
	if !strings.HasPrefix(trimmed, "/") {
		trimmed = "/" + trimmed
	}
	s.wsRouteMu.Lock()
	if _, exists := s.wsRoutes[trimmed]; exists {
		s.wsRouteMu.Unlock()
		return
	}
	s.wsRoutes[trimmed] = struct{}{}
	s.wsRouteMu.Unlock()

	authMiddleware := AuthMiddleware(s.accessManager)
	conditionalAuth := func(c *gin.Context) {
		if !s.wsAuthEnabled.Load() {
			middleware.CaptureAuthenticatedRequestBody(c)
			if c.IsAborted() {
				return
			}
			c.Next()
			return
		}
		authMiddleware(c)
	}
	finalHandler := func(c *gin.Context) {
		handler.ServeHTTP(c.Writer, c.Request)
		c.Abort()
	}

	s.engine.GET(trimmed, conditionalAuth, finalHandler)
}

func (s *Server) handleWebsocketTunnel(c *gin.Context) {
	if s == nil || s.tunnelHub == nil {
		c.AbortWithStatusJSON(http.StatusServiceUnavailable, gin.H{"error": "tunnel hub unavailable"})
		return
	}
	s.tunnelHub.ServeHTTP(c.Writer, c.Request)
	c.Abort()
}

// isAnthropicModelsRequest reports whether a /v1/models request should be served in
// Anthropic format. Anthropic API clients send the Anthropic-Version header; Claude
// Code additionally uses a claude-cli User-Agent.
func isAnthropicModelsRequest(c *gin.Context) bool {
	if c.GetHeader("Anthropic-Version") != "" {
		return true
	}
	return strings.HasPrefix(c.GetHeader("User-Agent"), "claude-cli")
}

// unifiedModelsHandler creates a unified handler for the /v1/models endpoint
// that routes to different handlers based on the request.
// Anthropic API requests (Anthropic-Version header, or a claude-cli User-Agent)
// route to the Claude handler, otherwise they route to the OpenAI handler.
func (s *Server) unifiedModelsHandler(openaiHandler *openai.OpenAIAPIHandler, claudeHandler *claude.ClaudeCodeAPIHandler) gin.HandlerFunc {
	return func(c *gin.Context) {
		if grokbuild.IsGrokShellUserAgent(c.GetHeader("User-Agent")) {
			s.handleGrokModels(c)
			return
		}

		cfg := s.getConfig()
		if _, ok := c.Request.URL.Query()["client_version"]; ok {
			clientVersion := c.Query("client_version")
			if cfg != nil && cfg.Home.Enabled {
				s.handleHomeCodexClientModels(c, clientVersion)
				return
			}
			openaiHandler.OpenAIModels(c)
			return
		}

		if cfg != nil && cfg.Home.Enabled {
			s.handleHomeModels(c)
			return
		}

		// Route to Claude handler for Anthropic API requests.
		if isAnthropicModelsRequest(c) {
			claudeHandler.ClaudeModels(c)
		} else {
			openaiHandler.OpenAIModels(c)
		}
	}
}

func grokModelsFromHomeEntries(entries []homeModelEntry) []grokbuild.ModelInfo {
	models := make([]grokbuild.ModelInfo, 0, len(entries))
	for _, entry := range entries {
		models = append(models, grokbuild.ModelInfo{
			ID:            entry.id,
			DisplayName:   entry.displayName,
			ContextLength: entry.contextLength,
		})
	}
	return models
}

func grokModelsFromRegistryInfos(infos []*registry.ModelInfo) []grokbuild.ModelInfo {
	models := make([]grokbuild.ModelInfo, 0, len(infos))
	for _, info := range infos {
		if info == nil {
			continue
		}
		model := grokbuild.ModelInfo{
			ID:            info.ID,
			DisplayName:   info.DisplayName,
			ContextLength: info.ContextLength,
		}
		if info.Thinking != nil {
			model.ReasoningLevels = append([]string(nil), info.Thinking.Levels...)
		}
		models = append(models, model)
	}
	return models
}

func (s *Server) handleGrokModels(c *gin.Context) {
	var models []grokbuild.ModelInfo
	if cfg := s.getConfig(); cfg != nil && cfg.Home.Enabled {
		entries, ok := s.loadHomeModelEntries(c)
		if !ok {
			return
		}
		models = grokModelsFromHomeEntries(entries)
	} else {
		models = grokModelsFromRegistryInfos(registry.GetGlobalRegistry().GetAvailableModelInfos())
	}
	s.writeModelListResponse(c, "openai", grokbuild.BuildResponse(models))
}

func (s *Server) writeModelListResponse(c *gin.Context, sourceFormat string, payload any) {
	if s != nil && s.handlers != nil {
		s.handlers.WriteModelListResponse(c, sourceFormat, payload)
		return
	}
	c.JSON(http.StatusOK, payload)
}

// handleHomeCodexClientModels builds the Codex client catalog from Home model IDs.
// Template metadata still comes from the local/remote codex_client_models catalog.
func (s *Server) handleHomeCodexClientModels(c *gin.Context, clientVersion string) {
	entries, ok := s.loadHomeModelEntries(c)
	if !ok {
		return
	}

	cfg := s.getConfig()
	models := make([]map[string]any, 0, len(entries))
	decisions := make(map[string]bool)
	for _, entry := range entries {
		models = append(models, formatHomeCodexModelWithSettings(entry, cfg))
		if entry.supportsDecisions {
			decisions[entry.id] = true
		}
	}

	var webSearchCapabilityForModel codexmodels.WebSearchCapabilityForModelFunc
	if clientVersion == "cpa" {
		webSearchCapabilityForModel = homeWebSearchCapabilityForModel(entries)
	}
	var manager *auth.Manager
	if s.handlers != nil {
		manager = s.handlers.AuthManager
	}
	var applyPatchCapabilityForModel codexmodels.ApplyPatchCapabilityForModelFunc
	if cfg != nil && cfg.Client.Codex.EnableApplyPatch {
		applyPatchCapabilityForModel = homeApplyPatchCapabilityForModel(entries, manager)
	}
	optimizeMultiAgentV2 := cfg != nil && cfg.Client.Codex.OptimizeMultiAgentV2
	var payload map[string]any
	homeGrammarProviders := homeGrammarToolProvidersForModel(entries)
	if responsesclaude.ClientToolSearchEnabled() {
		payload = codexmodels.BuildResponseForClientWithRouteCapabilities(models, nil, homeProvidersForModel(entries), homeGrammarProviders, webSearchCapabilityForModel, applyPatchCapabilityForModel, homeToolSearchCapabilityForModel(entries), optimizeMultiAgentV2, clientVersion)
	} else {
		// upstream.claude.tool-search off keeps the catalog that predates
		// tool_search, which never consulted Home routes for search support.
		payload = codexmodels.BuildResponseForClientWithRouteCapabilities(models, nil, nil, homeGrammarProviders, webSearchCapabilityForModel, applyPatchCapabilityForModel, nil, optimizeMultiAgentV2, clientVersion)
	}
	if len(decisions) != 0 && home.Current().SupportsDecisions() {
		s.handlers.ApplyDecisionsModelCapabilities(c, payload, decisions)
	}
	body, errMarshal := codexmodels.MarshalCompact(payload)
	if errMarshal != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": errMarshal.Error()})
		return
	}
	s.writeModelListResponse(c, "openai", body)
}

// homeApplyPatchCapabilityForModel uses only Home's exact public routing evidence,
// never the local model registry or the template's metadata model ID.
func homeApplyPatchCapabilityForModel(entries []homeModelEntry, manager *auth.Manager) codexmodels.ApplyPatchCapabilityForModelFunc {
	providersForModel := homeProvidersForModel(entries)
	return func(id string) bool {
		return manager.SupportsApplyPatchForProviders(providersForModel(id))
	}
}

// homeGrammarToolProvidersForModel returns Home's routing providers for an
// exact public model ID while vetoing any entry that has a non-text route
// (non-text model type, input/output modalities excluding text, or a non-text
// upstream target model).
func homeGrammarToolProvidersForModel(entries []homeModelEntry) codexmodels.ProvidersForModelFunc {
	baseProviders := homeProvidersForModel(entries)
	vetoed := make(map[string]bool)
	for _, entry := range entries {
		id := strings.TrimSpace(entry.id)
		if id == "" || vetoed[id] {
			continue
		}
		if homeEntryVetoesNativeGrammarTools(entry) {
			vetoed[id] = true
		}
	}
	return func(id string) []string {
		trimmed := strings.TrimSpace(id)
		if vetoed[trimmed] {
			return []string{""}
		}
		return baseProviders(trimmed)
	}
}

func homeEntryVetoesNativeGrammarTools(entry homeModelEntry) bool {
	if isHomeNonTextModelType(entry.modelType) {
		return true
	}
	if len(entry.routes) == 0 {
		if len(entry.supportedInputModalities) > 0 && !homeModalitiesContainText(entry.supportedInputModalities) {
			return true
		}
		if len(entry.supportedOutputModalities) > 0 && !homeModalitiesContainText(entry.supportedOutputModalities) {
			return true
		}
		if entry.metadataModelID != "" && homeModelTargetIsNonText(entry.metadataModelID) {
			return true
		}
		return false
	}
	for _, route := range entry.routes {
		if isHomeNonTextModelType(route.modelType) {
			return true
		}
		if route.hasInputModalities && !homeModalitiesContainText(route.supportedInputModalities) {
			return true
		}
		if route.hasOutputModalities && !homeModalitiesContainText(route.supportedOutputModalities) {
			return true
		}
		if route.metadataModelID != "" && homeModelTargetIsNonText(route.metadataModelID) {
			return true
		}
	}
	return false
}

func isHomeNonTextModelType(modelType string) bool {
	switch strings.ToLower(strings.TrimSpace(modelType)) {
	case registry.OpenAIImageModelType, "image", "video", "audio", "speech", "tts", "embedding":
		return true
	default:
		return false
	}
}

func homeModalitiesContainText(modalities []string) bool {
	for _, modality := range modalities {
		if strings.EqualFold(strings.TrimSpace(modality), "text") {
			return true
		}
	}
	return false
}

func homeModelTargetIsNonText(targetID string) bool {
	if codexmodels.IsNonTextModelID(targetID) {
		return true
	}
	if staticInfo := registry.LookupStaticModelInfoByChannel(targetID, "codex"); staticInfo != nil {
		if isHomeNonTextModelType(staticInfo.Type) {
			return true
		}
		if len(staticInfo.SupportedInputModalities) > 0 && !homeModalitiesContainText(staticInfo.SupportedInputModalities) {
			return true
		}
		if len(staticInfo.SupportedOutputModalities) > 0 && !homeModalitiesContainText(staticInfo.SupportedOutputModalities) {
			return true
		}
	}
	return false
}

// homeProvidersForModel returns Home's routing providers for an exact public
// model ID. An empty entry stands for an unknown route so it can veto support.
func homeProvidersForModel(entries []homeModelEntry) codexmodels.ProvidersForModelFunc {
	providersByID := make(map[string][]string, len(entries))
	for _, entry := range entries {
		id := strings.TrimSpace(entry.id)
		providersByID[id] = append(providersByID[id], entry.providers...)
		if len(entry.providers) == 0 {
			providersByID[id] = append(providersByID[id], "")
		}
		// The decoder omits empty section names from providers, but an unknown
		// route must still veto support when combined with a known section.
		for _, route := range entry.nativeCapabilityRoutes {
			if strings.TrimSpace(route.Provider) == "" {
				providersByID[id] = append(providersByID[id], "")
			}
		}
	}
	return func(id string) []string {
		return providersByID[strings.TrimSpace(id)]
	}
}

// homeToolSearchCapabilityForModel trusts Home's per-route tool_search flag and
// requires it on every route of the model. A Home that predates the flag never
// enables native tool search.
func homeToolSearchCapabilityForModel(entries []homeModelEntry) codexmodels.ToolSearchCapabilityForModelFunc {
	routesByID := make(map[string][]registry.NativeCapabilityRoute, len(entries))
	for _, entry := range entries {
		id := strings.TrimSpace(entry.id)
		routesByID[id] = append(routesByID[id], entry.nativeCapabilityRoutes...)
	}
	return func(id string) bool {
		routes := routesByID[strings.TrimSpace(id)]
		if len(routes) == 0 {
			return false
		}
		for _, route := range routes {
			if route.NativeCapabilities == nil || route.NativeCapabilities.ToolSearch == nil || !*route.NativeCapabilities.ToolSearch {
				return false
			}
		}
		return true
	}
}

func homeWebSearchCapabilityForModel(entries []homeModelEntry) codexmodels.WebSearchCapabilityForModelFunc {
	routesByID := make(map[string][]registry.NativeCapabilityRoute, len(entries))
	for _, entry := range entries {
		routesByID[entry.id] = append([]registry.NativeCapabilityRoute(nil), entry.nativeCapabilityRoutes...)
	}
	return func(id string) *bool {
		return registry.ResolveResponsesWebSearchCapability(routesByID[strings.TrimSpace(id)])
	}
}

func formatHomeCodexModel(entry homeModelEntry) map[string]any {
	model := map[string]any{
		"id":     entry.id,
		"object": "model",
	}
	if entry.created > 0 {
		model["created"] = entry.created
	}
	if entry.ownedBy != "" {
		model["owned_by"] = entry.ownedBy
	}
	for _, p := range entry.providers {
		if strings.EqualFold(p, "devin") {
			model["type"] = "devin"
			break
		}
	}
	if entry.displayName != "" {
		model["display_name"] = entry.displayName
		model["description"] = entry.displayName
	}
	if entry.contextLength > 0 {
		model["context_length"] = entry.contextLength
	}
	if entry.maxContextLength > 0 {
		model["max_context_length"] = entry.maxContextLength
	}
	if entry.maxCompletionTokens > 0 {
		model["max_completion_tokens"] = entry.maxCompletionTokens
	}
	if entry.thinking != nil {
		model["thinking"] = entry.thinking
	}
	if modalities, ok := resolveHomeCodexInputModalities(entry); ok {
		model["supportedInputModalities"] = modalities
	}
	return model
}

func resolveHomeCodexInputModalities(entry homeModelEntry) ([]string, bool) {
	if len(entry.routes) > 0 {
		var resolved []string
		hasResolved := false
		hasUndeclaredRoute := false
		hasKnownChannel := false
		entryID := strings.TrimSpace(entry.id)
		for _, route := range entry.routes {
			var mods []string
			hasMods := false
			channel := normalizeHomeProviderChannel(route.provider)
			if channel != "" {
				hasKnownChannel = true
			}
			routeMeta := strings.TrimSpace(route.metadataModelID)
			if route.hasInputModalities {
				mods = route.supportedInputModalities
				hasMods = true
			} else if channel != "" {
				lookupID := routeMeta
				if lookupID == "" {
					lookupID = entryID
				}
				if staticInfo := registry.LookupStaticModelInfoByChannel(lookupID, channel); staticInfo != nil && len(staticInfo.SupportedInputModalities) > 0 {
					mods = staticInfo.SupportedInputModalities
					hasMods = true
				}
			}
			if !hasMods {
				hasUndeclaredRoute = true
				continue
			}
			if !hasResolved {
				resolved = append([]string(nil), mods...)
				hasResolved = true
			} else {
				resolved = intersectHomeInputModalities(resolved, mods)
			}
		}
		if !hasResolved {
			if hasKnownChannel {
				return []string{"text", "image"}, true
			}
			return nil, false
		}
		if hasUndeclaredRoute {
			resolved = intersectHomeInputModalities(resolved, []string{"text", "image"})
		}
		return resolved, true
	}
	if len(entry.supportedInputModalities) > 0 {
		return append([]string(nil), entry.supportedInputModalities...), true
	}
	return nil, false
}

func intersectHomeInputModalities(a, b []string) []string {
	if len(a) == 0 || len(b) == 0 {
		return []string{}
	}
	bSet := make(map[string]struct{}, len(b))
	for _, item := range b {
		bSet[strings.ToLower(strings.TrimSpace(item))] = struct{}{}
	}
	out := make([]string, 0, len(a))
	seen := make(map[string]struct{}, len(a))
	for _, item := range a {
		key := strings.ToLower(strings.TrimSpace(item))
		if _, inB := bSet[key]; inB {
			if _, inSeen := seen[key]; !inSeen {
				seen[key] = struct{}{}
				out = append(out, item)
			}
		}
	}
	return out
}

func formatHomeCodexModelWithSettings(entry homeModelEntry, cfg *config.Config) map[string]any {
	model := formatHomeCodexModel(entry)
	if maxCtx := resolveHomeModelMaxContextLength(entry, cfg); maxCtx > 0 && maxCtx != entry.maxContextLength {
		model["max_context_length"] = maxCtx
	}
	return model
}

func normalizeHomeProviderChannel(provider string) string {
	channel := strings.ToLower(strings.TrimSpace(provider))
	switch channel {
	case "codex", "codex-free", "codex-plus", "codex-team", "codex-pro":
		return "codex"
	default:
		return channel
	}
}

func resolveHomeRouteMaxContextLength(modelID, metadataModelID, modelName, provider string, baseMaxContextLength int, cfg *config.Config) int {
	if cfg == nil || len(cfg.OAuthSettings) == 0 {
		return baseMaxContextLength
	}
	channel := normalizeHomeProviderChannel(provider)
	if channel == "" {
		return baseMaxContextLength
	}
	if channelSettings, okChannel := cfg.OAuthSettings[channel]; okChannel {
		if setting := config.ResolveOAuthModelSetting(channelSettings, modelID, metadataModelID, modelName); setting != nil && setting.MaxContextLength > 0 {
			return setting.MaxContextLength
		}
	}
	return baseMaxContextLength
}

func resolveHomeModelMaxContextLength(entry homeModelEntry, cfg *config.Config) int {
	if cfg == nil || len(cfg.OAuthSettings) == 0 {
		return entry.maxContextLength
	}
	if len(entry.routes) > 0 {
		routes := append([]homeModelRoute(nil), entry.routes...)
		sort.SliceStable(routes, func(i, j int) bool {
			ci := normalizeHomeProviderChannel(routes[i].provider)
			cj := normalizeHomeProviderChannel(routes[j].provider)
			if ci == "codex" && cj != "codex" {
				return true
			}
			if cj == "codex" && ci != "codex" {
				return false
			}
			return ci < cj
		})
		for _, route := range routes {
			channel := normalizeHomeProviderChannel(route.provider)
			if channelSettings, okChannel := cfg.OAuthSettings[channel]; okChannel {
				if setting := config.ResolveOAuthModelSetting(channelSettings, entry.id, route.metadataModelID, route.modelName); setting != nil && setting.MaxContextLength > 0 {
					return setting.MaxContextLength
				}
			}
		}
		return entry.maxContextLength
	}
	providers := append([]string(nil), entry.providers...)
	sort.SliceStable(providers, func(i, j int) bool {
		ci := normalizeHomeProviderChannel(providers[i])
		cj := normalizeHomeProviderChannel(providers[j])
		if ci == "codex" && cj != "codex" {
			return true
		}
		if cj == "codex" && ci != "codex" {
			return false
		}
		return ci < cj
	})
	for _, p := range providers {
		channel := normalizeHomeProviderChannel(p)
		if channelSettings, okChannel := cfg.OAuthSettings[channel]; okChannel {
			if setting := config.ResolveOAuthModelSetting(channelSettings, entry.id, entry.metadataModelID, entry.modelName); setting != nil && setting.MaxContextLength > 0 {
				return setting.MaxContextLength
			}
		}
	}
	return entry.maxContextLength
}

func (s *Server) loadMuseCodeHomeModels(c *gin.Context) ([]musecode.ModelInput, bool) {
	entries, ok := s.loadHomeModelEntries(c)
	if !ok {
		return nil, false
	}
	cfg := s.getConfig()
	inputs := make([]musecode.ModelInput, 0, len(entries))
	for _, entry := range entries {
		routes := make([]musecode.ModelRoute, 0, len(entry.routes))
		for _, route := range entry.routes {
			routeType := route.modelType
			if routeType == "" && route.provider == "openai-image" {
				routeType = "openai-image"
			}
			routes = append(routes, musecode.ModelRoute{
				Provider:                  route.provider,
				MetadataModelID:           route.metadataModelID,
				Created:                   route.created,
				OwnedBy:                   route.ownedBy,
				Type:                      routeType,
				DisplayName:               route.displayName,
				Description:               route.description,
				ContextLength:             route.contextLength,
				MaxContextLength:          resolveHomeRouteMaxContextLength(entry.id, route.metadataModelID, route.modelName, route.provider, route.maxContextLength, cfg),
				MaxCompletionTokens:       route.maxCompletionTokens,
				Thinking:                  route.thinking,
				ExplicitThinking:          route.hasThinking,
				SupportedInputModalities:  append([]string(nil), route.supportedInputModalities...),
				ExplicitInputModalities:   route.hasInputModalities,
				SupportedOutputModalities: append([]string(nil), route.supportedOutputModalities...),
				HasOutputModalities:       route.hasOutputModalities,
			})
		}
		modelType := entry.modelType
		if modelType == "" && len(entry.providers) == 1 && entry.providers[0] == "openai-image" {
			modelType = "openai-image"
		}
		metadataID := entry.metadataModelID
		if len(routes) > 0 {
			metadataID = ""
		}
		inputs = append(inputs, musecode.ModelInput{
			ID:                        entry.id,
			MetadataModelID:           metadataID,
			Created:                   entry.created,
			OwnedBy:                   entry.ownedBy,
			Type:                      modelType,
			DisplayName:               entry.displayName,
			Description:               entry.description,
			ContextLength:             entry.contextLength,
			MaxContextLength:          resolveHomeModelMaxContextLength(entry, cfg),
			MaxCompletionTokens:       entry.maxCompletionTokens,
			Thinking:                  entry.thinking,
			SupportedInputModalities:  append([]string(nil), entry.supportedInputModalities...),
			SupportedOutputModalities: append([]string(nil), entry.supportedOutputModalities...),
			Routes:                    routes,
		})
	}
	return inputs, true
}

func (s *Server) geminiModelsHandler(geminiHandler *gemini.GeminiAPIHandler) gin.HandlerFunc {
	return func(c *gin.Context) {
		if cfg := s.getConfig(); cfg != nil && cfg.Home.Enabled {
			s.handleHomeGeminiModels(c)
			return
		}

		geminiHandler.GeminiModels(c)
	}
}

func (s *Server) geminiGetHandler(geminiHandler *gemini.GeminiAPIHandler) gin.HandlerFunc {
	return func(c *gin.Context) {
		if cfg := s.getConfig(); cfg != nil && cfg.Home.Enabled {
			s.handleHomeGeminiModel(c)
			return
		}

		geminiHandler.GeminiGetHandler(c)
	}
}

type homeModelRoute struct {
	provider                  string
	modelName                 string
	metadataModelID           string
	created                   int64
	ownedBy                   string
	modelType                 string
	displayName               string
	description               string
	contextLength             int
	maxContextLength          int
	maxCompletionTokens       int
	thinking                  *registry.ThinkingSupport
	hasThinking               bool
	supportedInputModalities  []string
	hasInputModalities        bool
	supportedOutputModalities []string
	hasOutputModalities       bool
	generationMethods         []string
}

type homeModelEntry struct {
	id                        string
	supportsDecisions         bool
	modelName                 string
	metadataModelID           string
	created                   int64
	ownedBy                   string
	modelType                 string
	displayName               string
	description               string
	contextLength             int
	maxContextLength          int
	maxCompletionTokens       int
	thinking                  *registry.ThinkingSupport
	supportedInputModalities  []string
	supportedOutputModalities []string
	generationMethods         []string
	providers                 []string
	nativeCapabilityRoutes    []registry.NativeCapabilityRoute
	routes                    []homeModelRoute
}

func (s *Server) handleHomeModels(c *gin.Context) {
	entries, ok := s.loadHomeModelEntries(c)
	if !ok {
		return
	}

	isClaude := isAnthropicModelsRequest(c)

	if isClaude {
		cfg := s.getConfig()
		disableCloaking := cfg != nil && cfg.ClaudeCode.DisableCloakingModelList
		s.writeModelListResponse(c, "claude", claudemodels.BuildResponse(formatHomeClaudeModels(entries), disableCloaking))
		return
	}

	filtered := make([]map[string]any, 0, len(entries))
	for _, entry := range entries {
		model := map[string]any{
			"id":     entry.id,
			"object": "model",
		}
		if entry.created > 0 {
			model["created"] = entry.created
		}
		if entry.ownedBy != "" {
			model["owned_by"] = entry.ownedBy
		}
		filtered = append(filtered, model)
	}
	s.writeModelListResponse(c, "openai", gin.H{
		"object": "list",
		"data":   filtered,
	})
}

func formatHomeClaudeModels(entries []homeModelEntry) []map[string]any {
	out := make([]map[string]any, 0, len(entries))
	for _, entry := range entries {
		out = append(out, formatHomeClaudeModel(entry))
	}
	return out
}

func formatHomeClaudeModel(entry homeModelEntry) map[string]any {
	displayName := entry.displayName
	if displayName == "" {
		displayName = entry.id
	}
	maxInput := entry.contextLength
	if maxInput <= 0 {
		maxInput = registry.DefaultClaudeMaxInputTokens
	}
	maxOutput := entry.maxCompletionTokens
	if maxOutput <= 0 {
		maxOutput = registry.DefaultClaudeMaxOutputTokens
	}
	model := map[string]any{
		"id":               entry.id,
		"object":           "model",
		"owned_by":         entry.ownedBy,
		"type":             "model",
		"display_name":     displayName,
		"max_input_tokens": maxInput,
		"max_tokens":       maxOutput,
	}
	if entry.created > 0 {
		model["created_at"] = time.Unix(entry.created, 0).UTC().Format(time.RFC3339)
	}
	return model
}

func (s *Server) handleHomeGeminiModels(c *gin.Context) {
	entries, ok := s.loadHomeModelEntries(c)
	if !ok {
		return
	}

	s.writeModelListResponse(c, "gemini", gin.H{
		"models": formatHomeGeminiModels(entries),
	})
}

func (s *Server) handleHomeGeminiModel(c *gin.Context) {
	entries, ok := s.loadHomeModelEntries(c)
	if !ok {
		return
	}

	action := strings.TrimPrefix(c.Param("action"), "/")
	action = strings.TrimSpace(action)
	for _, entry := range entries {
		if homeGeminiModelMatches(entry, action) {
			c.JSON(http.StatusOK, formatHomeGeminiModel(entry))
			return
		}
	}

	c.JSON(http.StatusNotFound, handlers.ErrorResponse{
		Error: handlers.ErrorDetail{
			Message: "Not Found",
			Type:    "not_found",
		},
	})
}

func (s *Server) loadHomeModelEntries(c *gin.Context) ([]homeModelEntry, bool) {
	if s == nil || c == nil || c.Request == nil {
		return nil, false
	}
	client := home.Current()
	if client == nil {
		c.JSON(http.StatusServiceUnavailable, handlers.ErrorResponse{
			Error: handlers.ErrorDetail{
				Message: "home control center unavailable",
				Type:    "server_error",
			},
		})
		return nil, false
	}

	raw, errGet := client.GetModels(c.Request.Context(), c.Request.Header, c.Request.URL.Query())
	if errGet != nil {
		c.JSON(http.StatusBadGateway, handlers.ErrorResponse{
			Error: handlers.ErrorDetail{
				Message: errGet.Error(),
				Type:    "server_error",
			},
		})
		return nil, false
	}

	if statusCode, ok := homeModelsAuthStatus(raw); ok {
		c.JSON(statusCode, handlers.ErrorResponse{
			Error: handlers.ErrorDetail{
				Message: homeModelsErrorMessage(raw),
				Type:    "authentication_error",
			},
		})
		return nil, false
	}

	entries, errDecode := decodeHomeModels(raw)
	if errDecode != nil {
		c.JSON(http.StatusBadGateway, handlers.ErrorResponse{
			Error: handlers.ErrorDetail{
				Message: errDecode.Error(),
				Type:    "server_error",
			},
		})
		return nil, false
	}

	return entries, true
}

func formatHomeGeminiModels(entries []homeModelEntry) []map[string]any {
	out := make([]map[string]any, 0, len(entries))
	for _, entry := range entries {
		out = append(out, formatHomeGeminiModel(entry))
	}
	return out
}

func formatHomeGeminiModel(entry homeModelEntry) map[string]any {
	name := entry.id
	if !strings.HasPrefix(name, "models/") {
		name = "models/" + name
	}
	displayName := entry.displayName
	if displayName == "" {
		displayName = entry.id
	}
	model := map[string]any{
		"name":                       name,
		"displayName":                displayName,
		"description":                displayName,
		"supportedGenerationMethods": homeGeminiModelGenerationMethods(entry),
	}
	if entry.contextLength > 0 {
		model["inputTokenLimit"] = entry.contextLength
	}
	if entry.maxCompletionTokens > 0 {
		model["outputTokenLimit"] = entry.maxCompletionTokens
	}
	return model
}

// homeGeminiModelGenerationMethods resolves the advertised generation methods for a Home
// catalog entry. Home does not carry them today, so native actions (embeddings, decisions)
// fall back to the local static catalog; chat models keep the historical generateContent.
func homeGeminiModelGenerationMethods(entry homeModelEntry) []string {
	if methods := registry.NativeModelGenerationMethods(entry.generationMethods); len(methods) > 0 {
		return methods
	}
	// The static fallback only knows Gemini and AI Studio support these actions. If every
	// recorded Home route belongs to another provider (Vertex answers 501 for native
	// actions), advertising them would promise a call that cannot execute.
	if !homeEntrySupportsNativeActions(entry) {
		return []string{"generateContent"}
	}
	// Home entries may be aliases, so probe the alias ID, the canonical model name, and the
	// metadata model ID before giving up on the local static catalog.
	for _, candidate := range []string{entry.id, entry.modelName, entry.metadataModelID} {
		modelID := strings.TrimPrefix(strings.TrimSpace(candidate), "models/")
		if modelID == "" {
			continue
		}
		for _, channel := range []string{"gemini", "gemini-interactions", "aistudio"} {
			staticInfo := registry.LookupStaticModelInfoByChannel(modelID, channel)
			if staticInfo == nil {
				continue
			}
			if methods := registry.NativeModelGenerationMethods(staticInfo.SupportedGenerationMethods); len(methods) > 0 {
				return methods
			}
		}
	}
	return []string{"generateContent"}
}

// homeEntrySupportsNativeActions reports whether every recorded Home provider can serve
// native Gemini actions. An entry without provider information is left to the caller.
func homeEntrySupportsNativeActions(entry homeModelEntry) bool {
	for _, provider := range entry.providers {
		switch strings.ToLower(strings.TrimSpace(provider)) {
		case "", "gemini", "gemini-interactions", "aistudio":
		default:
			return false
		}
	}
	return true
}

func homeGeminiModelMatches(entry homeModelEntry, action string) bool {
	id := strings.TrimSpace(entry.id)
	if id == "" || action == "" {
		return false
	}
	normalizedAction := strings.TrimPrefix(action, "models/")
	normalizedID := strings.TrimPrefix(id, "models/")
	return action == id || action == "models/"+id || normalizedAction == normalizedID
}

// homeModelsAuthStatus inspects a home models response for an authentication/error envelope.
// It returns the HTTP status code to surface (401 for credential issues, 502 otherwise)
// and true when the payload is an error response rather than model data.
func homeModelsAuthStatus(raw []byte) (int, bool) {
	errType := homeModelsErrorType(raw)
	if errType == "" {
		return 0, false
	}
	if errType == "no_credentials" || errType == "invalid_credential" {
		return http.StatusUnauthorized, true
	}
	return http.StatusBadGateway, true
}

func homeModelsErrorType(raw []byte) string {
	top, ok := unmarshalHomeModelsTopLevel(raw)
	if !ok {
		return ""
	}
	rawErr, exists := top["error"]
	if !exists {
		return ""
	}
	var errObj struct {
		Type string `json:"type"`
	}
	if errUnmarshal := json.Unmarshal(rawErr, &errObj); errUnmarshal != nil {
		return ""
	}
	return strings.TrimSpace(errObj.Type)
}

func homeModelsErrorMessage(raw []byte) string {
	top, ok := unmarshalHomeModelsTopLevel(raw)
	if !ok {
		return "home models request failed"
	}
	rawErr, exists := top["error"]
	if !exists {
		return "home models request failed"
	}
	var errObj struct {
		Message string `json:"message"`
	}
	if errUnmarshal := json.Unmarshal(rawErr, &errObj); errUnmarshal != nil {
		return "home models request failed"
	}
	if msg := strings.TrimSpace(errObj.Message); msg != "" {
		return msg
	}
	return "home models request failed"
}

func unmarshalHomeModelsTopLevel(raw []byte) (map[string]json.RawMessage, bool) {
	if len(raw) == 0 {
		return nil, false
	}
	var top map[string]json.RawMessage
	if errUnmarshal := json.Unmarshal(raw, &top); errUnmarshal != nil {
		return nil, false
	}
	return top, true
}

func decodeHomeModels(raw []byte) ([]homeModelEntry, error) {
	if len(raw) == 0 {
		return nil, fmt.Errorf("home models payload is empty")
	}

	var bySection map[string][]map[string]any
	if err := json.Unmarshal(raw, &bySection); err != nil {
		return nil, fmt.Errorf("parse home models payload: %w", err)
	}
	if bySection == nil {
		return nil, fmt.Errorf("home models payload is not an object")
	}
	// The error envelope must never be interpreted as a provider model section.
	if _, hasError := bySection["error"]; hasError {
		return nil, fmt.Errorf("home models payload contains an error envelope")
	}

	sections := make([]string, 0, len(bySection))
	for section := range bySection {
		sections = append(sections, section)
	}
	sort.Strings(sections)

	indexByID := make(map[string]int)
	out := make([]homeModelEntry, 0, 256)
	hasModelRecords := false
	for _, section := range sections {
		models := bySection[section]
		if models == nil {
			return nil, fmt.Errorf("home models section %q is null", section)
		}
		hasModelRecords = hasModelRecords || len(models) > 0
		provider := strings.ToLower(strings.TrimSpace(section))
		for _, model := range models {
			rawName, _ := model["name"].(string)
			rawName = strings.TrimSpace(rawName)
			trimmedName := strings.TrimPrefix(rawName, "models/")
			id, _ := model["id"].(string)
			id = strings.TrimSpace(id)
			if id == "" {
				id = trimmedName
			}
			if id == "" {
				continue
			}
			supportsDecisions, _ := model["supports_decisions"].(bool)
			metadataModelID := ""
			if trimmedName != "" && trimmedName != id {
				metadataModelID = trimmedName
			}
			nativeCapabilities := homeModelNativeCapabilities(model)
			route := registry.NativeCapabilityRoute{
				Provider:           provider,
				NativeCapabilities: nativeCapabilities,
			}
			created := homeModelInt64Value(model, "created")
			ownedBy, _ := model["owned_by"].(string)
			ownedBy = strings.TrimSpace(ownedBy)
			modelType, _ := model["type"].(string)
			modelType = strings.TrimSpace(modelType)
			displayName, _ := model["display_name"].(string)
			displayName = strings.TrimSpace(displayName)
			if displayName == "" {
				displayName, _ = model["displayName"].(string)
				displayName = strings.TrimSpace(displayName)
			}
			description, _ := model["description"].(string)
			description = strings.TrimSpace(description)
			contextLength := int(homeModelInt64Value(model, "context_length", "contextLength", "inputTokenLimit", "max_input_tokens"))
			maxContextLength := int(homeModelInt64Value(model, "max_context_length", "maxContextLength"))
			maxCompletionTokens := int(homeModelInt64Value(model, "max_completion_tokens", "maxCompletionTokens", "outputTokenLimit", "max_tokens"))
			thinking, hasThinking := homeModelThinkingSupport(model)
			inputModalities, hasInputModalities := homeModelStringSlice(model, "supportedInputModalities", "supported_input_modalities")
			outputModalities, hasOutputModalities := homeModelStringSlice(model, "supportedOutputModalities", "supported_output_modalities")
			generationMethods, _ := homeModelStringSlice(model, "supportedGenerationMethods", "supported_generation_methods")
			modelRoute := homeModelRoute{
				provider:                  provider,
				modelName:                 rawName,
				metadataModelID:           metadataModelID,
				created:                   created,
				ownedBy:                   ownedBy,
				modelType:                 modelType,
				displayName:               displayName,
				description:               description,
				contextLength:             contextLength,
				maxContextLength:          maxContextLength,
				maxCompletionTokens:       maxCompletionTokens,
				thinking:                  thinking,
				hasThinking:               hasThinking,
				supportedInputModalities:  inputModalities,
				hasInputModalities:        hasInputModalities,
				supportedOutputModalities: outputModalities,
				hasOutputModalities:       hasOutputModalities,
				generationMethods:         generationMethods,
			}

			if index, ok := indexByID[id]; ok {
				out[index].supportsDecisions = out[index].supportsDecisions || supportsDecisions
				out[index].providers = appendUniqueHomeProvider(out[index].providers, provider)
				out[index].nativeCapabilityRoutes = append(out[index].nativeCapabilityRoutes, route)
				out[index].routes = append(out[index].routes, modelRoute)
				if out[index].modelName == "" && rawName != "" {
					out[index].modelName = rawName
				}
				if out[index].metadataModelID == "" && metadataModelID != "" {
					out[index].metadataModelID = metadataModelID
				}
				if out[index].created <= 0 && created > 0 {
					out[index].created = created
				}
				if out[index].ownedBy == "" && ownedBy != "" {
					out[index].ownedBy = ownedBy
				}
				if out[index].modelType == "" && modelType != "" {
					out[index].modelType = modelType
				}
				if out[index].displayName == "" && displayName != "" {
					out[index].displayName = displayName
				}
				if out[index].description == "" && description != "" {
					out[index].description = description
				}
				if out[index].contextLength <= 0 && contextLength > 0 {
					out[index].contextLength = contextLength
				}
				if out[index].maxContextLength <= 0 && maxContextLength > 0 {
					out[index].maxContextLength = maxContextLength
				}
				if out[index].maxCompletionTokens <= 0 && maxCompletionTokens > 0 {
					out[index].maxCompletionTokens = maxCompletionTokens
				}
				if out[index].thinking == nil && thinking != nil {
					out[index].thinking = thinking
				}
				if len(out[index].supportedInputModalities) == 0 && len(inputModalities) > 0 {
					out[index].supportedInputModalities = inputModalities
				}
				if len(out[index].supportedOutputModalities) == 0 && len(outputModalities) > 0 {
					out[index].supportedOutputModalities = outputModalities
				}
				if len(out[index].generationMethods) == 0 && len(generationMethods) > 0 {
					out[index].generationMethods = generationMethods
				}
				continue
			}

			indexByID[id] = len(out)
			out = append(out, homeModelEntry{
				id:                        id,
				supportsDecisions:         supportsDecisions,
				modelName:                 rawName,
				metadataModelID:           metadataModelID,
				created:                   created,
				ownedBy:                   ownedBy,
				modelType:                 modelType,
				displayName:               displayName,
				description:               description,
				contextLength:             contextLength,
				maxContextLength:          maxContextLength,
				maxCompletionTokens:       maxCompletionTokens,
				thinking:                  thinking,
				supportedInputModalities:  inputModalities,
				supportedOutputModalities: outputModalities,
				generationMethods:         generationMethods,
				providers:                 appendUniqueHomeProvider(nil, provider),
				nativeCapabilityRoutes:    []registry.NativeCapabilityRoute{route},
				routes:                    []homeModelRoute{modelRoute},
			})
		}
	}

	sort.Slice(out, func(i, j int) bool { return out[i].id < out[j].id })
	// An empty catalog is valid when the client's access scopes have no routes.
	// Non-empty sections with no usable model IDs still indicate malformed data.
	if len(out) == 0 && hasModelRecords {
		return nil, fmt.Errorf("home models payload contains no models")
	}
	return out, nil
}

func homeModelNativeCapabilities(model map[string]any) *registry.NativeCapabilities {
	raw, ok := model["native_capabilities"].(map[string]any)
	if !ok {
		return nil
	}
	capabilities := &registry.NativeCapabilities{}
	if webSearch, okWebSearch := raw["web_search"].(bool); okWebSearch {
		capabilities.WebSearch = &webSearch
	}
	if toolSearch, okToolSearch := raw["tool_search"].(bool); okToolSearch {
		capabilities.ToolSearch = &toolSearch
	}
	return capabilities
}

func appendUniqueHomeProvider(providers []string, provider string) []string {
	if provider == "" {
		return providers
	}
	for _, existing := range providers {
		if existing == provider {
			return providers
		}
	}
	return append(providers, provider)
}

func homeModelThinkingSupport(model map[string]any) (*registry.ThinkingSupport, bool) {
	raw, exists := model["thinking"]
	if !exists {
		return nil, false
	}
	if raw == nil {
		return nil, true
	}
	data, errMarshal := json.Marshal(raw)
	if errMarshal != nil {
		return nil, true
	}
	var thinking registry.ThinkingSupport
	if errUnmarshal := json.Unmarshal(data, &thinking); errUnmarshal != nil {
		return nil, true
	}
	return &thinking, true
}

func homeModelStringSlice(model map[string]any, keys ...string) ([]string, bool) {
	for _, key := range keys {
		raw, exists := model[key]
		if !exists {
			continue
		}
		if raw == nil {
			continue
		}
		switch typed := raw.(type) {
		case []string:
			return append([]string(nil), typed...), true
		case []any:
			out := make([]string, 0, len(typed))
			for _, item := range typed {
				if s, ok := item.(string); ok {
					s = strings.TrimSpace(s)
					if s != "" {
						out = append(out, s)
					}
				}
			}
			return out, true
		}
	}
	return nil, false
}

func homeModelInt64Value(model map[string]any, keys ...string) int64 {
	for _, key := range keys {
		switch value := model[key].(type) {
		case float64:
			return int64(value)
		case int64:
			return value
		case int:
			return int64(value)
		case json.Number:
			if n, errInt := value.Int64(); errInt == nil {
				return n
			}
		case string:
			if n, errParse := strconv.ParseInt(strings.TrimSpace(value), 10, 64); errParse == nil {
				return n
			}
		}
	}
	return 0
}
