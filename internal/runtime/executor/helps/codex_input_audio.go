package helps

import (
	"strconv"
	"strings"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/ojson"
)

// Codex accepts inline audio as an audio_url, while other Responses providers
// use the nested input_audio object produced by the translators.
func normalizeCodexInputAudioDoc(doc *ojson.Doc, root string) bool {
	inputPath := buildPayloadPath(root, "input")
	input := doc.Get(inputPath)
	if !input.IsArray() || (!strings.Contains(input.Raw, "input_audio") && !strings.Contains(input.Raw, `\u`)) {
		return false
	}
	changed := false
	for i, message := range input.Array() {
		kind := message.Get("type")
		if message.Get("role").Str != "user" || (kind.Exists() && kind.Str != "message") {
			continue
		}
		content := message.Get("content")
		if !content.IsArray() {
			continue
		}
		for j, part := range content.Array() {
			if part.Get("type").Str != "input_audio" || part.Get("audio_url").Exists() || part.Get("file_id").Exists() {
				continue
			}
			audio := part.Get("input_audio")
			var mime string
			switch strings.ToLower(strings.TrimSpace(audio.Get("format").Str)) {
			case "wav":
				mime = "audio/wav"
			case "mp3":
				mime = "audio/mpeg"
			default:
				continue
			}
			data := strings.TrimSpace(audio.Get("data").Str)
			if n, err := base64.StdEncoding.ValidateString(data); err != nil || n == 0 {
				continue
			}
			path := inputPath + "." + strconv.Itoa(i) + ".content." + strconv.Itoa(j)
			if err := doc.Set(path+".audio_url", "data:"+mime+";base64,"+data); err == nil {
				_ = doc.Delete(path + ".input_audio")
				changed = true
			}
		}
	}
	return changed
}
