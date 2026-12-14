package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/cpauk/aggregate"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/cpauk/model"
)

const (
	modelsDevURL          = "https://models.dev/api.json"
	modelsDevV2URL        = "https://models.dev/experimental/v2.0/api.json"
	maxModelsDevBodyBytes = 32 << 20
)

// RefreshPricing is demand driven. It never runs from Open or a timer. A
// successful catalog replaces only the remote table; management overrides are
// read and written independently and therefore survive every refresh.
func (s *SQLiteStore) RefreshPricing(ctx context.Context) (result PricingRefreshResult, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if s == nil {
		return PricingRefreshResult{State: "unavailable", Err: ErrClosed}, ErrClosed
	}
	now := s.nowPricing()
	book, provenance, err := s.PricingRules(ctx)
	if err != nil {
		return PricingRefreshResult{State: "unavailable", Err: err}, err
	}
	result = pricingRefreshResult(book, provenance, now)
	if !s.resultShouldRefresh(result, now) {
		return result, nil
	}

	s.pricingRefreshMu.Lock()
	if flight := s.pricingFlight; flight != nil {
		done := flight.done
		s.pricingRefreshMu.Unlock()
		select {
		case <-done:
			return flight.result, flight.result.Err
		case <-ctx.Done():
			return result, ctx.Err()
		}
	}
	// Re-check after acquiring the coalescing lock. Another caller may have
	// completed a successful update between the first read and this lock.
	now = s.nowPricing()
	book, provenance, err = s.PricingRules(ctx)
	if err != nil {
		s.pricingRefreshMu.Unlock()
		return PricingRefreshResult{State: "unavailable", Err: err}, err
	}
	result = pricingRefreshResult(book, provenance, now)
	if !s.resultShouldRefresh(result, now) {
		s.pricingRefreshMu.Unlock()
		return result, nil
	}
	flight := &pricingRefreshFlight{done: make(chan struct{})}
	s.pricingFlight = flight
	s.pricingRefreshMu.Unlock()

	defer func() {
		s.pricingRefreshMu.Lock()
		flight.result = result
		close(flight.done)
		s.pricingFlight = nil
		s.pricingRefreshMu.Unlock()
		err = result.Err
	}()

	catalog, fetchErr := s.pricingFetcher.Fetch(ctx)
	result.Attempted = true
	if fetchErr != nil {
		result.Err = s.recordPricingRefreshFailure(ctx, fetchErr)
		result.State = pricingState(book.Rules, provenance, now)
		return result, result.Err
	}
	if errValidate := validateFetchedCatalog(catalog.Rules, catalog.Digest); errValidate != nil {
		result.Err = s.recordPricingRefreshFailure(ctx, errValidate)
		result.State = pricingState(book.Rules, provenance, now)
		return result, result.Err
	}
	if errReplace := s.replacePricingCatalog(ctx, catalog, now); errReplace != nil {
		result.Err = errReplace
		result.State = pricingState(book.Rules, provenance, now)
		return result, result.Err
	}
	updated, updatedProvenance, loadErr := s.PricingRules(ctx)
	if loadErr != nil {
		result.Err = loadErr
		return result, result.Err
	}
	result.Snapshot = pricingSnapshot(updated, updatedProvenance)
	result.State = "fresh"
	return result, nil
}

func (s *SQLiteStore) nowPricing() time.Time {
	now := time.Now
	if s != nil && s.pricingNow != nil {
		now = s.pricingNow
	}
	return now().UTC()
}

func (s *SQLiteStore) resultShouldRefresh(result PricingRefreshResult, now time.Time) bool {
	if !result.Snapshot.Provenance.CatalogRetryAt.IsZero() && now.Before(result.Snapshot.Provenance.CatalogRetryAt) {
		return false
	}
	return result.State != "fresh" || result.Snapshot.Provenance.CatalogBindingsDigest != s.catalogBindingsDigest()
}

func (s *SQLiteStore) catalogBindingsDigest() string {
	s.mu.RLock()
	bindings := append([]CatalogBinding(nil), s.config.CatalogBindings...)
	s.mu.RUnlock()
	return catalogBindingsDigest(bindings)
}

func catalogBindingsDigest(bindings []CatalogBinding) string {
	canonical := normalizeCatalogBindings(bindings)
	encoded, _ := json.Marshal(canonical)
	digest := sha256.Sum256(encoded)
	return fmt.Sprintf("%x", digest[:])
}

