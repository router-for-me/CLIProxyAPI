// Package signaturetest provides synthetic envelopes for signature regression tests.
package signaturetest

import (
	"github.com/MoeForge/moego/base64"
	"google.golang.org/protobuf/encoding/protowire"
)

// GeminiTinkEnvelope builds a synthetic base64-encoded Gemini protobuf field-2
// thoughtSignature envelope wrapping a Google Tink-prefixed (0x01) opaque payload.
// All opaque bytes are deterministic test data, not captured or replayable state.
func GeminiTinkEnvelope(seed byte) string {
	payload := make([]byte, 0, 99)
	payload = append(payload, 0x01, 0x0c, 0x39, 0xd6, seed)
	for i := 0; i < 94; i++ {
		payload = append(payload, byte((i+int(seed))%251))
	}
	inner := protowire.AppendTag(nil, 1, protowire.BytesType)
	inner = protowire.AppendBytes(inner, payload)
	outer := protowire.AppendTag(nil, 2, protowire.BytesType)
	outer = protowire.AppendBytes(outer, inner)
	return base64.StdEncoding.EncodeToString(outer)
}
