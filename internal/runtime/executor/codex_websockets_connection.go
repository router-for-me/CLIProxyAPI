package executor

import (
	"compress/flate"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"syscall"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/proxyutil"
	log "github.com/sirupsen/logrus"
	"golang.org/x/net/proxy"
)

const (
	codexResponsesWebsocketBetaHeaderValue = "responses_websockets=2026-02-06"
	codexResponsesWebsocketIdleTimeout     = 5 * time.Minute
	codexResponsesWebsocketHandshakeTO     = 30 * time.Second
)

func (e *CodexWebsocketsExecutor) dialCodexWebsocket(ctx context.Context, auth *cliproxyauth.Auth, wsURL string, headers http.Header) (*websocket.Conn, *websocketConnectionCloser, *http.Response, error) {
	dialer := newProxyAwareWebsocketDialer(ctx, e.cfg, auth)
	dialer.HandshakeTimeout = codexResponsesWebsocketHandshakeTO
	dialer.EnableCompression = true
	if ctx == nil {
		ctx = context.Background()
	}
	conn, resp, err := dialer.DialContext(ctx, wsURL, headers)
	if err != nil {
		cliproxyexecutor.MarkUpstreamAttempt(ctx)
	}
	closer := newWebsocketConnectionCloser(conn)
	if conn != nil {
		enabled := e.cfg == nil || e.cfg.Codex.WebsocketCompressionEnabled()
		conn.EnableWriteCompression(enabled)
		if enabled {
			// DefaultCompression avoids the fast flate tail path; configuration remains an escape hatch.
			if errSetCompressionLevel := conn.SetCompressionLevel(flate.DefaultCompression); errSetCompressionLevel != nil {
				log.Errorf("set Codex websocket compression level: %v", errSetCompressionLevel)
			}
		}
	}
	return conn, closer, resp, err
}

func writeWebsocketPayloadMessage(provider string, sess *codexWebsocketSession, conn *websocket.Conn, payload []byte) error {
	provider = strings.TrimSpace(provider)
	if provider == "" {
		provider = "codex"
	}
	sessionID := ""
	if sess != nil {
		sessionID = sess.sessionID
	}
	sessionKind := sessionObjectKind(sess)
	payloadBytes := len(payload)
	start := time.Now()
	log.Debugf("%s websockets: write payload started session=%s session_object=%s bytes=%d", provider, sessionID, sessionKind, payloadBytes)
	var errSend error
	if sess != nil {
		errSend = sess.writeMessage(conn, websocket.TextMessage, payload)
	} else if conn == nil {
		errSend = fmt.Errorf("%s websockets executor: websocket conn is nil", provider)
	} else {
		errSend = conn.WriteMessage(websocket.TextMessage, payload)
	}
	if errSend != nil {
		log.Warnf("%s websockets: write payload failed session=%s session_object=%s bytes=%d duration=%v err=%v", provider, sessionID, sessionKind, payloadBytes, time.Since(start), errSend)
	} else {
		log.Debugf("%s websockets: write payload completed session=%s session_object=%s bytes=%d duration=%v", provider, sessionID, sessionKind, payloadBytes, time.Since(start))
	}
	return errSend
}

func writeCodexWebsocketMessage(sess *codexWebsocketSession, conn *websocket.Conn, payload []byte) error {
	return writeWebsocketPayloadMessage("codex", sess, conn, payload)
}