func normalizeCatalogBindings(bindings []CatalogBinding) []CatalogBinding {
	canonical := make([]CatalogBinding, 0, len(bindings))
	seen := make(map[string]struct{}, len(bindings))
	for _, binding := range bindings {
		binding.Provider = strings.ToLower(strings.TrimSpace(binding.Provider))
		binding.Catalog = strings.ToLower(strings.TrimSpace(binding.Catalog))
		if binding.Provider == "" {
			continue
		}
		if _, exists := seen[binding.Provider]; exists {
			continue
		}
		seen[binding.Provider] = struct{}{}
		canonical = append(canonical, binding)
	}
	sort.Slice(canonical, func(i, j int) bool {
		if canonical[i].Provider != canonical[j].Provider {
			return canonical[i].Provider < canonical[j].Provider
		}
		return canonical[i].Catalog < canonical[j].Catalog
	})
	return canonical
}

func pricingRefreshResult(book aggregate.PriceBook, provenance PricingProvenance, now time.Time) PricingRefreshResult {
	return PricingRefreshResult{Snapshot: pricingSnapshot(book, provenance), State: pricingState(book.Rules, provenance, now)}
}

func pricingSnapshot(book aggregate.PriceBook, provenance PricingProvenance) PricingSnapshot {
	snapshot := PricingSnapshot{KiroUSDPerCredit: book.KiroUSDPerCredit, Rules: clonePricingRules(book.Rules), ModelAliases: append([]aggregate.ModelAlias(nil), book.ModelAliases...), Provenance: provenance}
	for _, rule := range book.Rules {
		if rule.Catalog {
			snapshot.Catalog = append(snapshot.Catalog, clonePricingRules([]aggregate.PricingRule{rule})[0])
		} else {
			snapshot.Overrides = append(snapshot.Overrides, clonePricingRules([]aggregate.PricingRule{rule})[0])
		}
	}
	return snapshot
}

func pricingState(rules []aggregate.PricingRule, provenance PricingProvenance, now time.Time) string {
	hasCatalog := !provenance.CatalogSyncedAt.IsZero()
	if hasCatalog {
		foundCatalog := false
		for _, rule := range rules {
			if rule.Catalog {
				foundCatalog = true
				break
			}
		}
		hasCatalog = foundCatalog
	}
	if hasCatalog && now.Before(provenance.CatalogExpiresAt) {
		return "fresh"
	}
	if hasCatalog {
		return "stale"
	}
	return "unavailable"
}

func validateFetchedCatalog(rules []aggregate.PricingRule, digest string) error {
	if len(rules) == 0 {
		return errors.New("models.dev returned an empty pricing catalog")
	}
	if !model.IsFullKeyID(digest) {
		return errors.New("models.dev returned an invalid catalog digest")
	}
	for index := range rules {
		rule := rules[index]
		if !rule.Catalog || (rule.Source != ModelsDevSource && rule.Source != "opendesign-public") || rule.Provider == "" {
			return fmt.Errorf("invalid pricing catalog rule %q", rule.ID)
		}
	}
	return validatePricingRules(rules)
}

func (s *SQLiteStore) recordPricingRefreshFailure(ctx context.Context, fetchErr error) error {
	now := s.nowPricing()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db == nil {
		return ErrClosed
	}
	provenance, err := loadPricingProvenance(ctx, s.db)
	if err != nil {
		return fetchErr
	}
	provenance.CatalogRetryAt = now.Add(PricingRetrySuppression)
	provenance.CatalogLastError = "fetch_failed"
	if provenance.Source == "" {
		provenance.Source = "management-api"
	}
	if provenance.SourceDigest == "" {
		digest := sha256.Sum256(nil)
		provenance.SourceDigest = fmt.Sprintf("%x", digest[:])
	}
	if provenance.SyncedAt.IsZero() {
		provenance.SyncedAt = now
	}
	tx, beginErr := s.db.BeginTx(ctx, nil)
	if beginErr != nil {
		return fetchErr
	}
	if writeErr := writePricingProvenance(ctx, tx, provenance); writeErr != nil {
		_ = tx.Rollback()
		return fetchErr
	}
	if commitErr := tx.Commit(); commitErr != nil {
		return fetchErr
	}
	return fetchErr
}

