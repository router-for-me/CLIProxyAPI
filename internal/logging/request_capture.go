package logging

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/interfaces"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
)

const (
	// MaxDeferredAPIRequestBodyBytes bounds total deferred upstream request bodies per HTTP request.
	MaxDeferredAPIRequestBodyBytes = 32 << 20 // 32 MiB
	// MaxDeferredAPIResponseBodyBytes bounds each upstream attempt's deferred response body.
	MaxDeferredAPIResponseBodyBytes = 64 << 10 // 64 KiB
	// MaxDeferredAPIResponseHeaderBytes bounds cloned response headers per upstream attempt.
	MaxDeferredAPIResponseHeaderBytes = 16 << 10 // 16 KiB
	// MaxTotalDeferredAPIResponseBodyBytes bounds total deferred upstream response payload
	// (body chunks and headers) across retries for a single HTTP request.
	MaxTotalDeferredAPIResponseBodyBytes = 512 << 10 // 512 KiB
	// MaxDeferredAPIResponseAttempts bounds the number of upstream response attempt slots retained per HTTP request.
	MaxDeferredAPIResponseAttempts = 16
	maxDeferredHeaderEntries       = 64
	maxResponseDiagnostics         = 32
)

// responseDiagnostic carries log-only details through the existing logger error channel.
// It must not affect HTTP status selection or be rendered as an upstream error response.
type responseDiagnostic string

func (e responseDiagnostic) Error() string { return string(e) }

type deferredAPIRequestCaptureDisabledKey struct{}
type deferredAPICaptureKey struct{}

// WithDeferredAPIRequestCaptureDisabled skips error-only upstream request and response capture
// for this context and its descendants. Full request logging is unaffected.
// Connection-scoped contexts keep this policy even when asynchronous callbacks
// outlive the handler and its pooled Gin context is reused.
func WithDeferredAPIRequestCaptureDisabled(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if capture := DeferredAPICaptureFromContext(ctx); capture != nil {
		capture.Close()
	}
	return context.WithValue(ctx, deferredAPIRequestCaptureDisabledKey{}, true)
}

// DeferredAPIRequestCaptureDisabled reports whether error-only capture is disabled.
func DeferredAPIRequestCaptureDisabled(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	disabled, _ := ctx.Value(deferredAPIRequestCaptureDisabledKey{}).(bool)
	return disabled
}

// DeferredAPIResponse renders the upstream response attempt sections of an
// error log from details captured while full request logging is disabled.
type DeferredAPIResponse interface {
	// HasPayload reports whether any upstream response metadata, body, or error was captured.
	HasPayload() bool
	// RenderAPIResponse returns upstream attempt sections only, or nil when no
	// upstream response details were captured. Local errors are reported elsewhere.
	RenderAPIResponse() []byte
}

// WithDeferredAPICapture attaches a request-scoped DeferredAPICapture to ctx so
// background stream producers record into the request's own synchronized holder
// without accessing a pooled Gin context.
func WithDeferredAPICapture(ctx context.Context, capture *DeferredAPICapture) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if capture == nil {
		return ctx
	}
	return context.WithValue(ctx, deferredAPICaptureKey{}, capture)
}

// DeferredAPICaptureFromContext returns the request-scoped DeferredAPICapture carried by ctx, if any.
func DeferredAPICaptureFromContext(ctx context.Context) *DeferredAPICapture {
	if ctx == nil {
		return nil
	}
	capture, _ := ctx.Value(deferredAPICaptureKey{}).(*DeferredAPICapture)
	return capture
}

// InheritDeferredCapture propagates error-only capture policy and any request-scoped
// DeferredAPICapture holder from src to dst.
func InheritDeferredCapture(dst, src context.Context) context.Context {
	if dst == nil {
		dst = context.Background()
	}
	if src == nil {
		return dst
	}
	if DeferredAPIRequestCaptureDisabled(dst) || DeferredAPIRequestCaptureDisabled(src) {
		return WithDeferredAPIRequestCaptureDisabled(dst)
	}
	if DeferredAPICaptureFromContext(dst) == nil {
		if capture := DeferredAPICaptureFromContext(src); capture != nil {
			dst = WithDeferredAPICapture(dst, capture)
		}
	}
	return dst
}

