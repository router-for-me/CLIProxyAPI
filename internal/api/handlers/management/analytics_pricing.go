package management

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/cpauk"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/cpauk/aggregate"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/cpauk/backend"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/cpauk/model"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

type analyticsPricingSnapshot struct {
	KiroUSDPerCredit *model.NanoUSD         `json:"kiro_usd_per_credit"`
	CurrencyUnit     string                 `json:"currency_unit"`
	Rounding         string                 `json:"rounding"`
	Rules            []analyticsPricingRule `json:"rules"`
	Overrides        []analyticsPricingRule `json:"overrides,omitempty"`
	Catalog          []analyticsPricingRule `json:"catalog,omitempty"`
	CatalogSource    string                 `json:"catalog_source,omitempty"`
	CatalogUpdatedAt *time.Time             `json:"catalog_updated_at"`
	CatalogExpiresAt *time.Time             `json:"catalog_expires_at"`
	Missing          []model.PricingMissing `json:"missing"`
	SyncState        string                 `json:"sync_state"`
	UpdatedAt        *time.Time             `json:"updated_at"`
	// ModelAliases is always present in responses. In a PUT, omitting it keeps
	// the stored aliases; an empty list removes them.
	ModelAliases *[]aggregate.ModelAlias `json:"model_aliases,omitempty"`
}

type analyticsPricingRule struct {
	RuleID                  string                                `json:"rule_id"`
	Match                   analyticsPricingMatch                 `json:"match"`
	InputPerMillion         *model.NanoUSD                        `json:"input_per_million_usd"`
	OutputPerMillion        *model.NanoUSD                        `json:"output_per_million_usd"`
	CacheReadMultiplier     string                                `json:"cache_read_multiplier,omitempty"`
	CacheCreationMultiplier string                                `json:"cache_creation_multiplier,omitempty"`
	ServiceTierPrices       map[string]aggregate.ServiceTierPrice `json:"service_tier_prices,omitempty"`
	Source                  string                                `json:"source"`
	UpdatedAt               *time.Time                            `json:"updated_at"`
}

type analyticsPricingMatch struct {
	Provider string `json:"provider,omitempty"`
	Model    string `json:"model,omitempty"`
	Alias    string `json:"alias,omitempty"`
}

type analyticsPricingProvider interface {
	PriceBook(context.Context) (aggregate.PriceBook, error)
	UpdatePriceBook(context.Context, aggregate.PriceBook) (aggregate.PriceBook, error)
}

type analyticsPricingSnapshotProvider interface {
	PricingSnapshot(context.Context) (backend.PricingSnapshot, error)
}

type analyticsPricingRefreshRequester interface {
	RequestPricingRefresh()
}

type analyticsPricingMissingProvider interface {
	PricingMissing(context.Context, model.Range) ([]model.PricingMissing, error)
}

type analyticsProviderCredentialsProvider interface {
	ProviderCredentials(context.Context) ([]model.ProviderCredential, error)
}

func (h *Handler) GetAnalyticsPricing(c *gin.Context) {
	service, err := h.analyticsServiceForRead()
	if err != nil {
		writeAnalyticsError(c, err)
		return
	}
	provider, ok := service.(analyticsPricingProvider)
	if !ok {
		setAnalyticsNoStore(c)
		c.JSON(http.StatusOK, analyticsPricingSnapshot{
			CurrencyUnit: "nano_usd", Rounding: "half_away_from_zero_once_per_event", KiroUSDPerCredit: func() *model.NanoUSD { rate := (aggregate.PriceBook{}).EffectiveKiroRate(); return &rate }(),
			Rules: []analyticsPricingRule{}, Missing: []model.PricingMissing{}, SyncState: "not_configured",
		})
		return
	}
	if requester, okRequester := service.(analyticsPricingRefreshRequester); okRequester && !isReadOnlyManagement(c) {
		requester.RequestPricingRefresh()
	}
	book, err := provider.PriceBook(c.Request.Context())
	if err != nil {
		writeAnalyticsError(c, classifyAnalyticsReadError(err))
		return
	}
	response := pricingSnapshot(book, "ready")
	if snapshots, okSnapshots := service.(analyticsPricingSnapshotProvider); okSnapshots {
		durable, errSnapshot := snapshots.PricingSnapshot(c.Request.Context())
		if errSnapshot != nil {
			writeAnalyticsError(c, classifyAnalyticsReadError(errSnapshot))
			return
		}
		response = pricingSnapshotFromDurable(durable, time.Now().UTC())
		if _, okRequester := service.(analyticsPricingRefreshRequester); okRequester && !isReadOnlyManagement(c) && response.SyncState != "ready" && !time.Now().UTC().Before(durable.Provenance.CatalogRetryAt) {
			// The request was deliberately queued above. Let CPAMC poll while
			// the background fetch is in flight instead of blocking this read.
			response.SyncState = "refreshing"
		}
	}
	if missingProvider, okMissing := service.(analyticsPricingMissingProvider); okMissing {
		now := time.Now().UTC()
		missing, errMissing := missingProvider.PricingMissing(c.Request.Context(), model.Range{Start: now.Add(-model.MaxQueryRangeDays * 24 * time.Hour), End: now, TimeZone: "UTC"})
		if errMissing != nil {
			writeAnalyticsError(c, classifyAnalyticsReadError(errMissing))
			return
		}
		response.Missing = missing
	}
	setAnalyticsNoStore(c)
	c.JSON(http.StatusOK, response)
}

