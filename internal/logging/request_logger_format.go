package logging

import (
	"bytes"
	"compress/flate"
	"compress/gzip"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/andybalholm/brotli"
	"github.com/klauspost/compress/zstd"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/buildinfo"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/interfaces"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	log "github.com/sirupsen/logrus"
)

func (l *FileRequestLogger) writeNonStreamingLog(
	w io.Writer,
	url, method string,
	requestHeaders map[string][]string,
	requestBody []byte,
	requestBodyPath string,
	websocketTimeline []byte,
	websocketTimelineSource *FileBodySource,
	apiRequest []byte,
	apiRequestSource *FileBodySource,
	apiResponse []byte,
	apiResponseSource *FileBodySource,
	apiWebsocketTimeline []byte,
	apiWebsocketTimelineSource *FileBodySource,
	apiResponseErrors []*interfaces.ErrorMessage,
	statusCode int,
	responseHeaders map[string][]string,
	response []byte,
	decompressErr error,
	requestTimestamp time.Time,
	apiResponseTimestamp time.Time,
) error {
	return l.writeNonStreamingLogInput(w, NonStreamingLogInput{
		URL:                        url,
		Method:                     method,
		RequestHeaders:             requestHeaders,
		RequestBody:                requestBody,
		StatusCode:                 statusCode,
		ResponseHeaders:            responseHeaders,
		WebsocketTimeline:          websocketTimeline,
		WebsocketTimelineSource:    websocketTimelineSource,
		APIRequest:                 apiRequest,
		APIRequestSource:           apiRequestSource,
		APIResponse:                apiResponse,
		APIResponseSource:          apiResponseSource,
		APIWebsocketTimeline:       apiWebsocketTimeline,
		APIWebsocketTimelineSource: apiWebsocketTimelineSource,
		APIResponseErrors:          apiResponseErrors,
		RequestTimestamp:           requestTimestamp,
		APIResponseTimestamp:       apiResponseTimestamp,
	}, requestBodyPath, response, decompressErr)
}

func (l *FileRequestLogger) writeNonStreamingLogInput(
	w io.Writer,
	input NonStreamingLogInput,
	requestBodyPath string,
	response []byte,
	decompressErr error,
) error {
	apiResponseErrors, diagnostics := splitResponseDiagnostics(input.APIResponseErrors)
	requestTimestamp := input.RequestTimestamp
	if requestTimestamp.IsZero() {
		requestTimestamp = time.Now()
	}
	isWebsocketTranscript := hasSectionPayload(input.WebsocketTimeline) || hasFileBodySourcePayload(input.WebsocketTimelineSource)
	downstreamTransport := inferDownstreamTransport(input.RequestHeaders, input.WebsocketTimeline, input.WebsocketTimelineSource)
	upstreamTransport := inferUpstreamTransportWithWriter(input.APIRequestWriter != nil, input.APIRequest, input.APIRequestSource, input.APIResponse, input.APIResponseSource, input.APIWebsocketTimeline, input.APIWebsocketTimelineSource, apiResponseErrors)
	if errWrite := writeRequestInfoWithBodyWriter(w, input.URL, input.Method, input.RequestHeaders, input.RequestBody, requestBodyPath, input.RequestBodyWriter, requestTimestamp, downstreamTransport, upstreamTransport, !isWebsocketTranscript); errWrite != nil {
		return errWrite
	}
	if errWrite := writeAPISectionWithSource(w, "=== WEBSOCKET TIMELINE ===\n", "=== WEBSOCKET TIMELINE", input.WebsocketTimeline, input.WebsocketTimelineSource, time.Time{}); errWrite != nil {
		return errWrite
	}
	if errWrite := writeAPISectionWithSource(w, "=== API WEBSOCKET TIMELINE ===\n", "=== API WEBSOCKET TIMELINE", input.APIWebsocketTimeline, input.APIWebsocketTimelineSource, time.Time{}); errWrite != nil {
		return errWrite
	}
	if errWrite := writePreformattedAPISectionWithWriter(w, "=== API REQUEST ===\n", "=== API REQUEST", input.APIRequest, input.APIRequestWriter, input.APIRequestSource, time.Time{}); errWrite != nil {
		return errWrite
	}
	if errWrite := writeAPIErrorResponses(w, apiResponseErrors); errWrite != nil {
		return errWrite
	}
	if errWrite := writePreformattedAPISectionWithSource(w, "=== API RESPONSE ===\n", "=== API RESPONSE", input.APIResponse, input.APIResponseSource, input.APIResponseTimestamp); errWrite != nil {
		return errWrite
	}
	if isWebsocketTranscript {
		// Keep websocket exchanges in their timelines; include only local diagnostics here.
		if len(diagnostics) == 0 {
			return nil
		}
		return writeResponseSection(w, 0, false, nil, nil, nil, true, diagnostics)
	}
	return writeResponseSection(w, input.StatusCode, true, input.ResponseHeaders, bytes.NewReader(response), decompressErr, true, diagnostics)
}

