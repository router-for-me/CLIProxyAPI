package store

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/cpauk/backend"
	"maps"
	"slices"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/cpauk/aggregate"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/cpauk/model"
)

const MaxPricingRules = backend.MaxPricingRules

const (
	ModelsDevSource         = backend.ModelsDevSource
	PricingCatalogTTL       = backend.PricingCatalogTTL
	PricingRetrySuppression = backend.PricingRetrySuppression
)

type PricingProvenance = backend.PricingProvenance

type PricingSnapshot = backend.PricingSnapshot

type PricingRefreshResult = backend.PricingRefreshResult

type PricingFetcher = backend.PricingFetcher

type PricingCatalog = backend.PricingCatalog

type CatalogProvider = backend.CatalogProvider

// PricingCatalogStore is the persistence contract used by the service layer.
// Replacing a catalog updates pricing for subsequent writes immediately.
type PricingCatalogStore = backend.PricingCatalogStore

func (s *SQLiteStore) PriceBook(ctx context.Context) (aggregate.PriceBook, error) {
	book, _, err := s.PricingRules(ctx)
	return book, err
}

func (s *SQLiteStore) UpdatePriceBook(ctx context.Context, book aggregate.PriceBook) (aggregate.PriceBook, error) {
	manual := make([]aggregate.PricingRule, 0, len(book.Rules))
	for index := range book.Rules {
		rule := book.Rules[index]
		rule.Catalog = false
		// The catalog source is reserved for the managed table. Older clients
		// may send a discovered row back during a full-list PUT; retain it as
		// an explicit management override instead of allowing it to disappear.
		if rule.Source == ModelsDevSource {
			rule.Source = "management-api"
		}
		manual = append(manual, rule)
	}
	if book.KiroUSDPerCredit != nil && *book.KiroUSDPerCredit < 0 {
		return aggregate.PriceBook{}, fmt.Errorf("negative credit rate")
	}
	if err := aggregate.ValidateModelAliases(book.ModelAliases); err != nil {
		return aggregate.PriceBook{}, err
	}
	if err := validatePricingRules(manual); err != nil {
		return aggregate.PriceBook{}, err
	}
	canonical, err := json.Marshal(manual)
	if err != nil {
		return aggregate.PriceBook{}, fmt.Errorf("encode pricing overrides: %w", err)
	}
	digest := sha256.Sum256(canonical)
	provenance := PricingProvenance{Source: "management-api", SourceDigest: hex.EncodeToString(digest[:]), SyncedAt: time.Now().UTC()}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db == nil {
		return aggregate.PriceBook{}, ErrClosed
	}
	_, currentProvenance, err := loadPricingRules(ctx, s.db)
	if err != nil {
		return aggregate.PriceBook{}, err
	}
	provenance.CatalogSource = currentProvenance.CatalogSource
	provenance.CatalogDigest = currentProvenance.CatalogDigest
	provenance.CatalogSyncedAt = currentProvenance.CatalogSyncedAt
	provenance.CatalogExpiresAt = currentProvenance.CatalogExpiresAt
	provenance.CatalogRetryAt = currentProvenance.CatalogRetryAt
	provenance.CatalogLastError = currentProvenance.CatalogLastError
	provenance.CatalogBindingsDigest = currentProvenance.CatalogBindingsDigest
	if err := replaceManualPricingRules(ctx, s.db, manual, provenance, book.KiroUSDPerCredit, book.ModelAliases); err != nil {
		return aggregate.PriceBook{}, err
	}
	// Re-read after the transaction so ordering and pointer ownership stay
	// identical to normal startup loads.
	updated, _, err := loadPricingRules(ctx, s.db)
	if err != nil {
		return aggregate.PriceBook{}, err
	}
	s.config.PriceBook = clonePriceBook(updated)
	return updated, nil
}

func (s *SQLiteStore) ReplacePricingRules(ctx context.Context, rules []aggregate.PricingRule, provenance PricingProvenance) error {
	if err := validatePricingCatalog(rules, provenance); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db == nil {
		return ErrClosed
	}
	if err := replacePricingRules(ctx, s.db, rules, provenance); err != nil {
		return err
	}
	book, _, err := loadPricingRules(ctx, s.db)
	if err != nil {
		return err
	}
	s.config.PriceBook = clonePriceBook(book)
	return nil
}

