package auth

import (
	"strings"
	"time"
)

// MetadataKeyLoginAt is the credential metadata key holding the RFC 3339 UTC time at which the login that produced the credential completed. Credentials created before the key existed do not carry it.
const MetadataKeyLoginAt = "logged_in_at"

// AuthLoginTime returns the login time recorded in the credential metadata and whether a valid one is present.
func AuthLoginTime(auth *Auth) (time.Time, bool) {
	if auth == nil {
		return time.Time{}, false
	}
	raw, ok := auth.Metadata[MetadataKeyLoginAt].(string)
	if !ok {
		return time.Time{}, false
	}
	parsed, errParse := time.Parse(time.RFC3339Nano, strings.TrimSpace(raw))
	if errParse != nil {
		return time.Time{}, false
	}
	return parsed, true
}

// accountGroupKey returns the quota identity shared by every login of one Claude account, or
// "" when auth forms its own group. Logins group on account_uuid within one organization,
// because one account can log into several organizations and each organization has its own
// quota. Other providers are never grouped.
func accountGroupKey(auth *Auth) string {
	if auth == nil || !strings.EqualFold(strings.TrimSpace(auth.Provider), "claude") {
		return ""
	}
	account, _ := auth.Metadata["account_uuid"].(string)
	account = strings.ToLower(strings.TrimSpace(account))
	if account == "" {
		return ""
	}
	organization, _ := auth.Metadata["organization_uuid"].(string)
	return "claude\x00" + account + "\x00" + strings.ToLower(strings.TrimSpace(organization))
}

// accountLoginBefore reports whether login a ranks before login b within an account group.
// Logins with a recorded login time rank first, earliest first; logins without one rank
// after them by auth ID, which is also the tie-break. The ID is used rather than CreatedAt
// because file-backed stores derive CreatedAt from the file modification time, which every
// token refresh rewrites, so it would reorder the group on each refresh.
func accountLoginBefore(a, b *Auth) bool {
	aTime, aOK := AuthLoginTime(a)
	bTime, bOK := AuthLoginTime(b)
	if aOK != bOK {
		return aOK
	}
	if aOK && !aTime.Equal(bTime) {
		return aTime.Before(bTime)
	}
	return a.ID < b.ID
}

// collapseAccountGroups keeps only the first login, in login order, of each account group in
// auths and preserves the order of the survivors, so a selection strategy sees an account as
// one candidate. auths must hold only eligible candidates: the first eligible login serves and
// the others stand by until it becomes unavailable. auths is returned unchanged when no two
// candidates share a group.
func collapseAccountGroups(auths []*Auth) []*Auth {
	if len(auths) < 2 {
		return auths
	}
	var leaders map[string]*Auth
	grouped := false
	for _, auth := range auths {
		key := accountGroupKey(auth)
		if key == "" {
			continue
		}
		if leaders == nil {
			leaders = make(map[string]*Auth)
		}
		current, seen := leaders[key]
		if !seen {
			leaders[key] = auth
			continue
		}
		grouped = true
		if accountLoginBefore(auth, current) {
			leaders[key] = auth
		}
	}
	if !grouped {
		return auths
	}
	collapsed := make([]*Auth, 0, len(leaders))
	for _, auth := range auths {
		if key := accountGroupKey(auth); key == "" || leaders[key] == auth {
			collapsed = append(collapsed, auth)
		}
	}
	return collapsed
}

// scheduledAccountLeaderPredicate narrows predicate so that, of the entries sharing an account
// group, only the first in login order that predicate accepts passes. Entries outside a group
// are judged by predicate alone. predicate is returned unchanged when no two accepted entries
// share a group.
func scheduledAccountLeaderPredicate(entries []*scheduledAuth, predicate func(*scheduledAuth) bool) func(*scheduledAuth) bool {
	var leaders map[string]*scheduledAuth
	grouped := false
	for _, entry := range entries {
		if entry == nil || entry.auth == nil || entry.meta == nil || entry.meta.accountGroup == "" {
			continue
		}
		if predicate != nil && !predicate(entry) {
			continue
		}
		if leaders == nil {
			leaders = make(map[string]*scheduledAuth)
		}
		current, seen := leaders[entry.meta.accountGroup]
		if !seen {
			leaders[entry.meta.accountGroup] = entry
			continue
		}
		grouped = true
		if accountLoginBefore(entry.auth, current.auth) {
			leaders[entry.meta.accountGroup] = entry
		}
	}
	if !grouped {
		return predicate
	}
	return func(entry *scheduledAuth) bool {
		if predicate != nil && !predicate(entry) {
			return false
		}
		if entry == nil || entry.meta == nil || entry.meta.accountGroup == "" {
			return true
		}
		return leaders[entry.meta.accountGroup] == entry
	}
}
