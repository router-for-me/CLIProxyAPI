package antigravity

import (
	"crypto/sha256"
	"fmt"
	"net/mail"
	"os"
	"strings"
	"unicode"

	"github.com/MoeForge/moego/json"
)

// NormalizeCredentialEmail accepts a bare email address safe to use as a legacy filename component.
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

// CredentialFileName returns the legacy filename for a valid email.
func CredentialFileName(email string) string {
	if email = NormalizeCredentialEmail(email); email == "" {
		return ""
	}
	return "antigravity-" + email + ".json"
}

func validLoginSubject(subject string) bool {
	if len(subject) == 0 || len(subject) > 128 {
		return false
	}
	for _, r := range subject {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

const LoginAccountBindingKey = "antigravity_account_binding"

// LoginAccountBinding returns a pseudonymous binding to the verified Google subject.
func LoginAccountBinding(subject string) string {
	if !validLoginSubject(subject) {
		return ""
	}
	return fmt.Sprintf("%x", sha256.Sum256([]byte("antigravity-google-subject:"+subject)))
}

// CheckLoginCredentialOwner rejects a new login overwriting a different credential.
// Explicit recovery of a legacy file may use its existing email binding.
func CheckLoginCredentialOwner(candidate, existing map[string]any, allowLegacy bool) error {
	binding, _ := candidate[LoginAccountBindingKey].(string)
	if binding == "" {
		return nil
	}
	provider, _ := existing["type"].(string)
	if strings.EqualFold(strings.TrimSpace(provider), "antigravity") {
		existingBinding, _ := existing[LoginAccountBindingKey].(string)
		if binding == existingBinding {
			return nil
		}
		if existingBinding == "" && allowLegacy {
			email, _ := candidate["email"].(string)
			existingEmail, _ := existing["email"].(string)
			if email = NormalizeCredentialEmail(email); email != "" && strings.EqualFold(email, NormalizeCredentialEmail(existingEmail)) {
				return nil
			}
		}
	}
	return fmt.Errorf("antigravity: existing credential belongs to a different or unverified account")
}

// CheckLoginCredentialFile verifies the existing destination before a login can replace it.
func CheckLoginCredentialFile(path string, candidate map[string]any, allowLegacy bool) error {
	if binding, _ := candidate[LoginAccountBindingKey].(string); binding == "" {
		return nil
	}
	existing, errRead := ReadLoginCredentialFile(path)
	if errRead != nil || existing == nil {
		return errRead
	}
	return CheckLoginCredentialOwner(candidate, existing, allowLegacy)
}

// ReadLoginCredentialFile reads only a bounded, regular credential file.
// An absent file is returned separately from unreadable or invalid metadata.
func ReadLoginCredentialFile(path string) (map[string]any, error) {
	info, errStat := os.Lstat(path)
	if os.IsNotExist(errStat) {
		return nil, nil
	}
	if errStat != nil || !info.Mode().IsRegular() || info.Size() > maxAntigravityAuthResponseBytes {
		return nil, fmt.Errorf("antigravity: existing credential file cannot be verified")
	}
	file, errOpen := os.Open(path)
	if errOpen != nil {
		return nil, fmt.Errorf("antigravity: existing credential file cannot be verified")
	}
	opened, errOpened := file.Stat()
	if errOpened != nil || !os.SameFile(info, opened) {
		_ = file.Close()
		return nil, fmt.Errorf("antigravity: existing credential file cannot be verified")
	}
	raw, errRead := readBoundedResponseBody(file, maxAntigravityAuthResponseBytes)
	if errClose := file.Close(); errRead != nil || errClose != nil {
		return nil, fmt.Errorf("antigravity: existing credential file cannot be verified")
	}
	var existing map[string]any
	if errDecode := json.Unmarshal(raw, &existing); errDecode != nil || existing == nil {
		return nil, fmt.Errorf("antigravity: existing credential file cannot be verified")
	}
	return existing, nil
}
