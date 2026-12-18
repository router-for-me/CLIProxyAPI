// Package codexvideo talks to the ChatGPT-hosted Codex Apps video tool.
//
// The wire protocol follows openai/codex rust-v0.177.4:
// codex-rs/codex-api/src/files.rs for uploads and the streamable HTTP MCP
// client used for the host-owned codex_apps server (codex-mcp).
package codexvideo

import (
	"bufio"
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
)

const (
	backendBaseURL = "https://chatgpt.com/backend-api"
	filesURL       = backendBaseURL + "/files"
	mcpURL         = backendBaseURL + "/ps/mcp"

	fileURIPrefix   = "sediment://"
	fileUseCase     = "codex"
	uploadLimit     = 512 * 1024 * 1024
	maxBlobAttempts = 5

	videoConnectorID = "connector_openai_video_tool"
	videoViewTool    = "video_understanding.video_view"
	videoViewAction  = "video_view"
	// Copied from the tool's tools/list _meta._codex_apps entry, which Codex forwards on tools/call.
	videoViewResourceURI = "/connector_openai_video_tool/implicit_link::connector_openai_video_tool/video_view"

	mcpProtocolVersion = "2025-06-18"
	mcpClientName      = "codex-mcp-client"
	mcpClientVersion   = "0.177.4"
	productSKU         = "codex"
	originator         = "codex_cli_rs"

	viewResolution = 360
	maxFrames      = 12
	maxSourceRef   = 1024

	maxJSONResponseBytes = 1 << 20
	maxMCPResponseBytes  = 64 << 20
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
type Remote struct {
	Client    *http.Client
	Token     string
	AccountID string
}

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
	client := r.httpClient()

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

	call := ojson.NewDocString(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{}}`)
	if err := setAll(call,
		"params.name", videoViewTool,
		"params._meta._codex_apps.resource_uri", videoViewResourceURI,
		"params._meta._codex_apps.contains_mcp_source", true,
		"params._meta._codex_apps.call_id", "call_"+uuid.NewString(),
	); err != nil {
		return nil, err
	}
	if err := call.SetRawBytes("params.arguments", args.Bytes()); err != nil {
		return nil, err
	}

	session := &mcpSession{remote: r, client: r.httpClient()}
	defer session.close(ctx)
	if err := session.initialize(ctx); err != nil {
		return nil, err
	}
	result, err := session.request(ctx, call.Bytes(), "1")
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

// httpClient never follows redirects, so credentials and signed URLs cannot leak to another origin.
func (r Remote) httpClient() *http.Client {
	client := http.Client{}
	if r.Client != nil {
		client = *r.Client
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &client
}

func (r Remote) setAuthHeaders(header http.Header) {
	header.Set("Authorization", "Bearer "+strings.TrimSpace(r.Token))
	if accountID := strings.TrimSpace(r.AccountID); accountID != "" {
		header.Set("ChatGPT-Account-ID", accountID)
	}
}

func (r Remote) postBackendJSON(ctx context.Context, client *http.Client, target string, body []byte) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("codexvideo: build request: %w", err)
	}
	r.setAuthHeaders(req.Header)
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

type mcpSession struct {
	remote    Remote
	client    *http.Client
	sessionID string
	protocol  string
}

func (s *mcpSession) initialize(ctx context.Context) error {
	init := ojson.NewDocString(`{"jsonrpc":"2.0","id":0,"method":"initialize","params":{"capabilities":{}}}`)
	if err := setAll(init,
		"params.protocolVersion", mcpProtocolVersion,
		"params.clientInfo.name", mcpClientName,
		"params.clientInfo.title", "Codex",
		"params.clientInfo.version", mcpClientVersion,
	); err != nil {
		return err
	}
	result, err := s.request(ctx, init.Bytes(), "0")
	if err != nil {
		return err
	}
	s.protocol = ojson.GetBytes(result, "protocolVersion").String()
	if s.protocol == "" {
		return errors.New("codexvideo: MCP initialize response has no protocolVersion")
	}
	_, err = s.post(ctx, []byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}`), "")
	return err
}

// request posts one JSON-RPC request and returns its result.
func (s *mcpSession) request(ctx context.Context, body []byte, id string) ([]byte, error) {
	message, err := s.post(ctx, body, id)
	if err != nil {
		return nil, err
	}
	if message == nil {
		return nil, errors.New("codexvideo: MCP server accepted a request without a response")
	}
	if rpcErr := ojson.GetBytes(message, "error"); rpcErr.Exists() {
		return nil, fmt.Errorf("codexvideo: MCP error %d: %s", rpcErr.Get("code").Int(), truncate(rpcErr.Get("message").String()))
	}
	result := ojson.GetBytes(message, "result")
	if !result.Exists() {
		return nil, errors.New("codexvideo: MCP response has no result")
	}
	return []byte(result.Raw), nil
}

