package executor

import (
	"context"
	"crypto/subtle"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/antigravity"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/home"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	sdkAuth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/httptransport"
	log "github.com/sirupsen/logrus"
	"golang.org/x/sync/singleflight"
)

const (
	antigravityCredentialAcquisitionTimeout = 30 * time.Second
	antigravityAICodeCacheCapacity          = 8192
	antigravityAICodeScopeCooldownDuration  = 15 * time.Minute
	antigravityAICodeTokenMaxResponseBytes  = 1 << 20
	antigravityAICodeMaxExpiresInSeconds    = 24 * 60 * 60
)

var (
	errAICodeScopeMissing = errors.New("antigravity: credential missing auth/aicode scope")

	antigravityInitialBaseTransport = antigravityBaseTransport
	antigravityNow                  = time.Now

	// antigravityHomeAICodeTokenFetcher overrides the Home RESP aicode-token
	// lookup in tests. When nil, the executor queries home.Current().GetAntigravityAICodeToken
	// whenever an enabled Home client is active.
	antigravityHomeAICodeTokenFetcher func(ctx context.Context, authIndex, grantScope, observedAccessTokenSHA256 string) (string, int, error)

	aicodeAccessTokenCache      = helps.NewBoundedLRU[string, antigravityAICodeTokenEntry](antigravityAICodeCacheCapacity)
	aicodeScopeCooldownCache    = helps.NewBoundedLRU[string, time.Time](antigravityAICodeCacheCapacity)
	aicodeLazyProjectIDCache    = helps.NewBoundedLRU[string, string](antigravityAICodeCacheCapacity)
	aicodeRefreshGroup          atomic.Pointer[singleflight.Group]
	aicodeProjectDiscoveryGroup atomic.Pointer[singleflight.Group]
)

func init() {
	aicodeRefreshGroup.Store(&singleflight.Group{})
	aicodeProjectDiscoveryGroup.Store(&singleflight.Group{})
}

type antigravityAICodeTokenEntry struct {
	accessToken string
	expiresAt   time.Time
}

func resetAntigravityAICodeCaches() {
	aicodeAccessTokenCache.Purge()
	aicodeScopeCooldownCache.Purge()
	aicodeLazyProjectIDCache.Purge()
	aicodeRefreshGroup.Store(&singleflight.Group{})
	aicodeProjectDiscoveryGroup.Store(&singleflight.Group{})
}

func antigravityAICodeCacheKey(auth *cliproxyauth.Auth) string {
	return helps.AntigravityAICodeCacheKey(auth, antigravityHomeGrantScope(auth))
}

func isAICodeInsufficientScopeError(statusCode int, body []byte) bool {
	return helps.IsAICodeInsufficientScopeError(statusCode, body)
}

func (e *AntigravityExecutor) isInAICodeScopeCooldownKey(cacheKey string, now time.Time) bool {
	if cacheKey == "" {
		return false
	}
	cooldownUntil, ok := aicodeScopeCooldownCache.Get(cacheKey)
	if !ok {
		return false
	}
	if now.Before(cooldownUntil) {
		return true
	}
	aicodeScopeCooldownCache.Delete(cacheKey)
	return false
}

func (e *AntigravityExecutor) isInAICodeScopeCooldown(auth *cliproxyauth.Auth, now time.Time) bool {
	return e.isInAICodeScopeCooldownKey(antigravityAICodeCacheKey(auth), now)
}

func (e *AntigravityExecutor) markAICodeScopeMissingKey(cacheKey string, now time.Time) {
	if cacheKey == "" {
		return
	}
	if now.IsZero() {
		now = antigravityNow()
	}
	aicodeAccessTokenCache.Delete(cacheKey)
	aicodeScopeCooldownCache.Set(cacheKey, now.Add(antigravityAICodeScopeCooldownDuration))
}

func (e *AntigravityExecutor) markAICodeScopeMissing(auth *cliproxyauth.Auth, now time.Time) {
	e.markAICodeScopeMissingKey(antigravityAICodeCacheKey(auth), now)
}

func (e *AntigravityExecutor) resolveHomeAICodeTokenFetcher() func(ctx context.Context, authIndex, grantScope, observedAccessTokenSHA256 string) (string, int, error) {
	if antigravityHomeAICodeTokenFetcher != nil {
		return antigravityHomeAICodeTokenFetcher
	}
	client := home.Current()
	if client == nil || !client.Enabled() {
		return nil
	}
	return client.GetAntigravityAICodeToken
}

func antigravityAuthIndex(auth *cliproxyauth.Auth) string {
	if auth == nil {
		return ""
	}
	if idx := strings.TrimSpace(auth.Index); idx != "" {
		return idx
	}
	return strings.TrimSpace(auth.Clone().EnsureIndex())
}

// antigravityHomeGrantScope returns the Home-stamped signature grant identity
// when auth carries a valid grant binding. Unstamped sanitized credentials fall
// back to observedAccessTokenSHA256 verification instead of sending a locally
// synthesized grant that cannot match Home's full refresh-token grant.
func antigravityHomeGrantScope(auth *cliproxyauth.Auth) string {
	if !antigravityHasValidSignatureGrant(auth) {
		return ""
	}
	return strings.TrimSpace(metaStringValue(auth.Metadata, antigravitySignatureGrantScopeMetadataKey))
}

