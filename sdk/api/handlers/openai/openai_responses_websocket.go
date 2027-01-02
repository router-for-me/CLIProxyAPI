package openai

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/interfaces"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/session"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	log "github.com/sirupsen/logrus"
)

const (
	wsRequestTypeCreate                   = "response.create"
	wsRequestTypeAppend                   = "response.append"
	wsEventTypeError                      = "error"
	wsEventTypeCompleted                  = "response.completed"
	wsEventTypeDone                       = "response.done"
	wsDoneMarker                          = "[DONE]"
	wsTurnStateHeader                     = "x-codex-turn-state"
	wsTimelineBodyKey                     = "WEBSOCKET_TIMELINE_OVERRIDE"
	wsCloseReasonMaxBytes                 = 123
	wsHTTPReplayRequiredCloseReason       = "upstream requires HTTP replay"
	responsesWebsocketUpstreamModeUnknown = ""
	responsesWebsocketUpstreamModeWS      = "websocket"
	responsesWebsocketUpstreamModeHTTP    = "http"

	codexLocalCompactionSummaryPrefix = "Another language model started to solve this problem and produced a summary of its thinking process. You also have access to the state of the tools that were used by that language model. Use this to build on the work that has already been done and avoid duplicating work. Here is the summary produced by the other language model, use the information in this summary to assist with your own analysis:"
)

var responsesWebsocketCompressionEnabled atomic.Bool

// responsesWebsocketBeforeTerminalWriteHook is an optional test-only hook invoked
// after terminal close ownership is claimed and before writing terminal frames.
var responsesWebsocketBeforeTerminalWriteHook atomic.Pointer[func()]

// responsesWebsocketBeforeReplayCloseHook and
// responsesWebsocketAfterDisconnectSubscriberHook are test-only hooks for
// deterministically exercising disconnect-vs-replay close ordering.
var (
	responsesWebsocketBeforeReplayCloseHook         atomic.Pointer[func()]
	responsesWebsocketAfterDisconnectSubscriberHook atomic.Pointer[func()]
)

func init() {
	responsesWebsocketCompressionEnabled.Store(true)
}

// SetResponsesWebsocketCompressionEnabled controls compression for future upgrades.
func SetResponsesWebsocketCompressionEnabled(enabled bool) {
	responsesWebsocketCompressionEnabled.Store(enabled)
}

var responsesWebsocketUpgrader = websocket.Upgrader{
	ReadBufferSize:  4096,
	WriteBufferSize: 4096,
	CheckOrigin: func(r *http.Request) bool {
		return true
	},
}

// writeWebsocketCloseForUpstreamError mirrors transport-level upstream close
// codes to the downstream WebSocket client before the connection is torn down.
// Without this the client only observes an abnormal closure (1006) and cannot
// apply its own close-code based handling (e.g. falling back to SSE on 1009).
func writeWebsocketCloseForUpstreamError(conn *websocket.Conn, err error) (bool, error) {
	if conn == nil {
		return false, nil
	}
	matched, payload := websocketClosePayloadForUpstreamError(err)
	if !matched {
		return false, nil
	}
	return true, conn.WriteControl(websocket.CloseMessage, payload, time.Time{})
}

func websocketClosePayloadForUpstreamError(err error) (bool, []byte) {
	if err == nil {
		return false, nil
	}

	errText := err.Error()
	if cliproxyexecutor.IsUpstreamWebsocketReplayRequired(err) {
		return true, websocket.FormatCloseMessage(
			websocket.CloseServiceRestart,
			truncateWebsocketCloseReason(wsHTTPReplayRequiredCloseReason, wsCloseReasonMaxBytes),
		)
	}

	code := 0
	reason := ""
	var closeErr *websocket.CloseError
	if errors.As(err, &closeErr) && closeErr.Code == websocket.CloseMessageTooBig {
		code = closeErr.Code
		reason = closeErr.Text
	} else {
		type statusCoder interface {
			StatusCode() int
		}
		var statusErr statusCoder
		if !errors.As(err, &statusErr) || statusErr.StatusCode() != http.StatusRequestEntityTooLarge {
			return false, nil
		}
		fields := ojson.GetMany(errText, "error.code", "error.message")
		if fields[0].String() != "message_too_big" {
			return false, nil
		}
		code = websocket.CloseMessageTooBig
		reason = strings.TrimSpace(fields[1].String())
	}
	if reason == "" {
		reason = "message too big"
	}
	reason = truncateWebsocketCloseReason(reason, wsCloseReasonMaxBytes)
	return true, websocket.FormatCloseMessage(code, reason)
}

type responsesWebsocketActiveTurnDisconnectState struct {
	ctx                                  context.Context
	modelName                            string
	requestJSON                          []byte
	headers                              http.Header
	poolTarget                           atomic.Pointer[handlers.ExecutionPoolTarget]
	nativeWebsocketPassthrough           bool
	requestRequiresCurrentUpstreamSocket bool
	lastAttemptedAuthID                  atomic.Pointer[string]
	pinnedAuthAttempted                  atomic.Bool
}

func (s *responsesWebsocketActiveTurnDisconnectState) hasAlternativeTarget(h *OpenAIResponsesAPIHandler, failedAuthID string) bool {
	if s == nil || h == nil || h.AuthManager == nil {
		return false
	}
	if target := s.poolTarget.Load(); target != nil {
		return h.AuthManager.HasAlternativeTargetForModel(
			target.Ctx,
			target.Providers,
			target.Model,
			target.Options,
			failedAuthID,
		)
	}
	return h.responsesWebsocketHasAlternativeReplayTarget(s.ctx, s.modelName, s.requestJSON, failedAuthID)
}

func (s *responsesWebsocketActiveTurnDisconnectState) reconcilePoolCooldownError(h *OpenAIResponsesAPIHandler, failedAuthID string, err error) error {
	if s == nil || h == nil || h.AuthManager == nil || err == nil {
		return err
	}
	if target := s.poolTarget.Load(); target != nil {
		return h.AuthManager.ReconcilePoolCooldownTerminalError(
			target.Ctx,
			target.Providers,
			target.Model,
			target.Options,
			failedAuthID,
			err,
		)
	}
	if h.BaseAPIHandler == nil {
		return err
	}
	target, ok := h.ResolveExecutionPoolTarget(s.ctx, h.HandlerType(), s.modelName, s.requestJSON)
	if !ok {
		return err
	}
	return h.AuthManager.ReconcilePoolCooldownTerminalError(
		target.Ctx,
		target.Providers,
		target.Model,
		target.Options,
		failedAuthID,
		err,
	)
}

type responsesWebsocketWriter struct {
	conn    *websocket.Conn
	writeMu sync.Mutex
	closing atomic.Bool
	pinging atomic.Bool
}

func newResponsesWebsocketWriter(conn *websocket.Conn) *responsesWebsocketWriter {
	return &responsesWebsocketWriter{conn: conn}
}

// closeForUpstreamError sends a best-effort close frame without waiting behind
// an active downstream writer. If a data or Ping write already owns writeMu,
// the connection is closed immediately so the blocked writer and session can exit.
func (w *responsesWebsocketWriter) closeForUpstreamError(err error) (bool, error) {
	if w == nil || w.conn == nil {
		return false, nil
	}
	matched, payload := websocketClosePayloadForUpstreamError(err)
	if !matched {
		return false, nil
	}
	if !w.closing.CompareAndSwap(false, true) {
		return true, nil
	}
	if !w.writeMu.TryLock() {
		return true, w.conn.Close()
	}
	defer w.writeMu.Unlock()

	errWrite := w.conn.WriteControl(websocket.CloseMessage, payload, time.Time{})
	errClose := w.conn.Close()
	if errWrite != nil {
		return true, errWrite
	}
	return true, errClose
}

func (w *responsesWebsocketWriter) closeWithoutError() (bool, error) {
	if w == nil || w.conn == nil {
		return false, nil
	}
	if !w.closing.CompareAndSwap(false, true) {
		return false, nil
	}
	return true, w.conn.Close()
}

func (w *responsesWebsocketWriter) writePing() error {
	if w == nil || w.conn == nil {
		return errors.New("responses websocket: writer is nil")
	}
	if w.closing.Load() {
		return websocket.ErrCloseSent
	}
	if !w.writeMu.TryLock() {
		if w.closing.Load() {
			return websocket.ErrCloseSent
		}
		return nil
	}
	defer w.writeMu.Unlock()
	w.pinging.Store(true)
	defer w.pinging.Store(false)
	if w.closing.Load() {
		return websocket.ErrCloseSent
	}
	return w.conn.WriteControl(websocket.PingMessage, nil, time.Time{})
}

func (w *responsesWebsocketWriter) keepAlive(ctx context.Context, cancel context.CancelCauseFunc, intervals <-chan time.Duration) {
	w.keepAliveWithPredicate(ctx, cancel, intervals, nil)
}

func (w *responsesWebsocketWriter) keepAliveWithPredicate(ctx context.Context, cancel context.CancelCauseFunc, intervals <-chan time.Duration, shouldPing func() bool) {
	if errPing := runResponsesWebsocketKeepAliveWithTicker(ctx, intervals, shouldPing, w.writePing, nil); errPing != nil {
		cancel(errPing)
		_, _ = w.closeWithoutError()
	}
}

func runResponsesWebsocketKeepAlive(ctx context.Context, intervals <-chan time.Duration, ping func() error) error {
	return runResponsesWebsocketKeepAliveWithTicker(ctx, intervals, nil, ping, nil)
}

