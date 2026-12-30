package auth

import (
	"net"
	"net/http"
	"testing"
)

func TestOAuthCallbackServersUseHost(t *testing.T) {
	// TEST-NET-1 is never assigned locally, so binding fails only if the host is honored.
	const unassignedHost = "192.0.2.1"
	servers := map[string]func(host string, port int, state string) (*http.Server, int, <-chan callbackResult, error){
		"antigravity":  startAntigravityCallbackServer,
		"google-ultra": startGoogleUltraCallbackServer,
	}
	for name, start := range servers {
		t.Run(name, func(t *testing.T) {
			srv, _, _, errStart := start(unassignedHost, allocateFreeCallbackPort(t), "state")
			if errStart == nil {
				_ = srv.Close()
				t.Fatalf("callback server ignored host %s", unassignedHost)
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
