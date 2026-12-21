package native

import (
	"testing"

	wire "github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi/v2"
)

func TestV2ReplyCommit(t *testing.T) {
	k := wire.Key{Direction: wire.Plugin, ID: 24}
	n := 0
	r := func() (*wire.Frame, error) { n++; return &wire.Frame{Kind: wire.Success}, nil }
	id := Begin(k, func(*wire.Frame) error { return nil })
	if Reply(id, r) != 0 || Reply(id, r) == 0 || Finish(id, 0) == nil || Reply(id, r) == 0 || n != 1 {
		t.Fatalf("duplicate or late reply accepted: %d", n)
	}
	if Finish(Begin(k, nil), 0) == nil {
		t.Fatal("missing result accepted")
	}
	if err := Finish(Begin(wire.Key{Direction: wire.Host, ID: 11}, nil), 0); err != nil {
		t.Fatal(err)
	}
}
func TestV2LeaseLifetime(t *testing.T) {
	b := []byte("borrowed")
	l, e := Pin(&wire.Frame{Segments: [][]byte{b}})
	if e != nil {
		t.Fatal(e)
	}
	l.Close()
	l.Close()
	if l.frame != nil {
		t.Fatal("still retained")
	}
}
