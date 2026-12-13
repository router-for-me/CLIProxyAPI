package management

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/pluginhost"
	log "github.com/sirupsen/logrus"
)

const anthropicCallbackPort = 54545

var codexCallbackPort = 1455

type callbackForwarder struct {
	provider string
	port     int
	server   *http.Server
	done     chan struct{}
}

func isWebUIRequest(c *gin.Context) bool {
	if c == nil {
		return false
	}
	raw := strings.TrimSpace(c.Query("is_webui"))
	if raw == "" {
		if val, ok := c.Get(oauthSessionIsWebUIContextKey); ok {
			b, _ := val.(bool)
			return b
		}
		return false
	}
	switch strings.ToLower(raw) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

func startCallbackForwarder(port int, provider, targetBase string) (*callbackForwarder, error) {
	return startCallbackForwarderWithTargetResolver(port, provider, func(*http.Request) string {
		return targetBase
	})
}

func startCallbackForwarderWithTargetResolver(port int, provider string, resolveTarget func(*http.Request) string) (*callbackForwarder, error) {
	if resolveTarget == nil {
		return nil, fmt.Errorf("callback forwarder target resolver is required")
	}
	callbackForwardersMu.Lock()
	prev := callbackForwarders[port]
	if prev != nil {
		delete(callbackForwarders, port)
	}
	callbackForwardersMu.Unlock()

	if prev != nil {
		stopForwarderInstance(port, prev)
	}

	addr := fmt.Sprintf("0.0.0.0:%d", port)
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("failed to listen on %s: %w", addr, err)
	}
	boundPort := port
	if tcpAddr, ok := ln.Addr().(*net.TCPAddr); ok && tcpAddr != nil {
		boundPort = tcpAddr.Port
	}

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		target := resolveTarget(r)
		if target == "" {
			http.Error(w, "callback target unavailable", http.StatusInternalServerError)
			return
		}
		if raw := r.URL.RawQuery; raw != "" {
			if strings.Contains(target, "?") {
				target = target + "&" + raw
			} else {
				target = target + "?" + raw
			}
		}
		w.Header().Set("Cache-Control", "no-store")
		http.Redirect(w, r, target, http.StatusFound)
	})

	srv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		WriteTimeout:      5 * time.Second,
	}
	done := make(chan struct{})

	go func() {
		if errServe := srv.Serve(ln); errServe != nil && !errors.Is(errServe, http.ErrServerClosed) {
			log.WithError(errServe).Warnf("callback forwarder for %s stopped unexpectedly", provider)
		}
		close(done)
	}()

	forwarder := &callbackForwarder{
		provider: provider,
		port:     boundPort,
		server:   srv,
		done:     done,
	}

	callbackForwardersMu.Lock()
	callbackForwarders[port] = forwarder
	callbackForwardersMu.Unlock()

	log.Infof("callback forwarder for %s listening on %s", provider, addr)

	return forwarder, nil
}

func stopCallbackForwarderInstance(port int, forwarder *callbackForwarder) {
	if forwarder == nil {
		return
	}
	callbackForwardersMu.Lock()
	if current := callbackForwarders[port]; current == forwarder {
		delete(callbackForwarders, port)
	}
	callbackForwardersMu.Unlock()

	stopForwarderInstance(port, forwarder)
}

func stopForwarderInstance(port int, forwarder *callbackForwarder) {
	if forwarder == nil || forwarder.server == nil {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	if err := forwarder.server.Shutdown(ctx); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.WithError(err).Warnf("failed to shut down callback forwarder on port %d", port)
	}

	select {
	case <-forwarder.done:
	case <-time.After(2 * time.Second):
	}

	log.Infof("callback forwarder on port %d stopped", port)
}

func (h *Handler) resolveCodexCallbackForwardTarget(r *http.Request, codexTargetURL, siwcTargetURL string) string {
	if r != nil && r.URL != nil {
		if state := strings.TrimSpace(r.URL.Query().Get("state")); state != "" {
			if session, ok := oauthSessions.Get(state); ok && session.SIWC != nil && session.SIWC.owner == h {
				return siwcTargetURL
			}
		}
	}
	return codexTargetURL
}

func (h *Handler) managementCallbackURL(path string) (string, error) {
	if h == nil || h.cfg == nil || h.cfg.Port <= 0 {
		return "", fmt.Errorf("server port is not configured")
	}
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	scheme := "http"
	if h.cfg.TLS.Enable {
		scheme = "https"
	}
	return fmt.Sprintf("%s://127.0.0.1:%d%s", scheme, h.cfg.Port, path), nil
}

