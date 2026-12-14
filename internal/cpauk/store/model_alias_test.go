package store

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/cpauk/aggregate"
)

func TestSQLitePricingAliasesPersistAcrossRestart(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "analytics.db")
	book := aggregate.PriceBook{ModelAliases: []aggregate.ModelAlias{{Pattern: "alias-*", Target: "target-model"}}}
	database, err := Open(ctx, Config{Path: path, MaxStorageBytes: 64 << 20})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.UpdatePriceBook(ctx, book); err != nil {
		t.Fatal(err)
	}
	if err := database.Close(ctx); err != nil {
		t.Fatal(err)
	}
	database, err = Open(ctx, Config{Path: path, MaxStorageBytes: 64 << 20})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close(ctx)
	got, err := database.PriceBook(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.ModelAliases) != 1 || got.ResolveModel("", "alias-one") != "target-model" {
		t.Fatalf("aliases after restart=%+v", got.ModelAliases)
	}
}
