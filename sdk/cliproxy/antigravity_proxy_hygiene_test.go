package cliproxy

import (
	"testing"

	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestCollectAntigravityEgress(t *testing.T) {
	auths := []*coreauth.Auth{
		{ID: "a", Provider: "antigravity"},                                    // bare (no proxy, no global)
		{ID: "b", Provider: "antigravity", ProxyURL: "socks5://1.2.3.4:1080"}, // distinct proxy
		{ID: "c", Provider: "antigravity", ProxyURL: "socks5://1.2.3.4:1080"}, // shares b's proxy
		{ID: "d", Provider: "antigravity", ProxyURL: "direct"},                // explicit direct -> bare
		{ID: "e", Provider: "antigravity", Disabled: true},                    // ignored (disabled)
		{ID: "f", Provider: "gemini"},                                         // ignored (not antigravity)
	}

	bareIDs, counts := collectAntigravityEgress(auths, "")
	bare := map[string]bool{}
	for _, id := range bareIDs {
		bare[id] = true
	}
	if !bare["a"] || !bare["d"] {
		t.Fatalf("expected a and d bare, got %v", bareIDs)
	}
	if bare["b"] || bare["c"] || bare["e"] || bare["f"] {
		t.Fatalf("unexpected bare set %v", bareIDs)
	}
	if counts["proxy:socks5://1.2.3.4:1080"] != 2 {
		t.Fatalf("expected shared proxy count 2, got %d", counts["proxy:socks5://1.2.3.4:1080"])
	}

	// With a global proxy, the two no-proxy-attribute accounts route via global
	// (not bare); explicit "direct" still counts as bare.
	bareIDs2, counts2 := collectAntigravityEgress(auths, "socks5://9.9.9.9:1080")
	bare2 := map[string]bool{}
	for _, id := range bareIDs2 {
		bare2[id] = true
	}
	if bare2["a"] {
		t.Fatalf("with global proxy, account a should route via global, not bare: %v", bareIDs2)
	}
	if !bare2["d"] {
		t.Fatalf("explicit direct account d should remain bare even with global proxy")
	}
	if counts2[antigravityEgressGlobal] != 1 {
		t.Fatalf("expected 1 account on global egress, got %d", counts2[antigravityEgressGlobal])
	}
}