func (h *Handler) PutAnalyticsPricing(c *gin.Context) {
	var request analyticsPricingSnapshot
	if err := decodeAnalyticsJSON(c, &request, model.MaxQueryBodyBytes); err != nil || len(request.Rules) > 10_000 {
		writeAnalyticsInvalid(c, err)
		return
	}
	if request.CurrencyUnit != "" && request.CurrencyUnit != "nano_usd" {
		writeAnalyticsInvalid(c, fmt.Errorf("unsupported currency_unit %q", request.CurrencyUnit))
		return
	}
	if request.Rounding != "" && request.Rounding != "half_away_from_zero_once_per_event" {
		writeAnalyticsInvalid(c, fmt.Errorf("unsupported rounding %q", request.Rounding))
		return
	}
	if request.KiroUSDPerCredit != nil && *request.KiroUSDPerCredit < 0 {
		writeAnalyticsInvalid(c, fmt.Errorf("negative credit rate"))
		return
	}
	book := aggregate.PriceBook{KiroUSDPerCredit: request.KiroUSDPerCredit, Rules: make([]aggregate.PricingRule, 0, len(request.Rules))}
	if request.ModelAliases != nil {
		if err := aggregate.ValidateModelAliases(*request.ModelAliases); err != nil {
			writeAnalyticsInvalid(c, err)
			return
		}
		book.ModelAliases = *request.ModelAliases
	}
	seenRuleIDs := make(map[string]struct{}, len(request.Rules))
	seenMatches := make(map[string]struct{}, len(request.Rules))
	for _, rule := range request.Rules {
		converted := aggregate.PricingRule{
			Provider: rule.Match.Provider, ID: rule.RuleID, Model: rule.Match.Model, Alias: rule.Match.Alias,
			InputPerMillion: rule.InputPerMillion, OutputPerMillion: rule.OutputPerMillion,
			CacheReadMultiplier: rule.CacheReadMultiplier, CacheCreationMultiplier: rule.CacheCreationMultiplier,
			ServiceTierPrices: rule.ServiceTierPrices,
			Source:            rule.Source,
		}
		if err := converted.Validate(); err != nil {
			writeAnalyticsInvalid(c, err)
			return
		}
		matchKey := converted.Provider + "\x00model\x00" + converted.Model
		if converted.Alias != "" {
			matchKey = converted.Provider + "\x00alias\x00" + converted.Alias
		}
		if _, duplicate := seenRuleIDs[converted.ID]; duplicate {
			writeAnalyticsInvalid(c, fmt.Errorf("duplicate pricing rule ID"))
			return
		}
		if _, duplicate := seenMatches[matchKey]; duplicate {
			writeAnalyticsInvalid(c, fmt.Errorf("duplicate pricing match"))
			return
		}
		seenRuleIDs[converted.ID] = struct{}{}
		seenMatches[matchKey] = struct{}{}
		book.Rules = append(book.Rules, converted)
	}
	service, err := h.analyticsServiceForRead()
	if err != nil {
		writeAnalyticsError(c, err)
		return
	}
	provider, ok := service.(analyticsPricingProvider)
	if !ok {
		writeAnalyticsError(c, cpauk.ErrUnavailable)
		return
	}
	if request.ModelAliases == nil {
		current, errCurrent := provider.PriceBook(c.Request.Context())
		if errCurrent != nil {
			writeAnalyticsError(c, classifyAnalyticsReadError(errCurrent))
			return
		}
		book.ModelAliases = current.ModelAliases
	}
	result, err := provider.UpdatePriceBook(c.Request.Context(), book)
	if err != nil {
		writeAnalyticsError(c, classifyAnalyticsReadError(err))
		return
	}
	response := pricingSnapshot(result, "ready")
	if snapshots, okSnapshots := service.(analyticsPricingSnapshotProvider); okSnapshots {
		if durable, errSnapshot := snapshots.PricingSnapshot(c.Request.Context()); errSnapshot == nil {
			response = pricingSnapshotFromDurable(durable, time.Now().UTC())
		}
	}
	setAnalyticsNoStore(c)
	c.JSON(http.StatusOK, response)
}