func (s *SQLiteStore) PricingRules(ctx context.Context) (aggregate.PriceBook, PricingProvenance, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.db == nil {
		return aggregate.PriceBook{}, PricingProvenance{}, ErrClosed
	}
	return loadPricingRules(ctx, s.db)
}

func (s *SQLiteStore) PricingSnapshot(ctx context.Context) (PricingSnapshot, error) {
	book, provenance, err := s.PricingRules(ctx)
	if err != nil {
		return PricingSnapshot{}, err
	}
	overrides := make([]aggregate.PricingRule, 0, len(book.Rules))
	catalog := make([]aggregate.PricingRule, 0, len(book.Rules))
	for _, rule := range book.Rules {
		if rule.Catalog {
			catalog = append(catalog, rule)
		} else {
			overrides = append(overrides, rule)
		}
	}
	return PricingSnapshot{KiroUSDPerCredit: book.KiroUSDPerCredit, Rules: clonePricingRules(book.Rules), ModelAliases: append([]aggregate.ModelAlias(nil), book.ModelAliases...), Overrides: overrides, Catalog: catalog, Provenance: provenance}, nil
}

func (s *SQLiteStore) PricingMissing(ctx context.Context, selected model.Range) ([]model.PricingMissing, error) {
	query := model.Query{SchemaVersion: model.QuerySchemaVersion, Operation: model.OperationSummary,
		Start: selected.Start, End: selected.End, TimeZone: selected.TimeZone}
	if err := query.Validate(); err != nil {
		return nil, fmt.Errorf("invalid pricing missing range: %w", err)
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.db == nil {
		return nil, ErrClosed
	}
	if err := s.validateRetainedRange(ctx, query); err != nil {
		return nil, err
	}
	type missingTotals struct {
		firstSeen time.Time
		requests  int64
		unpriced  int64
	}
	grouped := map[string]missingTotals{}
	addRows := func(statement string, arguments ...any) error {
		rows, err := s.db.QueryContext(ctx, statement, arguments...)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var modelName, provider string
			var firstNS, requests, unpriced int64
			if err := rows.Scan(&modelName, &provider, &firstNS, &requests, &unpriced); err != nil {
				return err
			}
			key := provider + "\x00" + modelName
			current := grouped[key]
			first := time.Unix(0, firstNS).UTC()
			if current.firstSeen.IsZero() || first.Before(current.firstSeen) {
				current.firstSeen = first
			}
			current.requests += requests
			current.unpriced += unpriced
			grouped[key] = current
		}
		return rows.Err()
	}
	if err := addRows(`SELECT model,provider,MIN(requested_at_ns),COUNT(DISTINCT proxy_request_id),SUM(unpriced_tokens)
FROM events WHERE requested_at_ns >= ? AND requested_at_ns < ? AND unpriced_tokens > 0
GROUP BY model,provider`, selected.Start.UnixNano(), selected.End.UnixNano()); err != nil {
		return nil, fmt.Errorf("query missing raw pricing: %w", err)
	}
	if err := addRows(`SELECT model,provider,MIN(first_activity_ns),SUM(proxy_requests),SUM(unpriced_tokens)
FROM rollups WHERE bucket_start_ns >= ? AND bucket_end_ns <= ? AND unpriced_tokens > 0
GROUP BY model,provider`, selected.Start.UnixNano(), selected.End.UnixNano()); err != nil {
		return nil, fmt.Errorf("query missing retained pricing: %w", err)
	}
	result := make([]model.PricingMissing, 0, len(grouped))
	for key, totals := range grouped {
		separator := 0
		for separator < len(key) && key[separator] != 0 {
			separator++
		}
		result = append(result, model.PricingMissing{Provider: key[:separator], Model: key[separator+1:],
			FirstSeen: totals.firstSeen, Requests: totals.requests, UnpricedTokens: totals.unpriced})
	}
	slices.SortFunc(result, func(left, right model.PricingMissing) int {
		if order := cmp.Compare(right.UnpricedTokens, left.UnpricedTokens); order != 0 {
			return order
		}
		if order := cmp.Compare(left.Provider, right.Provider); order != 0 {
			return order
		}
		return cmp.Compare(left.Model, right.Model)
	})
	return result, nil
}

