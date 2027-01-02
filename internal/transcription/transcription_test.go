package transcription

import (
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestAudioFormat(t *testing.T) {
	for _, tc := range []struct{ name, contentType, want string }{
		{"clip.WAV", "", "wav"},
		{"clip.mp3", "", "mp3"},
		{"clip.mp4", "", "mp4"},
		{"clip.mpeg", "", "mp3"},
		{"clip.mpga", "", "mp3"},
		{"clip.m4a", "audio/mp4", "m4a"},
		{"clip.webm", "", "webm"},
		{"clip.ogg", "", "ogg"},
		{"clip.flac", "", "flac"},
		{"blob", "audio/webm; codecs=opus", "webm"},
		{"unsupported.txt", "text/plain", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := AudioFormat(tc.name, tc.contentType); got != tc.want {
				t.Fatalf("AudioFormat = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestChatRequestPreservesFromProtocol(t *testing.T) {
	req := executor.Request{
		Model:   "asr",
		Payload: []byte(`{"model":"asr","file":{"filename":"clip.wav","data":"QUJD"}}`),
	}
	origMeta := map[string]any{"existing": "keep"}
	opts := executor.Options{
		SourceFormat: Format,
		Metadata:     origMeta,
	}
	_, gotOpts, err := ChatRequest(req, opts)
	if err != nil {
		t.Fatalf("ChatRequest: %v", err)
	}
	if gotOpts.SourceFormat != translator.FormatOpenAI || gotOpts.ResponseFormat != translator.FormatOpenAI {
		t.Fatalf("unexpected formats: source=%q response=%q", gotOpts.SourceFormat, gotOpts.ResponseFormat)
	}
	if got, _ := gotOpts.Metadata[executor.PayloadFromProtocolMetadataKey].(string); got != Format {
		t.Fatalf("PayloadFromProtocolMetadataKey = %q, want %q", got, Format)
	}
	if _, mutated := origMeta[executor.PayloadFromProtocolMetadataKey]; mutated {
		t.Fatalf("caller metadata map was mutated")
	}
}

func TestValidateChatRoute(t *testing.T) {
	for _, tc := range []struct {
		name        string
		provider    string
		toFormat    translator.Format
		audioFormat string
		wantErr     bool
	}{
		{"openai wav", "openai-compatibility", translator.FormatOpenAI, "wav", false},
		{"openai responses webm", "copilot", translator.FormatOpenAIResponse, "webm", false},
		{"gemini webm", "gemini", translator.FormatGemini, "webm", false},
		{"antigravity ogg", "antigravity", translator.FormatAntigravity, "ogg", false},
		{"codex mp3", "codex", translator.FormatCodex, "mp3", false},
		{"interactions wav", "gemini-interactions", translator.FormatInteractions, "wav", false},
		{"interactions mp3", "gemini-interactions", translator.FormatInteractions, "mp3", false},
		{"interactions flac", "gemini-interactions", translator.FormatInteractions, "flac", false},
		{"interactions webm rejected", "gemini-interactions", translator.FormatInteractions, "webm", true},
		{"interactions ogg rejected", "gemini-interactions", translator.FormatInteractions, "ogg", true},
		{"interactions mp4 rejected", "gemini-interactions", translator.FormatInteractions, "mp4", true},
		{"interactions m4a rejected", "gemini-interactions", translator.FormatInteractions, "m4a", true},
		{"claude rejected", "claude", translator.FormatClaude, "wav", true},
		{"copilot claude rejected", "copilot", translator.FormatClaude, "wav", true},
		{"devin rejected", "devin", translator.FormatInteractions, "wav", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateChatRoute(tc.provider, tc.toFormat, tc.audioFormat)
			if (err != nil) != tc.wantErr {
				t.Fatalf("ValidateChatRoute(%q, %q, %q) err = %v, wantErr = %v", tc.provider, tc.toFormat, tc.audioFormat, err, tc.wantErr)
			}
		})
	}
}

func TestChatFormats(t *testing.T) {
	src, resp := ChatFormats(Format, Format)
	if src != translator.FormatOpenAI || resp != translator.FormatOpenAI {
		t.Fatalf("ChatFormats(%q, %q) = (%q, %q), want (%q, %q)", Format, Format, src, resp, translator.FormatOpenAI, translator.FormatOpenAI)
	}
	src, resp = ChatFormats(translator.FormatClaude, translator.FormatGemini)
	if src != translator.FormatClaude || resp != translator.FormatGemini {
		t.Fatalf("ChatFormats(claude, gemini) = (%q, %q), want unchanged", src, resp)
	}
}

func TestValidateChatPayload(t *testing.T) {
	for _, tc := range []struct {
		name    string
		payload string
		wantErr bool
	}{
		{"valid json", `{"model":"asr","response_format":"json","file":{"filename":"clip.wav","data":"QUJD"}}`, false},
		{"valid text", `{"model":"asr","response_format":"text","file":{"filename":"clip.webm","data":"QUJD"}}`, false},
		{"vtt rejected", `{"model":"asr","response_format":"vtt","file":{"filename":"clip.wav","data":"QUJD"}}`, true},
		{"timestamps rejected", `{"model":"asr","timestamp_granularities[]":["word"],"file":{"filename":"clip.wav","data":"QUJD"}}`, true},
		{"missing file rejected", `{"model":"asr","file":{"filename":"clip.txt","data":"QUJD"}}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateChatPayload([]byte(tc.payload))
			if (err != nil) != tc.wantErr {
				t.Fatalf("ValidateChatPayload(%s) err = %v, wantErr = %v", tc.name, err, tc.wantErr)
			}
		})
	}
}

func TestChatAudioFormat(t *testing.T) {
	chatPayload := []byte(`{"messages":[{"role":"user","content":[{"type":"text","text":"hi"},{"type":"input_audio","input_audio":{"format":"webm","data":"QUJD"}}]}]}`)
	if got := ChatAudioFormat(chatPayload); got != "webm" {
		t.Fatalf("ChatAudioFormat(chat) = %q, want webm", got)
	}
	reorderedPayload := []byte(`{"messages":[{"role":"system","content":"You are a transcriber."},{"role":"user","content":[{"type":"input_audio","input_audio":{"format":"wav","data":"QUJD"}},{"type":"text","text":"hi"}]}]}`)
	if got := ChatAudioFormat(reorderedPayload); got != "wav" {
		t.Fatalf("ChatAudioFormat(reordered) = %q, want wav", got)
	}
	multiAudioPayload := []byte(`{"messages":[{"role":"system","content":"sys"},{"role":"user","content":[{"type":"input_audio","input_audio":{"format":"wav","data":"QUJD"}},{"type":"text","text":"and"},{"type":"input_audio","input_audio":{"format":"webm","data":"QUJD"}}]}]}`)
	gotFormats := ChatAudioFormats(multiAudioPayload)
	if len(gotFormats) != 2 || gotFormats[0] != "wav" || gotFormats[1] != "webm" {
		t.Fatalf("ChatAudioFormats(multi) = %v, want [wav webm]", gotFormats)
	}
	if err := ValidateChatRouteFormats("gemini-interactions", translator.FormatInteractions, gotFormats); err == nil {
		t.Fatal("ValidateChatRouteFormats(interactions, [wav webm]) = nil, want error for trailing webm")
	}
	if err := ValidateChatRouteFormats("gemini", translator.FormatGemini, gotFormats); err != nil {
		t.Fatalf("ValidateChatRouteFormats(gemini, [wav webm]) = %v, want nil", err)
	}
	rawPayload := []byte(`{"model":"asr","file":{"filename":"clip.ogg","data":"QUJD"}}`)
	if got := ChatAudioFormat(rawPayload); got != "ogg" {
		t.Fatalf("ChatAudioFormat(raw) = %q, want ogg", got)
	}
}
