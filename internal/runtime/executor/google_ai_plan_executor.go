package executor

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/googleaiplan"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// googleAIPlanTokenSafetyWindow is how long before expiry a plan access token
// is considered stale and refreshed.
const googleAIPlanTokenSafetyWindow = 2 * time.Minute

// NewGoogleAIPlanExecutor creates a Gemini executor bound to the Google AI plan
// (Google AI Ultra) per-user-quota provider. It runs on the same Interactions
// code path as gemini-interactions, with a Bearer plan token, the
// interactions:createPerUserQuota endpoint and stateless requests (store: false).
func NewGoogleAIPlanExecutor(cfg *config.Config) *GeminiExecutor {
	return &GeminiExecutor{cfg: cfg, identifier: "google-ai-plan"}
}

func isGoogleAIPlanIdentifier(e *GeminiExecutor) bool {
	return e != nil && strings.EqualFold(strings.TrimSpace(e.Identifier()), "google-ai-plan")
}

// googleAIPlanInteractionsPath is the per-user-quota endpoint path the plan
// route serves instead of the plain interactions path.
func googleAIPlanInteractionsPath() string {
	return "/" + glAPIVersion + "/interactions:createPerUserQuota"
}

// applyGoogleAIPlanRequestAuth sets the Bearer plan token on an outgoing request.
func applyGoogleAIPlanRequestAuth(req *http.Request, auth *cliproxyauth.Auth) {
	token := ""
	if auth != nil {
		token = metaStringValue(auth.Metadata, "access_token")
	}
	req.Header.Del("x-goog-api-key")
	req.Header.Del("Authorization")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
}

// GoogleAIPlanRefresh refreshes the plan credential using the DPoP-bound
// refresh token stored in the auth metadata.
func GoogleAIPlanRefresh(ctx context.Context, cfg *config.Config, auth *cliproxyauth.Auth) (*cliproxyauth.Auth, error) {
	if auth == nil {
		return auth, nil
	}
	refreshToken := metaStringValue(auth.Metadata, "refresh_token")
	if refreshToken == "" {
		return nil, statusErr{code: http.StatusUnauthorized, msg: "google-ai-plan: missing refresh token; sign in again"}
	}
	dpopKey, err := googleAIPlanDPoPKey(auth)
	if err != nil {
		return nil, err
	}
	httpClient := helps.NewProxyAwareHTTPClient(ctx, cfg, auth, 0)
	result, errRefresh := googleaiplan.RefreshToken(ctx, httpClient, googleaiplan.RefreshRequest{
		RefreshToken:  refreshToken,
		ClientID:      strings.TrimSpace(auth.Attributes["client_id"]),
		ClientSecret:  strings.TrimSpace(auth.Attributes["client_secret"]),
		DPoPKey:       dpopKey,
		DPoPNonce:     metaStringValue(auth.Metadata, "dpop_nonce"),
		TokenEndpoint: strings.TrimSpace(auth.Attributes["token_endpoint"]),
	})
	if errRefresh != nil {
		return nil, statusErr{code: http.StatusUnauthorized, msg: fmt.Sprintf("google-ai-plan: refresh failed: %v", errRefresh)}
	}
	updated := auth.Clone()
	if updated.Metadata == nil {
		updated.Metadata = make(map[string]any)
	}
	updated.Metadata["access_token"] = result.AccessToken
	if result.RefreshToken != "" {
		updated.Metadata["refresh_token"] = result.RefreshToken
	}
	if result.DPoPNonce != "" {
		updated.Metadata["dpop_nonce"] = result.DPoPNonce
	}
	updated.Metadata["expires"] = time.Now().Add(time.Duration(result.ExpiresIn) * time.Second).UTC().Format(time.RFC3339)
	updated.LastRefreshedAt = time.Now().UTC()
	return updated, nil
}

func googleAIPlanDPoPKey(auth *cliproxyauth.Auth) (*googleaiplan.DPoPKey, error) {
	raw := metaStringValue(auth.Metadata, "dpop_key")
	if raw == "" {
		return nil, statusErr{code: http.StatusUnauthorized, msg: "google-ai-plan: sign-in is not bound to this device; sign in again"}
	}
	var key googleaiplan.DPoPKey
	if err := json.Unmarshal([]byte(raw), &key); err != nil {
		return nil, statusErr{code: http.StatusUnauthorized, msg: fmt.Sprintf("google-ai-plan: invalid DPoP key: %v", err)}
	}
	return &key, nil
}

// googleAIPlanTokenFresh reports whether the stored access token is usable.
func googleAIPlanTokenFresh(auth *cliproxyauth.Auth) bool {
	if auth == nil || metaStringValue(auth.Metadata, "access_token") == "" {
		return false
	}
	expiry, ok := auth.ExpirationTime()
	if !ok {
		return false
	}
	return expiry.After(time.Now().Add(googleAIPlanTokenSafetyWindow))
}
