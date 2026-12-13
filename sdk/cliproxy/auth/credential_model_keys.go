package auth

import (
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
)

// CredentialModelID identifies execution state without changing the public or billing model.
func CredentialModelID(model string) string { return canonicalModelKey(model) }

func UsesPublishedCredentialModels(provider string) bool {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "copilot", "devin":
		return true
	}
	return false
}

// PublishedModelCandidates returns the literal route first. Copilot only
// accepts a fallback to the base name for recognized thinking suffixes.
func PublishedModelCandidates(provider, requested string) (exact, fallback string) {
	exact = strings.TrimSpace(requested)
	parsed := thinking.ParseSuffix(exact)
	if parsed.HasSuffix && (!strings.EqualFold(strings.TrimSpace(provider), "copilot") || thinking.HasThinkingSuffix(exact)) {
		fallback = strings.TrimSpace(parsed.ModelName)
	}
	return exact, fallback
}

// PublishedExecutionModel gives a registered source suffix priority over
// the alias target's suffix and then the incoming request's suffix.
func PublishedExecutionModel(source, aliasSource, requested string) string {
	model := preserveRequestedModelSuffix(aliasSource, source)
	if model == "" {
		return ""
	}
	request := thinking.ParseSuffix(strings.TrimSpace(requested))
	if request.HasSuffix && !thinking.ParseSuffix(model).HasSuffix {
		model += "(" + request.RawSuffix + ")"
	}
	return model
}

// PublishedCredentialSource also recognizes the metadata ID used by older Copilot catalogs.
func PublishedCredentialSource(source, metadata string, legacyCopilot bool) string {
	return publishedSourceModelID(strings.TrimSpace(source), metadata, legacyCopilot)
}
