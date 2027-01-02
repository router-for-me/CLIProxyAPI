// Package transcription adapts OpenAI audio uploads to chat input_audio requests.
package transcription

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"mime"
	"net/http"
	"path/filepath"
	"strings"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

const (
	Format       = "openai-transcription"
	MaxFileBytes = 25 << 20
	MaxBodyBytes = MaxFileBytes + (1 << 20) // Allow multipart headers and text fields.
)

// Mode identifies whether a transcription request executed via native multipart
// transcription or via an adapted chat completion.
type Mode string

const (
	ModeNative Mode = "native"
	ModeChat   Mode = "chat"
)

type modeCallbackKey struct{}

// WithModeCallback returns a child context notified with the execution mode of
// each transcription attempt.
func WithModeCallback(ctx context.Context, callback func(Mode)) context.Context {
	if ctx == nil || callback == nil {
		return ctx
	}
	return context.WithValue(ctx, modeCallbackKey{}, callback)
}

// ReportMode notifies any callback attached via WithModeCallback.
func ReportMode(ctx context.Context, mode Mode) {
	if ctx == nil {
		return
	}
	if cb, ok := ctx.Value(modeCallbackKey{}).(func(Mode)); ok && cb != nil {
		cb(mode)
	}
}

// Native marks executors that can try the multipart endpoint themselves.
type Native interface {
	SupportsAudioTranscriptions() bool
}

// PayloadAudioFormat extracts the normalized audio format from an internal
// transcription JSON payload.
func PayloadAudioFormat(payload []byte) string {
	file := util.ParseGJSONBytesNoCopy(payload).Get("file")
	return AudioFormat(file.Get("filename").String(), file.Get("content_type").String())
}

// ChatAudioFormat extracts the normalized audio format from an adapted chat
// transcription payload, falling back to PayloadAudioFormat for an unadapted
// internal transcription payload.
func ChatAudioFormat(payload []byte) string {
	if format := strings.ToLower(strings.TrimSpace(util.ParseGJSONBytesNoCopy(payload).Get("messages.0.content.1.input_audio.format").String())); format != "" {
		return format
	}
	return PayloadAudioFormat(payload)
}

// ValidateChatRoute rejects target routes that drop input_audio or cannot
// preserve the uploaded audio format accurately.
func ValidateChatRoute(provider string, toFormat translator.Format, audioFormat string) error {
	if strings.EqualFold(strings.TrimSpace(provider), "devin") {
		return errors.New("provider devin does not support audio transcription")
	}
	switch toFormat {
	case translator.FormatOpenAI, translator.FormatGemini, translator.FormatAntigravity, translator.FormatCodex:
		return nil
	case translator.FormatInteractions:
		// The Interactions request translator only maps wav, mp3, and flac accurately;
		// other formats fall back to audio/mpeg.
		switch strings.ToLower(strings.TrimSpace(audioFormat)) {
		case "wav", "mp3", "flac":
			return nil
		default:
			return fmt.Errorf("audio format %q is not supported on the interactions route (supported: wav, mp3, flac)", audioFormat)
		}
	default:
		return fmt.Errorf("target format %q does not support audio transcription", toFormat)
	}
}

func AudioFormat(filename, contentType string) string {
	switch ext := strings.ToLower(filepath.Ext(filename)); ext {
	case ".mpga", ".mpeg":
		return "mp3"
	case ".wav", ".mp3", ".mp4", ".m4a", ".webm", ".ogg", ".flac":
		return ext[1:]
	}
	mediaType, _, _ := mime.ParseMediaType(contentType)
	switch mediaType {
	case "audio/wav", "audio/wave", "audio/x-wav":
		return "wav"
	case "audio/mpeg", "audio/mp3":
		return "mp3"
	case "audio/mp4", "video/mp4":
		return "mp4"
	case "audio/m4a", "audio/x-m4a":
		return "m4a"
	case "audio/webm", "video/webm":
		return "webm"
	case "audio/ogg", "application/ogg":
		return "ogg"
	case "audio/flac", "audio/x-flac":
		return "flac"
	}
	return ""
}

// ChatFormats returns the adapted source and response formats used when
// executing an audio transcription request through a chat executor.
func ChatFormats(source, response translator.Format) (translator.Format, translator.Format) {
	if source == Format {
		return translator.FormatOpenAI, translator.FormatOpenAI
	}
	return source, response
}

// ValidateChatPayload checks whether an internal transcription JSON payload can
// be adapted into a chat completion request.
func ValidateChatPayload(payload []byte) error {
	root := util.ParseGJSONBytesNoCopy(payload)
	format := root.Get("response_format").String()
	if (format != "" && format != "json" && format != "text") || root.Get("timestamp_granularities[]").Exists() {
		return errors.New("chat transcription supports only json or text without timestamps")
	}
	file := root.Get("file")
	audioFormat := AudioFormat(file.Get("filename").String(), file.Get("content_type").String())
	if audioFormat == "" || file.Get("data").String() == "" {
		return errors.New("a supported audio file is required")
	}
	return nil
}

// ChatRequest builds a fresh request for this attempt, leaving the original
// media fields intact for another credential or a different provider.
func ChatRequest(req executor.Request, opts executor.Options) (executor.Request, executor.Options, error) {
	if errPayload := ValidateChatPayload(req.Payload); errPayload != nil {
		return req, opts, errPayload
	}
	root := util.ParseGJSONBytesNoCopy(req.Payload)
	file := root.Get("file")
	audioFormat := AudioFormat(file.Get("filename").String(), file.Get("content_type").String())
	data := file.Get("data").String()
	instruction := "Transcribe the audio verbatim. Return only the transcript, without commentary or translation."
	if language := root.Get("language").String(); language != "" {
		instruction += "\nLanguage: " + language
	}
	if prompt := root.Get("prompt").String(); prompt != "" {
		instruction += "\nContext: " + prompt
	}
	body := map[string]any{
		"model": req.Model,
		"messages": []any{map[string]any{"role": "user", "content": []any{
			map[string]string{"type": "text", "text": instruction},
			map[string]any{"type": "input_audio", "input_audio": map[string]string{"format": audioFormat, "data": data}},
		}}},
	}
	if temperature := root.Get("temperature"); temperature.Exists() {
		body["temperature"] = temperature.Float()
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return req, opts, err
	}
	req.Payload, opts.OriginalRequest = payload, payload
	if opts.SourceFormat != "" {
		meta := maps.Clone(opts.Metadata)
		if meta == nil {
			meta = make(map[string]any, 1)
		}
		if _, exists := meta[executor.PayloadFromProtocolMetadataKey]; !exists {
			meta[executor.PayloadFromProtocolMetadataKey] = opts.SourceFormat.String()
		}
		opts.Metadata = meta
	}
	opts.SourceFormat, opts.ResponseFormat = ChatFormats(opts.SourceFormat, opts.ResponseFormat)
	opts.Headers = opts.Headers.Clone()
	if opts.Headers == nil {
		opts.Headers = make(http.Header)
	}
	opts.Headers.Set("Content-Type", "application/json")
	return req, opts, nil
}
