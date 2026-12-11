package cliproxy

import (
	"context"
	"net/http"
	"slices"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/misc"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

func TestAntigravityAICodeTokenClientALPNFollowsTheUserAgentSent(t *testing.T) {
	misc.SetAntigravityDefaultPlatform("")
	t.Cleanup(func() { misc.SetAntigravityDefaultPlatform("") })

	client, cleanup, errClient := newAntigravityAICodeProbeTokenClientForUserAgent("", "antigravity/hub/2.39.0 (aidev_client; os_type=linux; arch=amd64; cl=1038497264)")
	if errClient != nil {
		t.Fatalf("client error: %v", errClient)
	}
	defer cleanup()
	if got := client.Transport.(*http.Transport).TLSClientConfig.NextProtos; len(got) != 1 || got[0] != "http/1.1" {
		t.Fatalf("token client ALPN = %v, want [http/1.1]", got)
	}
}

// Probes keep the User-Agent they sent on dev, a static header:User-Agent ignored, so the route fingerprint saved
// with a catalog is unchanged. A probe whose User-Agent names a platform with another ALPN than the credential's
// inference transport gets no shared client and keeps its own.
func TestAntigravityProbeUserAgentAndRouteFingerprintIgnoreStaticCustomUserAgent(t *testing.T) {
	t.Setenv("USE_AICODE", "")
	misc.SetAntigravityDefaultPlatform("")
	executor.ResetAntigravityTransports()
	t.Cleanup(executor.ResetAntigravityTransports)

	const mac = "antigravity/2.36.0 darwin/arm64"
	pooling := true
	cfg := &config.Config{}
	cfg.Antigravity.ConnectionPool.Enabled = &pooling
	cfg.Antigravity.ConnectionPool.ShareWithProbes = true
	plain := &coreauth.Auth{ID: "probe-route-plain", Provider: "antigravity", Attributes: map[string]string{"user_agent": mac}}
	withHeader := &coreauth.Auth{ID: "probe-route-header", Provider: "antigravity", Attributes: map[string]string{
		"user_agent": mac, "header:User-Agent": "antigravity/hub/2.39.0 (aidev_client; os_type=linux; arch=amd64)",
	}}

	if got := resolveAntigravityModelUserAgent(withHeader, cfg); got != mac {
		t.Fatalf("probe User-Agent = %q, want the user_agent attribute as on dev", got)
	}
	want := coreauth.AntigravityCatalogRouteFingerprint("", mac)
	for name, auth := range map[string]*coreauth.Auth{"plain": plain, "header": withHeader} {
		got := antigravityCapabilityRouteFingerprintWithAICode(auth, "", resolveAntigravityModelUserAgent(auth, cfg), resolveAntigravityAICodeModeWithConfig(cfg))
		if got != want {
			t.Fatalf("%s route fingerprint = %q, want %q", name, got, want)
		}
	}

	if client := (&Service{}).antigravitySharedProbeClient(context.Background(), cfg, withHeader, mac); client != nil {
		t.Fatal("a macOS probe must not borrow the Linux inference transport of a credential with a Linux header:User-Agent")
	}
	client := (&Service{}).antigravitySharedProbeClient(context.Background(), cfg, plain, mac)
	if client == nil {
		t.Fatal("a probe should borrow an inference transport with the same ALPN")
	}
	if got := client.Transport.(*http.Transport).TLSClientConfig.NextProtos; got != nil {
		t.Fatalf("borrowed ALPN = %v, want none for the macOS User-Agent", got)
	}
}

// A shared probe client is paired with the User-Agent the probe sends (resolveAntigravityModelUserAgent): it is
// lent only when the borrowed transport's ALPN names the same platform; otherwise the probe builds its own from
// that User-Agent.
func TestAntigravitySharedProbeClientALPNFollowsTheUserAgentSent(t *testing.T) {
	t.Setenv("USE_AICODE", "")
	const linux = "antigravity/hub/2.39.0 (aidev_client; os_type=linux; arch=amd64; cl=1038497264)"
	const mac = "antigravity/2.36.0 darwin/arm64"
	for _, platform := range []string{"", "linux/amd64"} {
		for name, attrs := range map[string]map[string]string{
			"no-override":                 nil,
			"linux-user-agent":            {"user_agent": linux},
			"mac-user-agent":              {"user_agent": mac},
			"linux-header-mac-user-agent": {"header:User-Agent": linux, "user_agent": mac},
			"mac-header":                  {"header:User-Agent": mac},
		} {
			t.Run(name+"/platform="+platform, func(t *testing.T) {
				misc.SetAntigravityDefaultPlatform(platform)
				executor.ResetAntigravityTransports()
				t.Cleanup(func() {
					misc.SetAntigravityDefaultPlatform("")
					executor.ResetAntigravityTransports()
				})
				pooling := true
				cfg := &config.Config{}
				cfg.Antigravity.UserAgentPlatform = platform
				cfg.Antigravity.ConnectionPool.Enabled = &pooling
				cfg.Antigravity.ConnectionPool.ShareWithProbes = true
				auth := &coreauth.Auth{ID: "shared-probe-alpn", Provider: "antigravity", Attributes: attrs}
				sent := resolveAntigravityModelUserAgent(auth, cfg)
				client := (&Service{}).antigravitySharedProbeClient(context.Background(), cfg, auth, sent)
				if client == nil {
					return
				}
				transport, ok := client.Transport.(*http.Transport)
				if !ok || transport.TLSClientConfig == nil {
					t.Fatalf("transport = %T, want *http.Transport with a TLS config", client.Transport)
				}
				if got, want := transport.TLSClientConfig.NextProtos, misc.AntigravityALPNProtocolsForUserAgent(sent); !slices.Equal(got, want) {
					t.Fatalf("borrowed ALPN = %v, want %v for the User-Agent sent (%q)", got, want, sent)
				}
			})
		}
	}
}
