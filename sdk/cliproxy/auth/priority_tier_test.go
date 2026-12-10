package auth

import "testing"

func TestParsePriorityTiers(t *testing.T) {
	cases := map[any]int{"preference": 100, " Reserve ": -100, "normal": 0, "12": 12, float64(-3): -3, 5: 5}
	for in, want := range cases {
		if got, ok := ParsePriority(in); !ok || got != want {
			t.Errorf("ParsePriority(%#v) = %d, %v; want %d", in, got, ok, want)
		}
	}
	for _, in := range []any{"urgent", "", nil, true} {
		if _, ok := ParsePriority(in); ok {
			t.Errorf("ParsePriority(%#v) should fail", in)
		}
	}
}

func TestPriorityTiersOrderSelection(t *testing.T) {
	auths := make([]*Auth, 0, 3)
	for _, tier := range []string{"reserve", "preference", "normal"} {
		a := &Auth{ID: tier}
		ApplyAuthPriorityMetadata(a, map[string]any{"priority": tier})
		auths = append(auths, a)
	}
	if got := highestPriorityAuths(auths); len(got) != 1 || got[0].ID != "preference" {
		t.Fatalf("highest tier = %v", got)
	}
	if got := highestPriorityAuths(auths[2:]); len(got) != 1 || got[0].ID != "normal" {
		t.Fatalf("without preference = %v", got)
	}
}
