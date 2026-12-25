package executor

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// A release refresh that lands while a request is being built must not leave the
// billing header and the User-Agent on different versions.
func TestClaudeExecutorKeepsOneVersionPerRequestAcrossRefresh(t *testing.T) {
	const before, after = "2.1.88888", "2.1.99999"
	for _, stabilize := range []bool{false, true} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("stabilize=%t/stream=%t", stabilize, stream), func(t *testing.T) {
				t.Cleanup(helps.SetClaudeCodeVersionForTest(before))
				refreshed := false
				// Cloaking asks for the date after it has read the billing version
				// and before the request headers are built.
				claudeCodeCurrentTimeFunc = func(*config.Config, *cliproxyauth.Auth) time.Time {
					helps.SetClaudeCodeVersionForTest(after)
					refreshed = true
					return time.Date(2026, time.December, 25, 12, 0, 0, 0, time.UTC)
				}
				t.Cleanup(func() { claudeCodeCurrentTimeFunc = nil })

				cfg := &config.Config{ClaudeHeaderDefaults: config.ClaudeHeaderDefaults{StabilizeDeviceProfile: &stabilize}}
				body, headers := runClaudeExecutorCapture(t, cfg, "always", stream, "claude-opus-5-6",
					[]byte(`{"model":"claude-opus-5-6","messages":[{"role":"user","content":"hello"}]}`))
				if !refreshed {
					t.Fatal("the refresh did not land while the request was being built")
				}
				if got, want := headers.Get("User-Agent"), "claude-cli/"+before+" (external, cli)"; got != want {
					t.Errorf("User-Agent = %q, want %q", got, want)
				}
				if got, want := ojson.GetBytes(body, "system.0.text").String(), "cc_version="+before+"."+computeFingerprint("hello", before)+";"; !strings.Contains(got, want) {
					t.Errorf("billing header = %q, want it to contain %q", got, want)
				}
			})
		}
	}
}
