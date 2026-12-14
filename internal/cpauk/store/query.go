package store

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/cpauk/aggregate"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/cpauk/model"
)

const totalsSelect = `COUNT(DISTINCT proxy_request_id), COUNT(*),
COALESCE(SUM(CASE WHEN succeeded THEN 1 ELSE 0 END),0),
COALESCE(SUM(CASE WHEN succeeded THEN 0 ELSE 1 END),0),
COALESCE(SUM(input_tokens),0), COALESCE(SUM(output_tokens),0),
COALESCE(SUM(reasoning_tokens),0), COALESCE(SUM(cached_tokens),0),
COALESCE(SUM(cache_read_tokens),0), COALESCE(SUM(cache_creation_tokens),0),
COALESCE(SUM(total_tokens),0), COALESCE(SUM(known_cost_nano),0),
COALESCE(SUM(unpriced_tokens),0),
COALESCE(SUM(CASE WHEN token_quality = 'exact' THEN input_tokens ELSE 0 END),0),
COALESCE(SUM(CASE WHEN token_quality = 'exact' THEN cache_read_tokens ELSE 0 END),0),
CASE WHEN SUM(CASE WHEN token_quality = 'missing' THEN 1 ELSE 0 END) > 0 THEN 'missing'
WHEN SUM(CASE WHEN token_quality = 'estimated' THEN 1 ELSE 0 END) > 0 THEN 'estimated'
ELSE 'exact' END`

type totals struct {
	proxyRequests   int64
	attempts        int64
	succeeded       int64
	failed          int64
	tokens          model.TokenUsage
	knownCost       model.NanoUSD
	unpriced        int64
	exactCacheInput int64
	exactCacheRead  int64
}

type pointState struct {
	point            model.TimeseriesPoint
	requests         map[string]struct{}
	proxyRequests    int64
	proxyRequestsSet bool
	quality          model.TokenQuality
	exactCacheInput  int64
	exactCacheRead   int64
	succeeded        int64
	failed           int64
}

func (s *SQLiteStore) Summary(ctx context.Context, query model.Query) (model.Summary, error) {
	if err := s.validateQuery(&query, model.OperationSummary); err != nil {
		return model.Summary{}, err
	}
	return s.cachedSummary(ctx, query)
}

