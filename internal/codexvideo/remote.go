// Package codexvideo talks to the ChatGPT-hosted Codex Apps video tool.
//
// The wire protocol follows openai/codex rust-v0.177.4:
// codex-rs/codex-api/src/files.rs for uploads and the streamable HTTP MCP
// client used for the host-owned codex_apps server (codex-mcp).
package codexvideo

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/codexapps"
)

const (
	backendBaseURL = "https://chatgpt.com/backend-api"
	filesURL       = backendBaseURL + "/files"
	mcpURL         = codexapps.URL

	fileURIPrefix   = "sediment://"
	fileUseCase     = "codex"
	uploadLimit     = 512 * 1024 * 1024
	maxBlobAttempts = 5

	videoConnectorID = "connector_openai_video_tool"
	videoViewTool    = "video_understanding.video_view"
	videoViewAction  = "video_view"
	// Copied from the tool's tools/list _meta._codex_apps entry, which Codex forwards on tools/call.
	videoViewResourceURI = "/connector_openai_video_tool/implicit_link::connector_openai_video_tool/video_view"

	viewResolution = 360
	maxFrames      = 12
	maxSourceRef   = 1024

	maxJSONResponseBytes = 1 << 20
	maxErrorBodyBytes    = 512
)

var (
	finalizeRetryDelay  = 250 * time.Millisecond
	blobBackoffBase     = 125 * time.Millisecond
	nowFunc             = time.Now
	sleepContext        = defaultSleep
	uploadHostSuffixes  = []string{".blob.core.windows.net", ".oaiusercontent.com"}
	blockedUploadHeader = map[string]bool{
		"authorization":       true,
		"proxy-authorization": true,
		"cookie":              true,
		"chatgpt-account-id":  true,
		"host":                true,
		"content-length":      true,
		"transfer-encoding":   true,
		"connection":          true,
	}
)

// Remote uploads videos and views frames through the ChatGPT Codex backend.
type Remote codexapps.Client

// Upload stores data as a Codex file and returns its sediment:// reference.
// A non-empty model attributes the upload to the video_view action.
func (r Remote) Upload(ctx context.Context, data []byte, model string) (string, error) {
	if err := r.checkAuth(); err != nil {
		return "", err
	}
	if len(data) == 0 {
		return "", errors.New("codexvideo: empty upload")
	}
	if len(data) > uploadLimit {
		return "", fmt.Errorf("codexvideo: video is too large: %d bytes exceeds the limit of %d bytes", len(data), uploadLimit)
	}
	client := codexapps.Client(r).HTTPClient()

	createDoc := ojson.NewDocString(`{}`)
	if err := setAll(createDoc,
		"file_name", videoFileName(data),
		"file_size", len(data),
		"use_case", fileUseCase,
	); err != nil {
		return "", err
	}
	if model = strings.TrimSpace(model); model != "" {
		if err := setAll(createDoc,
			"codex_connector_id", videoConnectorID,
			"codex_action_name", videoViewAction,
			"codex_model", model,
		); err != nil {
			return "", err
		}
	}
	createBody := createDoc.Bytes()
	created, err := r.postBackendJSON(ctx, client, filesURL, createBody)
	if err != nil {
		return "", err
	}
	var createResp struct {
		FileID             string            `json:"file_id"`
		UploadURL          string            `json:"upload_url"`
		UploadHeaders      map[string]string `json:"upload_headers"`
		PDFC2PAReservation bool              `json:"pdf_c2pa_reservation"`
	}
	if err = json.Unmarshal(created, &createResp); err != nil {
		return "", fmt.Errorf("codexvideo: decode file create response: %w", err)
	}
	if !validFileID(createResp.FileID) {
		return "", errors.New("codexvideo: file create response has an invalid file_id")
	}
	uploadURL, err := validateUploadURL(createResp.UploadURL)
	if err != nil {
		return "", err
	}
	if err = putBlob(ctx, client, uploadURL, createResp.UploadHeaders, data); err != nil {
		return "", err
	}

	finalizeDoc := ojson.NewDocString(`{}`)
	if createResp.PDFC2PAReservation {
		if err = finalizeDoc.SetRawBytes("pdf_c2pa_create_request", createBody); err != nil {
			return "", fmt.Errorf("codexvideo: build finalize request: %w", err)
		}
	}
	if err = r.finalize(ctx, client, createResp.FileID, finalizeDoc.Bytes()); err != nil {
		return "", err
	}
	return fileURIPrefix + createResp.FileID, nil
}

