package auth

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"strings"
	"time"

	codexauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/codex"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

// CodexRefreshJournal stores grant claims and receipts with the authoritative credential.
type CodexRefreshJournal = codexauth.RefreshJournal
type CodexRefreshOutcomeUnknown = codexauth.RefreshOutcomeUnknownError
type CodexRefreshFailureDiagnostic = codexauth.RefreshFailureDiagnostic

// WithCodexRefreshJournal selects the shared grant journal for this acquisition.
func WithCodexRefreshJournal(ctx context.Context, journal CodexRefreshJournal) context.Context {
	return codexauth.WithRefreshJournal(ctx, journal)
}

// NewCodexGrantClient uses the credential proxy unless the host supplies its own transport.
func NewCodexGrantClient(cfg *config.Config, proxy string, client *http.Client) *codexauth.CodexAuth {
	svc := codexauth.NewCodexAuthWithProxyURL(cfg, proxy)
	if client != nil {
		svc.SetHTTPClient(client)
	}
	return svc
}

// RefreshCodexOuter rotates one outer grant and applies the same metadata and storage patch in both hosts.
func RefreshCodexOuter(ctx context.Context, svc *codexauth.CodexAuth, auth *cliproxyauth.Auth, refreshToken string) (bool, error) {
	if strings.TrimSpace(refreshToken) == "" {
		return false, nil
	}
	if err := svc.PreserveLegacyClaim(ctx, auth.Metadata); err != nil {
		return false, err
	}
	td, err := svc.RefreshTokensWithRetry(ctx, refreshToken, 3)
	if err != nil || td == nil {
		return false, err
	}
	if auth.Metadata == nil {
		auth.Metadata = make(map[string]any)
	}
	auth.Metadata["id_token"] = td.IDToken
	auth.Metadata["access_token"] = td.AccessToken
	if td.RefreshToken != "" {
		auth.Metadata["refresh_token"] = td.RefreshToken
	}
	if td.AccountID != "" {
		auth.Metadata["account_id"] = td.AccountID
	}
	auth.Metadata["email"] = td.Email
	auth.Metadata["expired"] = td.Expire
	auth.Metadata["type"] = "codex"
	auth.Metadata["last_refresh"] = time.Now().Format(time.RFC3339)

	planType := strings.TrimSpace(td.PlanType)
	if planType == "" && td.IDToken != "" {
		if claims, errParse := codexauth.ParseJWTToken(td.IDToken); errParse == nil && claims != nil {
			planType = claims.GetPlanType()
		}
	}
	if planType == "" {
		planType = codexauth.DefaultPlanType
	}
	auth.Metadata["plan_type"] = planType
	clonedAttributes := make(map[string]string, len(auth.Attributes)+1)
	for k, v := range auth.Attributes {
		clonedAttributes[k] = v
	}
	clonedAttributes["plan_type"] = planType
	auth.Attributes = clonedAttributes
	if storage, ok := auth.Storage.(*codexauth.CodexTokenStorage); ok && storage != nil {
		clonedStorage := *storage
		svc.UpdateTokenStorage(&clonedStorage, td)
		clonedStorage.PlanType = planType
		auth.Storage = &clonedStorage
	}
	return true, nil
}

type CodexPKCE = codexauth.PKCECodes

// LegacyCodexGrantClaim identifies old database fences for grant-journal migrations.
func LegacyCodexGrantClaim(metadata map[string]any) string {
	return codexauth.LegacyOuterGrantClaim(metadata)
}

const CodexRefreshOutcomeMetadataKey = "codex_refresh_outcomes"
const CodexClientID = codexauth.ClientID
const CodexTokenEndpoint = codexauth.TokenURL

