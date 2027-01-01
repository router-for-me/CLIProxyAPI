package registry

import (
	"context"
	"testing"
)

func TestPublishGeneralCatalogBytesAdditivePreservesMissingModels(t *testing.T) {
	modelsCatalogStore.mu.Lock()
	prev := modelsCatalogStore.data
	modelsCatalogStore.mu.Unlock()
	t.Cleanup(func() {
		modelsCatalogStore.mu.Lock()
		modelsCatalogStore.data = prev
		modelsCatalogStore.mu.Unlock()
	})

	initial := []byte(`{"claude":[{"id":"m-keep","owned_by":"anthropic"},{"id":"m-update","owned_by":"anthropic","display_name":"old"}]}`)
	if _, err := publishGeneralCatalogBytes(initial, false); err != nil {
		t.Fatalf("seed catalog: %v", err)
	}

	incoming := []byte(`{"claude":[{"id":"m-update","owned_by":"anthropic","display_name":"new"},{"id":"m-add","owned_by":"anthropic"}]}`)
	if _, err := publishGeneralCatalogBytes(incoming, true); err != nil {
		t.Fatalf("additive refresh: %v", err)
	}

	got := map[string]string{}
	for _, m := range GetClaudeModels() {
		got[m.ID] = m.DisplayName
	}
	if _, ok := got["m-keep"]; !ok {
		t.Fatalf("additive refresh dropped m-keep: %+v", got)
	}
	if got["m-update"] != "new" {
		t.Fatalf("m-update display_name = %q, want new", got["m-update"])
	}
	if _, ok := got["m-add"]; !ok {
		t.Fatalf("additive refresh missed m-add: %+v", got)
	}

	// Explicit replacement (keepPublishedModels=false) still removes omitted models.
	if _, err := publishGeneralCatalogBytes(incoming, false); err != nil {
		t.Fatalf("explicit replace: %v", err)
	}
	for _, m := range GetClaudeModels() {
		if m.ID == "m-keep" {
			t.Fatal("explicit replacement unexpectedly retained m-keep")
		}
	}
}

func TestGeneralCatalogUpdaterRefreshDoesNotDeadlockAndUsesSourcePolicy(t *testing.T) {
	modelsCatalogStore.mu.Lock()
	prevData := modelsCatalogStore.data
	modelsCatalogStore.mu.Unlock()
	t.Cleanup(func() {
		modelsCatalogStore.mu.Lock()
		modelsCatalogStore.data = prevData
		modelsCatalogStore.mu.Unlock()
	})

	initial := []byte(`{"claude":[{"id":"m-existing","owned_by":"anthropic"}]}`)
	if _, err := publishGeneralCatalogBytes(initial, false); err != nil {
		t.Fatalf("seed catalog: %v", err)
	}
	incoming := []byte(`{"claude":[{"id":"m-new","owned_by":"anthropic"}]}`)

	generalCatalogUpdater.mu.Lock()
	prevFetch := generalCatalogUpdater.fetchWithSource
	prevPublish := generalCatalogUpdater.publish
	prevSeq := generalCatalogUpdater.requestSeq
	prevPubSeq := generalCatalogUpdater.publishedSeq
	prevSource := generalCatalogUpdater.source
	prevGen := generalCatalogUpdater.generation
	generalCatalogUpdater.fetchWithSource = func(_ context.Context, src string) ([]byte, string, error) {
		return incoming, src, nil
	}
	generalCatalogUpdater.publish = publishGeneralCatalogFromUpdater
	generalCatalogUpdater.requestSeq = 0
	generalCatalogUpdater.publishedSeq = 0
	generalCatalogUpdater.source = ""
	generalCatalogUpdater.generation = 0
	generalCatalogUpdater.mu.Unlock()
	t.Cleanup(func() {
		generalCatalogUpdater.mu.Lock()
		generalCatalogUpdater.fetchWithSource = prevFetch
		generalCatalogUpdater.publish = prevPublish
		generalCatalogUpdater.requestSeq = prevSeq
		generalCatalogUpdater.publishedSeq = prevPubSeq
		generalCatalogUpdater.source = prevSource
		generalCatalogUpdater.generation = prevGen
		generalCatalogUpdater.activePublishSource = ""
		generalCatalogUpdater.mu.Unlock()
	})
	u := generalCatalogUpdater

	// Default remote (source == "") must not deadlock and must retain m-existing.
	u.refresh(context.Background(), "", 0)
	seen := map[string]bool{}
	for _, m := range GetClaudeModels() {
		seen[m.ID] = true
	}
	if !seen["m-existing"] || !seen["m-new"] {
		t.Fatalf("default refresh lost models: %+v", seen)
	}

	// Explicit source via refreshOnDemandWithProxy must not deadlock and may remove m-existing.
	if _, err := u.refreshOnDemandWithProxy(context.Background(), "https://example.com/custom.json", "", nil); err != nil {
		t.Fatalf("explicit on-demand refresh error = %v", err)
	}
	seen = map[string]bool{}
	for _, m := range GetClaudeModels() {
		seen[m.ID] = true
	}
	if seen["m-existing"] || !seen["m-new"] {
		t.Fatalf("explicit refresh did not replace catalog: %+v", seen)
	}
}
