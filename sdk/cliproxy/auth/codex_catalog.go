package auth

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/codex"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// IncompleteCodexPolicyResponse stops a truncated rejection without prompting for a new login.
const IncompleteCodexPolicyResponse = "incomplete_policy_response"

// IsDaybreakHardwareKeyError distinguishes the account's step-up challenge
// from a general policy refusal or an expired token.
func IsDaybreakHardwareKeyError(err error) bool {
	code := CodexPolicyStopCode(err)
	return code != "" && code != IncompleteCodexPolicyResponse
}

// CodexPolicyStopCode identifies policy errors that must not be logged verbatim
// or replayed. Only a complete code and message can trigger account recovery.
func CodexPolicyStopCode(err error) string {
	if err == nil {
		return ""
	}
	body := err.Error()
	code := ""
	if failure, ok := errors.AsType[*Error](err); ok && failure != nil {
		body, code = failure.Message, failure.Code
	}
	match := func(code, message string, incomplete bool) string {
		code = strings.ToLower(strings.TrimSpace(code))
		switch code {
		case IncompleteCodexPolicyResponse:
			return code
		case "cyber_policy", "cyberpolicy", "cyber_policy_violation":
			if incomplete {
				return IncompleteCodexPolicyResponse
			}
			msg := strings.ToLower(message)
			if strings.Contains(msg, "daybreak blue") && strings.Contains(msg, "hardware key") &&
				(strings.Contains(msg, "not authenticated") || strings.Contains(msg, "re-authenticate") || strings.Contains(msg, "reauthenticate")) {
				if code == "cyberpolicy" {
					return "cyberPolicy"
				}
				return code
			}
		}
		return ""
	}
	if !strings.HasPrefix(strings.TrimSpace(body), "{") {
		return match(code, body, false)
	}
	// A disconnect can truncate the envelope after both policy fields.
	// Only a complete pair of strings from the same error can identify it.
	for _, prefix := range []string{"error.", "response.error.", "body.error.", ""} {
		policy := ojson.Get(body, prefix+"code")
		if policy.Type != ojson.String || !ojson.Valid(policy.Raw) {
			continue
		}
		message := ojson.Get(body, prefix+"message")
		complete := message.Type == ojson.String && ojson.Valid(message.Raw)
		if !complete && ojson.Valid(body) {
			continue
		}
		if matched := match(policy.String(), message.String(), !complete); matched != "" {
			return matched
		}
	}
	// A rejected WebSocket upgrade can end inside the message before the
	// code field arrives. Never echo that fragment or infer a login requirement.
	if strings.Contains(body, `"message"`) && !ojson.Valid(body) && strings.Contains(strings.ToLower(body), "daybreak blue") {
		return IncompleteCodexPolicyResponse
	}
	return ""
}

// CodexCatalog is the immutable, account-local subset of the authenticated
// Codex directory. Never persist it or infer permissions from the public template.
type CodexCatalog struct {
	revision string
	expires  time.Time
	blue     []string
	models   []*registry.ModelInfo
}

const CodexCatalogMaxAge = 30 * time.Minute

func codexAccountChanged(previous, next *Auth, renewal bool) bool {
	return (previous.Provider == "codex" || next.Provider == "codex") &&
		(previous.Provider != next.Provider || codex.OwnerChanged(previous.Metadata, next.Metadata, renewal))
}

// A store can return a newer OAuth grant while saving unrelated settings.
// Reconcile the identity actually being published, including account selection.
func reconcileCodexGrant(previous, next *Auth, renewal, keepCatalog bool, now time.Time) bool {
	if previous.Provider != "codex" && next.Provider != "codex" {
		return false
	}
	sameGrant := sameCodexOuterGrant(previous, next)
	accountChanged := codexAccountChanged(previous, next, renewal) ||
		(!renewal && !sameGrant && !codex.SameDaybreakOwner(previous.Metadata, next.Metadata))
	if accountChanged || !sameGrant || !next.CodexOAuthCatalogEnabled() ||
		next.ProxyURL != previous.ProxyURL || next.Attributes["base_url"] != previous.Attributes["base_url"] ||
		authMetadataString(previous, "base_url") != authMetadataString(next, "base_url") {
		next.CodexCatalog = nil
	} else if keepCatalog || next.CodexCatalog == nil {
		next.CodexCatalog = previous.CodexCatalog
	} else if old := previous.ActiveCodexCatalog(now); old != nil && old != next.CodexCatalog && slices.Equal(old.blue, next.CodexCatalog.blue) {
		// A routine refresh of unchanged permissions should not invalidate an open drawer.
		fresh := *next.CodexCatalog
		fresh.revision = old.revision
		next.CodexCatalog = &fresh
	}
	// An SIWC binding or preference change leaves the outer OAuth grant intact.
	next.DaybreakKeyRequired = !accountChanged && previous.DaybreakKeyRequired && (renewal || sameGrant)
	if !accountChanged {
		return false
	}
	changed := false
	for key := range next.ModelStates {
		if codexCyberModel(modelStateLookupKey(next, key)) {
			delete(next.ModelStates, key)
			changed = true
		}
	}
	if changed {
		reconcileAggregatedAuthState(next, now)
	}
	return changed
}