func pricingSnapshot(book aggregate.PriceBook, syncState string) analyticsPricingSnapshot {
	rate := book.EffectiveKiroRate()
	aliases := append([]aggregate.ModelAlias{}, book.ModelAliases...)
	snapshot := analyticsPricingSnapshot{
		ModelAliases:     &aliases,
		KiroUSDPerCredit: &rate,
		CurrencyUnit:     "nano_usd", Rounding: "half_away_from_zero_once_per_event",
		Rules: make([]analyticsPricingRule, 0, len(book.Rules)), Missing: []model.PricingMissing{}, SyncState: syncState,
	}
	for _, rule := range book.Rules {
		converted := analyticsPricingRule{
			RuleID: rule.ID, Match: analyticsPricingMatch{Provider: rule.Provider, Model: rule.Model, Alias: rule.Alias},
			InputPerMillion: rule.InputPerMillion, OutputPerMillion: rule.OutputPerMillion,
			CacheReadMultiplier: rule.CacheReadMultiplier, CacheCreationMultiplier: rule.CacheCreationMultiplier,
			ServiceTierPrices: rule.ServiceTierPrices,
			Source:            rule.Source,
		}
		if rule.Catalog {
			snapshot.Catalog = append(snapshot.Catalog, converted)
		} else {
			snapshot.Overrides = append(snapshot.Overrides, converted)
		}
	}
	snapshot.Rules = effectivePricingRules(book.Rules)
	return snapshot
}

func pricingSnapshotFromDurable(durable backend.PricingSnapshot, now time.Time) analyticsPricingSnapshot {
	state := "stale"
	if durable.Provenance.CatalogSyncedAt.IsZero() {
		state = "not_configured"
		if durable.Provenance.CatalogLastError != "" {
			state = "unavailable"
		}
	} else if now.Before(durable.Provenance.CatalogExpiresAt) {
		state = "ready"
	}
	response := pricingSnapshot(durable.Book(), state)
	if !durable.Provenance.SyncedAt.IsZero() {
		updatedAt := durable.Provenance.SyncedAt.UTC()
		response.UpdatedAt = &updatedAt
	}
	if durable.Provenance.CatalogSource != "" {
		response.CatalogSource = durable.Provenance.CatalogSource
	}
	if !durable.Provenance.CatalogSyncedAt.IsZero() {
		updatedAt := durable.Provenance.CatalogSyncedAt.UTC()
		response.CatalogUpdatedAt = &updatedAt
	}
	if !durable.Provenance.CatalogExpiresAt.IsZero() {
		expiresAt := durable.Provenance.CatalogExpiresAt.UTC()
		response.CatalogExpiresAt = &expiresAt
	}
	updatedByID := make(map[string]*time.Time, len(durable.Rules))
	for index := range response.Catalog {
		response.Catalog[index].UpdatedAt = response.CatalogUpdatedAt
		updatedByID[response.Catalog[index].RuleID] = response.CatalogUpdatedAt
	}
	for index := range response.Overrides {
		response.Overrides[index].UpdatedAt = response.UpdatedAt
		updatedByID[response.Overrides[index].RuleID] = response.UpdatedAt
	}
	for index := range response.Rules {
		response.Rules[index].UpdatedAt = updatedByID[response.Rules[index].RuleID]
	}
	return response
}

func effectivePricingRules(rules []aggregate.PricingRule) []analyticsPricingRule {
	manual := make([]aggregate.PricingRule, 0)
	catalog := make([]aggregate.PricingRule, 0)
	for _, rule := range rules {
		if rule.Catalog {
			catalog = append(catalog, rule)
		} else {
			manual = append(manual, rule)
		}
	}
	result := make([]analyticsPricingRule, 0, len(rules))
	for _, rule := range manual {
		result = append(result, analyticsPricingRule{RuleID: rule.ID, Match: analyticsPricingMatch{Provider: rule.Provider, Model: rule.Model, Alias: rule.Alias}, InputPerMillion: rule.InputPerMillion, OutputPerMillion: rule.OutputPerMillion, CacheReadMultiplier: rule.CacheReadMultiplier, CacheCreationMultiplier: rule.CacheCreationMultiplier, ServiceTierPrices: rule.ServiceTierPrices, Source: rule.Source})
	}
	for _, rule := range catalog {
		shadowed := false
		for _, override := range manual {
			if override.Provider != "" && override.Provider != rule.Provider {
				continue
			}
			if override.Model != "" && override.Model == rule.Model {
				shadowed = true
				break
			}
		}
		if !shadowed {
			result = append(result, analyticsPricingRule{RuleID: rule.ID, Match: analyticsPricingMatch{Provider: rule.Provider, Model: rule.Model, Alias: rule.Alias}, InputPerMillion: rule.InputPerMillion, OutputPerMillion: rule.OutputPerMillion, CacheReadMultiplier: rule.CacheReadMultiplier, CacheCreationMultiplier: rule.CacheCreationMultiplier, ServiceTierPrices: rule.ServiceTierPrices, Source: rule.Source})
		}
	}
	return result
}