func runResponsesWebsocketKeepAliveWithTicker(
	ctx context.Context,
	intervals <-chan time.Duration,
	shouldPing func() bool,
	ping func() error,
	newTicker func(time.Duration) (<-chan time.Time, func()),
) error {
	var stopTicker func()
	var ticks <-chan time.Time
	stopCurrent := func() {
		if stopTicker != nil {
			stopTicker()
			stopTicker = nil
		}
		ticks = nil
	}
	defer stopCurrent()
	for {
		select {
		case <-ctx.Done():
			return nil
		case interval := <-intervals:
			if interval <= 0 {
				stopCurrent()
				continue
			}
			stopCurrent()
			if newTicker != nil {
				ticks, stopTicker = newTicker(interval)
			} else {
				ticker := time.NewTicker(interval)
				ticks = ticker.C
				stopTicker = ticker.Stop
			}
		case <-ticks:
			if shouldPing != nil && !shouldPing() {
				stopCurrent()
				continue
			}
			if errPing := ping(); errPing != nil {
				return errPing
			}
		}
	}
}

type responsesWebsocketContinuityObserver struct {
	setActive func(bool)
}

func (o responsesWebsocketContinuityObserver) OnContinuityWaitStart() {
	if o.setActive != nil {
		o.setActive(true)
	}
}

func (o responsesWebsocketContinuityObserver) OnContinuityWaitEnd() {
	if o.setActive != nil {
		o.setActive(false)
	}
}

func queueResponsesWebsocketKeepAliveInterval(intervals chan time.Duration, interval time.Duration) {
	// A single producer replaces a pending interval without waiting for a Ping write.
	select {
	case <-intervals:
	default:
	}
	intervals <- interval
}

// lockForTerminalWrite acquires writeMu for a terminal error or close frame.
// When a keepalive Ping holds writeMu, it returns false so the caller can
// hard-close the connection and interrupt a blocked Ping write. When a data
// write holds writeMu, it waits for the in-flight frame to finish so the
// terminal payload and close frame are not dropped to an abnormal 1006 close.
func (w *responsesWebsocketWriter) lockForTerminalWrite() bool {
	if w.writeMu.TryLock() {
		return true
	}
	if w.pinging.Load() {
		return false
	}
	w.writeMu.Lock()
	return true
}

func (w *responsesWebsocketWriter) closeWithCloseFrame(closeCode int, closeReason string) (bool, error) {
	if w == nil || w.conn == nil {
		return false, nil
	}
	if !w.closing.CompareAndSwap(false, true) {
		return false, nil
	}
	if !w.lockForTerminalWrite() {
		return false, w.conn.Close()
	}
	defer w.writeMu.Unlock()

	closePayload := websocket.FormatCloseMessage(closeCode, truncateWebsocketCloseReason(closeReason, wsCloseReasonMaxBytes))
	errWrite := w.conn.WriteControl(websocket.CloseMessage, closePayload, time.Time{})
	errClose := w.conn.Close()
	if errWrite != nil {
		return false, errWrite
	}
	return true, errClose
}

func (w *responsesWebsocketWriter) closeWithPayload(payload []byte) (bool, error) {
	return w.closeWithPayloadAndCloseFrame(payload, 0, "")
}

func (w *responsesWebsocketWriter) closeWithPayloadAndCloseFrame(payload []byte, closeCode int, closeReason string) (bool, error) {
	if w == nil || w.conn == nil {
		return false, nil
	}
	if !w.closing.CompareAndSwap(false, true) {
		return false, nil
	}
	if !w.lockForTerminalWrite() {
		return false, w.conn.Close()
	}
	defer w.writeMu.Unlock()

	if hook := responsesWebsocketBeforeTerminalWriteHook.Load(); hook != nil && *hook != nil {
		(*hook)()
	}
	errWrite := w.conn.WriteMessage(websocket.TextMessage, payload)
	if errWrite == nil && closeCode > 0 {
		closePayload := websocket.FormatCloseMessage(closeCode, truncateWebsocketCloseReason(closeReason, wsCloseReasonMaxBytes))
		_ = w.conn.WriteControl(websocket.CloseMessage, closePayload, time.Time{})
	}
	errClose := w.conn.Close()
	if errWrite != nil {
		return false, errWrite
	}
	return true, errClose
}

func (w *responsesWebsocketWriter) closeForUpstreamDisconnect(err error, wsTimelineLog ...websocketTimelineAppender) bool {
	if w == nil || w.conn == nil {
		return false
	}
	var timelineLog websocketTimelineAppender
	if len(wsTimelineLog) > 0 {
		timelineLog = wsTimelineLog[0]
	}
	if matched, _ := w.closeForUpstreamError(err); matched {
		return true
	}

	errMsg := handlers.ExecutionErrorMessage(err)
	if !shouldExposeResponsesUpstreamError(errMsg) {
		closed, _ := w.closeWithoutError()
		if closed && timelineLog != nil && errMsg != nil {
			appendWebsocketTimelineDisconnect(timelineLog, errMsg.Error, time.Now())
		}
		return closed
	}
	isOverload := isResponsesWebsocketOverloadError(errMsg)
	payload, errBuild := buildResponsesWebsocketErrorPayload(errMsg)
	if errBuild != nil {
		if isOverload {
			closed, _ := w.closeWithCloseFrame(websocket.CloseTryAgainLater, responsesWebsocketOverloadCloseReason(errMsg, nil))
			return closed
		}
		closed, _ := w.closeWithoutError()
		return closed
	}
	var wrote bool
	var errClose error
	if isOverload {
		wrote, errClose = w.closeWithPayloadAndCloseFrame(payload, websocket.CloseTryAgainLater, responsesWebsocketOverloadCloseReason(errMsg, payload))
	} else {
		wrote, errClose = w.closeWithPayload(payload)
	}
	if wrote {
		if timelineLog != nil {
			timelineLog.Append("response", payload, time.Now())
		}
		log.Infof(
			"responses websocket: downstream_out disconnect_error event=%s payload=%s",
			websocketPayloadEventType(payload),
			websocketPayloadPreview(payload),
		)
	}
	if errClose != nil && !errors.Is(errClose, websocket.ErrCloseSent) {
		log.Debugf("responses websocket: upstream disconnect close failed: %v", errClose)
	}
	return wrote
}

// isWebsocketConnectionClosedError reports whether the error only means the
// connection was already torn down. These are expected during shutdown races
// (the proxy closes after sending a terminal frame, or the client hangs up mid
// write) and must not be logged as proxy failures.
func isWebsocketConnectionClosedError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, net.ErrClosed) || errors.Is(err, websocket.ErrCloseSent) {
		return true
	}
	return strings.Contains(err.Error(), "use of closed network connection")
}

func truncateWebsocketCloseReason(reason string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(reason) <= maxBytes && utf8.ValidString(reason) {
		return reason
	}

	// Decode from the front so work and output stay bounded by maxBytes.
	var truncated strings.Builder
	truncated.Grow(min(len(reason), maxBytes))
	remaining := maxBytes
	runeErrorSize := utf8.RuneLen(utf8.RuneError)
	for len(reason) > 0 && remaining > 0 {
		r, size := utf8.DecodeRuneInString(reason)
		if r == utf8.RuneError && size == 1 {
			if runeErrorSize > remaining {
				break
			}
			truncated.WriteRune(utf8.RuneError)
			reason = reason[1:]
			remaining -= runeErrorSize
			continue
		}
		if size > remaining {
			break
		}
		truncated.WriteString(reason[:size])
		reason = reason[size:]
		remaining -= size
	}
	return truncated.String()
}

func (h *OpenAIResponsesAPIHandler) authenticateResponsesWebsocketTurn(c *gin.Context, baseReq *http.Request, payload []byte, requestModelName string, updateRequestContext bool) (string, *interfaces.ErrorMessage) {
	if h == nil || h.AccessManager == nil {
		return "", nil
	}
	sourceReq := baseReq
	if sourceReq == nil && c != nil {
		sourceReq = c.Request
	}
	if sourceReq == nil {
		return "", nil
	}
	authBody := payload
	if requestModelName != "" && json.Valid(payload) && strings.TrimSpace(ojson.GetBytesNoCopy(payload, "model").String()) == "" {
		if updated, errSet := ojson.SetBytes(bytes.Clone(payload), "model", requestModelName); errSet == nil {
			authBody = updated
		}
	}
	req := sourceReq.Clone(sourceReq.Context())
	req.Method = http.MethodPost
	if req.Header != nil {
		for key := range req.Header {
			lower := strings.ToLower(key)
			if lower == "upgrade" || lower == "connection" || lower == "content-length" || strings.HasPrefix(lower, "sec-websocket-") {
				delete(req.Header, key)
			}
		}
	}
	req.Body = io.NopCloser(bytes.NewReader(authBody))
	req.ContentLength = int64(len(authBody))
	req.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(authBody)), nil
	}
	result, authErr := h.AccessManager.Authenticate(req.Context(), req)
	if authErr != nil {
		msg := strings.TrimSpace(authErr.Message)
		if msg == "" {
			msg = authErr.Error()
		}
		return "", &interfaces.ErrorMessage{
			StatusCode: authErr.HTTPStatusCode(),
			Error:      errors.New(msg),
		}
	}
	if result == nil {
		return "", nil
	}
	if c != nil && updateRequestContext {
		c.Set("userApiKey", result.Principal)
		c.Set(handlers.WebsocketCallerScopeKey, session.CallerScope(result.Principal))
		c.Set("accessProvider", result.Provider)
		if len(result.Metadata) > 0 {
			c.Set("accessMetadata", result.Metadata)
		} else {
			c.Set("accessMetadata", nil)
		}
		if c.Request != nil {
			reqCtx := usage.WithAPIKey(c.Request.Context(), result.Principal)
			reqCtx = usage.WithAccessProvider(reqCtx, result.Provider)
			reqCtx = usage.WithIsNativeKey(reqCtx, usage.IsNativeAccessProvider(result.Provider))
			c.Request = c.Request.WithContext(reqCtx)
		}
	}
	return result.Principal, nil
}