func sameCodexOuterGrant(previous, next *Auth) bool {
	return authOuterAccessToken(previous) == authOuterAccessToken(next) && authRefreshToken(previous) == authRefreshToken(next)
}

func codexLoginChanged(previous, next *Auth, renewal bool) bool {
	return codexAccountChanged(previous, next, renewal) || (!renewal && !sameCodexOuterGrant(previous, next))
}

// CodexGrantFingerprint identifies the grant used by a single request.
// The outer OAuth and nested Sign in with ChatGPT tokens rotate independently.
func (a *Auth) CodexGrantFingerprint(useSIWC bool) string {
	if useSIWC {
		return OAuthGrantFingerprint(authSIWCTokenField(a, "access_token"), authSIWCTokenField(a, "refresh_token"),
			authMetadataString(a, "email"), authMetadataString(a, "account_id"))
	}
	if key := authAttribute(a, AttributeAPIKey); key != "" {
		return OAuthGrantFingerprint(key, "", "", "")
	}
	return AuthGrantFingerprint(a)
}

// Plugins supply their own model lists, even when the native executor sends the request.
func (a *Auth) isNativeCodexOAuth() bool {
	return a != nil && a.Provider == "codex" && a.AuthKind() == AuthKindOAuth &&
		!IsPluginVirtualAuth(a) && !strings.EqualFold(authAttribute(a, AttributePluginOwned), "true") &&
		!strings.EqualFold(authAttribute(a, "plugin_oauth_override"), "true")
}

// CodexOAuthCatalogEnabled identifies the original ChatGPT OAuth grant.
func (a *Auth) CodexOAuthCatalogEnabled() bool {
	if !a.isNativeCodexOAuth() || a.Disabled || a.Status == StatusDisabled {
		return false
	}
	// SIWC classifies the request as OAuth even when the outer credential
	// is a static key. Discovery authenticates with the outer grant alone.
	if authAttribute(a, AttributeAPIKey) != "" || authMetadataString(a, AttributeAPIKey) != "" ||
		normalizeAuthKind(authMetadataString(a, AttributeAuthKind)) == AuthKindAPIKey ||
		normalizeAuthKind(authAttribute(a, AttributeAuthKind)) == AuthKindAPIKey ||
		normalizeAuthKind(authAttribute(a, "siwc_prev_auth_kind")) == AuthKindAPIKey {
		return false
	}
	token := authMetadataString(a, "access_token")
	return token != "" && token != a.RejectedAccessToken
}

// Only a challenge on the outer grant can be resolved by the account's OAuth login.
func (a *Auth) usesOuterCodexGrant(ctx context.Context, result Result) bool {
	if !a.CodexOAuthCatalogEnabled() || cliproxyexecutor.UpstreamGrantOverridden(ctx) {
		return false
	}
	if result.CredentialVersion != 0 && result.CredentialVersion != a.CredentialVersion {
		// An independent SIWC renewal can advance the shared version mid-turn.
		return result.daybreakGrant != "" && result.daybreakGrant == a.CodexGrantFingerprint(false)
	}
	if result.AccessToken != "" {
		if result.AccessToken != authOuterAccessToken(a) {
			return false
		}
		if result.AccessToken != authSIWCTokenField(a, "access_token") {
			return true
		}
	}
	return !IsCodexUseSIWCForRequest(ctx, a, result.Options.Headers)
}

// CanDiscoverCodexModels prevents sending a custom provider's OAuth grant to OpenAI.
func (a *Auth) CanDiscoverCodexModels(now time.Time) bool {
	if !a.CodexOAuthCatalogEnabled() {
		return false
	}
	for _, base := range []string{a.Attributes["base_url"], authMetadataString(a, "base_url")} {
		if url := strings.TrimRight(strings.TrimSpace(base), "/"); url != "" && url != "https://chatgpt.com/backend-api/codex" {
			return false
		}
	}
	exp, known := a.OuterAccessTokenExpirationTime()
	return !known || exp.After(now)
}

