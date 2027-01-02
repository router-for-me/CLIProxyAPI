package helps

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"slices"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

func TestCodexForceHTTP1ClientHello(t *testing.T) {
	const enabled = "upstream: {codex: {force-http1: true}}"
	for _, tc := range []struct {
		name, yaml, path string
		wantHTTP1Only    bool
	}{
		{"default", "config-version: 8", "/backend-api/codex/responses", false},
		{"enabled", enabled, "/backend-api/codex/responses", true},
		{"compact", enabled, "/backend-api/codex/responses/compact", true},
		{"other path", enabled, "/backend-api/other", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := config.ParseConfigBytes([]byte(tc.yaml))
			if err != nil {
				t.Fatal(err)
			}
			client := NewUtlsHTTPClient(t.Context(), cfg, nil, 0)
			rt := client.Transport.(*fallbackRoundTripper).chrome.(*utlsRoundTripper)
			local, peer := net.Pipe()
			defer peer.Close()
			rt.dialer = contextDialerFunc(func(context.Context, string, string) (net.Conn, error) {
				return local, nil
			})
			// Inspect the actual offered protocols without trusting a test certificate.
			var protocols []string
			server := tls.Server(peer, &tls.Config{
				GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
					protocols = hello.SupportedProtos
					return nil, errors.New("stop after ClientHello")
				},
			})
			done := make(chan error, 1)
			go func() {
				_, errGet := client.Get("https://chatgpt.com" + tc.path)
				done <- errGet
			}()
			if errHandshake := server.HandshakeContext(t.Context()); errHandshake == nil {
				t.Fatal("expected handshake to stop at ClientHello")
			}
			if errGet := <-done; errGet == nil {
				t.Fatal("expected client handshake error")
			}
			if tc.wantHTTP1Only && !slices.Equal(protocols, []string{"http/1.1"}) {
				t.Fatalf("offered %v, want only http/1.1", protocols)
			}
			if !tc.wantHTTP1Only && !slices.Contains(protocols, "h2") {
				t.Fatalf("offered %v, want h2 available", protocols)
			}
		})
	}
}
