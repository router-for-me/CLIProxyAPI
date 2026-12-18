package wire

import (
	"bytes"
	"math"
	"reflect"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi/v2/pb"
	"google.golang.org/protobuf/proto"
)

func TestV2BoundsAndReuse(t *testing.T) {
	f := &Frame{Segments: [][]byte{{0, 1, 2}}}
	r := &pb.SegmentRef{Index: proto.Uint32(0), Offset: proto.Uint64(1), Length: proto.Uint64(2)}
	view, err := Resolve(f, r)
	if err != nil || !bytes.Equal(view.Clone(), []byte{1, 2}) {
		t.Fatal(err)
	}
	for _, n := range []uint64{2, math.MaxUint64} {
		r.Offset = proto.Uint64(n)
		if _, e := Resolve(f, r); e == nil {
			t.Fatal("accepted invalid span")
		}
	}
	f.Expire()
	if view.Clone() != nil {
		t.Fatal("view outlived frame")
	}
	if !AllowReuse(Key{Plugin, 28}, "Body") || AllowReuse(Key{Host, 28}, "Body") || AllowReuse(Key{Plugin, 28}, "StorageJSON") {
		t.Fatal("bad reuse permission")
	}
}
func TestV2Values(t *testing.T) {
	type packet struct {
		Big                            uint64
		Headers                        map[string][]string
		Meta                           map[string]any
		Body, Original, Empty, Missing []byte
		At                             time.Time
	}
	body := []byte{0, 255, 0}
	in := packet{1<<63 + 1, map[string][]string{"a": {"b", "c"}}, map[string]any{"x": map[string]any{}, "y": nil}, body, body, []byte{}, nil, time.Unix(10, 1).UTC()}
	f, err := Encode(Key{Plugin, 24}, Request, in)
	if err != nil {
		t.Fatal(err)
	}
	if len(f.Segments) != 2 {
		t.Fatalf("segments %d", len(f.Segments))
	}
	var out packet
	if err = Decode(f, &out); err != nil || !reflect.DeepEqual(in, out) {
		t.Fatalf("decode: %+v %v", out, err)
	}
	body[0] = 99
	if out.Body[0] != 0 {
		t.Fatal("result escaped without ownership")
	}
}