// View returns up to 12 frames of ref between start and end as image data URLs, in order.
// end <= 0 lets the server choose the window end; fps <= 0 uses the server default.
func (r Remote) View(ctx context.Context, ref string, start, end, fps float64) ([]string, error) {
	if err := r.checkAuth(); err != nil {
		return nil, err
	}
	if len(ref) > maxSourceRef || !strings.HasPrefix(ref, fileURIPrefix) || !validFileID(strings.TrimPrefix(ref, fileURIPrefix)) {
		return nil, errors.New("codexvideo: source ref must be sediment://file_<id>")
	}
	if start < 0 || math.IsNaN(start) || math.IsInf(start, 0) || math.IsNaN(end) || math.IsInf(end, 0) {
		return nil, errors.New("codexvideo: start and end must be finite and start must be >= 0")
	}
	if end > 0 && end <= start {
		return nil, errors.New("codexvideo: end must be greater than start")
	}
	if fps > 60 || math.IsNaN(fps) {
		return nil, errors.New("codexvideo: fps must be in (0, 60]")
	}

	args := ojson.NewDocString(`{}`)
	if err := setAll(args, "source_ref", ref, "start", start); err != nil {
		return nil, err
	}
	if end > 0 {
		if err := args.Set("end", end); err != nil {
			return nil, err
		}
	}
	if fps > 0 {
		if err := args.Set("fps", fps); err != nil {
			return nil, err
		}
	}
	if err := setAll(args, "resolution", viewResolution); err != nil {
		return nil, err
	}
	if err := args.SetRaw("modalities", `["frames"]`); err != nil {
		return nil, err
	}

	session, err := codexapps.Client(r).Open(ctx)
	if err != nil {
		return nil, err
	}
	defer session.Close(ctx)
	result, err := session.Call(ctx, videoViewTool, videoViewResourceURI, args)
	if err != nil {
		return nil, err
	}
	return framesFromResult(result)
}

func (r Remote) checkAuth() error {
	if strings.TrimSpace(r.Token) == "" {
		return errors.New("codexvideo: missing access token")
	}
	return nil
}

func (r Remote) postBackendJSON(ctx context.Context, client *http.Client, target string, body []byte) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("codexvideo: build request: %w", err)
	}
	codexapps.Client(r).SetAuthHeaders(req.Header)
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("codexvideo: request %s: %w", target, err)
	}
	defer closeBody(resp)
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusTooManyRequests {
		return nil, upstreamStatus{code: resp.StatusCode, beforeUpload: target == filesURL}
	}
	payload, err := readLimited(resp.Body, maxJSONResponseBytes)
	if err != nil {
		return nil, fmt.Errorf("codexvideo: read %s response: %w", target, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, fmt.Errorf("codexvideo: request %s failed with status %d: %s", target, resp.StatusCode, errorBody(payload))
	}
	return payload, nil
}

func (r Remote) finalize(ctx context.Context, client *http.Client, fileID string, body []byte) error {
	target := filesURL + "/" + fileID + "/uploaded"
	for {
		payload, err := r.postBackendJSON(ctx, client, target, body)
		if err != nil {
			return err
		}
		var status struct {
			Status       string `json:"status"`
			DownloadURL  string `json:"download_url"`
			ErrorMessage string `json:"error_message"`
		}
		if err = json.Unmarshal(payload, &status); err != nil {
			return fmt.Errorf("codexvideo: decode finalize response: %w", err)
		}
		switch status.Status {
		case "success":
			if status.DownloadURL == "" {
				return fmt.Errorf("codexvideo: upload for %s failed: missing download_url", fileID)
			}
			return nil
		case "retry":
			if err = sleepContext(ctx, finalizeRetryDelay); err != nil {
				return err
			}
		default:
			message := status.ErrorMessage
			if message == "" {
				message = "upload finalization returned an error"
			}
			return fmt.Errorf("codexvideo: upload for %s failed: %s", fileID, message)
		}
	}
}

