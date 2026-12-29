package publication

import (
	"net/url"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
)

// ClaudeNativeToolSearchSupported checks one upstream model and credential.
// The caller owns the global tool-search switch and any key-specific opt-in.
func ClaudeNativeToolSearchSupported(attributes map[string]string, upstreamModel string, configured bool) bool {
	if helps.ClaudeModelLacksToolSearch(upstreamModel) {
		return false
	}
	base := strings.TrimSpace(attributes["base_url"])
	if base == "" || configured || strings.EqualFold(strings.TrimSpace(attributes["native_tool_search"]), "true") {
		return true
	}
	parsed, errParse := url.Parse(base)
	return errParse == nil && helps.IsAnthropicUpstreamURL(parsed)
}