type deferredHeaderEntry struct {
	key   string
	value string
}

type deferredResponseAttempt struct {
	index            int
	capturedAt       time.Time
	status           int
	headers          []deferredHeaderEntry
	headersRecorded  bool
	headersTruncated bool
	body             []byte
	bodyHasContent   bool
	prevWasSSEEvent  bool
	bodyTruncated    bool
	hasError         bool
	requestBodyBytes int
}

func (a *deferredResponseAttempt) markCapturedAt() {
	if a.capturedAt.IsZero() {
		a.capturedAt = time.Now()
	}
}

func (a *deferredResponseAttempt) hasContent() bool {
	return a.status > 0 || a.headersRecorded || a.headersTruncated || a.bodyHasContent || a.bodyTruncated || a.hasError
}

type deferredAPIRequestItem struct {
	build    DeferredAPIRequest
	renderer DeferredAPIRequestRenderer
}

func (i deferredAPIRequestItem) isValid() bool {
	return i.renderer != nil || i.build != nil
}

func (i deferredAPIRequestItem) asCallback() DeferredAPIRequest {
	if i.build != nil {
		return i.build
	}
	if i.renderer != nil {
		return i.renderer.Render
	}
	return nil
}

func (i deferredAPIRequestItem) render() []byte {
	if i.renderer != nil {
		return i.renderer.Render()
	}
	if i.build != nil {
		return i.build()
	}
	return nil
}

// DeferredAPICapture retains bounded upstream request and response details for
// a single HTTP request while full request logging is disabled. Full logging also
// uses this holder for bounded local diagnostics. All operations are synchronized
// and become no-ops after Close so asynchronous stream workers
// cannot race with Finalize or leak into a reused Gin context.
type DeferredAPICapture struct {
	mu                   sync.Mutex
	requests             []deferredAPIRequestItem
	requestBytes         int
	attempts             []*deferredResponseAttempt
	omittedAttempts      int
	responseBytes        int
	diagnostics          []string
	diagnosticsTruncated bool
	closed               bool
}

// NewDeferredAPICapture constructs a fresh request-scoped DeferredAPICapture.
func NewDeferredAPICapture() *DeferredAPICapture {
	return &DeferredAPICapture{}
}

// Close marks the capture closed and releases buffered upstream payloads.
func (c *DeferredAPICapture) Close() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	c.requests = nil
	c.requestBytes = 0
	c.attempts = nil
	c.omittedAttempts = 0
	c.responseBytes = 0
	c.diagnostics = nil
	c.diagnosticsTruncated = false
}