func (s *SQLiteStore) replacePricingCatalog(ctx context.Context, catalog PricingCatalog, now time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db == nil {
		return ErrClosed
	}
	manualBook, provenance, err := loadPricingRules(ctx, s.db)
	if err != nil {
		return err
	}
	manualCount := 0
	for _, rule := range manualBook.Rules {
		if !rule.Catalog {
			manualCount++
		}
	}
	if manualCount+len(catalog.Rules) > MaxPricingRules {
		return fmt.Errorf("pricing catalog exceeds %d rules", MaxPricingRules)
	}
	provenance.CatalogSource = ModelsDevSource
	provenance.CatalogDigest = catalog.Digest
	provenance.CatalogSyncedAt = now
	provenance.CatalogExpiresAt = now.Add(PricingCatalogTTL)
	provenance.CatalogRetryAt = time.Time{}
	provenance.CatalogLastError = ""
	provenance.CatalogBindingsDigest = catalog.BindingsDigest
	if provenance.CatalogBindingsDigest == "" {
		provenance.CatalogBindingsDigest = catalogBindingsDigest(s.config.CatalogBindings)
	}
	if provenance.Source == "" {
		provenance.Source = "management-api"
	}
	if provenance.SourceDigest == "" {
		bytes, marshalErr := json.Marshal(manualBook.Rules)
		if marshalErr != nil {
			return marshalErr
		}
		digest := sha256.Sum256(bytes)
		provenance.SourceDigest = fmt.Sprintf("%x", digest[:])
	}
	if provenance.SyncedAt.IsZero() {
		provenance.SyncedAt = now
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin pricing catalog update: %w", err)
	}
	if _, err = tx.ExecContext(ctx, "DELETE FROM pricing_catalog_rules"); err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("clear pricing catalog rules: %w", err)
	}
	if _, err = tx.ExecContext(ctx, "DELETE FROM pricing_catalog_providers"); err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("clear pricing catalog providers: %w", err)
	}
	for index := range catalog.Rules {
		if err := insertPricingRule(ctx, tx, catalog.Rules[index], true); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("insert pricing catalog rule %d: %w", index, err)
		}
	}
	for index := range catalog.Providers {
		provider := catalog.Providers[index]
		if _, err = tx.ExecContext(ctx, "INSERT INTO pricing_catalog_providers(id,name) VALUES (?,?)", provider.ID, provider.Name); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("insert pricing catalog provider %d: %w", index, err)
		}
	}
	if err := writePricingProvenance(ctx, tx, provenance); err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("record pricing catalog provenance: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit pricing catalog: %w", err)
	}
	// Publish the same catalog to the writer before releasing the store lock.
	// Previously ingested events retain their stored price until repricing.
	rules := make([]aggregate.PricingRule, 0, manualCount+len(catalog.Rules))
	for _, rule := range manualBook.Rules {
		if !rule.Catalog {
			rules = append(rules, rule)
		}
	}
	rules = append(rules, catalog.Rules...)
	s.config.PriceBook = aggregate.PriceBook{Rules: clonePricingRules(rules), KiroUSDPerCredit: manualBook.KiroUSDPerCredit, ModelAliases: append([]aggregate.ModelAlias(nil), manualBook.ModelAliases...)}
	return nil
}

type modelsDevFetcher struct {
	client   *http.Client
	store    *SQLiteStore
	bindings []CatalogBinding
}

func newModelsDevFetcher(client *http.Client) PricingFetcher {
	if client == nil {
		client = &http.Client{}
	}
	return modelsDevFetcher{client: client}
}

type modelsDevProvider struct {
	Name   string                    `json:"name"`
	Models map[string]modelsDevModel `json:"models"`
}

type modelsDevModel struct {
	ID           string        `json:"id"`
	Cost         modelsDevCost `json:"cost"`
	Experimental struct {
		Modes map[string]modelsDevMode `json:"modes"`
	} `json:"experimental"`
}

type modelsDevCost struct {
	Input      json.RawMessage `json:"input"`
	Output     json.RawMessage `json:"output"`
	CacheRead  json.RawMessage `json:"cache_read"`
	CacheWrite json.RawMessage `json:"cache_write"`
	Text       *struct {
		Input struct {
			Price json.RawMessage `json:"price"`
			Unit  string          `json:"unit"`
			Cache struct {
				Read     json.RawMessage `json:"read"`
				Write    json.RawMessage `json:"write"`
				Explicit struct {
					Write json.RawMessage `json:"write"`
				} `json:"explicit"`
			} `json:"cache"`
		} `json:"input"`
		Output struct {
			Price json.RawMessage `json:"price"`
			Unit  string          `json:"unit"`
		} `json:"output"`
	} `json:"text"`
	Multipliers []struct {
		When   map[string]json.RawMessage `json:"when"`
		Factor json.RawMessage            `json:"factor"`
	} `json:"multipliers"`
}

