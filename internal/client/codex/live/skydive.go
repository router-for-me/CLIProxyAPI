package live

import (
	"context"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"strings"
	"sync"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/clienterror"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	log "github.com/sirupsen/logrus"
)

const (
	upstreamSkydiveURL = "https://chatgpt.com/realtime/sd"
	// skydiveSchedulingModel is the model used for credential scheduling. Skydive sessions
	// carry no model and draw on the same ChatGPT plan allowance as Codex Live.
	skydiveSchedulingModel      = defaultLiveModel
	defaultSkydiveUserAgent     = "Skydive/1.0 (macOS) SkydiveEvents/1"
	defaultSkydiveClientVersion = "26.1213.1002518"
)

var skydiveProtocolHeaders = []string{
	"User-Agent",
	"OAI-Client-Version",
}

// HandleSkydive forwards a Skydive WebRTC signaling request to ChatGPT with a scheduled
// Codex OAuth credential. Only the offer/answer exchange passes through this process:
// the screen video, audio and command DataChannel connect directly between the client
// and the upstream media servers named in the SDP answer.
func (h *Handler) HandleSkydive(c *gin.Context) {
	if h == nil || h.authManager == nil {
		writeSkydiveError(c, http.StatusServiceUnavailable, "Codex auth manager unavailable")
		return
	}

	body, errRead := readBody(c.Request.Body)
	if errRead != nil {
		status := clienterror.HTTPStatusFromErrorOr(errRead, http.StatusBadRequest)
		if errors.Is(errRead, errBodyTooLarge) {
			status = http.StatusRequestEntityTooLarge
		}
		writeSkydiveError(c, status, errRead.Error())
		return
	}
	if errValidate := validateSkydiveRequest(body, c.GetHeader("Content-Type")); errValidate != nil {
		writeSkydiveError(c, http.StatusBadRequest, errValidate.Error())
		return
	}
	runtimeConfig := h.currentConfig()

	ctx := context.WithValue(c.Request.Context(), "gin", c)
	selectionOpts := coreexecutor.Options{
		Headers:         liveSelectionHeaders(c),
		OriginalRequest: body,
	}
	ctx = handlers.EnrichContextWithSessionHierarchy(ctx, selectionOpts.Headers, body, nil)
	selection, selected, errSelect := h.selectOAuth(ctx, skydiveSchedulingModel, selectionOpts)
	if errSelect != nil {
		writeSkydiveSelectionError(c, errSelect)
		return
	}
	if selected == nil {
		if selection != nil {
			selection.End("missing_auth")
		}
		writeSkydiveError(c, http.StatusServiceUnavailable, "Codex auth unavailable")
		return
	}
	if selection != nil {
		attemptCtx, releaseAttempt, errAttempt := selection.AttemptContext(ctx)
		if errAttempt != nil {
			selection.End("attempt_bind_failed")
			writeSkydiveError(c, http.StatusServiceUnavailable, errAttempt.Error())
			return
		}
		ctx = attemptCtx
		defer releaseAttempt()
		// Signaling is one request. The media session that follows never touches this
		// process, so the selection is released as soon as the answer is written.
		defer func() {
			if selection.Active() {
				selection.End("request_closed")
			}
		}()
	}
	logging.SetGinCPATraceID(c, selected.EnsureIndex())

	headers := skydiveRequestHeaders(c.Request.Header)
	setAccountHeader(headers, selected)
	req, errRequest := h.authManager.NewHttpRequest(ctx, selected, http.MethodPost, upstreamSkydiveURL, body, headers)
	if errRequest != nil {
		writeSkydiveError(c, clienterror.HTTPStatusFromErrorOr(errRequest, http.StatusBadGateway), errRequest.Error())
		return
	}
	authType, authValue := selected.AccountInfo()
	helps.RecordAPIRequest(ctx, runtimeConfig, helps.UpstreamRequestLog{
		URL:       upstreamSkydiveURL,
		Method:    http.MethodPost,
		Headers:   headersForLogging(req.Header),
		Body:      body,
		Provider:  "codex",
		AuthID:    selected.ID,
		AuthLabel: selected.Label,
		AuthType:  authType,
		AuthValue: authValue,
	})
	resp, errRequest := h.authManager.HttpRequest(ctx, selected, req)
	if errRequest != nil {
		helps.RecordAPIResponseError(ctx, runtimeConfig, errRequest)
		writeSkydiveError(c, clienterror.HTTPStatusFromErrorOr(errRequest, http.StatusBadGateway), errRequest.Error())
		return
	}
	var closeResponseOnce sync.Once
	closeResponseBody := func() error {
		var errClose error
		closeResponseOnce.Do(func() {
			errClose = resp.Body.Close()
			if errClose != nil {
				log.Errorf("codex skydive: close response body error: %v", errClose)
			}
		})
		return errClose
	}
	defer func() { _ = closeResponseBody() }()
	if selection != nil {
		if errBind := selection.Bind(closeResponseBody); errBind != nil {
			if resp.StatusCode == http.StatusUnauthorized {
				h.authManager.ReportHomeUnauthorized(ctx, selected, "codex", skydiveSchedulingModel)
			}
			writeSkydiveError(c, http.StatusServiceUnavailable, errBind.Error())
			return
		}
	}

	responseHeaders := callResponseHeaders(resp.Header)
	responseHeaders.Del("Location")
	helps.RecordAPIResponseMetadata(ctx, runtimeConfig, resp.StatusCode, responseHeaders)
	responseBody, errResponse := readLimitedBody(resp.Body)
	helps.AppendAPIResponseChunk(ctx, runtimeConfig, responseBody)
	if selection != nil && resp.StatusCode == http.StatusUnauthorized {
		h.authManager.ReportHomeUnauthorized(ctx, selected, "codex", skydiveSchedulingModel, responseBody)
	}
	if errResponse != nil {
		helps.RecordAPIResponseError(ctx, runtimeConfig, errResponse)
		message := "Failed to read Skydive response"
		if errors.Is(errResponse, errBodyTooLarge) {
			message = "Skydive response body too large"
		}
		writeSkydiveError(c, http.StatusBadGateway, message)
		return
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		log.WithField("status", resp.StatusCode).Warnf("codex skydive upstream request failed: %s", logging.SafeDiagnosticForLog(string(responseBody)))
	}
	writeResponseHeaders(c.Writer.Header(), responseHeaders)
	c.Status(resp.StatusCode)
	if _, errWrite := c.Writer.Write(responseBody); errWrite != nil {
		helps.RecordAPIResponseError(ctx, runtimeConfig, errWrite)
		log.WithError(errWrite).Warn("codex skydive: write response body failed")
	}
}