// IsClosed reports whether Close has been called.
func (c *DeferredAPICapture) IsClosed() bool {
	if c == nil {
		return true
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed
}

// RecordRequest stores a deferred upstream request builder within MaxDeferredAPIRequestBodyBytes
// and opens the paired upstream response attempt slot.
func (c *DeferredAPICapture) RecordRequest(body []byte, build func(index int, capturedAt time.Time, capturedBody []byte, bodyEmpty, bodyTruncated bool) DeferredAPIRequest) (DeferredAPIRequest, int, bool) {
	if build == nil {
		return nil, 0, false
	}
	item, bytesUsed, _, ok := c.recordRequestItemWithReplace(body, false, func(index int, capturedAt time.Time, capturedBody []byte, bodyEmpty, bodyTruncated bool) deferredAPIRequestItem {
		return deferredAPIRequestItem{build: build(index, capturedAt, capturedBody, bodyEmpty, bodyTruncated)}
	})
	return item.asCallback(), bytesUsed, ok
}

// RecordRequestRenderer stores a streamable deferred upstream request renderer within
// MaxDeferredAPIRequestBodyBytes and opens the paired upstream response attempt slot.
func (c *DeferredAPICapture) RecordRequestRenderer(body []byte, build func(index int, capturedAt time.Time, capturedBody []byte, bodyEmpty, bodyTruncated bool) DeferredAPIRequestRenderer) (DeferredAPIRequest, int, bool) {
	if build == nil {
		return nil, 0, false
	}
	item, bytesUsed, _, ok := c.recordRequestItemWithReplace(body, false, func(index int, capturedAt time.Time, capturedBody []byte, bodyEmpty, bodyTruncated bool) deferredAPIRequestItem {
		return deferredAPIRequestItem{renderer: build(index, capturedAt, capturedBody, bodyEmpty, bodyTruncated)}
	})
	return item.asCallback(), bytesUsed, ok
}

// RecordRequestRendererFromWriterTo captures at most MaxDeferredAPIRequestBodyBytes
// directly from bodyWriter without materializing the full upstream body.
func (c *DeferredAPICapture) RecordRequestRendererFromWriterTo(bodyLen int, bodyWriter io.WriterTo, build func(index int, capturedAt time.Time, capturedBody []byte, bodyEmpty, bodyTruncated bool) DeferredAPIRequestRenderer) (DeferredAPIRequest, int, bool) {
	if build == nil {
		return nil, 0, false
	}
	item, bytesUsed, _, ok := c.recordRequestItemFromSource(false, func(remaining int) ([]byte, bool, bool) {
		return captureBoundedWriterTo(bodyLen, bodyWriter, remaining)
	}, func(index int, capturedAt time.Time, capturedBody []byte, bodyEmpty, bodyTruncated bool) deferredAPIRequestItem {
		return deferredAPIRequestItem{renderer: build(index, capturedAt, capturedBody, bodyEmpty, bodyTruncated)}
	})
	return item.asCallback(), bytesUsed, ok
}

var errCaptureLimitReached = errors.New("deferred capture body limit reached")

type boundedCaptureWriter struct {
	buf       []byte
	limit     int
	truncated bool
}

func (w *boundedCaptureWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	rem := w.limit - len(w.buf)
	if rem <= 0 {
		w.truncated = true
		return 0, errCaptureLimitReached
	}
	if len(p) > rem {
		w.buf = append(w.buf, p[:rem]...)
		w.truncated = true
		return rem, errCaptureLimitReached
	}
	w.buf = append(w.buf, p...)
	return len(p), nil
}

func captureBoundedWriterTo(bodyLen int, bodyWriter io.WriterTo, limit int) (capturedBody []byte, bodyEmpty bool, bodyTruncated bool) {
	if bodyWriter == nil || bodyLen == 0 {
		return nil, true, false
	}
	if limit <= 0 {
		if bodyLen > 0 {
			return nil, false, true
		}
		w := boundedCaptureWriter{limit: 0}
		_, _ = bodyWriter.WriteTo(&w)
		if w.truncated {
			return nil, false, true
		}
		return nil, true, false
	}
	capHint := 0
	if bodyLen > 0 {
		capHint = bodyLen
		if capHint > limit {
			capHint = limit
		}
	}
	w := boundedCaptureWriter{
		buf:   make([]byte, 0, capHint),
		limit: limit,
	}
	_, _ = bodyWriter.WriteTo(&w)
	if len(w.buf) == 0 && !w.truncated {
		return nil, true, false
	}
	return w.buf, false, w.truncated
}

// RecordOrReplacePendingRequest replaces the trailing request builder when its paired
// response attempt has recorded no response details yet (for example when a websocket
// request is immediately rejected during its HTTP upgrade handshake), or appends a new
// request attempt otherwise.
func (c *DeferredAPICapture) RecordOrReplacePendingRequest(body []byte, build func(index int, capturedAt time.Time, capturedBody []byte, bodyEmpty, bodyTruncated bool) DeferredAPIRequest) (DeferredAPIRequest, int, bool, bool) {
	if build == nil {
		return nil, 0, false, false
	}
	item, bytesUsed, replaced, ok := c.recordRequestItemWithReplace(body, true, func(index int, capturedAt time.Time, capturedBody []byte, bodyEmpty, bodyTruncated bool) deferredAPIRequestItem {
		return deferredAPIRequestItem{build: build(index, capturedAt, capturedBody, bodyEmpty, bodyTruncated)}
	})
	return item.asCallback(), bytesUsed, replaced, ok
}

// RecordOrReplacePendingRequestRenderer replaces the trailing request renderer when its paired
// response attempt has recorded no response details yet, or appends a new request attempt otherwise.
func (c *DeferredAPICapture) RecordOrReplacePendingRequestRenderer(body []byte, build func(index int, capturedAt time.Time, capturedBody []byte, bodyEmpty, bodyTruncated bool) DeferredAPIRequestRenderer) (DeferredAPIRequest, int, bool, bool) {
	if build == nil {
		return nil, 0, false, false
	}
	item, bytesUsed, replaced, ok := c.recordRequestItemWithReplace(body, true, func(index int, capturedAt time.Time, capturedBody []byte, bodyEmpty, bodyTruncated bool) deferredAPIRequestItem {
		return deferredAPIRequestItem{renderer: build(index, capturedAt, capturedBody, bodyEmpty, bodyTruncated)}
	})
	return item.asCallback(), bytesUsed, replaced, ok
}

func (c *DeferredAPICapture) recordRequestItemWithReplace(body []byte, replacePending bool, build func(index int, capturedAt time.Time, capturedBody []byte, bodyEmpty, bodyTruncated bool) deferredAPIRequestItem) (deferredAPIRequestItem, int, bool, bool) {
	return c.recordRequestItemFromSource(replacePending, func(remaining int) ([]byte, bool, bool) {
		captureLength := len(body)
		if captureLength > remaining {
			captureLength = remaining
		}
		return bytes.Clone(body[:captureLength]), len(body) == 0, captureLength < len(body)
	}, build)
}

func (c *DeferredAPICapture) recordRequestItemFromSource(replacePending bool, captureFn func(remaining int) (capturedBody []byte, bodyEmpty, bodyTruncated bool), build func(index int, capturedAt time.Time, capturedBody []byte, bodyEmpty, bodyTruncated bool) deferredAPIRequestItem) (deferredAPIRequestItem, int, bool, bool) {
	if c == nil || build == nil || captureFn == nil {
		return deferredAPIRequestItem{}, 0, false, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return deferredAPIRequestItem{}, 0, false, false
	}
	if replacePending && c.omittedAttempts == 0 && len(c.attempts) > 0 && len(c.requests) == len(c.attempts) {
		lastAttempt := c.attempts[len(c.attempts)-1]
		if lastAttempt != nil && !lastAttempt.hasContent() {
			c.requestBytes -= lastAttempt.requestBodyBytes
			if c.requestBytes < 0 {
				c.requestBytes = 0
			}
			capturedAt := time.Now()
			remaining := MaxDeferredAPIRequestBodyBytes - c.requestBytes
			if remaining < 0 {
				remaining = 0
			}
			capturedBody, bodyEmpty, bodyTruncated := captureFn(remaining)
			captureLength := len(capturedBody)
			c.requestBytes += captureLength
			lastAttempt.requestBodyBytes = captureLength
			item := build(lastAttempt.index, capturedAt, capturedBody, bodyEmpty, bodyTruncated)
			c.requests[len(c.requests)-1] = item
			return item, c.requestBytes, true, true
		}
	}
	index := len(c.requests) + 1
	if len(c.requests) >= MaxDeferredAPIResponseAttempts {
		c.startAttemptLocked(index, 0)
		return deferredAPIRequestItem{}, c.requestBytes, false, false
	}
	capturedAt := time.Now()
	remaining := MaxDeferredAPIRequestBodyBytes - c.requestBytes
	if remaining < 0 {
		remaining = 0
	}
	capturedBody, bodyEmpty, bodyTruncated := captureFn(remaining)
	captureLength := len(capturedBody)
	c.requestBytes += captureLength
	item := build(index, capturedAt, capturedBody, bodyEmpty, bodyTruncated)
	c.requests = append(c.requests, item)
	c.startAttemptLocked(index, captureLength)
	return item, c.requestBytes, false, true
}

// HasRequests reports whether any deferred upstream requests were captured.
func (c *DeferredAPICapture) HasRequests() bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return !c.closed && len(c.requests) > 0
}

