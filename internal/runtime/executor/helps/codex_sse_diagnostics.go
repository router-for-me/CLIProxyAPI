package helps

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"syscall"
	"time"

	"github.com/MoeForge/moego/ojson"
	log "github.com/sirupsen/logrus"
	"golang.org/x/net/http2"
)

// CodexSSEDiagnostics is confined to the executor's sequential read loop. Times
// describe observed reads (including backpressure), not packet-level wire idle.
type CodexSSEDiagnostics struct {
	ctx         context.Context
	started     time.Time
	lastEventAt time.Time
	events      int
	lastEvent   string
	terminal    bool
}

// NewCodexSSEDiagnostics constructs a per-stream termination metadata recorder.
func NewCodexSSEDiagnostics(ctx context.Context) *CodexSSEDiagnostics {
	now := time.Now()
	return &CodexSSEDiagnostics{ctx: ctx, started: now, lastEventAt: now, lastEvent: "-"}
}

// ObserveLine records the event type from a single SSE data line without logging body text.
func (d *CodexSSEDiagnostics) ObserveLine(line []byte) {
	if !bytes.HasPrefix(line, []byte("data:")) {
		return
	}
	payload := bytes.TrimSpace(line[len("data:"):])
	if len(payload) == 0 {
		return
	}
	d.events++
	d.lastEventAt = time.Now()
	event := ojson.GetBytesNoCopy(payload, "type").String()
	d.lastEvent = codexDiagnosticEventType(event)
	switch event {
	case "response.completed", "response.incomplete", "response.done", "response.failed", "response.error", "error":
		d.terminal = true
	}
}

// End emits metadata-only diagnostics when an SSE stream closes without a terminal event.
func (d *CodexSSEDiagnostics) End(readErr error) {
	if d.terminal {
		return
	}
	now := time.Now()
	fields := log.Fields{
		"read_error":      codexSSEReadErrorClass(readErr, d.ctx.Err()),
		"events":          d.events,
		"last_event_type": d.lastEvent,
		"idle_ms":         now.Sub(d.lastEventAt).Milliseconds(),
		"total_ms":        now.Sub(d.started).Milliseconds(),
	}
	entry := LogWithRequestID(d.ctx).WithFields(fields)
	if d.ctx.Err() != nil {
		entry.Debug("codex SSE ended without terminal event")
		return
	}
	entry.Warn("codex SSE ended without terminal event")
}

func codexSSEReadErrorClass(err, cancelErr error) string {
	if cancelErr != nil || errors.Is(err, context.Canceled) {
		return "client-cancelled"
	}
	if err == nil || errors.Is(err, io.EOF) {
		return "clean-eof"
	}
	if errors.Is(err, io.ErrUnexpectedEOF) {
		return "unexpected-eof"
	}
	if errors.Is(err, syscall.ECONNRESET) {
		return "connection-reset"
	}
	if errors.Is(err, syscall.EPIPE) {
		return "broken-pipe"
	}
	var networkError net.Error
	if errors.As(err, &networkError) && networkError.Timeout() {
		return "timeout"
	}
	var h2Error http2.StreamError
	if errors.As(err, &h2Error) {
		return "http2-stream-error"
	}
	text := strings.ToLower(err.Error())
	switch {
	case strings.Contains(text, "stream error: stream id"), strings.Contains(text, "http2"):
		return "http2-stream-error"
	case strings.Contains(text, "connection reset"):
		return "connection-reset"
	case strings.Contains(text, "broken pipe"):
		return "broken-pipe"
	case strings.Contains(text, "tls"):
		return "tls"
	default:
		return "read-error"
	}
}

// Diagnostic event names never come from upstream text outside this fixed set.
func codexDiagnosticEventType(event string) string {
	event = strings.ReplaceAll(strings.ReplaceAll(event, "\r", ""), "\n", "")
	switch event {
	case "response.created", "response.queued", "response.in_progress", "response.completed", "response.incomplete", "response.failed", "response.done", "response.error", "error",
		"keepalive", "codex.rate_limits", "codex.response.metadata",
		"response.output_item.added", "response.output_item.done", "response.content_part.added", "response.content_part.done",
		"response.output_text.delta", "response.output_text.done", "response.refusal.delta", "response.refusal.done",
		"response.reasoning_text.delta", "response.reasoning_text.done", "response.reasoning_summary_part.added", "response.reasoning_summary_part.done", "response.reasoning_summary_text.delta", "response.reasoning_summary_text.done",
		"response.function_call_arguments.delta", "response.function_call_arguments.done", "response.custom_tool_call_input.delta", "response.custom_tool_call_input.done",
		"response.web_search_call.in_progress", "response.web_search_call.searching", "response.web_search_call.completed",
		"response.file_search_call.in_progress", "response.file_search_call.searching", "response.file_search_call.completed",
		"response.code_interpreter_call.in_progress", "response.code_interpreter_call.interpreting", "response.code_interpreter_call.completed", "response.code_interpreter_call_code.delta", "response.code_interpreter_call_code.done",
		"response.mcp_call.in_progress", "response.mcp_call.completed", "response.mcp_call.failed", "response.mcp_call_arguments.delta", "response.mcp_call_arguments.done", "response.mcp_list_tools.in_progress", "response.mcp_list_tools.completed", "response.mcp_list_tools.failed",
		"response.shell_call.in_progress", "response.shell_call.completed", "response.shell_call_output_content.delta", "response.shell_call_output_content.done",
		"response.image_generation_call.in_progress", "response.image_generation_call.generating", "response.image_generation_call.completed", "response.image_generation_call.partial_image",
		"response.audio.delta", "response.audio.done", "response.audio_transcript.delta", "response.audio_transcript.done", "response.output_audio.delta", "response.output_audio.done", "response.output_audio_transcript.delta", "response.output_audio_transcript.done":
		return strings.Clone(event)
	default:
		return "unknown"
	}
}
