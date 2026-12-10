package auth

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"strings"
	"time"

	kiroauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/kiro"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

// KiroTokenFileMetadataKey overrides the Kiro token cache path in LoginOptions.Metadata.
const KiroTokenFileMetadataKey = "token_file"

// Kiro access tokens live about an hour; refresh well before expiry.
var kiroRefreshLead = 10 * time.Minute

// KiroAuthenticator imports the token the Kiro IDE/CLI stored after sign-in.
type KiroAuthenticator struct {
	// HTTPClient overrides the client used for refresh and model listing (tests).
	HTTPClient *http.Client
}

// NewKiroAuthenticator constructs a Kiro authenticator.
func NewKiroAuthenticator() *KiroAuthenticator { return &KiroAuthenticator{} }

// Provider returns the provider key for Kiro.
func (a *KiroAuthenticator) Provider() string { return "kiro" }

// RefreshLead returns how long before expiry the conductor refreshes Kiro tokens.
func (a *KiroAuthenticator) RefreshLead() *time.Duration { return &kiroRefreshLead }

// Login reads the local Kiro cache, refreshes an expired token, records the
// model catalog when reachable, and returns a "kiro" auth record.
func (a *KiroAuthenticator) Login(ctx context.Context, cfg *config.Config, opts *LoginOptions) (*coreauth.Auth, error) {
	if cfg == nil {
		return nil, fmt.Errorf("cliproxy auth: configuration is required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	paths, err := kiroauth.DefaultLocalPaths()
	if err != nil {
		return nil, err
	}
	if opts != nil {
		if override := strings.TrimSpace(opts.Metadata[KiroTokenFileMetadataKey]); override != "" {
			paths.TokenFile = override
		}
	}
	tok, err := kiroauth.LoadLocal(paths)
	if err != nil {
		return nil, err
	}

	client := a.HTTPClient
	if client == nil {
		client = util.SetProxy(&cfg.SDKConfig, &http.Client{Timeout: 30 * time.Second})
	}
	if tok.AccessToken == "" || time.Until(tok.ExpiresAt) < kiroRefreshLead {
		refreshed, errRefresh := kiroauth.Refresh(ctx, client, tok)
		if errRefresh != nil {
			return nil, fmt.Errorf("kiro: local token is expired and refresh failed (sign in to Kiro again): %w", errRefresh)
		}
		tok = refreshed
	}

	metadata := map[string]any{}
	tok.ApplyTo(metadata)
	metadata[kiroauth.MetaLastRefresh] = time.Now().UTC().Format(time.RFC3339)
	if models, errModels := kiroauth.ListModels(ctx, client, tok); errModels != nil {
		log.Warnf("kiro: could not fetch model catalog, using built-in list: %v", errModels)
	} else if len(models) > 0 {
		entries := make([]any, 0, len(models))
		for _, m := range models {
			entry := map[string]any{"id": m.ID}
			if m.Name != "" {
				entry["name"] = m.Name
			}
			entries = append(entries, entry)
		}
		metadata[kiroauth.MetaModels] = entries
	}

	seed := tok.ProfileArn
	if seed == "" {
		seed = tok.RefreshToken
	}
	if seed == "" {
		// Access-token-only imports still need a per-account file name.
		seed = tok.AccessToken
	}
	digest := sha256.Sum256([]byte(seed))
	providerLabel := tok.Provider
	if providerLabel == "" {
		providerLabel = string(tok.AuthMethod)
	}
	fileName := fmt.Sprintf("kiro-%s-%x.json", sanitizeKiroFileComponent(providerLabel), digest[:6])
	return &coreauth.Auth{
		ID:       fileName,
		Provider: "kiro",
		FileName: fileName,
		Label:    fmt.Sprintf("Kiro (%s)", providerLabel),
		Status:   coreauth.StatusActive,
		Metadata: metadata,
	}, nil
}

func sanitizeKiroFileComponent(s string) string {
	out := strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' {
			return r
		}
		return '_'
	}, strings.ToLower(s))
	if out == "" {
		return "user"
	}
	return out
}
