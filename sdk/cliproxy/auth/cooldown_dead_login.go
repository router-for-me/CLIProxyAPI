package auth

// A credential whose login is dead cannot serve requests until someone signs in again. It must not
// hide the reset time of the credentials that are only cooling down: clients resume on the cooldown
// error's reset, not on a bare auth_unavailable.

// hasDeadLogin covers both the terminal unauthorized state and the earlier phase in which a refresh
// token rejected with invalid_grant is still being retried.
func hasDeadLogin(auth *Auth) bool {
	if hasUnauthorizedAuthFailure(auth) {
		return true
	}
	return auth != nil && auth.Unavailable && auth.Status == StatusError && isInvalidGrantResultError(auth.LastError)
}

// withoutDeadLogins drops dead logins that are not cooling down themselves.
func withoutDeadLogins(auths []*Auth, cooling func(*Auth) bool) []*Auth {
	kept := make([]*Auth, 0, len(auths))
	for _, candidate := range auths {
		if hasDeadLogin(candidate) && !cooling(candidate) {
			continue
		}
		kept = append(kept, candidate)
	}
	return kept
}

// withoutDeadLoginEntries narrows predicate the same way for scheduler entries.
func withoutDeadLoginEntries(predicate func(*scheduledAuth) bool) func(*scheduledAuth) bool {
	return func(entry *scheduledAuth) bool {
		if predicate != nil && !predicate(entry) {
			return false
		}
		return entry == nil || entry.state == scheduledStateCooldown || !hasDeadLogin(entry.auth)
	}
}