func validatePricingCatalog(rules []aggregate.PricingRule, provenance PricingProvenance) error {
	if len(rules) > MaxPricingRules {
		return fmt.Errorf("pricing catalog exceeds %d rules", MaxPricingRules)
	}
	if provenance.Source == "" || len(provenance.Source) > model.MaxStoredStringBytes || !model.IsFullKeyID(provenance.SourceDigest) || provenance.SyncedAt.IsZero() || provenance.SyncedAt.Location() != time.UTC {
		return fmt.Errorf("pricing provenance is invalid")
	}
	seen := make(map[string]struct{}, len(rules))
	for index := range rules {
		if err := rules[index].Validate(); err != nil {
			return err
		}
		if _, duplicate := seen[rules[index].ID]; duplicate {
			return fmt.Errorf("duplicate pricing rule %q", rules[index].ID)
		}
		seen[rules[index].ID] = struct{}{}
	}
	return nil
}

func validatePricingRules(rules []aggregate.PricingRule) error {
	if len(rules) > MaxPricingRules {
		return fmt.Errorf("pricing catalog exceeds %d rules", MaxPricingRules)
	}
	seen := make(map[string]struct{}, len(rules))
	for index := range rules {
		if err := rules[index].Validate(); err != nil {
			return err
		}
		match := rules[index].Provider + "\x00"
		if rules[index].Model != "" {
			match += "model\x00" + rules[index].Model
		} else {
			match += "alias\x00" + rules[index].Alias
		}
		if _, duplicate := seen[match]; duplicate {
			return fmt.Errorf("duplicate pricing match %q", match)
		}
		seen[match] = struct{}{}
	}
	return nil
}

func replacePricingRules(ctx context.Context, database *sql.DB, rules []aggregate.PricingRule, provenance PricingProvenance) error {
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin pricing catalog update: %w", err)
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM pricing_rules"); err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("clear pricing rules: %w", err)
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM pricing_manual_rules"); err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("clear pricing manual rules: %w", err)
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM pricing_catalog_rules"); err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("clear pricing catalog rules: %w", err)
	}
	for index := range rules {
		if err := insertPricingRule(ctx, tx, rules[index], rules[index].Catalog); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("insert pricing rule %d: %w", index, err)
		}
	}
	if err := writePricingProvenance(ctx, tx, provenance); err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("record pricing provenance: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit pricing catalog: %w", err)
	}
	return nil
}

func replaceManualPricingRules(ctx context.Context, database *sql.DB, rules []aggregate.PricingRule, provenance PricingProvenance, rate *model.NanoUSD, aliases []aggregate.ModelAlias) error {
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin pricing overrides update: %w", err)
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM pricing_rules"); err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("clear pricing overrides: %w", err)
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM pricing_manual_rules"); err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("clear pricing manual rules: %w", err)
	}
	for index := range rules {
		if err := insertPricingRule(ctx, tx, rules[index], false); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("insert pricing override %d: %w", index, err)
		}
	}
	if err := writePricingProvenance(ctx, tx, provenance); err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("record pricing provenance: %w", err)
	}
	if rate != nil {
		if _, err := tx.ExecContext(ctx, `INSERT INTO analytics_metadata(key,value) VALUES ('kiro_usd_per_credit',?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, rate.String()); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("save credit rate: %w", err)
		}
	}
	// Model aliases are analytics pricing state, not routing aliases. Keep them
	// in the existing metadata table so older SQLite databases upgrade without
	// a destructive schema change.
	aliasesJSON, err := json.Marshal(aliases)
	if err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("encode model aliases: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO analytics_metadata(key,value) VALUES ('model_aliases',?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, string(aliasesJSON)); err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("save model aliases: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit pricing overrides: %w", err)
	}
	return nil
}

func insertPricingRule(ctx context.Context, tx *sql.Tx, rule aggregate.PricingRule, catalog bool) error {
	var input, output any
	if rule.InputPerMillion != nil {
		input, output = int64(*rule.InputPerMillion), int64(*rule.OutputPerMillion)
	}
	table := "pricing_manual_rules"
	if catalog {
		table = "pricing_catalog_rules"
	}
	tiers, err := json.Marshal(rule.ServiceTierPrices)
	if err != nil {
		return fmt.Errorf("encode service tier prices: %w", err)
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO `+table+`
(rule_id,provider,model,alias,input_per_million_nano,output_per_million_nano,cache_read_multiplier,cache_creation_multiplier,source,service_tier_prices)
VALUES (?,?,?,?,?,?,?,?,?,?)`, rule.ID, rule.Provider, rule.Model, rule.Alias, input, output,
		rule.CacheReadMultiplier, rule.CacheCreationMultiplier, rule.Source, string(tiers))
	return err
}