// The all-history range is fixed, not "until now", so its resume checkpoint
// key stays the same across requests. Nanosecond timestamps end in 2262.
var (
	allHistoryStart = time.Unix(0, 0).UTC()
	allHistoryEnd   = time.Date(2200, 1, 1, 0, 0, 0, 0, time.UTC)
)

// PostAnalyticsReprice starts the resumable pricing maintenance operation.
// Range bounds are normalized here so a resumed job has stable selection
// semantics even if the named range would resolve differently later.
func (h *Handler) PostAnalyticsReprice(c *gin.Context) {
	var request struct {
		Range    *model.RangeRequest `json:"range,omitempty"`
		Start    time.Time           `json:"start,omitempty"`
		End      time.Time           `json:"end,omitempty"`
		TimeZone string              `json:"time_zone,omitempty"`
		DryRun   bool                `json:"dry_run"`
		Resume   bool                `json:"resume"`
		// AllHistory reprocesses every stored event and retained rollup,
		// beyond the analytics query range limit, ignoring range/start/end.
		AllHistory bool `json:"all_history"`
	}
	if err := decodeAnalyticsJSON(c, &request, model.MaxQueryBodyBytes); err != nil {
		writeAnalyticsInvalid(c, err)
		return
	}
	if request.AllHistory {
		timeZone := request.TimeZone
		if timeZone == "" {
			timeZone = "UTC"
		}
		if _, err := time.LoadLocation(timeZone); err != nil {
			writeAnalyticsInvalid(c, fmt.Errorf("invalid IANA range time zone %q", timeZone))
			return
		}
		h.startAnalyticsJob(c, "reprice", map[string]any{
			"range": model.Range{Start: allHistoryStart, End: allHistoryEnd, TimeZone: timeZone}, "online": true,
			"dry_run": request.DryRun, "resume": request.Resume,
		})
		return
	}
	query := model.Query{SchemaVersion: model.QuerySchemaVersionV2, Operation: model.OperationSummary,
		Range: request.Range, Start: request.Start, End: request.End, TimeZone: request.TimeZone}
	if query.Range != nil {
		if err := resolveAnalyticsRange(&query, time.Now().UTC()); err != nil {
			writeAnalyticsInvalid(c, err)
			return
		}
	}
	if err := query.Validate(); err != nil {
		writeAnalyticsInvalid(c, err)
		return
	}
	h.startAnalyticsJob(c, "reprice", map[string]any{
		"range": model.Range{Start: query.Start.UTC(), End: query.End.UTC(), TimeZone: query.TimeZone}, "online": true,
		"dry_run": request.DryRun, "resume": request.Resume,
	})
}

type analyticsProviderStatus struct {
	Provider             string                     `json:"provider"`
	Credentials          int                        `json:"credentials"`
	CredentialRows       []model.ProviderCredential `json:"credential_rows,omitempty"`
	AvailableCredentials int                        `json:"available_credentials"`
	Unavailable          int                        `json:"unavailable_credentials"`
	LastObservedAt       *time.Time                 `json:"last_observed_at,omitempty"`
}

type analyticsQuotaStatus struct {
	Provider          string                     `json:"provider"`
	Credentials       int                        `json:"credentials"`
	QuotaExceeded     int                        `json:"quota_exceeded"`
	NextResetAt       *time.Time                 `json:"next_reset_at"`
	LastObservedAt    *time.Time                 `json:"last_observed_at,omitempty"`
	ObservationScoped bool                       `json:"observation_scoped"`
	CredentialRows    []model.ProviderCredential `json:"credential_rows,omitempty"`
}

func providerCredentialFromSnapshot(snapshot backend.ProviderQuotaSnapshot) model.ProviderCredential {
	status := "unavailable"
	if snapshot.Available {
		status = "available"
	} else if snapshot.Disabled {
		status = "disabled"
	} else if snapshot.QuotaExceeded {
		status = "quota_exceeded"
	}
	credential := model.ProviderCredential{CredentialID: snapshot.CredentialID, Provider: snapshot.Provider, Status: status, ObservedAt: snapshot.ObservedAt}
	if snapshot.NextResetAt != nil {
		credential.Quota = &model.ProviderQuota{ResetsAt: snapshot.NextResetAt}
	}
	return credential
}