type modelsDevMode struct {
	ServiceTier string        `json:"service_tier"`
	Cost        modelsDevCost `json:"cost"`
	Body        struct {
		ServiceTier string `json:"service_tier"`
	} `json:"body"`
	Provider struct {
		Body struct {
			ServiceTier string `json:"service_tier"`
		} `json:"body"`
	} `json:"provider"`
}

func (f modelsDevFetcher) Fetch(ctx context.Context) (PricingCatalog, error) {
	providers, body, err := f.fetchProviders(ctx, modelsDevV2URL)
	if err != nil && ctx.Err() == nil {
		providers, body, err = f.fetchProviders(ctx, modelsDevURL)
	}
	if err != nil {
		return PricingCatalog{}, err
	}
	rules := make([]aggregate.PricingRule, 0)
	// OpenDesign publishes prices outside models.dev. Fetch it only when a
	// binding or provider credential requests this catalog; failures are soft.
	includeOpenDesign := false
	for _, binding := range append(append([]CatalogBinding(nil), f.bindings...), func() []CatalogBinding {
		if f.store != nil {
			f.store.mu.RLock()
			defer f.store.mu.RUnlock()
			return f.store.config.CatalogBindings
		}
		return nil
	}()...) {
		if strings.EqualFold(strings.TrimSpace(binding.Provider), "opendesign") {
			includeOpenDesign = true
			break
		}
	}
	if includeOpenDesign {
		if request, reqErr := http.NewRequestWithContext(ctx, http.MethodGet, "https://amr-api.open-design.ai/api/v1/public/model-prices", nil); reqErr == nil {
			if response, fetchErr := f.client.Do(request); fetchErr == nil {
				raw, readErr := io.ReadAll(io.LimitReader(response.Body, maxModelsDevBodyBytes))
				_ = response.Body.Close()
				if readErr == nil && response.StatusCode >= 200 && response.StatusCode < 300 {
					if extra, parseErr := openDesignPricingRules(raw); parseErr == nil {
						rules = append(rules, extra...)
					}
				}
			}
		}
	}
	providersList := make([]CatalogProvider, 0, len(providers))
	for providerID, provider := range providers {
		name := strings.TrimSpace(provider.Name)
		if name == "" {
			name = providerID
		}
		providersList = append(providersList, CatalogProvider{ID: providerID, Name: name})
	}
	sort.Slice(providersList, func(i, j int) bool { return providersList[i].ID < providersList[j].ID })
	bindings := append([]CatalogBinding(nil), f.bindings...)
	if f.store != nil {
		f.store.mu.RLock()
		bindings = append(bindings, f.store.config.CatalogBindings...)
		f.store.mu.RUnlock()
	}
	bindings = normalizeCatalogBindings(bindings)
	explicitCatalogProviders := make(map[string]struct{}, len(bindings))
	for _, binding := range bindings {
		if binding.Catalog != "" {
			explicitCatalogProviders[binding.Provider] = struct{}{}
		}
	}
	for _, mapping := range modelsDevProviderMappings {
		if _, overridden := explicitCatalogProviders[mapping.cpa]; overridden {
			continue
		}
		provider, ok := providers[mapping.modelsDev]
		if !ok {
			continue
		}
		for modelID, entry := range provider.Models {
			if entry.ID == "" {
				entry.ID = modelID
			}
			rule, err := modelsDevRule(mapping.cpa, entry)
			if err != nil {
				return PricingCatalog{}, err
			}
			rules = append(rules, rule)
		}
	}
	for _, binding := range bindings {
		providerID := binding.Provider
		catalogID := binding.Catalog
		if catalogID == "" {
			catalogID = strings.TrimPrefix(providerID, "openai-compatible-")
		}
		provider, ok := providers[catalogID]
		if !ok || providerID == "" {
			continue
		}
		for modelID, entry := range provider.Models {
			if entry.ID == "" {
				entry.ID = modelID
			}
			rule, err := modelsDevRule(providerID, entry)
			if err != nil {
				return PricingCatalog{}, err
			}
			rules = append(rules, rule)
		}
	}
	kiroRules, err := kiroBedrockFallbackRules(providers[bedrockModelsDevProvider], rules)
	if err != nil {
		return PricingCatalog{}, err
	}
	rules = append(rules, kiroRules...)
	antigravityRules, err := antigravityGoogleFallbackRules(providers[googleModelsDevProvider], rules)
	if err != nil {
		return PricingCatalog{}, err
	}
	rules = append(rules, antigravityRules...)
	sort.Slice(rules, func(i, j int) bool {
		if rules[i].Provider != rules[j].Provider {
			return rules[i].Provider < rules[j].Provider
		}
		return rules[i].Model < rules[j].Model
	})
	digestInput, err := json.Marshal(struct {
		Body     []byte
		Bindings []CatalogBinding
	}{Body: body, Bindings: bindings})
	if err != nil {
		return PricingCatalog{}, fmt.Errorf("encode models.dev catalog digest: %w", err)
	}
	digest := sha256.Sum256(digestInput)
	return PricingCatalog{Rules: rules, Digest: fmt.Sprintf("%x", digest[:]), Providers: providersList, BindingsDigest: catalogBindingsDigest(bindings)}, nil
}

