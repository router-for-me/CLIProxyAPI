package googleultra

import (
	"fmt"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/misc"
)

// GoogleUltraTokenStorage persists Google AI Ultra OAuth credentials and device-bound DPoP material.
type GoogleUltraTokenStorage struct {
	AccessToken      string         `json:"access_token"`
	RefreshToken     string         `json:"refresh_token"`
	TokenType        string         `json:"token_type,omitempty"`
	ExpiresIn        int64          `json:"expires_in"`
	Timestamp        int64          `json:"timestamp"`
	Expired          string         `json:"expired"`
	LastRefresh      string         `json:"last_refresh"`
	RefreshExpiresAt int64          `json:"refresh_expires_at,omitempty"`
	Email            string         `json:"email,omitempty"`
	AccountID        string         `json:"account_id,omitempty"`
	SubscriptionType string         `json:"subscription_type,omitempty"`
	Scope            string         `json:"scope,omitempty"`
	DPoP             *DPoPConfig    `json:"dpop,omitempty"`
	Type             string         `json:"type"`
	metadata         map[string]any `json:"-"`
}

// SetMetadata attaches additional top-level metadata fields to persist alongside token fields.
func (ts *GoogleUltraTokenStorage) SetMetadata(meta map[string]any) {
	ts.metadata = meta
}

// SaveTokenToFile serializes the Google AI Ultra token storage to disk with owner-only permissions.
func (ts *GoogleUltraTokenStorage) SaveTokenToFile(authFilePath string) error {
	if ts == nil {
		return fmt.Errorf("google-ultra: token storage is nil")
	}
	misc.LogSavingCredentials(authFilePath)
	if ts.Type == "" {
		ts.Type = ProviderID
	}
	payload := make(map[string]any)
	for k, v := range ts.metadata {
		payload[k] = v
	}
	payload["type"] = ts.Type
	payload["access_token"] = ts.AccessToken
	payload["refresh_token"] = ts.RefreshToken
	if ts.TokenType != "" {
		payload["token_type"] = ts.TokenType
	}
	payload["expires_in"] = ts.ExpiresIn
	payload["timestamp"] = ts.Timestamp
	payload["expired"] = ts.Expired
	payload["last_refresh"] = ts.LastRefresh
	if ts.RefreshExpiresAt > 0 {
		payload["refresh_expires_at"] = ts.RefreshExpiresAt
	}
	if ts.Email != "" {
		payload["email"] = ts.Email
	}
	if ts.AccountID != "" {
		payload["account_id"] = ts.AccountID
	}
	if ts.SubscriptionType != "" {
		payload["subscription_type"] = ts.SubscriptionType
	}
	if ts.Scope != "" {
		payload["scope"] = ts.Scope
	}
	if dpopMap := DPoPToMetadataMap(ts.DPoP); dpopMap != nil {
		payload["dpop"] = dpopMap
	}

	raw, errMarshal := json.MarshalIndent(payload, "", "  ")
	if errMarshal != nil {
		return fmt.Errorf("google-ultra: failed to marshal token storage: %w", errMarshal)
	}

	if errWrite := misc.WriteFileAtomic(authFilePath, raw, 0o600); errWrite != nil {
		return fmt.Errorf("google-ultra: failed to write token file: %w", errWrite)
	}
	return nil
}
