package auth

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/codemodelease"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

type codeModeScopeKey struct{}

type codeModeScope struct {
	manager  *Manager
	approval codemodelease.Approval
	current  func(codemodelease.Credential) bool
}

// WithCodeModeApproval constrains selection and the final first-party Claude send.
// The caller must resolve the lease against the authenticated request principal.
func (m *Manager) WithCodeModeApproval(ctx context.Context, approval codemodelease.Approval, current func(codemodelease.Credential) bool) context.Context {
	return context.WithValue(ctx, codeModeScopeKey{}, codeModeScope{manager: m, approval: approval, current: current})
}

// InheritCodeModeApproval copies an authenticated scope to an execution context.
func InheritCodeModeApproval(dst, src context.Context) context.Context {
	if scope, ok := codeModeApproval(src); ok {
		return context.WithValue(dst, codeModeScopeKey{}, scope)
	}
	return dst
}

func codeModeApproval(ctx context.Context) (codeModeScope, bool) {
	if ctx == nil {
		return codeModeScope{}, false
	}
	scope, ok := ctx.Value(codeModeScopeKey{}).(codeModeScope)
	return scope, ok
}

// CodeModeRestricted reports whether the request is restricted to an approval.
func CodeModeRestricted(ctx context.Context) bool {
	_, restricted := codeModeApproval(ctx)
	return restricted
}

// CodeModeCredential returns the token that can be verified for this credential.
// Keys and custom Claude-compatible gateways are not first-party OAuth accounts.
func CodeModeCredential(a *Auth) string {
	if a == nil || isAuthDisabled(a) || a.Provider != "claude" ||
		a.Attributes["api_key"] != "" || a.Attributes["base_url"] != "" {
		return ""
	}
	if expiry, ok := a.OuterAccessTokenExpirationTime(); !ok || !time.Now().Before(expiry) {
		return ""
	}
	return authMetadataString(a, "access_token")
}

// CodeModeSupportsModel reports whether the approved credential supports the
// requested model. An unspecified model does not narrow the approval pool.
func (m *Manager) CodeModeSupportsModel(a *Auth, model string) bool {
	return model == "" || m.authSupportsRouteModel(registry.GetGlobalRegistry(), a, model)
}

func (s codeModeScope) allows(a *Auth) bool {
	token := CodeModeCredential(a)
	if token == "" || authMetadataString(a, "organization_uuid") != string(s.approval.Scope().Organization) {
		return false
	}
	member := codemodelease.Credential{ID: codemodelease.CredentialID(a.ID),
		Token: codemodelease.Fingerprint(token), Scope: s.approval.Scope()}
	return s.approval.Allow(member) && s.current(member)
}

// ValidateCodeModeSend checks the exact wire bearer, origin and latest registered
// credential. In particular a refreshed or custom-header token is not authorized
// merely because the scheduler selected an approved credential ID.
func ValidateCodeModeSend(req *http.Request, selected *Auth) error {
	scope, restricted := codeModeApproval(req.Context())
	if !restricted {
		return nil
	}
	var wire []string
	for name, values := range req.Header {
		switch {
		case strings.EqualFold(name, "X-Api-Key") && len(values) != 0:
			return codeModeApprovalUnavailable()
		case strings.EqualFold(name, "Authorization"):
			wire = append(wire, values...)
		}
	}
	if scope.manager != nil && selected != nil && req.URL.Scheme == "https" &&
		req.URL.Host == "api.anthropic.com" && req.URL.User == nil &&
		(req.Host == "" || req.Host == req.URL.Host) {
		if len(wire) == 1 {
			token, bearer := strings.CutPrefix(wire[0], "Bearer ")
			latest, _ := scope.manager.GetByID(selected.ID)
			if bearer && token != "" && CodeModeCredential(latest) == token && scope.allows(latest) {
				return nil
			}
		}
	}
	return codeModeApprovalUnavailable()
}

func codeModeApprovalUnavailable() *Error {
	return &Error{Code: "code_mode_approval_unavailable",
		Message:    "No current Code Mode approval covers this Claude credential.",
		HTTPStatus: http.StatusServiceUnavailable}
}

// A pool reset is stronger than a 429 or a generic Retry-After: every eligible
// account in the exact leased pool must be blocked by a known subscription limit.
type codeModePoolExhausted struct {
	cause error
	scope codemodelease.Scope
	reset time.Time
}

func (e *codeModePoolExhausted) Error() string   { return e.cause.Error() }
func (e *codeModePoolExhausted) Unwrap() error   { return e.cause }
func (e *codeModePoolExhausted) StatusCode() int { return http.StatusTooManyRequests }

// CodeModePoolResetHeaderValue only authenticates typed scheduler evidence for
// the exact request scope. It must not be used for errors sent inside an SSE stream.
func CodeModePoolResetHeaderValue(ctx context.Context, err error, now time.Time) string {
	scope, ok := codeModeApproval(ctx)
	var exhausted *codeModePoolExhausted
	if !ok || !errors.As(err, &exhausted) || exhausted.scope != scope.approval.Scope() || !exhausted.reset.After(now) {
		return ""
	}
	reset := exhausted.reset.Truncate(time.Second)
	if reset.Before(exhausted.reset) {
		reset = reset.Add(time.Second)
	}
	return "v1;" + exhausted.scope.Label() + ";" + strconv.FormatInt(reset.Unix(), 10)
}

// codeModeSubscriptionReset uses only observed Anthropic subscription-window
// headers. A synthetic backoff, generic Retry-After or an overage billing
// boundary cannot authorize an automated turn recovery.
func codeModeSubscriptionReset(signals map[string]string, now, next time.Time) time.Time {
	const prefix = "Anthropic-Ratelimit-Unified-"
	switch signals[prefix+"Overage-Status"] {
	case "", "rejected":
	default:
		return time.Time{}
	}
	if strings.Contains(strings.ToLower(signals[prefix+"Representative-Claim"]), "overage") ||
		signals[prefix+"7d_oi-Status"] == "rejected" {
		return time.Time{}
	}
	var reset time.Time
	for _, window := range []string{"5h", "7d"} {
		if signals[prefix+window+"-Status"] != "rejected" {
			continue
		}
		raw := signals[prefix+window+"-Reset"]
		epoch, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			return time.Time{}
		}
		limit := time.Unix(epoch, 0)
		if !limit.After(now) || limit.Sub(now) > 7*24*time.Hour+time.Hour {
			return time.Time{}
		}
		if limit.After(reset) {
			reset = limit
		}
	}
	// Wake only when the scheduler will actually release the account. The
	// bounded difference permits existing Anthropic cooldown jitter without
	// silently accepting an unrelated backoff as a subscription reset.
	if reset.IsZero() || next.Before(reset) || next.Sub(reset) > 31*time.Second {
		return time.Time{}
	}
	return next
}

func (m *Manager) annotateCodeModePoolExhaustion(ctx context.Context, providers []string, model string, opts cliproxyexecutor.Options, err error, now time.Time) error {
	scope, leased := codeModeApproval(ctx)
	if !leased || statusCodeFromError(err) != http.StatusTooManyRequests {
		return err
	}
	snap := m.inspectPoolAvailabilityForModelAt(ctx, providers, model, opts, now, nil, false)
	if snap.hasUnblocked || snap.totalCandidates == 0 || snap.codeModeQuotaCount != snap.totalCandidates {
		return err
	}
	return &codeModePoolExhausted{cause: err, scope: scope.approval.Scope(), reset: snap.codeModeQuotaReset}
}
