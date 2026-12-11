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
func TestNewAntigravityAuthALPNFollowsSuppliedPlatformWithoutProcessDefault(t *testing.T) {
	misc.SetAntigravityDefaultPlatform("")
	t.Cleanup(func() { misc.SetAntigravityDefaultPlatform("") })

	cfg := &config.Config{}
	cfg.Antigravity.UserAgentPlatform = "linux/amd64"
	transport, ok := NewAntigravityAuth(cfg, nil).httpClient.Transport.(*http.Transport)
	if !ok || transport.TLSClientConfig == nil {
		t.Fatalf("transport = %T, want *http.Transport with a TLS config", NewAntigravityAuth(cfg, nil).httpClient.Transport)
	}
	if got := transport.TLSClientConfig.NextProtos; len(got) != 1 || got[0] != "http/1.1" {
		t.Fatalf("ALPN = %v, want [http/1.1]", got)
	}

	transport = NewAntigravityAuth(&config.Config{}, nil).httpClient.Transport.(*http.Transport)
	if got := transport.TLSClientConfig.NextProtos; got != nil {
		t.Fatalf("default platform ALPN = %v, want none", got)
	}
}

// The service resolves its platform once: a later change of the process default moves neither its User-Agent nor
// its client's ALPN, so the two keep naming the same platform.
func TestNewAntigravityAuthKeepsOnePlatformForUserAgentAndALPN(t *testing.T) {
	misc.SetAntigravityDefaultPlatform("linux/amd64")
	t.Cleanup(func() { misc.SetAntigravityDefaultPlatform("") })

	svc := NewAntigravityAuth(&config.Config{}, nil)
	misc.SetAntigravityDefaultPlatform("")

	if ua := svc.shortUserAgent(); !strings.Contains(ua, "os_type=linux; arch=amd64") {
		t.Fatalf("User-Agent after the default changed = %q, want the Linux one the service started with", ua)
	}
	transport := svc.httpClient.Transport.(*http.Transport)
	if got := transport.TLSClientConfig.NextProtos; len(got) != 1 || got[0] != "http/1.1" {
		t.Fatalf("ALPN = %v, want [http/1.1]", got)
	}
}

func TestAntigravityAuthSetUserAgentReplacesThePlatformUserAgent(t *testing.T) {
	misc.SetAntigravityDefaultPlatform("")
	svc := NewAntigravityAuth(&config.Config{}, &http.Client{})
	const linux = "antigravity/hub/2.39.0 (aidev_client; os_type=linux; arch=amd64; cl=1038497264)"

	svc.SetUserAgent(linux)
	if got := svc.shortUserAgent(); got != linux {
		t.Fatalf("shortUserAgent() = %q, want %q", got, linux)
	}
	if got := svc.onboardUserAgent(); got != linux {
		t.Fatalf("onboardUserAgent() = %q, want %q", got, linux)
	}
	svc.SetUserAgent("")
	if got := svc.shortUserAgent(); !strings.Contains(got, "os_type=darwin; arch=arm64") {
		t.Fatalf("shortUserAgent() after clearing = %q, want the platform's own", got)
	}
}