func writePricingProvenance(ctx context.Context, tx *sql.Tx, provenance PricingProvenance) error {
	if _, err := tx.ExecContext(ctx, `INSERT INTO pricing_provenance(singleton,source,source_digest,synced_at_ns) VALUES (1,?,?,?)
ON CONFLICT(singleton) DO UPDATE SET source=excluded.source,source_digest=excluded.source_digest,synced_at_ns=excluded.synced_at_ns`,
		provenance.Source, provenance.SourceDigest, provenance.SyncedAt.UnixNano()); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO pricing_catalog_provenance(singleton,source,source_digest,synced_at_ns,expires_at_ns,retry_at_ns,last_error)
VALUES (1,?,?,?,?,?,?)
ON CONFLICT(singleton) DO UPDATE SET source=excluded.source,source_digest=excluded.source_digest,synced_at_ns=excluded.synced_at_ns,
	expires_at_ns=excluded.expires_at_ns,retry_at_ns=excluded.retry_at_ns,last_error=excluded.last_error`,
		provenance.CatalogSource, provenance.CatalogDigest, unixNanoOrZero(provenance.CatalogSyncedAt),
		unixNanoOrZero(provenance.CatalogExpiresAt), unixNanoOrZero(provenance.CatalogRetryAt), provenance.CatalogLastError); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO pricing_catalog_bindings(singleton,bindings_digest) VALUES (1,?)
ON CONFLICT(singleton) DO UPDATE SET bindings_digest=excluded.bindings_digest`, provenance.CatalogBindingsDigest)
	return err
}

func unixNanoOrZero(value time.Time) int64 {
	if value.IsZero() {
		return 0
	}
	return value.UTC().UnixNano()
}

