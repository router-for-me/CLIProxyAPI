package cliproxy

import (
	"net/http"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/misc"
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