// ActiveCodexCatalog returns nil while discovery is pending, stale or unavailable.
func (a *Auth) ActiveCodexCatalog(now time.Time) *CodexCatalog {
	if a == nil || a.CodexCatalog == nil || !now.Before(a.CodexCatalog.expires) || !a.CodexOAuthCatalogEnabled() {
		return nil
	}
	if exp, known := a.OuterAccessTokenExpirationTime(); known && !exp.After(now) {
		return nil
	}
	return a.CodexCatalog
}

// RefreshAt leaves half the snapshot lifetime for retries on transient failures.
func (c *CodexCatalog) RefreshAt() time.Time {
	if c == nil {
		return time.Time{}
	}
	return c.expires.Add(-CodexCatalogMaxAge / 2)
}

// BlueRevision binds an editor save to live eligibility without disclosing account or token data.
func (c *CodexCatalog) BlueRevision() string {
	if c == nil || len(c.blue) == 0 {
		return ""
	}
	return c.revision
}

// BlueModels returns the eligible model IDs for the v8 credential editor.
func (c *CodexCatalog) BlueModels() []string {
	if c == nil {
		return nil
	}
	return slices.Clone(c.blue)
}

// DaybreakBlueForModel requires both opt-in and a live model-specific entitlement.
func (a *Auth) DaybreakBlueForModel(model string, now time.Time) bool {
	if a == nil || a.Metadata["daybreak_blue"] != true {
		return false
	}
	c := a.ActiveCodexCatalog(now)
	return c != nil && slices.Contains(c.blue, model)
}

// UsesCodexCatalog identifies requests bound to the account that supplied
// the directory. Ordinary requests can still use custom credential headers.
func (a *Auth) UsesCodexCatalog(model string, outerBlue bool) bool {
	return a.isNativeCodexOAuth() && (codexCyberModel(model) || (outerBlue && a.CodexCatalog != nil))
}

// CodexCatalogHeadersMatch checks the final headers, including case-preserved
// WebSocket keys and any additional values supplied by operator overrides.
func (a *Auth) CodexCatalogHeadersMatch(headers http.Header) bool {
	token := authOuterAccessToken(a)
	account := authMetadataString(a, "account_id")
	foundToken, foundAccount := false, account == ""
	for name, values := range headers {
		switch {
		case strings.EqualFold(name, "Authorization"):
			if len(values) != 1 || values[0] != "Bearer "+token {
				return false
			}
			foundToken = true
		case strings.EqualFold(name, "ChatGPT-Account-ID"):
			if len(values) != 1 || values[0] != account {
				return false
			}
			foundAccount = true
		}
	}
	return token != "" && foundToken && foundAccount
}

// codexCyberModel identifies specialist model IDs, independently of the user's
// Blue preference. Access to a general-purpose model never implies specialist access.
func codexCyberModel(id string) bool {
	_, tail, found := strings.Cut(id, "-cyber")
	return found && strings.HasPrefix(id, "gpt-") && (tail == "" || strings.HasPrefix(tail, "-"))
}

func (c *CodexCatalog) hasModel(id string) bool {
	return c != nil && slices.ContainsFunc(c.models, func(m *registry.ModelInfo) bool { return m.ID == id })
}

func (m *Manager) codexModelAllowed(ctx context.Context, a *Auth, model string, now time.Time, headers ...http.Header) bool {
	if a == nil || a.Provider != "codex" || !strings.Contains(model, "-cyber") {
		return true
	}
	id := thinking.ParseSuffix(model).ModelName
	if !a.UsesCodexCatalog(id, false) || m.HomeEnabled() {
		return true
	}
	return !IsCodexUseSIWCForRequest(ctx, a, headers...) && a.ActiveCodexCatalog(now).hasModel(id)
}

