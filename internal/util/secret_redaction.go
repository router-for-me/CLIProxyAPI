package util

import (
	"github.com/MoeForge/moego/regexp"
)

var (
	googleAccessTokenSecretRe  = regexp.MustCompile(`\bya29\.[A-Za-z0-9._-]+`)
	googleRefreshTokenSecretRe = regexp.MustCompile(`\b1//[A-Za-z0-9._-]+`)
	apiKeySecretRe             = regexp.MustCompile(`\bsk-[A-Za-z0-9._-]{16,}`)
	// Match query-delimited, JSON-escaped (\u0026 / \u003f), start-of-string,
	// whitespace-delimited, or punctuation-delimited plt=* values while keeping
	// already-redacted [REDACTED]/[redacted] placeholders idempotent.
	appealPLTSecretRe = regexp.MustCompile(`(?i)(^|[?&\s"'(=,:;\[]|\\u0026|\\u003f)plt=(?:\[redacted\]|[^\s&"'<>\\,;)}\]])+`)
)

// RedactCredentialSecrets replaces bare Google OAuth access/refresh tokens
// (ya29.*, 1//*), sk-* API keys, and query or standalone plt=* values with
// [REDACTED] while preserving surrounding text and JSON syntax.
func RedactCredentialSecrets(s string) string {
	return RedactCredentialSecretsWith(s, "[REDACTED]", "[REDACTED]")
}

// RedactCredentialSecretsWith replaces bare credential tokens with
// tokenReplacement and query or standalone plt=* values with pltReplacement.
func RedactCredentialSecretsWith(s, tokenReplacement, pltReplacement string) string {
	if s == "" {
		return s
	}
	s = appealPLTSecretRe.ReplaceAllString(s, "${1}plt="+pltReplacement)
	s = googleAccessTokenSecretRe.ReplaceAllString(s, tokenReplacement)
	s = googleRefreshTokenSecretRe.ReplaceAllString(s, tokenReplacement)
	s = apiKeySecretRe.ReplaceAllString(s, tokenReplacement)
	return s
}
