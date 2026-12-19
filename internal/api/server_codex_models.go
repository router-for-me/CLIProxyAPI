package api

import (
	"context"
	"io"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	log "github.com/sirupsen/logrus"
)

// codexModelsUpstreamURL is the ChatGPT Codex backend model catalog endpoint.
const codexModelsUpstreamURL = "https://chatgpt.com/backend-api/codex/models"

// codexModelsForwardHeaders are client headers that may affect the upstream catalog response.
var codexModelsForwardHeaders = []string{"Originator", "Version", "User-Agent", "If-None-Match", "X-Client-Request-Id"}

// codexModels serves GET /backend-api/codex/models for native Codex clients.
//
// A Codex client whose provider base URL ends in /backend-api/codex loads its model catalog
// (model list, per-model instructions and tool metadata) from this path. When a Codex OAuth
// credential is available, the request is forwarded to the ChatGPT Codex backend, so the client
// receives the same catalog and ETag as a direct connection. Otherwise, or when the upstream
// request fails, the locally built catalog served by fallback is used.
func (s *Server) codexModels(fallback gin.HandlerFunc) gin.HandlerFunc {
	return func(c *gin.Context) {
		if s.forwardCodexModels(c) {
			return
		}
		fallback(c)
	}
}

// forwardCodexModels proxies the catalog request upstream. It returns false, without writing a
// response, when the caller should serve the local catalog instead.
func (s *Server) forwardCodexModels(c *gin.Context) bool {
	if s == nil || s.handlers == nil || s.handlers.AuthManager == nil || s.handlers.AuthManager.HomeEnabled() {
		return false
	}
	// Plugins may rewrite model lists; the local catalog passes through their interceptors.
	if s.handlers.HasResponseInterceptors() {
		return false
	}
	manager := s.handlers.AuthManager
	ctx := context.WithValue(c.Request.Context(), "gin", c)
	selected, err := manager.SelectAuthWithCredentialPolicy(ctx, "codex", "", auth.CredentialPolicyCodexModelsV1, coreexecutor.Options{Headers: c.Request.Header.Clone()})
	if err != nil || selected == nil {
		return false
	}
	cfg := s.getConfig()
	// With force-model-prefix, a prefixed credential serves only <prefix>/<model> IDs,
	// which the upstream catalog does not list.
	if cfg != nil && cfg.ForceModelPrefix && strings.TrimSpace(selected.Prefix) != "" {
		return false
	}

	upstreamURL := codexModelsUpstreamURL
	if rawQuery := c.Request.URL.RawQuery; rawQuery != "" {
		upstreamURL += "?" + rawQuery
	}
	headers := make(http.Header)
	headers.Set("Accept", "application/json")
	headers.Set("Originator", "codex_cli_rs")
	for _, name := range codexModelsForwardHeaders {
		if value := strings.TrimSpace(c.GetHeader(name)); value != "" {
			headers.Set(name, value)
		}
	}
	if accountID, ok := selected.Metadata["account_id"].(string); ok && strings.TrimSpace(accountID) != "" {
		headers.Set("Chatgpt-Account-Id", accountID)
	}
	req, err := manager.NewHttpRequest(ctx, selected, http.MethodGet, upstreamURL, nil, headers)
	if err != nil {
		log.WithError(err).Warn("codex models: failed to build upstream request, serving local catalog")
		return false
	}

	authType, authValue := selected.AccountInfo()
	helps.RecordAPIRequest(ctx, cfg, helps.UpstreamRequestLog{
		URL:       upstreamURL,
		Method:    http.MethodGet,
		Headers:   req.Header.Clone(),
		Provider:  "codex",
		AuthID:    selected.ID,
		AuthLabel: selected.Label,
		AuthType:  authType,
		AuthValue: authValue,
	})
	resp, err := manager.HttpRequest(ctx, selected, req)
	if err != nil {
		helps.RecordAPIResponseError(ctx, cfg, err)
		log.WithError(err).Warn("codex models: upstream request failed, serving local catalog")
		return false
	}
	helps.RecordAPIResponseMetadata(ctx, cfg, resp.StatusCode, resp.Header.Clone())
	// A credential may request compression through custom headers; forward plain JSON.
	decoded, err := helps.DecodeResponseBody(resp.Body, resp.Header)
	if err != nil {
		helps.RecordAPIResponseError(ctx, cfg, err)
		log.WithError(err).Warn("codex models: failed to decode upstream response, serving local catalog")
		return false
	}
	defer func() {
		if errClose := decoded.Close(); errClose != nil {
			log.Errorf("codex models: close response body error: %v", errClose)
		}
	}()
	body, err := io.ReadAll(io.LimitReader(decoded, 32<<20))
	helps.AppendAPIResponseChunk(ctx, cfg, body)
	if err != nil {
		helps.RecordAPIResponseError(ctx, cfg, err)
		log.WithError(err).Warn("codex models: failed to read upstream response, serving local catalog")
		return false
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNotModified {
		log.WithField("status", resp.StatusCode).Warnf("codex models: upstream request failed, serving local catalog: %s", logging.SafeDiagnosticForLog(string(body)))
		return false
	}

	logging.SetGinCPATraceID(c, selected.EnsureIndex())
	for _, name := range []string{"Content-Type", "ETag", "Cache-Control"} {
		if value := resp.Header.Get(name); value != "" {
			c.Header(name, value)
		}
	}
	c.Status(resp.StatusCode)
	if resp.StatusCode == http.StatusOK {
		_, _ = c.Writer.Write(body)
	}
	return true
}
