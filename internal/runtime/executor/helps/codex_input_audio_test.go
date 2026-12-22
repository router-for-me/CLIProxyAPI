package helps

import (
	"bytes"
	"testing"

	"github.com/MoeForge/moego/ojson"
)

func TestNormalizeCodexInputAudioDoc(t *testing.T) {
	tests := []struct {
		name         string
		body         string
		wantChanged  bool
		wantPartPath string
		wantAudioURL string
	}{
		{
			name:         "nested wav becomes data url",
			body:         `{"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"},{"type":"input_audio","input_audio":{"data":"UklGRg==","format":"wav"}}]}]}`,
			wantChanged:  true,
			wantPartPath: "input.0.content.1",
			wantAudioURL: "data:audio/wav;base64,UklGRg==",
		},
		{
			name:         "nested mp3 maps to audio/mpeg",
			body:         `{"input":[{"role":"user","content":[{"type":"input_audio","input_audio":{"data":"SUQzBA==","format":"mp3"}}]}]}`,
			wantChanged:  true,
			wantPartPath: "input.0.content.0",
			wantAudioURL: "data:audio/mpeg;base64,SUQzBA==",
		},
		{
			name:         "omitted format defaults to audio/wav",
			body:         `{"input":[{"role":"user","content":[{"type":"input_audio","input_audio":{"data":"UklGRg=="}}]}]}`,
			wantChanged:  true,
			wantPartPath: "input.0.content.0",
			wantAudioURL: "data:audio/wav;base64,UklGRg==",
		},
		{
			name:         "explicit mime type format preserved",
			body:         `{"input":[{"role":"user","content":[{"type":"input_audio","input_audio":{"data":"T2dnUw==","mime_type":"audio/ogg"}}]}]}`,
			wantChanged:  true,
			wantPartPath: "input.0.content.0",
			wantAudioURL: "data:audio/ogg;base64,T2dnUw==",
		},
		{
			name:         "existing data uri in input_audio.data is not double-wrapped",
			body:         `{"input":[{"role":"user","content":[{"type":"input_audio","input_audio":{"data":"data:audio/wav;base64,UklGRg==","format":"wav"}}]}]}`,
			wantChanged:  true,
			wantPartPath: "input.0.content.0",
			wantAudioURL: "data:audio/wav;base64,UklGRg==",
		},
		{
			name:         "flat data and format normalized",
			body:         `{"input":[{"role":"user","content":[{"type":"input_audio","data":"UklGRg==","format":"flac"}]}]}`,
			wantChanged:  true,
			wantPartPath: "input.0.content.0",
			wantAudioURL: "data:audio/flac;base64,UklGRg==",
		},
		{
			name:        "existing audio_url left untouched",
			body:        `{"input":[{"role":"user","content":[{"type":"input_audio","audio_url":"data:audio/wav;base64,UklGRg=="}]}]}`,
			wantChanged: false,
		},
		{
			name:        "empty audio data left untouched",
			body:        `{"input":[{"role":"user","content":[{"type":"input_audio","input_audio":{"format":"wav"}}]}]}`,
			wantChanged: false,
		},
		{
			name:        "non-audio request is a fast no-op",
			body:        `{"input":[{"role":"user","content":[{"type":"input_text","text":"hello"}]}]}`,
			wantChanged: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			doc := ojson.NewDocString(tc.body)
			gotChanged := NormalizeCodexInputAudioDoc(doc)
			if gotChanged != tc.wantChanged {
				t.Fatalf("NormalizeCodexInputAudioDoc() = %v, want %v; out=%s", gotChanged, tc.wantChanged, doc.String())
			}
			out := doc.Bytes()
			if !tc.wantChanged {
				if !bytes.Equal(out, []byte(tc.body)) {
					t.Fatalf("expected unchanged body %s, got %s", tc.body, string(out))
				}
				return
			}
			part := ojson.GetBytes(out, tc.wantPartPath)
			if part.Get("type").String() != "input_audio" {
				t.Fatalf("part type = %q, want input_audio; raw=%s", part.Get("type").String(), part.Raw)
			}
			if got := part.Get("audio_url").String(); got != tc.wantAudioURL {
				t.Fatalf("audio_url = %q, want %q; raw=%s", got, tc.wantAudioURL, part.Raw)
			}
			if part.Get("input_audio").Exists() || part.Get("data").Exists() || part.Get("format").Exists() {
				t.Fatalf("unexpected legacy fields remaining in %s", part.Raw)
			}

			// Byte helper matches Doc helper and stays idempotent.
			byteOut := NormalizeCodexInputAudio([]byte(tc.body))
			if !bytes.Equal(byteOut, out) {
				t.Fatalf("NormalizeCodexInputAudio() = %s, want %s", string(byteOut), string(out))
			}
			if !bytes.Equal(NormalizeCodexInputAudio(byteOut), byteOut) {
				t.Fatalf("NormalizeCodexInputAudio() is not idempotent")
			}
		})
	}
}

func TestNormalizeCodexInputAudioDoc_PreservesMixedOrderAcrossTurns(t *testing.T) {
	body := `{"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"first"},{"type":"input_image","image_url":"data:image/png;base64,AAA"},{"type":"input_audio","input_audio":{"data":"UklGRg==","format":"wav"}}]},{"type":"message","role":"assistant","content":[{"type":"output_text","text":"heard"}]},{"type":"message","role":"user","content":[{"type":"input_audio","input_audio":{"data":"SUQzBA==","format":"mp3"}},{"type":"input_text","text":"second"}]}]}`

	doc := ojson.NewDocString(body)
	if !NormalizeCodexInputAudioDoc(doc) {
		t.Fatal("expected NormalizeCodexInputAudioDoc() to report changes")
	}
	out := doc.Bytes()
	if got := ojson.GetBytes(out, "input.0.content.0.text").String(); got != "first" {
		t.Fatalf("input.0.content.0.text = %q, want first", got)
	}
	if got := ojson.GetBytes(out, "input.0.content.1.image_url").String(); got != "data:image/png;base64,AAA" {
		t.Fatalf("input.0.content.1.image_url = %q", got)
	}
	if got := ojson.GetBytes(out, "input.0.content.2.audio_url").String(); got != "data:audio/wav;base64,UklGRg==" {
		t.Fatalf("input.0.content.2.audio_url = %q", got)
	}
	if got := ojson.GetBytes(out, "input.1.content.0.text").String(); got != "heard" {
		t.Fatalf("input.1.content.0.text = %q", got)
	}
	if got := ojson.GetBytes(out, "input.2.content.0.audio_url").String(); got != "data:audio/mpeg;base64,SUQzBA==" {
		t.Fatalf("input.2.content.0.audio_url = %q", got)
	}
	if got := ojson.GetBytes(out, "input.2.content.1.text").String(); got != "second" {
		t.Fatalf("input.2.content.1.text = %q", got)
	}
}
