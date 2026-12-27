package opencode

import "testing"

func TestAllowedAPICallPathRejectsNetworkPathReferences(t *testing.T) {
	unsafe := []string{
		"//evil.example/zen/go/v1/usage",
		"//evil.example/inference/go/v1/usage",
		"//evil.example/console/api/policies/current-budgets",
		"///evil.example/zen/go/v1/usage",
		`\\evil.example\zen\go\v1\usage`,
		"https://evil.example/zen/go/v1/usage",
		"zen/go/v1/usage",
	}
	for _, target := range unsafe {
		if IsUsageAPICallPath(target) {
			t.Fatalf("IsUsageAPICallPath(%q) = true, want false", target)
		}
		if AllowedAPICallPath("", target) || AllowedAPICallPath("/console", target) {
			t.Fatalf("AllowedAPICallPath accepted unsafe target %q", target)
		}
	}
	if !AllowedAPICallPath("", "/zen/go/v1/usage") || !AllowedAPICallPath("/console", "/console/api/policies/current-budgets") {
		t.Fatal("AllowedAPICallPath rejected a valid allowlisted path")
	}
	if AllowedAPICallPath("//evil.example/console", "/console/api/policies/current-budgets") {
		t.Fatal("AllowedAPICallPath accepted a network-path server prefix")
	}
}
