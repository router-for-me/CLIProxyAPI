package auth

import (
	"path"
	"strings"
	"unicode/utf8"
)

const maxAuthFileBasenameLen = 255

// AuthFileBasename returns a sanitized basename for the credential's backing file
// without exposing host directory paths or falling back to arbitrary auth IDs.
// Candidates are evaluated in order: auth.FileName, then auth.Attributes["path"].
// Returns "" when no valid file path candidate is present.
func AuthFileBasename(auth *Auth) string {
	if auth == nil {
		return ""
	}
	candidates := []string{auth.FileName}
	if auth.Attributes != nil {
		candidates = append(candidates, auth.Attributes[AttributePath])
	}
	for _, candidate := range candidates {
		if base := sanitizeAuthFileBasename(candidate); base != "" {
			return base
		}
	}
	return ""
}

func sanitizeAuthFileBasename(raw string) string {
	if containsASCIIControl(raw) {
		return ""
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	normalized := strings.ReplaceAll(trimmed, "\\", "/")
	normalized = strings.TrimRight(normalized, "/")
	if normalized == "" {
		return ""
	}
	// Reject bare Windows drive prefixes such as "C:" after trimming slashes.
	if len(normalized) == 2 && normalized[1] == ':' {
		return ""
	}
	base := path.Base(normalized)
	if base == "" || base == "." || base == ".." || base == "/" {
		return ""
	}
	if len(base) > maxAuthFileBasenameLen {
		base = truncateUTF8Bytes(base, maxAuthFileBasenameLen)
	}
	return base
}

func sanitizeProviderForLog(provider string) string {
	var b strings.Builder
	b.Grow(len(provider))
	for _, r := range provider {
		if r < 0x20 || r == 0x7f {
			continue
		}
		b.WriteRune(r)
	}
	cleaned := strings.TrimSpace(b.String())
	if cleaned == "" {
		return "unknown"
	}
	return cleaned
}

func authFileLabelForLog(auth *Auth) string {
	if base := AuthFileBasename(auth); base != "" {
		return base
	}
	return "unknown"
}

func containsASCIIControl(value string) bool {
	for i := 0; i < len(value); i++ {
		if value[i] < 0x20 || value[i] == 0x7f {
			return true
		}
	}
	return false
}

func truncateUTF8Bytes(value string, limit int) string {
	if limit <= 0 || len(value) <= limit {
		return value
	}
	end := 0
	for index := range value {
		if index > limit {
			break
		}
		end = index
	}
	if end == 0 && len(value) > 0 {
		_, size := utf8.DecodeRuneInString(value)
		if size <= limit {
			return value[:size]
		}
		return ""
	}
	return value[:end]
}