func (f modelsDevFetcher) fetchProviders(ctx context.Context, url string) (map[string]modelsDevProvider, []byte, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, nil, err
	}
	request.Header.Set("Accept", "application/json")
	request.Header.Set("User-Agent", "CLIProxyAPI/models.dev-pricing")
	response, err := f.client.Do(request)
	if err != nil {
		return nil, nil, fmt.Errorf("fetch models.dev catalog: %w", err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		return nil, nil, fmt.Errorf("models.dev returned HTTP %d", response.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, maxModelsDevBodyBytes+1))
	if err != nil {
		return nil, nil, fmt.Errorf("read models.dev catalog: %w", err)
	}
	if len(body) > maxModelsDevBodyBytes {
		return nil, nil, fmt.Errorf("models.dev catalog exceeds %d bytes", maxModelsDevBodyBytes)
	}
	var providers map[string]modelsDevProvider
	if err := json.Unmarshal(body, &providers); err != nil {
		return nil, nil, fmt.Errorf("decode models.dev catalog: %w", err)
	}
	if len(providers) == 0 {
		return nil, nil, fmt.Errorf("models.dev returned an empty catalog")
	}
	return providers, body, nil
}

type modelsDevProviderMapping struct {
	cpa       string
	modelsDev string
}

// Provider mappings are deliberately explicit. Custom OpenAI-compatible
// providers are not guessed into a vendor catalog; Antigravity and Kiro only get
// the narrow fallbacks below.
var modelsDevProviderMappings = []modelsDevProviderMapping{
	{cpa: "openai", modelsDev: "openai"},
	{cpa: "codex", modelsDev: "openai"},
	{cpa: "claude", modelsDev: "anthropic"},
	{cpa: "anthropic", modelsDev: "anthropic"},
	{cpa: "gemini", modelsDev: "google"},
	{cpa: "gemini-cli", modelsDev: "google"},
	{cpa: "gemini-interactions", modelsDev: "google"},
	{cpa: "aistudio", modelsDev: "google"},
	{cpa: "vertex", modelsDev: "google-vertex"},
	{cpa: "xai", modelsDev: "xai"},
}

const bedrockModelsDevProvider = "amazon-bedrock"

var bedrockVersionSuffix = regexp.MustCompile(`-v\d+(?::\d+)?$`)

