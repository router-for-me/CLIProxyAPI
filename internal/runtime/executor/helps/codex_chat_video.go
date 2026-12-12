package helps

import (
	"bytes"

	"github.com/MoeForge/moego/ojson"
	translatorcommon "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/common"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// ValidateCodexChatVideo rejects videos before Chat translation can silently drop them.
func ValidateCodexChatVideo(body []byte, from sdktranslator.Format) error {
	if from != sdktranslator.FormatOpenAI {
		return nil
	}
	// Skip parsing ordinary requests, allowing for JSON escapes in the ASCII type name.
	if !bytes.Contains(body, []byte(`"video_url"`)) && !bytes.Contains(body, []byte(`\u00`)) {
		return nil
	}
	messages := ojson.GetBytesNoCopy(body, "messages")
	if !messages.IsArray() {
		return nil
	}
	for _, message := range messages.Array() {
		if message.Get("role").String() != "user" {
			continue
		}
		content := message.Get("content")
		if content.IsArray() && content.Get(`#(type=="video_url")`).Exists() {
			return &translatorcommon.UnsupportedPartError{Type: "video_url"}
		}
	}
	return nil
}
