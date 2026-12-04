package requestmeta

import (
	"strings"

	"github.com/MoeForge/moego/ojson"
	translatorcommon "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/common"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// ServiceTier returns the trimmed request value. Interactions follows the Codex
// converter's precedence for supported tiers before preserving other top-level values.
func ServiceTier(rawJSON []byte, format translator.Format) string {
	topLevel := ojson.GetBytesNoCopy(rawJSON, "service_tier")
	if format == translator.FormatInteractions && translatorcommon.NormalizeCodexServiceTier(topLevel) == "" {
		config := ojson.GetBytesNoCopy(rawJSON, "generation_config")
		if !config.Exists() {
			config = ojson.GetBytesNoCopy(rawJSON, "generationConfig")
		}
		for _, key := range []string{"service_tier", "serviceTier"} {
			if nested := config.Get(key); translatorcommon.NormalizeCodexServiceTier(nested) != "" {
				return strings.TrimSpace(nested.String())
			}
		}
	}
	return strings.TrimSpace(topLevel.String())
}
