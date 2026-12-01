package auth

import (
	"strings"
	"time"

	"github.com/MoeForge/moego/ojson"
)

// antigravityTransientNotFoundLadder is the escalating model cooldown applied to
// consecutive generic Antigravity NOT_FOUND responses. The last step repeats.
var antigravityTransientNotFoundLadder = [...]time.Duration{
	time.Minute,
	5 * time.Minute,
	15 * time.Minute,
	30 * time.Minute,
	time.Hour,
}

// antigravityTransientNotFoundCooldown returns the cooldown for the next generic
// NOT_FOUND and advances level. level is reset by resetModelState on success.
func antigravityTransientNotFoundCooldown(level *int) time.Duration {
	idx := max(*level, 0)
	if idx >= len(antigravityTransientNotFoundLadder) {
		idx = len(antigravityTransientNotFoundLadder) - 1
	} else {
		*level = idx + 1
	}
	return antigravityTransientNotFoundLadder[idx]
}

// isAntigravityGenericNotFoundError reports whether err is the bare Google RPC
// NOT_FOUND ("Requested entity was not found.") that Antigravity sometimes
// returns for a model the credential can normally serve. Errors that name a
// model or carry a model_not_found code are not generic and return false.
func isAntigravityGenericNotFoundError(err *Error) bool {
	if err == nil || statusCodeFromResult(err) != 404 || isExplicitModelNotFoundError(err, "") {
		return false
	}
	body := unwrapGoogleRPCErrorObjectString(strings.TrimSpace(extractErrorBody(err)))
	if !ojson.Valid(body) {
		return false
	}
	for _, prefix := range []string{"error.", ""} {
		message := strings.Trim(strings.ToLower(strings.TrimSpace(ojson.Get(body, prefix+"message").String())), " .")
		if message != "requested entity was not found" {
			continue
		}
		status := strings.TrimSpace(ojson.Get(body, prefix+"status").String())
		return status == "" || strings.EqualFold(status, "NOT_FOUND")
	}
	return false
}

// isAntigravityTransientNotFound reports a generic NOT_FOUND for a model that the
// credential's fetched catalog lists. An unlisted model keeps the long cooldown.
func (m *Manager) isAntigravityTransientNotFound(auth *Auth, result Result, modelKey string) bool {
	if auth == nil || modelKey == "" || !isAntigravityProvider(auth.Provider) || !isAntigravityGenericNotFoundError(result.Error) {
		return false
	}
	return len(m.registryModelsForAuthAndModel(auth, auth.ID, modelKey)) > 0
}
