package antigravity

import (
	"net/http"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/misc"
)

// A standalone SDK login builds the auth service straight from its config, without
// server startup or a runtime config apply: the ALPN must follow that config.
func TestNewAntigravityPlatformAuthALPNFollowsSuppliedPlatformWithoutProcessDefault(t *testing.T) {
	misc.SetAntigravityDefaultPlatform("")
	t.Cleanup(func() { misc.SetAntigravityDefaultPlatform("") })

	cfg := &config.Config{}
	cfg.Antigravity.UserAgentPlatform = "linux/amd64"
	transport, ok := NewAntigravityPlatformAuth(cfg, nil).httpClient.Transport.(*http.Transport)
	if !ok || transport.TLSClientConfig == nil {
		t.Fatalf("transport = %T, want *http.Transport with a TLS config", NewAntigravityPlatformAuth(cfg, nil).httpClient.Transport)
	}
	if got := transport.TLSClientConfig.NextProtos; len(got) != 1 || got[0] != "http/1.1" {
		t.Fatalf("ALPN = %v, want [http/1.1]", got)
	}

	transport = NewAntigravityPlatformAuth(&config.Config{}, nil).httpClient.Transport.(*http.Transport)
	if got := transport.TLSClientConfig.NextProtos; got != nil {
		t.Fatalf("default platform ALPN = %v, want none", got)
	}
}

// The service resolves its platform once: a later change of the process default moves neither its User-Agent nor
// its client's ALPN, so the two keep naming the same platform.
func TestNewAntigravityPlatformAuthKeepsOnePlatformForUserAgentAndALPN(t *testing.T) {
	misc.SetAntigravityDefaultPlatform("linux/amd64")
	t.Cleanup(func() { misc.SetAntigravityDefaultPlatform("") })

	svc := NewAntigravityPlatformAuth(&config.Config{}, nil)
	misc.SetAntigravityDefaultPlatform("")

	if ua := svc.shortUserAgent(); !strings.Contains(ua, "os_type=linux; arch=amd64") {
		t.Fatalf("User-Agent after the default changed = %q, want the Linux one the service started with", ua)
	}
	transport := svc.httpClient.Transport.(*http.Transport)
	if got := transport.TLSClientConfig.NextProtos; len(got) != 1 || got[0] != "http/1.1" {
		t.Fatalf("ALPN = %v, want [http/1.1]", got)
	}
}

// The management OAuth endpoints build their service with NewAntigravityAuth: on any platform its client offers no
// ALPN, and its User-Agent names the configured platform, as before the platform ALPN existed.
func TestNewAntigravityAuthKeepsTheNoALPNProfile(t *testing.T) {
	t.Cleanup(func() { misc.SetAntigravityDefaultPlatform("") })
	for _, platform := range []string{"", "linux/amd64", "windows/amd64"} {
		for _, processDefault := range []string{"", "linux/amd64"} {
			misc.SetAntigravityDefaultPlatform(processDefault)
			cfg := &config.Config{}
			cfg.Antigravity.UserAgentPlatform = platform
			svc := NewAntigravityAuth(cfg, nil)
			transport, ok := svc.httpClient.Transport.(*http.Transport)
			if !ok || transport.TLSClientConfig == nil {
				t.Fatalf("transport = %T, want *http.Transport with a TLS config", svc.httpClient.Transport)
			}
			if got := transport.TLSClientConfig.NextProtos; got != nil {
				t.Fatalf("platform=%q default=%q: ALPN = %v, want none", platform, processDefault, got)
			}
			if svc.platform != platform {
				t.Fatalf("platform=%q default=%q: service platform = %q, want the configured value", platform, processDefault, svc.platform)
			}
		}
	}
}
