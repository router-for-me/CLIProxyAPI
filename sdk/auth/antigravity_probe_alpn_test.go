package auth

import (
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/misc"
)

func TestAntigravityProbeTransportALPNFollowsTheUserAgentSent(t *testing.T) {
	misc.SetAntigravityDefaultPlatform("")
	t.Cleanup(func() { misc.SetAntigravityDefaultPlatform("") })

	linux, errLinux := newAntigravityProbeTransportForUserAgent("", "antigravity/hub/2.39.0 (aidev_client; os_type=linux; arch=amd64; cl=1038497264)")
	if errLinux != nil || linux == nil {
		t.Fatalf("linux transport = %v, %v", linux, errLinux)
	}
	if got := linux.TLSClientConfig.NextProtos; len(got) != 1 || got[0] != "http/1.1" {
		t.Fatalf("linux probe ALPN = %v, want [http/1.1]", got)
	}
	mac, errMac := newAntigravityProbeTransportForUserAgent("", antigravityProbeUserAgent(""))
	if errMac != nil || mac == nil {
		t.Fatalf("default transport = %v, %v", mac, errMac)
	}
	if got := mac.TLSClientConfig.NextProtos; got != nil {
		t.Fatalf("default probe ALPN = %v, want none", got)
	}
}
