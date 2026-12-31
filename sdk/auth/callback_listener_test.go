package auth

import (
	"context"
	"errors"
	"net"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

func TestLoginBindsCallbackHost(t *testing.T) {
	// TEST-NET-1 is never assigned locally, so binding fails only if Login forwards the host.
	const unassignedHost = "192.0.2.1"

	cfg := &config.Config{}
	cfg.GoogleUltra.ClientID = "client-id"
	cfg.GoogleUltra.ClientSecret = "client-secret"
	cfg.GoogleUltra.ClientVersion = "1.0.0"

	for _, authenticator := range []Authenticator{AntigravityAuthenticator{}, GoogleUltraAuthenticator{}} {
		t.Run(authenticator.Provider(), func(t *testing.T) {
			// A login that ignores the host reaches the callback wait and returns context.Canceled.
			ctx, cancel := context.WithCancel(context.Background())
			cancel()

			_, errLogin := authenticator.Login(ctx, cfg, &LoginOptions{
				NoBrowser:    true,
				CallbackPort: allocateFreeCallbackPort(t),
				CallbackHost: unassignedHost,
			})
			var opErr *net.OpError
			if !errors.As(errLogin, &opErr) || opErr.Op != "listen" {
				t.Fatalf("Login error = %v, want a listen error for %s", errLogin, unassignedHost)
			}
			addr, ok := opErr.Addr.(*net.TCPAddr)
			if !ok || !addr.IP.Equal(net.ParseIP(unassignedHost)) {
				t.Fatalf("Login tried to listen on %v, want %s", opErr.Addr, unassignedHost)
			}
		})
	}
}

func TestListenOAuthCallbackHost(t *testing.T) {
	tests := []struct {
		name  string
		host  string
		match func(net.IP) bool
	}{
		{name: "defaults to loopback", host: "", match: net.IP.IsLoopback},
		{name: "explicit loopback", host: "127.0.0.1", match: net.IP.IsLoopback},
		// Go may report a dual-stack wildcard listener as "::".
		{name: "all interfaces", host: "0.0.0.0", match: net.IP.IsUnspecified},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			listener, errListen := listenOAuthCallback(tt.host, 0)
			if errListen != nil {
				t.Fatalf("listenOAuthCallback(%q) error: %v", tt.host, errListen)
			}
			defer func() {
				if errClose := listener.Close(); errClose != nil {
					t.Logf("listener close error: %v", errClose)
				}
			}()
			if got := listener.Addr().(*net.TCPAddr).IP; !tt.match(got) {
				t.Fatalf("listenOAuthCallback(%q) bound to %s", tt.host, got)
			}
		})
	}
}
