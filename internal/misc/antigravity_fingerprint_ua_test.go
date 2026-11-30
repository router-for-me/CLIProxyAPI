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
	// Only the platform fragment differs: swapping it back must reproduce the default UA exactly,
	// so the release version and changelist are untouched.
	if got := strings.Replace(winUA, "os_type=win32; arch=x64", "os_type=darwin; arch=arm64", 1); got != defUA {
		t.Fatalf("only the platform fragment may differ: win=%q default=%q", winUA, defUA)
	}
	if winUA == defUA {
		t.Fatalf("win UA should differ from default UA")
	}
}