// ResponsesWebsocket handles websocket requests for /v1/responses.
// It accepts `response.create` and `response.append` requests and streams
// response events back as JSON websocket text messages. `response.interrupt`
// is forwarded to the current Codex upstream socket without starting a new turn.
func (h *OpenAIResponsesAPIHandler) ResponsesWebsocket(c *gin.Context) {
	budget := defaultResponsesWebSocketBudget
	if h != nil {
		if cfg := h.CurrentConfig(); cfg != nil {
			budget.SetLimits(cfg.ResponsesWebSocket)
		}
	}
	upgradeScope := ""
	if c != nil {
		if principal, ok := c.Get("userApiKey"); ok && principal != nil {
			upgradeScope = session.CallerScope(fmt.Sprint(principal))
		}
	}
	if errConn := budget.AcquireConnection(upgradeScope); errConn != nil {
		writeResponsesWebsocketBudgetHTTPRejection(c, errConn)
		return
	}
	if errSession := budget.AcquireSession(); errSession != nil {
		budget.ReleaseConnection(upgradeScope)
		writeResponsesWebsocketBudgetHTTPRejection(c, errSession)
		return
	}
	upgrader := responsesWebsocketUpgrader
	upgrader.EnableCompression = responsesWebsocketCompressionEnabled.Load()
	conn, err := upgrader.Upgrade(c.Writer, c.Request, websocketUpgradeHeaders(c.Request))
	if err != nil {
		budget.ReleaseSession()
		budget.ReleaseConnection(upgradeScope)
		return
	}
	writer := newResponsesWebsocketWriter(conn)
	passthroughSessionID := uuid.NewString()
	// After the upgrade, error-only HTTP logs cannot consume deferred bodies.
	// Apply the policy before routing so plugin callbacks inherit it as well.
	socketCtx, cancelSocket := context.WithCancelCause(logging.WithDeferredAPIRequestCaptureDisabled(c.Request.Context()))
	defer cancelSocket(nil)
	c.Request = c.Request.WithContext(socketCtx)
	upgradeRequest := c.Request.Clone(socketCtx)
	// Start Ping at upgrade, before opening an upstream stream can block.
	var keepAliveMu sync.Mutex
	var keepAliveIntervals chan time.Duration
	var keepAliveInterval time.Duration
	var keepAliveActive atomic.Bool
	var continuityWaitCount int
	updateKeepAliveLocked := func() {
		if h == nil {
			return
		}
		interval := handlers.StreamingKeepAliveInterval(h.CurrentConfig())
		if interval <= 0 && continuityWaitCount > 0 {
			interval = handlers.ContinuityKeepAliveInterval(h.CurrentConfig())
		}
		keepAliveActive.Store(interval > 0)
		if interval == keepAliveInterval {
			return
		}
		keepAliveInterval = interval
		if keepAliveIntervals == nil {
			keepAliveIntervals = make(chan time.Duration, 1)
			go writer.keepAliveWithPredicate(socketCtx, cancelSocket, keepAliveIntervals, keepAliveActive.Load)
		}
		queueResponsesWebsocketKeepAliveInterval(keepAliveIntervals, interval)
	}
	updateKeepAlive := func() {
		keepAliveMu.Lock()
		defer keepAliveMu.Unlock()
		updateKeepAliveLocked()
	}
	setContinuityWaitActive := func(active bool) {
		keepAliveMu.Lock()
		defer keepAliveMu.Unlock()
		wasActive := continuityWaitCount > 0
		if active {
			continuityWaitCount++
		} else if continuityWaitCount > 0 {
			continuityWaitCount--
		}
		nowActive := continuityWaitCount > 0
		if wasActive == nowActive {
			return
		}
		updateKeepAliveLocked()
	}
	updateKeepAlive()
	// The reader owns the client socket so an in-flight interrupt is not stuck
	// behind the response currently being forwarded.
	requestLogEnabled := false
	codexResponseSteering := false
	if h != nil {
		if cfg := h.CurrentConfig(); cfg != nil {
			requestLogEnabled = cfg.RequestLog
			codexResponseSteering = cfg.CodexResponseSteering
		}
	}
	wsTimelineLog := newWebsocketTimelineLog(requestLogEnabled, websocketTimelineSourceFromContext(c))
	localInterrupt := newResponsesLocalInterrupt()
	// Advanced on every upstream loss: input read under an older epoch predates the loss.
	var inputEpoch atomic.Uint64
	var clientDisconnected atomic.Bool
	input, inputDone := readResponsesWebsocketInput(socketCtx, cancelSocket, conn, func(payload []byte) error {
		return h.forwardResponsesWebsocketInterrupt(socketCtx, passthroughSessionID, payload)
	}, localInterrupt, writer, wsTimelineLog, &inputEpoch, &clientDisconnected)
	var duplexInput <-chan cliproxyexecutor.WebsocketInput
	if codexResponseSteering {
		duplexInput = input
	}
	downstreamSessionKey := websocketDownstreamSessionKey(c.Request)
	retainResponsesWebsocketToolCaches(downstreamSessionKey)
	clientIP := websocketClientAddress(c)
	log.Infof("responses websocket: client connected id=%s remote=%s", passthroughSessionID, clientIP)

	var disconnectStop chan struct{}
	var disconnectWg sync.WaitGroup
	var recordedDisconnectErr atomic.Pointer[interfaces.ErrorMessage]
	var codexDuplexStream atomic.Bool
	var replayClosing atomic.Bool
	var activeTurnDisconnect atomic.Pointer[responsesWebsocketActiveTurnDisconnectState]

	signalStopUpstreamDisconnects := func() {
		stopCh := disconnectStop
		disconnectStop = nil
		if stopCh != nil {
			close(stopCh)
		}
	}

	subscribeUpstreamDisconnects := func() {
		if h == nil || h.AuthManager == nil {
			return
		}
		signalStopUpstreamDisconnects()
		disconnectWg.Wait()
		stopCh := make(chan struct{})
		disconnectStop = stopCh
		type upstreamDisconnectSubscriber interface {
			UpstreamDisconnectChan(sessionID string) <-chan error
		}
		for _, provider := range []string{"codex", "xai"} {
			exec, ok := h.AuthManager.Executor(provider)
			if !ok || exec == nil {
				continue
			}
			if subscriber, ok := exec.(upstreamDisconnectSubscriber); ok && subscriber != nil {
				disconnectCh := subscriber.UpstreamDisconnectChan(passthroughSessionID)
				if disconnectCh != nil {
					disconnectWg.Add(1)
					providerName := provider
					go func() {
						defer disconnectWg.Done()
						select {
						case <-stopCh:
							return
						case disconnectErr := <-disconnectCh:
							defer func() {
								if hook := responsesWebsocketAfterDisconnectSubscriberHook.Load(); hook != nil && *hook != nil {
									(*hook)()
								}
							}()
							if providerName == "codex" && codexDuplexStream.Load() {
								// Only the selected credential's duplex stream owns closure:
								// drain its acknowledgements and pending events in order.
								// OAuth-only steering still leaves API keys in normal mode.
								return
							}
							if replayClosing.Load() {
								// Pinned continuation failover has already committed to closing
								// this socket with 1012; never preempt it with a 502/1013 close.
								return
							}
							if state := activeTurnDisconnect.Load(); state != nil && disconnectErr != nil {
								failedAuthID := ""
								if p := state.lastAttemptedAuthID.Load(); p != nil {
									failedAuthID = *p
								}
								errMsg := handlers.ExecutionErrorMessage(disconnectErr)
								if state.nativeWebsocketPassthrough &&
									state.requestRequiresCurrentUpstreamSocket &&
									state.pinnedAuthAttempted.Load() &&
									!coreauth.IsContinuityTerminatedError(errMsg.Error) &&
									!cliproxyexecutor.IsUpstreamWebsocketTurnError(errMsg.Error) &&
									(shouldReplayResponsesWebsocketPinnedAuthFailure(errMsg) ||
										isResponsesWebsocketQuotaOrCooldownError(errMsg.Error) ||
										isResponsesWebsocketOverloadError(errMsg)) &&
									state.hasAlternativeTarget(h, failedAuthID) {
									// Defer socket closure to forwardResponsesWebsocket so pinned
									// continuation failover sends a 1012 replay close frame instead
									// of hijacking the socket with a 502 + Retry-After + 1013 close.
									return
								}
								if target := state.poolTarget.Load(); target != nil {
									disconnectErr = h.AuthManager.AnnotateMidStreamOverloadRetryAfter(
										target.Ctx,
										target.Providers,
										target.Model,
										target.Options,
										failedAuthID,
										disconnectErr,
									)
									disconnectErr = h.AuthManager.ReconcilePoolCooldownTerminalError(
										target.Ctx,
										target.Providers,
										target.Model,
										target.Options,
										failedAuthID,
										disconnectErr,
									)
								} else {
									fallbackOpts := cliproxyexecutor.Options{Headers: state.headers, OriginalRequest: state.requestJSON}
									disconnectErr = h.AuthManager.AnnotateMidStreamOverloadRetryAfter(
										state.ctx,
										[]string{providerName},
										state.modelName,
										fallbackOpts,
										failedAuthID,
										disconnectErr,
									)
									disconnectErr = h.AuthManager.ReconcilePoolCooldownTerminalError(
										state.ctx,
										[]string{providerName},
										state.modelName,
										fallbackOpts,
										failedAuthID,
										disconnectErr,
									)
								}
							}
							if writer.closeForUpstreamDisconnect(disconnectErr, wsTimelineLog) && disconnectErr != nil {
								recordedDisconnectErr.CompareAndSwap(nil, handlers.ExecutionErrorMessage(disconnectErr))
							}
						}
					}()
				}
			}
		}
	}
	subscribeUpstreamDisconnects()

	var wsTerminateErr error
	var trackedTranscriptBytes int64
	updateTranscriptBytes := func(nextBytes int64) error {
		if nextBytes < 0 {
			nextBytes = 0
		}
		delta := nextBytes - trackedTranscriptBytes
		if delta == 0 {
			return nil
		}
		if errBudget := budget.UpdateTranscriptBytes(delta); errBudget != nil {
			return errBudget
		}
		trackedTranscriptBytes = nextBytes
		return nil
	}
	defer func() {
		if trackedTranscriptBytes > 0 {
			_ = budget.UpdateTranscriptBytes(-trackedTranscriptBytes)
			trackedTranscriptBytes = 0
		}
		budget.ReleaseSession()
		budget.ReleaseConnection(upgradeScope)
		releaseResponsesWebsocketToolCaches(downstreamSessionKey)
		if wsTerminateErr != nil {
			appendWebsocketTimelineDisconnect(wsTimelineLog, wsTerminateErr, time.Now())
			// log.Infof("responses websocket: session closing id=%s reason=%v", passthroughSessionID, wsTerminateErr)
		} else {
			log.Infof("responses websocket: session closing id=%s", passthroughSessionID)
		}
		if h != nil && h.AuthManager != nil {
			h.AuthManager.CloseExecutionSession(passthroughSessionID)
			log.Infof("responses websocket: upstream execution session closed id=%s", passthroughSessionID)
		}
		signalStopUpstreamDisconnects()
		cancelSocket(nil)
		closedByDefer, errClose := writer.closeWithoutError()
		disconnectWg.Wait()
		if !closedByDefer {
			errClose = conn.Close()
		}
		if errClose != nil && !isWebsocketConnectionClosedError(errClose) {
			log.Warnf("responses websocket: close connection error: %v", errClose)
		}
		if errMsg := recordedDisconnectErr.Load(); errMsg != nil {
			h.LoggingAPIResponseError(c, errMsg)
		}
		// Finish control-frame diagnostics before snapshotting the timeline.
		<-inputDone
		wsTimelineLog.SetContext(c)
	}()

	var lastRequest []byte
	lastResponseOutput := []byte("[]")
	var observedCompaction responsesWebsocketObservedCompactionState
	lastResponseID := ""
	localCompactionBoundary := false
	// Remains pending until a generating request commits successfully.
	pendingPrewarmID := ""
	var lastResponsePendingToolCallIDs []string
	pinnedAuthID := ""
	// Preserve independent upstream auth affinity when a downstream session switches providers.
	pinnedAuthByProvider := make(map[string]responsesWebsocketPinnedAuthState)
	passthroughModelName := ""
	upstreamMode := responsesWebsocketUpstreamModeUnknown
	upstreamWebsocketAuthID := ""
	sessionAuthByIDWithSource := func(authID string) (*coreauth.Auth, bool, bool) {
		if h == nil || h.AuthManager == nil {
			return nil, false, false
		}
		if h.AuthManager.HomeEnabled() {
			if auth, ok := h.AuthManager.GetExecutionSessionAuthByID(passthroughSessionID, authID); ok {
				return auth, true, true
			}
		}
		// Prefer the current manager view so hot-reloaded transport eligibility is
		// observed even when the execution session still holds an older auth snapshot.
		if auth, ok := h.AuthManager.GetByID(authID); ok {
			return auth, false, true
		}
		if auth, ok := h.AuthManager.GetExecutionSessionAuthByID(passthroughSessionID, authID); ok {
			return auth, true, true
		}
		return nil, false, false
	}
	sessionAuthByID := func(authID string) (*coreauth.Auth, bool) {
		auth, _, ok := sessionAuthByIDWithSource(authID)
		return auth, ok
	}
	upstreamModeForAuth := func(auth *coreauth.Auth) string {
		if auth != nil && websocketUpstreamSupportsIncrementalInput(auth.Attributes, auth.Metadata) {
			provider := strings.ToLower(strings.TrimSpace(auth.Provider))
			if provider == "codex" || provider == "xai" {
				return responsesWebsocketUpstreamModeWS
			}
		}
		return responsesWebsocketUpstreamModeHTTP
	}
	rememberPinnedAuth := func(authID string, modelName string) {
		authID = strings.TrimSpace(authID)
		auth, homeRuntime, ok := sessionAuthByIDWithSource(authID)
		if authID == "" || !ok || auth == nil {
			return
		}
		pinnedAuthID = authID
		providerKey := strings.ToLower(strings.TrimSpace(auth.Provider))
		var modelKey string
		if homeRuntime {
			modelKey = responsesWebsocketBaseModelKey(modelName)
		} else {
			_, modelKey = responsesWebsocketProviderSetForModel(h.responsesWebsocketResolvedModelName(modelName))
		}
		if providerKey != "" {
			pinnedAuthByProvider[providerKey] = responsesWebsocketPinnedAuthState{authID: authID, modelKey: modelKey}
		}
	}
	forgetPinnedAuth := func() {
		for providerKey, state := range pinnedAuthByProvider {
			if state.authID == pinnedAuthID {
				delete(pinnedAuthByProvider, providerKey)
			}
		}
		pinnedAuthID = ""
	}

	for {
		var msgType int
		var payload []byte
		var msgEpoch uint64
		var errReadMessage error
		select {
		case message, ok := <-input:
			if !ok {
				errReadMessage = context.Cause(socketCtx)
			} else {
				if message.Err == nil && message.Epoch < inputEpoch.Load() {
					// Read before an upstream loss: never sent, the client resends.
					if errWrite := writeResponsesWebsocketPreviousResponseNotFound(writer, wsTimelineLog, message.Payload); errWrite != nil {
						wsTerminateErr = errWrite
						return
					}
					continue
				}
				msgType, payload, msgEpoch, errReadMessage = websocket.TextMessage, message.Payload, message.Epoch, message.Err
			}
		case <-socketCtx.Done():
			errReadMessage = context.Cause(socketCtx)
		}
		if errReadMessage != nil && errors.Is(errReadMessage, context.Canceled) {
			return
		}
		if errReadMessage != nil {
			wsTerminateErr = errReadMessage
			if websocket.IsCloseError(errReadMessage, websocket.CloseNormalClosure, websocket.CloseGoingAway, websocket.CloseNoStatusReceived) {
				log.Infof("responses websocket: client disconnected id=%s error=%v", passthroughSessionID, errReadMessage)
			} else {
				// log.Warnf("responses websocket: read message failed id=%s error=%v", passthroughSessionID, errReadMessage)
			}
			return
		}
		if msgType != websocket.TextMessage && msgType != websocket.BinaryMessage {
			continue
		}
		updateKeepAlive()
		// log.Infof(
		// 	"responses websocket: downstream_in id=%s type=%d event=%s payload=%s",
		// 	passthroughSessionID,
		// 	msgType,
		// 	websocketPayloadEventType(payload),
		// 	websocketPayloadPreview(payload),
		// )
		wsTimelineLog.BeginRequest()
		wsTimelineLog.Append("request", payload, time.Now())

		explicitRequestModelName := strings.Clone(strings.TrimSpace(ojson.GetBytesNoCopy(payload, "model").String()))
		requestModelName := explicitRequestModelName
		if requestModelName == "" {
			requestModelName = passthroughModelName
		}
		if requestModelName == "" {
			requestModelName = strings.Clone(strings.TrimSpace(ojson.GetBytesNoCopy(lastRequest, "model").String()))
		}
		// Home may have written the last dispatch's usage identity into userApiKey.
		c.Set(handlers.WebsocketCallerScopeKey, upgradeScope)
		if _, errAuth := h.authenticateResponsesWebsocketTurn(c, upgradeRequest, payload, requestModelName, true); errAuth != nil {
			h.LoggingAPIResponseError(context.WithValue(context.Background(), "gin", c), errAuth)
			markAPIResponseTimestamp(c)
			errorPayload, errWrite := writeResponsesWebsocketError(writer, wsTimelineLog, errAuth)
			log.Infof(
				"responses websocket: downstream_out id=%s type=%d event=%s payload=%s",
				passthroughSessionID,
				websocket.TextMessage,
				websocketPayloadEventType(errorPayload),
				websocketPayloadPreview(errorPayload),
			)
			if errWrite != nil {
				log.Warnf(
					"responses websocket: downstream_out write failed id=%s event=%s error=%v",
					passthroughSessionID,
					websocketPayloadEventType(errorPayload),
					errWrite,
				)
				return
			}
			continue
		}
		if msgEpoch < inputEpoch.Load() {
			if errWrite := writeResponsesWebsocketPreviousResponseNotFound(writer, wsTimelineLog, payload); errWrite != nil {
				wsTerminateErr = errWrite
				return
			}
			continue
		}
		executionParent := context.WithValue(c.Request.Context(), "gin", c)
		executionParent, routeOverridesModelResolution := h.PrepareStreamModelRoute(
			executionParent,
			h.HandlerType(),
			requestModelName,
			payload,
		)
		pluginExecutorID := handlers.PreparedStreamPluginExecutor(executionParent)
		isPluginExecutorRoute := pluginExecutorID != ""
		if pinnedAuthID != "" {
			pinnedAuth, homeRuntime, ok := sessionAuthByIDWithSource(pinnedAuthID)
			providerKey := ""
			if pinnedAuth != nil {
				providerKey = strings.ToLower(strings.TrimSpace(pinnedAuth.Provider))
			}
			state, hasState := pinnedAuthByProvider[providerKey]
			if !ok || !hasState || state.authID != pinnedAuthID || !h.responsesWebsocketPinnedAuthMatchesModel(pinnedAuth, requestModelName, state.modelKey, homeRuntime) {
				pinnedAuthID = ""
			}
		}
		if pinnedAuthID == "" {
			providerSet, _ := responsesWebsocketProviderSetForModel(h.responsesWebsocketResolvedModelName(requestModelName))
			if len(providerSet) == 1 {
				for providerKey := range providerSet {
					state, ok := pinnedAuthByProvider[providerKey]
					candidateAuth, homeRuntime, okAuth := sessionAuthByIDWithSource(state.authID)
					if ok && okAuth && h.responsesWebsocketPinnedAuthMatchesModel(candidateAuth, requestModelName, state.modelKey, homeRuntime) {
						pinnedAuthID = state.authID
					} else {
						delete(pinnedAuthByProvider, providerKey)
					}
				}
			}
		}
		useUpstreamWebsocketPassthrough := h.responsesWebsocketUsesUpstreamWebsocketPassthrough(requestModelName)
		if pinnedAuthID != "" {
			if pinnedAuth, ok := sessionAuthByID(pinnedAuthID); ok && responsesWebsocketAuthSupportsIncrementalInput(pinnedAuth) {
				provider := strings.ToLower(strings.TrimSpace(pinnedAuth.Provider))
				useUpstreamWebsocketPassthrough = provider == "codex" || provider == "xai"
			}
		}
		nativeWebsocketPassthrough := !routeOverridesModelResolution && responsesWebsocketNativePassthroughAllowed(
			upstreamMode,
			useUpstreamWebsocketPassthrough,
			pinnedAuthID,
			upstreamWebsocketAuthID,
		)
		requestRequiresCurrentUpstreamWebsocket := responsesWebsocketRequestRequiresCurrentUpstream(payload)
		if upstreamMode == responsesWebsocketUpstreamModeWS && !nativeWebsocketPassthrough {
			if requestRequiresCurrentUpstreamWebsocket {
				replayErr := responsesWebsocketHTTPReplayRequiredError()
				wsTerminateErr = replayErr
				matched, errClose := writer.closeForUpstreamError(replayErr)
				if !matched {
					_ = conn.Close()
				} else if errClose != nil && !errors.Is(errClose, websocket.ErrCloseSent) {
					log.Debugf("responses websocket: replay close failed id=%s error=%v", passthroughSessionID, errClose)
				}
				return
			}
			// A full response.create is already a self-contained reset and can safely
			// establish a new upstream transport without another replay.
		}
		if explicitRequestModelName != "" && !useUpstreamWebsocketPassthrough {
			passthroughModelName = ""
		}

		// A completed compaction response is direct evidence that the active target
		// (whether a specific plugin executor, a specific auth on standard route, or a specific auth on provider route)
		// supports compaction replay.
		observedCompactionReplayAuthID := ""
		observedCompactionSupported := false
		if observedCompaction.modelName != "" &&
			h.responsesWebsocketResolvedModelName(observedCompaction.modelName) == h.responsesWebsocketResolvedModelName(requestModelName) {
			if isPluginExecutorRoute {
				if observedCompaction.pluginID != "" && observedCompaction.pluginID == pluginExecutorID {
					observedCompactionSupported = true
				}
			} else if observedCompaction.pluginID == "" {
				currentProvider, currentTargetModel := handlers.PreparedStreamProviderRoute(executionParent)
				providerRouteMatches := (observedCompaction.provider == currentProvider && observedCompaction.targetModel == currentTargetModel)
				if providerRouteMatches && observedCompaction.authID != "" {
					if currentProvider != "" {
						// Provider route override: validate against the auth that observed compaction on this provider route.
						// A leftover pinnedAuthID from an earlier unrouted turn must not veto the routed compaction auth.
						if compactionAuth, _, ok := sessionAuthByIDWithSource(observedCompaction.authID); ok && compactionAuth != nil {
							if compactionAuth.Status == coreauth.StatusActive {
								observedCompactionSupported = true
								observedCompactionReplayAuthID = observedCompaction.authID
							}
						}
					} else {
						// Standard auth route:
						if pinnedAuthID != "" {
							if pinnedAuthID == observedCompaction.authID {
								observedCompactionSupported = true
								observedCompactionReplayAuthID = observedCompaction.authID
							}
						} else if compactionAuth, homeRuntime, ok := sessionAuthByIDWithSource(observedCompaction.authID); ok && compactionAuth != nil {
							if homeRuntime {
								if compactionAuth.Status == coreauth.StatusActive {
									observedCompactionSupported = true
									observedCompactionReplayAuthID = observedCompaction.authID
								}
							} else if h.responsesWebsocketPinnedAuthMatchesModel(compactionAuth, requestModelName, observedCompaction.modelKey, false) {
								observedCompactionSupported = true
								observedCompactionReplayAuthID = observedCompaction.authID
							}
						}
					}
				}
			}
		}
		allowCompactionReplayBypass := observedCompactionSupported
		if !nativeWebsocketPassthrough {
			if pinnedAuthID != "" {
				if pinnedAuth, ok := sessionAuthByID(pinnedAuthID); ok && pinnedAuth != nil {
					allowCompactionReplayBypass = allowCompactionReplayBypass || responsesWebsocketAuthSupportsCompactionReplay(pinnedAuth)
				}
			} else {
				allowCompactionReplayBypass = allowCompactionReplayBypass || h.websocketUpstreamSupportsCompactionReplayForModel(requestModelName)
			}
		}

		var requestJSON []byte
		var updatedLastRequest []byte
		var errMsg *interfaces.ErrorMessage
		previousResponseID := strings.TrimSpace(ojson.GetBytesNoCopy(payload, "previous_response_id").String())
		isPrewarm := (!useUpstreamWebsocketPassthrough || isPluginExecutorRoute) && shouldHandleResponsesWebsocketPrewarmLocally(payload, false)
		if pendingPrewarmID != "" && previousResponseID != "" {
			if previousResponseID != pendingPrewarmID {
				errMsg = responsesWebsocketPreviousResponseNotFoundError()
			} else {
				requestJSON, updatedLastRequest, errMsg = normalizeResponsesWebsocketPrewarmFollowup(payload, lastRequest)
			}
		} else if isPrewarm && previousResponseID == "" {
			input := ojson.GetBytesNoCopy(payload, "input")
			if input.Exists() && !input.IsArray() {
				errMsg = &interfaces.ErrorMessage{
					StatusCode: http.StatusBadRequest,
					Error:      fmt.Errorf("websocket request requires array field: input"),
				}
			} else {
				// Mid-connection self-contained prewarm without previous_response_id is a new transcript root.
				requestJSON, updatedLastRequest, errMsg = normalizeResponseCreateTranscriptReplacementWithModel(payload, lastRequest, requestModelName)
			}
		} else if pendingPrewarmID != "" && ojson.GetBytesNoCopy(payload, "type").String() == wsRequestTypeCreate {
			input := ojson.GetBytesNoCopy(payload, "input")
			if input.Exists() && !input.IsArray() {
				errMsg = &interfaces.ErrorMessage{
					StatusCode: http.StatusBadRequest,
					Error:      fmt.Errorf("websocket request requires array field: input"),
				}
			} else {
				// No parent reference means a self-contained replacement, not a delta.
				requestJSON, updatedLastRequest, errMsg = normalizeResponseCreateTranscriptReplacement(payload, lastRequest)
			}
		} else if nativeWebsocketPassthrough {
			requestJSON, errMsg = normalizeResponsesWebsocketPassthroughRequest(payload, requestModelName)
		} else if len(lastRequest) == 0 && previousResponseID != "" {
			errMsg = responsesWebsocketPreviousResponseNotFoundError()
		} else if previousResponseID != "" && (localCompactionBoundary || strings.HasPrefix(previousResponseID, "resp_ag_compact_")) && previousResponseID != strings.TrimSpace(lastResponseID) {
			errMsg = responsesWebsocketPreviousResponseNotFoundError()
		} else {
			requestJSON, updatedLastRequest, errMsg = normalizeResponsesWebsocketRequestWithIncrementalState(
				payload,
				lastRequest,
				lastResponseOutput,
				lastResponseID,
				lastResponsePendingToolCallIDs,
				false,
				allowCompactionReplayBypass,
			)
		}
		if errMsg != nil {
			h.LoggingAPIResponseError(context.WithValue(context.Background(), "gin", c), errMsg)
			markAPIResponseTimestamp(c)
			errorPayload, errWrite := writeResponsesWebsocketError(writer, wsTimelineLog, errMsg)
			log.Infof(
				"responses websocket: downstream_out id=%s type=%d event=%s payload=%s",
				passthroughSessionID,
				websocket.TextMessage,
				websocketPayloadEventType(errorPayload),
				websocketPayloadPreview(errorPayload),
			)
			if errWrite != nil {
				log.Warnf(
					"responses websocket: downstream_out write failed id=%s event=%s error=%v",
					passthroughSessionID,
					websocketPayloadEventType(errorPayload),
					errWrite,
				)
				return
			}
			continue
		}

		reqDoc := ojson.NewDoc(requestJSON)
		toolsChanged := h.prepareCodexMultiAgentV2ToolsDoc(c, reqDoc)
		orphanChanged := h.prepareCodexOrphanDelegationDoc(c, reqDoc)
		if isPrewarm {
			_ = reqDoc.Delete("generate")
		}
		if len(requestJSON) > 0 && (toolsChanged || orphanChanged || isPrewarm) {
			requestJSON = reqDoc.Bytes()
		}

		if isPrewarm {
			if upstreamMode == responsesWebsocketUpstreamModeWS || upstreamWebsocketAuthID != "" {
				signalStopUpstreamDisconnects()
				disconnectWg.Wait()
				if h != nil && h.AuthManager != nil {
					h.AuthManager.CloseExecutionSession(passthroughSessionID)
				}
				subscribeUpstreamDisconnects()
				upstreamWebsocketAuthID = ""
				upstreamMode = responsesWebsocketUpstreamModeUnknown
			}
			passthroughModelName = ""
			if updated, errDelete := ojson.DeleteBytes(updatedLastRequest, "generate"); errDelete == nil {
				updatedLastRequest = updated
			}
			if errBudget := updateTranscriptBytes(int64(len(updatedLastRequest) + len("[]"))); errBudget != nil {
				errMsgBudget := responsesWebSocketBudgetErrorMessage(errBudget)
				h.LoggingAPIResponseError(context.WithValue(context.Background(), "gin", c), errMsgBudget)
				markAPIResponseTimestamp(c)
				if _, errWrite := writeResponsesWebsocketError(writer, wsTimelineLog, errMsgBudget); errWrite != nil {
					wsTerminateErr = errWrite
					return
				}
				continue
			}
			lastRequest = updatedLastRequest
			lastResponseOutput = []byte("[]")
			observedCompaction.clear()
			lastResponseID = ""
			localCompactionBoundary = false
			lastResponsePendingToolCallIDs = nil
			prewarmID, errWrite := writeResponsesWebsocketSyntheticPrewarm(c, writer, requestJSON, wsTimelineLog, passthroughSessionID)
			if errWrite != nil {
				wsTerminateErr = errWrite
				return
			}
			pendingPrewarmID = prewarmID
			continue
		}

		var toolCacheTurn *responsesWebsocketToolCacheTurn
		nextLastRequest := lastRequest
		if nativeWebsocketPassthrough {
			if modelName := strings.TrimSpace(ojson.GetBytesNoCopy(requestJSON, "model").String()); modelName != "" {
				passthroughModelName = strings.Clone(modelName)
			}
		} else {
			requestJSON, toolCacheTurn = prepareResponsesWebsocketFallbackTurn(downstreamSessionKey, requestJSON)
			nextLastRequest = requestJSON
		}

		modelName := strings.Clone(ojson.GetBytesNoCopy(requestJSON, "model").String())
		executionAuthID := ""
		if !routeOverridesModelResolution {
			executionAuthID = pinnedAuthID
		}
		if executionAuthID == "" {
			executionAuthID = observedCompactionReplayAuthID
		}

		var excludedAuthIDs []string
		retriedPinnedFailover := false
		var lastAttemptedAuthID string
		var attemptedUpstreamMode string
		var selectedAuthObserved bool
		var preserveNativeOutput atomic.Bool
		var pinnedAuthAttempted bool
		var cliCtx context.Context
		var completedOutput []byte
		var completedResponseID string
		var completedPendingToolCallIDs []string
		var forwardErrMsg *interfaces.ErrorMessage

		turnExecutionParent := coreauth.WithFreshRequestContinuitySession(executionParent)
		for {
			lastAttemptedAuthID = pinnedAuthID
			attemptedUpstreamMode = responsesWebsocketUpstreamModeUnknown
			selectedAuthObserved = false
			nativeRequest := util.IsCodexResponsesLiteRequest(payload, c.Request.Header)
			preserveNativeOutput.Store(false)
			codexDuplexStream.Store(false)
			pinnedAuthAttempted = false
			turnStartEpoch := inputEpoch.Load()
			deliveryCtx, finishDelivery := usage.WithStreamDelivery(turnExecutionParent)
			var cancelExecution handlers.APIHandlerCancelFunc
			cliCtx, cancelExecution = h.GetContextWithCancel(h, c, deliveryCtx)
			cliCancel := func(params ...interface{}) {
				var deliveryErr error
				if len(params) > 0 {
					if errParam, ok := params[0].(error); ok {
						deliveryErr = errParam
					}
				}
				finishDelivery(deliveryErr)
				cancelExecution(params...)
			}
			cliCtx = cliproxyexecutor.WithDownstreamWebsocket(cliCtx)
			if !nativeWebsocketPassthrough && !ojson.GetBytesNoCopy(payload, "instructions").Exists() {
				if inherited := ojson.GetBytesNoCopy(requestJSON, "instructions"); inherited.Exists() {
					cliCtx = cliproxyexecutor.WithInheritedWebsocketInstructions(cliCtx, strings.Clone(inherited.Raw))
				}
			}
			cliCtx = cliproxyexecutor.WithLocalWebsocketTurnTracker(cliCtx)
			cliCtx = cliproxyexecutor.WithDuplexWebsocketTerminalErrorTracker(cliCtx)
			cliCtx = cliproxyexecutor.WithWebsocketInputEpoch(cliCtx, &inputEpoch, msgEpoch)
			if duplexInput != nil {
				cliCtx = cliproxyexecutor.WithWebsocketInput(cliCtx, duplexInput)
				cliCtx = cliproxyexecutor.WithWebsocketAuthCheck(cliCtx, func(authID string) bool {
					current, ok := sessionAuthByID(authID)
					return ok && current != nil && !current.Disabled && current.Status != coreauth.StatusDisabled
				})
				boundPrincipal := usage.APIKeyFromContext(cliCtx)
				cliCtx = cliproxyexecutor.WithWebsocketTurnAuthorizer(cliCtx, func(turnPayload []byte) ([]byte, error) {
					principal, errAuth := h.authenticateResponsesWebsocketTurn(c, upgradeRequest, turnPayload, modelName, false)
					if errAuth == nil && principal != "" && principal != boundPrincipal {
						errAuth = &interfaces.ErrorMessage{
							StatusCode: http.StatusUnauthorized,
							Error:      errors.New("client credential changed during the websocket stream; reconnect"),
						}
					}
					if errAuth == nil {
						return nil, nil
					}
					return buildResponsesWebsocketErrorPayload(errAuth)
				})
			}
			if nativeWebsocketPassthrough && requestRequiresCurrentUpstreamWebsocket {
				cliCtx = cliproxyexecutor.WithRequiredUpstreamWebsocket(cliCtx)
			}
			cliCtx = handlers.WithExecutionSessionID(cliCtx, passthroughSessionID)
			disconnectCtx := context.WithoutCancel(cliCtx)
			turnDisconnectState := &responsesWebsocketActiveTurnDisconnectState{
				ctx:                                  disconnectCtx,
				modelName:                            modelName,
				requestJSON:                          requestJSON,
				headers:                              c.Request.Header.Clone(),
				nativeWebsocketPassthrough:           nativeWebsocketPassthrough,
				requestRequiresCurrentUpstreamSocket: requestRequiresCurrentUpstreamWebsocket,
			}
			if initialTarget, ok := h.ResolveExecutionPoolTarget(disconnectCtx, h.HandlerType(), modelName, requestJSON); ok {
				captured := initialTarget
				turnDisconnectState.poolTarget.Store(&captured)
			}
			cliCtx = handlers.WithExecutionPoolTargetCallback(cliCtx, func(target handlers.ExecutionPoolTarget) {
				captured := target
				turnDisconnectState.poolTarget.Store(&captured)
			})
			if pinnedAuthID != "" {
				initialAuthID := pinnedAuthID
				turnDisconnectState.lastAttemptedAuthID.Store(&initialAuthID)
			}
			cliCtx = handlers.WithSelectedAuthIDCallback(cliCtx, func(authID string) {
				preserveNativeOutput.Store(false)
				codexDuplexStream.Store(false)
				cliproxyexecutor.ResetLocalWebsocketTurn(cliCtx)
				cliproxyexecutor.ResetDuplexWebsocketTerminalErrorTracker(cliCtx)
				authID = strings.TrimSpace(authID)
				if authID == "" || h == nil || h.AuthManager == nil {
					return
				}
				lastAttemptedAuthID = authID
				selectedID := authID
				turnDisconnectState.lastAttemptedAuthID.Store(&selectedID)
				selectedAuthObserved = true
				if pinnedAuthID != "" && authID == pinnedAuthID {
					pinnedAuthAttempted = true
					turnDisconnectState.pinnedAuthAttempted.Store(true)
				}
				selectedAuth, ok := sessionAuthByID(authID)
				if !ok || selectedAuth == nil {
					return
				}
				attemptedUpstreamMode = upstreamModeForAuth(selectedAuth)
				codexDuplexStream.Store(duplexInput != nil && attemptedUpstreamMode == responsesWebsocketUpstreamModeWS && strings.EqualFold(strings.TrimSpace(selectedAuth.Provider), "codex"))
				preserveNativeOutput.Store(nativeRequest && strings.EqualFold(strings.TrimSpace(selectedAuth.Provider), "codex"))
			})
			if executionAuthID != "" && !isPluginExecutorRoute {
				cliCtx = handlers.WithPinnedAuthID(cliCtx, executionAuthID)
			}
			if len(excludedAuthIDs) > 0 {
				cliCtx = handlers.WithExcludedAuthIDs(cliCtx, excludedAuthIDs)
			}
			activeTurnDisconnect.Store(turnDisconnectState)
			var dataChan <-chan []byte
			var errChan <-chan *interfaces.ErrorMessage
			if h != nil && h.HasSchedulerContinuity() {
				cliCtx = cliproxyexecutor.WithContinuityWaitObserver(cliCtx, responsesWebsocketContinuityObserver{setActive: setContinuityWaitActive})
				dataChan, _, errChan = h.ExecuteStreamWithAuthManager(cliCtx, h.HandlerType(), modelName, requestJSON, "")
			} else {
				dataChan, _, errChan = h.ExecuteStreamWithAuthManager(cliCtx, h.HandlerType(), modelName, requestJSON, "")
			}
			if !selectedAuthObserved {
				// Plugin/alternate routes bypass auth selection. Keep canonical HTTP-mode
				// state instead of inheriting the previous pinned websocket mode.
				attemptedUpstreamMode = responsesWebsocketUpstreamModeHTTP
			}
			// A connection-scoped continuation cannot rotate credentials in place. Suppress
			// credential errors and make the client replay the full turn on a new socket
			// when another eligible target can serve the replayed turn. For a self-contained
			// full response.create that fails before committing any downstream output, unpin
			// and fail over in place on the existing downstream socket.
			var lossWriteErr error
			var replayedPinnedAuthFailure bool
			var failoverInPlace bool
			var downstreamCommitted atomic.Bool
			replayPinnedAuthFailure := func(errMsg *interfaces.ErrorMessage) bool {
				if cliproxyexecutor.IsUpstreamWebsocketTurnError(errMsg.Error) {
					// The upstream websocket was lost: tell the client, keep its socket open, and
					// fence the input it sent before the loss. A refused continuation is not a loss.
					var turnErr *cliproxyexecutor.UpstreamWebsocketTurnError
					if errors.As(errMsg.Error, &turnErr) {
						if (turnErr.FullContextRequired || turnErr.NotSent || !codexDuplexStream.Load()) &&
							turnErr.EventID == "" && !turnErr.Idle && len(turnErr.Abandoned) == 0 {
							turnErr.EventID = strings.Clone(strings.TrimSpace(ojson.GetBytesNoCopy(payload, "event_id").String()))
						}
						if !turnErr.FullContextRequired && !turnErr.NotSent && inputEpoch.Load() == turnStartEpoch {
							inputEpoch.Add(1)
						}
					}
					lossWriteErr = writeResponsesWebsocketUpstreamLoss(writer, wsTimelineLog, errMsg)
					return true
				}
				if coreauth.IsContinuityTerminatedError(errMsg.Error) {
					return false
				}
				reconcileTerminalCooldown := func() {
					if errMsg == nil || errMsg.Error == nil || executionAuthID == "" {
						return
					}
					failedAuthID := lastAttemptedAuthID
					if failedAuthID == "" {
						failedAuthID = executionAuthID
					}
					errMsg.Error = turnDisconnectState.reconcilePoolCooldownError(h, failedAuthID, errMsg.Error)
				}
				if codexDuplexStream.Load() &&
					!cliproxyexecutor.LocalWebsocketTurnExecuted(cliCtx) &&
					downstreamCommitted.Load() &&
					isResponsesWebsocketQuotaOrCooldownError(errMsg.Error) {
					if !turnDisconnectState.hasAlternativeTarget(h, lastAttemptedAuthID) {
						reconcileTerminalCooldown()
						return false
					}
					replayClosing.Store(true)
					replayedPinnedAuthFailure = true
					return true
				}
				if !nativeWebsocketPassthrough || !pinnedAuthAttempted {
					reconcileTerminalCooldown()
					return false
				}
				isOverload := isResponsesWebsocketOverloadError(errMsg)
				if !shouldReplayResponsesWebsocketPinnedAuthFailure(errMsg) &&
					!isResponsesWebsocketQuotaOrCooldownError(errMsg.Error) &&
					!isOverload {
					reconcileTerminalCooldown()
					return false
				}
				if !requestRequiresCurrentUpstreamWebsocket {
					if retriedPinnedFailover || downstreamCommitted.Load() {
						reconcileTerminalCooldown()
						return false
					}
					if h != nil && h.AuthManager != nil && errMsg != nil && errMsg.Error != nil {
						proceed, gateErr := h.AuthManager.EvaluatePreOutputStreamFailoverQuotaGate(cliCtx, modelName, lastAttemptedAuthID, errMsg.Error)
						if !proceed {
							if gateErr != nil {
								errMsg.Error = gateErr
							}
							return false
						}
					}
					if !turnDisconnectState.hasAlternativeTarget(h, lastAttemptedAuthID) {
						reconcileTerminalCooldown()
						return false
					}
					failoverInPlace = true
					return true
				}
				if (responsesWebsocketErrorStatus(errMsg) == http.StatusTooManyRequests ||
					isResponsesWebsocketQuotaOrCooldownError(errMsg.Error) ||
					isOverload) &&
					!turnDisconnectState.hasAlternativeTarget(h, lastAttemptedAuthID) {
					reconcileTerminalCooldown()
					return false
				}
				replayClosing.Store(true)
				replayedPinnedAuthFailure = true
				return true
			}

			var errForward error
			completedOutput, completedResponseID, completedPendingToolCallIDs, forwardErrMsg, errForward = h.forwardResponsesWebsocket(
				c,
				writer,
				cliCancel,
				dataChan,
				errChan,
				wsTimelineLog,
				passthroughSessionID,
				responsesWebsocketForwardOptions{
					preserveCompletionOutput: preserveNativeOutput.Load,
					duplexStream: func() bool {
						return codexDuplexStream.Load() && !cliproxyexecutor.LocalWebsocketTurnExecuted(cliCtx)
					},
					duplexTerminalErrorChunk: func(chunkSeq uint64) bool {
						return cliproxyexecutor.IsDuplexWebsocketTerminalErrorChunk(cliCtx, chunkSeq)
					},
					toolCacheTurn:      toolCacheTurn,
					suppressError:      replayPinnedAuthFailure,
					onDownstreamCommit: func() { downstreamCommitted.Store(true) },
					localInterrupt:     localInterrupt,
					websocketOwned: func() bool {
						return attemptedUpstreamMode == responsesWebsocketUpstreamModeWS && !cliproxyexecutor.LocalWebsocketTurnExecuted(cliCtx)
					},
					canComplete: func() bool {
						return usage.StreamDeliverySupported(cliCtx)
					},
					clientDisconnected: clientDisconnected.Load,
				},
			)
			if !replayedPinnedAuthFailure {
				activeTurnDisconnect.Store(nil)
			}
			cliCancel(nil)
			if errForward != nil {
				wsTerminateErr = errForward
				switch {
				case errors.Is(errForward, websocket.ErrCloseSent):
				case websocket.IsCloseError(errForward, websocket.CloseNormalClosure, websocket.CloseGoingAway, websocket.CloseNoStatusReceived):
					log.Infof("responses websocket: client disconnected during forward id=%s error=%v", passthroughSessionID, errForward)
				case isWebsocketConnectionClosedError(errForward):
					// The client hung up while a downstream write was in flight. This is a
					// normal shutdown race, not a proxy failure.
					log.Debugf("responses websocket: client closed during forward id=%s error=%v", passthroughSessionID, errForward)
				default:
					log.Warnf("responses websocket: forward failed id=%s error=%v", passthroughSessionID, errForward)
				}
				return
			}
			if forwardErrMsg != nil && cliproxyexecutor.IsUpstreamWebsocketTurnError(forwardErrMsg.Error) {
				if lossWriteErr != nil {
					wsTerminateErr = lossWriteErr
					return
				}
				// Keep the credential: the next full create reconnects on it, never on another one.
				if (attemptedUpstreamMode == responsesWebsocketUpstreamModeWS || upstreamMode == responsesWebsocketUpstreamModeWS) && lastAttemptedAuthID != "" {
					upstreamMode = responsesWebsocketUpstreamModeWS
					upstreamWebsocketAuthID = lastAttemptedAuthID
					rememberPinnedAuth(lastAttemptedAuthID, modelName)
					passthroughModelName = modelName
				}
				break
			}
			if forwardErrMsg != nil {
				if failoverInPlace {
					retriedPinnedFailover = true
					if lastAttemptedAuthID != "" {
						excludedAuthIDs = append(excludedAuthIDs, lastAttemptedAuthID)
					}
					forgetPinnedAuth()
					upstreamWebsocketAuthID = ""
					upstreamMode = responsesWebsocketUpstreamModeUnknown
					observedCompactionReplayAuthID = ""
					executionAuthID = ""
					nativeWebsocketPassthrough = false
					failoverDoc := ojson.NewDoc(requestJSON)
					_ = failoverDoc.Delete("type")
					requestJSON = failoverDoc.Bytes()
					requestJSON, toolCacheTurn = prepareResponsesWebsocketFallbackTurn(downstreamSessionKey, requestJSON)
					nextLastRequest = requestJSON
					continue
				}
				if pinnedAuthAttempted && shouldReleaseResponsesWebsocketPinnedAuth(forwardErrMsg) {
					forgetPinnedAuth()
				}
				if replayedPinnedAuthFailure {
					replayErr := responsesWebsocketHTTPReplayRequiredError()
					wsTerminateErr = replayErr
					if hook := responsesWebsocketBeforeReplayCloseHook.Load(); hook != nil && *hook != nil {
						(*hook)()
					}
					matched, errClose := writer.closeForUpstreamError(replayErr)
					if !matched {
						_ = conn.Close()
					} else if errClose != nil && !errors.Is(errClose, websocket.ErrCloseSent) {
						log.Debugf("responses websocket: credential replay close failed id=%s error=%v", passthroughSessionID, errClose)
					}
					return
				}
				break
			}
			break
		}
		if forwardErrMsg != nil {
			continue
		}

		toolCacheTurn.commit()
		pendingPrewarmID = ""
		localTurnExecuted := cliproxyexecutor.LocalWebsocketTurnExecuted(cliCtx)
		if localTurnExecuted {
			attemptedUpstreamMode = responsesWebsocketUpstreamModeHTTP
			if lastAttemptedAuthID != "" {
				rememberPinnedAuth(lastAttemptedAuthID, modelName)
			}
			nextLastRequest = responsesWebsocketLocalCompactionBoundaryRequest(requestJSON)
		}
		localCompactionBoundary = localTurnExecuted
		upstreamMode = attemptedUpstreamMode
		if upstreamMode == responsesWebsocketUpstreamModeWS {
			upstreamWebsocketAuthID = lastAttemptedAuthID
			if lastAttemptedAuthID != "" {
				rememberPinnedAuth(lastAttemptedAuthID, modelName)
			}
			passthroughModelName = modelName
			lastRequest = nil
			lastResponseOutput = []byte("[]")
			_ = updateTranscriptBytes(int64(len(lastResponseOutput)))
			observedCompaction.clear()
			lastResponseID = ""
			lastResponsePendingToolCallIDs = nil
		} else {
			upstreamWebsocketAuthID = ""
			if errBudget := updateTranscriptBytes(int64(len(nextLastRequest) + len(completedOutput))); errBudget != nil {
				errMsgBudget := responsesWebSocketBudgetErrorMessage(errBudget)
				h.LoggingAPIResponseError(context.WithValue(context.Background(), "gin", c), errMsgBudget)
				markAPIResponseTimestamp(c)
				if _, errWrite := writeResponsesWebsocketError(writer, wsTimelineLog, errMsgBudget); errWrite != nil {
					wsTerminateErr = errWrite
					return
				}
				lastRequest = nil
				lastResponseOutput = []byte("[]")
				_ = updateTranscriptBytes(int64(len(lastResponseOutput)))
				observedCompaction.clear()
				lastResponseID = ""
				lastResponsePendingToolCallIDs = nil
				continue
			}
			lastRequest = nextLastRequest
			lastResponseOutput = completedOutput
			if inputContainsFullTranscript(util.ParseGJSONBytesNoCopy(completedOutput)) {
				_, modelKey := responsesWebsocketProviderSetForModel(h.responsesWebsocketResolvedModelName(modelName))
				if isPluginExecutorRoute {
					observedCompaction = responsesWebsocketObservedCompactionState{
						modelName: modelName,
						modelKey:  modelKey,
						pluginID:  pluginExecutorID,
					}
				} else {
					currentProvider, currentTargetModel := handlers.PreparedStreamProviderRoute(executionParent)
					observedCompaction = responsesWebsocketObservedCompactionState{
						modelName:   modelName,
						modelKey:    modelKey,
						provider:    currentProvider,
						targetModel: currentTargetModel,
						authID:      lastAttemptedAuthID,
					}
				}
			} else if observedCompaction.modelName != "" {
				targetMismatch := false
				currentProvider, currentTargetModel := handlers.PreparedStreamProviderRoute(executionParent)
				if h.responsesWebsocketResolvedModelName(observedCompaction.modelName) != h.responsesWebsocketResolvedModelName(modelName) {
					targetMismatch = true
				} else if isPluginExecutorRoute {
					if pluginExecutorID != observedCompaction.pluginID {
						targetMismatch = true
					}
				} else if observedCompaction.pluginID != "" {
					targetMismatch = true
				} else if currentProvider != observedCompaction.provider || currentTargetModel != observedCompaction.targetModel {
					targetMismatch = true
				} else if observedCompaction.authID != "" && lastAttemptedAuthID != "" && observedCompaction.authID != lastAttemptedAuthID {
					targetMismatch = true
				}
				if targetMismatch {
					observedCompaction.clear()
				}
			}
			lastResponseID = strings.TrimSpace(completedResponseID)
			lastResponsePendingToolCallIDs = append([]string(nil), completedPendingToolCallIDs...)
		}
	}
}