// RenderAPIRequests renders all captured upstream request sections.
func (c *DeferredAPICapture) RenderAPIRequests() []byte {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	requests := append([]deferredAPIRequestItem(nil), c.requests...)
	omitted := c.omittedAttempts
	closed := c.closed
	c.mu.Unlock()
	if closed || len(requests) == 0 {
		return nil
	}
	return renderDeferredAPIRequests(requests, omitted)
}

// APIRequestsWriter returns an io.WriterTo snapshot that streams all captured upstream
// request sections without allocating intermediate per-attempt or concatenated buffers.
func (c *DeferredAPICapture) APIRequestsWriter() io.WriterTo {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	requests := append([]deferredAPIRequestItem(nil), c.requests...)
	omitted := c.omittedAttempts
	closed := c.closed
	c.mu.Unlock()
	if closed || len(requests) == 0 {
		return nil
	}
	hasWritable := omitted > 0
	for _, item := range requests {
		if item.isValid() {
			hasWritable = true
			break
		}
	}
	if !hasWritable {
		return nil
	}
	return &deferredAPIRequestsWriter{
		requests: requests,
		omitted:  omitted,
	}
}

// WriteAPIRequestsTo streams all captured upstream request sections directly to w.
func (c *DeferredAPICapture) WriteAPIRequestsTo(w io.Writer) (int64, error) {
	writer := c.APIRequestsWriter()
	if writer == nil || w == nil {
		return 0, nil
	}
	return writer.WriteTo(w)
}