func (h *Handler) analyticsProviderRows(ctx context.Context, service cpauk.Service) ([]model.ProviderCredential, bool, error) {
	provider, ok := service.(analyticsProviderCredentialsProvider)
	if !ok {
		return nil, false, nil
	}
	rows, err := provider.ProviderCredentials(ctx)
	if err != nil {
		return nil, true, err
	}
	identityProvider, canHash := service.(analyticsProviderQuotaStore)
	h.mu.Lock()
	manager := h.authManager
	h.mu.Unlock()
	if manager == nil || !canHash {
		return rows, true, nil
	}
	byIdentity := make(map[string]model.ProviderCredential, len(rows))
	for _, row := range rows {
		byIdentity[row.Provider+"\x00"+row.CredentialID] = row
	}
	probeCredentials := make(map[string]*coreauth.Auth)
	for _, credential := range manager.List() {
		if credential == nil {
			continue
		}
		credentialID, errID := identityProvider.CredentialID(credential.Provider, credential.Index, credential.ID)
		if errID != nil {
			return nil, true, errID
		}
		if credentialID == nil {
			continue
		}
		providerName := strings.ToLower(strings.TrimSpace(credential.Provider))
		if providerName == "" {
			providerName = "unknown"
		}
		key := providerName + "\x00" + *credentialID
		row := byIdentity[key]
		row.CredentialID, row.Provider, row.AuthType = *credentialID, providerName, credential.AuthKind()
		row.DisplayName = credentialDisplayName(credential)
		row.Status = string(credential.Status)
		switch {
		case credential.Disabled:
			row.Status = "disabled"
		case credential.Quota.Exceeded:
			row.Status = "quota_exceeded"
		case credential.Unavailable:
			row.Status = "unavailable"
		}
		if requests := credential.Success + credential.Failed; requests > row.Requests {
			row.Requests = requests
		}
		if credential.Failed > row.Failed {
			row.Failed = credential.Failed
		}
		if credential.LastError != nil && strings.TrimSpace(credential.LastError.Code) != "" {
			errorClass := strings.TrimSpace(credential.LastError.Code)
			if len(errorClass) > model.MaxStoredStringBytes {
				errorClass = errorClass[:model.MaxStoredStringBytes]
			}
			row.LastErrorClass = &errorClass
			if !credential.UpdatedAt.IsZero() {
				lastErrorAt := credential.UpdatedAt.UTC()
				row.LastErrorAt = &lastErrorAt
			}
		}
		observedAt := credential.Quota.ObservedAt.UTC()
		if observedAt.IsZero() {
			observedAt = credential.UpdatedAt.UTC()
		}
		if observedAt.After(row.ObservedAt) {
			row.ObservedAt = observedAt
		}
		row.Quota = observedProviderQuota(credential.Quota.Signals, credential.Quota.NextRecoverAt, row.Quota)
		byIdentity[key] = row
		if strings.TrimSpace(authAttribute(credential, "usage_probe")) != "" {
			probeCredentials[key] = credential
		}
	}
	h.applyUsageProbes(ctx, probeCredentials, byIdentity)
	rows = rows[:0]
	for _, row := range byIdentity {
		rows = append(rows, row)
	}
	slices.SortFunc(rows, func(left, right model.ProviderCredential) int {
		if order := strings.Compare(left.Provider, right.Provider); order != 0 {
			return order
		}
		return strings.Compare(left.CredentialID, right.CredentialID)
	})
	return rows, true, nil
}

func observedProviderQuota(signals map[string]string, nextRecoverAt time.Time, existing *model.ProviderQuota) *model.ProviderQuota {
	var quota model.ProviderQuota
	if existing != nil {
		quota = *existing
	}
	if !nextRecoverAt.IsZero() {
		reset := nextRecoverAt.UTC()
		quota.ResetsAt = &reset
	}
	var limit, remaining *int64
	for name, raw := range signals {
		value, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
		if err != nil || value < 0 {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(name)) {
		case "x-ratelimit-limit-requests":
			parsed := value
			limit = &parsed
		case "x-ratelimit-remaining-requests":
			parsed := value
			remaining = &parsed
		}
	}
	if limit != nil {
		quota.Limit = limit
	}
	if remaining != nil {
		quota.Remaining = remaining
	}
	if limit != nil && remaining != nil {
		used := max(int64(0), *limit-*remaining)
		quota.Used = &used
	}
	if quota.Limit == nil && quota.Used == nil && quota.Remaining == nil && quota.ResetsAt == nil {
		return nil
	}
	return &quota
}

