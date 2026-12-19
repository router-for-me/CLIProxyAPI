package helps

import (
	"bytes"
	"fmt"
	"strings"

	"github.com/MoeForge/moego/ojson"
)

type codexInputAudioRewrite struct {
	path string
	raw  []byte
}

// NormalizeCodexInputAudio rewrites inline input_audio content parts on raw
// Codex Responses JSON into the sibling audio_url data URL shape accepted by
// the ChatGPT Codex backend. It returns body untouched when no rewrite applies.
func NormalizeCodexInputAudio(body []byte) []byte {
	if len(body) == 0 || !bytes.Contains(body, []byte(`"input_audio"`)) {
		return body
	}
	doc := ojson.NewDoc(body)
	if !NormalizeCodexInputAudioDoc(doc) {
		return body
	}
	return doc.Bytes()
}

// NormalizeCodexInputAudioDoc rewrites inline input_audio content parts in
// doc's input[*].content[*] arrays into {"type":"input_audio","audio_url":...}
// in place, preserving message and part ordering. Parts that already specify a
// non-empty audio_url or lack inline audio data are left unchanged.
func NormalizeCodexInputAudioDoc(doc *ojson.Doc) bool {
	if doc == nil || doc.Len() == 0 {
		return false
	}
	input := doc.Get("input")
	if !input.IsArray() || (!strings.Contains(input.Raw, "input_audio") && !strings.Contains(input.Raw, "\\u")) {
		return false
	}

	var rewrites []codexInputAudioRewrite
	items := input.Array()
	for itemIdx, item := range items {
		content := item.Get("content")
		if !content.IsArray() {
			continue
		}
		parts := content.Array()
		for partIdx, part := range parts {
			if !part.IsObject() || part.Get("type").String() != "input_audio" {
				continue
			}
			if existingURL := part.Get("audio_url"); existingURL.Type == ojson.String && strings.TrimSpace(existingURL.String()) != "" {
				continue
			}
			audioData := strings.TrimSpace(part.Get("input_audio.data").String())
			if audioData == "" {
				audioData = strings.TrimSpace(part.Get("data").String())
			}
			if audioData == "" {
				continue
			}
			audioFormat := firstNonEmptyTrimmed(
				part.Get("input_audio.format").String(),
				part.Get("input_audio.mime_type").String(),
				part.Get("format").String(),
				part.Get("mime_type").String(),
			)
			audioURL := audioData
			if len(audioData) < len("data:") || !strings.EqualFold(audioData[:len("data:")], "data:") {
				audioURL = "data:" + codexInputAudioMIMEType(audioFormat) + ";base64," + audioData
			}
			partDoc := ojson.NewDocString(`{"type":"input_audio","audio_url":""}`)
			_ = partDoc.Set("audio_url", audioURL)
			rewrites = append(rewrites, codexInputAudioRewrite{
				path: fmt.Sprintf("input.%d.content.%d", itemIdx, partIdx),
				raw:  partDoc.Bytes(),
			})
		}
	}
	if len(rewrites) == 0 {
		return false
	}

	changed := false
	for _, rw := range rewrites {
		if errSet := doc.SetRawBytes(rw.path, rw.raw); errSet == nil {
			changed = true
		}
	}
	return changed
}

func firstNonEmptyTrimmed(values ...string) string {
	for _, v := range values {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func codexInputAudioMIMEType(audioFormat string) string {
	normalized := strings.ToLower(strings.TrimSpace(audioFormat))
	if strings.Contains(normalized, "/") {
		return normalized
	}
	switch normalized {
	case "", "wav":
		return "audio/wav"
	case "mp3", "mpeg":
		return "audio/mpeg"
	case "ogg":
		return "audio/ogg"
	case "flac":
		return "audio/flac"
	case "aac":
		return "audio/aac"
	case "webm":
		return "audio/webm"
	case "m4a", "mp4":
		return "audio/mp4"
	case "pcm16", "pcm":
		return "audio/pcm"
	case "g711_ulaw", "g711_alaw":
		return "audio/basic"
	default:
		return "audio/" + normalized
	}
}
