package pluginhost

import (
	"unicode/utf8"

	wire "github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi/v2"
	"google.golang.org/protobuf/encoding/protowire"
)

// The two hottest projections have only text, a flag and up to three segments.
// Write the same protobuf record directly, without allocating a Value tree per frame.
// TestV2TransformFastPath compares the result against the generated field projection.
func encodeTransform(k wire.Key, from, to, model string, stream bool, original, translated, body []byte) (*wire.Frame, error) {
	if !utf8.ValidString(from) || !utf8.ValidString(to) || !utf8.ValidString(model) {
		return nil, wire.ErrInvalid
	}
	const prefix = 11
	meta := make([]byte, prefix, prefix+224+len(from)+len(to)+len(model))
	f := &wire.Frame{Key: k, Kind: wire.Request, Segments: make([][]byte, 0, 3)}
	field := func(name string, size int) {
		n := 1 + protowire.SizeBytes(len(name)) + 1 + protowire.SizeBytes(size)
		meta = protowire.AppendTag(meta, 1, protowire.BytesType)
		meta = protowire.AppendVarint(meta, uint64(n))
		meta = protowire.AppendString(protowire.AppendTag(meta, 1, protowire.BytesType), name)
		meta = protowire.AppendVarint(protowire.AppendTag(meta, 2, protowire.BytesType), uint64(size))
	}
	text := func(name, value string) {
		field(name, 1+protowire.SizeBytes(len(value)))
		meta = protowire.AppendString(protowire.AppendTag(meta, 6, protowire.BytesType), value)
	}
	text("FromFormat", from)
	text("ToFormat", to)
	text("Model", model)
	field("Stream", 2)
	meta = protowire.AppendVarint(protowire.AppendTag(meta, 2, protowire.VarintType), protowire.EncodeBool(stream))
	segment := func(name string, b []byte) {
		if b == nil {
			return
		}
		i := len(f.Segments)
		for j, s := range f.Segments {
			if len(b) > 0 && len(s) == len(b) && &s[0] == &b[0] {
				i = j
				break
			}
		}
		if i == len(f.Segments) {
			f.Segments = append(f.Segments, b)
		}
		var tmp [16]byte
		ref := protowire.AppendVarint(protowire.AppendTag(tmp[:0], 1, protowire.VarintType), uint64(i))
		ref = protowire.AppendVarint(protowire.AppendTag(ref, 2, protowire.VarintType), 0)
		ref = protowire.AppendVarint(protowire.AppendTag(ref, 3, protowire.VarintType), uint64(len(b)))
		field(name, 1+protowire.SizeBytes(len(ref)))
		meta = protowire.AppendBytes(protowire.AppendTag(meta, 7, protowire.BytesType), ref)
	}
	segment("OriginalRequest", original)
	segment("TranslatedRequest", translated)
	segment("Body", body)
	size := uint64(len(meta) - prefix)
	start := prefix - 1 - protowire.SizeVarint(size)
	header := protowire.AppendTag(meta[start:start], 1, protowire.BytesType)
	_ = protowire.AppendVarint(header, size)
	f.Meta = meta[start:]
	if len(f.Segments) == 0 {
		f.Segments = nil
	}
	return f, nil
}
