package helps

import (
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
)

func makeCodexOverlongIDAndImagePayload(imageBytes int) []byte {
	overlongReasoningID := "rs_" + strings.Repeat("r", 80)
	overlongMsgID := "msg_" + strings.Repeat("m", 80)
	var b strings.Builder
	b.Grow(imageBytes + 512)
	b.WriteString(`{"model":"gpt-5.4","input":[{"type":"reasoning","id":"`)
	b.WriteString(overlongReasoningID)
	b.WriteString(`","encrypted_content":"gAAAA_valid_opaque_payload","summary":[]},{"type":"message","id":"`)
	b.WriteString(overlongMsgID)
	b.WriteString(`","role":"user","content":[{"type":"input_image","image_url":"data:image/png;base64,`)
	b.WriteString(strings.Repeat("I", imageBytes))
	b.WriteString(`"}]}]}`)
	return []byte(b.String())
}

func TestSanitizeCodexInputItemIDsDocDropsWithoutRebuildingImages(t *testing.T) {
	payload := makeCodexOverlongIDAndImagePayload(4 << 20)

	doc := ojson.NewDoc(payload)
	if !SanitizeCodexInputItemIDsDoc(doc) {
		t.Fatal("expected SanitizeCodexInputItemIDsDoc to report changed")
	}
	out := doc.Bytes()
	items := ojson.GetBytesNoCopy(out, "input").Array()
	if len(items) != 1 {
		t.Fatalf("len(input) = %d, want 1 (overlong encrypted reasoning item should be dropped)", len(items))
	}
	if items[0].Get("type").String() != "message" {
		t.Fatalf("surviving item type = %q, want message", items[0].Get("type").String())
	}
	if len([]rune(items[0].Get("id").String())) > codexInputItemIDLimit {
		t.Fatalf("surviving message id len = %d, want <= %d", len([]rune(items[0].Get("id").String())), codexInputItemIDLimit)
	}
	if gotLen := len(items[0].Get("content.0.image_url").String()); gotLen != len("data:image/png;base64,")+(4<<20) {
		t.Fatalf("image_url len = %d, want %d", gotLen, len("data:image/png;base64,")+(4<<20))
	}

	res := testing.Benchmark(func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			d := ojson.NewDoc(payload)
			if !SanitizeCodexInputItemIDsDoc(d) {
				b.Fatal("expected changed")
			}
		}
	})
	if res.AllocedBytesPerOp() > 512<<10 {
		t.Fatalf("SanitizeCodexInputItemIDsDoc allocated %d B/op for 4 MiB image payload, want <= %d", res.AllocedBytesPerOp(), 512<<10)
	}
}

func BenchmarkSanitizeCodexInputItemIDsDoc_DropWith8MiBImage(b *testing.B) {
	payload := makeCodexOverlongIDAndImagePayload(8 << 20)
	b.ReportAllocs()
	b.SetBytes(int64(len(payload)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		doc := ojson.NewDoc(payload)
		_ = SanitizeCodexInputItemIDsDoc(doc)
	}
}
