package auth

import "testing"

func TestCredentialRetryWindows(t *testing.T) {
	for _, tc := range []struct {
		name           string
		metadata       map[string]any
		fallback, want int
	}{
		{"inherit", nil, 3, 3},
		{"negative default", nil, -1, 0},
		{"explicit zero", map[string]any{"request_retry": 0}, 4, 0},
		{"legacy field", map[string]any{"request-retry": 2}, 1, 2},
		{"negative override", map[string]any{"request_retry": -1}, 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := &Auth{Metadata: tc.metadata}
			if got := EffectiveRequestRetryLimit(a, tc.fallback); got != tc.want {
				t.Fatalf("limit = %d, want %d", got, tc.want)
			}
			if !RequestRetryRoundAllowed(a, 0, tc.fallback) || !RequestRetryRoundAllowed(a, tc.want, tc.fallback) || RequestRetryRoundAllowed(a, tc.want+1, tc.fallback) {
				t.Fatal("retry window must include the initial and last allowed round")
			}
		})
	}
}
