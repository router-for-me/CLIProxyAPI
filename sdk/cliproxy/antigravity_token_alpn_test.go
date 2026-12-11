package cliproxy

import (
	"context"
	"net/http"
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

// Shared probes borrow the executor's pooled transport, so the User-Agent they send must name the platform whose
// ALPN that transport offers, a static header:User-Agent included.
func TestAntigravitySharedProbeUserAgentMatchesTheBorrowedTransport(t *testing.T) {
	misc.SetAntigravityDefaultPlatform("")
	executor.ResetAntigravityTransports()
	t.Cleanup(executor.ResetAntigravityTransports)

	const linux = "antigravity/hub/2.39.0 (aidev_client; os_type=linux; arch=amd64; cl=1038497264)"
	cfg := &config.Config{}
	pooling := true
	cfg.Antigravity.ConnectionPool.Enabled = &pooling
	cfg.Antigravity.ConnectionPool.ShareWithProbes = true
	auth := &coreauth.Auth{ID: "shared-probe-header-ua", Provider: "antigravity", Attributes: map[string]string{"header:User-Agent": linux}}

	if got := resolveAntigravityModelUserAgent(auth, cfg); got != linux {
		t.Fatalf("probe User-Agent = %q, want the header:User-Agent value", got)
	}
	client := (&Service{}).antigravitySharedProbeClient(context.Background(), cfg, auth)
	if client == nil {
		t.Fatal("expected a shared probe client")
	}
	transport, ok := client.Transport.(*http.Transport)
	if !ok || transport.TLSClientConfig == nil {
		t.Fatalf("transport = %T, want *http.Transport with a TLS config", client.Transport)
	}
	if got := transport.TLSClientConfig.NextProtos; len(got) != 1 || got[0] != "http/1.1" {
		t.Fatalf("borrowed transport ALPN = %v, want [http/1.1] for the Linux User-Agent the probe sends", got)
	}
}
