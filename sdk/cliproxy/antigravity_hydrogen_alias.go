package cliproxy

import (
	"maps"
	"slices"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

const (
	antigravityHydrogenBaseID    = "gemini-4-hydrogen"
	antigravityHydrogenCatalogID = "gemini-4-hydrogen-xhigh"
)

// AGY sends the base ID and supplies thinkingLevel in each Gemini request.
// Publish the base name only where the curated Hydrogen entry is available.
func withAntigravityHydrogenBaseAlias(aliases []config.OAuthModelAlias) []config.OAuthModelAlias {
	for _, entry := range aliases {
		if strings.EqualFold(entry.Alias, antigravityHydrogenBaseID) ||
			strings.EqualFold(entry.Name, antigravityHydrogenCatalogID) {
			return aliases
		}
	}
	return append(slices.Clone(aliases), config.OAuthModelAlias{
		Name:  antigravityHydrogenCatalogID,
		Alias: antigravityHydrogenBaseID,
		Fork:  true,
	})
}

func runtimeOAuthModelAliases(cfg *config.Config) map[string][]config.OAuthModelAlias {
	if cfg.Home.Enabled {
		return cfg.OAuthModelAlias
	}
	aliases := maps.Clone(cfg.OAuthModelAlias)
	if aliases == nil {
		aliases = make(map[string][]config.OAuthModelAlias, 1)
	}
	aliases["antigravity"] = withAntigravityHydrogenBaseAlias(aliases["antigravity"])
	return aliases
}