type responsesWebsocketObservedCompactionState struct {
	modelName   string
	modelKey    string
	authID      string
	pluginID    string
	provider    string
	targetModel string
}

func (s *responsesWebsocketObservedCompactionState) clear() {
	*s = responsesWebsocketObservedCompactionState{}
}

func responsesWebsocketLocalCompactionBoundaryRequest(requestJSON []byte) []byte {
	if len(requestJSON) == 0 {
		return []byte(`{"input":[]}`)
	}
	doc := ojson.NewDoc(requestJSON)
	_ = doc.Delete("type")
	_ = doc.Delete("previous_response_id")
	_ = doc.SetRawBytes("input", []byte("[]"))
	return doc.Bytes()
}

func responsesWebsocketHTTPReplayRequiredError() error {
	return cliproxyexecutor.NewUpstreamWebsocketReplayRequiredError()
}

func responsesWebsocketRequestRequiresCurrentUpstream(payload []byte) bool {
	var fieldsBuf [2]ojson.Result
	fields := ojson.GetManyBytesNoCopy(fieldsBuf[:0], payload, "previous_response_id", "type")
	return strings.TrimSpace(fields[0].String()) != "" ||
		strings.TrimSpace(fields[1].String()) == wsRequestTypeAppend
}

func responsesWebsocketNativePassthroughAllowed(upstreamMode string, useUpstreamWebsocket bool, pinnedAuthID string, upstreamAuthID string) bool {
	return upstreamMode == responsesWebsocketUpstreamModeWS && useUpstreamWebsocket &&
		strings.TrimSpace(pinnedAuthID) != "" && strings.TrimSpace(pinnedAuthID) == strings.TrimSpace(upstreamAuthID)
}

