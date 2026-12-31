package helps

import (
	"bytes"
	"fmt"
	neturl "net/url"
	"strconv"
	"strings"

	"github.com/MoeForge/moego/ojson"
)

// IsOpenAIAPIBaseURL reports whether baseURL targets OpenAI's official API
// host (api.openai.com) or one of its regional data-residency hosts
// (<region>.api.openai.com).
func IsOpenAIAPIBaseURL(baseURL string) bool {
	trimmed := strings.TrimSpace(baseURL)
	if trimmed == "" {
		return false
	}
	parsed, errParse := neturl.Parse(trimmed)
	if errParse != nil {
		return false
	}
	switch strings.ToLower(parsed.Scheme) {
	case "http", "https", "ws", "wss":
	default:
		return false
	}
	host := strings.ToLower(strings.TrimSuffix(parsed.Hostname(), "."))
	if host == "api.openai.com" {
		return true
	}
	region, ok := strings.CutSuffix(host, ".api.openai.com")
	return ok && isOpenAIAPIRegionLabel(region)
}

func isOpenAIAPIRegionLabel(label string) bool {
	if label == "" || label[0] == '-' || label[len(label)-1] == '-' {
		return false
	}
	for i := 0; i < len(label); i++ {
		ch := label[i]
		if (ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9') || ch == '-' {
			continue
		}
		return false
	}
	return true
}

type codexInputAudioRewrite struct {
	itemIdx int
	path    string
	raw     []byte
}

// NormalizeCodexInputAudio rewrites inline input_audio content parts on raw
// Codex Responses JSON into the sibling audio_url data URL shape accepted by
// the ChatGPT Codex backend and OpenAI's Responses API. It returns body
// untouched when no rewrite applies.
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
	_, changed := NormalizeCodexInputAudioDocWithItems(doc, nil)
	return changed
}

// NormalizeCodexInputAudioDocWithItems behaves like NormalizeCodexInputAudioDoc
// while reusing and updating a caller-supplied input items slice to avoid
// re-materializing doc's input array.
func NormalizeCodexInputAudioDocWithItems(doc *ojson.Doc, items []ojson.Result) ([]ojson.Result, bool) {
	if doc == nil || doc.Len() == 0 {
		return items, false
	}
	callerSupplied := items != nil
	if !callerSupplied {
		input := doc.Get("input")
		if !input.IsArray() || (!strings.Contains(input.Raw, "input_audio") && !strings.Contains(input.Raw, "\\u")) {
			return nil, false
		}
		items = input.Array()
	}

	var rewrites []codexInputAudioRewrite
	for itemIdx, item := range items {
		if callerSupplied && !strings.Contains(item.Raw, "input_audio") && !strings.Contains(item.Raw, "\\u") {
			continue
		}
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
				itemIdx: itemIdx,
				path:    fmt.Sprintf("input.%d.content.%d", itemIdx, partIdx),
				raw:     partDoc.Bytes(),
			})
		}
	}
	if len(rewrites) == 0 {
		if callerSupplied {
			return items, false
		}
		return nil, false
	}

	changed := false
	dirtyItemIdx := -1
	for _, rw := range rewrites {
		if errSet := doc.SetRawBytes(rw.path, rw.raw); errSet == nil {
			changed = true
			if dirtyItemIdx >= 0 && dirtyItemIdx != rw.itemIdx {
				items[dirtyItemIdx] = doc.Get("input." + strconv.Itoa(dirtyItemIdx))
			}
			dirtyItemIdx = rw.itemIdx
		}
	}
	if dirtyItemIdx >= 0 {
		items[dirtyItemIdx] = doc.Get("input." + strconv.Itoa(dirtyItemIdx))
	}
	if !changed && !callerSupplied {
		return nil, false
	}
	return items, changed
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
