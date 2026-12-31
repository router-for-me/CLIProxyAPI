package googleultra

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/mail"
	"path/filepath"
	"strings"
	"unicode"

	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// NormalizeCredentialEmail validates a bare email address for use as a credential filename component.
func NormalizeCredentialEmail(email string) string {
	if strings.IndexFunc(email, unicode.IsControl) >= 0 {
		return ""
	}
	email = strings.TrimSpace(email)
	if len(email) > 240 || strings.Count(email, "@") != 1 || strings.Contains(email, "..") || strings.ContainsAny(email, `/\:*?"<>|`) {
		return ""
	}
	if strings.IndexFunc(email, func(r rune) bool { return r < '!' || r > '~' }) >= 0 {
		return ""
	}
	if addr, errParse := mail.ParseAddress(email); errParse != nil || addr.Address != email || addr.Name != "" {
		return ""
	}
	return email
}

// SubjectCredentialFileName returns a safe filename derived solely from the stable Google subject.
func SubjectCredentialFileName(accountID string) string {
	sub := strings.TrimSpace(accountID)
	if sub == "" {
		return ProviderID + "-account.json"
	}
	if safe := sanitizeFilenameSegment(sub); safe != "" {
		return ProviderID + "-" + safe + ".json"
	}
	sum := sha256.Sum256([]byte(sub))
	return fmt.Sprintf("%s-%x.json", ProviderID, sum[:8])
}

// FindMatchingCredential locates an existing google-ultra credential matching the same Google subject
// (falling back to email only when an older credential has no stored account_id).
// It also reports whether an existing credential already owns target.FileName under a different subject.
func FindMatchingCredential(ctx context.Context, store coreauth.Store, target *coreauth.Auth) (matched *coreauth.Auth, filenameConflict bool, err error) {
	if store == nil || target == nil || !strings.EqualFold(strings.TrimSpace(target.Provider), ProviderID) {
		return nil, false, nil
	}
	targetSub := metadataString(target.Metadata, "account_id")
	targetEmail := strings.ToLower(NormalizeCredentialEmail(metadataString(target.Metadata, "email")))
	targetFile := filepath.Base(strings.TrimSpace(target.FileName))

	existingList, errList := store.List(ctx)
	if errList != nil {
		return nil, false, errList
	}
	var emailFallback *coreauth.Auth
	for _, existing := range existingList {
		if existing == nil || !strings.EqualFold(strings.TrimSpace(existing.Provider), ProviderID) {
			continue
		}
		existingSub := metadataString(existing.Metadata, "account_id")
		existingEmail := strings.ToLower(NormalizeCredentialEmail(metadataString(existing.Metadata, "email")))
		existingFile := filepath.Base(strings.TrimSpace(existing.FileName))
		if existingFile == "" {
			existingFile = filepath.Base(strings.TrimSpace(existing.ID))
		}

		if targetSub != "" && existingSub != "" {
			if existingSub == targetSub {
				return existing, false, nil
			}
			if targetFile != "" && strings.EqualFold(existingFile, targetFile) {
				filenameConflict = true
			}
			continue
		}
		if existingSub == "" && targetEmail != "" && existingEmail == targetEmail && emailFallback == nil {
			emailFallback = existing
		}
	}
	return emailFallback, filenameConflict, nil
}

func metadataString(meta map[string]any, key string) string {
	if meta == nil {
		return ""
	}
	v, _ := meta[key].(string)
	return strings.TrimSpace(v)
}

// CredentialFileName returns a deterministic safe filename for a Google AI Ultra credential.
func CredentialFileName(email, accountID string) string {
	if normalized := NormalizeCredentialEmail(email); normalized != "" {
		return ProviderID + "-" + normalized + ".json"
	}
	sub := strings.TrimSpace(accountID)
	if sub != "" {
		safe := sanitizeFilenameSegment(sub)
		if safe != "" {
			return ProviderID + "-" + safe + ".json"
		}
		sum := sha256.Sum256([]byte(sub))
		return fmt.Sprintf("%s-%x.json", ProviderID, sum[:8])
	}
	return ProviderID + "-account.json"
}

func sanitizeFilenameSegment(raw string) string {
	if len(raw) == 0 || len(raw) > 128 {
		return ""
	}
	var b strings.Builder
	b.Grow(len(raw))
	for _, r := range raw {
		switch {
		case r >= 'a' && r <= 'z':
			b.WriteRune(r)
		case r >= 'A' && r <= 'Z':
			b.WriteRune(r)
		case r >= '0' && r <= '9':
			b.WriteRune(r)
		case r == '-' || r == '_':
			b.WriteRune(r)
		default:
			return ""
		}
	}
	return b.String()
}
