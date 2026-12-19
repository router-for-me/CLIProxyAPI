package executor

import (
	"fmt"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestClaudeExecutor_FullWebSearchReplayAcrossCredentials(t *testing.T) {
	credentialA := &cliproxyauth.Auth{ID: "credential-a"}
	credentialB := &cliproxyauth.Auth{ID: "credential-b"}
	fullHistory := strings.Replace(claudeWebSearchExecutorHistory, `"query":"q"}}`, `"query":"q"},"results":`+claudeWebSearchExecutorResults+`}`, 1)
	for _, stream := range []bool{false, true} {
		for _, cacheEnabled := range []bool{false, true} {
			t.Run(fmt.Sprintf("stream=%t/cache=%t", stream, cacheEnabled), func(t *testing.T) {
				cfg := enabledClaudeWebSearchCacheConfig()
				cfg.Client.Codex.WebSearchResultCache.Enabled = cacheEnabled
				bodies := runClaudeWebSearchScenario(t, cfg, stream, []claudeWebSearchExecutorRun{
					{sessionID: "full-history", auth: credentialA, input: claudeWebSearchExecutorUser},
					{sessionID: "full-history", auth: credentialB, input: fullHistory},
					{sessionID: "full-history", auth: credentialA, input: fullHistory},
				})
				if len(bodies) != 3 {
					t.Fatalf("upstream requests = %d, want 3", len(bodies))
				}
				if got := claudeWebSearchResultContent(t, bodies[1]); got != "[]" {
					t.Errorf("different credential: search result content = %s, want []", got)
				}
				if ojson.GetBytes(bodies[1], "messages.1.content.2.citations").Exists() {
					t.Error("different credential: retained citation")
				}
				if got := claudeWebSearchResultContent(t, bodies[2]); got != claudeWebSearchExecutorResults {
					t.Errorf("original credential: search result content = %s, want original results", got)
				}
				if got := ojson.GetBytes(bodies[2], "messages.1.content.2.citations.0.encrypted_index").String(); got != "IDX_A" {
					t.Errorf("original credential: encrypted_index = %q, want IDX_A", got)
				}
			})
		}
	}
}
