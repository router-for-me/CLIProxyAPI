package openai

import (
	"context"
	"errors"
	"io"
	"math"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/interfaces"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/transcription"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	log "github.com/sirupsen/logrus"
)

var transcriptionContentTypes = map[string]string{
	"":             "application/json",
	"json":         "application/json",
	"verbose_json": "application/json",
	"text":         "text/plain; charset=utf-8",
	"srt":          "application/x-subrip",
	"vtt":          "text/vtt; charset=utf-8",
}

func (h *OpenAIAPIHandler) AudioTranscriptions(c *gin.Context) {
	r := c.Request
	mediaType, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "multipart/form-data" || params["boundary"] == "" {
		writeSpeechError(c, http.StatusBadRequest, "expected multipart/form-data with a boundary")
		return
	}
	if r.ContentLength > transcription.MaxBodyBytes {
		writeSpeechError(c, http.StatusRequestEntityTooLarge, "transcription request exceeds 26 MiB")
		return
	}
	reader := multipart.NewReader(http.MaxBytesReader(c.Writer, r.Body, transcription.MaxBodyBytes), params["boundary"])
	form, err := reader.ReadForm(transcription.MaxBodyBytes)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) || errors.Is(err, multipart.ErrMessageTooLarge) {
			writeSpeechError(c, http.StatusRequestEntityTooLarge, "transcription request too large")
		} else {
			writeSpeechError(c, http.StatusBadRequest, "invalid multipart form")
		}
		return
	}
	defer func() {
		if errRemove := form.RemoveAll(); errRemove != nil {
			log.Errorf("remove transcription upload: %v", errRemove)
		}
	}()
	fields := url.Values(form.Value)
	model := strings.TrimSpace(fields.Get("model"))
	format := fields.Get("response_format")
	if model == "" {
		writeSpeechError(c, http.StatusBadRequest, "model is required")
		return
	}
	if len(form.File) != 1 || len(form.File["file"]) != 1 || form.File["file"][0].Size == 0 {
		writeSpeechError(c, http.StatusBadRequest, "one non-empty audio file is required")
		return
	}
	file := form.File["file"][0]
	if file.Size > transcription.MaxFileBytes {
		writeSpeechError(c, http.StatusRequestEntityTooLarge, "audio file exceeds 25 MiB")
		return
	}
	payload, err := transcriptionPayload(fields, file)
	if err != nil {
		writeSpeechError(c, http.StatusBadRequest, err.Error())
		return
	}

	ctx, cancel := h.GetContextWithCancel(h, c, context.Background())
	defer cancel(nil)
	nativeFormat := format
	mode := transcription.ModeNative
	ctx = handlers.WithFinalizedResponseFormatCallback(ctx, func(value string) { nativeFormat = value })
	ctx = transcription.WithModeCallback(ctx, func(value transcription.Mode) { mode = value })
	body, headers, errMsg := h.ExecuteWithAuthManager(ctx, transcription.Format, model, payload, "")
	if errMsg != nil {
		h.WriteErrorResponse(c, errMsg)
		return
	}
	body, contentType, err := transcriptionResponse(body, format, nativeFormat, mode)
	if err != nil {
		h.WriteErrorResponse(c, &interfaces.ErrorMessage{StatusCode: http.StatusBadGateway, Error: err})
		return
	}
	handlers.WriteUpstreamHeaders(c.Writer.Header(), headers)
	c.Writer.Header().Del("Content-Length")
	c.Header("Content-Type", contentType)
	c.Data(http.StatusOK, contentType, body)
}

func transcriptionResponse(body []byte, format, nativeFormat string, mode transcription.Mode) ([]byte, string, error) {
	if mode == transcription.ModeChat {
		choices := ojson.GetBytesNoCopy(body, "choices")
		if !choices.IsArray() {
			return nil, "", errors.New("chat response did not contain choices")
		}
		choice := choices.Get("0")
		switch strings.ToLower(strings.TrimSpace(choice.Get("finish_reason").String())) {
		case "length", "max_tokens", "max_output_tokens":
			return nil, "", errors.New("transcription truncated by the upstream model's output token limit")
		case "content_filter":
			return nil, "", errors.New("transcription blocked by the upstream model's content filter")
		}
		text := choice.Get("message.content")
		if text.Type != ojson.String {
			return nil, "", errors.New("chat response did not contain a transcript")
		}
		if format == "text" {
			return []byte(text.String()), transcriptionContentTypes[format], nil
		}
		result, err := json.Marshal(map[string]string{"text": text.String()})
		return result, "application/json", err
	}

	contentType := transcriptionContentTypes[nativeFormat]
	switch contentType {
	case "application/json":
		if !json.Valid(body) || ojson.GetBytesNoCopy(body, "text").Type != ojson.String {
			return nil, "", errors.New("invalid transcription response")
		}
	case "":
		return nil, "", errors.New("unsupported transcription response format")
	}
	return body, contentType, nil
}

// Use the same file representation as multipart media payload rules.
func transcriptionPayload(fields url.Values, file *multipart.FileHeader) ([]byte, error) {
	if _, ok := transcriptionContentTypes[fields.Get("response_format")]; !ok {
		return nil, errors.New("response_format must be json, text, verbose_json, srt or vtt")
	}
	if fields.Get("stream") != "" && fields.Get("stream") != "false" {
		return nil, errors.New("streaming transcription is not supported")
	}
	body := make(map[string]any)
	for key, values := range fields {
		if key == "timestamp_granularities[]" {
			for _, value := range values {
				if value != "word" && value != "segment" {
					return nil, errors.New("timestamp_granularities[] must be word or segment")
				}
			}
			body[key] = values
			continue
		}
		if len(values) != 1 || key == "file" {
			return nil, errors.New("duplicate multipart field")
		}
		if key != "stream" && !(key == "response_format" && values[0] == "") {
			body[key] = values[0]
		}
	}
	if fields.Has("temperature") {
		temp, err := strconv.ParseFloat(fields.Get("temperature"), 64)
		if err != nil || math.IsNaN(temp) || temp < 0 || temp > 1 {
			return nil, errors.New("temperature must be a number between 0 and 1")
		}
		body["temperature"] = temp
	}
	contentType := file.Header.Get("Content-Type")
	src, err := file.Open()
	if err != nil {
		return nil, err
	}
	defer func() {
		if errClose := src.Close(); errClose != nil {
			log.Errorf("close transcription upload: %v", errClose)
		}
	}()
	audio := make([]byte, file.Size)
	if _, errRead := io.ReadFull(src, audio); errRead != nil {
		return nil, errRead
	}
	if transcription.AudioFormat(file.Filename, contentType) == "" {
		contentType = http.DetectContentType(audio)
		if transcription.AudioFormat("", contentType) == "" {
			return nil, errors.New("unsupported audio format")
		}
	}
	body["file"] = map[string]string{"filename": file.Filename, "content_type": contentType, "data": base64.StdEncoding.EncodeToString(audio)}
	return json.Marshal(body)
}
