package antigravitycatalog

import "testing"

func TestNormalizeThinkingLevelInt(t *testing.T) {
	for _, tc := range []struct {
		in   int64
		want string
	}{
		{0, ""},
		{1, "low"},
		{2, "medium"},
		{3, "high"},
		{4, "minimal"},
		{5, "xhigh"},
		{6, "max"},
		{7, "xhigh"},
		{100, "xhigh"},
		{99, ""},
		{101, ""},
		{-1, ""},
	} {
		if got := NormalizeThinkingLevelInt(tc.in); got != tc.want {
			t.Fatalf("NormalizeThinkingLevelInt(%d) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestBareGeminiFamilyIDHelpers(t *testing.T) {
	for _, tc := range []struct {
		id          string
		wantFamily  string
		wantVariant string
		wantOK      bool
		wantIsBare  bool
	}{
		{id: "gemini-4-neon-high", wantFamily: "gemini-4-neon", wantVariant: "high", wantOK: true, wantIsBare: false},
		{id: "gemini-4-neon-xhigh", wantFamily: "gemini-4-neon", wantVariant: "xhigh", wantOK: true, wantIsBare: false},
		{id: "gemini-4-carbon-low", wantFamily: "gemini-4-carbon", wantVariant: "low", wantOK: true, wantIsBare: false},
		{id: "gemini-3.8-flash-tiered", wantFamily: "gemini-3.8-flash", wantVariant: "tiered", wantOK: true, wantIsBare: false},
		{id: "gemini-4-neon", wantOK: false, wantIsBare: true},
		{id: "gemini-3.8-flash", wantOK: false, wantIsBare: true},
		{id: "gemini-4-hydrogen-tiered-high", wantOK: false, wantIsBare: false},
		{id: "gemini-4-hydrogen-tiered", wantFamily: "gemini-4-hydrogen", wantVariant: "tiered", wantOK: true, wantIsBare: false},
		{id: "gemini-3.1-flash-lite", wantOK: false, wantIsBare: true},
		{id: "gemini-high", wantOK: false, wantIsBare: true},
		{id: "claude-opus-5-5-high", wantOK: false, wantIsBare: false},
		{id: "gpt-oss-120b-medium", wantOK: false, wantIsBare: false},
	} {
		family, variant, ok := BareGeminiFamilyID(tc.id)
		if family != tc.wantFamily || variant != tc.wantVariant || ok != tc.wantOK {
			t.Fatalf("BareGeminiFamilyID(%q) = (%q, %q, %v), want (%q, %q, %v)", tc.id, family, variant, ok, tc.wantFamily, tc.wantVariant, tc.wantOK)
		}
		if gotBare := IsBareGeminiFamilyID(tc.id); gotBare != tc.wantIsBare {
			t.Fatalf("IsBareGeminiFamilyID(%q) = %v, want %v", tc.id, gotBare, tc.wantIsBare)
		}
	}
}
