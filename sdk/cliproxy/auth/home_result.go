package auth

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

const homeResultExecutorType = "home-result"

type homeAuthPreparationModelKey struct{}

// ReportHomeAuthPreparationFailure reports a raw upstream 401 or 429 from a
// preparer which does not expose a typed error.
func ReportHomeAuthPreparationFailure(ctx context.Context, auth *Auth, status int, body []byte) {
	if ctx == nil || auth == nil || (status != http.StatusUnauthorized && status != http.StatusTooManyRequests) {
		return
	}
	if model, _ := ctx.Value(homeAuthPreparationModelKey{}).(string); model != "" {
		publishHomeCredentialFailure(ctx, auth, auth.Provider, model, AccessTokenSHA256(auth), coreusage.Failure{StatusCode: status, Body: string(body)})
	}
}

// ReportHomeAuthPreparationError classifies the upstream error only for a Home
// selection, once in the preparer rather than once per waiting request.
func ReportHomeAuthPreparationError(ctx context.Context, auth *Auth, err error, cfg *config.Config) {
	if ctx == nil || auth == nil || err == nil {
		return
	}
	model, _ := ctx.Value(homeAuthPreparationModelKey{}).(string)
	if model == "" {
		return
	}
	failure := UsageFailureFromError(auth.Provider, err, ResolveRequestScopedErrorRules(auth, cfg))
	if failure.StatusCode >= http.StatusBadRequest && failure.StatusCode <= 599 {
		publishHomeCredentialFailure(ctx, auth, auth.Provider, model, AccessTokenSHA256(auth), failure)
	}
}

// ReportHomeUnauthorized publishes a result-only zero-token usage record for an
// upstream 401 attempt that did not pass through an executor UsageReporter.
func (m *Manager) ReportHomeUnauthorized(ctx context.Context, auth *Auth, provider, model string, upstreamBody ...[]byte) {
	failureBody := ""
	if len(upstreamBody) > 0 {
		failureBody = string(upstreamBody[0])
	}
	m.reportHomeUnauthorized(ctx, auth, provider, model, AccessTokenSHA256(auth), failureBody, coreusage.UpstreamObserverFromContext(ctx).Snapshot())
}

func (m *Manager) reportHomeUnauthorized(ctx context.Context, auth *Auth, provider, model, accessTokenSHA256, failureBody string, target coreusage.UpstreamTarget) {
	if m == nil {
		return
	}
	if failureBody == "" {
		failureBody = "upstream unauthorized"
	}
	publishHomeCredentialFailureWithTarget(ctx, auth, provider, model, accessTokenSHA256, coreusage.Failure{StatusCode: http.StatusUnauthorized, Body: failureBody}, target)
}

func publishHomeCredentialFailure(ctx context.Context, auth *Auth, provider, model, accessTokenSHA256 string, failure coreusage.Failure) {
	publishHomeCredentialFailureWithTarget(ctx, auth, provider, model, accessTokenSHA256, failure, coreusage.UpstreamTarget{})
}

func publishHomeCredentialFailureWithTarget(ctx context.Context, auth *Auth, provider, model, accessTokenSHA256 string, failure coreusage.Failure, target coreusage.UpstreamTarget) {
	if auth == nil {
		return
	}
	authIndex := strings.TrimSpace(auth.Index)
	if authIndex == "" {
		authIndex = strings.TrimSpace(auth.EnsureIndex())
	}
	accessTokenSHA256 = strings.TrimSpace(accessTokenSHA256)
	if authIndex == "" || accessTokenSHA256 == "" {
		return
	}
	provider = strings.TrimSpace(provider)
	if provider == "" {
		provider = strings.TrimSpace(auth.Provider)
	}
	model = strings.TrimSpace(model)
	alias := strings.TrimSpace(coreusage.RequestedModelAliasFromContext(ctx))
	if alias == "" {
		alias = model
	}
	accessProvider := coreusage.AccessProviderFromContext(ctx)
	isNativeKey := false
	if nativeExplicit, ok := coreusage.IsNativeKeyFromContext(ctx); ok {
		isNativeKey = nativeExplicit
	} else if accessProvider != "" {
		isNativeKey = coreusage.IsNativeAccessProvider(accessProvider)
	}
	clientMeta := logging.GetClientRequestMetadata(ctx)
	coreusage.PublishRecord(ctx, coreusage.Record{
		Provider:          provider,
		ExecutorType:      homeResultExecutorType,
		UpstreamTarget:    target,
		Model:             model,
		Alias:             alias,
		APIKey:            coreusage.APIKeyFromContext(ctx),
		IsNativeKey:       isNativeKey,
		AccessProvider:    accessProvider,
		SessionID:         clientMeta.SessionID,
		ParentSessionID:   clientMeta.ParentSessionID,
		AuthID:            auth.ID,
		AuthIndex:         authIndex,
		AccountID:         auth.ConfiguredAccountID(),
		AccessTokenSHA256: accessTokenSHA256,
		AuthType:          auth.AuthKind(),
		Source:            auth.AuthSourceKind(),
		ReasoningEffort:   coreusage.ReasoningEffortFromContext(ctx),
		ServiceTier:       coreusage.ServiceTierFromContext(ctx),
		Generate:          coreusage.GenerateFlag(false),
		RequestedAt:       time.Now(),
		Failed:            true,
		Fail:              failure,
	})
}
