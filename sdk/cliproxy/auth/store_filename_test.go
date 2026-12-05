package auth

import (
	"os"
	"path/filepath"
	"testing"
)

func TestEnsureAuthJSONFileName(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{name: "empty", in: "", want: ""},
		{name: "whitespace", in: "   ", want: ""},
		{name: "bare numeric id", in: "350086000118450207", want: "350086000118450207.json"},
		{name: "bare dashed id", in: "step-4dfe33e3", want: "step-4dfe33e3.json"},
		{name: "already lowercase json", in: "xiaoyiwork-1.json", want: "xiaoyiwork-1.json"},
		{name: "already uppercase json", in: "xiaoyiwork-1.JSON", want: "xiaoyiwork-1.JSON"},
		{name: "nested relative id", in: filepath.Join("team", "step-4dfe33e3"), want: filepath.Join("team", "step-4dfe33e3.json")},
		{name: "dot preserved", in: ".", want: "."},
		{name: "dotdot preserved", in: "..", want: ".."},
		{name: "trailing slash preserved", in: "team/", want: "team/"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := EnsureAuthJSONFileName(tt.in); got != tt.want {
				t.Fatalf("EnsureAuthJSONFileName(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestResolvePersistedAuthFileName(t *testing.T) {
	baseDir := filepath.Join(t.TempDir(), "auths")

	if got := ResolvePersistedAuthFileName(filepath.Join(baseDir, "350086000118450207.json"), baseDir, "350086000118450207"); got != "350086000118450207.json" {
		t.Fatalf("within baseDir = %q, want 350086000118450207.json", got)
	}
	nested := filepath.Join("team", "step-4dfe33e3.json")
	if got := ResolvePersistedAuthFileName(filepath.Join(baseDir, nested), baseDir, "step-4dfe33e3"); got != nested {
		t.Fatalf("nested within baseDir = %q, want %q", got, nested)
	}
	outside := filepath.Join(t.TempDir(), "custom.json")
	if got := ResolvePersistedAuthFileName(outside, baseDir, "custom"); got != "custom.json" {
		t.Fatalf("outside baseDir = %q, want custom.json", got)
	}
	if got := ResolvePersistedAuthFileName("", baseDir, "fallback"); got != "fallback.json" {
		t.Fatalf("empty path fallback = %q, want fallback.json", got)
	}
}

func TestResolveExistingPluginAuthFileName(t *testing.T) {
	dir := t.TempDir()
	if errWrite := os.WriteFile(filepath.Join(dir, "xiaoyiwork-350086000118450207.json"), []byte(`{"type":"xiaoyiwork","uid":"350086000118450207","email":"a@example.com"}`), 0o600); errWrite != nil {
		t.Fatal(errWrite)
	}
	if errWrite := os.WriteFile(filepath.Join(dir, "xiaoyiwork-other.json"), []byte(`{"type":"xiaoyiwork","email":"other@example.com"}`), 0o600); errWrite != nil {
		t.Fatal(errWrite)
	}

	// Direct <provider>-<id>.json match.
	recMatch := &Auth{
		Provider: "xiaoyiwork",
		ID:       "350086000118450207",
		Metadata: map[string]any{"type": "xiaoyiwork", "uid": "350086000118450207"},
	}
	if got := ResolveExistingPluginAuthFileName(dir, recMatch); got != "xiaoyiwork-350086000118450207.json" {
		t.Fatalf("ResolveExistingPluginAuthFileName(match) = %q, want xiaoyiwork-350086000118450207.json", got)
	}

	// Identity conflict on <provider>-<id>.json must NOT adopt mismatched account.
	recConflict := &Auth{
		Provider: "xiaoyiwork",
		ID:       "350086000118450207",
		Metadata: map[string]any{"type": "xiaoyiwork", "email": "different@example.com"},
	}
	if got := ResolveExistingPluginAuthFileName(dir, recConflict); got != "" {
		t.Fatalf("ResolveExistingPluginAuthFileName(conflict) = %q, want empty", got)
	}

	// Unique identity match when filename differs from <provider>-<id>.json.
	recEmail := &Auth{
		Provider: "xiaoyiwork",
		ID:       "step-4dfe33e3",
		Metadata: map[string]any{"type": "xiaoyiwork", "email": "other@example.com"},
	}
	if got := ResolveExistingPluginAuthFileName(dir, recEmail); got != "xiaoyiwork-other.json" {
		t.Fatalf("ResolveExistingPluginAuthFileName(email) = %q, want xiaoyiwork-other.json", got)
	}

	// Numeric uid conflict on <provider>-<id>.json must NOT adopt mismatched account.
	if errWrite := os.WriteFile(filepath.Join(dir, "xiaoyiwork-123.json"), []byte(`{"type":"xiaoyiwork","uid":456}`), 0o600); errWrite != nil {
		t.Fatal(errWrite)
	}
	recNumericConflict := &Auth{
		Provider: "xiaoyiwork",
		ID:       "123",
		Metadata: map[string]any{"type": "xiaoyiwork", "uid": 123},
	}
	if got := ResolveExistingPluginAuthFileName(dir, recNumericConflict); got != "" {
		t.Fatalf("ResolveExistingPluginAuthFileName(numeric uid conflict) = %q, want empty", got)
	}

	// Exact 64-bit numeric uid match via raw JSON must not lose precision.
	if errWrite := os.WriteFile(filepath.Join(dir, "xiaoyiwork-large.json"), []byte(`{"type":"xiaoyiwork","uid":350086000118450209}`), 0o600); errWrite != nil {
		t.Fatal(errWrite)
	}
	recLargeMismatch := &Auth{
		Provider: "xiaoyiwork",
		ID:       "large",
		Metadata: map[string]any{"type": "xiaoyiwork", "uid": int64(350086000118450208)},
	}
	if got := ResolveExistingPluginAuthFileName(dir, recLargeMismatch); got != "" {
		t.Fatalf("ResolveExistingPluginAuthFileName(large int64 mismatch) = %q, want empty", got)
	}
	recLargeMatch := &Auth{
		Provider: "xiaoyiwork",
		ID:       "large",
		Metadata: map[string]any{"type": "xiaoyiwork", "uid": int64(350086000118450209)},
	}
	if got := ResolveExistingPluginAuthFileName(dir, recLargeMatch); got != "xiaoyiwork-large.json" {
		t.Fatalf("ResolveExistingPluginAuthFileName(large int64 match) = %q, want xiaoyiwork-large.json", got)
	}
}
