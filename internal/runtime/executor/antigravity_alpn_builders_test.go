package executor

import (
	"context"
	"net/http"
	"slices"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/misc"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// Each Antigravity client builder is paired here with the User-Agent its requests send, so a client whose ALPN
// names another platform than that User-Agent fails a test.

const (
	alpnTestLinuxUA = "antigravity/hub/2.39.0 (aidev_client; os_type=linux; arch=amd64; cl=1038497264)"
	alpnTestMacUA   = "antigravity/2.36.0 darwin/arm64"
)

type antigravityALPNCase struct {
	name     string
	attrs    map[string]string
	platform string
}

func antigravityALPNCases() []antigravityALPNCase {
	var cases []antigravityALPNCase
	for _, platform := range []string{"", "linux/amd64"} {
		for _, c := range []antigravityALPNCase{
			{name: "no-override"},
			{name: "linux-user-agent", attrs: map[string]string{"user_agent": alpnTestLinuxUA}},
			{name: "mac-user-agent", attrs: map[string]string{"user_agent": alpnTestMacUA}},
			{name: "linux-header-mac-user-agent", attrs: map[string]string{"header:User-Agent": alpnTestLinuxUA, "user_agent": alpnTestMacUA}},
			{name: "mac-header", attrs: map[string]string{"header:User-Agent": alpnTestMacUA}},
		} {
			c.platform = platform
			c.name = c.name + "/platform=" + platform
			cases = append(cases, c)
		}
	}
	return cases
}

func (c antigravityALPNCase) setup(t *testing.T, id string) (*config.Config, *cliproxyauth.Auth) {
	t.Helper()
	ResetAntigravityTransports()
	misc.SetAntigravityDefaultPlatform(c.platform)
	t.Cleanup(func() {
		misc.SetAntigravityDefaultPlatform("")
		ResetAntigravityTransports()
	})
	cfg := &config.Config{}
	cfg.Antigravity.UserAgentPlatform = c.platform
	auth := antigravityAuthWithIDAndProxy(id, "")
	auth.Attributes = map[string]string{}
	for key, value := range c.attrs {
		auth.Attributes[key] = value
	}
	return cfg, auth
}

// executorWireUserAgent is the User-Agent an executor request sends: resolveUserAgent, then the custom headers.
func executorWireUserAgent(t *testing.T, auth *cliproxyauth.Auth, cfg *config.Config) string {
	t.Helper()
	req, errReq := http.NewRequest(http.MethodPost, "https://cloudcode-pa.googleapis.com/v1internal:generateContent", nil)
	if errReq != nil {
		t.Fatal(errReq)
	}
	req.Header.Set("User-Agent", resolveUserAgent(auth, cfg))
	util.ApplyCustomHeadersFromAttrs(req, auth.Attributes)
	return req.Header.Get("User-Agent")
}

func assertClientALPNFollowsUserAgent(t *testing.T, client *http.Client, userAgent string) {
	t.Helper()
	if client == nil {
		t.Fatal("expected a client")
	}
	transport, ok := client.Transport.(*http.Transport)
	if !ok || transport.TLSClientConfig == nil {
		t.Fatalf("transport = %T, want *http.Transport with a TLS config", client.Transport)
	}
	if got, want := transport.TLSClientConfig.NextProtos, misc.AntigravityALPNProtocolsForUserAgent(userAgent); !slices.Equal(got, want) {
		t.Fatalf("ALPN = %v, want %v for the User-Agent sent (%q)", got, want, userAgent)
	}
}

func TestAntigravityDirectPoolALPNFollowsTheUserAgentSent(t *testing.T) {
	for _, c := range antigravityALPNCases() {
		t.Run(c.name, func(t *testing.T) {
			cfg, auth := c.setup(t, "alpn-direct")
			assertClientALPNFollowsUserAgent(t, newAntigravityHTTPClient(context.Background(), cfg, auth, 0), executorWireUserAgent(t, auth, cfg))
		})
	}
}

func TestAntigravityProxiedPoolALPNFollowsTheUserAgentSent(t *testing.T) {
	for _, c := range antigravityALPNCases() {
		t.Run(c.name, func(t *testing.T) {
			cfg, auth := c.setup(t, "alpn-proxied")
			auth.ProxyURL = "http://127.0.0.1:9"
			assertClientALPNFollowsUserAgent(t, newAntigravityHTTPClient(context.Background(), cfg, auth, 0), executorWireUserAgent(t, auth, cfg))
		})
	}
}

// OAuth refresh sends no Hub User-Agent; its connection follows the platform the credential's own User-Agent names.
func TestAntigravityOAuthRefreshClientALPNFollowsTheCredentialUserAgent(t *testing.T) {
	for _, c := range antigravityALPNCases() {
		t.Run(c.name, func(t *testing.T) {
			cfg, auth := c.setup(t, "alpn-refresh")
			client, cleanup := newAntigravityOAuthHTTPClient(context.Background(), cfg, auth, 0)
			defer cleanup()
			assertClientALPNFollowsUserAgent(t, client, resolveUserAgent(auth, cfg))
		})
	}
}

// Downscoped token minting sends no Hub User-Agent either.
func TestAntigravityTokenMintingClientALPNFollowsTheCredentialUserAgent(t *testing.T) {
	for _, c := range antigravityALPNCases() {
		t.Run(c.name, func(t *testing.T) {
			cfg, auth := c.setup(t, "alpn-minting")
			client, cleanup := newAntigravityAICodeOAuthHTTPClient(context.Background(), cfg, auth)
			defer cleanup()
			assertClientALPNFollowsUserAgent(t, client, resolveUserAgent(auth, cfg))
		})
	}
}

// The quota probe sends resolveLoadCodeAssistUserAgent through the SDK request builder, which applies no custom
// headers.
func TestAntigravityQuotaProbeClientALPNFollowsTheUserAgentSent(t *testing.T) {
	for _, c := range antigravityALPNCases() {
		t.Run(c.name, func(t *testing.T) {
			cfg, auth := c.setup(t, "alpn-quota")
			client, cleanup := newAntigravityAICodeCreditsProbeHTTPClient(context.Background(), cfg, auth)
			defer cleanup()
			assertClientALPNFollowsUserAgent(t, client, resolveLoadCodeAssistUserAgent(auth, cfg))
		})
	}
}

// Project discovery sends antigravity.NewAntigravityAuth's Hub User-Agent for the configured platform.
func TestAntigravityProjectDiscoveryClientALPNFollowsTheUserAgentSent(t *testing.T) {
	for _, c := range antigravityALPNCases() {
		t.Run(c.name, func(t *testing.T) {
			cfg, auth := c.setup(t, "alpn-discovery")
			client, cleanup := newAntigravityProjectDiscoveryHTTPClient(context.Background(), cfg, auth)
			defer cleanup()
			sent := misc.AntigravityUserAgentForPlatform(misc.AntigravityEffectivePlatform(cfg.Antigravity.UserAgentPlatform))
			assertClientALPNFollowsUserAgent(t, client, sent)
		})
	}
}
