package helps

import (
	"testing"

	"github.com/MoeForge/moego/ojson"
)

func TestAntigravityPendingContinuationReplayKey(t *testing.T) {
	if got := AntigravityPendingContinuationReplayKey("scope-a", ""); got != "" {
		t.Fatalf("empty token key = %q, want empty", got)
	}
	if got := AntigravityPendingContinuationReplayKey("scope-a", "   "); got != "" {
		t.Fatalf("whitespace token key = %q, want empty", got)
	}
	k1 := AntigravityPendingContinuationReplayKey("scope-a", "tok-1")
	k2 := AntigravityPendingContinuationReplayKey("  scope-a  ", "  tok-1  ")
	if len(k1) != 64 || k1 != k2 {
		t.Fatalf("trimmed keys mismatched or non-sha256: k1=%q k2=%q", k1, k2)
	}
	kOtherScope := AntigravityPendingContinuationReplayKey("scope-b", "tok-1")
	if k1 == kOtherScope {
		t.Fatalf("different auth scopes collided: %q", k1)
	}
	kOtherToken := AntigravityPendingContinuationReplayKey("scope-a", "tok-2")
	if k1 == kOtherToken {
		t.Fatalf("different tokens collided: %q", k1)
	}
}

func TestAntigravityDocHasContents(t *testing.T) {
	if AntigravityDocHasContents(nil) {
		t.Fatal("nil doc should not have contents")
	}
	if AntigravityDocHasContents(ojson.NewDocString(`{"request":{"continuationToken":"tok-1"}}`)) {
		t.Fatal("compact continuation doc without contents should return false")
	}
	if AntigravityDocHasContents(ojson.NewDocString(`{"request":{"contents":[]}}`)) {
		t.Fatal("empty request.contents array should return false")
	}
	if !AntigravityDocHasContents(ojson.NewDocString(`{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)) {
		t.Fatal("non-empty request.contents should return true")
	}
	if !AntigravityDocHasContents(ojson.NewDocString(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`)) {
		t.Fatal("non-empty top-level contents should return true")
	}
}