type deferredAPIRequestsWriter struct {
	requests []deferredAPIRequestItem
	omitted  int
}

func (d *deferredAPIRequestsWriter) WriteTo(w io.Writer) (int64, error) {
	if d == nil || w == nil {
		return 0, nil
	}
	var total int64
	for _, item := range d.requests {
		if item.renderer != nil {
			n, errWrite := item.renderer.WriteTo(w)
			total += n
			if errWrite != nil {
				return total, errWrite
			}
			continue
		}
		if item.build == nil {
			continue
		}
		chunk := item.build()
		if len(chunk) == 0 {
			continue
		}
		n, errWrite := w.Write(chunk)
		total += int64(n)
		if errWrite != nil {
			return total, errWrite
		}
	}
	if d.omitted > 0 {
		n, errWrite := io.WriteString(w, fmt.Sprintf("[API REQUEST ATTEMPTS TRUNCATED: omitted %d additional attempt(s)]\n\n", d.omitted))
		total += int64(n)
		if errWrite != nil {
			return total, errWrite
		}
	}
	return total, nil
}

func renderDeferredAPIRequests(requests []deferredAPIRequestItem, omitted int) []byte {
	if len(requests) == 1 && omitted == 0 {
		if !requests[0].isValid() {
			return nil
		}
		return requests[0].render()
	}
	chunks := make([][]byte, 0, len(requests))
	totalLen := 0
	for _, item := range requests {
		if !item.isValid() {
			continue
		}
		chunk := item.render()
		if len(chunk) == 0 {
			continue
		}
		chunks = append(chunks, chunk)
		totalLen += len(chunk)
	}
	if len(chunks) == 1 && omitted == 0 {
		return chunks[0]
	}
	var omittedMarker string
	if omitted > 0 {
		omittedMarker = fmt.Sprintf("[API REQUEST ATTEMPTS TRUNCATED: omitted %d additional attempt(s)]\n\n", omitted)
		totalLen += len(omittedMarker)
	}
	if totalLen == 0 {
		return nil
	}
	out := make([]byte, 0, totalLen)
	for _, chunk := range chunks {
		out = append(out, chunk...)
	}
	if omittedMarker != "" {
		out = append(out, omittedMarker...)
	}
	return out
}

