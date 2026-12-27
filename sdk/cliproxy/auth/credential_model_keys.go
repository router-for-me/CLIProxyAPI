package auth

import (
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
)

// CredentialModelID identifies execution state without changing the public or billing model.
func CredentialModelID(model string) string { return canonicalModelKey(model) }

func UsesPublishedCredentialModels(provider string) bool {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "copilot", "devin", "opencode":
		return true
	}
	return false
}

// PublishedModelPrefixes returns the published model namespaces owned by a provider.
func PublishedModelPrefixes(provider string) []string {
	normalized := strings.ToLower(strings.TrimSpace(provider))
	if !UsesPublishedCredentialModels(normalized) {
		return nil
	}
	if normalized == "opencode" {
		return []string{"opencode/", "opencode-go/"}
	}
	return []string{normalized + "/"}
}

func matchPublishedModelPrefix(prefixes []string, model string) (string, bool) {
	lower := strings.ToLower(model)
	for _, prefix := range prefixes {
		if strings.HasPrefix(lower, prefix) {
			return prefix, true
		}
	}
	return "", false
}

// PublishedModelCandidates returns the literal route first. Copilot only
// accepts a fallback to the base name for recognized thinking suffixes.
func PublishedModelCandidates(provider, requested string) (exact, fallback string) {
	exact = strings.TrimSpace(requested)
	parsed := thinking.ParseSuffix(exact)
	if parsed.HasSuffix && (!strings.EqualFold(strings.TrimSpace(provider), "copilot") || thinking.HasThinkingSuffix(exact)) {
		fallback = strings.TrimSpace(parsed.ModelName)
	}
	return exact, fallback
}

// PublishedExecutionModel gives a registered source suffix priority over
// the alias target's suffix and then the incoming request's suffix.
func PublishedExecutionModel(source, aliasSource, requested string) string {
	model := preserveRequestedModelSuffix(aliasSource, source)
	if model == "" {
		return ""
	}
	request := thinking.ParseSuffix(strings.TrimSpace(requested))
	if request.HasSuffix && !thinking.ParseSuffix(model).HasSuffix {
		model += "(" + request.RawSuffix + ")"
	}
	return model
}

// PublishedCredentialSource also recognizes the metadata ID used by older Copilot catalogs.
func PublishedCredentialSource(source, metadata string, legacyCopilot bool) string {
	return publishedSourceModelID(strings.TrimSpace(source), metadata, legacyCopilot)
}

// PublishedFeedbackModel accepts both bare source names reported by old nodes
// and provider-qualified names. The host supplies its per-credential catalog.
func PublishedFeedbackModel[T, R any](provider, model string, states map[string]*T, routes []*R, sourceFields func(*R) (string, string)) string {
	model = canonicalModelKey(model)
	prefixes := PublishedModelPrefixes(provider)
	if model == "" || len(prefixes) == 0 {
		return model
	}
	if _, qualified := matchPublishedModelPrefix(prefixes, model); qualified {
		return model
	}
	multiPrefix := len(prefixes) > 1
	var matched []string
	addMatched := func(id string) {
		if id == "" {
			return
		}
		for _, existing := range matched {
			if strings.EqualFold(existing, id) {
				return
			}
		}
		matched = append(matched, id)
	}
	isCopilot := strings.EqualFold(strings.TrimSpace(provider), "copilot")
	for _, route := range routes {
		if route == nil {
			continue
		}
		source, metadata := sourceFields(route)
		id := canonicalModelKey(PublishedCredentialSource(source, metadata, isCopilot))
		if id == "" {
			continue
		}
		if prefix, qualified := matchPublishedModelPrefix(prefixes, id); qualified {
			if strings.EqualFold(id[len(prefix):], model) {
				if !multiPrefix {
					return id
				}
				addMatched(id)
			}
			if multiPrefix {
				continue
			}
		}
		if source != "" && sameCanonicalModelKey(metadata, model) {
			if !multiPrefix {
				return id
			}
			addMatched(id)
		}
	}
	if len(matched) == 1 && !multiPrefix {
		return matched[0]
	}
	if multiPrefix {
		return model
	}
	return publishedFeedbackStateKey(prefixes, model, states)
}

func publishedFeedbackStateKey[T any](prefixes []string, model string, states map[string]*T) string {
	if len(prefixes) == 1 {
		if qualified := StoredCredentialModelKey(states, prefixes[0]+model); states[qualified] != nil {
			return qualified
		}
	}
	return model
}

// CredentialModelKeys describes one execution model and its historical storage keys.
type CredentialModelKeys struct {
	Canonical, Current, Legacy, RouteFallback string
}

