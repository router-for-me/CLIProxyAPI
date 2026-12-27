package opencode

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/misc"
)

// RefreshLead is how long before access token expiry proactive refresh begins.
const RefreshLead = 5 * time.Minute

// TokenStorage stores an OpenCode OAuth credential file.
type TokenStorage struct {
	Type         string `json:"type"`
	AuthKind     string `json:"auth_kind,omitempty"`
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	TokenType    string `json:"token_type,omitempty"`
	Scope        string `json:"scope,omitempty"`
	ExpiresIn    int64  `json:"expires_in,omitempty"`
	Expired      string `json:"expired,omitempty"`
	LastRefresh  string `json:"last_refresh,omitempty"`
	Email        string `json:"email,omitempty"`
	UserID       string `json:"user_id,omitempty"`
	OrgID        string `json:"org_id,omitempty"`
	OrgName      string `json:"org_name,omitempty"`
	Server       string `json:"server"`

	Metadata map[string]any `json:"-"`
}

// SetMetadata lets the token store merge runtime metadata before saving.
func (ts *TokenStorage) SetMetadata(meta map[string]any) {
	if ts != nil {
		ts.Metadata = meta
	}
}

// RawJSON returns the structured storage payload for identity and fingerprint helpers.
func (ts *TokenStorage) RawJSON() []byte {
	if ts == nil {
		return nil
	}
	data, errMarshal := json.Marshal(ts)
	if errMarshal != nil {
		return nil
	}
	return data
}

// SaveTokenToFile serializes the credential to disk.
func (ts *TokenStorage) SaveTokenToFile(authFilePath string) error {
	if ts == nil {
		return fmt.Errorf("opencode token storage: storage is nil")
	}
	misc.LogSavingCredentials(authFilePath)
	ts.Type = ProviderID
	if ts.AuthKind == "" {
		ts.AuthKind = "oauth"
	}
	if server, err := NormalizeServer(ts.Server); err == nil {
		ts.Server = server
	}
	if err := os.MkdirAll(filepath.Dir(authFilePath), 0o700); err != nil {
		return fmt.Errorf("opencode token storage: create directory: %w", err)
	}
	data, errMerge := misc.MergeMetadata(ts, ts.Metadata)
	if errMerge != nil {
		return fmt.Errorf("opencode token storage: merge metadata: %w", errMerge)
	}
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetIndent("", "  ")
	if errEncode := encoder.Encode(data); errEncode != nil {
		return fmt.Errorf("opencode token storage: encode token file: %w", errEncode)
	}
	if errWrite := misc.WriteFileAtomic(authFilePath, buf.Bytes(), 0o600); errWrite != nil {
		return fmt.Errorf("opencode token storage: write token file: %w", errWrite)
	}
	return nil
}

// IsExpired reports whether the token is at or inside the proactive refresh window.
func (ts *TokenStorage) IsExpired(now time.Time) bool {
	if ts == nil || strings.TrimSpace(ts.Expired) == "" {
		return false
	}
	if now.IsZero() {
		now = time.Now()
	}
	expiry, err := time.Parse(time.RFC3339, strings.TrimSpace(ts.Expired))
	if err != nil {
		return true
	}
	return !expiry.After(now.Add(RefreshLead))
}

// NeedsRefresh reports whether the storage has a refresh token and needs renewal.
func (ts *TokenStorage) NeedsRefresh(now time.Time) bool {
	return ts != nil && strings.TrimSpace(ts.RefreshToken) != "" && ts.IsExpired(now)
}

// TokenData is the OAuth token response from OpenCode.
type TokenData struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	TokenType    string `json:"token_type"`
	Scope        string `json:"scope"`
	ExpiresIn    int64  `json:"expires_in"`
	OrgID        string `json:"org_id"`
	ExpiresAt    int64  `json:"-"`
}

// Identity is the authenticated OpenCode user.
type Identity struct {
	ID    string `json:"id"`
	Email string `json:"email"`
}

// Organization is an OpenCode organization membership.
type Organization struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// DeviceCodeResponse is the RFC 8628 device authorization response.
type DeviceCodeResponse struct {
	DeviceCode              string `json:"device_code"`
	UserCode                string `json:"user_code"`
	VerificationURI         string `json:"verification_uri,omitempty"`
	VerificationURIComplete string `json:"verification_uri_complete"`
	ExpiresIn               int    `json:"expires_in"`
	Interval                int    `json:"interval"`
}

// AuthBundle bundles a completed device login with its selected identity and organization.
type AuthBundle struct {
	TokenData    *TokenData
	Identity     Identity
	Organization Organization
	Server       string
}

// CredentialFileName deterministically identifies one (server, user, organization) credential.
func CredentialFileName(server, userID, orgID string) string {
	normalized, err := NormalizeServer(server)
	if err != nil {
		normalized = DefaultConsoleServer
	}
	userSlug := credentialSlug(userID)
	if userSlug == "" {
		userSlug = "user"
	}
	orgSlug := credentialSlug(orgID)
	if orgSlug == "" {
		orgSlug = "default"
	}
	seed := normalized + "\x00" + strings.TrimSpace(userID) + "\x00" + strings.TrimSpace(orgID)
	sum := sha256.Sum256([]byte(seed))
	suffix := hex.EncodeToString(sum[:])[:12]
	return fmt.Sprintf("opencode-%s-%s-%s.json", userSlug, orgSlug, suffix)
}

func credentialSlug(raw string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(raw)) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		case r == '-' || r == '_' || r == '.':
			if b.Len() > 0 && !strings.HasSuffix(b.String(), "-") {
				b.WriteByte('-')
			}
		}
		if b.Len() >= 24 {
			break
		}
	}
	return strings.Trim(b.String(), "-")
}