// CurrentCodexExecutionAuth checks the final model against the current grant.
// A prepared request or long-lived socket never adopts another grant.
func CurrentCodexExecutionAuth(ctx context.Context, a *Auth, model string, headers ...http.Header) (*Auth, bool) {
	if a == nil || a.Provider != "codex" || a.AuthKind() != AuthKindOAuth {
		return a, true
	}
	var meta executionAuthRefreshMeta
	if ctx != nil {
		meta, _ = ctx.Value(executionAuthRefreshMetaContextKey{}).(executionAuthRefreshMeta)
	}
	current := a
	if meta.manager != nil && !meta.ephemeral && !meta.manager.HomeEnabled() && a.RegistrationEpoch != 0 {
		var ok bool
		current, ok = meta.manager.GetByID(a.ID)
		if !ok || current.Disabled || current.Status == StatusDisabled || current.Provider != a.Provider ||
			current.RegistrationEpoch != a.RegistrationEpoch || current.AuthKind() != AuthKindOAuth {
			return nil, false
		}
		if current.CredentialVersion != a.CredentialVersion {
			useSIWC := IsCodexUseSIWCForRequest(ctx, a, headers...)
			grant := a.CodexGrantFingerprint(useSIWC)
			if grant == "" || codexAccountChanged(a, current, false) || useSIWC != IsCodexUseSIWCForRequest(ctx, current, headers...) ||
				grant != current.CodexGrantFingerprint(useSIWC) {
				return nil, false
			}
		}
	}
	if !meta.manager.codexModelAllowed(ctx, current, model, time.Now(), headers...) {
		return nil, false
	}
	return current, true
}

// WithCodexCatalog retains the normal plan fallback but only exposes specialist
// IDs when the authenticated account itself advertises them.
func (a *Auth) WithCodexCatalog(plan []*registry.ModelInfo, now time.Time) []*registry.ModelInfo {
	out := make([]*registry.ModelInfo, 0, len(plan))
	seen := make(map[string]bool, len(plan))
	for _, m := range plan {
		if m != nil && !codexCyberModel(m.ID) {
			out = append(out, m)
			seen[m.ID] = true
		}
	}
	if c := a.ActiveCodexCatalog(now); c != nil {
		for _, m := range c.models {
			if !seen[m.ID] {
				clone := *m
				clone.SupportedInputModalities = slices.Clone(m.SupportedInputModalities)
				if m.Thinking != nil {
					clone.Thinking = &registry.ThinkingSupport{Levels: slices.Clone(m.Thinking.Levels)}
				}
				out = append(out, &clone)
			}
		}
	}
	return out
}

// ParseCodexCatalog keeps only explicitly listed, selectable models. A missing
// directory or program never implies Daybreak access.
func ParseCodexCatalog(data []byte, now time.Time) (*CodexCatalog, error) {
	var payload struct {
		Models []struct {
			Slug       string   `json:"slug"`
			Name       string   `json:"display_name"`
			Visibility string   `json:"visibility"`
			Context    int      `json:"context_window"`
			Input      []string `json:"input_modalities"`
			Efforts    []struct {
				Effort string `json:"effort"`
			} `json:"supported_reasoning_levels"`
			Programs struct {
				Cyber        []string `json:"cyber"`
				Availability string   `json:"daybreak_availability"`
			} `json:"available_access_programs"`
		} `json:"models"`
	}
	if err := json.Unmarshal(data, &payload); err != nil || payload.Models == nil {
		return nil, errors.New("invalid Codex model directory")
	}
	c := &CodexCatalog{expires: now.Add(CodexCatalogMaxAge), revision: uuid.NewString()}
	seen := make(map[string]bool)
	for _, model := range payload.Models {
		id := model.Slug
		if id == "" || seen[id] || strings.ContainsAny(id, "/\\() \t\r\n") ||
			(model.Visibility != "" && model.Visibility != "list") {
			continue
		}
		seen[id] = true
		specialist := codexCyberModel(id)
		// OpenAI's Daybreak guide reserves specialist models for Red.
		// Listing an entitled model and selecting a program are separate.
		blue := !specialist && slices.Contains(model.Programs.Cyber, "daybreak_blue")
		if (!blue && !specialist) || model.Programs.Availability == "enrollment_required" || model.Programs.Availability == "unavailable_for_model" {
			continue
		}
		if blue {
			c.blue = append(c.blue, id)
		}
		info := &registry.ModelInfo{ID: id, Object: "model", OwnedBy: "openai", Type: "codex",
			DisplayName: model.Name, ContextLength: model.Context, SupportedInputModalities: model.Input}
		for _, level := range model.Efforts {
			if level.Effort != "" {
				if info.Thinking == nil {
					info.Thinking = &registry.ThinkingSupport{}
				}
				info.Thinking.Levels = append(info.Thinking.Levels, level.Effort)
			}
		}
		c.models = append(c.models, info)
	}
	slices.Sort(c.blue)
	return c, nil
}