func (s *SQLiteStore) summaryUncached(ctx context.Context, query model.Query) (model.Summary, error) {
	if err := s.validateQuery(&query, model.OperationSummary); err != nil {
		return model.Summary{}, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.db == nil {
		return model.Summary{}, ErrClosed
	}
	if err := s.validateRetainedRange(ctx, query); err != nil {
		return model.Summary{}, err
	}
	result, rollup, proxyRequests, timings, err := s.summaryData(ctx, query)
	if err != nil {
		return model.Summary{}, err
	}
	addTotals(&result, rollup)
	result.proxyRequests = proxyRequests
	return model.Summary{
		ProcessingTime: processingTime(timings, result.attempts), Meta: responseMeta(query),
		ProxyRequests:    result.proxyRequests,
		UpstreamAttempts: result.attempts,
		Succeeded:        result.succeeded,
		Failed:           result.failed,
		SuccessRate:      optionalPercentageFixed(result.succeeded, result.attempts, 2),
		RequestsPerMinute: decimalProductsRatio(
			result.proxyRequests, int64(time.Minute), int64(query.End.Sub(query.Start)), 1),
		TokensPerMinute: decimalProductsRatio(
			result.tokens.Total, int64(time.Minute), int64(query.End.Sub(query.Start)), 1),
		CacheReadRate: optionalCacheReadRate(result.exactCacheRead, result.exactCacheInput),
		RangeDays: decimalRatio(
			int64(query.End.Sub(query.Start)), int64(24*time.Hour)),
		AvgRequestsPerDay: decimalProductsRatio(
			result.proxyRequests, int64(24*time.Hour), int64(query.End.Sub(query.Start)), 1),
		AvgTokensPerDay: decimalProductsRatio(
			result.tokens.Total, int64(24*time.Hour), int64(query.End.Sub(query.Start)), 1),
		AvgKnownCostUSDPerDay: decimalProductsRatio(
			int64(result.knownCost), int64(24*time.Hour), int64(query.End.Sub(query.Start)), 1_000_000_000),
		PriceCoverageComplete: result.unpriced == 0,
		Tokens:                result.tokens,
		KnownCost:             result.knownCost,
		UnpricedTokens:        result.unpriced,
	}, nil
}

type summaryTimingAggregate struct {
	count int64
	total sql.NullInt64
	max   sql.NullInt64
}

// summaryData materializes the selected raw and retained rows once each. The
// summary, timing coverage, and distinct request count then share those CTEs,
// avoiding repeated scans of events for a single summary response.
func (s *SQLiteStore) summaryData(ctx context.Context, query model.Query) (totals, totals, int64, map[string]model.TimingMetric, error) {
	rawWhere, rawArguments, err := buildWhere(query)
	if err != nil {
		return totals{}, totals{}, 0, nil, err
	}
	rollupWhere, rollupArguments, err := buildRollupWhere(query, "bucket_start_ns", "bucket_end_ns")
	if err != nil {
		return totals{}, totals{}, 0, nil, err
	}
	statement := `WITH raw AS MATERIALIZED (
SELECT requested_at_ns,proxy_request_id,succeeded,input_tokens,output_tokens,reasoning_tokens,
cached_tokens,cache_read_tokens,cache_creation_tokens,total_tokens,token_quality,known_cost_nano,
unpriced_tokens,latency_ms,time_to_first_token_ms,generation_time_ms,first_token_latency_ms,provider_latency_ms,outcome
FROM events ` + rawWhere + `
), retained AS MATERIALIZED (
SELECT succeeded,upstream_attempts,input_tokens,output_tokens,reasoning_tokens,
cached_tokens,cache_read_tokens,cache_creation_tokens,total_tokens,token_quality,known_cost_nano,unpriced_tokens
FROM rollups ` + rollupWhere + `
), raw_totals AS (SELECT ` + totalsSelect + ` FROM raw),
retained_totals AS (SELECT ` + rollupTotalsSelect + ` FROM retained),
timing AS (SELECT COUNT(latency_ms),SUM(latency_ms),MAX(latency_ms),
COUNT(first_token_latency_ms),SUM(first_token_latency_ms),MAX(first_token_latency_ms),
COUNT(provider_latency_ms),SUM(provider_latency_ms),MAX(provider_latency_ms),
COUNT(time_to_first_token_ms),SUM(time_to_first_token_ms),MAX(time_to_first_token_ms),
COUNT(generation_time_ms),SUM(generation_time_ms),MAX(generation_time_ms) FROM raw WHERE outcome IS NULL OR outcome <> 'canceled'),
request_count AS (SELECT COUNT(DISTINCT proxy_request_id) FROM (
SELECT proxy_request_id FROM raw
UNION ALL SELECT proxy_request_id FROM request_rollups ` + rollupWhere + `))
SELECT raw_totals.*,retained_totals.*,request_count.*,timing.*
FROM raw_totals CROSS JOIN retained_totals CROSS JOIN request_count CROSS JOIN timing`
	arguments := append(append([]any{}, rawArguments...), rollupArguments...)
	arguments = append(arguments, rollupArguments...)
	var raw, retained totals
	var rawQuality, retainedQuality string
	var proxyRequests int64
	var timingValues [5]summaryTimingAggregate
	scanArguments := totalsScanArguments(&raw, &rawQuality)
	scanArguments = append(scanArguments, totalsScanArguments(&retained, &retainedQuality)...)
	scanArguments = append(scanArguments, &proxyRequests)
	for index := range timingValues {
		scanArguments = append(scanArguments, &timingValues[index].count, &timingValues[index].total, &timingValues[index].max)
	}
	if err := s.db.QueryRowContext(ctx, statement, arguments...).Scan(scanArguments...); err != nil {
		return totals{}, totals{}, 0, nil, fmt.Errorf("query analytics summary: %w", err)
	}
	raw.tokens.Schema, raw.tokens.Quality = "normalized-v1", model.TokenQuality(rawQuality)
	retained.tokens.Schema, retained.tokens.Quality = "normalized-v1", model.TokenQuality(retainedQuality)
	items := []struct{ name, source string }{
		{"e2e", "observed"}, {"latency", "observed_dispatch_to_first_token"},
		{"provider_latency", "observed_dispatch_to_response"}, {"ttft", "observed"},
		{"generation", "observed_first_to_last_arrival"},
	}
	timings := make(map[string]model.TimingMetric, len(items))
	for index, item := range items {
		metric := model.TimingMetric{Source: item.source, SampleCount: timingValues[index].count}
		if timingValues[index].total.Valid {
			metric.TotalMS = &timingValues[index].total.Int64
			metric.MaxMS = &timingValues[index].max.Int64
		}
		timings[item.name] = metric
	}
	return raw, retained, proxyRequests, timings, nil
}

func totalsScanArguments(result *totals, quality *string) []any {
	return []any{&result.proxyRequests, &result.attempts, &result.succeeded, &result.failed,
		&result.tokens.Input, &result.tokens.Output, &result.tokens.Reasoning,
		&result.tokens.Cached, &result.tokens.CacheRead, &result.tokens.CacheCreation,
		&result.tokens.Total, &result.knownCost, &result.unpriced,
		&result.exactCacheInput, &result.exactCacheRead, quality}
}

func (s *SQLiteStore) rollupTotals(ctx context.Context, query model.Query) (totals, error) {
	where, arguments, err := buildRollupWhere(query, "bucket_start_ns", "bucket_end_ns")
	if err != nil {
		return totals{}, err
	}
	statement := `SELECT 0, COALESCE(SUM(upstream_attempts),0),
COALESCE(SUM(CASE WHEN succeeded THEN upstream_attempts ELSE 0 END),0),
COALESCE(SUM(CASE WHEN succeeded THEN 0 ELSE upstream_attempts END),0),
COALESCE(SUM(input_tokens),0), COALESCE(SUM(output_tokens),0),
COALESCE(SUM(reasoning_tokens),0), COALESCE(SUM(cached_tokens),0),
COALESCE(SUM(cache_read_tokens),0), COALESCE(SUM(cache_creation_tokens),0),
COALESCE(SUM(total_tokens),0), COALESCE(SUM(known_cost_nano),0),
COALESCE(SUM(unpriced_tokens),0),
COALESCE(SUM(CASE WHEN token_quality = 'exact' THEN input_tokens ELSE 0 END),0),
COALESCE(SUM(CASE WHEN token_quality = 'exact' THEN cache_read_tokens ELSE 0 END),0),
CASE WHEN SUM(CASE WHEN token_quality = 'missing' THEN upstream_attempts ELSE 0 END) > 0 THEN 'missing'
WHEN SUM(CASE WHEN token_quality = 'estimated' THEN upstream_attempts ELSE 0 END) > 0 THEN 'estimated'
ELSE 'exact' END FROM rollups ` + where
	result, err := scanTotals(s.db.QueryRowContext(ctx, statement, arguments...))
	if err != nil {
		return totals{}, fmt.Errorf("query retained analytics summary: %w", err)
	}
	return result, nil
}

func (s *SQLiteStore) combinedProxyRequests(ctx context.Context, query model.Query) (int64, error) {
	rawWhere, rawArguments, err := buildWhere(query)
	if err != nil {
		return 0, err
	}
	rollupWhere, rollupArguments, err := buildRollupWhere(query, "bucket_start_ns", "bucket_end_ns")
	if err != nil {
		return 0, err
	}
	statement := `SELECT COUNT(DISTINCT proxy_request_id) FROM (
SELECT proxy_request_id FROM events ` + rawWhere + `
UNION ALL SELECT proxy_request_id FROM request_rollups ` + rollupWhere + `)`
	arguments := append(rawArguments, rollupArguments...)
	var count int64
	if err := s.db.QueryRowContext(ctx, statement, arguments...).Scan(&count); err != nil {
		return 0, fmt.Errorf("query distinct analytics requests: %w", err)
	}
	return count, nil
}

func addTotals(destination *totals, source totals) {
	destination.attempts += source.attempts
	destination.succeeded += source.succeeded
	destination.failed += source.failed
	destination.tokens.Input += source.tokens.Input
	destination.tokens.Output += source.tokens.Output
	destination.tokens.Reasoning += source.tokens.Reasoning
	destination.tokens.Cached += source.tokens.Cached
	destination.tokens.CacheRead += source.tokens.CacheRead
	destination.tokens.CacheCreation += source.tokens.CacheCreation
	destination.tokens.Total += source.tokens.Total
	destination.knownCost += source.knownCost
	destination.unpriced += source.unpriced
	destination.exactCacheInput += source.exactCacheInput
	destination.exactCacheRead += source.exactCacheRead
	destination.tokens.Quality = combineQuality(destination.tokens.Quality, source.tokens.Quality)
}

func scanTotals(row *sql.Row) (totals, error) {
	var result totals
	var quality string
	err := row.Scan(&result.proxyRequests, &result.attempts, &result.succeeded, &result.failed,
		&result.tokens.Input, &result.tokens.Output, &result.tokens.Reasoning,
		&result.tokens.Cached, &result.tokens.CacheRead, &result.tokens.CacheCreation,
		&result.tokens.Total, &result.knownCost, &result.unpriced,
		&result.exactCacheInput, &result.exactCacheRead, &quality)
	result.tokens.Schema = "normalized-v1"
	result.tokens.Quality = model.TokenQuality(quality)
	return result, err
}

func (s *SQLiteStore) Timeseries(ctx context.Context, query model.Query) (model.Timeseries, error) {
	if err := s.validateQuery(&query, model.OperationTimeseries); err != nil {
		return model.Timeseries{}, err
	}
	return s.cachedTimeseries(ctx, query)
}

func (s *SQLiteStore) timeseriesUncached(ctx context.Context, query model.Query) (model.Timeseries, error) {
	result, _, err := s.timeseriesWithOutcomes(ctx, query)
	return result, err
}

// timeseriesWithOutcomes shares the bucket scan with activity queries. The
// outcome counters stay internal because the public timeseries contract only
// exposes attempt and token totals.
func (s *SQLiteStore) timeseriesWithOutcomes(ctx context.Context, query model.Query) (model.Timeseries, map[int64][2]int64, error) {
	if err := s.validateQuery(&query, model.OperationTimeseries); err != nil {
		return model.Timeseries{}, nil, err
	}
	where, arguments, err := buildWhere(query)
	if err != nil {
		return model.Timeseries{}, nil, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.db == nil {
		return model.Timeseries{}, nil, ErrClosed
	}
	if err := s.validateRetainedRange(ctx, query); err != nil {
		return model.Timeseries{}, nil, err
	}
	bucketer, err := aggregate.NewBucketer(query.TimeZone, query.BucketWidth)
	if err != nil {
		return model.Timeseries{}, nil, err
	}
	if s.materialized15mEligible(query) {
		read, err := s.readMaterialized15m(ctx, query)
		if err != nil {
			return model.Timeseries{}, nil, err
		}
		if read.Eligible {
			return materializedTimeseries(query, bucketer, read)
		}
	}
	points := map[int64]*pointState{}
	if s.retentionCutoff.IsZero() || !query.Start.Before(s.retentionCutoff) {
		if compactQuery, ok := compactTimeseriesInterior(query, bucketer); ok && s.materialized15mEligible(compactQuery) {
			read, readErr := s.readMaterialized15m(ctx, compactQuery)
			if readErr != nil {
				return model.Timeseries{}, nil, readErr
			}
			if read.Eligible {
				compact, outcomes, compactErr := materializedTimeseries(compactQuery, bucketer, read)
				if compactErr != nil {
					return model.Timeseries{}, nil, compactErr
				}
				for _, point := range compact.Points {
					key := point.Start.UnixNano()
					state := &pointState{point: point, requests: map[string]struct{}{}, proxyRequests: point.ProxyRequests, proxyRequestsSet: true, quality: point.Tokens.Quality}
					state.succeeded, state.failed = outcomes[key][0], outcomes[key][1]
					points[key] = state
				}
				where += " AND NOT (requested_at_ns >= ? AND requested_at_ns < ?)"
				arguments = append(arguments, compactQuery.Start.UnixNano(), compactQuery.End.UnixNano())
			}
		}
	}
	rows, err := s.db.QueryContext(ctx, `SELECT requested_at_ns, proxy_request_id,
input_tokens, output_tokens, reasoning_tokens, cached_tokens, cache_read_tokens,
cache_creation_tokens, total_tokens, token_quality, known_cost_nano, unpriced_tokens,
CASE WHEN outcome = 'canceled' THEN NULL ELSE generation_time_ms END, succeeded
FROM events `+where, arguments...)
	if err != nil {
		return model.Timeseries{}, nil, fmt.Errorf("query analytics timeseries: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var requestedNS int64
		var requestID, quality string
		var input, output, reasoning, cached, cacheRead, cacheCreation, totalTokens, unpriced int64
		var cost, generation sql.NullInt64
		var succeeded bool
		if err := rows.Scan(&requestedNS, &requestID, &input, &output, &reasoning, &cached, &cacheRead, &cacheCreation, &totalTokens, &quality, &cost, &unpriced, &generation, &succeeded); err != nil {
			return model.Timeseries{}, nil, fmt.Errorf("scan analytics timeseries row: %w", err)
		}
		start, end, err := bucketer.Bounds(time.Unix(0, requestedNS).UTC())
		if err != nil {
			return model.Timeseries{}, nil, err
		}
		state := points[start.UnixNano()]
		if state == nil {
			state = &pointState{point: model.TimeseriesPoint{Start: start, End: end}, requests: map[string]struct{}{}, quality: model.TokenQualityExact}
			points[start.UnixNano()] = state
		}
		state.requests[requestID] = struct{}{}
		state.point.UpstreamAttempts++
		if succeeded {
			state.succeeded++
		} else {
			state.failed++
		}
		state.point.Tokens.Input += input
		state.point.Tokens.Output += output
		state.point.Tokens.Reasoning += reasoning
		state.point.Tokens.Cached += cached
		state.point.Tokens.CacheRead += cacheRead
		state.point.Tokens.CacheCreation += cacheCreation
		state.point.Tokens.Total += totalTokens
		if quality == string(model.TokenQualityExact) {
			state.exactCacheInput += input
			state.exactCacheRead += cacheRead
		}
		if cost.Valid {
			state.point.KnownCost += model.NanoUSD(cost.Int64)
		}
		if generation.Valid {
			total := generation.Int64
			if state.point.GenerationTimeMS != nil {
				total += *state.point.GenerationTimeMS
			}
			state.point.GenerationTimeMS = &total
			state.point.GenerationSampleCount++
		}
		state.point.UnpricedTokens += unpriced
		state.quality = combineQuality(state.quality, model.TokenQuality(quality))
	}
	if err := rows.Err(); err != nil {
		return model.Timeseries{}, nil, fmt.Errorf("read analytics timeseries rows: %w", err)
	}
	if err := s.addRetainedTimeseries(ctx, query, bucketer, points); err != nil {
		return model.Timeseries{}, nil, err
	}
	return finalizeTimeseries(query, points)
}

func (s *SQLiteStore) materialized15mEligible(query model.Query) bool {
	if !s.retentionCutoff.IsZero() && query.Start.Before(s.retentionCutoff) {
		return false
	}
	if _, _, ok := compact15mSelection(query); !ok {
		return false
	}
	if query.Start.UnixNano()%materialized15mDurationNS != 0 || query.End.UnixNano()%materialized15mDurationNS != 0 {
		return false
	}
	if !compact15mWidthEligible(query.BucketWidth) {
		return false
	}
	return compactQueryAlignedForZone(query)
}

func compactTimeseriesInterior(query model.Query, bucketer aggregate.Bucketer) (model.Query, bool) {
	firstStart, firstEnd, err := bucketer.Bounds(query.Start)
	if err != nil {
		return model.Query{}, false
	}
	compactStart := firstStart
	if !compactStart.Equal(query.Start) {
		compactStart = firstEnd
	}
	lastStart, _, err := bucketer.Bounds(query.End)
	if err != nil {
		return model.Query{}, false
	}
	compactEnd := lastStart
	if lastStart.Equal(query.End) {
		compactEnd = query.End
	}
	if !compactStart.Before(compactEnd) {
		return model.Query{}, false
	}
	compactQuery := query
	compactQuery.Start, compactQuery.End = compactStart, compactEnd
	return compactQuery, true
}

func compactQueryAlignedForZone(query model.Query) bool {
	if query.TimeZone == "UTC" {
		return compactQueryAligned(query.Start.UnixNano(), query.BucketWidth) && compactQueryAligned(query.End.UnixNano(), query.BucketWidth)
	}
	bucketer, err := aggregate.NewBucketer(query.TimeZone, query.BucketWidth)
	if err != nil {
		return false
	}
	start, _, err := bucketer.Bounds(query.Start)
	if err != nil || !start.Equal(query.Start) {
		return false
	}
	end, _, err := bucketer.Bounds(query.End)
	return err == nil && end.Equal(query.End)
}

func compactQueryAligned(timestampNS int64, width string) bool {
	if width == "1w" {
		const weekNS = int64(7 * 24 * time.Hour)
		anchor := time.Date(1970, time.January, 5, 0, 0, 0, 0, time.UTC).UnixNano()
		return (timestampNS-anchor)%weekNS == 0
	}
	if width == "1d" {
		return timestampNS%int64(24*time.Hour) == 0
	}
	duration, err := time.ParseDuration(width)
	return err == nil && duration > 0 && timestampNS%int64(duration) == 0
}

func compact15mWidthEligible(width string) bool {
	switch width {
	case "15m", "1h", "1d", "1w":
		return true
	default:
		duration, err := time.ParseDuration(width)
		return err == nil && duration >= materialized15mDuration && duration%materialized15mDuration == 0
	}
}

func materializedTimeseries(query model.Query, bucketer aggregate.Bucketer, read materialized15mRead) (model.Timeseries, map[int64][2]int64, error) {
	points := make(map[int64]*pointState)
	for _, aggregateRow := range read.Aggregates {
		start, end, err := bucketer.Bounds(time.Unix(0, aggregateRow.BucketStart).UTC())
		if err != nil {
			return model.Timeseries{}, nil, err
		}
		state := ensurePoint(points, start, end)
		state.point.UpstreamAttempts += aggregateRow.UpstreamAttempts
		state.succeeded += aggregateRow.Succeeded
		state.failed += aggregateRow.Failed
		state.point.Tokens.Input += aggregateRow.InputTokens
		state.point.Tokens.Output += aggregateRow.OutputTokens
		state.point.Tokens.Reasoning += aggregateRow.ReasoningTokens
		state.point.Tokens.Cached += aggregateRow.CachedTokens
		state.point.Tokens.CacheRead += aggregateRow.CacheReadTokens
		state.point.Tokens.CacheCreation += aggregateRow.CacheCreate
		state.point.Tokens.Total += aggregateRow.TotalTokens
		state.exactCacheInput += aggregateRow.ExactCacheInput
		state.exactCacheRead += aggregateRow.ExactCacheRead
		state.point.KnownCost += aggregateRow.KnownCost
		state.point.UnpricedTokens += aggregateRow.UnpricedTokens
		if aggregateRow.GenerationSample > 0 {
			generation := aggregateRow.GenerationTime
			if state.point.GenerationTimeMS != nil {
				generation += *state.point.GenerationTimeMS
			}
			state.point.GenerationTimeMS = &generation
			state.point.GenerationSampleCount += aggregateRow.GenerationSample
		}
		state.quality = combineQuality(state.quality, aggregateRow.TokenQuality)
	}
	for bucketStart, requestCount := range read.RequestCounts {
		start, end, err := bucketer.Bounds(time.Unix(0, bucketStart).UTC())
		if err != nil {
			return model.Timeseries{}, nil, err
		}
		state := ensurePoint(points, start, end)
		state.proxyRequests = requestCount
		state.proxyRequestsSet = true
	}
	if len(read.RequestIDs) != 0 {
		requestSets := make(map[int64]map[string]struct{}, len(read.RequestIDs))
		for bucketStart, requestIDs := range read.RequestIDs {
			start, _, err := bucketer.Bounds(time.Unix(0, bucketStart).UTC())
			if err != nil {
				return model.Timeseries{}, nil, err
			}
			set := requestSets[start.UnixNano()]
			if set == nil {
				set = make(map[string]struct{}, len(requestIDs))
				requestSets[start.UnixNano()] = set
			}
			for _, requestID := range requestIDs {
				set[requestID] = struct{}{}
			}
		}
		for bucketStart, requestIDs := range requestSets {
			start := time.Unix(0, bucketStart).UTC()
			_, end, err := bucketer.Bounds(start)
			if err != nil {
				return model.Timeseries{}, nil, err
			}
			state := ensurePoint(points, start, end)
			state.proxyRequests = int64(len(requestIDs))
			state.proxyRequestsSet = true
		}
	}
	for bucketStart := range points {
		state := points[bucketStart]
		if !state.proxyRequestsSet {
			state.proxyRequestsSet = true
			state.proxyRequests = read.RequestCounts[bucketStart]
		}
	}
	return finalizeTimeseries(query, points)
}

func finalizeTimeseries(query model.Query, points map[int64]*pointState) (model.Timeseries, map[int64][2]int64, error) {
	keys := make([]int64, 0, len(points))
	for key := range points {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	result := model.Timeseries{Meta: responseMeta(query), Points: make([]model.TimeseriesPoint, 0, len(keys))}
	outcomes := make(map[int64][2]int64, len(points))
	for _, key := range keys {
		state := points[key]
		if state.proxyRequestsSet {
			state.point.ProxyRequests = state.proxyRequests
		} else {
			state.point.ProxyRequests = int64(len(state.requests))
		}
		state.point.Tokens.Schema = "normalized-v1"
		state.point.Tokens.Quality = state.quality
		if rate := optionalCacheReadRate(state.exactCacheRead, state.exactCacheInput); rate != nil {
			state.point.CacheReadRate = *rate
		}
		result.Points = append(result.Points, state.point)
		outcomes[key] = [2]int64{state.succeeded, state.failed}
	}
	return result, outcomes, nil
}
func (s *SQLiteStore) Dimensions(ctx context.Context, query model.Query) (model.DimensionPage, error) {
	if err := s.validateQuery(&query, model.OperationDimensions); err != nil {
		return model.DimensionPage{}, err
	}
	if _, ok := dimensionExpression(query.Dimension); !ok {
		return model.DimensionPage{}, fmt.Errorf("unsupported dimension %q", query.Dimension)
	}
	selection, err := query.SelectionDigest()
	if err != nil {
		return model.DimensionPage{}, err
	}
	var cursor model.Cursor
	if query.Cursor != "" {
		cursor, err = s.decodeCursor(query.Cursor)
		if err != nil {
			return model.DimensionPage{}, err
		}
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.db == nil {
		return model.DimensionPage{}, ErrClosed
	}
	if err := s.validateRetainedRange(ctx, query); err != nil {
		return model.DimensionPage{}, err
	}
	data, err := s.dimensionDataFor(ctx, query, query.Dimension)
	if err != nil {
		return model.DimensionPage{}, err
	}
	allRows := make([]model.DimensionRow, 0, len(data.totals))
	for value, totals := range data.totals {
		allRows = append(allRows, model.DimensionRow{Value: value, ProxyRequests: data.requestCounts[value],
			UpstreamAttempts: totals.attempts, Tokens: totals.tokens, KnownCost: totals.knownCost, UnpricedTokens: totals.unpriced})
	}
	slices.SortFunc(allRows, func(left, right model.DimensionRow) int {
		if metric := cmp.Compare(right.Tokens.Total, left.Tokens.Total); metric != 0 {
			return metric
		}
		return cmp.Compare(left.Value, right.Value)
	})
	start := 0
	if cursor.Rank > 0 {
		metric, _ := strconv.ParseInt(cursor.Metric, 10, 64)
		for start < len(allRows) && (allRows[start].Tokens.Total > metric || allRows[start].Tokens.Total == metric && allRows[start].Value <= cursor.Value) {
			start++
		}
	}
	end := start + query.PageSize
	hasMore := end < len(allRows)
	if end > len(allRows) {
		end = len(allRows)
	}
	result := model.DimensionPage{Meta: responseMeta(query), Dimension: query.Dimension, Rows: append([]model.DimensionRow(nil), allRows[start:end]...)}
	if hasMore && len(result.Rows) != 0 {
		last := result.Rows[len(result.Rows)-1]
		next := model.Cursor{Version: 1, Operation: model.OperationDimensions, Selection: selection, Metric: strconv.FormatInt(last.Tokens.Total, 10), Value: last.Value, Rank: cursor.Rank + len(result.Rows)}
		result.Meta.NextCursor, err = s.encodeCursor(next)
		if err != nil {
			return model.DimensionPage{}, err
		}
	}
	return result, nil
}

const eventSelect = `schema_version, attempt_id, proxy_request_id, request_id_quality, key_id,
requested_at_ns, provider, executor_type, model, (SELECT original_model FROM event_model_aliases WHERE attempt_id=events.attempt_id), requested_alias, endpoint_class, auth_type,
credential_id, credential_id_algorithm, succeeded, upstream_status_code, error_class,
latency_ms, time_to_first_token_ms, service_tier_requested, service_tier_used, generated,
input_tokens, output_tokens, reasoning_tokens, cached_tokens, cache_read_tokens,
cache_creation_tokens, total_tokens, accounting_schema, token_quality, known_cost_nano, unpriced_tokens,
price_rule_id, price_source, import_batch_id, generation_time_ms,
client_method, client_path, received_at_ns, upstream_method, upstream_url, upstream_sent_at_ns,
upstream_usage_raw, upstream_error_body, proxy_status_code, proxy_error, responded_at_ns, first_token_latency_ms, provider_latency_ms, routing_time_ms, session_digest, output_timing, stream, reasoning_effort, requested_reasoning_effort, provider_credits, price_usd_per_credit_nano, pricing_breakdown, session_id, outcome, failure_hop, cancellation_source,
(session_id IS NOT NULL OR outcome IS NOT NULL OR
(import_batch_id IS NULL AND requested_at_ns >= (SELECT applied_at_ns FROM schema_migrations WHERE version = 18))) AS session_captured`

func (s *SQLiteStore) Events(ctx context.Context, query model.Query) (model.EventPage, error) {
	if err := s.validateQuery(&query, model.OperationEvents); err != nil {
		return model.EventPage{}, err
	}
	where, arguments, err := buildWhere(query)
	if err != nil {
		return model.EventPage{}, err
	}
	countWhere := where
	countArguments := append([]any(nil), arguments...)
	selection, err := query.SelectionDigest()
	if err != nil {
		return model.EventPage{}, err
	}
	var cursor model.Cursor
	if query.Cursor != "" {
		cursor, err = s.decodeCursor(query.Cursor)
		if err != nil {
			return model.EventPage{}, err
		}
		where += " AND (requested_at_ns < ? OR (requested_at_ns = ? AND attempt_id > ?))"
		ns := cursor.RequestedAt.UnixNano()
		arguments = append(arguments, ns, ns, cursor.AttemptID)
	}
	arguments = append(arguments, query.PageSize+1)
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.db == nil {
		return model.EventPage{}, ErrClosed
	}
	if !s.retentionCutoff.IsZero() && query.Start.Before(s.retentionCutoff) {
		return model.EventPage{}, RetainedRangeError{Cutoff: s.retentionCutoff}
	}
	var totalCount int64
	if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM events "+countWhere, countArguments...).Scan(&totalCount); err != nil {
		return model.EventPage{}, fmt.Errorf("count analytics events: %w", err)
	}
	rows, err := s.db.QueryContext(ctx, "SELECT "+eventSelect+" FROM events "+where+" ORDER BY requested_at_ns DESC, attempt_id ASC LIMIT ?", arguments...)
	if err != nil {
		return model.EventPage{}, fmt.Errorf("query analytics events: %w", err)
	}
	defer func() { _ = rows.Close() }()
	result := model.EventPage{Meta: responseMeta(query), TotalCount: totalCount}
	for rows.Next() {
		event, err := scanEvent(rows)
		if err != nil {
			return model.EventPage{}, err
		}
		result.Events = append(result.Events, event)
	}
	if err := rows.Err(); err != nil {
		return model.EventPage{}, fmt.Errorf("read analytics events: %w", err)
	}
	if len(result.Events) > query.PageSize {
		result.Events = result.Events[:query.PageSize]
		last := result.Events[len(result.Events)-1]
		cursor := model.Cursor{Version: 1, Operation: model.OperationEvents, Selection: selection, RequestedAt: &last.RequestedAt, AttemptID: last.AttemptID}
		result.Meta.NextCursor, err = s.encodeCursor(cursor)
		if err != nil {
			return model.EventPage{}, err
		}
	}
	for index := range result.Events {
		result.Events[index].EnrichThroughput()
	}
	s.enrichArrivalEstimates(ctx, result.Events)
	return result, nil
}

func (s *SQLiteStore) EventByAttemptID(ctx context.Context, attemptID string, query model.Query) (model.Event, bool, error) {
	if !model.IsCorrelationID(attemptID) {
		return model.Event{}, false, fmt.Errorf("invalid analytics attempt ID")
	}
	query.Cursor = ""
	if err := s.validateQuery(&query, model.OperationEvents); err != nil {
		return model.Event{}, false, err
	}
	where, arguments, err := buildWhere(query)
	if err != nil {
		return model.Event{}, false, err
	}
	where += " AND attempt_id = ?"
	arguments = append(arguments, attemptID)
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.db == nil {
		return model.Event{}, false, ErrClosed
	}
	if !s.retentionCutoff.IsZero() && query.Start.Before(s.retentionCutoff) {
		return model.Event{}, false, RetainedRangeError{Cutoff: s.retentionCutoff}
	}
	event, err := scanEvent(s.db.QueryRowContext(ctx, "SELECT "+eventSelect+" FROM events "+where+" LIMIT 1", arguments...))
	if errors.Is(err, sql.ErrNoRows) {
		return model.Event{}, false, nil
	}
	if err != nil {
		return model.Event{}, false, err
	}
	event.EnrichThroughput()
	items := []model.Event{event}
	s.enrichArrivalEstimates(ctx, items)
	event = items[0]
	return event, true, nil
}

func (s *SQLiteStore) Leaderboard(ctx context.Context, query model.Query) (model.LeaderboardPage, error) {
	if err := s.validateQuery(&query, model.OperationLeaderboard); err != nil {
		return model.LeaderboardPage{}, err
	}
	selection, err := query.SelectionDigest()
	if err != nil {
		return model.LeaderboardPage{}, err
	}
	var cursor model.Cursor
	if query.Cursor != "" {
		cursor, err = s.decodeCursor(query.Cursor)
		if err != nil {
			return model.LeaderboardPage{}, err
		}
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.db == nil {
		return model.LeaderboardPage{}, ErrClosed
	}
	if err := s.validateRetainedRange(ctx, query); err != nil {
		return model.LeaderboardPage{}, err
	}
	data, err := s.dimensionDataFor(ctx, query, "key")
	if err != nil {
		return model.LeaderboardPage{}, err
	}
	allRows := make([]model.LeaderboardRow, 0, len(data.totals))
	for keyID, totals := range data.totals {
		allRows = append(allRows, model.LeaderboardRow{KeyID: keyID, ProxyRequests: data.requestCounts[keyID],
			UpstreamAttempts: totals.attempts, Tokens: totals.tokens, KnownCost: totals.knownCost, UnpricedTokens: totals.unpriced})
	}
	model.SortLeaderboard(allRows, query.SortBy)
	fullIDs := make([]string, len(allRows))
	for index := range allRows {
		fullIDs[index] = allRows[index].KeyID
	}
	shortIDs, err := model.ShortKeyIDs(fullIDs)
	if err != nil {
		return model.LeaderboardPage{}, err
	}
	var totalMetric int64
	for index := range allRows {
		allRows[index].ShortKeyID = shortIDs[allRows[index].KeyID]
		if query.SortBy == model.LeaderboardSortCost {
			totalMetric += int64(allRows[index].KnownCost)
		} else {
			totalMetric += allRows[index].Tokens.Total
		}
	}
	for index := range allRows {
		metric := allRows[index].Tokens.Total
		if query.SortBy == model.LeaderboardSortCost {
			metric = int64(allRows[index].KnownCost)
		}
		allRows[index].PercentOfTotal = percentage(metric, totalMetric)
	}
	start := 0
	if cursor.Rank > 0 {
		cursorMetric, err := leaderboardCursorMetric(cursor)
		if err != nil {
			return model.LeaderboardPage{}, err
		}
		found := false
		for index := range allRows {
			metric := any(allRows[index].Tokens.Total)
			if query.SortBy == model.LeaderboardSortCost {
				metric = int64(allRows[index].KnownCost)
			}
			if allRows[index].KeyID == cursor.KeyID && metric == cursorMetric {
				start = index + 1
				found = true
				break
			}
		}
		if !found {
			return model.LeaderboardPage{}, fmt.Errorf("leaderboard cursor is stale")
		}
	}
	end := start + query.PageSize
	hasMore := end < len(allRows)
	if end > len(allRows) {
		end = len(allRows)
	}
	result := model.LeaderboardPage{Meta: responseMeta(query), SortBy: query.SortBy, Rows: append([]model.LeaderboardRow(nil), allRows[start:end]...)}
	if hasMore && len(result.Rows) != 0 {
		last := result.Rows[len(result.Rows)-1]
		metric := strconv.FormatInt(last.Tokens.Total, 10)
		if query.SortBy == model.LeaderboardSortCost {
			metric = last.KnownCost.String()
		}
		cursor := model.Cursor{Version: 1, Operation: model.OperationLeaderboard, SortBy: query.SortBy, Selection: selection, Metric: metric, KeyID: last.KeyID, Rank: last.Rank}
		result.Meta.NextCursor, err = s.encodeCursor(cursor)
		if err != nil {
			return model.LeaderboardPage{}, err
		}
	}
	return result, nil
}

func (s *SQLiteStore) leaderboardShortIDs(ctx context.Context, query model.Query) (map[string]string, error) {
	withoutCursor := query
	withoutCursor.Cursor = ""
	where, arguments, err := buildWhere(withoutCursor)
	if err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, "SELECT DISTINCT key_id FROM events "+where, arguments...)
	if err != nil {
		return nil, fmt.Errorf("query leaderboard key identities: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var fullIDs []string
	for rows.Next() {
		var keyID string
		if err := rows.Scan(&keyID); err != nil {
			return nil, fmt.Errorf("scan leaderboard key identity: %w", err)
		}
		fullIDs = append(fullIDs, keyID)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read leaderboard key identities: %w", err)
	}
	return model.ShortKeyIDs(fullIDs)
}

func (s *SQLiteStore) leaderboardTotal(ctx context.Context, query model.Query, sort model.LeaderboardSort) (int64, error) {
	withoutCursor := query
	withoutCursor.Cursor = ""
	where, arguments, err := buildWhere(withoutCursor)
	if err != nil {
		return 0, err
	}
	expression := "COALESCE(SUM(total_tokens),0)"
	if sort == model.LeaderboardSortCost {
		expression = "COALESCE(SUM(known_cost_nano),0)"
	}
	var total int64
	if err := s.db.QueryRowContext(ctx, "SELECT "+expression+" FROM events "+where, arguments...).Scan(&total); err != nil {
		return 0, fmt.Errorf("query analytics leaderboard total: %w", err)
	}
	return total, nil
}

func leaderboardCursorMetric(cursor model.Cursor) (any, error) {
	if cursor.SortBy == model.LeaderboardSortCost {
		value, err := model.ParseNanoUSD(cursor.Metric)
		return int64(value), err
	}
	return strconv.ParseInt(cursor.Metric, 10, 64)
}

func percentage(value, total int64) string {
	if total <= 0 || value <= 0 {
		return "0"
	}
	numerator := new(big.Int).Mul(big.NewInt(value), big.NewInt(100))
	ratio := new(big.Rat).SetFrac(numerator, big.NewInt(total))
	text := ratio.FloatString(9)
	return strings.TrimRight(strings.TrimRight(text, "0"), ".")
}

func optionalPercentage(value, total int64) *string {
	if total == 0 {
		return nil
	}
	numerator := new(big.Int).Mul(big.NewInt(value), big.NewInt(100))
	result := new(big.Rat).SetFrac(numerator, big.NewInt(total)).FloatString(18)
	result = strings.TrimRight(strings.TrimRight(result, "0"), ".")
	if point := strings.IndexByte(result, '.'); point >= 0 && len(result)-point-1 > 2 {
		result = new(big.Rat).SetFrac(numerator, big.NewInt(total)).FloatString(2)
		result = strings.TrimRight(strings.TrimRight(result, "0"), ".")
	}
	return &result
}

// optionalCacheReadRate uses only rows with an exact token breakdown. This lets
// mixed-provider ranges retain cache data from providers that reported it.
func optionalCacheReadRate(cacheRead, input int64) *string {
	return optionalPercentage(cacheRead, input)
}

func optionalPercentageFixed(value, total int64, decimals int) *string {
	if total == 0 {
		return nil
	}
	numerator := new(big.Int).Mul(big.NewInt(value), big.NewInt(100))
	result := new(big.Rat).SetFrac(numerator, big.NewInt(total)).FloatString(decimals)
	return &result
}

func decimalRatio(numerator, denominator int64) string {
	if numerator == 0 || denominator == 0 {
		return "0"
	}
	result := new(big.Rat).SetFrac(big.NewInt(numerator), big.NewInt(denominator)).FloatString(18)
	return strings.TrimRight(strings.TrimRight(result, "0"), ".")
}

func decimalProductsRatio(numeratorA, numeratorB, denominatorA, denominatorB int64) string {
	if numeratorA == 0 || numeratorB == 0 || denominatorA == 0 || denominatorB == 0 {
		return "0"
	}
	numerator := new(big.Int).Mul(big.NewInt(numeratorA), big.NewInt(numeratorB))
	denominator := new(big.Int).Mul(big.NewInt(denominatorA), big.NewInt(denominatorB))
	result := new(big.Rat).SetFrac(numerator, denominator).FloatString(18)
	return strings.TrimRight(strings.TrimRight(result, "0"), ".")
}

func buildWhere(query model.Query) (string, []any, error) {
	clauses := []string{"requested_at_ns >= ?", "requested_at_ns < ?"}
	arguments := []any{query.Start.UnixNano(), query.End.UnixNano()}
	if len(query.KeyIDs) != 0 {
		clauses = append(clauses, inClause("key_id", len(query.KeyIDs)))
		for _, keyID := range query.KeyIDs {
			arguments = append(arguments, keyID)
		}
	}
	columns := map[string]string{
		"provider": "provider", "model": "model", "credential_id": "credential_id",
		"endpoint_class": "endpoint_class", "auth_type": "auth_type",
		"service_tier": "COALESCE(service_tier_used, service_tier_requested)",
		"error_class":  "error_class", "status_code": "upstream_status_code",
		"token_quality": "token_quality", "session_id": "session_id",
	}
	for _, name := range sortedFilterNames(query.Filters) {
		raw := query.Filters[name]
		if name == "success" || name == "generated" {
			var value bool
			if err := json.Unmarshal(raw, &value); err != nil {
				return "", nil, fmt.Errorf("decode %s filter: %w", name, err)
			}
			column := name
			if name == "success" {
				column = "succeeded"
				if query.Operation == model.OperationEvents {
					column = "(" + model.EventOutcomeSQL + " <> 'failed')"
				}
			}
			clauses = append(clauses, column+" = ?")
			arguments = append(arguments, value)
			continue
		}
		if name == "outcome" {
			var value string
			if err := json.Unmarshal(raw, &value); err != nil {
				return "", nil, err
			}
			clauses = append(clauses, model.EventOutcomeSQL+" = ?")
			arguments = append(arguments, value)
			continue
		}
		if name == "result" {
			var value string
			if err := json.Unmarshal(raw, &value); err != nil {
				return "", nil, fmt.Errorf("decode result filter: %w", err)
			}
			column := "succeeded"
			if query.Operation == model.OperationEvents {
				column = "(" + model.EventOutcomeSQL + " <> 'failed')"
			}
			clauses = append(clauses, column+" = ?")
			arguments = append(arguments, value == "success")
			continue
		}
		if name == "source" {
			var values []string
			if err := json.Unmarshal(raw, &values); err != nil {
				var value string
				if errScalar := json.Unmarshal(raw, &value); errScalar != nil {
					return "", nil, fmt.Errorf("decode source filter: %w", err)
				}
				values = []string{value}
			}
			var sourceClauses []string
			var batchIDs []string
			for _, value := range values {
				switch value {
				case "native":
					sourceClauses = append(sourceClauses, "import_batch_id IS NULL")
				case "import":
					sourceClauses = append(sourceClauses, "import_batch_id IS NOT NULL")
				default:
					batchIDs = append(batchIDs, value)
				}
			}
			if len(batchIDs) != 0 {
				sourceClauses = append(sourceClauses, inClause("import_batch_id", len(batchIDs)))
				for _, batchID := range batchIDs {
					arguments = append(arguments, batchID)
				}
			}
			clauses = append(clauses, "("+strings.Join(sourceClauses, " OR ")+")")
			continue
		}
		column, ok := columns[name]
		if !ok {
			return "", nil, fmt.Errorf("unsupported store filter %q", name)
		}
		var values []any
		if name == "status_code" {
			var parsed []int
			if err := json.Unmarshal(raw, &parsed); err != nil {
				return "", nil, fmt.Errorf("decode status filter: %w", err)
			}
			for _, value := range parsed {
				values = append(values, value)
			}
		} else {
			var parsed []string
			if err := json.Unmarshal(raw, &parsed); err != nil {
				return "", nil, fmt.Errorf("decode %s filter: %w", name, err)
			}
			for _, value := range parsed {
				values = append(values, value)
				if name == "session_id" {
					// Equalities on the indexed column avoid a substring scan. A raw ID
					// deliberately finds matching conversations across every known source.
					for _, source := range model.SessionSources {
						values = append(values, source+":"+value)
					}
				}
			}
		}
		clauses = append(clauses, inClause(column, len(values)))
		arguments = append(arguments, values...)
	}
	return "WHERE " + strings.Join(clauses, " AND "), arguments, nil
}

func buildRollupWhere(query model.Query, startColumn, endColumn string) (string, []any, error) {
	// Keep the grain predicate explicit so SQLite can use the composite
	// (grain,bucket_start_ns) range index instead of scanning both prefixes.
	clauses := []string{startColumn + " >= ?", endColumn + " <= ?", "grain IN ('hourly','daily')"}
	arguments := []any{query.Start.UnixNano(), query.End.UnixNano()}
	if len(query.KeyIDs) != 0 {
		clauses = append(clauses, inClause("key_id", len(query.KeyIDs)))
		for _, keyID := range query.KeyIDs {
			arguments = append(arguments, keyID)
		}
	}
	columns := map[string]string{
		"provider": "provider", "model": "model", "credential_id": "credential_id",
		"endpoint_class": "endpoint_class", "auth_type": "auth_type", "service_tier": "service_tier",
		"error_class": "error_class", "status_code": "status_code", "token_quality": "token_quality",
	}
	for _, name := range sortedFilterNames(query.Filters) {
		raw := query.Filters[name]
		if name == "generated" {
			return "", nil, fmt.Errorf("generated filtering is unavailable after raw-event retention")
		}
		if name == "success" {
			var value bool
			if err := json.Unmarshal(raw, &value); err != nil {
				return "", nil, fmt.Errorf("decode success filter: %w", err)
			}
			clauses = append(clauses, "succeeded = ?")
			arguments = append(arguments, value)
			continue
		}
		column, ok := columns[name]
		if !ok {
			return "", nil, fmt.Errorf("unsupported retained store filter %q", name)
		}
		var values []any
		if name == "status_code" {
			var parsed []int
			if err := json.Unmarshal(raw, &parsed); err != nil {
				return "", nil, fmt.Errorf("decode status filter: %w", err)
			}
			for _, value := range parsed {
				values = append(values, value)
			}
		} else {
			var parsed []string
			if err := json.Unmarshal(raw, &parsed); err != nil {
				return "", nil, fmt.Errorf("decode %s filter: %w", name, err)
			}
			for _, value := range parsed {
				values = append(values, value)
			}
		}
		clauses = append(clauses, inClause(column, len(values)))
		arguments = append(arguments, values...)
	}
	return "WHERE " + strings.Join(clauses, " AND "), arguments, nil
}

func sortedFilterNames(filters map[string]json.RawMessage) []string {
	names := make([]string, 0, len(filters))
	for name := range filters {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

func inClause(column string, count int) string {
	return column + " IN (" + strings.TrimSuffix(strings.Repeat("?,", count), ",") + ")"
}

func dimensionExpression(dimension string) (string, bool) {
	expressions := map[string]string{
		"provider": "provider", "model": "model", "credential": "COALESCE(credential_id, 'Unknown')",
		"key": "key_id", "endpoint": "endpoint_class", "failure": "COALESCE(error_class, 'success')",
		"latency":      "CASE WHEN latency_ms < 100 THEN '<100ms' WHEN latency_ms < 500 THEN '100-499ms' WHEN latency_ms < 1000 THEN '500-999ms' ELSE '1000ms+' END",
		"cache":        "CASE WHEN cache_read_tokens > 0 THEN 'cached' ELSE 'uncached' END",
		"service_tier": "COALESCE(service_tier_used, service_tier_requested, 'Unknown')",
		"source":       "CASE WHEN import_batch_id IS NULL THEN 'native' ELSE 'import' END",
	}
	expression, ok := expressions[dimension]
	return expression, ok
}

type eventScanner interface {
	Scan(...any) error
}

func scanEvent(rows eventScanner) (model.Event, error) {
	var event model.Event
	var requestedNS int64
	var requestQuality, tokenQuality string
	var modelOriginal, requestedAlias, authType, credentialID, credentialAlgorithm, sessionDigest sql.NullString
	var status sql.NullInt64
	var errorClass, tierRequested, tierUsed, priceRuleID, priceSource, importBatchID sql.NullString
	var ttft, generation, firstTokenLatency, providerLatency, routingTime sql.NullInt64
	var knownCost sql.NullInt64
	var clientMethod, clientPath, upstreamMethod, upstreamURL, usageRaw, errorBody, proxyError sql.NullString
	var receivedNS, sentNS, respondedNS, proxyStatus sql.NullInt64
	var outputTiming, reasoningEffort, requestedReasoningEffort sql.NullString
	var stream sql.NullBool
	var credits, breakdown, sessionID, outcome, failureHop, cancellationSource sql.NullString
	var creditRate sql.NullInt64
	err := rows.Scan(&event.SchemaVersion, &event.AttemptID, &event.ProxyRequestID, &requestQuality,
		&event.KeyID, &requestedNS, &event.Provider, &event.ExecutorType, &event.Model, &modelOriginal, &requestedAlias,
		&event.EndpointClass, &authType, &credentialID, &credentialAlgorithm, &event.Succeeded,
		&status, &errorClass, &event.LatencyMS, &ttft, &tierRequested, &tierUsed, &event.Generated,
		&event.Tokens.Input, &event.Tokens.Output, &event.Tokens.Reasoning, &event.Tokens.Cached,
		&event.Tokens.CacheRead, &event.Tokens.CacheCreation, &event.Tokens.Total,
		&event.Tokens.Schema, &tokenQuality, &knownCost, &event.UnpricedTokens,
		&priceRuleID, &priceSource, &importBatchID, &generation,
		&clientMethod, &clientPath, &receivedNS, &upstreamMethod, &upstreamURL, &sentNS,
		&usageRaw, &errorBody, &proxyStatus, &proxyError, &respondedNS, &firstTokenLatency, &providerLatency, &routingTime, &sessionDigest, &outputTiming, &stream, &reasoningEffort, &requestedReasoningEffort, &credits, &creditRate, &breakdown, &sessionID, &outcome, &failureHop, &cancellationSource, &event.SessionCaptured)
	if err != nil {
		return model.Event{}, fmt.Errorf("scan analytics event: %w", err)
	}
	event.Outcome = outcome.String
	event.FailureHop = scanNullableString(failureHop)
	event.CancellationSource = scanNullableString(cancellationSource)
	event.SessionID = scanNullableString(sessionID)
	if event.SessionID != nil {
		id, source := model.SplitSessionIdentity(*event.SessionID)
		if model.IsDerivedSessionIdentity(*event.SessionID) {
			source = "derived"
		}
		event.SessionID = &id
		if source != "" {
			event.SessionSource = &source
		}
	}
	if breakdown.Valid {
		event.PricingBreakdown = &model.PricingBreakdown{}
		if err := json.Unmarshal([]byte(breakdown.String), event.PricingBreakdown); err != nil {
			return model.Event{}, fmt.Errorf("decode pricing breakdown: %w", err)
		}
	}
	event.ProviderCredits = scanNullableString(credits)
	if creditRate.Valid {
		rate := model.NanoUSD(creditRate.Int64)
		event.PriceUSDPerCredit = &rate
	}
	if stream.Valid {
		event.Stream = &stream.Bool
	}
	event.ReasoningEffort = scanNullableString(reasoningEffort)
	event.RequestedReasoningEffort = scanNullableString(requestedReasoningEffort)
	if outputTiming.Valid {
		event.OutputTiming = &model.OutputTiming{}
		if err := json.Unmarshal([]byte(outputTiming.String), event.OutputTiming); err != nil || event.OutputTiming.Validate() != nil {
			// Optional telemetry must not hide the request's accounting record.
			event.OutputTiming = nil
		}
	}
	if routingTime.Valid {
		event.RoutingTimeMS = &routingTime.Int64
	}
	event.ClientMethod = scanNullableString(clientMethod)
	event.ClientPath = scanNullableString(clientPath)
	event.ReceivedAt = scanNullableTime(receivedNS)
	event.UpstreamMethod = scanNullableString(upstreamMethod)
	event.UpstreamURL = scanNullableString(upstreamURL)
	event.UpstreamSentAt = scanNullableTime(sentNS)
	if usageRaw.Valid && usageRaw.String != "" {
		raw := model.RawJSON(usageRaw.String)
		event.UpstreamUsageRaw = &raw
	}
	event.UpstreamErrorBody = scanNullableString(errorBody)
	if proxyStatus.Valid {
		value := int(proxyStatus.Int64)
		event.ProxyStatusCode = &value
	}
	event.ProxyError = scanNullableString(proxyError)
	event.RespondedAt = scanNullableTime(respondedNS)
	event.RequestIDQuality = model.RequestIDQuality(requestQuality)
	event.RequestedAt = time.Unix(0, requestedNS).UTC()
	event.ModelOriginal = scanNullableString(modelOriginal)
	event.RequestedAlias = scanNullableString(requestedAlias)
	event.AuthType = scanNullableString(authType)
	event.CredentialID = scanNullableString(credentialID)
	event.CredentialIDAlgorithm = scanNullableString(credentialAlgorithm)
	event.SessionDigest = scanNullableString(sessionDigest)
	event.ErrorClass = scanNullableString(errorClass)
	event.ServiceTierRequested = scanNullableString(tierRequested)
	event.ServiceTierUsed = scanNullableString(tierUsed)
	if priceRuleID.Valid {
		event.PriceRuleID = priceRuleID.String
	}
	if priceSource.Valid {
		event.PriceSource = priceSource.String
	}
	if importBatchID.Valid {
		event.ImportBatchID = importBatchID.String
		event.Source = "import"
	} else {
		event.Source = "native"
	}
	event.Tokens.Quality = model.TokenQuality(tokenQuality)
	if knownCost.Valid {
		value := model.NanoUSD(knownCost.Int64)
		event.KnownCost = &value
	}
	if status.Valid {
		value := int(status.Int64)
		event.UpstreamStatusCode = &value
	}
	if firstTokenLatency.Valid {
		event.FirstTokenLatencyMS = &firstTokenLatency.Int64
	}
	if providerLatency.Valid {
		event.ProviderLatencyMS = &providerLatency.Int64
	}
	if generation.Valid {
		event.GenerationTimeMS = &generation.Int64
	}
	if ttft.Valid {
		value := ttft.Int64
		event.TimeToFirstTokenMS = &value
	}
	model.ClassifyEvent(&event)
	return event, nil
}

func scanNullableTime(value sql.NullInt64) *time.Time {
	if !value.Valid {
		return nil
	}
	at := time.Unix(0, value.Int64).UTC()
	return &at
}

func combineQuality(current, next model.TokenQuality) model.TokenQuality {
	if current == model.TokenQualityMissing || next == model.TokenQualityMissing {
		return model.TokenQualityMissing
	}
	if current == model.TokenQualityEstimated || next == model.TokenQualityEstimated {
		return model.TokenQualityEstimated
	}
	return model.TokenQualityExact
}

func responseMeta(query model.Query) model.ResponseMeta {
	return model.ResponseMeta{SchemaVersion: query.SchemaVersion, Range: model.Range{Start: query.Start, End: query.End, TimeZone: query.TimeZone}}
}

func (s *SQLiteStore) decodeCursor(value string) (model.Cursor, error) {
	if s.config.CursorCodec == nil {
		return model.Cursor{}, fmt.Errorf("cursor codec is not configured")
	}
	return s.config.CursorCodec.Decode(value)
}

func (s *SQLiteStore) validateQuery(query *model.Query, operation model.Operation) error {
	if query == nil || query.Operation != operation {
		return fmt.Errorf("analytics query operation must be %s", operation)
	}
	if err := query.Validate(); err != nil {
		return err
	}
	if query.Cursor != "" {
		return query.ValidateCursor(s.config.CursorCodec, model.CursorTransportBody)
	}
	return nil
}

func (s *SQLiteStore) encodeCursor(cursor model.Cursor) (string, error) {
	if s.config.CursorCodec == nil {
		return "", fmt.Errorf("cursor codec is not configured")
	}
	return s.config.CursorCodec.Encode(cursor)
}