// ResolveCredentialModelKeys selects the most recently observed state when both
// spellings exist. A route alias can only be a fallback on non-published routes.
func ResolveCredentialModelKeys[T any](provider, execution, route string, states map[string]*T, project func(*T) *ModelState) CredentialModelKeys {
	model := canonicalModelKey(execution)
	key := StoredCredentialModelKey(states, model)
	keys := CredentialModelKeys{Canonical: key, Current: key}
	prefixes := PublishedModelPrefixes(provider)
	prefix, qualified := matchPublishedModelPrefix(prefixes, model)
	if len(prefixes) == 0 || !qualified || len(model) <= len(prefix) {
		if requested := canonicalModelKey(route); requested != "" && !sameCanonicalModelKey(requested, model) {
			keys.RouteFallback = StoredCredentialModelKey(states, requested)
		}
		return keys
	}
	if len(prefixes) > 1 {
		return keys
	}
	keys.Legacy = StoredCredentialModelKey(states, model[len(prefix):])
	old, current := states[keys.Legacy], states[key]
	if old != nil && (current == nil || newerCredentialModelState(project(old), project(current))) {
		keys.Current = keys.Legacy
	}
	return keys
}

// A registered bare key may be an independent SDK route or a published alias
// for another source. Such a row is not a historical spelling of execution.
func resolveAuthModelKeys[T any](a *Auth, execution string, states map[string]*T, project func(*T) *ModelState) CredentialModelKeys {
	keys := ResolveCredentialModelKeys(a.Provider, execution, "", states, project)
	if manager := a.localModelManager; manager != nil && manager.usesPublishedModelRoutes(a) && keys.Legacy != "" && states[keys.Legacy] != nil {
		route := publishedModelRouteForAuth(registry.GetGlobalRegistry(), a, keys.Legacy)
		source := route.SourceModelID
		if route.ID != "" && source == "" {
			// Source-less Devin registrations still execute through the manager's
			// credential prefix and OAuth alias mapping, just like request selection.
			source = manager.selectionModelKeyForAuth(a, keys.Legacy)
		}
		if route.ID != "" && !sameCanonicalModelKey(source, execution) {
			keys.Legacy = ""
			keys.Current = keys.Canonical
		}
	}
	return keys
}

func newerCredentialModelState(old, current *ModelState) bool {
	a, b := old.LastObservedAt, current.LastObservedAt
	if a.IsZero() || b.IsZero() {
		a, b = old.UpdatedAt, current.UpdatedAt
		// Older reset-only records sometimes used the reset time as UpdatedAt.
		if old.LastObservedAt.IsZero() && a.Equal(old.QuotaResetAt) {
			a = time.Time{}
		}
		if current.LastObservedAt.IsZero() && b.Equal(current.QuotaResetAt) {
			b = time.Time{}
		}
	}
	// Reset is a watermark only for quota-derived failures. A model 403 can
	// predate a reset and still carry its original independent deadline.
	if !current.QuotaResetAt.IsZero() && !a.After(current.QuotaResetAt) && quotaOnlyModel(old) {
		return false
	}
	if !old.QuotaResetAt.IsZero() && !b.After(old.QuotaResetAt) && quotaOnlyModel(current) {
		return true
	}
	return a.After(b)
}

func quotaOnlyModel(s *ModelState) bool {
	return s.Quota.Reason != "cloudflare challenge" && (s.Quota.Exceeded || !s.Quota.NextRecoverAt.IsZero()) &&
		(s.LastError == nil || isQuotaCooldownResultError(s.LastError))
}

func StoredCredentialModelKey[T any](states map[string]*T, model string) string {
	if model == "" || states[model] != nil {
		return model
	}
	best := ""
	for key, state := range states {
		if state != nil && sameCanonicalModelKey(key, model) && (best == "" || key < best) {
			best = key
		}
	}
	if best != "" {
		return best
	}
	return model
}

func (k CredentialModelKeys) ResetKeys() []string {
	keys := []string{k.Canonical}
	if k.Legacy != "" {
		keys = append(keys, k.Legacy)
	}
	if k.RouteFallback != "" {
		keys = append(keys, k.RouteFallback)
	}
	return keys
}

// ConsolidateCredentialModelState moves the winning clock and its private cooldown layers together.
func ConsolidateCredentialModelState[T any](keys CredentialModelKeys, states map[string]*T, records []CooldownStateRecord, resetAt func(*T) *time.Time) ([]CooldownStateRecord, bool) {
	if keys.Legacy == "" || states[keys.Legacy] == nil {
		return records, false
	}
	if current, legacy := states[keys.Canonical], states[keys.Legacy]; current != nil && legacy != nil {
		// The winning execution and the latest explicit reset may live in different rows.
		watermark := laterTime(*resetAt(current), *resetAt(legacy))
		*resetAt(states[keys.Current]) = watermark
	}
	if keys.Current == keys.Legacy {
		states[keys.Canonical] = states[keys.Legacy]
	}
	delete(states, keys.Legacy)
	kept := records[:0]
	for _, record := range records {
		if sameCanonicalModelKey(record.Model, keys.Legacy) || sameCanonicalModelKey(record.Model, keys.Canonical) {
			if !sameCanonicalModelKey(record.Model, keys.Current) {
				continue
			}
			record.Model = keys.Canonical
		}
		kept = append(kept, record)
	}
	return kept, true
}

func identityModelState(state *ModelState) *ModelState { return state }
func modelQuotaResetAt(state *ModelState) *time.Time   { return &state.QuotaResetAt }