// kiroBedrockFallbackRules prices Kiro's Claude models with Amazon Bedrock
// rates when no other catalog rule covers the model. Bedrock IDs such as
// "global.anthropic.claude-sonnet-4-5-20250929-v1:0" become the CPA model ID
// "claude-sonnet-4-5-20250929"; global pricing wins over the bare regional ID.
func kiroBedrockFallbackRules(bedrock modelsDevProvider, existing []aggregate.PricingRule) ([]aggregate.PricingRule, error) {
	covered := make(map[string]struct{})
	for _, rule := range existing {
		if rule.Provider == "kiro" && rule.Model != "" {
			covered[rule.Model] = struct{}{}
		}
	}
	type candidate struct {
		entry  modelsDevModel
		global bool
	}
	candidates := make(map[string]candidate)
	for modelID, entry := range bedrock.Models {
		if entry.ID == "" {
			entry.ID = modelID
		}
		bedrockID := entry.ID
		global := strings.HasPrefix(bedrockID, "global.")
		bedrockID = strings.TrimPrefix(bedrockID, "global.")
		if !strings.HasPrefix(bedrockID, "anthropic.") {
			continue
		}
		cpaModel := bedrockVersionSuffix.ReplaceAllString(strings.TrimPrefix(bedrockID, "anthropic."), "")
		if _, ok := covered[cpaModel]; ok {
			continue
		}
		if current, ok := candidates[cpaModel]; ok && (current.global || !global) {
			continue
		}
		candidates[cpaModel] = candidate{entry: entry, global: global}
	}
	rules := make([]aggregate.PricingRule, 0, len(candidates))
	for cpaModel, picked := range candidates {
		entry := picked.entry
		bedrockID := entry.ID
		entry.ID = cpaModel
		rule, err := modelsDevRule("kiro", entry)
		if err != nil {
			return nil, err
		}
		rule.ID = "models.dev:kiro:" + bedrockModelsDevProvider + ":" + bedrockID
		rules = append(rules, rule)
	}
	return rules, nil
}

const googleModelsDevProvider = "google"

// antigravityGoogleFallbackRules prices Antigravity's Gemini models with Google's
// rates when no other catalog rule covers the model. Usage records the base model
// with the effort separately, so each Google "gemini-*" ID is priced as-is; other
// Google models are not served by Antigravity and are skipped.
func antigravityGoogleFallbackRules(google modelsDevProvider, existing []aggregate.PricingRule) ([]aggregate.PricingRule, error) {
	covered := make(map[string]struct{})
	for _, rule := range existing {
		if rule.Provider == "antigravity" && rule.Model != "" {
			covered[rule.Model] = struct{}{}
		}
	}
	rules := make([]aggregate.PricingRule, 0)
	for modelID, entry := range google.Models {
		if entry.ID == "" {
			entry.ID = modelID
		}
		if !strings.HasPrefix(entry.ID, "gemini-") {
			continue
		}
		if _, ok := covered[entry.ID]; ok {
			continue
		}
		rule, err := modelsDevRule("antigravity", entry)
		if err != nil {
			return nil, err
		}
		rule.ID = "models.dev:antigravity:" + googleModelsDevProvider + ":" + entry.ID
		rules = append(rules, rule)
	}
	return rules, nil
}

func modelsDevRule(provider string, entry modelsDevModel) (aggregate.PricingRule, error) {
	cost, err := entry.Cost.tokenPrices()
	if err != nil {
		return aggregate.PricingRule{}, err
	}
	base, known, err := modelsDevTierPrice(cost)
	if err != nil {
		return aggregate.PricingRule{}, err
	}
	rule := aggregate.PricingRule{Provider: provider, ID: "models.dev:" + provider + ":" + entry.ID,
		Model:                   entry.ID,
		CacheReadMultiplier:     base.CacheReadMultiplier,
		CacheCreationMultiplier: base.CacheCreationMultiplier,
		Source:                  ModelsDevSource, Catalog: true}
	if known {
		rule.InputPerMillion, rule.OutputPerMillion = &base.InputPerMillion, &base.OutputPerMillion
	}
	tierCosts := make(map[string]modelsDevCost)
	for _, adjustment := range entry.Cost.Multipliers {
		// Other conditions need request metadata that token pricing does not have.
		if len(adjustment.When) != 1 {
			continue
		}
		var condition map[string]json.RawMessage
		if json.Unmarshal(adjustment.When["service_tier"], &condition) != nil || len(condition) != 1 {
			continue
		}
		var tier string
		if json.Unmarshal(condition["equals"], &tier) != nil || tier == "" {
			continue
		}
		previous, ok := tierCosts[tier]
		if !ok {
			previous = cost
		}
		next := previous
		for _, component := range []struct {
			price *json.RawMessage
			path  []string
		}{
			{&next.Input, []string{"text", "input", "price"}},
			{&next.Output, []string{"text", "output", "price"}},
			{&next.CacheRead, []string{"text", "input", "cache", "read"}},
			{&next.CacheWrite, []string{"text", "input", "cache", "write"}},
		} {
			if len(*component.price) == 0 || string(*component.price) == "null" {
				continue
			}
			factor, err := modelsDevFactor(adjustment.Factor, component.path)
			if err != nil {
				return aggregate.PricingRule{}, fmt.Errorf("models.dev model %s service tier %s: %w", entry.ID, tier, err)
			}
			value, ok := new(big.Rat).SetString(string(*component.price))
			if !ok {
				return aggregate.PricingRule{}, fmt.Errorf("models.dev model %s service tier %s has invalid token price %q", entry.ID, tier, *component.price)
			}
			*component.price = json.RawMessage(value.Mul(value, factor).FloatString(30))
		}
		tierCosts[tier] = next
	}
	for name, mode := range entry.Experimental.Modes {
		tier := mode.ServiceTier
		if tier == "" {
			tier = mode.Body.ServiceTier
		}
		if tier == "" {
			tier = mode.Provider.Body.ServiceTier
		}
		if tier == "" {
			tier = name
		}
		modeCost, err := mode.Cost.tokenPrices()
		if err != nil {
			return aggregate.PricingRule{}, err
		}
		if _, known, err := modelsDevTierPrice(modeCost); err != nil {
			return aggregate.PricingRule{}, err
		} else if known {
			tierCosts[tier] = modeCost
		}
	}
	for tier, cost := range tierCosts {
		price, known, err := modelsDevTierPrice(cost)
		if err != nil {
			return aggregate.PricingRule{}, err
		}
		if known {
			if rule.ServiceTierPrices == nil {
				rule.ServiceTierPrices = make(map[string]aggregate.ServiceTierPrice)
			}
			rule.ServiceTierPrices[strings.ToLower(strings.TrimSpace(tier))] = price
		}
	}
	return rule, nil
}