func (c *DeferredAPICapture) startAttemptLocked(index int, requestBodyBytes int) {
	if len(c.attempts) >= MaxDeferredAPIResponseAttempts {
		c.omittedAttempts++
		return
	}
	if next := len(c.attempts) + 1; next > index {
		index = next
	}
	c.attempts = append(c.attempts, &deferredResponseAttempt{
		index:            index,
		requestBodyBytes: requestBodyBytes,
	})
}

func (c *DeferredAPICapture) latestAttemptLocked() *deferredResponseAttempt {
	if c.omittedAttempts > 0 {
		return nil
	}
	if len(c.attempts) == 0 {
		c.startAttemptLocked(1, 0)
	}
	if len(c.attempts) == 0 {
		return nil
	}
	return c.attempts[len(c.attempts)-1]
}

// RecordResponseMetadata records the HTTP status and bounded cloned headers for the latest attempt.
func (c *DeferredAPICapture) RecordResponseMetadata(status int, headers http.Header) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return
	}
	attempt := c.latestAttemptLocked()
	if attempt == nil {
		return
	}
	attempt.markCapturedAt()
	if status > 0 && attempt.status == 0 {
		attempt.status = status
	}
	if !attempt.headersRecorded {
		attempt.headersRecorded = true
		if len(headers) > 0 {
			budget := min(MaxDeferredAPIResponseHeaderBytes, MaxTotalDeferredAPIResponseBodyBytes-c.responseBytes)
			cloned, used, truncated := cloneBoundedHeaders(headers, budget)
			attempt.headers = cloned
			attempt.headersTruncated = truncated
			c.responseBytes += used
		}
	}
}

// RecordResponseError marks the latest attempt as failed and retains bounded local
// diagnostics separately from upstream response data.
func (c *DeferredAPICapture) RecordResponseError(err error) {
	if c == nil || err == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return
	}
	if attempt := c.latestAttemptLocked(); attempt != nil {
		attempt.markCapturedAt()
		attempt.hasError = true
	}
	if len(c.diagnostics) >= maxResponseDiagnostics {
		c.diagnosticsTruncated = true
		return
	}
	if diagnostic := SafeDiagnosticForLog(err.Error()); diagnostic != "" {
		c.diagnostics = append(c.diagnostics, strings.Clone(diagnostic))
	}
}

// ResponseDiagnostics snapshots local errors for the downstream RESPONSE log section.
// Callers must add these only after deciding the response status and logging policy.
func (c *DeferredAPICapture) ResponseDiagnostics() []*interfaces.ErrorMessage {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil
	}
	var diagnostics []*interfaces.ErrorMessage
	for _, message := range c.diagnostics {
		diagnostics = append(diagnostics, &interfaces.ErrorMessage{Error: responseDiagnostic(message)})
	}
	if c.diagnosticsTruncated {
		diagnostics = append(diagnostics, &interfaces.ErrorMessage{Error: responseDiagnostic("[LOCAL ERRORS TRUNCATED]")})
	}
	return diagnostics
}

// AppendResponseChunk appends a bounded response chunk to the latest attempt.
func (c *DeferredAPICapture) AppendResponseChunk(chunk []byte) {
	if c == nil {
		return
	}
	data := bytes.TrimSpace(chunk)
	if len(data) == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return
	}
	attempt := c.latestAttemptLocked()
	if attempt == nil {
		return
	}
	attempt.markCapturedAt()

	currentChunkIsSSEEvent := bytes.HasPrefix(data, []byte("event:"))
	currentChunkIsSSEData := bytes.HasPrefix(data, []byte("data:"))

	attemptRemaining := MaxDeferredAPIResponseBodyBytes - len(attempt.body)
	totalRemaining := MaxTotalDeferredAPIResponseBodyBytes - c.responseBytes
	remaining := min(attemptRemaining, totalRemaining)
	if remaining <= 0 {
		attempt.bodyTruncated = true
		return
	}

	if attempt.bodyHasContent {
		separator := "\n\n"
		if attempt.prevWasSSEEvent && currentChunkIsSSEData {
			separator = "\n"
		}
		if len(separator) >= remaining {
			attempt.bodyTruncated = true
			return
		}
		attempt.body = append(attempt.body, separator...)
		c.responseBytes += len(separator)
		remaining -= len(separator)
	}

	writeLength := len(data)
	if writeLength > remaining {
		writeLength = remaining
		attempt.bodyTruncated = true
	}
	if attempt.body == nil {
		attempt.body = bytes.Clone(data[:writeLength])
	} else {
		attempt.body = append(attempt.body, data[:writeLength]...)
	}
	c.responseBytes += writeLength
	attempt.bodyHasContent = true
	attempt.prevWasSSEEvent = currentChunkIsSSEEvent && !attempt.bodyTruncated
}

