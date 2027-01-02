package api

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/client/livews"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/clienterror"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	log "github.com/sirupsen/logrus"
)

// Gemini clients send the model only after the WebSocket upgrade.
func (s *Server) handleGeminiLive(c *gin.Context) {
	manager := s.handlers.AuthManager
	if manager == nil {
		c.AbortWithStatus(http.StatusServiceUnavailable)
		return
	}
	if !websocket.IsWebSocketUpgrade(c.Request) {
		c.Header("Upgrade", "websocket")
		c.AbortWithStatus(http.StatusUpgradeRequired)
		return
	}
	downstream, errUpgrade := livews.Upgrader.Upgrade(c.Writer, c.Request, nil)
	if errUpgrade != nil {
		return
	}
	defer livews.CloseFunc("downstream", downstream)()
	kind, setup, errRead := downstream.ReadMessage()
	if errRead != nil {
		return
	}
	doc := ojson.NewDoc(setup)
	model := doc.Get("setup.model")
	requested := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(model.String()), "models/"))
	if !ojson.ValidBytes(setup) || model.Type != ojson.String || requested == "" {
		closeGeminiLive(downstream, http.StatusBadRequest, "Expected setup.model")
		return
	}

	ctx := coreexecutor.WithDownstreamWebsocket(context.WithValue(c.Request.Context(), "gin", c))
	opts := coreexecutor.Options{
		Stream:          true,
		SourceFormat:    translator.FormatGemini,
		Headers:         c.Request.Header,
		OriginalRequest: setup,
		Metadata: map[string]any{
			coreexecutor.CallerScopeMetadataKey:    handlers.RequestCallerScope(c),
			coreexecutor.RequestPathMetadataKey:    c.FullPath(),
			coreexecutor.RequestedModelMetadataKey: requested,
			coreexecutor.RequestIDMetadataKey:      logging.GetRequestID(ctx),
		},
	}
	ctx = handlers.EnrichContextWithSessionHierarchy(ctx, opts.Headers, setup, opts.Metadata)
	selected, errSelect := manager.SelectAuthByKind(ctx, "gemini", requested, auth.AuthKindAPIKey, opts)
	if errSelect != nil {
		closeGeminiLive(downstream, clienterror.HTTPStatusFromErrorOr(errSelect, http.StatusServiceUnavailable), "Gemini credential unavailable")
		return
	}
	logging.SetGinCPATraceID(c, selected.EnsureIndex())
	executionModel := strings.TrimPrefix(manager.ResolveExecutionModel(selected, requested), "models/")
	upstreamModel := thinking.ParseSuffix(executionModel).ModelName
	if errThinking := applyGeminiLiveThinking(ctx, doc, executionModel); errThinking != nil {
		closeGeminiLive(downstream, http.StatusBadRequest, "Invalid thinking configuration")
		return
	}
	if errSet := doc.Set("setup.model", "models/"+upstreamModel); errSet != nil {
		closeGeminiLive(downstream, http.StatusBadRequest, "Invalid setup.model")
		return
	}
	cfg := s.getConfig()
	helps.ApplyPayloadConfigWithRequestDoc(cfg, upstreamModel, "gemini", "gemini", "", doc, setup, requested, c.FullPath(), opts.Headers)

	// Build a fresh handshake. The client's headers and query may both contain proxy credentials.
	req, errPrepare := manager.NewHttpRequest(ctx, selected, http.MethodGet, executor.ResolveGeminiBaseURL(selected)+c.FullPath(), nil, nil)
	if errPrepare != nil || req.Header.Get("X-Goog-Api-Key") == "" {
		closeGeminiLive(downstream, http.StatusInternalServerError, "Cannot prepare Gemini handshake")
		return
	}
	switch req.URL.Scheme {
	case "https":
		req.URL.Scheme = "wss"
	case "http":
		req.URL.Scheme = "ws"
	}
	target := req.URL.String()
	helps.RecordAPIWebsocketRequest(ctx, cfg, helps.UpstreamRequestLog{
		URL:       target,
		Method:    "WEBSOCKET",
		Provider:  "gemini",
		AuthID:    selected.ID,
		AuthLabel: selected.Label,
	})
	executionSeq := manager.NextExecutionSeq()
	upstream, resp, errDial := livews.NewDialer(cfg, selected).DialContext(ctx, target, req.Header)
	var rejection []byte
	if resp != nil {
		helps.RecordAPIWebsocketHandshake(ctx, cfg, resp.StatusCode, resp.Header)
		if resp.Body != nil {
			if errDial != nil {
				// The dialer has already buffered and bounded a rejected handshake body.
				var errBody error
				if rejection, errBody = io.ReadAll(resp.Body); errBody != nil {
					log.WithError(errBody).Debug("gemini live: read rejected handshake")
				}
				helps.AppendAPIWebsocketResponse(ctx, cfg, rejection)
			}
			if errClose := resp.Body.Close(); errClose != nil {
				log.WithError(errClose).Debug("gemini live: close handshake response")
			}
		}
	}
	if errDial != nil {
		status := http.StatusBadGateway
		result := auth.Result{
			AuthID:            selected.ID,
			Provider:          "gemini",
			Model:             upstreamModel,
			RouteModel:        requested,
			Options:           opts,
			CredentialVersion: selected.CredentialVersion,
			RegistrationEpoch: selected.RegistrationEpoch,
			ExecutionSeq:      executionSeq,
		}
		if resp != nil {
			status = resp.StatusCode
			result.RetryAfter = helps.ParseGoogleRetryAfter(status, resp.Header, rejection, time.Now())
		}
		result.Error = &auth.Error{HTTPStatus: status, Message: "Gemini Live handshake failed"}
		if resp == nil {
			// Transport failures say nothing about the credential and must not cool it down.
			result.Error.Code = auth.UsageFailureFromError("gemini", errDial, nil).Code
		}
		manager.MarkResult(ctx, result)
		helps.RecordAPIWebsocketError(ctx, cfg, "dial", errDial)
		closeGeminiLive(downstream, status, result.Error.Message)
		return
	}
	defer livews.CloseFunc("upstream", upstream)()
	if errWrite := upstream.WriteMessage(kind, doc.Bytes()); errWrite != nil {
		helps.RecordAPIWebsocketError(ctx, cfg, "setup", errWrite)
		closeGeminiLive(downstream, http.StatusBadGateway, "Cannot send Gemini setup")
		return
	}

	selectionID, _ := opts.Metadata[coreexecutor.SelectionIDMetadataKey].(string)
	ctx = usage.WithSelectionID(usage.WithRequestedModelAlias(ctx, requested), selectionID)
	ctx = usage.WithStream(ctx, true)
	turns := &geminiLiveTurns{newReporter: func() *helps.UsageReporter {
		return helps.NewUsageReporter(ctx, "gemini", upstreamModel, selected)
	}}
	errRelay := livews.Relay(downstream, upstream, func([]byte) { turns.begin() }, func(message []byte) {
		turns.observe(ctx, message)
	})
	if !livews.IsNormalClose(errRelay) {
		helps.RecordAPIWebsocketError(ctx, cfg, "relay", errRelay)
	}
}

