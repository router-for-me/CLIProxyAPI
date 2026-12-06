package pluginhost

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// pluginRefreshPolicyMetadataKey persists a lazy refresh policy inside the auth
// record so an opted-in credential stays opted in after a restart even when the
// plugin re-parses it without restating the policy.
const pluginRefreshPolicyMetadataKey = "host_refresh_policy"

type pluginAuthRefreshFunc func(context.Context, *coreauth.Auth) (*coreauth.Auth, error)

// storedRefreshPolicy recovers a persisted lazy refresh policy from auth JSON.
func storedRefreshPolicy(raw []byte) *pluginapi.AuthRefreshPolicy {
	if len(raw) == 0 || !ojson.ValidBytes(raw) {
		return nil
	}
	value := ojson.GetBytes(raw, pluginRefreshPolicyMetadataKey)
	if value.Type == ojson.Null {
		return nil
	}
	var policy pluginapi.AuthRefreshPolicy
	if errDecode := json.Unmarshal([]byte(value.Raw), &policy); errDecode != nil || !policy.Valid() {
		return nil
	}
	return &policy
}

// resolveRefreshPolicy prefers the policy the plugin just returned, then the
// policy persisted in its metadata or own storage payload.
func resolveRefreshPolicy(data pluginapi.AuthData) *pluginapi.AuthRefreshPolicy {
	if data.RefreshPolicy != nil {
		if !data.RefreshPolicy.Valid() {
			return nil
		}
		policy := *data.RefreshPolicy
		return &policy
	}
	if raw, ok := data.Metadata[pluginRefreshPolicyMetadataKey]; ok {
		if policy := decodeRefreshPolicy(raw); policy != nil {
			return policy
		}
	}
	return storedRefreshPolicy(data.StorageJSON)
}

func decodeRefreshPolicy(value any) *pluginapi.AuthRefreshPolicy {
	raw, errMarshal := json.Marshal(value)
	if errMarshal != nil {
		return nil
	}
	var policy pluginapi.AuthRefreshPolicy
	if errDecode := json.Unmarshal(raw, &policy); errDecode != nil || !policy.Valid() {
		return nil
	}
	return &policy
}

// preserveRefreshPolicy keeps the credential opted in when a refresh response
// omits the policy it was created with.
func preserveRefreshPolicy(data *pluginapi.AuthData, auth *coreauth.Auth) {
	if data == nil || data.RefreshPolicy != nil || auth == nil || auth.RefreshPolicy == nil {
		return
	}
	policy := *auth.RefreshPolicy
	data.RefreshPolicy = &policy
}

// refreshPolicyMetadata mirrors the policy into auth metadata so the file store
// writes it back into the plugin auth record.
func refreshPolicyMetadata(policy *pluginapi.AuthRefreshPolicy) map[string]any {
	if policy == nil {
		return nil
	}
	return map[string]any{
		"mode":                  string(policy.Mode),
		"expiry_margin_seconds": policy.ExpiryMarginSeconds,
	}
}

// ShouldPrepareRequestAuth reports whether this credential's lazy refresh policy
// is due before execution.
func (e *pluginRefreshCompatExecutor) ShouldPrepareRequestAuth(auth *coreauth.Auth) bool {
	if e == nil {
		return false
	}
	return auth.LazyRefreshDue(time.Now())
}

// PrepareRequestAuth runs the host-managed refresh for a credential that opted
// into lazy refresh, so the request never reaches inference with a stale token.
func (e *pluginRefreshCompatExecutor) PrepareRequestAuth(ctx context.Context, auth *coreauth.Auth) (*coreauth.Auth, error) {
	if e == nil {
		return auth, nil
	}
	return prepareLazyPluginAuth(ctx, auth, e.Refresh)
}

// ShouldPrepareRequestAuth reports whether this credential's lazy refresh policy
// is due before execution.
func (a *executorAdapter) ShouldPrepareRequestAuth(auth *coreauth.Auth) bool {
	if a == nil {
		return false
	}
	return auth.LazyRefreshDue(time.Now())
}

// PrepareRequestAuth runs the host-managed refresh for a credential that opted
// into lazy refresh, so the request never reaches inference with a stale token.
func (a *executorAdapter) PrepareRequestAuth(ctx context.Context, auth *coreauth.Auth) (*coreauth.Auth, error) {
	if a == nil {
		return auth, nil
	}
	return prepareLazyPluginAuth(ctx, auth, a.Refresh)
}

// prepareLazyPluginAuth refreshes an opted-in credential through the manager's
// shared refresh coordinator: the per-auth lock serializes callers, the latest
// credential is re-read after waiting, and a rotation another request already
// committed is reused instead of repeated.
func prepareLazyPluginAuth(ctx context.Context, auth *coreauth.Auth, refresh pluginAuthRefreshFunc) (*coreauth.Auth, error) {
	if auth == nil || refresh == nil || !auth.LazyRefreshDue(time.Now()) {
		return auth, nil
	}
	refreshed, errRefresh := coreauth.RefreshExecutionAuth(ctx, auth, func(callCtx context.Context, current *coreauth.Auth) (*coreauth.Auth, error) {
		if !current.LazyRefreshDue(time.Now()) {
			return nil, nil
		}
		next, errNext := refresh(callCtx, current)
		if errNext != nil {
			return nil, errNext
		}
		if next == nil {
			return nil, fmt.Errorf("plugin refresh returned no credential")
		}
		if !next.HasValidAccessToken(time.Now()) {
			return nil, &coreauth.Error{
				Code:       "auth_unavailable",
				Message:    "credential refresh did not produce a usable access token",
				HTTPStatus: http.StatusServiceUnavailable,
			}
		}
		return next, nil
	})
	if errRefresh != nil {
		return auth, errRefresh
	}
	if refreshed == nil {
		return auth, nil
	}
	return refreshed, nil
}
