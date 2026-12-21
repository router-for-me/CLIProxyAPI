package pluginhost

import "testing"

func TestV2StableBody(t *testing.T) {
	src := []byte("x")
	for _, tc := range []struct{ binary, stable bool }{{false, false}, {true, false}, {true, true}, {false, true}} {
		got := bodyForCall(src, tc.binary, tc.stable)
		if (&got[0] == &src[0]) != (tc.binary && tc.stable) {
			t.Fatal(tc)
		}
	}
}
