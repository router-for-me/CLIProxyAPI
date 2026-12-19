package auth

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestFileCooldownStateStoreSkipsUnreadableFile(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "corrupt.cds"), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	good := `{"version":1,"records":[{"auth_id":"auth.json","provider":"codex","model":"gpt-6.2-sol","next_retry_after":"` +
		time.Now().Add(time.Hour).UTC().Format(time.RFC3339) + `","updated_at":"` + time.Now().UTC().Format(time.RFC3339) + `"}]}`
	if err := os.WriteFile(filepath.Join(dir, "good.cds"), []byte(good), 0o600); err != nil {
		t.Fatal(err)
	}

	records, err := NewFileCooldownStateStore(dir).Load(context.Background())
	if err != nil {
		t.Fatalf("Load returned an error for one corrupt file: %v", err)
	}
	if len(records) != 1 || records[0].AuthID != "auth.json" {
		t.Fatalf("records = %+v, want the valid file's record", records)
	}
}