// sortedHeaderKeys returns header keys in a stable order so logs rendered from
// independently copied maps (streaming vs buffered) stay byte-identical.
func sortedHeaderKeys(headers map[string][]string) []string {
	keys := make([]string, 0, len(headers))
	for key := range headers {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func writeRequestInfoWithBody(
	w io.Writer,
	url, method string,
	headers map[string][]string,
	body []byte,
	bodyPath string,
	timestamp time.Time,
	downstreamTransport string,
	upstreamTransport string,
	includeBody bool,
) error {
	return writeRequestInfoWithBodyWriter(w, url, method, headers, body, bodyPath, nil, timestamp, downstreamTransport, upstreamTransport, includeBody)
}

func writeRequestInfoWithBodyWriter(
	w io.Writer,
	url, method string,
	headers map[string][]string,
	body []byte,
	bodyPath string,
	bodyWriter io.WriterTo,
	timestamp time.Time,
	downstreamTransport string,
	upstreamTransport string,
	includeBody bool,
) error {
	if _, errWrite := io.WriteString(w, "=== REQUEST INFO ===\n"); errWrite != nil {
		return errWrite
	}
	if _, errWrite := io.WriteString(w, fmt.Sprintf("Version: %s\n", buildinfo.Version)); errWrite != nil {
		return errWrite
	}
	if _, errWrite := io.WriteString(w, fmt.Sprintf("URL: %s\n", url)); errWrite != nil {
		return errWrite
	}
	if _, errWrite := io.WriteString(w, fmt.Sprintf("Method: %s\n", method)); errWrite != nil {
		return errWrite
	}
	if strings.TrimSpace(downstreamTransport) != "" {
		if _, errWrite := io.WriteString(w, fmt.Sprintf("Downstream Transport: %s\n", downstreamTransport)); errWrite != nil {
			return errWrite
		}
	}
	if strings.TrimSpace(upstreamTransport) != "" {
		if _, errWrite := io.WriteString(w, fmt.Sprintf("Upstream Transport: %s\n", upstreamTransport)); errWrite != nil {
			return errWrite
		}
	}
	if _, errWrite := io.WriteString(w, fmt.Sprintf("Timestamp: %s\n", timestamp.Format(time.RFC3339Nano))); errWrite != nil {
		return errWrite
	}
	if errWrite := writeSectionSpacing(w, 1); errWrite != nil {
		return errWrite
	}

	if _, errWrite := io.WriteString(w, "=== HEADERS ===\n"); errWrite != nil {
		return errWrite
	}
	for _, key := range sortedHeaderKeys(headers) {
		for _, value := range headers[key] {
			masked := util.MaskSensitiveHeaderValue(key, value)
			if _, errWrite := io.WriteString(w, fmt.Sprintf("%s: %s\n", key, masked)); errWrite != nil {
				return errWrite
			}
		}
	}
	if errWrite := writeSectionSpacing(w, 1); errWrite != nil {
		return errWrite
	}

	if !includeBody {
		return nil
	}

	if _, errWrite := io.WriteString(w, "=== REQUEST BODY ===\n"); errWrite != nil {
		return errWrite
	}

	bodyTrailingNewlines := 1
	if bodyWriter != nil {
		tracker := &trailingNewlineTrackingWriter{writer: w}
		written, errCopy := bodyWriter.WriteTo(tracker)
		if errCopy != nil {
			return errCopy
		}
		if written > 0 {
			bodyTrailingNewlines = tracker.trailingNewlines
		}
	} else if bodyPath != "" {
		bodyFile, errOpen := os.Open(bodyPath)
		if errOpen != nil {
			return errOpen
		}
		tracker := &trailingNewlineTrackingWriter{writer: w}
		written, errCopy := io.Copy(tracker, bodyFile)
		if errCopy != nil {
			if errClose := bodyFile.Close(); errClose != nil {
				log.WithError(errClose).Warn("failed to close request body temp file")
			}
			return errCopy
		}
		if written > 0 {
			bodyTrailingNewlines = tracker.trailingNewlines
		}
		if errClose := bodyFile.Close(); errClose != nil {
			log.WithError(errClose).Warn("failed to close request body temp file")
		}
	} else if _, errWrite := w.Write(body); errWrite != nil {
		return errWrite
	} else if len(body) > 0 {
		bodyTrailingNewlines = countTrailingNewlinesBytes(body)
	}
	if errWrite := writeSectionSpacing(w, bodyTrailingNewlines); errWrite != nil {
		return errWrite
	}
	return nil
}

func countTrailingNewlinesBytes(payload []byte) int {
	count := 0
	for i := len(payload) - 1; i >= 0; i-- {
		if payload[i] != '\n' {
			break
		}
		count++
	}
	return count
}

func writeSectionSpacing(w io.Writer, trailingNewlines int) error {
	missingNewlines := 3 - trailingNewlines
	if missingNewlines <= 0 {
		return nil
	}
	_, errWrite := io.WriteString(w, strings.Repeat("\n", missingNewlines))
	return errWrite
}

type trailingNewlineTrackingWriter struct {
	writer           io.Writer
	trailingNewlines int
}

func (t *trailingNewlineTrackingWriter) Write(payload []byte) (int, error) {
	written, errWrite := t.writer.Write(payload)
	if written > 0 {
		writtenPayload := payload[:written]
		trailingNewlines := countTrailingNewlinesBytes(writtenPayload)
		if trailingNewlines == len(writtenPayload) {
			t.trailingNewlines += trailingNewlines
		} else {
			t.trailingNewlines = trailingNewlines
		}
	}
	return written, errWrite
}

func hasSectionPayload(payload []byte) bool {
	return len(bytes.TrimSpace(payload)) > 0
}

func hasFileBodySourcePayload(source *FileBodySource) bool {
	return source != nil && source.HasPayload()
}

func inferDownstreamTransport(headers map[string][]string, websocketTimeline []byte, websocketTimelineSource *FileBodySource) string {
	if hasSectionPayload(websocketTimeline) || hasFileBodySourcePayload(websocketTimelineSource) {
		return "websocket"
	}
	for key, values := range headers {
		if strings.EqualFold(strings.TrimSpace(key), "Upgrade") {
			for _, value := range values {
				if strings.EqualFold(strings.TrimSpace(value), "websocket") {
					return "websocket"
				}
			}
		}
	}
	return "http"
}

func inferUpstreamTransport(apiRequest []byte, apiRequestSource *FileBodySource, apiResponse []byte, apiResponseSource *FileBodySource, apiWebsocketTimeline []byte, apiWebsocketTimelineSource *FileBodySource, apiResponseErrors []*interfaces.ErrorMessage) string {
	return inferUpstreamTransportWithWriter(false, apiRequest, apiRequestSource, apiResponse, apiResponseSource, apiWebsocketTimeline, apiWebsocketTimelineSource, apiResponseErrors)
}

func inferUpstreamTransportWithWriter(hasAPIRequestWriter bool, apiRequest []byte, apiRequestSource *FileBodySource, apiResponse []byte, apiResponseSource *FileBodySource, apiWebsocketTimeline []byte, apiWebsocketTimelineSource *FileBodySource, _ []*interfaces.ErrorMessage) string {
	hasHTTP := hasAPIRequestWriter || hasSectionPayload(apiRequest) || hasFileBodySourcePayload(apiRequestSource) || hasSectionPayload(apiResponse) || hasFileBodySourcePayload(apiResponseSource)
	hasWS := hasSectionPayload(apiWebsocketTimeline) || hasFileBodySourcePayload(apiWebsocketTimelineSource)
	switch {
	case hasHTTP && hasWS:
		return "websocket+http"
	case hasWS:
		return "websocket"
	case hasHTTP:
		return "http"
	default:
		return ""
	}
}

func writeLogPart(w io.Writer, payload []byte, prependNewline bool) error {
	if w == nil {
		return nil
	}
	if prependNewline {
		if _, errWrite := io.WriteString(w, "\n"); errWrite != nil {
			return errWrite
		}
	}
	if _, errWrite := w.Write(payload); errWrite != nil {
		return errWrite
	}
	if !bytes.HasSuffix(payload, []byte("\n")) {
		if _, errWrite := io.WriteString(w, "\n"); errWrite != nil {
			return errWrite
		}
	}
	return nil
}

func writeAPISection(w io.Writer, sectionHeader string, sectionPrefix string, payload []byte, timestamp time.Time) error {
	if len(payload) == 0 {
		return nil
	}

	if bytes.HasPrefix(payload, []byte(sectionPrefix)) {
		if _, errWrite := w.Write(payload); errWrite != nil {
			return errWrite
		}
	} else {
		if _, errWrite := io.WriteString(w, sectionHeader); errWrite != nil {
			return errWrite
		}
		if !timestamp.IsZero() {
			if _, errWrite := io.WriteString(w, fmt.Sprintf("Timestamp: %s\n", timestamp.Format(time.RFC3339Nano))); errWrite != nil {
				return errWrite
			}
		}
		if _, errWrite := w.Write(payload); errWrite != nil {
			return errWrite
		}
	}

	if errWrite := writeSectionSpacing(w, countTrailingNewlinesBytes(payload)); errWrite != nil {
		return errWrite
	}
	return nil
}

func writeAPISectionWithSource(w io.Writer, sectionHeader string, sectionPrefix string, payload []byte, source *FileBodySource, timestamp time.Time) error {
	if !hasFileBodySourcePayload(source) {
		return writeAPISection(w, sectionHeader, sectionPrefix, payload, timestamp)
	}
	if len(payload) > 0 {
		if errWrite := writeAPISection(w, sectionHeader, sectionPrefix, payload, timestamp); errWrite != nil {
			return errWrite
		}
	}
	if _, errWrite := io.WriteString(w, sectionHeader); errWrite != nil {
		return errWrite
	}
	if !timestamp.IsZero() {
		if _, errWrite := io.WriteString(w, fmt.Sprintf("Timestamp: %s\n", timestamp.Format(time.RFC3339Nano))); errWrite != nil {
			return errWrite
		}
	}
	tracker := &trailingNewlineTrackingWriter{writer: w}
	if _, errWrite := source.WriteTo(tracker); errWrite != nil {
		return errWrite
	}
	if errWrite := writeSectionSpacing(w, tracker.trailingNewlines); errWrite != nil {
		return errWrite
	}
	return nil
}

func writePreformattedAPISectionWithSource(w io.Writer, sectionHeader string, sectionPrefix string, payload []byte, source *FileBodySource, timestamp time.Time) error {
	return writePreformattedAPISectionWithWriter(w, sectionHeader, sectionPrefix, payload, nil, source, timestamp)
}

func writePreformattedAPISectionWithWriter(w io.Writer, sectionHeader string, sectionPrefix string, payload []byte, writer io.WriterTo, source *FileBodySource, timestamp time.Time) error {
	if len(payload) > 0 {
		if errWrite := writeAPISection(w, sectionHeader, sectionPrefix, payload, timestamp); errWrite != nil {
			return errWrite
		}
	}
	if writer != nil {
		sw := newSectionPrefixWriter(w, sectionHeader, sectionPrefix, timestamp)
		if _, errWrite := writer.WriteTo(sw); errWrite != nil {
			return errWrite
		}
		if errFlush := sw.Flush(); errFlush != nil {
			return errFlush
		}
		if sw.written {
			if errWrite := writeSectionSpacing(w, sw.trailingNewlines); errWrite != nil {
				return errWrite
			}
		}
	}
	if hasFileBodySourcePayload(source) {
		tracker := &trailingNewlineTrackingWriter{writer: w}
		if _, errWrite := source.WriteTo(tracker); errWrite != nil {
			return errWrite
		}
		if errWrite := writeSectionSpacing(w, tracker.trailingNewlines); errWrite != nil {
			return errWrite
		}
	}
	return nil
}

type sectionPrefixWriter struct {
	writer           io.Writer
	sectionHeader    string
	sectionPrefix    []byte
	timestamp        time.Time
	headerDecided    bool
	prefixStorage    [32]byte
	prefixBuf        []byte
	written          bool
	trailingNewlines int
}

func newSectionPrefixWriter(w io.Writer, sectionHeader string, sectionPrefix string, timestamp time.Time) *sectionPrefixWriter {
	sw := &sectionPrefixWriter{
		writer:        w,
		sectionHeader: sectionHeader,
		sectionPrefix: []byte(sectionPrefix),
		timestamp:     timestamp,
	}
	if len(sw.sectionPrefix) <= len(sw.prefixStorage) {
		sw.prefixBuf = sw.prefixStorage[:0]
	} else {
		sw.prefixBuf = make([]byte, 0, len(sw.sectionPrefix))
	}
	return sw
}

func (s *sectionPrefixWriter) writeHeader() error {
	if _, errWrite := io.WriteString(s.writer, s.sectionHeader); errWrite != nil {
		return errWrite
	}
	if !s.timestamp.IsZero() {
		if _, errWrite := io.WriteString(s.writer, fmt.Sprintf("Timestamp: %s\n", s.timestamp.Format(time.RFC3339Nano))); errWrite != nil {
			return errWrite
		}
	}
	return nil
}

func (s *sectionPrefixWriter) writePayload(payload []byte) (int, error) {
	if len(payload) == 0 {
		return 0, nil
	}
	written, errWrite := s.writer.Write(payload)
	if written > 0 {
		s.written = true
		writtenPayload := payload[:written]
		trailing := countTrailingNewlinesBytes(writtenPayload)
		if trailing == len(writtenPayload) {
			s.trailingNewlines += trailing
		} else {
			s.trailingNewlines = trailing
		}
	}
	return written, errWrite
}

func (s *sectionPrefixWriter) Write(payload []byte) (int, error) {
	if len(payload) == 0 {
		return 0, nil
	}
	if s.headerDecided {
		return s.writePayload(payload)
	}
	if len(s.sectionPrefix) == 0 {
		s.headerDecided = true
		return s.writePayload(payload)
	}
	if len(s.prefixBuf) == 0 && len(payload) >= len(s.sectionPrefix) {
		if !bytes.HasPrefix(payload, s.sectionPrefix) {
			if errHeader := s.writeHeader(); errHeader != nil {
				return 0, errHeader
			}
		}
		s.headerDecided = true
		return s.writePayload(payload)
	}

	need := len(s.sectionPrefix) - len(s.prefixBuf)
	take := len(payload)
	if take > need {
		take = need
	}
	s.prefixBuf = append(s.prefixBuf, payload[:take]...)
	if len(s.prefixBuf) < len(s.sectionPrefix) && bytes.HasPrefix(s.sectionPrefix, s.prefixBuf) {
		return take, nil
	}

	if !bytes.Equal(s.prefixBuf, s.sectionPrefix) {
		if errHeader := s.writeHeader(); errHeader != nil {
			return 0, errHeader
		}
	}
	s.headerDecided = true
	nPrefix, errPrefix := s.writePayload(s.prefixBuf)
	if errPrefix != nil {
		return 0, errPrefix
	}
	if nPrefix < len(s.prefixBuf) {
		return 0, io.ErrShortWrite
	}
	s.prefixBuf = s.prefixBuf[:0]
	if take < len(payload) {
		nRest, errRest := s.writePayload(payload[take:])
		return take + nRest, errRest
	}
	return take, nil
}

func (s *sectionPrefixWriter) Flush() error {
	if s.headerDecided || len(s.prefixBuf) == 0 {
		return nil
	}
	if errHeader := s.writeHeader(); errHeader != nil {
		return errHeader
	}
	s.headerDecided = true
	nPrefix, errPrefix := s.writePayload(s.prefixBuf)
	if errPrefix != nil {
		return errPrefix
	}
	if nPrefix < len(s.prefixBuf) {
		return io.ErrShortWrite
	}
	s.prefixBuf = s.prefixBuf[:0]
	return nil
}

// splitResponseDiagnostics separates log-only local failures from API errors without
// changing the logger interfaces or treating a recovered attempt as a failed response.
func splitResponseDiagnostics(entries []*interfaces.ErrorMessage) ([]*interfaces.ErrorMessage, []string) {
	var apiErrors []*interfaces.ErrorMessage
	var diagnostics []string
	for _, entry := range entries {
		if entry == nil {
			continue
		}
		if diagnostic, ok := entry.Error.(responseDiagnostic); ok {
			diagnostics = append(diagnostics, string(diagnostic))
		} else {
			apiErrors = append(apiErrors, entry)
		}
	}
	return apiErrors, diagnostics
}

func writeAPIErrorResponses(w io.Writer, apiResponseErrors []*interfaces.ErrorMessage) error {
	for i := 0; i < len(apiResponseErrors); i++ {
		if apiResponseErrors[i] == nil {
			continue
		}
		if _, errWrite := io.WriteString(w, "=== API ERROR RESPONSE ===\n"); errWrite != nil {
			return errWrite
		}
		if _, errWrite := io.WriteString(w, fmt.Sprintf("HTTP Status: %d\n", apiResponseErrors[i].StatusCode)); errWrite != nil {
			return errWrite
		}
		trailingNewlines := 1
		if apiResponseErrors[i].Error != nil {
			errText := apiResponseErrors[i].Error.Error()
			if _, errWrite := io.WriteString(w, errText); errWrite != nil {
				return errWrite
			}
			if errText != "" {
				trailingNewlines = countTrailingNewlinesBytes([]byte(errText))
			}
		}
		if errWrite := writeSectionSpacing(w, trailingNewlines); errWrite != nil {
			return errWrite
		}
	}
	return nil
}

func writeResponseSection(w io.Writer, statusCode int, statusWritten bool, responseHeaders map[string][]string, responseReader io.Reader, decompressErr error, trailingNewline bool, diagnostics []string) error {
	if _, errWrite := io.WriteString(w, "=== RESPONSE ===\n"); errWrite != nil {
		return errWrite
	}
	if statusWritten {
		if _, errWrite := io.WriteString(w, fmt.Sprintf("Status: %d\n", statusCode)); errWrite != nil {
			return errWrite
		}
	}

	for _, diagnostic := range diagnostics {
		if _, errWrite := fmt.Fprintf(w, "Error: %s\n", diagnostic); errWrite != nil {
			return errWrite
		}
	}

	// Diagnostic-only websocket sections have no HTTP headers or body to display.
	if statusWritten || responseHeaders != nil || responseReader != nil {
		if _, errWrite := io.WriteString(w, "\nHeaders:\n"); errWrite != nil {
			return errWrite
		}
		if len(responseHeaders) == 0 {
			if _, errWrite := io.WriteString(w, "<none>\n"); errWrite != nil {
				return errWrite
			}
		}
		for _, key := range sortedHeaderKeys(responseHeaders) {
			for _, value := range responseHeaders[key] {
				if _, errWrite := io.WriteString(w, fmt.Sprintf("%s: %s\n", key, value)); errWrite != nil {
					return errWrite
				}
			}
		}
		if _, errWrite := io.WriteString(w, "\nBody:\n"); errWrite != nil {
			return errWrite
		}
		if responseReader != nil {
			if _, errCopy := io.Copy(w, responseReader); errCopy != nil {
				return errCopy
			}
		}
	}
	if decompressErr != nil {
		if _, errWrite := io.WriteString(w, fmt.Sprintf("\n[DECOMPRESSION ERROR: %v]", decompressErr)); errWrite != nil {
			return errWrite
		}
	}

	if trailingNewline {
		if _, errWrite := io.WriteString(w, "\n"); errWrite != nil {
			return errWrite
		}
	}
	return nil
}

// formatLogContent creates the complete log content for non-streaming requests.
//
// Parameters:
//   - url: The request URL
//   - method: The HTTP method
//   - headers: The request headers
//   - body: The request body
//   - websocketTimeline: The downstream websocket event timeline
//   - apiRequest: The API request data
//   - apiResponse: The API response data
//   - response: The raw response data
//   - status: The response status code
//   - responseHeaders: The response headers
//
// Returns:
//   - string: The formatted log content
func (l *FileRequestLogger) formatLogContent(url, method string, headers map[string][]string, body, websocketTimeline, apiRequest, apiResponse, apiWebsocketTimeline, response []byte, status int, responseHeaders map[string][]string, apiResponseErrors []*interfaces.ErrorMessage) string {
	apiResponseErrors, diagnostics := splitResponseDiagnostics(apiResponseErrors)
	var content strings.Builder
	isWebsocketTranscript := hasSectionPayload(websocketTimeline)
	downstreamTransport := inferDownstreamTransport(headers, websocketTimeline, nil)
	upstreamTransport := inferUpstreamTransport(apiRequest, nil, apiResponse, nil, apiWebsocketTimeline, nil, apiResponseErrors)

	// Request info
	content.WriteString(l.formatRequestInfo(url, method, headers, body, downstreamTransport, upstreamTransport, !isWebsocketTranscript))

	if len(websocketTimeline) > 0 {
		if bytes.HasPrefix(websocketTimeline, []byte("=== WEBSOCKET TIMELINE")) {
			content.Write(websocketTimeline)
			if !bytes.HasSuffix(websocketTimeline, []byte("\n")) {
				content.WriteString("\n")
			}
		} else {
			content.WriteString("=== WEBSOCKET TIMELINE ===\n")
			content.Write(websocketTimeline)
			content.WriteString("\n")
		}
		content.WriteString("\n")
	}

	if len(apiWebsocketTimeline) > 0 {
		if bytes.HasPrefix(apiWebsocketTimeline, []byte("=== API WEBSOCKET TIMELINE")) {
			content.Write(apiWebsocketTimeline)
			if !bytes.HasSuffix(apiWebsocketTimeline, []byte("\n")) {
				content.WriteString("\n")
			}
		} else {
			content.WriteString("=== API WEBSOCKET TIMELINE ===\n")
			content.Write(apiWebsocketTimeline)
			content.WriteString("\n")
		}
		content.WriteString("\n")
	}

	if len(apiRequest) > 0 {
		if bytes.HasPrefix(apiRequest, []byte("=== API REQUEST")) {
			content.Write(apiRequest)
			if !bytes.HasSuffix(apiRequest, []byte("\n")) {
				content.WriteString("\n")
			}
		} else {
			content.WriteString("=== API REQUEST ===\n")
			content.Write(apiRequest)
			content.WriteString("\n")
		}
		content.WriteString("\n")
	}

	for i := 0; i < len(apiResponseErrors); i++ {
		content.WriteString("=== API ERROR RESPONSE ===\n")
		content.WriteString(fmt.Sprintf("HTTP Status: %d\n", apiResponseErrors[i].StatusCode))
		content.WriteString(apiResponseErrors[i].Error.Error())
		content.WriteString("\n\n")
	}

	if len(apiResponse) > 0 {
		if bytes.HasPrefix(apiResponse, []byte("=== API RESPONSE")) {
			content.Write(apiResponse)
			if !bytes.HasSuffix(apiResponse, []byte("\n")) {
				content.WriteString("\n")
			}
		} else {
			content.WriteString("=== API RESPONSE ===\n")
			content.Write(apiResponse)
			content.WriteString("\n")
		}
		content.WriteString("\n")
	}

	if isWebsocketTranscript {
		if len(diagnostics) > 0 {
			content.WriteString("=== RESPONSE ===\n")
			for _, diagnostic := range diagnostics {
				content.WriteString(fmt.Sprintf("Error: %s\n", diagnostic))
			}
		}
		return content.String()
	}

	// Response section
	content.WriteString("=== RESPONSE ===\n")
	content.WriteString(fmt.Sprintf("Status: %d\n", status))
	for _, diagnostic := range diagnostics {
		content.WriteString(fmt.Sprintf("Error: %s\n", diagnostic))
	}

	content.WriteString("\nHeaders:\n")
	if len(responseHeaders) == 0 {
		content.WriteString("<none>\n")
	}
	for _, key := range sortedHeaderKeys(responseHeaders) {
		for _, value := range responseHeaders[key] {
			content.WriteString(fmt.Sprintf("%s: %s\n", key, value))
		}
	}

	content.WriteString("\nBody:\n")
	content.Write(response)
	content.WriteString("\n")

	return content.String()
}

// decompressResponse decompresses response data based on Content-Encoding header.
//
// Parameters:
//   - responseHeaders: The response headers
//   - response: The response data to decompress
//
// Returns:
//   - []byte: The decompressed response data
//   - error: An error if decompression fails, nil otherwise
func (l *FileRequestLogger) decompressResponse(responseHeaders map[string][]string, response []byte) ([]byte, error) {
	if responseHeaders == nil || len(response) == 0 {
		return response, nil
	}

	// Check Content-Encoding header
	var contentEncoding string
	for key, values := range responseHeaders {
		if strings.ToLower(key) == "content-encoding" && len(values) > 0 {
			contentEncoding = strings.ToLower(values[0])
			break
		}
	}

	switch contentEncoding {
	case "gzip":
		return l.decompressGzip(response)
	case "deflate":
		return l.decompressDeflate(response)
	case "br":
		return l.decompressBrotli(response)
	case "zstd":
		return l.decompressZstd(response)
	default:
		// No compression or unsupported compression
		return response, nil
	}
}

// decompressGzip decompresses gzip-encoded data.
//
// Parameters:
//   - data: The gzip-encoded data to decompress
//
// Returns:
//   - []byte: The decompressed data
//   - error: An error if decompression fails, nil otherwise
func (l *FileRequestLogger) decompressGzip(data []byte) ([]byte, error) {
	reader, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("failed to create gzip reader: %w", err)
	}
	defer func() {
		if errClose := reader.Close(); errClose != nil {
			log.WithError(errClose).Warn("failed to close gzip reader in request logger")
		}
	}()

	decompressed, err := io.ReadAll(reader)
	if err != nil {
		return nil, fmt.Errorf("failed to decompress gzip data: %w", err)
	}

	return decompressed, nil
}

// decompressDeflate decompresses deflate-encoded data.
//
// Parameters:
//   - data: The deflate-encoded data to decompress
//
// Returns:
//   - []byte: The decompressed data
//   - error: An error if decompression fails, nil otherwise
func (l *FileRequestLogger) decompressDeflate(data []byte) ([]byte, error) {
	reader := flate.NewReader(bytes.NewReader(data))
	defer func() {
		if errClose := reader.Close(); errClose != nil {
			log.WithError(errClose).Warn("failed to close deflate reader in request logger")
		}
	}()

	decompressed, err := io.ReadAll(reader)
	if err != nil {
		return nil, fmt.Errorf("failed to decompress deflate data: %w", err)
	}

	return decompressed, nil
}

// decompressBrotli decompresses brotli-encoded data.
//
// Parameters:
//   - data: The brotli-encoded data to decompress
//
// Returns:
//   - []byte: The decompressed data
//   - error: An error if decompression fails, nil otherwise
func (l *FileRequestLogger) decompressBrotli(data []byte) ([]byte, error) {
	reader := brotli.NewReader(bytes.NewReader(data))

	decompressed, err := io.ReadAll(reader)
	if err != nil {
		return nil, fmt.Errorf("failed to decompress brotli data: %w", err)
	}

	return decompressed, nil
}

// decompressZstd decompresses zstd-encoded data.
//
// Parameters:
//   - data: The zstd-encoded data to decompress
//
// Returns:
//   - []byte: The decompressed data
//   - error: An error if decompression fails, nil otherwise
func (l *FileRequestLogger) decompressZstd(data []byte) ([]byte, error) {
	decoder, err := zstd.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("failed to create zstd reader: %w", err)
	}
	defer decoder.Close()

	decompressed, err := io.ReadAll(decoder)
	if err != nil {
		return nil, fmt.Errorf("failed to decompress zstd data: %w", err)
	}

	return decompressed, nil
}