// post sends one message using the streamable HTTP transport. For requests it
// returns the response message whose id matches; server notifications and
// requests interleaved on the event stream are skipped.
func (s *mcpSession) post(ctx context.Context, body []byte, id string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, mcpURL, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("codexvideo: build MCP request: %w", err)
	}
	s.setHeaders(req.Header)
	req.Header.Set("Accept", "text/event-stream, application/json")
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("codexvideo: MCP request: %w", err)
	}
	defer closeBody(resp)
	if session := resp.Header.Get("Mcp-Session-Id"); session != "" && s.sessionID == "" {
		s.sessionID = session
	}
	if resp.StatusCode == http.StatusAccepted || resp.StatusCode == http.StatusNoContent {
		return nil, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusTooManyRequests {
			return nil, upstreamStatus{code: resp.StatusCode}
		}
		payload, _ := readLimited(resp.Body, maxErrorBodyBytes)
		if resp.StatusCode == http.StatusNotFound && s.sessionID != "" {
			return nil, errors.New("codexvideo: MCP session expired with 404 Not Found")
		}
		return nil, fmt.Errorf("codexvideo: MCP request failed with status %d: %s", resp.StatusCode, errorBody(payload))
	}
	if id == "" {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxErrorBodyBytes))
		return nil, nil
	}
	body2 := &limitedReader{r: resp.Body, remaining: maxMCPResponseBytes}
	mediaType := strings.ToLower(strings.TrimSpace(strings.Split(resp.Header.Get("Content-Type"), ";")[0]))
	switch mediaType {
	case "text/event-stream":
		return readEventStream(body2, id)
	case "application/json":
		payload, errRead := io.ReadAll(body2)
		if errRead != nil {
			return nil, fmt.Errorf("codexvideo: read MCP response: %w", errRead)
		}
		if !isResponseFor(payload, id) {
			return nil, errors.New("codexvideo: MCP response id does not match the request")
		}
		return payload, nil
	default:
		return nil, fmt.Errorf("codexvideo: unexpected MCP response content type %q", mediaType)
	}
}

func (s *mcpSession) setHeaders(header http.Header) {
	s.remote.setAuthHeaders(header)
	header.Set("X-OpenAI-Product-Sku", productSKU)
	header.Set("originator", originator)
	if s.sessionID != "" {
		header.Set("Mcp-Session-Id", s.sessionID)
	}
	if s.protocol != "" {
		header.Set("MCP-Protocol-Version", s.protocol)
	}
}

// close ends the server session; failures are ignored because the frames are already read.
func (s *mcpSession) close(ctx context.Context) {
	if s.sessionID == "" || ctx.Err() != nil {
		return
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, mcpURL, nil)
	if err != nil {
		return
	}
	s.setHeaders(req.Header)
	resp, err := s.client.Do(req)
	if err != nil {
		return
	}
	closeBody(resp)
}

func readEventStream(body io.Reader, id string) ([]byte, error) {
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 0, 64*1024), maxMCPResponseBytes)
	var (
		data      bytes.Buffer
		hasData   bool
		eventName string
	)
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			if hasData && (eventName == "" || eventName == "message") && isResponseFor(data.Bytes(), id) {
				return append([]byte(nil), data.Bytes()...), nil
			}
			data.Reset()
			hasData = false
			eventName = ""
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		field, value, _ := strings.Cut(line, ":")
		value = strings.TrimPrefix(value, " ")
		switch field {
		case "data":
			if hasData {
				data.WriteByte('\n')
			}
			data.WriteString(value)
			hasData = true
		case "event":
			eventName = value
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("codexvideo: read MCP event stream: %w", err)
	}
	if hasData && (eventName == "" || eventName == "message") && isResponseFor(data.Bytes(), id) {
		return append([]byte(nil), data.Bytes()...), nil
	}
	return nil, errors.New("codexvideo: MCP event stream ended without a response")
}

func isResponseFor(message []byte, id string) bool {
	parsed := ojson.ParseBytes(message)
	if parsed.Get("method").Exists() {
		return false
	}
	return strings.TrimSpace(parsed.Get("id").Raw) == id && (parsed.Get("result").Exists() || parsed.Get("error").Exists())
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

type limitedReader struct {
	r         io.Reader
	remaining int64
}

func (l *limitedReader) Read(p []byte) (int, error) {
	if l.remaining <= 0 {
		return 0, fmt.Errorf("response exceeds %d bytes", maxMCPResponseBytes)
	}
	if int64(len(p)) > l.remaining {
		p = p[:l.remaining]
	}
	n, err := l.r.Read(p)
	l.remaining -= int64(n)
	return n, err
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
