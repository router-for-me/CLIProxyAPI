package chstore

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"

	store "github.com/router-for-me/CLIProxyAPI/v8/internal/cpauk/backend"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/cpauk/model"
)

// rollupModelKey is the SQL form of rollupKey. A length prefix keeps provider
// and model unambiguous whatever characters either contains.
const rollupModelKey = "concat(toString(length(provider)),':',provider,model)"

func rollupKey(provider, model string) string {
	return strconv.Itoa(len(provider)) + ":" + provider + model
}

// MergeRollupModels applies the current analytics model aliases to retained
// rollups whose buckets start inside selected. Rollups keep no original model,
// so a merge cannot be undone by removing the alias later. A dry run only
// reports what would merge.
//
// Each affected bucket is restaged whole into one new generation with remapped
// models, then all heads are published in a single block, so readers switch
// from the old snapshot to the merged one atomically.
func (s *Store) MergeRollupModels(ctx context.Context, selected model.Range, dryRun bool) (store.RollupModelMergeResult, error) {
	if !selected.Start.Before(selected.End) {
		return store.RollupModelMergeResult{}, fmt.Errorf("invalid rollup merge range")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db == nil {
		return store.RollupModelMergeResult{}, ErrClosed
	}
	if err := s.requireLegacyImportDone(ctx); err != nil {
		return store.RollupModelMergeResult{}, err
	}
	if !dryRun {
		// Settle pending late rows first so they publish before the merge reads.
		if err := s.c4bRecoverLate(ctx); err != nil {
			return store.RollupModelMergeResult{}, err
		}
	}
	rollups := s.table("analytics_rollups") + " FINAL"
	scope := "is_deleted=0 AND " + s.c4bPublishedPredicate() + " AND bucket_start_ns>=? AND bucket_start_ns<?"
	scopeArgs := []any{selected.Start.UnixNano(), selected.End.UnixNano()}

	rows, err := s.db.Conn().Query(ctx, "SELECT DISTINCT provider,model FROM "+rollups+" WHERE "+scope, scopeArgs...)
	if err != nil {
		return store.RollupModelMergeResult{}, fmt.Errorf("read retained models: %w", err)
	}
	var keys, targets []string
	for rows.Next() {
		var provider, name string
		if err = rows.Scan(&provider, &name); err != nil {
			_ = rows.Close()
			return store.RollupModelMergeResult{}, err
		}
		if target := s.config.PriceBook.ResolveModel(provider, name); target != name {
			keys = append(keys, rollupKey(provider, name))
			targets = append(targets, target)
		}
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return store.RollupModelMergeResult{}, err
	}
	var result store.RollupModelMergeResult
	if len(keys) == 0 {
		return result, nil
	}

	mapped := scope + " AND " + rollupModelKey + " IN ?"
	mappedArgs := append(append([]any{}, scopeArgs...), keys)
	report, err := s.db.Conn().Query(ctx, "SELECT provider,model,toInt64(uniqExact(grain,bucket_start_ns,import_batch_id)),toInt64(sum(upstream_attempts)) FROM "+rollups+" WHERE "+mapped+" GROUP BY provider,model", mappedArgs...)
	if err != nil {
		return result, fmt.Errorf("report retained model merges: %w", err)
	}
	targetByKey := make(map[string]string, len(keys))
	for index, key := range keys {
		targetByKey[key] = targets[index]
	}
	for report.Next() {
		var change store.RollupModelChange
		if err = report.Scan(&change.Provider, &change.Model, &change.Buckets, &change.Attempts); err != nil {
			_ = report.Close()
			return result, err
		}
		change.Target = targetByKey[rollupKey(change.Provider, change.Model)]
		result.Changes = append(result.Changes, change)
	}
	err = report.Err()
	_ = report.Close()
	if err != nil {
		return result, err
	}
	sort.Slice(result.Changes, func(i, j int) bool {
		if result.Changes[i].Attempts != result.Changes[j].Attempts {
			return result.Changes[i].Attempts > result.Changes[j].Attempts
		}
		return rollupKey(result.Changes[i].Provider, result.Changes[i].Model) < rollupKey(result.Changes[j].Provider, result.Changes[j].Model)
	})

	bucketRows, err := s.db.Conn().Query(ctx, "SELECT DISTINCT grain,bucket_start_ns,bucket_end_ns,import_batch_id FROM "+rollups+" WHERE "+mapped, mappedArgs...)
	if err != nil {
		return result, fmt.Errorf("read retained buckets to merge: %w", err)
	}
	var buckets []c4bBucket
	for bucketRows.Next() {
		var bucket c4bBucket
		if err = bucketRows.Scan(&bucket.Grain, &bucket.Start, &bucket.End, &bucket.Batch); err != nil {
			_ = bucketRows.Close()
			return result, err
		}
		buckets = append(buckets, bucket)
	}
	err = bucketRows.Err()
	_ = bucketRows.Close()
	if err != nil {
		return result, err
	}
	result.Buckets = int64(len(buckets))
	if dryRun {
		return result, nil
	}

	generation := s.nextVersion()
	if err = s.stageRollupModelMerge(ctx, scope, scopeArgs, keys, targets, generation); err != nil {
		// The staged generation is unpublished and unreachable; remove it so a
		// failed merge leaves no orphaned rows behind.
		for _, table := range []string{"analytics_rollups", "analytics_request_rollups"} {
			_ = s.c4bDelete(ctx, table, "generation=?", generation)
		}
		return result, err
	}
	if err = s.c4bPublishHeads(ctx, buckets, generation); err != nil {
		return result, err
	}
	s.clearHistory()
	result.Merged = true
	return result, nil
}

// stageRollupModelMerge copies every row of each affected bucket into
// generation, remapping aliased models and re-summing rows that now share a
// model. Request identities are deduplicated the same way.
func (s *Store) stageRollupModelMerge(ctx context.Context, scope string, scopeArgs []any, keys, targets []string, generation uint64) error {
	mappedModel := "transform(" + rollupModelKey + ",?,?,model)"
	affected := "(grain,bucket_start_ns,import_batch_id) IN (SELECT grain,bucket_start_ns,import_batch_id FROM " + s.table("analytics_rollups") + " FINAL WHERE " + scope + " AND " + rollupModelKey + " IN ?)"
	source := "is_deleted=0 AND " + s.c4bPublishedPredicate() + " AND " + affected
	sourceArgs := append(append([]any{}, scopeArgs...), keys)

	// The inner query names the remapped model mapped_model: reusing "model"
	// as an alias would make ClickHouse resolve the column cyclically.
	innerColumns := strings.Replace(c4bRollupColumns, ",provider,model,", ",provider,"+mappedModel+" AS mapped_model,", 1)
	dimensions := strings.Replace(c4bDimensions, ",provider,model,", ",provider,mapped_model,", 1)
	query := "INSERT INTO " + s.table("analytics_rollups") + " (" + c4bRollupColumns + ",version,is_deleted,generation) SELECT grain,bucket_start_ns,bucket_end_ns,min(first_activity_ns),max(last_activity_ns)," + dimensions + ",sum(proxy_requests),sum(upstream_attempts)," + c4bSums + ",?,toUInt8(0),? FROM (SELECT " + innerColumns + " FROM " + s.table("analytics_rollups") + " FINAL WHERE " + source + ") GROUP BY grain,bucket_start_ns,bucket_end_ns," + dimensions
	// Positional parameters bind in text order: outer version and generation,
	// then the transform arrays, then the source filter.
	args := append([]any{s.nextVersion(), generation, keys, targets}, sourceArgs...)
	if err := s.db.Conn().Exec(synchronousWriteContext(ctx), query, args...); err != nil {
		return fmt.Errorf("stage merged retained totals: %w", err)
	}
	if err := c4bStep(ctx, "alias:totals"); err != nil {
		return err
	}

	requestColumns := strings.Replace(c4bRequestColumns, ",provider,model,", ",provider,"+mappedModel+",", 1)
	query = "INSERT INTO " + s.table("analytics_request_rollups") + " (" + c4bRequestColumns + ",version,is_deleted,generation) SELECT DISTINCT " + requestColumns + ",?,toUInt8(0),? FROM " + s.table("analytics_request_rollups") + " FINAL WHERE " + source
	args = append([]any{keys, targets, s.nextVersion(), generation}, sourceArgs...)
	if err := s.db.Conn().Exec(synchronousWriteContext(ctx), query, args...); err != nil {
		return fmt.Errorf("stage merged retained request identities: %w", err)
	}
	return c4bStep(ctx, "alias:requests")
}