// putBlob sends the bytes to the signed upload URL without ChatGPT credentials.
// Errors name only the host: the URL query carries the upload signature.
func putBlob(ctx context.Context, client *http.Client, target *url.URL, uploadHeaders map[string]string, data []byte) error {
	host := target.Hostname()
	started := nowFunc()
	for attempt := 1; ; attempt++ {
		requestID := uuid.NewString()
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, target.String(), bytes.NewReader(data))
		if err != nil {
			return fmt.Errorf("codexvideo: build blob upload request for %s", host)
		}
		req.ContentLength = int64(len(data))
		req.Header.Set("x-ms-blob-type", "BlockBlob")
		req.Header.Set("x-ms-client-request-id", requestID)
		for name, value := range uploadHeaders {
			if blockedUploadHeader[strings.ToLower(strings.TrimSpace(name))] {
				continue
			}
			req.Header.Set(name, value)
		}

		var (
			failure     error
			retryable   bool
			serverDelay time.Duration
			hasDelay    bool
		)
		resp, errDo := client.Do(req)
		if errDo != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			var urlErr *url.Error
			if errors.As(errDo, &urlErr) {
				errDo = urlErr.Err
			}
			failure = fmt.Errorf("codexvideo: blob upload to %s failed after %d ms (azure_client_request_id=%s): %v",
				host, nowFunc().Sub(started).Milliseconds(), requestID, errDo)
			retryable = true
		} else {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxErrorBodyBytes))
			closeBody(resp)
			if resp.StatusCode >= 200 && resp.StatusCode <= 299 {
				return nil
			}
			failure = fmt.Errorf("codexvideo: blob upload to %s failed with status %d (azure_client_request_id=%s, azure_request_id=%s, azure_error_code=%s)",
				host, resp.StatusCode, requestID, headerOr(resp.Header, "x-ms-request-id"), headerOr(resp.Header, "x-ms-error-code"))
			retryable = resp.StatusCode == http.StatusBadGateway || resp.StatusCode == http.StatusServiceUnavailable || resp.StatusCode == http.StatusGatewayTimeout
			serverDelay, hasDelay = blobRetryAfter(resp.Header)
		}
		if !retryable || attempt >= maxBlobAttempts {
			return failure
		}
		delay := serverDelay
		if !hasDelay {
			delay = backoff(blobBackoffBase, attempt)
		}
		if err = sleepContext(ctx, delay); err != nil {
			return err
		}
	}
}

func validateUploadURL(raw string) (*url.URL, error) {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme != "https" || parsed.User != nil || parsed.Opaque != "" {
		return nil, errors.New("codexvideo: upload_url is not an allowed HTTPS upload URL")
	}
	if port := parsed.Port(); port != "" && port != "443" {
		return nil, errors.New("codexvideo: upload_url is not an allowed HTTPS upload URL")
	}
	// File creation may return a same-origin upload URL on the backend itself.
	// Allow only the exact backend authority without trusting its subdomains.
	if sameOriginUploadHost(parsed) {
		if parsed.Path == "" || parsed.Path == "/" || parsed.Fragment != "" || strings.Contains(raw, "#") {
			return nil, errors.New("codexvideo: upload_url is not an allowed HTTPS upload URL")
		}
		return parsed, nil
	}
	host := strings.ToLower(parsed.Hostname())
	for _, suffix := range uploadHostSuffixes {
		if len(host) > len(suffix) && strings.HasSuffix(host, suffix) && validHostLabels(strings.TrimSuffix(host, suffix)) {
			return parsed, nil
		}
	}
	return nil, errors.New("codexvideo: upload_url host is not a known upload host")
}

func sameOriginUploadHost(parsed *url.URL) bool {
	origin, err := url.Parse(backendBaseURL)
	if err != nil || origin.Scheme != "https" || origin.Host == "" {
		return false
	}
	originHost := origin.Hostname()
	if port := origin.Port(); port != "" && port != "443" {
		return strings.EqualFold(parsed.Host, origin.Host)
	}
	return strings.EqualFold(parsed.Host, originHost) || strings.EqualFold(parsed.Host, originHost+":443")
}

func validHostLabels(prefix string) bool {
	for _, label := range strings.Split(prefix, ".") {
		if label == "" {
			return false
		}
		for i := 0; i < len(label); i++ {
			c := label[i]
			if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
				return false
			}
		}
	}
	return true
}