func (e *AntigravityExecutor) ensureAICodeAccessToken(ctx context.Context, auth *cliproxyauth.Auth) (string, error) {
	if auth == nil {
		return "", statusErr{code: http.StatusUnauthorized, msg: "missing auth", credentialScoped: true}
	}
	// Compute and validate the active credential binding BEFORE checking
	// cooldown or token caches so unbound or non-mintable credentials never hit
	// warm cache entries and cache/singleflight keys always incorporate the
	// exact verified binding.
	refreshToken := strings.TrimSpace(metaStringValue(auth.Metadata, "refresh_token"))
	var homeFetcher func(ctx context.Context, authIndex, grantScope, observedAccessTokenSHA256 string) (string, int, error)
	var authIndex, grantScope, observedAccessTokenSHA256 string
	if refreshToken == "" {
		homeFetcher = e.resolveHomeAICodeTokenFetcher()
		if homeFetcher != nil {
			authIndex = antigravityAuthIndex(auth)
			grantScope = antigravityHomeGrantScope(auth)
			observedAccessTokenSHA256 = strings.TrimSpace(cliproxyauth.AccessTokenSHA256(auth))
		}
		if homeFetcher == nil || authIndex == "" {
			return "", errAICodeScopeMissing
		}
		if grantScope == "" && observedAccessTokenSHA256 == "" {
			return "", statusErr{
				code:             http.StatusUnauthorized,
				msg:              "antigravity home aicode-token missing credential binding",
				credentialScoped: true,
			}
		}
	}
	cacheKey := helps.AntigravityAICodeCacheKey(auth, grantScope)
	if cacheKey == "" {
		return "", statusErr{
			code:             http.StatusUnauthorized,
			msg:              "antigravity aicode-token missing credential binding",
			credentialScoped: true,
		}
	}
	now := antigravityNow()
	if e.isInAICodeScopeCooldownKey(cacheKey, now) {
		return "", errAICodeScopeMissing
	}
	if entry, ok := aicodeAccessTokenCache.Get(cacheKey); ok && entry.accessToken != "" {
		if entry.expiresAt.After(now.Add(antigravityRequestTokenSafetyWindow)) {
			return entry.accessToken, nil
		}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	flightKey := cacheKey

	result, errDo, _ := aicodeRefreshGroup.Load().Do(flightKey, func() (any, error) {
		flightNow := antigravityNow()
		if e.isInAICodeScopeCooldownKey(cacheKey, flightNow) {
			return nil, errAICodeScopeMissing
		}
		if entry, ok := aicodeAccessTokenCache.Get(cacheKey); ok && entry.accessToken != "" {
			if entry.expiresAt.After(flightNow.Add(antigravityRequestTokenSafetyWindow)) {
				return entry.accessToken, nil
			}
		}

		refreshCtx, cancelRefresh := context.WithTimeout(detachedAntigravityCredentialContext(ctx), antigravityCredentialAcquisitionTimeout)
		defer cancelRefresh()

		var token string
		var expiresIn int64
		if refreshToken != "" {
			tokenResp, errExchange := e.exchangeAICodeAccessToken(refreshCtx, auth, refreshToken)
			if errExchange != nil {
				return nil, errExchange
			}
			token = strings.TrimSpace(tokenResp.AccessToken)
			expiresIn = tokenResp.ExpiresIn
		} else {
			homeToken, homeExpiresIn, errHome := homeFetcher(refreshCtx, authIndex, grantScope, observedAccessTokenSHA256)
			if errHome != nil {
				if errors.Is(errHome, home.ErrAntigravityAICodeScopeInsufficient) {
					e.markAICodeScopeMissingKey(cacheKey, antigravityNow())
					return nil, errAICodeScopeMissing
				}
				if errors.Is(errHome, home.ErrDisabled) {
					return nil, errAICodeScopeMissing
				}
				if errors.Is(errHome, home.ErrAuthNotFound) {
					return nil, statusErr{
						code:             http.StatusUnauthorized,
						msg:              "antigravity home aicode-token credential mismatch or not found",
						credentialScoped: true,
					}
				}
				return nil, errHome
			}
			token = strings.TrimSpace(homeToken)
			expiresIn = int64(homeExpiresIn)
		}
		if token == "" {
			return nil, statusErr{code: http.StatusUnauthorized, msg: "empty aicode access token", credentialScoped: true}
		}
		if cacheKey != "" && expiresIn > 0 {
			if expiresIn > antigravityAICodeMaxExpiresInSeconds {
				expiresIn = antigravityAICodeMaxExpiresInSeconds
			}
			mintedAt := antigravityNow()
			aicodeAccessTokenCache.Set(cacheKey, antigravityAICodeTokenEntry{
				accessToken: token,
				expiresAt:   mintedAt.Add(time.Duration(expiresIn) * time.Second),
			})
		}
		return token, nil
	})
	if errDo != nil {
		if !errors.Is(errDo, errAICodeScopeMissing) {
			cliproxyexecutor.MarkUpstreamAttempt(ctx)
		}
		return "", errDo
	}
	token, ok := result.(string)
	if !ok || strings.TrimSpace(token) == "" {
		return "", fmt.Errorf("antigravity aicode token mint failed: invalid single-flight result")
	}
	return token, nil
}

func (e *AntigravityExecutor) exchangeAICodeAccessToken(ctx context.Context, auth *cliproxyauth.Auth, refreshToken string) (*antigravityTokenRefreshData, error) {
	form := url.Values{}
	form.Set("grant_type", "refresh_token")
	form.Set("refresh_token", refreshToken)
	form.Set("client_id", antigravityClientID)
	form.Set("client_secret", antigravityClientSecret)
	form.Set("scope", antigravity.AICodeScope)

	httpReq, errReq := http.NewRequestWithContext(ctx, http.MethodPost, antigravity.TokenEndpoint, strings.NewReader(form.Encode()))
	if errReq != nil {
		return nil, errReq
	}
	httpReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	httpClient, cleanup := newAntigravityAICodeOAuthHTTPClient(ctx, e.cfg, auth)
	defer cleanup()
	httpResp, errDo := helps.WithAntigravityHTTPClientTrace(httpClient, auth, "aicode_oauth_refresh").Do(httpReq)
	if errDo != nil {
		return nil, errDo
	}
	defer func() {
		if errClose := httpResp.Body.Close(); errClose != nil {
			log.Errorf("antigravity executor: close aicode token response body error: %v", errClose)
		}
	}()

	bodyBytes, errRead := io.ReadAll(io.LimitReader(httpResp.Body, antigravityAICodeTokenMaxResponseBytes))
	if errRead != nil {
		return nil, errRead
	}

	if httpResp.StatusCode < http.StatusOK || httpResp.StatusCode >= http.StatusMultipleChoices {
		if isAICodeInsufficientScopeError(httpResp.StatusCode, bodyBytes) {
			e.markAICodeScopeMissing(auth, antigravityNow())
			return nil, errAICodeScopeMissing
		}
		sErr := statusErr{code: httpResp.StatusCode, msg: string(bodyBytes), credentialScoped: true}
		if httpResp.StatusCode == http.StatusTooManyRequests {
			if retryAfter, parseErr := helps.ParseRetryDelay(bodyBytes); parseErr == nil && retryAfter != nil {
				sErr.retryAfter = retryAfter
			}
		}
		return nil, sErr
	}

	var tokenResp antigravityTokenRefreshData
	if errUnmarshal := json.Unmarshal(bodyBytes, &tokenResp); errUnmarshal != nil {
		return nil, errUnmarshal
	}
	return &tokenResp, nil
}

// newAntigravityAICodeOAuthHTTPClient builds an isolated per-credential HTTP/1.1
// no-ALPN client for downscoped scope=auth/aicode token minting, sharing the
// unified Antigravity OAuth refresh transport.
func newAntigravityAICodeOAuthHTTPClient(ctx context.Context, cfg *config.Config, auth *cliproxyauth.Auth) (*http.Client, func()) {
	return newAntigravityOAuthHTTPClient(ctx, cfg, auth, 0)
}

// Refresh refreshes the authentication credentials using the refresh token.
func (e *AntigravityExecutor) Refresh(ctx context.Context, auth *cliproxyauth.Auth) (*cliproxyauth.Auth, error) {
	expectedGrant := antigravityHomeGrantScope(auth)
	expectedAccessTokenSHA256 := strings.TrimSpace(cliproxyauth.AccessTokenSHA256(auth))
	if refreshed, handled, errHome := helps.RefreshAuthViaHome(ctx, e.cfg, auth); handled {
		if errHome != nil {
			return nil, errHome
		}
		if errContinuity := verifyAntigravityHomeRefreshContinuity(expectedGrant, expectedAccessTokenSHA256, refreshed); errContinuity != nil {
			return nil, errContinuity
		}
		if expectedGrant != "" {
			rebindAntigravitySignatureGrantAfterHomeRefresh(auth, refreshed)
		}
		return refreshed, nil
	}
	if auth == nil {
		return auth, nil
	}
	updated, errRefresh := e.refreshToken(ctx, auth.Clone(), ctx)
	if errRefresh != nil {
		return nil, errRefresh
	}
	return updated, nil
}

func (e *AntigravityExecutor) resolveAntigravityAICodeSnapshotSelection(ctx context.Context, auth *cliproxyauth.Auth) cliproxyauth.AntigravityModelSelection {
	var selection cliproxyauth.AntigravityModelSelection
	if auth == nil {
		return selection
	}
	meta, ok := cliproxyauth.LookupAntigravityAICodeSnapshot(ctx, auth)
	if !ok {
		return selection
	}
	if e != nil && e.cfg != nil && meta.RouteFingerprint != "" {
		if expectedFP := cliproxyauth.AntigravitySnapshotRouteFingerprint(auth, e.cfg); expectedFP != "" && meta.RouteFingerprint != expectedFP {
			return selection
		}
	}
	selection.AICodeSurfaceConfig = meta.SurfaceConfig
	selection.AICodeUserTier = meta.UserTier
	selection.AICodeExperimentFlags = meta.ExperimentFlags
	selection.AICodeJetskiEnabled = meta.ExperimentFlags[cliproxyauth.AntigravityAICodeFlagUseJetskiEndpoint]
	selection.AICodePreprodEnabled = meta.ExperimentFlags[cliproxyauth.AntigravityAICodeFlagUsePreprodEndpoint]
	selection.AICodeFlagsLoaded = meta.FlagsLoaded
	return selection
}

func (e *AntigravityExecutor) ShouldPrepareRequestAuth(auth *cliproxyauth.Auth) bool {
	if auth == nil {
		return false
	}
	if antigravityProjectIDFromAuth(auth) != "" {
		return false
	}
	// v1alpha AICode requests do not require legacy project_id discovery; defer
	// loadCodeAssist until a request actually executes on or falls back to v1internal.
	if e != nil {
		selection := e.resolveAntigravityAICodeSnapshotSelection(context.Background(), auth)
		if _, wantAICode, _ := resolveAntigravityAICodeTarget(e.cfg, auth, selection); wantAICode &&
			!e.isInAICodeScopeCooldown(auth, antigravityNow()) &&
			(strings.TrimSpace(metaStringValue(auth.Metadata, "refresh_token")) != "" ||
				(e.resolveHomeAICodeTokenFetcher() != nil && antigravityAuthIndex(auth) != "" &&
					(antigravityHomeGrantScope(auth) != "" || strings.TrimSpace(cliproxyauth.AccessTokenSHA256(auth)) != ""))) {
			return false
		}
	}
	return true
}

func (e *AntigravityExecutor) ShouldPrepareHomePluginRequestAuth(auth *cliproxyauth.Auth) bool {
	return e.ShouldPrepareRequestAuth(auth) || (e.cfg != nil && e.cfg.Home.Enabled && antigravityNeedsAccessTokenRefresh(auth))
}

func antigravityNeedsAccessTokenRefresh(auth *cliproxyauth.Auth) bool {
	if auth == nil {
		return false
	}
	accessToken := metaStringValue(auth.Metadata, "access_token")
	if accessToken == "" {
		return true
	}
	expiry, _ := auth.ExpirationTime()
	return !expiry.After(antigravityNow().Add(antigravityRequestTokenSafetyWindow))
}

// detachedAntigravityCredentialContext preserves non-cancellation context
// values (such as transport decorators and injected round trippers) while
// detaching caller cancellation and stripping execution-scoped request proxy
// overrides so credential refresh and credential-wide metadata stay on the
// credential or global proxy.
func detachedAntigravityCredentialContext(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return cliproxyexecutor.WithoutRequestProxyURL(context.WithoutCancel(ctx))
}

func (e *AntigravityExecutor) PrepareRequestAuth(ctx context.Context, auth *cliproxyauth.Auth) (*cliproxyauth.Auth, error) {
	if !e.ShouldPrepareHomePluginRequestAuth(auth) {
		return nil, nil
	}

	updated := auth.Clone()
	token, refreshedAuth, refreshedLocal, errToken := e.ensureAccessTokenWithOptions(ctx, updated, false)
	if errToken != nil {
		return nil, errToken
	}
	if refreshedAuth != nil {
		updated = refreshedAuth
	}
	if e.cfg != nil && e.cfg.Home.Enabled {
		if expiry, known := updated.ExpirationTime(); known && !expiry.After(antigravityNow()) {
			return nil, statusErr{code: http.StatusBadGateway, msg: "home returned an expired antigravity access token"}
		}
	}
	if antigravityProjectIDFromAuth(updated) != "" {
		e.maybeRefreshAntigravityCreditsHint(ctx, updated, token)
		return updated, nil
	}

	projectID, errProject := e.fetchAntigravityProjectID(ctx, updated, token)
	if errProject != nil {
		var upstreamErr *antigravity.HTTPStatusError
		if errors.As(errProject, &upstreamErr) {
			cliproxyauth.ReportHomeAuthPreparationFailure(ctx, updated, upstreamErr.StatusCode(), upstreamErr.ResponseBody())
		}
		if ctx != nil && ctx.Err() != nil && antigravityStatusCodeFromError(errProject) == 0 {
			return nil, errProject
		}
		preparedErr := prepareAntigravityProjectIDError(errProject)
		if preparedErr.tosViolation {
			closeAntigravityAuthIdleTransports(updated)
			e.applyAntigravityTOSState(e.cfg, updated, antigravityResponseBodyFromError(errProject))
		} else if preparedErr.code == http.StatusForbidden && cliproxyauth.IsAntigravityValidationRequiredError(preparedErr) {
			closeAntigravityAuthIdleTransports(updated)
		}
		return nil, preparedErr
	}
	if projectID == "" {
		return nil, prepareAntigravityProjectIDError(nil)
	}
	if updated.Metadata == nil {
		updated.Metadata = make(map[string]any)
	}
	updated.Metadata["project_id"] = projectID
	if refreshedLocal {
		e.queueAntigravityCreditsRefresh(detachedAntigravityCredentialContext(ctx), updated, token, 0)
	} else {
		e.maybeRefreshAntigravityCreditsHint(ctx, updated, token)
	}
	return updated, nil
}

func (e *AntigravityExecutor) ensureAccessToken(ctx context.Context, auth *cliproxyauth.Auth) (string, *cliproxyauth.Auth, error) {
	token, updated, _, errToken := e.ensureAccessTokenWithOptions(ctx, auth, true)
	return token, updated, errToken
}

func (e *AntigravityExecutor) ensureAccessTokenWithOptions(ctx context.Context, auth *cliproxyauth.Auth, discoverProject bool) (string, *cliproxyauth.Auth, bool, error) {
	if auth == nil {
		return "", nil, false, statusErr{code: http.StatusUnauthorized, msg: "missing auth", credentialScoped: true}
	}
	if !antigravityNeedsAccessTokenRefresh(auth) {
		accessToken := metaStringValue(auth.Metadata, "access_token")
		if discoverProject {
			e.maybeRefreshAntigravityCreditsHint(ctx, auth, accessToken)
		}
		return accessToken, nil, false, nil
	}
	expectedGrant := antigravityHomeGrantScope(auth)
	expectedAccessTokenSHA256 := strings.TrimSpace(cliproxyauth.AccessTokenSHA256(auth))
	var refreshedLocal bool
	var refreshedViaHome bool
	updated, errRefresh := cliproxyauth.RefreshExecutionAuth(ctx, auth, func(callCtx context.Context, latest *cliproxyauth.Auth) (*cliproxyauth.Auth, error) {
		if !antigravityNeedsAccessTokenRefresh(latest) {
			if e.cfg != nil && e.cfg.Home.Enabled {
				if errContinuity := verifyAntigravityHomeRefreshContinuity(expectedGrant, expectedAccessTokenSHA256, latest); errContinuity != nil {
					return nil, errContinuity
				}
			}
			return nil, nil
		}
		refreshCtx := detachedAntigravityCredentialContext(callCtx)
		if refreshed, handled, errHome := helps.RefreshAuthViaHome(refreshCtx, e.cfg, latest); handled {
			if errHome != nil {
				return nil, errHome
			}
			if errContinuity := verifyAntigravityHomeRefreshContinuity(expectedGrant, expectedAccessTokenSHA256, refreshed); errContinuity != nil {
				return nil, errContinuity
			}
			if expectedGrant != "" {
				rebindAntigravitySignatureGrantAfterHomeRefresh(latest, refreshed)
			}
			token := metaStringValue(refreshed.Metadata, "access_token")
			if strings.TrimSpace(token) == "" {
				return nil, statusErr{code: http.StatusUnauthorized, msg: "missing access token", credentialScoped: true}
			}
			refreshedViaHome = true
			if discoverProject {
				e.maybeRefreshAntigravityCreditsHint(callCtx, refreshed, token)
			}
			return refreshed, nil
		}
		refreshed, errToken := e.refreshTokenWithOptions(refreshCtx, latest.Clone(), callCtx, discoverProject)
		if errToken != nil {
			return nil, errToken
		}
		refreshedLocal = true
		return refreshed, nil
	})
	if errRefresh != nil {
		return "", nil, false, errRefresh
	}
	if updated == nil {
		accessToken := metaStringValue(auth.Metadata, "access_token")
		if discoverProject {
			e.maybeRefreshAntigravityCreditsHint(ctx, auth, accessToken)
		}
		return accessToken, nil, false, nil
	}
	if e.cfg != nil && e.cfg.Home.Enabled {
		if errContinuity := verifyAntigravityHomeRefreshContinuity(expectedGrant, expectedAccessTokenSHA256, updated); errContinuity != nil {
			return "", nil, false, errContinuity
		}
	}
	token := metaStringValue(updated.Metadata, "access_token")
	if strings.TrimSpace(token) == "" {
		return "", nil, false, statusErr{code: http.StatusUnauthorized, msg: "missing access token", credentialScoped: true}
	}
	if discoverProject && !refreshedLocal && !refreshedViaHome {
		e.maybeRefreshAntigravityCreditsHint(ctx, updated, token)
	}
	return token, updated, refreshedLocal, nil
}

func (e *AntigravityExecutor) refreshToken(ctx context.Context, auth *cliproxyauth.Auth, requestCtx context.Context) (*cliproxyauth.Auth, error) {
	return e.refreshTokenWithOptions(ctx, auth, requestCtx, true)
}

func (e *AntigravityExecutor) refreshTokenWithOptions(ctx context.Context, auth *cliproxyauth.Auth, requestCtx context.Context, discoverProject bool) (*cliproxyauth.Auth, error) {
	if auth == nil {
		return nil, statusErr{code: http.StatusUnauthorized, msg: "missing auth", credentialScoped: true}
	}
	refreshToken := metaStringValue(auth.Metadata, "refresh_token")
	if refreshToken == "" {
		return auth, statusErr{code: http.StatusUnauthorized, msg: "missing refresh token", credentialScoped: true}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	ctx = cliproxyexecutor.WithoutRequestProxyURL(ctx)
	refreshToken = strings.TrimSpace(refreshToken)

	result, errRefresh, _ := antigravityRefreshGroup.Do(refreshToken, func() (interface{}, error) {
		// A caller may leave, but shared credential acquisition must still be bounded.
		refreshCtx, cancelRefresh := context.WithTimeout(context.WithoutCancel(ctx), antigravityCredentialAcquisitionTimeout)
		defer cancelRefresh()
		return e.refreshTokenSingleFlight(refreshCtx, auth, refreshToken)
	})
	if errRefresh != nil {
		// Any error returned by the shared flight came from the real OAuth HTTP
		// call inside the closure (local missing-credential checks return above,
		// before the group call). Attribute it as an upstream attempt on THIS
		// request's tracker so concurrent callers sharing the flight each record
		// the upstream failure on their own tracker, not just the leader's.
		cliproxyexecutor.MarkUpstreamAttempt(requestCtx)
		return auth, errRefresh
	}
	tokenResp, ok := result.(*antigravityTokenRefreshData)
	if !ok || tokenResp == nil {
		return auth, fmt.Errorf("antigravity token refresh failed: invalid single-flight result")
	}

	if auth.Metadata == nil {
		auth.Metadata = make(map[string]any)
	}
	grantIdentity := prepareAntigravitySignatureGrantForRefresh(auth)
	auth.Metadata["access_token"] = tokenResp.AccessToken
	if tokenResp.RefreshToken != "" {
		auth.Metadata["refresh_token"] = tokenResp.RefreshToken
	}
	finalizeAntigravitySignatureGrantAfterRefresh(auth, grantIdentity)
	auth.Metadata["expires_in"] = tokenResp.ExpiresIn
	now := time.Now()
	auth.Metadata["timestamp"] = now.UnixMilli()
	auth.Metadata["expired"] = now.Add(time.Duration(tokenResp.ExpiresIn) * time.Second).Format(time.RFC3339)
	auth.Metadata["type"] = antigravityAuthType
	if discoverProject && !isAntigravityAuthDisabled(auth) {
		if errProject := e.ensureAntigravityProjectID(ctx, auth, tokenResp.AccessToken); errProject != nil {
			log.Warnf("antigravity executor: ensure project id failed: %v", errProject)
		}
		e.queueAntigravityCreditsRefresh(ctx, auth, tokenResp.AccessToken, 0)
	}
	return auth, nil
}

func prepareAntigravitySignatureGrantForRefresh(auth *cliproxyauth.Auth) string {
	if auth == nil {
		return ""
	}
	grantIdentity := antigravitySignatureGrantIdentity(auth)
	if !antigravityHasValidSignatureGrant(auth) {
		delete(auth.Metadata, antigravitySignatureGrantScopeMetadataKey)
		delete(auth.Metadata, antigravitySignatureGrantHomeBindingMetadataKey)
	} else if grantIdentity != "" {
		auth.Metadata[antigravitySignatureGrantScopeMetadataKey] = grantIdentity
	}
	return grantIdentity
}

func finalizeAntigravitySignatureGrantAfterRefresh(auth *cliproxyauth.Auth, grantIdentity string) {
	if auth == nil {
		return
	}
	if auth.Metadata == nil {
		auth.Metadata = make(map[string]any)
	}
	binding := antigravitySignatureGrantBinding(auth)
	if retained := strings.TrimSpace(metaStringValue(auth.Metadata, antigravitySignatureGrantScopeMetadataKey)); retained != "" {
		auth.Metadata[antigravitySignatureGrantBindingMetadataKey] = binding
		return
	}
	if grantIdentity != "" {
		auth.Metadata[antigravitySignatureGrantScopeMetadataKey] = grantIdentity
		auth.Metadata[antigravitySignatureGrantBindingMetadataKey] = binding
	}
}

// verifyAntigravityHomeRefreshContinuity ensures a Home refresh result still
// belongs to the originally dispatched credential identity (matching grant
// identity, or matching non-empty access_token SHA-256 when grant-less) so
// replacing an auth_index with a different account requires re-dispatch rather
// than silently mutating the active credential.
func verifyAntigravityHomeRefreshContinuity(expectedGrant, expectedAccessTokenSHA256 string, refreshed *cliproxyauth.Auth) error {
	if refreshed == nil {
		return statusErr{
			code:             http.StatusUnauthorized,
			msg:              "antigravity home refresh returned empty credential; re-dispatch required",
			credentialScoped: true,
		}
	}
	expectedGrant = strings.TrimSpace(expectedGrant)
	refreshedGrant := antigravityHomeGrantScope(refreshed)
	if expectedGrant != "" {
		if refreshedGrant == "" || subtle.ConstantTimeCompare([]byte(refreshedGrant), []byte(expectedGrant)) != 1 {
			return statusErr{
				code:             http.StatusUnauthorized,
				msg:              "antigravity home refresh grant mismatch; re-dispatch required",
				credentialScoped: true,
			}
		}
		return nil
	}
	if refreshedGrant != "" {
		return statusErr{
			code:             http.StatusUnauthorized,
			msg:              "antigravity home refresh unexpected grant identity; re-dispatch required",
			credentialScoped: true,
		}
	}
	expectedAccessTokenSHA256 = strings.TrimSpace(expectedAccessTokenSHA256)
	refreshedAccessTokenSHA256 := strings.TrimSpace(cliproxyauth.AccessTokenSHA256(refreshed))
	if expectedAccessTokenSHA256 == "" || refreshedAccessTokenSHA256 == "" ||
		subtle.ConstantTimeCompare([]byte(refreshedAccessTokenSHA256), []byte(expectedAccessTokenSHA256)) != 1 {
		return statusErr{
			code:             http.StatusUnauthorized,
			msg:              "antigravity home refresh access token digest mismatch; re-dispatch required",
			credentialScoped: true,
		}
	}
	return nil
}

func rebindAntigravitySignatureGrantAfterHomeRefresh(prev, next *cliproxyauth.Auth) {
	if prev == nil || next == nil {
		return
	}
	// Preserve an authoritative grant binding already projected by Home.
	if antigravityHasValidSignatureGrant(next) {
		return
	}
	if !sameAntigravityHomeRefreshGrant(prev, next) {
		if next.Metadata != nil {
			delete(next.Metadata, antigravitySignatureGrantScopeMetadataKey)
			delete(next.Metadata, antigravitySignatureGrantBindingMetadataKey)
			delete(next.Metadata, antigravitySignatureGrantHomeBindingMetadataKey)
		}
		return
	}
	grantIdentity := antigravitySignatureGrantIdentity(prev)
	nextBinding := antigravitySignatureGrantBinding(next)
	if grantIdentity == "" || nextBinding == "" {
		return
	}
	if next.Metadata == nil {
		next.Metadata = make(map[string]any)
	}
	next.Metadata[antigravitySignatureGrantScopeMetadataKey] = grantIdentity
	next.Metadata[antigravitySignatureGrantBindingMetadataKey] = nextBinding
}

func sameAntigravityHomeRefreshGrant(prev, next *cliproxyauth.Auth) bool {
	if prev == nil || next == nil {
		return false
	}
	prevID := strings.TrimSpace(prev.ID)
	nextID := strings.TrimSpace(next.ID)
	if prevID != "" && nextID != "" && prevID != nextID {
		return false
	}
	prevEnumScope := ""
	if prev.Attributes != nil {
		prevEnumScope = strings.TrimSpace(prev.Attributes[cliproxyauth.AntigravityModelEnumHomeScopeAttribute])
	}
	nextEnumScope := ""
	if next.Attributes != nil {
		nextEnumScope = strings.TrimSpace(next.Attributes[cliproxyauth.AntigravityModelEnumHomeScopeAttribute])
	}
	if (prevEnumScope != "" || nextEnumScope != "") && prevEnumScope != nextEnumScope {
		return false
	}
	prevRefresh := strings.TrimSpace(metaStringValue(prev.Metadata, "refresh_token"))
	nextRefresh := strings.TrimSpace(metaStringValue(next.Metadata, "refresh_token"))
	if prevRefresh != "" && nextRefresh != "" && prevRefresh != nextRefresh {
		return false
	}
	if antigravityMetaFieldConflicts(prev.Metadata, next.Metadata, "project_id", false) ||
		antigravityMetaFieldConflicts(prev.Metadata, next.Metadata, "email", true) ||
		antigravityMetaFieldConflicts(prev.Metadata, next.Metadata, "account_id", false) {
		return false
	}
	if prevEnumScope != "" && prevEnumScope == nextEnumScope {
		return true
	}
	if prevRefresh != "" && prevRefresh == nextRefresh {
		return true
	}
	if prevRefresh == "" || nextRefresh == "" {
		// project_id can be shared across distinct accounts, so require an
		// account-level identifier (email or account_id) as positive continuity proof.
		return antigravityMetaFieldMatches(prev.Metadata, next.Metadata, "email", true) ||
			antigravityMetaFieldMatches(prev.Metadata, next.Metadata, "account_id", false)
	}
	return false
}

func antigravityMetaFieldConflicts(prevMeta, nextMeta map[string]any, key string, foldCase bool) bool {
	prevVal := strings.TrimSpace(metaStringValue(prevMeta, key))
	nextVal := strings.TrimSpace(metaStringValue(nextMeta, key))
	if prevVal == "" || nextVal == "" {
		return false
	}
	if foldCase {
		return !strings.EqualFold(prevVal, nextVal)
	}
	return prevVal != nextVal
}

func antigravityMetaFieldMatches(prevMeta, nextMeta map[string]any, key string, foldCase bool) bool {
	prevVal := strings.TrimSpace(metaStringValue(prevMeta, key))
	nextVal := strings.TrimSpace(metaStringValue(nextMeta, key))
	if prevVal == "" || nextVal == "" {
		return false
	}
	if foldCase {
		return strings.EqualFold(prevVal, nextVal)
	}
	return prevVal == nextVal
}

func (e *AntigravityExecutor) refreshTokenSingleFlight(ctx context.Context, auth *cliproxyauth.Auth, refreshToken string) (*antigravityTokenRefreshData, error) {
	form := url.Values{}
	form.Set("client_id", antigravityClientID)
	form.Set("client_secret", antigravityClientSecret)
	form.Set("grant_type", "refresh_token")
	form.Set("refresh_token", refreshToken)

	httpReq, errReq := http.NewRequestWithContext(ctx, http.MethodPost, "https://oauth2.googleapis.com/token", strings.NewReader(form.Encode()))
	if errReq != nil {
		return nil, errReq
	}
	httpReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	// Leave User-Agent unset so net/http emits Go-http-client/2.0 on HTTP/2
	// and Go-http-client/1.1 on HTTP/1.1, matching the negotiated wire protocol.

	httpClient, cleanup := newAntigravityOAuthHTTPClient(ctx, e.cfg, auth, 0)
	defer cleanup()
	httpResp, errDo := helps.WithAntigravityHTTPClientTrace(httpClient, auth, "oauth_refresh").Do(httpReq)
	if errDo != nil {
		return nil, errDo
	}
	defer func() {
		if errClose := httpResp.Body.Close(); errClose != nil {
			log.Errorf("antigravity executor: close response body error: %v", errClose)
		}
	}()

	bodyBytes, errRead := io.ReadAll(httpResp.Body)
	if errRead != nil {
		return nil, errRead
	}

	if httpResp.StatusCode < http.StatusOK || httpResp.StatusCode >= http.StatusMultipleChoices {
		// Token refresh failures are credential-scoped: the credential cannot be
		// used for any model until it recovers.
		sErr := statusErr{code: httpResp.StatusCode, msg: string(bodyBytes), credentialScoped: true}
		if httpResp.StatusCode == http.StatusTooManyRequests {
			if retryAfter, parseErr := helps.ParseRetryDelay(bodyBytes); parseErr == nil && retryAfter != nil {
				sErr.retryAfter = retryAfter
			}
		}
		return nil, sErr
	}

	var tokenResp antigravityTokenRefreshData
	if errUnmarshal := json.Unmarshal(bodyBytes, &tokenResp); errUnmarshal != nil {
		return nil, errUnmarshal
	}

	return &tokenResp, nil
}

// newAntigravityOAuthHTTPClient creates an isolated per-refresh HTTP/1.1
// no-ALPN client for Antigravity OAuth token refresh on oauth2.googleapis.com,
// matching native Antigravity Hub 2.35.2's withCloudCodeOAuthHTTPClient.
// Any resolved *http.Transport is cloned with HTTP/2 disabled, ALPN omitted,
// and MaxIdleConnsPerHost=-1 so distinct credentials never share a TCP/TLS
// connection and one-off refreshes do not retain idle sockets.
func newAntigravityOAuthHTTPClient(ctx context.Context, cfg *config.Config, auth *cliproxyauth.Auth, timeout time.Duration) (clientOut *http.Client, cleanup func()) {
	cleanup = func() {}
	defer func() { clientOut = httptransport.Decorate(ctx, clientOut) }()

	client := helps.NewProxyAwareHTTPClient(httptransport.WithoutDecorator(ctx), cfg, auth, timeout)
	var base *http.Transport
	if client.Transport != nil {
		transport, ok := client.Transport.(*http.Transport)
		if !ok {
			// A custom non-*http.Transport RoundTripper owns its own protocol behavior.
			return client, cleanup
		}
		base = transport
	}
	if base == nil {
		if antigravityBaseTransport != nil && antigravityBaseTransport != antigravityInitialBaseTransport {
			base = antigravityBaseTransport
		} else if defaultTransport, okDefault := http.DefaultTransport.(*http.Transport); okDefault && defaultTransport != nil {
			base = defaultTransport
		} else if http.DefaultTransport != nil && !okDefault {
			// Preserve a custom non-*http.Transport installed on http.DefaultTransport.
			client.Transport = nil
			return client, cleanup
		}
	}

	var owned *http.Transport
	if base != nil {
		owned = cloneTransportWithHTTP11(base)
	} else {
		var protocols http.Protocols
		protocols.SetHTTP1(true)
		owned = &http.Transport{
			Protocols:         &protocols,
			ForceAttemptHTTP2: false,
			TLSNextProto:      make(map[string]func(authority string, c *tls.Conn) http.RoundTripper),
			TLSClientConfig:   &tls.Config{NextProtos: nil},
		}
	}
	owned.MaxIdleConnsPerHost = -1
	client.Transport = owned
	cleanup = owned.CloseIdleConnections
	return client, cleanup
}

// newAntigravityProjectDiscoveryHTTPClient clones the credential's HTTP/1.1
// Antigravity transport into an isolated per-discovery client whose cleanup
// closes idle sockets and cancels abandoned in-flight dials (such as a stalled
// SOCKS5 handshake after net/http.Transport.getConn detaches req.Context())
// without disturbing the credential's shared connection pool.
func newAntigravityProjectDiscoveryHTTPClient(ctx context.Context, cfg *config.Config, auth *cliproxyauth.Auth) (clientOut *http.Client, cleanup func()) {
	cleanup = func() {}
	defer func() { clientOut = httptransport.Decorate(ctx, clientOut) }()

	client := newAntigravityHTTPClient(httptransport.WithoutDecorator(ctx), cfg, auth, 0)
	if client == nil {
		return &http.Client{}, cleanup
	}
	transport, ok := client.Transport.(*http.Transport)
	if !ok || transport == nil {
		return client, cleanup
	}
	owned := transport.Clone()
	owned.MaxIdleConnsPerHost = -1
	clone := *client
	clone.Transport = owned
	cleanup = owned.CloseIdleConnections
	return &clone, cleanup
}

func (e *AntigravityExecutor) ensureAntigravityProjectID(ctx context.Context, auth *cliproxyauth.Auth, accessToken string) error {
	if isAntigravityAuthDisabled(auth) {
		return nil
	}

	if antigravityProjectIDFromAuth(auth) != "" {
		return nil
	}

	projectID, errFetch := e.fetchAntigravityProjectID(ctx, auth, accessToken)
	if errFetch != nil {
		return errFetch
	}
	if projectID == "" {
		return nil
	}
	if auth.Metadata == nil {
		auth.Metadata = make(map[string]any)
	}
	auth.Metadata["project_id"] = projectID

	return nil
}

func (e *AntigravityExecutor) fetchAntigravityProjectID(ctx context.Context, auth *cliproxyauth.Auth, accessToken string) (string, error) {
	token := strings.TrimSpace(accessToken)
	if token == "" {
		token = metaStringValue(auth.Metadata, "access_token")
	}
	if token == "" {
		return "", nil
	}

	if ctx == nil {
		ctx = context.Background()
	}
	// Project discovery is required credential preparation, not a generation request.
	// Exclude execution-scoped request proxy overrides while preserving caller cancellation.
	acquisitionCtx, cancelAcquisition := context.WithTimeout(cliproxyexecutor.WithoutRequestProxyURL(ctx), antigravityCredentialAcquisitionTimeout)
	defer cancelAcquisition()
	httpClient, cleanup := newAntigravityProjectDiscoveryHTTPClient(acquisitionCtx, e.cfg, auth)
	defer cleanup()
	tracedClient := helps.WithAntigravityHTTPClientTrace(httpClient, auth, "project_discovery")
	projectID, errFetch := sdkAuth.FetchAntigravityProjectID(acquisitionCtx, token, tracedClient)
	if errFetch != nil {
		cliproxyexecutor.MarkUpstreamAttempt(ctx)
		return "", errFetch
	}
	return strings.TrimSpace(projectID), nil
}

func (e *AntigravityExecutor) projectIDForRequest(ctx context.Context, auth *cliproxyauth.Auth, accessToken string, allowLazyDiscovery bool) (string, error) {
	if projectID := antigravityProjectIDFromAuth(auth); projectID != "" {
		return projectID, nil
	}
	if !allowLazyDiscovery || auth == nil || isAntigravityAuthDisabled(auth) {
		return "", missingAntigravityProjectIDError(nil)
	}
	return e.discoverProjectIDForV1Internal(ctx, auth, accessToken)
}

// discoverProjectIDForV1Internal lazily discovers a credential's legacy CCPA
// project_id on demand when a v1alpha-configured request falls back or routes
// to v1internal without project_id in metadata. Results are cached per
// credential identity+grant+epoch in a thread-safe LRU so pure v1alpha traffic
// triggers zero loadCodeAssist calls while fallback and multi-leg continuations
// succeed end-to-end without mutating shared auth metadata.
func (e *AntigravityExecutor) discoverProjectIDForV1Internal(ctx context.Context, auth *cliproxyauth.Auth, accessToken string) (string, error) {
	if projectID := antigravityProjectIDFromAuth(auth); projectID != "" {
		return projectID, nil
	}
	cacheKey := antigravityAICodeCacheKey(auth)
	if cacheKey != "" {
		if cached, ok := aicodeLazyProjectIDCache.Get(cacheKey); ok && strings.TrimSpace(cached) != "" {
			return strings.TrimSpace(cached), nil
		}
	}
	if ctx != nil {
		if errCtx := ctx.Err(); errCtx != nil {
			return "", errCtx
		}
	}

	runDiscovery := func(callCtx context.Context) (string, error) {
		if cacheKey != "" {
			if cached, ok := aicodeLazyProjectIDCache.Get(cacheKey); ok && strings.TrimSpace(cached) != "" {
				return strings.TrimSpace(cached), nil
			}
		}
		projectID, errProject := e.fetchAntigravityProjectID(callCtx, auth, accessToken)
		if errProject != nil {
			var upstreamErr *antigravity.HTTPStatusError
			if errors.As(errProject, &upstreamErr) {
				cliproxyauth.ReportHomeAuthPreparationFailure(callCtx, auth, upstreamErr.StatusCode(), upstreamErr.ResponseBody())
			}
			if callCtx != nil && callCtx.Err() != nil && antigravityStatusCodeFromError(errProject) == 0 {
				return "", errProject
			}
			preparedErr := prepareAntigravityProjectIDError(errProject)
			if preparedErr.tosViolation {
				closeAntigravityAuthIdleTransports(auth)
				e.applyAntigravityTOSState(e.cfg, auth, antigravityResponseBodyFromError(errProject))
			} else if preparedErr.code == http.StatusForbidden && cliproxyauth.IsAntigravityValidationRequiredError(preparedErr) {
				closeAntigravityAuthIdleTransports(auth)
			}
			return "", preparedErr
		}
		if projectID == "" {
			return "", prepareAntigravityProjectIDError(nil)
		}
		if cacheKey != "" {
			aicodeLazyProjectIDCache.Set(cacheKey, projectID)
		}
		return projectID, nil
	}

	if cacheKey == "" {
		return runDiscovery(ctx)
	}
	result, errDo, _ := aicodeProjectDiscoveryGroup.Load().Do(cacheKey, func() (any, error) {
		return runDiscovery(detachedAntigravityCredentialContext(ctx))
	})
	if errDo != nil {
		return "", errDo
	}
	projectID, ok := result.(string)
	if !ok || strings.TrimSpace(projectID) == "" {
		return "", prepareAntigravityProjectIDError(nil)
	}
	return strings.TrimSpace(projectID), nil
}

func antigravityProjectIDFromAuth(auth *cliproxyauth.Auth) string {
	if auth == nil || auth.Metadata == nil {
		return ""
	}
	if pid, ok := auth.Metadata["project_id"].(string); ok {
		return strings.TrimSpace(pid)
	}
	return ""
}

func missingAntigravityProjectIDError(cause error) statusErr {
	msg := "antigravity auth missing project_id"
	if cause == nil {
		return statusErr{
			code:             http.StatusServiceUnavailable,
			msg:              msg,
			credentialScoped: true,
		}
	}

	msg = fmt.Sprintf("%s: %v", msg, cause)
	if errors.Is(cause, antigravity.ErrProjectIDNotFound) {
		return statusErr{
			code:             http.StatusServiceUnavailable,
			msg:              msg,
			cause:            cause,
			credentialScoped: true,
		}
	}

	statusCode := antigravityStatusCodeFromError(cause)

	if statusCode == 0 {
		if isCauseCredentialScoped(cause) {
			return statusErr{
				code:             http.StatusServiceUnavailable,
				msg:              msg,
				cause:            cause,
				credentialScoped: true,
			}
		}
		if errors.Is(cause, context.Canceled) {
			return statusErr{
				code:  0,
				msg:   msg,
				cause: cause,
			}
		}
		return statusErr{
			code:               0,
			msg:                msg,
			cause:              cause,
			transientTransport: true,
		}
	}

	sErr := statusErr{
		code:             statusCode,
		msg:              msg,
		cause:            cause,
		credentialScoped: isCauseCredentialScoped(cause),
	}

	type retryAfterProvider interface {
		RetryAfter() *time.Duration
	}
	var rap retryAfterProvider
	if errors.As(cause, &rap) && rap != nil {
		sErr.retryAfter = rap.RetryAfter()
	}

	type transientRateLimitMarker interface {
		IsTransientRateLimit() bool
	}
	var trl transientRateLimitMarker
	if errors.As(cause, &trl) && trl != nil && trl.IsTransientRateLimit() {
		sErr.transientRateLimit = true
	}

	type streamTruncatedMarker interface {
		IsStreamTruncated() bool
	}
	var stm streamTruncatedMarker
	if errors.As(cause, &stm) && stm != nil && stm.IsStreamTruncated() {
		sErr.streamTruncated = true
	}

	responseBody := antigravityResponseBodyFromError(cause)
	if statusCode == http.StatusTooManyRequests && sErr.retryAfter == nil && len(responseBody) > 0 {
		if retryAfter, parseErr := helps.ParseRetryDelay(responseBody); parseErr == nil && retryAfter != nil {
			sErr.retryAfter = retryAfter
		}
	}

	preserveAntigravityCauseTOSMetadata(&sErr, cause, statusCode, responseBody)
	if reason, credTerm, reqTerm := parseAntigravityPolicyErrorForStatus(statusCode, responseBody); reason != "" {
		if credTerm {
			sErr.credentialScoped = true
		}
		if reqTerm {
			sErr.requestStop = true
			if !credTerm {
				sErr.requestScoped = true
				sErr.credentialScoped = false
			}
		}
	}
	if !sErr.credentialScoped && !sErr.tosViolation {
		type errorCoder interface {
			ErrorCode() string
		}
		var ec errorCoder
		if errors.As(cause, &ec) && ec != nil && strings.EqualFold(strings.TrimSpace(ec.ErrorCode()), cliproxyauth.ErrorCodeTransientTransport) {
			sErr.transientTransport = true
		}
	}
	return sErr
}

// prepareAntigravityProjectIDError wraps a project-discovery failure during
// PrepareRequestAuth. Upstream HTTP responses keep their status, error chain,
// and TOS classification as credential-scoped failures; genuinely missing
// project_id responses map to a credential-scoped 503 so broken credentials
// enter cooldown instead of halting rotation with HTTP 400; status-less
// transport/timeout failures preserve transient transport classification and
// Unwrap() without cooling healthy credentials.
func prepareAntigravityProjectIDError(cause error) statusErr {
	base := missingAntigravityProjectIDError(cause)
	if !base.transientTransport && (!base.requestScoped || base.tosViolation) && !errors.Is(cause, context.Canceled) {
		base.credentialScoped = true
	}
	return base
}

func antigravityStatusCodeFromError(err error) int {
	if err == nil {
		return 0
	}
	type statusCoder interface {
		StatusCode() int
	}
	var sc statusCoder
	if errors.As(err, &sc) && sc != nil {
		if code := sc.StatusCode(); code > 0 {
			return code
		}
	}
	return 0
}

func isCauseCredentialScoped(cause error) bool {
	if cause == nil {
		return false
	}
	type credentialScopedProvider interface {
		IsCredentialScoped() bool
	}
	var csp credentialScopedProvider
	if errors.As(cause, &csp) && csp != nil && csp.IsCredentialScoped() {
		return true
	}
	type errorCoder interface {
		ErrorCode() string
	}
	var ec errorCoder
	if errors.As(cause, &ec) && ec != nil && strings.EqualFold(strings.TrimSpace(ec.ErrorCode()), cliproxyauth.ErrorCodeCredentialQuota) {
		return true
	}
	return false
}

func preserveAntigravityCauseTOSMetadata(dst *statusErr, cause error, statusCode int, responseBody []byte) {
	if dst == nil || cause == nil || statusCode != http.StatusForbidden {
		return
	}
	type tosViolationMarker interface {
		IsTerminalTOSViolation() bool
	}
	var tvm tosViolationMarker
	if errors.As(cause, &tvm) && tvm != nil && tvm.IsTerminalTOSViolation() {
		dst.tosViolation = true
		dst.credentialScoped = true
		dst.requestStop = true
	}
	type errorCoder interface {
		ErrorCode() string
	}
	var ec errorCoder
	if errors.As(cause, &ec) && ec != nil && strings.EqualFold(strings.TrimSpace(ec.ErrorCode()), "tos_violation") {
		dst.tosViolation = true
		dst.credentialScoped = true
		dst.requestStop = true
	}
	type tosMetadataProvider interface {
		TOSAppealMetadata() map[string]string
	}
	var tmp tosMetadataProvider
	if errors.As(cause, &tmp) && tmp != nil {
		if meta := tmp.TOSAppealMetadata(); len(meta) > 0 {
			urlVal := strings.TrimSpace(meta["tos_appeal_url"])
			textVal := strings.TrimSpace(meta["tos_appeal_url_text"])
			if urlVal != "" || textVal != "" {
				dst.tosViolation = true
				dst.credentialScoped = true
				dst.requestStop = true
				dst.tosAppealURL = urlVal
				dst.tosAppealURLText = textVal
			}
		}
	}
	var authErr *cliproxyauth.Error
	if errors.As(cause, &authErr) && authErr != nil {
		if strings.EqualFold(strings.TrimSpace(authErr.Code), "tos_violation") {
			dst.tosViolation = true
			dst.credentialScoped = true
			dst.requestStop = true
		}
		if len(authErr.Metadata) > 0 {
			if dst.tosAppealURL == "" {
				dst.tosAppealURL = strings.TrimSpace(authErr.Metadata["tos_appeal_url"])
			}
			if dst.tosAppealURLText == "" {
				dst.tosAppealURLText = strings.TrimSpace(authErr.Metadata["tos_appeal_url_text"])
			}
		}
	}
	if (!dst.tosViolation || (dst.tosAppealURL == "" && dst.tosAppealURLText == "")) && len(responseBody) > 0 {
		if violation := parseAntigravityTOSViolation(responseBody); violation != nil {
			dst.tosViolation = true
			dst.credentialScoped = true
			dst.requestStop = true
			if dst.tosAppealURL == "" {
				dst.tosAppealURL = violation.AppealURL
			}
			if dst.tosAppealURLText == "" {
				dst.tosAppealURLText = violation.AppealURLText
			}
		}
	}
}

func antigravityResponseBodyFromError(err error) []byte {
	if err == nil {
		return nil
	}
	type responseBodyProvider interface {
		ResponseBody() []byte
	}
	var rbp responseBodyProvider
	if errors.As(err, &rbp) && rbp != nil {
		if body := rbp.ResponseBody(); len(body) > 0 {
			return body
		}
	}
	raw := strings.TrimSpace(err.Error())
	if raw == "" {
		return nil
	}
	idxArr := strings.IndexByte(raw, '[')
	idxObj := strings.IndexByte(raw, '{')
	first, second := idxArr, idxObj
	if first < 0 || (second >= 0 && second < first) {
		first, second = second, first
	}
	for _, idx := range []int{first, second} {
		if idx < 0 {
			continue
		}
		candidate := []byte(strings.TrimSpace(raw[idx:]))
		if ojson.ValidBytes(candidate) {
			return candidate
		}
	}
	return nil
}

func metaStringValue(metadata map[string]any, key string) string {
	if metadata == nil {
		return ""
	}
	if v, ok := metadata[key]; ok {
		switch typed := v.(type) {
		case string:
			return strings.TrimSpace(typed)
		case []byte:
			return strings.TrimSpace(string(typed))
		}
	}
	return ""
}
