package helps

import (
	"fmt"
	"strings"
	"testing"
)

func TestCountOpenAIChatTokensSkipsInlineMediaData(t *testing.T) {
	enc, err := TokenizerForModel("gpt-4o")
	if err != nil {
		t.Fatalf("TokenizerForModel error: %v", err)
	}
	count := func(t *testing.T, extraPart string) int64 {
		t.Helper()
		payload := fmt.Sprintf(`{"messages":[{"role":"user","content":[{"type":"text","text":"Describe this"}%s]}]}`, extraPart)
		got, errCount := CountOpenAIChatTokens(enc, []byte(payload))
		if errCount != nil {
			t.Fatalf("CountOpenAIChatTokens error: %v", errCount)
		}
		return got
	}

	textOnly := count(t, "")
	data := strings.Repeat("iVBORw0KGgo", 2000)
	inline := map[string]string{
		"image": `,{"type":"image_url","image_url":{"url":"data:image/png;base64,` + data + `"}}`,
		"video": `,{"type":"video_url","video_url":{"url":"data:video/mp4;base64,` + data + `"}}`,
		"file":  `,{"type":"file","file":{"filename":"","file_data":"data:application/pdf;base64,` + data + `"}}`,
	}
	for name, part := range inline {
		t.Run(name, func(t *testing.T) {
			if got := count(t, part); got != textOnly {
				t.Errorf("tokens = %d, want %d (text only)", got, textOnly)
			}
		})
	}

	t.Run("text still counts", func(t *testing.T) {
		for _, part := range []string{
			`,{"type":"image_url","image_url":{"url":"https://example.com/cat.png"}}`,
			`,{"type":"file","file":{"filename":"report.pdf","file_data":"` + data + `"}}`,
		} {
			if got := count(t, part); got <= textOnly || got > textOnly+20 {
				t.Errorf("tokens = %d, want slightly more than %d for %.60s", got, textOnly, part)
			}
		}
	})
}
