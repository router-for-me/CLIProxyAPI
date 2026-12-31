package pluginhost

import "testing"

func TestV2EntryMatrix(t *testing.T) {
	for _, x := range []struct {
		v2, v1 bool
		want   uint32
	}{{true, true, 2}, {true, false, 2}, {false, true, 1}, {false, false, 0}} {
		v, e := chooseEntry(x.v2, x.v1)
		if v != x.want || (e != nil) != (x.want == 0) {
			t.Fatal(x, v, e)
		}
	}
}
