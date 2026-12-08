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
