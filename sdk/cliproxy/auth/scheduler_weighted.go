package auth

// pickWeightedPoolLocked consumes the scheduler's ID-sorted, immutable ready
// snapshots without cloning the whole pool. Legacy and fast-path selections use
// the same selector-owned credits, including pending reservations.
// The scheduler mutex must be held while reading entries and selecting an auth.
func (s *authScheduler) pickWeightedPoolLocked(route string, priority int, transportClass string, entries []*scheduledAuth, predicate func(*scheduledAuth) bool, pinnedAuthID string, nonWebsocketOnly bool) (*Auth, error) {
	if s.weightedSelector == nil {
		return nil, &Error{Code: "auth_unavailable", Message: "weighted selector is not configured"}
	}
	eligible := func(entry *scheduledAuth) bool {
		if entry == nil || entry.auth == nil || entry.meta == nil || entry.meta.weight <= 0 {
			return false
		}
		if predicate != nil && !predicate(entry) {
			return false
		}
		if nonWebsocketOnly && entry.meta.websocketEnabled {
			return false
		}
		return true
	}
	var pinnedAuth *Auth
	var chargeID string
	if pinnedAuthID != "" {
		for _, entry := range entries {
			if eligible(entry) && entry.auth.ID == pinnedAuthID {
				pinnedAuth = entry.auth
				chargeID = pinnedAuth.ID
				break
			}
		}
		if pinnedAuth == nil {
			return nil, &Error{Code: "auth_unavailable", Message: "no auth available with positive weight"}
		}
	}
	collapsed := scheduledAccountLeaderPredicate(entries, eligible)
	pinnedGroup := accountGroupKey(pinnedAuth)
	auths := make([]*Auth, 0, len(entries))
	ids := make([]string, 0, len(entries))
	weights := make([]int64, 0, len(entries))
	for _, entry := range entries {
		if !collapsed(entry) {
			continue
		}
		auths = append(auths, entry.auth)
		ids = append(ids, entry.auth.ID)
		weights = append(weights, entry.meta.weight)
		if pinnedGroup != "" && entry.meta.accountGroup == pinnedGroup {
			chargeID = entry.auth.ID
		}
	}
	picked, reservation := s.weightedSelector.reservePoolScoped(route, priority, transportClass, auths, weights, ids, chargeID)
	if picked == nil {
		return nil, &Error{Code: "auth_unavailable", Message: "no auth available with positive weight"}
	}
	reservation.finish(true)
	if pinnedAuth != nil {
		return pinnedAuth, nil
	}
	return picked, nil
}