// formatRequestInfo creates the request information section of the log.
//
// Parameters:
//   - url: The request URL
//   - method: The HTTP method
//   - headers: The request headers
//   - body: The request body
//
// Returns:
//   - string: The formatted request information
func (l *FileRequestLogger) formatRequestInfo(url, method string, headers map[string][]string, body []byte, downstreamTransport string, upstreamTransport string, includeBody bool) string {
	var content strings.Builder

	content.WriteString("=== REQUEST INFO ===\n")
	content.WriteString(fmt.Sprintf("Version: %s\n", buildinfo.Version))
	content.WriteString(fmt.Sprintf("URL: %s\n", url))
	content.WriteString(fmt.Sprintf("Method: %s\n", method))
	if strings.TrimSpace(downstreamTransport) != "" {
		content.WriteString(fmt.Sprintf("Downstream Transport: %s\n", downstreamTransport))
	}
	if strings.TrimSpace(upstreamTransport) != "" {
		content.WriteString(fmt.Sprintf("Upstream Transport: %s\n", upstreamTransport))
	}
	content.WriteString(fmt.Sprintf("Timestamp: %s\n", time.Now().Format(time.RFC3339Nano)))
	content.WriteString("\n")

	content.WriteString("=== HEADERS ===\n")
	for _, key := range sortedHeaderKeys(headers) {
		for _, value := range headers[key] {
			masked := util.MaskSensitiveHeaderValue(key, value)
			content.WriteString(fmt.Sprintf("%s: %s\n", key, masked))
		}
	}
	content.WriteString("\n")

	if !includeBody {
		return content.String()
	}

	content.WriteString("=== REQUEST BODY ===\n")
	content.Write(body)
	content.WriteString("\n\n")

	return content.String()
}

func sortedHeaderKeys(headers map[string][]string) []string {
	if len(headers) == 0 {
		return nil
	}
	keys := make([]string, 0, len(headers))
	for key := range headers {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}