type analyticsProviderQuotaStore interface {
	CredentialID(provider, authIndex, authID string) (*string, error)
	ReplaceProviderQuotaSnapshots(context.Context, []backend.ProviderQuotaSnapshot) error
	ProviderQuotaSnapshots(context.Context) ([]backend.ProviderQuotaSnapshot, error)
}

func (h *Handler) providerQuotaSnapshots(ctx context.Context, service cpauk.Service) ([]backend.ProviderQuotaSnapshot, bool, error) {
	provider, ok := service.(analyticsProviderQuotaStore)
	if !ok {
		return nil, false, nil
	}
	h.mu.Lock()
	manager := h.authManager
	h.mu.Unlock()
	if manager != nil {
		now := time.Now().UTC()
		byIdentity := make(map[string]backend.ProviderQuotaSnapshot)
		for _, credential := range manager.List() {
			if credential == nil {
				continue
			}
			credentialID, err := provider.CredentialID(credential.Provider, credential.Index, credential.ID)
			if err != nil {
				return nil, true, err
			}
			if credentialID == nil {
				continue
			}
			providerName := strings.ToLower(strings.TrimSpace(credential.Provider))
			if providerName == "" {
				providerName = "unknown"
			}
			var nextResetAt *time.Time
			if !credential.Quota.NextRecoverAt.IsZero() {
				value := credential.Quota.NextRecoverAt.UTC()
				nextResetAt = &value
			}
			observedAt := credential.UpdatedAt.UTC()
			if observedAt.IsZero() {
				observedAt = now
			}
			snapshot := backend.ProviderQuotaSnapshot{
				Provider: providerName, CredentialID: *credentialID,
				Available: !credential.Disabled && !credential.Unavailable && !credential.Quota.Exceeded,
				Disabled:  credential.Disabled, QuotaExceeded: credential.Quota.Exceeded,
				NextResetAt: nextResetAt, ObservedAt: observedAt,
			}
			identity := snapshot.Provider + "\x00" + snapshot.CredentialID
			if previous, duplicate := byIdentity[identity]; duplicate {
				snapshot.Available = snapshot.Available && previous.Available
				snapshot.Disabled = snapshot.Disabled || previous.Disabled
				snapshot.QuotaExceeded = snapshot.QuotaExceeded || previous.QuotaExceeded
				if previous.NextResetAt != nil && (snapshot.NextResetAt == nil || previous.NextResetAt.Before(*snapshot.NextResetAt)) {
					snapshot.NextResetAt = previous.NextResetAt
				}
				if previous.ObservedAt.After(snapshot.ObservedAt) {
					snapshot.ObservedAt = previous.ObservedAt
				}
			}
			byIdentity[identity] = snapshot
		}
		snapshots := make([]backend.ProviderQuotaSnapshot, 0, len(byIdentity))
		for _, snapshot := range byIdentity {
			snapshots = append(snapshots, snapshot)
		}
		if err := provider.ReplaceProviderQuotaSnapshots(ctx, snapshots); err != nil {
			return nil, true, err
		}
	}
	snapshots, err := provider.ProviderQuotaSnapshots(ctx)
	return snapshots, true, err
}