func framesFromResult(result []byte) ([]string, error) {
	var payload struct {
		IsError bool `json:"isError"`
		Content []struct {
			Type     string `json:"type"`
			Text     string `json:"text"`
			Data     string `json:"data"`
			MimeType string `json:"mimeType"`
		} `json:"content"`
	}
	if err := json.Unmarshal(result, &payload); err != nil {
		return nil, fmt.Errorf("codexvideo: decode video_view result: %w", err)
	}
	var text string
	frames := make([]string, 0, maxFrames)
	for _, block := range payload.Content {
		switch block.Type {
		case "text":
			if text == "" {
				text = block.Text
			}
		case "image":
			if len(frames) == maxFrames {
				continue
			}
			if !validImageMIME(block.MimeType) {
				return nil, fmt.Errorf("codexvideo: video_view returned unsupported image type %q", truncate(block.MimeType))
			}
			if _, err := base64.StdEncoding.ValidateString(block.Data); err != nil || block.Data == "" {
				return nil, errors.New("codexvideo: video_view returned invalid base64 image data")
			}
			frames = append(frames, "data:"+block.MimeType+";base64,"+block.Data)
		}
	}
	if payload.IsError {
		return nil, fmt.Errorf("codexvideo: video_view failed: %s", truncate(text))
	}
	if len(frames) == 0 {
		return nil, fmt.Errorf("codexvideo: video_view returned no frames: %s", truncate(text))
	}
	return frames, nil
}

// videoFileName names WebM uploads by their EBML magic; video_view accepts MP4 and WebM.
func videoFileName(data []byte) string {
	if bytes.HasPrefix(data, []byte{0x1a, 0x45, 0xdf, 0xa3}) {
		return "video.webm"
	}
	return "video.mp4"
}

func validImageMIME(mime string) bool {
	subtype, ok := strings.CutPrefix(mime, "image/")
	if !ok || subtype == "" || len(mime) > 100 {
		return false
	}
	for i := 0; i < len(subtype); i++ {
		c := subtype[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '.' || c == '+' || c == '-') {
			return false
		}
	}
	return true
}

// validFileID matches the video_view source_ref pattern ^sediment://file_[a-zA-Z0-9_-]+$.
func validFileID(id string) bool {
	rest, ok := strings.CutPrefix(id, "file_")
	if !ok || rest == "" || len(id) > maxSourceRef-len(fileURIPrefix) {
		return false
	}
	for i := 0; i < len(rest); i++ {
		c := rest[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-') {
			return false
		}
	}
	return true
}

func blobRetryAfter(header http.Header) (time.Duration, bool) {
	if ms, err := strconv.ParseUint(strings.TrimSpace(header.Get("x-ms-retry-after-ms")), 10, 32); err == nil {
		return time.Duration(ms) * time.Millisecond, true
	}
	value := strings.TrimSpace(header.Get("Retry-After"))
	if value == "" {
		return 0, false
	}
	if seconds, err := strconv.ParseUint(value, 10, 32); err == nil {
		return time.Duration(seconds) * time.Second, true
	}
	if at, err := http.ParseTime(value); err == nil {
		return max(at.Sub(nowFunc()), 0), true
	}
	return 0, false
}

func backoff(base time.Duration, attempt int) time.Duration {
	raw := base << (attempt - 1)
	return time.Duration(float64(raw) * (0.9 + 0.2*rand.Float64()))
}

func defaultSleep(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func setAll(doc *ojson.Doc, pairs ...any) error {
	for i := 0; i+1 < len(pairs); i += 2 {
		path, _ := pairs[i].(string)
		if err := doc.Set(path, pairs[i+1]); err != nil {
			return fmt.Errorf("codexvideo: build request field %s: %w", path, err)
		}
	}
	return nil
}

func readLimited(r io.Reader, limit int64) ([]byte, error) {
	payload, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(payload)) > limit {
		return payload[:limit], fmt.Errorf("response exceeds %d bytes", limit)
	}
	return payload, nil
}

func closeBody(resp *http.Response) {
	_ = resp.Body.Close()
}

func headerOr(header http.Header, name string) string {
	if value := header.Get(name); value != "" {
		return value
	}
	return "missing"
}

func errorBody(payload []byte) string {
	return truncate(strings.TrimSpace(string(payload)))
}

func truncate(s string) string {
	if len(s) > maxErrorBodyBytes {
		return s[:maxErrorBodyBytes] + "..."
	}
	return s
}