func pluginAuthProviderFromURL(requestURL *url.URL) (string, bool) {
	path := strings.TrimSpace(requestURL.Path)
	var provider string
	if path == "/v8/management/oauth/auth-url" {
		provider = requestURL.Query().Get("provider")
	} else {
		const prefix, suffix = "/v0/management/", "-auth-url"
		if !strings.HasPrefix(path, prefix) || !strings.HasSuffix(path, suffix) {
			return "", false
		}
		provider = strings.TrimSuffix(strings.TrimPrefix(path, prefix), suffix)
	}
	provider, errNormalize := NormalizePluginOAuthCallbackProvider(provider)
	return provider, errNormalize == nil
}

func (h *Handler) ServePluginAuthURL(c *gin.Context) bool {
	if h == nil || c == nil || c.Request == nil || c.Request.URL == nil {
		return false
	}
	h.mu.Lock()
	host := h.pluginHost
	h.mu.Unlock()
	if host == nil {
		return false
	}
	provider, ok := pluginAuthProviderFromURL(c.Request.URL)
	if !ok && strings.TrimSpace(c.Request.URL.Path) == "/v8/management/oauth/auth-url" {
		normalized, errNormalize := NormalizePluginOAuthCallbackProvider(oauthSessionProviderFromContext(c))
		if errNormalize == nil {
			provider, ok = normalized, true
		}
	}
	if !ok || !host.HasAuthProvider(provider) {
		return false
	}

	sessionProxyURL := oauthSessionProxyURLFromContext(c)
	ctx := PopulateAuthContext(context.Background(), c)
	if sessionProxyURL != "" {
		ctx = pluginhost.WithOAuthProxyURL(ctx, sessionProxyURL)
	}
	callbackPath := "/v0/management/oauth-callback"
	query := c.Request.URL.Query()
	if c.Request.URL.Path == "/v8/management/oauth/auth-url" {
		callbackPath = "/v8/management/oauth/callback"
		query.Del("provider")
	}
	baseURL, errBaseURL := h.managementCallbackURL(callbackPath)
	if errBaseURL != nil {
		log.WithError(errBaseURL).Error("failed to compute plugin auth callback URL")
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate authorization url"})
		return true
	}
	metadata := queryValuesToMetadata(query)
	if extraMeta := oauthSessionExtraMetadataFromContext(c); len(extraMeta) > 0 {
		if metadata == nil {
			metadata = make(map[string]any, len(extraMeta))
		}
		for k, v := range extraMeta {
			if _, exists := metadata[k]; !exists {
				metadata[k] = v
			}
		}
	}
	resp, handled, errStart := host.StartLogin(ctx, provider, baseURL, metadata)
	if !handled {
		return false
	}
	if errStart != nil {
		log.Errorf("failed to start plugin auth login: %s", redactSessionProxyInString(errStart.Error(), sessionProxyURL))
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to generate authorization url"})
		return true
	}
	state := strings.TrimSpace(resp.State)
	if state == "" {
		log.WithField("provider", provider).Error("plugin auth provider returned empty state")
		c.JSON(http.StatusBadGateway, gin.H{"error": "invalid oauth state"})
		return true
	}
	if errState := ValidateOAuthState(state); errState != nil {
		log.WithError(errState).WithField("provider", provider).Error("plugin auth provider returned invalid state")
		c.JSON(http.StatusBadGateway, gin.H{"error": "invalid oauth state"})
		return true
	}
	if errRegister := RegisterPluginOAuthSessionWithProxy(state, provider, resp.Metadata, sessionProxyURL); errRegister != nil {
		log.WithError(errRegister).WithField("provider", provider).Error("failed to register plugin oauth session")
		c.JSON(http.StatusBadGateway, gin.H{"error": "failed to generate authorization url"})
		return true
	}
	sessionTarget, hasSessionTarget := oauthSessionTargetFromContext(c)
	if hasSessionTarget {
		SetOAuthSessionTarget(state, sessionTarget)
	}
	respPayload := gin.H{"status": "ok", "url": resp.URL, "state": state}
	if hasSessionTarget {
		respPayload["target_auth_id"] = sessionTarget.AuthID
	}
	c.JSON(http.StatusOK, respPayload)
	return true
}

func queryValuesToMetadata(values url.Values) map[string]any {
	if len(values) == 0 {
		return nil
	}
	metadata := make(map[string]any, len(values))
	for k, v := range values {
		if len(v) == 1 {
			metadata[k] = v[0]
		} else if len(v) > 1 {
			metadata[k] = append([]string(nil), v...)
		}
	}
	return metadata
}