// Only a request-owned socket can be closed to interrupt a blocked upload.
// Once the write completes, the read loop handles cancellation itself.
func writeCodexWebsocketRequest(ctx context.Context, sess *codexWebsocketSession, conn *websocket.Conn, closer *websocketConnectionCloser, payload []byte) error {
	if sess == nil || !sess.ephemeral || cliproxyexecutor.DownstreamWebsocket(ctx) {
		return writeCodexWebsocketMessage(sess, conn, payload)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	stop := context.AfterFunc(ctx, func() { _ = closer.Close() })
	defer stop()
	errSend := writeCodexWebsocketMessage(sess, conn, payload)
	if errCtx := ctx.Err(); errCtx != nil {
		return errCtx
	}
	return errSend
}

func mapCodexWebsocketWriteError(sess *codexWebsocketSession, conn *websocket.Conn, err error) error {
	if err == nil || sess == nil || conn == nil {
		return err
	}
	upstreamErr := sess.upstreamDisconnectError(conn)
	var closeErr *websocket.CloseError
	if !errors.As(upstreamErr, &closeErr) || closeErr.Code != websocket.CloseMessageTooBig {
		return err
	}
	return mapCodexWebsocketReadError(upstreamErr)
}

func shouldRetryCodexWebsocketSend(err error) bool {
	if err == nil {
		return false
	}
	var requestErr cliproxyexecutor.RequestScopedError
	return !errors.As(err, &requestErr) || !requestErr.IsRequestScoped()
}

type codexWebsocketMessageTooBigError struct {
	statusErr
}

func (codexWebsocketMessageTooBigError) IsRequestScoped() bool {
	return true
}

func mapCodexWebsocketReadError(err error) error {
	if err == nil {
		return nil
	}
	var closeErr *websocket.CloseError
	if errors.As(err, &closeErr) && closeErr.Code == websocket.CloseMessageTooBig {
		return codexWebsocketMessageTooBigError{statusErr: statusErr{
			code: http.StatusRequestEntityTooLarge,
			msg:  `{"error":{"message":"upstream websocket message too big","type":"invalid_request_error","code":"message_too_big"}}`,
		}}
	}
	return err
}

// codexWebsocketTurnTransportError turns a transport loss (EOF, reset, close 1006) into
// the turn error that keeps the downstream websocket open. Status, policy and other
// close codes are returned unchanged and keep ending the downstream socket.
func codexWebsocketTurnTransportError(err error) error {
	if err == nil || cliproxyexecutor.IsUpstreamWebsocketTurnError(err) {
		return err
	}
	var status interface{ StatusCode() int }
	if errors.As(err, &status) && status.StatusCode() != 0 {
		return err
	}
	var closeErr *websocket.CloseError
	if errors.As(err, &closeErr) {
		if closeErr.Code != websocket.CloseAbnormalClosure {
			return err
		}
	} else if !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) &&
		!errors.Is(err, net.ErrClosed) && !errors.Is(err, io.ErrClosedPipe) &&
		!errors.Is(err, syscall.ECONNRESET) && !errors.Is(err, syscall.ECONNABORTED) &&
		!errors.Is(err, syscall.EPIPE) {
		return err
	}
	return &cliproxyexecutor.UpstreamWebsocketTurnError{Cause: err}
}