// tokenPrices normalizes v2 text rates and v1 token rates at the catalog boundary.
func (cost modelsDevCost) tokenPrices() (modelsDevCost, error) {
	if cost.Text == nil {
		return cost, nil
	}
	text := cost.Text
	if (text.Input.Unit != "" && text.Input.Unit != "token") || (text.Output.Unit != "" && text.Output.Unit != "token") {
		return modelsDevCost{}, nil
	}
	write := text.Input.Cache.Write
	if len(write) == 0 {
		write = text.Input.Cache.Explicit.Write
	}
	if bytes.HasPrefix(bytes.TrimSpace(write), []byte("{")) {
		// Object order identifies the provider's default cache TTL in models.dev.
		decoder := json.NewDecoder(bytes.NewReader(write))
		_, _ = decoder.Token()
		if decoder.More() {
			_, _ = decoder.Token()
			var defaultPrice json.RawMessage
			if err := decoder.Decode(&defaultPrice); err != nil {
				return modelsDevCost{}, fmt.Errorf("decode models.dev cache write price: %w", err)
			}
			write = defaultPrice
		} else {
			write = nil
		}
	}
	return modelsDevCost{Input: text.Input.Price, Output: text.Output.Price, CacheRead: text.Input.Cache.Read, CacheWrite: write}, nil
}

func modelsDevTierPrice(cost modelsDevCost) (aggregate.ServiceTierPrice, bool, error) {
	input, inputOK, err := parseModelsDevPrice(cost.Input)
	if err != nil {
		return aggregate.ServiceTierPrice{}, false, err
	}
	output, outputOK, err := parseModelsDevPrice(cost.Output)
	if err != nil {
		return aggregate.ServiceTierPrice{}, false, err
	}
	return aggregate.ServiceTierPrice{InputPerMillion: input, OutputPerMillion: output,
		CacheReadMultiplier:     cacheMultiplier(cost.CacheRead, input, inputOK),
		CacheCreationMultiplier: cacheMultiplier(cost.CacheWrite, input, inputOK)}, inputOK && outputOK, nil
}