// HasPayload reports whether any attempt recorded upstream response details.
func (c *DeferredAPICapture) HasPayload() bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return false
	}
	return c.hasPayloadLocked()
}

func (c *DeferredAPICapture) hasPayloadLocked() bool {
	for _, attempt := range c.attempts {
		if attempt != nil && attempt.hasContent() {
			return true
		}
	}
	return false
}

// RenderAPIResponse formats captured upstream response attempts for error logs.
func (c *DeferredAPICapture) RenderAPIResponse() []byte {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || !c.hasPayloadLocked() {
		return nil
	}
	var builder strings.Builder
	for _, attempt := range c.attempts {
		if attempt == nil || !(attempt.status > 0 || attempt.headersRecorded || attempt.headersTruncated || attempt.bodyHasContent || attempt.bodyTruncated) {
			continue
		}
		if builder.Len() > 0 {
			builder.WriteByte('\n')
		}
		capturedAt := attempt.capturedAt
		if capturedAt.IsZero() {
			capturedAt = time.Now()
		}
		builder.WriteString(fmt.Sprintf("=== API RESPONSE %d ===\n", attempt.index))
		builder.WriteString(fmt.Sprintf("Timestamp: %s\n\n", capturedAt.Format(time.RFC3339Nano)))
		if attempt.status > 0 {
			builder.WriteString(fmt.Sprintf("Status: %d\n", attempt.status))
		}
		if attempt.headersRecorded || attempt.headersTruncated || attempt.bodyHasContent || attempt.bodyTruncated {
			builder.WriteString("Headers:\n")
			writeMaskedHeaders(&builder, attempt.headers, attempt.headersTruncated)
			builder.WriteByte('\n')
		}
		if attempt.bodyHasContent || attempt.bodyTruncated {
			builder.WriteString("Body:\n")
			builder.Write(attempt.body)
			if attempt.bodyTruncated {
				if len(attempt.body) > 0 && attempt.body[len(attempt.body)-1] != '\n' {
					builder.WriteByte('\n')
				}
				builder.WriteString(fmt.Sprintf("[API RESPONSE BODY TRUNCATED: captured first %d bytes]", len(attempt.body)))
			}
			if len(attempt.body) == 0 || attempt.body[len(attempt.body)-1] != '\n' || attempt.bodyTruncated {
				builder.WriteByte('\n')
			}
		}
	}
	if c.omittedAttempts > 0 && builder.Len() > 0 {
		builder.WriteString(fmt.Sprintf("\n[API RESPONSE ATTEMPTS TRUNCATED: omitted %d additional attempt(s)]\n", c.omittedAttempts))
	}
	if builder.Len() == 0 {
		return nil
	}
	return []byte(builder.String())
}

// AttemptCount returns the number of recorded response attempt slots.
func (c *DeferredAPICapture) AttemptCount() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.attempts)
}

