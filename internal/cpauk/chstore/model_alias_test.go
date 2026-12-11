package chstore

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/cpauk/aggregate"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/cpauk/model"
)

// TestModelAliasIntakeReprocessAndRollupMerge follows one variant model through
// intake, a reprocess preview and apply, the permanent rollup merge, and alias
// removal: raw events return to their observed model, merged rollups do not.
func TestModelAliasIntakeReprocessAndRollupMerge(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	now := time.Date(2026, 8, 12, 12, 0, 0, 0, time.UTC)
	s := openDiscoveryStore(t, filepath.Join(t.TempDir(), "a.db"), nil, &now)
	event := func(id string, at time.Time, modelID string) model.Event {
		e := c3V2Event(strings.Repeat(id, 32), strings.Repeat(id, 32), strings.Repeat("d", 64), at, true, nil, 0, 0, 10, 20)
		e.Model = modelID
		return e
	}
	day := time.Date(2026, 8, 12, 0, 0, 0, 0, time.UTC)
	retainedEco := event("a", day.Add(4*time.Hour+5*time.Minute), "flash-eco")
	retainedBase := event("b", day.Add(4*time.Hour+10*time.Minute), "flash")
	rawEco := event("c", day.Add(7*time.Hour), "flash-eco")
	if err := s.WriteBatch(ctx, []model.Event{retainedEco, retainedBase, rawEco}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ApplyRetention(ctx, day.Add(6*time.Hour), 1); err != nil {
		t.Fatal(err)
	}

	rate := model.NanoUSD(1_000_000_000)
	book := aggregate.PriceBook{
		Rules:        []aggregate.PricingRule{{ID: "flash", Model: "flash", InputPerMillion: &rate, OutputPerMillion: &rate, CacheReadMultiplier: "1", CacheCreationMultiplier: "1", Source: "test"}},
		ModelAliases: []aggregate.ModelAlias{{Pattern: "flash*", Target: "flash"}},
	}
	if _, err := s.UpdatePriceBook(ctx, book); err != nil {
		t.Fatal(err)
	}
	if stored, err := s.PriceBook(ctx); err != nil || len(stored.ModelAliases) != 1 || stored.ModelAliases[0].Target != "flash" {
		t.Fatalf("aliases did not persist: %+v %v", stored.ModelAliases, err)
	}

	// Intake records a new variant under its target and prices it there.
	live := event("e", day.Add(8*time.Hour), "flash-eco")
	if err := s.WriteBatch(ctx, []model.Event{live}); err != nil {
		t.Fatal(err)
	}
	loaded := loadAliasEvents(t, s, live.AttemptID)
	if loaded[0].Model != "flash" || loaded[0].ModelOriginal == nil || *loaded[0].ModelOriginal != "flash-eco" || loaded[0].PriceRuleID != "flash" {
		t.Fatalf("intake event = model %q original %v rule %q", loaded[0].Model, loaded[0].ModelOriginal, loaded[0].PriceRuleID)
	}

	all := model.Range{Start: time.Unix(0, 0).UTC(), End: time.Date(2200, 1, 1, 0, 0, 0, 0, time.UTC), TimeZone: "UTC"}
	preview, err := s.Reprice(ctx, RepriceOptions{Range: all, DryRun: true, ChunkSize: 100}, nil)
	if err != nil || !preview.Completed {
		t.Fatalf("preview %+v %v", preview, err)
	}
	if len(preview.Changes) != 1 || preview.Changes[0].BeforeModel != "flash-eco" || preview.Changes[0].Model != "flash" || preview.Changes[0].Events != 1 {
		t.Fatalf("preview changes = %+v", preview.Changes)
	}
	mergePreview, err := s.MergeRollupModels(ctx, all, true)
	if err != nil || mergePreview.Merged || mergePreview.Buckets != 1 || len(mergePreview.Changes) != 1 ||
		mergePreview.Changes[0].Model != "flash-eco" || mergePreview.Changes[0].Target != "flash" || mergePreview.Changes[0].Attempts != 1 {
		t.Fatalf("merge preview = %+v %v", mergePreview, err)
	}
	if got := retainedModelAttempts(t, s); got["flash-eco"] != 1 || got["flash"] != 1 {
		t.Fatalf("a dry run must not merge rollups: %v", got)
	}

	if _, err = s.Reprice(ctx, RepriceOptions{Range: all, ChunkSize: 100}, nil); err != nil {
		t.Fatal(err)
	}
	merged, err := s.MergeRollupModels(ctx, all, false)
	if err != nil || !merged.Merged {
		t.Fatalf("merge = %+v %v", merged, err)
	}
	if got := retainedModelAttempts(t, s); len(got) != 1 || got["flash"] != 2 {
		t.Fatalf("merged rollups = %v", got)
	}
	if raw := loadAliasEvents(t, s, rawEco.AttemptID); raw[0].Model != "flash" || raw[0].ModelOriginal == nil {
		t.Fatalf("reprocessed raw event = %q %v", raw[0].Model, raw[0].ModelOriginal)
	}
	dimensions, err := s.Dimensions(ctx, model.Query{SchemaVersion: model.QuerySchemaVersionV2, Operation: model.OperationDimensions, Start: day, End: day.Add(24 * time.Hour), TimeZone: "UTC", Dimension: "model"})
	if err != nil {
		t.Fatal(err)
	}
	if len(dimensions.Rows) != 1 || dimensions.Rows[0].Value != "flash" || dimensions.Rows[0].UpstreamAttempts != 4 {
		t.Fatalf("model dimension across retained and raw history = %+v", dimensions.Rows)
	}
	if again, errAgain := s.MergeRollupModels(ctx, all, false); errAgain != nil || len(again.Changes) != 0 || again.Merged {
		t.Fatalf("a second merge must find nothing: %+v %v", again, errAgain)
	}

	// Removing the alias restores raw events; merged rollups stay merged.
	book.ModelAliases = nil
	if _, err = s.UpdatePriceBook(ctx, book); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Reprice(ctx, RepriceOptions{Range: all, ChunkSize: 100}, nil); err != nil {
		t.Fatal(err)
	}
	if raw := loadAliasEvents(t, s, rawEco.AttemptID); raw[0].Model != "flash-eco" || raw[0].ModelOriginal != nil {
		t.Fatalf("raw event after alias removal = %q %v", raw[0].Model, raw[0].ModelOriginal)
	}
	if got := retainedModelAttempts(t, s); len(got) != 1 || got["flash"] != 2 {
		t.Fatalf("rollup merge must be permanent: %v", got)
	}
}

func loadAliasEvents(t *testing.T, s *Store, attemptID string) []model.Event {
	t.Helper()
	events, err := s.loadEvents(context.Background(), "attempt_id=?", attemptID)
	if err != nil || len(events) != 1 {
		t.Fatalf("load %s: %+v %v", attemptID, events, err)
	}
	return events
}

// retainedModelAttempts sums upstream attempts per model over published rollups.
func retainedModelAttempts(t *testing.T, s *Store) map[string]int64 {
	t.Helper()
	rows, err := s.db.Conn().Query(context.Background(), "SELECT model,toInt64(sum(upstream_attempts)) FROM "+s.table("analytics_rollups")+" FINAL WHERE is_deleted=0 AND "+s.c4bPublishedPredicate()+" GROUP BY model")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	result := map[string]int64{}
	for rows.Next() {
		var name string
		var attempts int64
		if err := rows.Scan(&name, &attempts); err != nil {
			t.Fatal(err)
		}
		result[name] = attempts
	}
	return result
}
