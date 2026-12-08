package helps

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestClaudeUserAgentWithEntrypoint(t *testing.T) {
	cases := []struct {
		ua         string
		entrypoint string
		want       string
	}{
		{"claude-cli/2.1.321 (external, cli)", "sdk-cli", "claude-cli/2.1.321 (external, sdk-cli)"},
		{"claude-cli/2.1.326 (external, cli, agent-sdk/0.3.1)", "sdk-cli", "claude-cli/2.1.326 (external, sdk-cli, agent-sdk/0.3.1)"},
		{"claude-cli/2.1.321 (external, sdk-cli)", "cli", "claude-cli/2.1.321 (external, cli)"},
		{"claude-cli/2.1.321 (external, cli)", "", "claude-cli/2.1.321 (external, cli)"},
		{"custom-client/1.0", "sdk-cli", "custom-client/1.0"},
	}
	for _, tc := range cases {
		if got := ClaudeUserAgentWithEntrypoint(tc.ua, tc.entrypoint); got != tc.want {
			t.Errorf("ClaudeUserAgentWithEntrypoint(%q, %q) = %q, want %q", tc.ua, tc.entrypoint, got, tc.want)
		}
	}
}

func TestParseAndResolveClaudeCloakSystemPromptPrefix(t *testing.T) {
	if got := ParseClaudeCloakSystemPromptPrefixBlocks("   "); len(got) != 0 {
		t.Fatalf("blank input = %#v, want empty", got)
	}
	if got := ParseClaudeCloakSystemPromptPrefixBlocks("[Note] plain text"); !reflect.DeepEqual(got, []string{"[Note] plain text"}) {
		t.Fatalf("plain bracket text = %#v", got)
	}
	if got := ParseClaudeCloakSystemPromptPrefixBlocks(`["b1", "b2"]`); !reflect.DeepEqual(got, []string{"b1", "b2"}) {
		t.Fatalf("json string array = %#v", got)
	}
	if got := ParseClaudeCloakSystemPromptPrefixBlocks(`[{"type":"text","text":"t1"},{"type":"text","text":"t2"}]`); !reflect.DeepEqual(got, []string{"t1", "t2"}) {
		t.Fatalf("json block array = %#v", got)
	}

	dir := t.TempDir()
	path := filepath.Join(dir, "prompt.txt")
	if errWrite := os.WriteFile(path, []byte("v1 prompt"), 0o600); errWrite != nil {
		t.Fatalf("write v1: %v", errWrite)
	}

	// Inline beats file.
	gotInline, errInline := ResolveClaudeCloakSystemPromptPrefix("inline wins", path)
	if errInline != nil || !reflect.DeepEqual(gotInline, []string{"inline wins"}) {
		t.Fatalf("inline precedence got (%#v, %v)", gotInline, errInline)
	}

	// File load and cache reload on mtime/size update.
	gotV1, errV1 := ResolveClaudeCloakSystemPromptPrefix("", path)
	if errV1 != nil || !reflect.DeepEqual(gotV1, []string{"v1 prompt"}) {
		t.Fatalf("v1 got (%#v, %v)", gotV1, errV1)
	}
	if errWrite := os.WriteFile(path, []byte("v2 updated prompt"), 0o600); errWrite != nil {
		t.Fatalf("write v2: %v", errWrite)
	}
	nextTime := time.Now().Add(2 * time.Second)
	if errChtimes := os.Chtimes(path, nextTime, nextTime); errChtimes != nil {
		t.Fatalf("chtimes: %v", errChtimes)
	}
	gotV2, errV2 := ResolveClaudeCloakSystemPromptPrefix("", path)
	if errV2 != nil || !reflect.DeepEqual(gotV2, []string{"v2 updated prompt"}) {
		t.Fatalf("v2 got (%#v, %v)", gotV2, errV2)
	}

	// Directory returns non-regular file error.
	if _, errDir := ResolveClaudeCloakSystemPromptPrefix("", dir); errDir == nil || !strings.Contains(errDir.Error(), "not a regular file") {
		t.Fatalf("expected non-regular file error for directory, got %v", errDir)
	}

	// Oversized file (> 1 MiB) is rejected.
	oversizedPath := filepath.Join(dir, "oversized.txt")
	if errWrite := os.WriteFile(oversizedPath, bytes.Repeat([]byte("a"), maxClaudeCloakSystemPromptPrefixFileBytes+1), 0o600); errWrite != nil {
		t.Fatalf("write oversized file: %v", errWrite)
	}
	if _, errBig := ResolveClaudeCloakSystemPromptPrefix("", oversizedPath); errBig == nil || !strings.Contains(errBig.Error(), "exceeds") {
		t.Fatalf("expected size-cap error for oversized file, got %v", errBig)
	}

}