// AttemptCapturedAt returns the captured response timestamp for the given 0-based attempt slot.
func (c *DeferredAPICapture) AttemptCapturedAt(i int) time.Time {
	if c == nil {
		return time.Time{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if i < 0 || i >= len(c.attempts) || c.attempts[i] == nil {
		return time.Time{}
	}
	return c.attempts[i].capturedAt
}

// AttemptBodyStats returns the captured body length, slice capacity, and truncation flag for the given 0-based attempt slot.
func (c *DeferredAPICapture) AttemptBodyStats(i int) (length int, capacity int, truncated bool) {
	if c == nil {
		return 0, 0, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if i < 0 || i >= len(c.attempts) || c.attempts[i] == nil {
		return 0, 0, false
	}
	attempt := c.attempts[i]
	return len(attempt.body), cap(attempt.body), attempt.bodyTruncated
}

// TotalResponseBodyBytes returns the total captured upstream response bytes across attempts.
func (c *DeferredAPICapture) TotalResponseBodyBytes() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.responseBytes
}

func cloneBoundedHeaders(headers http.Header, budget int) ([]deferredHeaderEntry, int, bool) {
	if len(headers) == 0 {
		return nil, 0, false
	}
	if budget <= 0 {
		return nil, 0, true
	}
	truncated := len(headers) > maxDeferredHeaderEntries
	limitKeys := min(len(headers), maxDeferredHeaderEntries)
	keys := make([]string, 0, limitKeys)
	for key := range headers {
		pos := sort.SearchStrings(keys, key)
		if len(keys) < limitKeys {
			keys = append(keys, "")
			for i := len(keys) - 1; i > pos; i-- {
				keys[i] = keys[i-1]
			}
			keys[pos] = key
		} else if pos < limitKeys {
			for i := limitKeys - 1; i > pos; i-- {
				keys[i] = keys[i-1]
			}
			keys[pos] = key
		}
	}

	entries := make([]deferredHeaderEntry, 0, len(keys))
	used := 0
	stop := false
	for _, key := range keys {
		if len(entries) >= maxDeferredHeaderEntries || len(key) > budget-used {
			truncated = true
			break
		}
		clonedKey := strings.Clone(key)
		values := headers[key]
		if len(values) == 0 {
			entries = append(entries, deferredHeaderEntry{key: clonedKey})
			used += len(clonedKey)
			continue
		}
		for _, value := range values {
			if len(entries) >= maxDeferredHeaderEntries {
				truncated = true
				stop = true
				break
			}
			masked := util.MaskSensitiveHeaderValue(clonedKey, value)
			remaining := budget - used - len(clonedKey)
			if remaining <= 0 {
				truncated = true
				stop = true
				break
			}
			if len(masked) > remaining {
				cut := truncateUTF8Boundary(masked, remaining)
				entries = append(entries, deferredHeaderEntry{
					key:   clonedKey,
					value: strings.Clone(masked[:cut]),
				})
				used += len(clonedKey) + cut
				truncated = true
				stop = true
				break
			}
			entries = append(entries, deferredHeaderEntry{
				key:   clonedKey,
				value: strings.Clone(masked),
			})
			used += len(clonedKey) + len(masked)
		}
		if stop {
			break
		}
	}
	return entries, used, truncated
}

func truncateUTF8Boundary(s string, maxBytes int) int {
	if maxBytes <= 0 {
		return 0
	}
	if len(s) <= maxBytes {
		return len(s)
	}
	for maxBytes > 0 && !utf8.RuneStart(s[maxBytes]) {
		maxBytes--
	}
	if maxBytes == 0 {
		return 1
	}
	return maxBytes
}

func writeMaskedHeaders(builder *strings.Builder, headers []deferredHeaderEntry, truncated bool) {
	if builder == nil {
		return
	}
	if len(headers) == 0 {
		if truncated {
			builder.WriteString("[API RESPONSE HEADERS TRUNCATED]\n")
			return
		}
		builder.WriteString("<none>\n")
		return
	}
	for _, entry := range headers {
		if entry.value == "" {
			builder.WriteString(fmt.Sprintf("%s:\n", entry.key))
			continue
		}
		builder.WriteString(fmt.Sprintf("%s: %s\n", entry.key, entry.value))
	}
	if truncated {
		builder.WriteString("[API RESPONSE HEADERS TRUNCATED]\n")
	}
}