func (h *Handler) GetAnalyticsProviders(c *gin.Context) {
	service, err := h.analyticsServiceForRead()
	if err != nil {
		writeAnalyticsError(c, err)
		return
	}
	if snapshots, durable, errSnapshots := h.providerQuotaSnapshots(c.Request.Context(), service); durable {
		if errSnapshots != nil {
			writeAnalyticsError(c, classifyAnalyticsReadError(errSnapshots))
			return
		}
		providerRows, hasProviderRows, errRows := h.analyticsProviderRows(c.Request.Context(), service)
		if errRows != nil {
			writeAnalyticsError(c, classifyAnalyticsReadError(errRows))
			return
		}
		byProvider := map[string]*analyticsProviderStatus{}
		for _, snapshot := range snapshots {
			entry := byProvider[snapshot.Provider]
			if entry == nil {
				entry = &analyticsProviderStatus{Provider: snapshot.Provider}
				byProvider[snapshot.Provider] = entry
			}
			entry.Credentials++
			if !hasProviderRows {
				entry.CredentialRows = append(entry.CredentialRows, providerCredentialFromSnapshot(snapshot))
			}
			if snapshot.Available {
				entry.AvailableCredentials++
			} else {
				entry.Unavailable++
			}
			if entry.LastObservedAt == nil || snapshot.ObservedAt.After(*entry.LastObservedAt) {
				observed := snapshot.ObservedAt
				entry.LastObservedAt = &observed
			}
		}
		if hasProviderRows {
			for _, row := range providerRows {
				entry := byProvider[row.Provider]
				if entry == nil {
					entry = &analyticsProviderStatus{Provider: row.Provider}
					byProvider[row.Provider] = entry
				}
				entry.CredentialRows = append(entry.CredentialRows, row)
			}
			for _, entry := range byProvider {
				entry.Credentials = len(entry.CredentialRows)
				entry.AvailableCredentials, entry.Unavailable = 0, 0
				entry.LastObservedAt = nil
				for _, row := range entry.CredentialRows {
					if providerCredentialUnavailable(row.Status) {
						entry.Unavailable++
					} else {
						entry.AvailableCredentials++
					}
					if entry.LastObservedAt == nil || row.ObservedAt.After(*entry.LastObservedAt) {
						observed := row.ObservedAt
						entry.LastObservedAt = &observed
					}
				}
			}
		}
		providers := make([]analyticsProviderStatus, 0, len(byProvider))
		for _, entry := range byProvider {
			providers = append(providers, *entry)
		}
		slices.SortFunc(providers, func(a, b analyticsProviderStatus) int { return strings.Compare(a.Provider, b.Provider) })
		setAnalyticsNoStore(c)
		c.JSON(http.StatusOK, gin.H{"providers": providers, "storage_scope": "instance", "durable": true})
		return
	}
	h.mu.Lock()
	manager := h.authManager
	h.mu.Unlock()
	byProvider := map[string]*analyticsProviderStatus{}
	if manager != nil {
		for _, credential := range manager.List() {
			if credential == nil {
				continue
			}
			name := strings.ToLower(strings.TrimSpace(credential.Provider))
			if name == "" {
				name = "unknown"
			}
			entry := byProvider[name]
			if entry == nil {
				entry = &analyticsProviderStatus{Provider: name}
				byProvider[name] = entry
			}
			entry.Credentials++
			if credential.Disabled || credential.Unavailable || credential.Quota.Exceeded {
				entry.Unavailable++
			} else {
				entry.AvailableCredentials++
			}
		}
	}
	providers := make([]analyticsProviderStatus, 0, len(byProvider))
	for _, entry := range byProvider {
		providers = append(providers, *entry)
	}
	slices.SortFunc(providers, func(a, b analyticsProviderStatus) int { return strings.Compare(a.Provider, b.Provider) })
	setAnalyticsNoStore(c)
	c.JSON(http.StatusOK, gin.H{"providers": providers, "storage_scope": "instance"})
}

func (h *Handler) GetAnalyticsQuotas(c *gin.Context) {
	service, err := h.analyticsServiceForRead()
	if err != nil {
		writeAnalyticsError(c, err)
		return
	}
	if snapshots, durable, errSnapshots := h.providerQuotaSnapshots(c.Request.Context(), service); durable {
		if errSnapshots != nil {
			writeAnalyticsError(c, classifyAnalyticsReadError(errSnapshots))
			return
		}
		providerRows, hasProviderRows, errRows := h.analyticsProviderRows(c.Request.Context(), service)
		if errRows != nil {
			writeAnalyticsError(c, classifyAnalyticsReadError(errRows))
			return
		}
		byProvider := map[string]*analyticsQuotaStatus{}
		for _, snapshot := range snapshots {
			entry := byProvider[snapshot.Provider]
			if entry == nil {
				entry = &analyticsQuotaStatus{Provider: snapshot.Provider, ObservationScoped: true}
				byProvider[snapshot.Provider] = entry
			}
			entry.Credentials++
			if !hasProviderRows {
				entry.CredentialRows = append(entry.CredentialRows, providerCredentialFromSnapshot(snapshot))
			}
			if snapshot.QuotaExceeded {
				entry.QuotaExceeded++
			}
			if snapshot.NextResetAt != nil && (entry.NextResetAt == nil || snapshot.NextResetAt.Before(*entry.NextResetAt)) {
				next := *snapshot.NextResetAt
				entry.NextResetAt = &next
			}
			if entry.LastObservedAt == nil || snapshot.ObservedAt.After(*entry.LastObservedAt) {
				observed := snapshot.ObservedAt
				entry.LastObservedAt = &observed
			}
		}
		if hasProviderRows {
			for _, row := range providerRows {
				entry := byProvider[row.Provider]
				if entry == nil {
					entry = &analyticsQuotaStatus{Provider: row.Provider, ObservationScoped: true}
					byProvider[row.Provider] = entry
				}
				entry.CredentialRows = append(entry.CredentialRows, row)
			}
			for _, entry := range byProvider {
				entry.Credentials, entry.QuotaExceeded = len(entry.CredentialRows), 0
				entry.NextResetAt, entry.LastObservedAt = nil, nil
				for _, row := range entry.CredentialRows {
					if row.Status == "quota_exceeded" {
						entry.QuotaExceeded++
					}
					if row.Quota != nil && row.Quota.ResetsAt != nil && (entry.NextResetAt == nil || row.Quota.ResetsAt.Before(*entry.NextResetAt)) {
						reset := *row.Quota.ResetsAt
						entry.NextResetAt = &reset
					}
					if entry.LastObservedAt == nil || row.ObservedAt.After(*entry.LastObservedAt) {
						observed := row.ObservedAt
						entry.LastObservedAt = &observed
					}
				}
			}
		}
		quotas := make([]analyticsQuotaStatus, 0, len(byProvider))
		for _, entry := range byProvider {
			quotas = append(quotas, *entry)
		}
		slices.SortFunc(quotas, func(a, b analyticsQuotaStatus) int { return strings.Compare(a.Provider, b.Provider) })
		setAnalyticsNoStore(c)
		c.JSON(http.StatusOK, gin.H{"quotas": quotas, "shared_enforcement": false, "durable": true})
		return
	}
	h.mu.Lock()
	manager := h.authManager
	h.mu.Unlock()
	byProvider := map[string]*analyticsQuotaStatus{}
	if manager != nil {
		for _, credential := range manager.List() {
			if credential == nil {
				continue
			}
			name := strings.ToLower(strings.TrimSpace(credential.Provider))
			if name == "" {
				name = "unknown"
			}
			entry := byProvider[name]
			if entry == nil {
				entry = &analyticsQuotaStatus{Provider: name, ObservationScoped: true}
				byProvider[name] = entry
			}
			entry.Credentials++
			if credential.Quota.Exceeded {
				entry.QuotaExceeded++
			}
			if !credential.Quota.NextRecoverAt.IsZero() && (entry.NextResetAt == nil || credential.Quota.NextRecoverAt.Before(*entry.NextResetAt)) {
				next := credential.Quota.NextRecoverAt.UTC()
				entry.NextResetAt = &next
			}
		}
	}
	quotas := make([]analyticsQuotaStatus, 0, len(byProvider))
	for _, entry := range byProvider {
		quotas = append(quotas, *entry)
	}
	slices.SortFunc(quotas, func(a, b analyticsQuotaStatus) int { return strings.Compare(a.Provider, b.Provider) })
	setAnalyticsNoStore(c)
	c.JSON(http.StatusOK, gin.H{"quotas": quotas, "shared_enforcement": false})
}