// ApplyCodexPlan projects stored subscription metadata, including legacy ID-token-only records.
func ApplyCodexPlan(metadata map[string]any, attrs map[string]string) {
	if plan, _ := metadata["plan_type"].(string); strings.TrimSpace(plan) != "" {
		attrs["plan_type"] = strings.TrimSpace(plan)
		return
	}
	id, _ := metadata["id_token"].(string)
	if strings.TrimSpace(id) == "" {
		return
	}
	if claims, err := codexauth.ParseJWTToken(id); err == nil && claims != nil {
		attrs["plan_type"] = claims.GetPlanType()
	} else {
		attrs["plan_type"] = codexauth.DefaultPlanType
	}
}

// RefreshCodexSIWC rotates the independent Sign in with ChatGPT grant. Only
// fields supplied by a completed receipt replace the nested credential.
func RefreshCodexSIWC(ctx context.Context, svc *codexauth.CodexAuth, fields map[string]any) (map[string]any, error) {
	grant, _ := fields["refresh_token"].(string)
	client, _ := fields["client_id"].(string)
	device, _ := fields["device_id"].(string)
	data, err := svc.RefreshSIWCTokensWithRetry(ctx, grant, client, device, 3)
	if err != nil {
		return nil, err
	}
	updated := maps.Clone(fields)
	delete(updated, "expires_at")
	delete(updated, "earliest_refresh_at")
	maps.Copy(updated, data.ToMap())
	return updated, nil
}

// ErrCodexRefreshPending means the preceding rotation must be saved or the
// authoritative credential reloaded before another grant can be consumed.
var ErrCodexRefreshPending = errors.New("codex: previous credential refresh is pending persistence")

// RefreshCodexGrants acquires due partitions on the authoritative host. Save
// the patch whenever acquired is true, even if the active partition failed.
// Custom stores must call Auth.CommitCodexRefresh after the authoritative write.
func RefreshCodexGrants(ctx context.Context, svc *codexauth.CodexAuth, a *cliproxyauth.Auth, now time.Time) (bool, error) {
	if a == nil {
		return false, nil
	}
	plan := cliproxyauth.CodexGrantRefreshPlan(a, now, cliproxyauth.CodexGrantRefreshOptions{Force: cliproxyauth.IsForceRefreshContext(ctx)})
	if !plan.Outer && !plan.SIWC {
		plan = cliproxyauth.CodexGrantRefreshPlan(a, now, cliproxyauth.CodexGrantRefreshOptions{Explicit: true})
	}
	// A clone may have persisted this result. Retire it only on a new
	// attempt; repeated saves of refresh snapshots must remain scoped.
	if patch := a.CodexRefreshPatch; patch != nil && !patch.Pending() {
		a.CodexRefreshPatch = nil
	}
	if !plan.Outer && !plan.SIWC {
		return false, nil
	}
	if a.CodexRefreshPatch != nil {
		return false, ErrCodexRefreshPending
	}
	// RefreshCodexSIWC replaces the nested map rather than mutating it.
	before := maps.Clone(a.Metadata)
	var outerErr, siwcErr error
	var outerRefreshed, siwcRefreshed bool
	if plan.Outer {
		token, _ := a.Metadata["refresh_token"].(string)
		outerRefreshed, outerErr = RefreshCodexOuter(ctx, svc, a, token)
	}
	if plan.SIWC {
		fields, _ := a.Metadata["siwc"].(map[string]any)
		var updated map[string]any
		updated, siwcErr = RefreshCodexSIWC(ctx, svc, fields)
		if siwcErr == nil {
			a.Metadata["siwc"] = updated
			siwcRefreshed = true
		}
	}
	if !outerRefreshed && !siwcRefreshed {
		return false, codexauth.NewPartitionRefreshError(outerErr, siwcErr)
	}
	patch := codexauth.NewCredentialRefreshPatch(before, a.Metadata, outerRefreshed, siwcRefreshed)
	patch.SetPartitionErrors(outerErr, siwcErr)
	a.CodexRefreshPatch = patch
	// A failed inactive partition cannot invalidate a usable active one.
	if cliproxyauth.IsCodexUseSIWC(a) {
		return true, siwcErr
	}
	return true, outerErr
}
