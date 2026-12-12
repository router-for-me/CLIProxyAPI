// Package transcription adapts OpenAI audio uploads to chat input_audio requests.
package transcription

import (
	"errors"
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

// Native marks executors that can try the multipart endpoint themselves.
type Native interface {
	SupportsAudioTranscriptions() bool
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

// ChatRequest builds a fresh request for this attempt, leaving the original
// media fields intact for another credential or a different provider.
func ChatRequest(req executor.Request, opts executor.Options) (executor.Request, executor.Options, error) {
	root := util.ParseGJSONBytesNoCopy(req.Payload)
	format := root.Get("response_format").String()
	if (format != "" && format != "json" && format != "text") || root.Get("timestamp_granularities[]").Exists() {
		return req, opts, errors.New("chat transcription supports only json or text without timestamps")
	}
	file := root.Get("file")
	audioFormat := AudioFormat(file.Get("filename").String(), file.Get("content_type").String())
	data := file.Get("data").String()
	if audioFormat == "" || data == "" {
		return req, opts, errors.New("a supported audio file is required")
	}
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
	opts.SourceFormat, opts.ResponseFormat = translator.FormatOpenAI, translator.FormatOpenAI
	opts.Headers = opts.Headers.Clone()
	if opts.Headers == nil {
		opts.Headers = make(http.Header)
	}
	opts.Headers.Set("Content-Type", "application/json")
	return req, opts, nil
}
