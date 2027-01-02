// Package livews provides WebSocket transport for live API sessions.
package livews

import (
	"bytes"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/proxyutil"
	log "github.com/sirupsen/logrus"
	"golang.org/x/net/proxy"
)

// Upgrader accepts authenticated live clients across origins.
var Upgrader = websocket.Upgrader{
	ReadBufferSize:  4096,
	WriteBufferSize: 4096,
	CheckOrigin: func(*http.Request) bool {
		return true
	},
}

// ProxyURL selects the per-credential override or the configured global proxy.
func ProxyURL(cfg *config.Config, selected *auth.Auth) string {
	if selected != nil && strings.TrimSpace(selected.ProxyURL) != "" {
		return strings.TrimSpace(selected.ProxyURL)
	}
	if cfg != nil {
		return strings.TrimSpace(cfg.ProxyURL)
	}
	return ""
}

// NewDialer honors the credential proxy before the global proxy.
func NewDialer(cfg *config.Config, selected *auth.Auth) *websocket.Dialer {
	dialer := &websocket.Dialer{Proxy: http.ProxyFromEnvironment}
	upstream, _, err := proxyutil.BuildDialer(ProxyURL(cfg, selected))
	if err != nil {
		log.Errorf("live websocket: %v", err)
	} else if upstream != nil {
		dialer.Proxy = nil
		if d, ok := upstream.(proxy.ContextDialer); ok {
			dialer.NetDialContext = d.DialContext
		} else {
			dialer.NetDial = upstream.Dial
		}
	}
	return dialer
}

// Relay forwards messages in both directions until either peer closes.
// Each observer, if set, receives complete messages from its side before they are forwarded.
func Relay(downstream, upstream *websocket.Conn, observeDownstream, observeUpstream func([]byte)) error {
	results := make(chan error, 2)
	go func() { results <- copyWebsocket(upstream, downstream, observeDownstream) }()
	go func() { results <- copyWebsocket(downstream, upstream, observeUpstream) }()

	firstErr := <-results
	closeCode, closeReason := websocketCloseDetails(firstErr)
	payload := websocket.FormatCloseMessage(closeCode, closeReason)
	_ = downstream.WriteControl(websocket.CloseMessage, payload, time.Time{})
	_ = upstream.WriteControl(websocket.CloseMessage, payload, time.Time{})
	_ = downstream.Close()
	_ = upstream.Close()
	<-results
	return firstErr
}

func copyWebsocket(destination, source *websocket.Conn, observe func([]byte)) error {
	var message bytes.Buffer
	for {
		messageType, reader, errReader := source.NextReader()
		if errReader != nil {
			return errReader
		}
		if observe != nil {
			message.Reset()
			if _, errRead := message.ReadFrom(reader); errRead != nil {
				return errRead
			}
			observe(message.Bytes())
			reader = &message
		}
		writer, errWriter := destination.NextWriter(messageType)
		if errWriter != nil {
			return errWriter
		}
		_, errCopy := io.Copy(writer, reader)
		errClose := writer.Close()
		if errCopy != nil {
			return errCopy
		}
		if errClose != nil {
			return errClose
		}
	}
}

func websocketCloseDetails(err error) (int, string) {
	var closeErr *websocket.CloseError
	if errors.As(err, &closeErr) {
		switch closeErr.Code {
		case websocket.CloseNoStatusReceived, websocket.CloseAbnormalClosure, websocket.CloseTLSHandshake:
			return websocket.CloseNormalClosure, ""
		default:
			return closeErr.Code, closeErr.Text
		}
	}
	if err == nil || errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) {
		return websocket.CloseNormalClosure, ""
	}
	return websocket.CloseInternalServerErr, "relay closed"
}

// IsNormalClose reports whether a relay ended without an unexpected error.
func IsNormalClose(err error) bool {
	if err == nil || errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) {
		return true
	}
	return websocket.IsCloseError(err, websocket.CloseNormalClosure, websocket.CloseGoingAway, websocket.CloseNoStatusReceived)
}

// CloseFunc returns an idempotent closer for a session resource.
func CloseFunc(name string, conn *websocket.Conn) func() error {
	var once sync.Once
	var closeErr error
	return func() error {
		once.Do(func() {
			closeErr = conn.Close()
			if closeErr != nil && !IsNormalClose(closeErr) {
				log.Debugf("live: close %s websocket error: %v", name, closeErr)
			}
		})
		return closeErr
	}
}
