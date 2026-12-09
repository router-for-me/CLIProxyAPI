package auth

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/codemodelease"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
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