func websocketClientAddress(c *gin.Context) string {
	if c == nil || c.Request == nil {
		return ""
	}
	return strings.TrimSpace(c.ClientIP())
}

func websocketUpgradeHeaders(req *http.Request) http.Header {
	headers := http.Header{}
	if req == nil {
		return headers
	}

	// Keep the same sticky turn-state across reconnects when provided by the client.
	turnState := strings.TrimSpace(req.Header.Get(wsTurnStateHeader))
	if turnState != "" {
		headers.Set(wsTurnStateHeader, turnState)
	}
	return headers
}

func responsesWebsocketPreviousResponseNotFoundError() *interfaces.ErrorMessage {
	return &interfaces.ErrorMessage{
		StatusCode: http.StatusConflict,
		Error: errors.New(
			`{"error":{"message":"Previous response is not available on this websocket; resend the full conversation input without previous_response_id","type":"invalid_request_error","code":"previous_response_not_found","param":"previous_response_id"}}`,
		),
	}
}

// writeResponsesWebsocketUpstreamLoss reports a lost upstream websocket on the still-open client
// socket: the turn, then every other operation that lost its outcome. An idle loss reports nothing.
func writeResponsesWebsocketUpstreamLoss(writer *responsesWebsocketWriter, wsTimelineLog websocketTimelineAppender, errMsg *interfaces.ErrorMessage) error {
	var turnErr *cliproxyexecutor.UpstreamWebsocketTurnError
	if !errors.As(errMsg.Error, &turnErr) {
		return nil
	}
	failures := []*interfaces.ErrorMessage{errMsg}
	if turnErr.Idle {
		failures = nil
	}
	for _, abandoned := range turnErr.Abandoned {
		failures = append(failures, handlers.ExecutionErrorMessage(abandoned))
	}
	for _, failure := range failures {
		if _, errWrite := writeResponsesWebsocketError(writer, wsTimelineLog, failure); errWrite != nil {
			return errWrite
		}
	}
	return nil
}

// writeResponsesWebsocketPreviousResponseNotFound answers a continuation whose upstream socket is gone.
// A create read before the loss is answered as not sent instead.
func writeResponsesWebsocketPreviousResponseNotFound(writer *responsesWebsocketWriter, wsTimelineLog websocketTimelineAppender, payload []byte) error {
	errMsg := responsesWebsocketPreviousResponseNotFoundError()
	if ojson.GetBytesNoCopy(payload, "type").String() == wsRequestTypeCreate && !responsesWebsocketRequestRequiresCurrentUpstream(payload) {
		errMsg = handlers.ExecutionErrorMessage(&cliproxyexecutor.UpstreamWebsocketTurnError{NotSent: true})
	}
	errorPayload, errBuild := buildResponsesWebsocketErrorPayload(errMsg)
	if errBuild != nil {
		return errBuild
	}
	if eventID := ojson.GetBytesNoCopy(payload, "event_id").String(); eventID != "" {
		errorPayload, _ = ojson.SetBytes(errorPayload, "error.event_id", eventID)
	}
	return writeResponsesWebsocketPayload(writer, wsTimelineLog, errorPayload, time.Now())
}