// geminiLiveTurns gives each Live turn its own reporter, because a reporter publishes once.
// A turn runs from the first client message after the previous usage record to its own usage record.
type geminiLiveTurns struct {
	newReporter func() *helps.UsageReporter
	mu          sync.Mutex
	current     *helps.UsageReporter
}

func (t *geminiLiveTurns) begin() *helps.UsageReporter {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.current == nil {
		t.current = t.newReporter()
		t.current.StartResponseTTFT()
	}
	return t.current
}

func (t *geminiLiveTurns) observe(ctx context.Context, message []byte) {
	t.mu.Lock()
	reporter := t.current
	t.mu.Unlock()
	if reporter != nil && !reporter.IsTTFTSet() {
		reporter.ObserveTokenEvent(isGeminiLiveOutput(message))
	}
	detail, ok := helps.ParseGeminiStreamUsage(message)
	if !ok {
		return
	}
	if reporter == nil {
		reporter = t.begin()
	}
	t.mu.Lock()
	t.current = nil
	t.mu.Unlock()
	reporter.Publish(ctx, detail)
}

func isGeminiLiveOutput(message []byte) bool {
	for _, path := range []string{"serverContent.modelTurn", "server_content.model_turn", "toolCall", "tool_call"} {
		if ojson.GetBytes(message, path).Exists() {
			return true
		}
	}
	return false
}

// applyGeminiLiveThinking runs the shared Gemini thinking pipeline on the setup object,
// which holds generationConfig where a generateContent request has it at the root.
func applyGeminiLiveThinking(ctx context.Context, doc *ojson.Doc, model string) error {
	original := []byte(doc.Get("setup").Raw)
	setup := ojson.NewDoc(bytes.Clone(original))
	if err := thinking.ApplyThinkingDocContext(ctx, setup, model, "gemini", "gemini", "gemini"); err != nil {
		return err
	}
	if updated := setup.Bytes(); !bytes.Equal(updated, original) {
		return doc.SetRaw("setup", string(updated))
	}
	return nil
}

func closeGeminiLive(conn *websocket.Conn, status int, reason string) {
	code := websocket.CloseInternalServerErr
	switch status {
	case http.StatusBadRequest:
		code = websocket.CloseInvalidFramePayloadData
	case http.StatusUnauthorized, http.StatusForbidden:
		code = websocket.ClosePolicyViolation
	case http.StatusTooManyRequests, http.StatusServiceUnavailable:
		code = websocket.CloseTryAgainLater
	}
	_ = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(code, reason), time.Time{})
}