func loadPricingRules(ctx context.Context, database *sql.DB) (aggregate.PriceBook, PricingProvenance, error) {
	book := aggregate.PriceBook{}
	var aliasesJSON string
	if err := database.QueryRowContext(ctx, "SELECT value FROM analytics_metadata WHERE key='model_aliases'").Scan(&aliasesJSON); err == nil {
		if err := json.Unmarshal([]byte(aliasesJSON), &book.ModelAliases); err != nil {
			return aggregate.PriceBook{}, PricingProvenance{}, fmt.Errorf("decode stored model aliases: %w", err)
		}
		if err := aggregate.ValidateModelAliases(book.ModelAliases); err != nil {
			return aggregate.PriceBook{}, PricingProvenance{}, fmt.Errorf("validate stored model aliases: %w", err)
		}
	} else if err != sql.ErrNoRows {
		return aggregate.PriceBook{}, PricingProvenance{}, fmt.Errorf("load stored model aliases: %w", err)
	}
	var rateText string
	rateErr := database.QueryRowContext(ctx, "SELECT value FROM analytics_metadata WHERE key='kiro_usd_per_credit'").Scan(&rateText)
	if rateErr != nil && rateErr != sql.ErrNoRows {
		return book, PricingProvenance{}, rateErr
	}
	if rateErr == nil {
		rate, err := model.ParseNanoUSD(rateText)
		if err != nil || rate < 0 {
			return book, PricingProvenance{}, fmt.Errorf("invalid stored credit rate")
		}
		book.KiroUSDPerCredit = &rate
	}
	rows, err := database.QueryContext(ctx, `SELECT rule_id,'',model,alias,input_per_million_nano,output_per_million_nano,
cache_read_multiplier,cache_creation_multiplier,source FROM pricing_rules ORDER BY rule_id`)
	if err != nil {
		return aggregate.PriceBook{}, PricingProvenance{}, fmt.Errorf("load pricing rules: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var rule aggregate.PricingRule
		var input, output sql.NullInt64
		if err := rows.Scan(&rule.ID, &rule.Provider, &rule.Model, &rule.Alias, &input, &output, &rule.CacheReadMultiplier, &rule.CacheCreationMultiplier, &rule.Source); err != nil {
			return aggregate.PriceBook{}, PricingProvenance{}, fmt.Errorf("scan pricing rule: %w", err)
		}
		if input.Valid {
			inputValue, outputValue := model.NanoUSD(input.Int64), model.NanoUSD(output.Int64)
			rule.InputPerMillion, rule.OutputPerMillion = &inputValue, &outputValue
		}
		book.Rules = append(book.Rules, rule)
	}
	if err := rows.Err(); err != nil {
		return aggregate.PriceBook{}, PricingProvenance{}, err
	}
	manualRows, err := database.QueryContext(ctx, `SELECT rule_id,provider,model,alias,input_per_million_nano,output_per_million_nano,
cache_read_multiplier,cache_creation_multiplier,source,service_tier_prices FROM pricing_manual_rules ORDER BY rule_id`)
	if err != nil {
		return aggregate.PriceBook{}, PricingProvenance{}, fmt.Errorf("load pricing manual rules: %w", err)
	}
	defer func() { _ = manualRows.Close() }()
	for manualRows.Next() {
		var rule aggregate.PricingRule
		var input, output sql.NullInt64
		var tiers string
		if err := manualRows.Scan(&rule.ID, &rule.Provider, &rule.Model, &rule.Alias, &input, &output, &rule.CacheReadMultiplier, &rule.CacheCreationMultiplier, &rule.Source, &tiers); err != nil {
			return aggregate.PriceBook{}, PricingProvenance{}, fmt.Errorf("scan pricing manual rule: %w", err)
		}
		if input.Valid {
			inputValue, outputValue := model.NanoUSD(input.Int64), model.NanoUSD(output.Int64)
			rule.InputPerMillion, rule.OutputPerMillion = &inputValue, &outputValue
		}
		if err := json.Unmarshal([]byte(tiers), &rule.ServiceTierPrices); err != nil {
			return aggregate.PriceBook{}, PricingProvenance{}, fmt.Errorf("decode pricing manual service tiers: %w", err)
		}
		book.Rules = append(book.Rules, rule)
	}
	if err := manualRows.Err(); err != nil {
		return aggregate.PriceBook{}, PricingProvenance{}, err
	}
	catalogRows, err := database.QueryContext(ctx, `SELECT rule_id,provider,model,alias,input_per_million_nano,output_per_million_nano,
cache_read_multiplier,cache_creation_multiplier,source,service_tier_prices FROM pricing_catalog_rules ORDER BY rule_id`)
	if err != nil {
		return aggregate.PriceBook{}, PricingProvenance{}, fmt.Errorf("load pricing catalog rules: %w", err)
	}
	defer func() { _ = catalogRows.Close() }()
	for catalogRows.Next() {
		var rule aggregate.PricingRule
		var input, output sql.NullInt64
		var tiers string
		rule.Catalog = true
		if err := catalogRows.Scan(&rule.ID, &rule.Provider, &rule.Model, &rule.Alias, &input, &output, &rule.CacheReadMultiplier, &rule.CacheCreationMultiplier, &rule.Source, &tiers); err != nil {
			return aggregate.PriceBook{}, PricingProvenance{}, fmt.Errorf("scan pricing catalog rule: %w", err)
		}
		if input.Valid {
			inputValue, outputValue := model.NanoUSD(input.Int64), model.NanoUSD(output.Int64)
			rule.InputPerMillion, rule.OutputPerMillion = &inputValue, &outputValue
		}
		if err := json.Unmarshal([]byte(tiers), &rule.ServiceTierPrices); err != nil {
			return aggregate.PriceBook{}, PricingProvenance{}, fmt.Errorf("decode pricing catalog service tiers: %w", err)
		}
		book.Rules = append(book.Rules, rule)
	}
	if err := catalogRows.Err(); err != nil {
		return aggregate.PriceBook{}, PricingProvenance{}, err
	}
	provenance, err := loadPricingProvenance(ctx, database)
	if err != nil {
		return aggregate.PriceBook{}, PricingProvenance{}, err
	}
	return book, provenance, nil
}

func loadPricingProvenance(ctx context.Context, database *sql.DB) (PricingProvenance, error) {
	var provenance PricingProvenance
	var syncedAt int64
	err := database.QueryRowContext(ctx, "SELECT source,source_digest,synced_at_ns FROM pricing_provenance WHERE singleton=1").Scan(&provenance.Source, &provenance.SourceDigest, &syncedAt)
	if err == sql.ErrNoRows {
		// A catalog can exist in a database created by a future/manual-only
		// caller even when the legacy provenance singleton has not been set.
	} else if err != nil {
		return PricingProvenance{}, fmt.Errorf("load pricing provenance: %w", err)
	}
	if err == nil {
		provenance.SyncedAt = time.Unix(0, syncedAt).UTC()
	}
	var catalogSyncedAt, catalogExpiresAt, catalogRetryAt int64
	catalogErr := database.QueryRowContext(ctx, `SELECT source,source_digest,synced_at_ns,expires_at_ns,retry_at_ns,last_error
FROM pricing_catalog_provenance WHERE singleton=1`).Scan(&provenance.CatalogSource, &provenance.CatalogDigest,
		&catalogSyncedAt, &catalogExpiresAt, &catalogRetryAt, &provenance.CatalogLastError)
	if catalogErr == sql.ErrNoRows {
		return provenance, nil
	}
	if catalogErr != nil {
		return PricingProvenance{}, fmt.Errorf("load catalog pricing provenance: %w", catalogErr)
	}
	if catalogSyncedAt != 0 {
		provenance.CatalogSyncedAt = time.Unix(0, catalogSyncedAt).UTC()
	}
	if catalogExpiresAt != 0 {
		provenance.CatalogExpiresAt = time.Unix(0, catalogExpiresAt).UTC()
	}
	if catalogRetryAt != 0 {
		provenance.CatalogRetryAt = time.Unix(0, catalogRetryAt).UTC()
	}
	if err := database.QueryRowContext(ctx, "SELECT bindings_digest FROM pricing_catalog_bindings WHERE singleton=1").Scan(&provenance.CatalogBindingsDigest); err != nil && err != sql.ErrNoRows {
		return PricingProvenance{}, fmt.Errorf("load catalog bindings provenance: %w", err)
	}
	return provenance, nil
}

func (s *SQLiteStore) CatalogProviders(ctx context.Context) (providers []CatalogProvider, updatedAt time.Time, err error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.db == nil {
		return nil, time.Time{}, ErrClosed
	}
	rows, err := s.db.QueryContext(ctx, "SELECT id,name FROM pricing_catalog_providers ORDER BY id")
	if err != nil {
		return nil, time.Time{}, fmt.Errorf("load pricing catalog providers: %w", err)
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil && err == nil {
			providers = nil
			updatedAt = time.Time{}
			err = fmt.Errorf("close pricing catalog providers: %w", closeErr)
		}
	}()
	providers = make([]CatalogProvider, 0)
	for rows.Next() {
		var provider CatalogProvider
		if err := rows.Scan(&provider.ID, &provider.Name); err != nil {
			return nil, time.Time{}, fmt.Errorf("scan pricing catalog provider: %w", err)
		}
		providers = append(providers, provider)
	}
	if err := rows.Err(); err != nil {
		return nil, time.Time{}, fmt.Errorf("read pricing catalog providers: %w", err)
	}
	provenance, err := loadPricingProvenance(ctx, s.db)
	if err != nil {
		return nil, time.Time{}, err
	}
	return providers, provenance.CatalogSyncedAt, nil
}

func clonePricingRules(rules []aggregate.PricingRule) []aggregate.PricingRule {
	result := append([]aggregate.PricingRule(nil), rules...)
	for index := range result {
		result[index].ServiceTierPrices = maps.Clone(result[index].ServiceTierPrices)
		if result[index].InputPerMillion != nil {
			input := *result[index].InputPerMillion
			output := *result[index].OutputPerMillion
			result[index].InputPerMillion = &input
			result[index].OutputPerMillion = &output
		}
	}
	return result
}

func clonePriceBook(book aggregate.PriceBook) aggregate.PriceBook {
	book.Rules = clonePricingRules(book.Rules)
	if book.KiroUSDPerCredit != nil {
		rate := *book.KiroUSDPerCredit
		book.KiroUSDPerCredit = &rate
	}
	return book
}