// codexWebsocketPeerTeardown reports an upstream close that is only a failure when a turn
// is in flight: close 1000, 1001 or 1012, or a socket timeout such as the read deadline.
func codexWebsocketPeerTeardown(err error) bool {
	if websocket.IsCloseError(err, websocket.CloseNormalClosure, websocket.CloseGoingAway, websocket.CloseServiceRestart) {
		return true
	}
	// gorilla/websocket replaces the read deadline error, so os.ErrDeadlineExceeded does not match.
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

// classifyCodexWebsocketTeardown maps a peer teardown to the turn loss that the client is
// told about when a turn is in flight, and to an idle close otherwise.
func classifyCodexWebsocketTeardown(err error, turnInFlight bool) error {
	if err == nil || cliproxyexecutor.IsUpstreamWebsocketTurnError(err) || !codexWebsocketPeerTeardown(err) {
		return err
	}
	if turnInFlight {
		return &cliproxyexecutor.UpstreamWebsocketTurnError{Cause: err}
	}
	return &cliproxyexecutor.UpstreamWebsocketIdleCloseError{Cause: err}
}

// codexWebsocketPeerClose replaces ErrCloseSent, which writes return once the peer's close
// frame was answered, with that close frame so its code decides how the loss is reported.
func codexWebsocketPeerClose(sess *codexWebsocketSession, conn *websocket.Conn, err error) error {
	if !errors.Is(err, websocket.ErrCloseSent) {
		return err
	}
	if peerErr := sess.upstreamDisconnectError(conn); peerErr != nil {
		return mapCodexWebsocketReadError(peerErr)
	}
	return err
}

// codexWebsocketIdleCloseAsTurnLoss reclassifies an idle close that a new create ran into.
func codexWebsocketIdleCloseAsTurnLoss(err error) error {
	var idleErr *cliproxyexecutor.UpstreamWebsocketIdleCloseError
	if !errors.As(err, &idleErr) {
		return err
	}
	return &cliproxyexecutor.UpstreamWebsocketTurnError{Cause: idleErr.Cause}
}

// codexWebsocketTurnEventID lets a lost turn's error carry the create's event_id.
func codexWebsocketTurnEventID(err error, payload []byte) error {
	var turnErr *cliproxyexecutor.UpstreamWebsocketTurnError
	if !errors.As(err, &turnErr) || turnErr.EventID != "" {
		return err
	}
	withID := *turnErr
	withID.EventID = strings.Clone(ojson.GetBytesNoCopy(payload, "event_id").String())
	return &withID
}

func normalizeCodexWebsocketParallelToolCalls(body []byte, headers http.Header) []byte {
	if !util.IsCodexResponsesLiteRequest(body, headers) {
		return body
	}
	body = helps.SetBoolIfDifferent(body, "parallel_tool_calls", false)
	return body
}

func normalizeCodexWebsocketParallelToolCallsDoc(doc *ojson.Doc, headers http.Header) bool {
	if !isCodexResponsesLiteRequestDoc(doc, headers) {
		return false
	}
	return helps.SetBoolIfDifferentDoc(doc, "parallel_tool_calls", false)
}

func buildCodexWebsocketRequestBody(body []byte) []byte {
	return frameCodexWebsocketRequestBody(helps.SanitizeCodexInputItemIDs(body))
}

// Framing must not normalize the configured business payload.
func frameCodexWebsocketRequestBody(body []byte) []byte {
	if len(body) == 0 {
		return nil
	}
	if current := ojson.GetBytesNoCopy(body, "type"); current.Type == ojson.String && current.Raw == `"response.create"` {
		return body
	}
	wsReqBody, errSet := ojson.SetBytes(body, "type", "response.create")
	if errSet == nil && len(wsReqBody) > 0 {
		return wsReqBody
	}
	return body
}

// extendCodexWebsocketReadDeadline updates the underlying net.Conn read deadline directly.
// Using net.Conn.SetReadDeadline (which is documented safe for concurrent calls with active reads)
// avoids invoking gorilla/websocket.Conn reader methods concurrently across goroutines.
func extendCodexWebsocketReadDeadline(conn *websocket.Conn) {
	if conn == nil {
		return
	}
	underlying := conn.UnderlyingConn()
	if underlying == nil {
		return
	}
	_ = underlying.SetReadDeadline(time.Now().Add(codexResponsesWebsocketIdleTimeout))
}

func readCodexWebsocketMessage(ctx context.Context, sess *codexWebsocketSession, conn *websocket.Conn, readCh chan codexWebsocketRead) (int, []byte, error) {
	if sess == nil {
		if conn == nil {
			return 0, nil, fmt.Errorf("codex websockets executor: websocket conn is nil")
		}
		extendCodexWebsocketReadDeadline(conn)
		msgType, payload, errRead := conn.ReadMessage()
		return msgType, payload, errRead
	}
	if conn == nil {
		return 0, nil, fmt.Errorf("codex websockets executor: websocket conn is nil")
	}
	if readCh == nil {
		return 0, nil, fmt.Errorf("codex websockets executor: session read channel is nil")
	}
	for {
		select {
		case <-ctx.Done():
			return 0, nil, ctx.Err()
		case ev, ok := <-readCh:
			if !ok {
				return 0, nil, fmt.Errorf("codex websockets executor: session read channel closed")
			}
			if ev.conn != conn {
				continue
			}
			if ev.err != nil {
				return 0, nil, ev.err
			}
			return ev.msgType, ev.payload, nil
		}
	}
}

func executionProxyURL(ctx context.Context, cfg *config.Config, auth *cliproxyauth.Auth) string {
	proxyURL := cliproxyexecutor.RequestProxyURL(ctx)
	if proxyURL == "" && auth != nil {
		proxyURL = strings.TrimSpace(auth.ProxyURL)
	}
	if proxyURL == "" && cfg != nil {
		proxyURL = strings.TrimSpace(cfg.ProxyURL)
	}
	return proxyURL
}

func newProxyAwareWebsocketDialer(ctx context.Context, cfg *config.Config, auth *cliproxyauth.Auth) *websocket.Dialer {
	dialer := &websocket.Dialer{
		Proxy:             http.ProxyFromEnvironment,
		HandshakeTimeout:  codexResponsesWebsocketHandshakeTO,
		EnableCompression: true,
		NetDialContext: (&net.Dialer{
			Timeout:   30 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
	}

	proxyURL := executionProxyURL(ctx, cfg, auth)
	if proxyURL == "" {
		return dialer
	}

	setting, errParse := proxyutil.Parse(proxyURL)
	if errParse != nil {
		log.Errorf("codex websockets executor: %v", errParse)
		return dialer
	}

	switch setting.Mode {
	case proxyutil.ModeDirect:
		dialer.Proxy = nil
		return dialer
	case proxyutil.ModeProxy:
	default:
		return dialer
	}

	switch setting.URL.Scheme {
	case "socks5", "socks5h":
		var proxyAuth *proxy.Auth
		if setting.URL.User != nil {
			username := setting.URL.User.Username()
			password, _ := setting.URL.User.Password()
			proxyAuth = &proxy.Auth{User: username, Password: password}
		}
		socksDialer, errSOCKS5 := proxy.SOCKS5("tcp", setting.URL.Host, proxyAuth, proxy.Direct)
		if errSOCKS5 != nil {
			log.Errorf("codex websockets executor: create SOCKS5 dialer failed: %v", errSOCKS5)
			return dialer
		}
		dialer.Proxy = nil
		dialer.NetDialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			contextDialer, ok := socksDialer.(proxy.ContextDialer)
			if !ok {
				return nil, errors.New("codex websockets executor: SOCKS5 dialer does not support context cancellation")
			}
			conn, errDial := contextDialer.DialContext(ctx, network, addr)
			// SOCKS interrupts a blocked handshake via a socket deadline.
			if errDial != nil && ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return conn, errDial
		}
	case "http", "https":
		dialer.Proxy = http.ProxyURL(setting.URL)
	default:
		log.Errorf("codex websockets executor: unsupported proxy scheme: %s", setting.URL.Scheme)
	}

	return dialer
}

func buildCodexResponsesWebsocketURL(httpURL string) (string, error) {
	parsed, err := url.Parse(strings.TrimSpace(httpURL))
	if err != nil {
		return "", err
	}
	switch strings.ToLower(parsed.Scheme) {
	case "http":
		parsed.Scheme = "ws"
	case "https":
		parsed.Scheme = "wss"
	default:
		return "", fmt.Errorf("codex websockets executor: unsupported responses websocket URL scheme %q", parsed.Scheme)
	}
	if strings.TrimSpace(parsed.Host) == "" {
		return "", fmt.Errorf("codex websockets executor: responses websocket URL host is empty")
	}
	return parsed.String(), nil
}
