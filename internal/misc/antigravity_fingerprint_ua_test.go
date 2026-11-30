package misc

import (
	"strings"
	"testing"
	"time"
)

func TestAntigravityUserAgentForPlatform(t *testing.T) {
	restore := SetAntigravityVersionCacheForTest("2.35.2", time.Now().Add(time.Hour))
	defer restore()

	defUA := AntigravityUserAgentForPlatform("")
	if !strings.Contains(defUA, "os_type=darwin; arch=arm64") {
		t.Fatalf("default platform fragment missing: %q", defUA)
	}
	if AntigravityUserAgent() != defUA {
		t.Fatalf("AntigravityUserAgent() must equal default-platform build")
	}

	winUA := AntigravityUserAgentForPlatform("os_type=win32; arch=x64")
	if !strings.Contains(winUA, "os_type=win32; arch=x64") {
		t.Fatalf("win platform fragment missing: %q", winUA)
	}
	// Version and changelist stay intact (release-level), only platform differs.
	if !strings.HasPrefix(winUA, "antigravity/hub/2.35.2 (aidev_client; ") {
		t.Fatalf("version/prefix not preserved: %q", winUA)
	}
	if !strings.Contains(winUA, "cl=1029311855") {
		t.Fatalf("changelist not preserved: %q", winUA)
	}
	if winUA == defUA {
		t.Fatalf("win UA should differ from default UA")
	}
}
