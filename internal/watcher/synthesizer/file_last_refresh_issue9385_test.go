package synthesizer

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestSynthesizeAuthFileHydratesLastRefreshedAt_Issue9385(t *testing.T) {
	dir := t.TempDir()
	wantRefresh := time.Date(2026, time.December, 28, 2, 0, 0, 0, time.UTC)
	fullPath := filepath.Join(dir, "codex-user@example.com-plus.json")
	raw := []byte(`{"type":"codex","email":"user@example.com","access_token":"tok","refresh_token":"rt","last_refresh":"` + wantRefresh.Format(time.RFC3339) + `"}`)
	if errWrite := os.WriteFile(fullPath, raw, 0o600); errWrite != nil {
		t.Fatalf("WriteFile() error = %v", errWrite)
	}

	sctx := &SynthesisContext{
		AuthDir:     dir,
		Now:         time.Date(2026, time.December, 28, 3, 0, 0, 0, time.UTC),
		IDGenerator: NewStableIDGenerator(),
	}

	auths, errSynth := SynthesizeAuthFile(sctx, fullPath, raw)
	if errSynth != nil {
		t.Fatalf("SynthesizeAuthFile() error = %v", errSynth)
	}
	if len(auths) != 1 {
		t.Fatalf("len(SynthesizeAuthFile()) = %d, want 1", len(auths))
	}
	if !auths[0].LastRefreshedAt.Equal(wantRefresh) {
		t.Fatalf("SynthesizeAuthFile().LastRefreshedAt = %v, want %v", auths[0].LastRefreshedAt, wantRefresh)
	}

	listed, errList := NewFileSynthesizer().Synthesize(sctx)
	if errList != nil {
		t.Fatalf("FileSynthesizer.Synthesize() error = %v", errList)
	}
	if len(listed) != 1 || !listed[0].LastRefreshedAt.Equal(wantRefresh) {
		t.Fatalf("FileSynthesizer.Synthesize() LastRefreshedAt = %v, want %v", listed, wantRefresh)
	}
}
