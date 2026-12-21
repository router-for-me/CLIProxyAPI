package copilot

import (
	"slices"
	"strings"
	"time"
)

// CatalogSnapshot is execution-only data carried in a trusted Home dispatch.
// Models retains the upstream order used by Fusion fallback.
type CatalogSnapshot struct {
	AuthID    string          `json:"auth_id"`
	BaseURL   string          `json:"base_url"`
	ExpiresAt time.Time       `json:"expires_at"`
	Models    []Model         `json:"models"`
	Fusion    *FusionSnapshot `json:"fusion,omitempty"`
}

// FusionSnapshot contains the effective account entitlements and their own expiry.
type FusionSnapshot struct {
	Tiers       []string            `json:"tiers"`
	AccountPlan string              `json:"account_plan,omitempty"`
	ExpiresAt   time.Time           `json:"expires_at"`
	Aliases     map[string][]string `json:"aliases,omitempty"` // Published names keyed by the upstream tier.
}

// FusionAliases returns the dispatched account's public aliases for a tier.
func (c *Catalog) FusionAliases(tier string) []string {
	if !c.HasTier(tier) {
		return nil
	}
	return slices.Clone(c.fusionAliases[tier])
}

// SnapshotForDispatch projects the full directory for an entitled Fusion tier,
// or the account's endpoint and reasoning defaults for one concrete model.
func (c *Catalog) SnapshotForDispatch(authID, base, model string, now time.Time) *CatalogSnapshot {
	c = c.Active(now)
	if c == nil || authID == "" || !TrustedAPI(base) {
		return nil
	}
	snapshot := &CatalogSnapshot{
		AuthID: authID, BaseURL: strings.TrimRight(base, "/"), ExpiresAt: c.ExpiresAt(),
	}
	if tier := ModelTier(model); tier != "" {
		if !c.HasTier(tier) {
			return nil
		}
		snapshot.Fusion = &FusionSnapshot{AccountPlan: c.accountPlan, ExpiresAt: c.autoExpiresAt}
		for _, fusion := range FusionModels {
			if c.HasTier(fusion.Tier) {
				snapshot.Fusion.Tiers = append(snapshot.Fusion.Tiers, fusion.Tier)
			}
		}
		snapshot.Models = make([]Model, 0, len(c.order))
		for _, id := range c.order {
			snapshot.Models = append(snapshot.Models, c.models[id].clone())
		}
		return snapshot
	}
	entry := c.models[strings.TrimPrefix(model, ModelPrefix)]
	if !entry.publicModel() || (entry.Endpoints == nil && entry.DefaultEffort == "") {
		return nil
	}
	// HomeRoute takes concrete model capabilities from the selected model_info.
	snapshot.Models = []Model{{ID: entry.ID, Endpoints: slices.Clone(entry.Endpoints), DefaultEffort: entry.DefaultEffort}}
	return snapshot
}

// Restore binds a Home snapshot to its dispatched credential, origin and route.
func (s *CatalogSnapshot) Restore(authID, base, model string, now time.Time) *Catalog {
	if s == nil || authID == "" || authID != s.AuthID || !TrustedAPI(base) ||
		strings.TrimRight(base, "/") != s.BaseURL || !now.Before(s.ExpiresAt) {
		return nil
	}
	tier := ModelTier(model)
	if s.Fusion == nil {
		if tier != "" || len(s.Models) != 1 {
			return nil
		}
		entry := s.Models[0]
		if entry.ID != strings.TrimPrefix(model, ModelPrefix) || !entry.publicModel() || (entry.Endpoints == nil && entry.DefaultEffort == "") {
			return nil
		}
	} else if tier == "" || !slices.Contains(s.Fusion.Tiers, tier) || !now.Before(s.Fusion.ExpiresAt) {
		return nil
	}
	models := make([]Model, 0, len(s.Models))
	for _, entry := range s.Models {
		models = append(models, entry.clone())
	}
	// Clock skew may shorten the effective lifetime. It must never extend it.
	fetchedAt := s.ExpiresAt.Add(-CatalogMaxAge)
	if fetchedAt.After(now) {
		fetchedAt = now
	}
	catalog := NewCatalog(models, fetchedAt)
	if s.Fusion != nil {
		for _, tier := range s.Fusion.Tiers {
			catalog.tiers |= tierMask(tier)
		}
		catalog.accountPlan = s.Fusion.AccountPlan
		catalog.autoExpiresAt = s.Fusion.ExpiresAt
		if aliases := s.Fusion.Aliases[tier]; len(aliases) != 0 {
			catalog.fusionAliases = map[string][]string{tier: slices.Clone(aliases)}
		}
	}
	return catalog
}

func (m Model) clone() Model {
	cloneBool := func(value *bool) *bool {
		if value == nil {
			return nil
		}
		cloned := *value
		return &cloned
	}
	m.Endpoints = slices.Clone(m.Endpoints)
	m.Picker = cloneBool(m.Picker)
	m.Billing.RestrictedTo = slices.Clone(m.Billing.RestrictedTo)
	supports := &m.Capabilities.Supports
	supports.Tools = cloneBool(supports.Tools)
	supports.Vision = cloneBool(supports.Vision)
	supports.Thinking = cloneBool(supports.Thinking)
	supports.Adaptive = slices.Clone(supports.Adaptive)
	supports.Reasoning = slices.Clone(supports.Reasoning)
	return m
}