// validateSkydiveRequest rejects requests that are not a Skydive WebRTC offer before a
// credential is scheduled for them.
func validateSkydiveRequest(body []byte, contentType string) error {
	if strings.TrimSpace(contentType) != "" {
		mediaType, _, errMediaType := mime.ParseMediaType(contentType)
		if errMediaType != nil || !strings.EqualFold(mediaType, "application/json") {
			return errors.New("Skydive requests must be application/json")
		}
	}
	var payload struct {
		Session struct {
			Type string `json:"type"`
		} `json:"session"`
		Transport struct {
			Type string `json:"type"`
			SDP  string `json:"sdp"`
		} `json:"transport"`
	}
	if errUnmarshal := json.Unmarshal(body, &payload); errUnmarshal != nil {
		return fmt.Errorf("failed to decode Skydive request: %w", errUnmarshal)
	}
	if payload.Session.Type != "skydive" {
		return errors.New("Skydive requests require session.type \"skydive\"")
	}
	if payload.Transport.Type != "webrtc" {
		return errors.New("Skydive requests require transport.type \"webrtc\"")
	}
	if strings.TrimSpace(payload.Transport.SDP) == "" {
		return errors.New("Skydive requests require an SDP offer in transport.sdp")
	}
	return nil
}

// skydiveRequestHeaders keeps the client identity headers Skydive reads and fills in the
// desktop client's values when the downstream client sent none.
func skydiveRequestHeaders(source http.Header) http.Header {
	headers := make(http.Header)
	for _, name := range skydiveProtocolHeaders {
		for _, value := range source.Values(name) {
			headers.Add(name, value)
		}
	}
	if !strings.HasPrefix(headers.Get("User-Agent"), "Skydive/") {
		headers.Set("User-Agent", defaultSkydiveUserAgent)
	}
	if strings.TrimSpace(headers.Get("OAI-Client-Version")) == "" {
		headers.Set("OAI-Client-Version", defaultSkydiveClientVersion)
	}
	headers.Set("Accept", "application/json")
	headers.Set("Content-Type", "application/json")
	return headers
}

// writeSkydiveError reports a proxy-side failure in the error shape Skydive itself uses.
func writeSkydiveError(c *gin.Context, status int, message string) {
	errorType := "api_error"
	if status >= http.StatusBadRequest && status < http.StatusInternalServerError {
		errorType = "invalid_request_error"
	}
	writeRealtimeError(c, status, message, errorType, "skydive_request_failed")
}

func writeSkydiveSelectionError(c *gin.Context, err error) {
	status := clienterror.HTTPStatusFromErrorOr(err, http.StatusServiceUnavailable)
	for _, value := range auth.SafeResponseHeaders(err).Values("Retry-After") {
		c.Writer.Header().Add("Retry-After", value)
	}
	writeSkydiveError(c, status, err.Error())
}