func modelsDevFactor(raw json.RawMessage, path []string) (*big.Rat, error) {
	for bytes.HasPrefix(bytes.TrimSpace(raw), []byte("{")) {
		if len(path) == 0 {
			return big.NewRat(1, 1), nil
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(raw, &fields); err != nil {
			return nil, err
		}
		raw, path = fields[path[0]], path[1:]
		if len(raw) == 0 {
			return big.NewRat(1, 1), nil
		}
	}
	value, ok := new(big.Rat).SetString(strings.TrimSpace(string(raw)))
	if !ok || value.Sign() < 0 {
		return nil, fmt.Errorf("invalid nonnegative models.dev price factor %q", raw)
	}
	return value, nil
}

func parseModelsDevPrice(raw json.RawMessage) (model.NanoUSD, bool, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return 0, false, nil
	}
	value := strings.TrimSpace(string(raw))
	rational, ok := new(big.Rat).SetString(value)
	if !ok || rational.Sign() < 0 {
		return 0, false, fmt.Errorf("parse models.dev price %q: invalid nonnegative decimal", value)
	}
	rational.Mul(rational, big.NewRat(1_000_000_000, 1))
	quotient, remainder := new(big.Int), new(big.Int)
	quotient.QuoRem(rational.Num(), rational.Denom(), remainder)
	if new(big.Int).Lsh(new(big.Int).Abs(remainder), 1).Cmp(rational.Denom()) >= 0 {
		quotient.Add(quotient, big.NewInt(1))
	}
	if !quotient.IsInt64() || quotient.Sign() < 0 {
		return 0, false, fmt.Errorf("models.dev price %q is out of range", value)
	}
	return model.NanoUSD(quotient.Int64()), true, nil
}

func cacheMultiplier(raw json.RawMessage, input model.NanoUSD, inputOK bool) string {
	cache, ok, err := parseModelsDevPrice(raw)
	if err != nil || !ok || !inputOK || input == 0 {
		return ""
	}
	ratio := new(big.Rat).SetFrac(big.NewInt(int64(cache)), big.NewInt(int64(input)))
	return strings.TrimRight(strings.TrimRight(ratio.FloatString(18), "0"), ".")
}

// openDesignPricingRules converts OpenDesign's public 1m-token price list into
// the CPAUK catalog representation. A public price list is optional: a failure
// to fetch it must not make the models.dev catalog unavailable.
func openDesignPricingRules(body []byte) ([]aggregate.PricingRule, error) {
	var payload struct {
		Data []struct {
			Model   string `json:"model"`
			Pricing struct {
				Input      json.RawMessage `json:"input"`
				Output     json.RawMessage `json:"output"`
				CacheRead  json.RawMessage `json:"cacheRead"`
				CacheWrite json.RawMessage `json:"cacheWrite"`
			} `json:"pricing"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("decode OpenDesign prices: %w", err)
	}
	rules := make([]aggregate.PricingRule, 0, len(payload.Data))
	for _, item := range payload.Data {
		if strings.TrimSpace(item.Model) == "" {
			continue
		}
		input, okInput, err := openDesignPrice(item.Pricing.Input)
		if err != nil {
			return nil, err
		}
		output, okOutput, err := openDesignPrice(item.Pricing.Output)
		if err != nil {
			return nil, err
		}
		if !okInput || !okOutput {
			continue
		}
		rule := aggregate.PricingRule{Provider: "opendesign", ID: "public.opendesign:" + item.Model, Model: item.Model, InputPerMillion: &input, OutputPerMillion: &output, Source: "opendesign-public", Catalog: true}
		if cacheRead, ok, err := openDesignPrice(item.Pricing.CacheRead); err != nil {
			return nil, err
		} else if ok && input > 0 {
			rule.CacheReadMultiplier = fmt.Sprintf("%.12f", float64(cacheRead)/float64(input))
		}
		if cacheWrite, ok, err := openDesignPrice(item.Pricing.CacheWrite); err != nil {
			return nil, err
		} else if ok && input > 0 {
			rule.CacheCreationMultiplier = fmt.Sprintf("%.12f", float64(cacheWrite)/float64(input))
		}
		rules = append(rules, rule)
	}
	return rules, nil
}
func openDesignPrice(raw json.RawMessage) (model.NanoUSD, bool, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return 0, false, nil
	}
	var number json.Number
	if err := json.Unmarshal(raw, &number); err != nil {
		return 0, false, err
	}
	rat, ok := new(big.Rat).SetString(string(number))
	if !ok || rat.Sign() < 0 {
		return 0, false, fmt.Errorf("invalid OpenDesign price %q", string(raw))
	}
	rat.Mul(rat, big.NewRat(1_000_000_000, 1))
	value := new(big.Int).Quo(rat.Num(), rat.Denom())
	if !value.IsInt64() {
		return 0, false, fmt.Errorf("OpenDesign price out of range")
	}
	return model.NanoUSD(value.Int64()), true, nil
}