func providerCredentialUnavailable(status string) bool {
	switch status {
	case "disabled", "quota_exceeded", "unavailable", "error":
		return true
	default:
		return false
	}
}

func (h *Handler) GetAnalyticsKeys(c *gin.Context) {
	values := c.Request.URL.Query()
	if dimension := values.Get("dimension"); dimension != "" && dimension != "key" {
		writeAnalyticsInvalid(c, fmt.Errorf("keys catalog dimension must be key"))
		return
	}
	values.Set("dimension", "key")
	if values.Get("cursor") != "" {
		writeAnalyticsInvalid(c, fmt.Errorf("key catalog cursor must use X-Analytics-Cursor"))
		return
	}
	query, err := analyticsGETQuery(values, model.OperationDimensions)
	if err != nil {
		writeAnalyticsInvalid(c, err)
		return
	}
	query.Cursor = strings.TrimSpace(c.GetHeader("X-Analytics-Cursor"))
	if len(query.Cursor) > model.MaxCursorBytes {
		writeAnalyticsInvalid(c, fmt.Errorf("key catalog cursor exceeds its bounds"))
		return
	}
	h.executeAnalyticsCached(c, query, query, "keys", func(ctx context.Context, service cpauk.Service, query model.Query) (any, error) {
		provider, ok := service.(interface {
			KeyCatalog(context.Context, model.Query) (backend.KeyCatalogPage, error)
		})
		if !ok {
			return nil, cpauk.ErrUnavailable
		}
		page, err := provider.KeyCatalog(ctx, query)
		if err != nil {
			return nil, err
		}
		configured := map[string]apiKeyIdentityEntry{}
		h.mu.Lock()
		if h.cfg != nil {
			catalog, _ := buildAPIKeyIdentityCatalog(h.cfg.APIKeys, config.APIKeyID)
			for _, identity := range catalog {
				configured[identity.KeyID] = identity
			}
		}
		h.mu.Unlock()
		keys := page.Keys
		for index := range keys {
			identity, exists := configured[keys[index].KeyID]
			if !exists {
				continue
			}
			keys[index].Status = model.KeyStatusConfigured
			if identity.Status == "identity_conflict" {
				keys[index].Status = model.KeyStatusConflict
			}
			keys[index].ConfigIndexes = slices.Clone(identity.ConfigIndexes)
			keys[index].Label = identity.Label
		}
		return gin.H{"meta": page.Meta, "keys": keys}, nil
	})
}
