package live

import (
	"context"
	"io"
	"net/http"
	"slices"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	log "github.com/sirupsen/logrus"
)

func apiKeyBase(selected *auth.Auth) string {
	return strings.TrimRight(strings.TrimSpace(selected.Attributes["base_url"]), "/")
}

func apiKeyWebsocketBase(selected *auth.Auth) string {
	return "ws" + strings.TrimPrefix(apiKeyBase(selected), "http")
}

func apiKeyHeaders(source http.Header) http.Header {
	headers := make(http.Header)
	for _, name := range []string{"OpenAI-Safety-Identifier", "OpenAI-Organization", "OpenAI-Project"} {
		if value := source.Get(name); value != "" {
			headers.Set(name, value)
		}
	}
	return headers
}

// apiKeySubprotocols keeps the standard Realtime subprotocol, which browsers require the
// handshake to echo. Other offers can carry the client's own credentials and are dropped.
func apiKeySubprotocols(offered []string) []string {
	if slices.Contains(offered, "realtime") {
		return []string{"realtime"}
	}
	return nil
}

// HandleLiveSession forwards the public Live bootstrap. WebSocket clients
// provide the model in their first frame, after the downstream upgrade.
func (h *Handler) HandleLiveSession(c *gin.Context) {
	if h == nil || h.authManager == nil {
		writeLiveError(c, http.StatusServiceUnavailable, "Auth manager unavailable")
		return
	}
	ctx := context.WithValue(c.Request.Context(), "gin", c)
	var downstream *websocket.Conn
	var body []byte
	if c.Request.Method == http.MethodGet {
		if !websocket.IsWebSocketUpgrade(c.Request) {
			c.Header("Upgrade", "websocket")
			writeLiveError(c, http.StatusUpgradeRequired, "WebSocket upgrade required")
			return
		}
		conn, errUpgrade := sidebandUpgrader.Upgrade(c.Writer, c.Request, nil)
		if errUpgrade != nil {
			return
		}
		downstream = conn
		defer websocketCloseFunc("downstream", downstream)()
		ctx = coreexecutor.WithDownstreamWebsocket(ctx)
		kind, frame, errRead := conn.ReadMessage()
		if errRead != nil {
			return
		}
		if kind == websocket.TextMessage {
			body = frame
		}
	} else {
		payload, errRead := readBody(c.Request.Body)
		if errRead != nil {
			writeLiveError(c, http.StatusBadRequest, errRead.Error())
			return
		}
		body = payload
	}
	fail := func(status int, message string) {
		if downstream == nil {
			writeLiveError(c, status, message)
			return
		}
		code := websocket.ClosePolicyViolation
		if status >= 500 {
			code = websocket.CloseInternalServerErr
		}
		_ = downstream.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(code, message))
	}
	doc := ojson.NewDoc(body)
	if !ojson.ValidBytes(body) || (downstream != nil && doc.Get("type").String() != "session.start") {
		fail(http.StatusBadRequest, "Expected a JSON Live session request or session.start frame")
		return
	}
	field := doc.Get("session.model")
	model := strings.TrimSpace(field.String())
	if field.Type != ojson.String || model == "" {
		fail(http.StatusBadRequest, "session.model is required")
		return
	}

	opts := coreexecutor.Options{Headers: liveSelectionHeaders(c), Metadata: liveSelectionMetadata(c, nil)}
	ctx = handlers.EnrichContextWithSessionHierarchy(ctx, opts.Headers, body, opts.Metadata)
	selected, errSelect := h.authManager.SelectOpenAIAPIKey(ctx, model, false, opts)
	if errSelect != nil {
		if downstream == nil {
			writeSelectionError(c, errSelect)
		} else {
			fail(http.StatusServiceUnavailable, "Live API key unavailable")
		}
		return
	}
	if selected == nil {
		fail(http.StatusNotFound, "No OpenAI API key publishes this model")
		return
	}
	logging.SetGinCPATraceID(c, selected.EnsureIndex())
	if errSet := doc.Set("session.model", h.authManager.ResolveExecutionModel(selected, model)); errSet != nil {
		fail(http.StatusBadRequest, "Invalid session.model")
		return
	}
	headers := apiKeyHeaders(c.Request.Header)
	if downstream == nil {
		h.postLiveSession(ctx, c, selected, headers, doc.Bytes())
		return
	}
	upstream, response, errDial := h.dialWebsocket(ctx, selected, apiKeyWebsocketBase(selected)+"/live/sessions", headers, nil)
	closeHandshakeBody(response, "Live session handshake")
	if errDial != nil {
		helps.RecordAPIWebsocketError(ctx, h.currentConfig(), "dial", errDial)
		fail(http.StatusBadGateway, "Live WebSocket upstream unavailable")
		return
	}
	defer websocketCloseFunc("upstream", upstream)()
	if errWrite := upstream.WriteMessage(websocket.TextMessage, doc.Bytes()); errWrite != nil {
		fail(http.StatusBadGateway, "Failed to start Live session")
		return
	}
	if errRelay := relayWebsockets(downstream, upstream); errRelay != nil && !isNormalWebsocketClose(errRelay) {
		helps.RecordAPIWebsocketError(ctx, h.currentConfig(), "relay", errRelay)
	}
}

func (h *Handler) postLiveSession(ctx context.Context, c *gin.Context, selected *auth.Auth, headers http.Header, body []byte) {
	target := apiKeyBase(selected) + "/live/sessions"
	headers.Set("Content-Type", "application/json")
	req, errRequest := h.authManager.NewHttpRequest(ctx, selected, http.MethodPost, target, body, headers)
	if errRequest != nil {
		writeLiveError(c, http.StatusBadGateway, "Failed to prepare Live request")
		return
	}
	cfg := h.currentConfig()
	helps.RecordAPIRequest(ctx, cfg, liveRequestLog(selected, target, http.MethodPost, req.Header, body))
	client := helps.NewProxyAwareHTTPClient(ctx, cfg, selected, 0)
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	response, errRequest := client.Do(req)
	if errRequest != nil {
		helps.RecordAPIResponseError(ctx, cfg, errRequest)
		writeLiveError(c, http.StatusBadGateway, "Live upstream unavailable")
		return
	}
	defer func() {
		if errClose := response.Body.Close(); errClose != nil {
			log.WithError(errClose).Debug("Live session response close failed")
		}
	}()
	responseHeaders := callResponseHeaders(response.Header)
	helps.RecordAPIResponseMetadata(ctx, cfg, response.StatusCode, responseHeaders)
	payload, errRead := io.ReadAll(response.Body)
	if errRead != nil {
		helps.RecordAPIResponseError(ctx, cfg, errRead)
		writeLiveError(c, http.StatusBadGateway, "Failed to read Live session response")
		return
	}
	helps.AppendAPIResponseChunk(ctx, cfg, payload)
	writeResponseHeaders(c.Writer.Header(), responseHeaders)
	c.Data(response.StatusCode, response.Header.Get("Content-Type"), payload)
}
