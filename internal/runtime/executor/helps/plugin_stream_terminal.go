package helps

import (
	"bytes"

	"github.com/MoeForge/moego/ojson"
)

// ObservePluginExecutorTerminalChunk detects terminal SSE/JSON events across split
// chunk boundaries for plugin executor stream accounting.
func ObservePluginExecutorTerminalChunk(payload []byte, lineBuf *[]byte) bool {
	if len(payload) == 0 {
		return false
	}
	if lineBuf == nil || (len(*lineBuf) == 0 && payload[len(payload)-1] == '\n') {
		return IsPluginExecutorTerminalChunk(payload)
	}
	*lineBuf = append(*lineBuf, payload...)
	for {
		idx := bytes.IndexByte(*lineBuf, '\n')
		if idx < 0 {
			break
		}
		line := (*lineBuf)[:idx+1]
		*lineBuf = (*lineBuf)[idx+1:]
		if IsPluginExecutorTerminalChunk(line) {
			return true
		}
	}
	if len(*lineBuf) > 0 {
		if jsonBytes := ExtractStreamJSONPayload(*lineBuf); len(jsonBytes) > 0 && ojson.ValidBytes(jsonBytes) {
			matched := IsPluginExecutorTerminalChunk(*lineBuf)
			*lineBuf = nil
			return matched
		}
		const maxTerminalLineBuf = 1 << 20
		if len(*lineBuf) > maxTerminalLineBuf {
			*lineBuf = nil
		}
	}
	return false
}

// IsPluginExecutorTerminalChunk reports whether chunk carries a terminal streaming event
// across Gemini, OpenAI, Responses, Claude, or Interactions formats.
func IsPluginExecutorTerminalChunk(chunk []byte) bool {
	if IsGeminiTerminalStreamChunk(chunk) {
		return true
	}
	for _, line := range bytes.Split(chunk, []byte("\n")) {
		payload := JSONPayload(line)
		if len(payload) == 0 {
			continue
		}
		for _, field := range []string{"type", "event_type"} {
			switch ojson.GetBytesNoCopy(payload, field).String() {
			case "interaction.complete", "interaction.completed", "interaction.done":
				return true
			}
		}
		switch ojson.GetBytesNoCopy(payload, "interaction.status").String() {
		case "completed", "incomplete":
			return true
		}
	}
	return false
}
