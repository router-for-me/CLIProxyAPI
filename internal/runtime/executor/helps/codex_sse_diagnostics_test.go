package helps

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"

	log "github.com/sirupsen/logrus"
	"github.com/sirupsen/logrus/hooks/test"
)

func TestCodexSSEDiagnosticsEmitsMetadataOnlyFields(t *testing.T) {
	hook := test.NewGlobal()
	defer hook.Reset()
	prevLevel := log.GetLevel()
	log.SetLevel(log.DebugLevel)
	defer log.SetLevel(prevLevel)

	d := NewCodexSSEDiagnostics(context.Background())
	d.ObserveLine([]byte(`data: {"type":"response.output_text.delta","delta":"secret-body-text"}`))
	d.ObserveLine([]byte(`data: {"type":"custom-upstream-text\ninjected"}`))
	d.End(io.ErrUnexpectedEOF)

	if len(hook.Entries) != 1 {
		t.Fatalf("log entries = %d, want 1", len(hook.Entries))
	}
	e := hook.LastEntry()
	if e.Level != log.WarnLevel {
		t.Fatalf("level = %v, want warn", e.Level)
	}
	if e.Data["read_error"] != "unexpected-eof" {
		t.Fatalf("read_error = %v, want unexpected-eof", e.Data["read_error"])
	}
	if e.Data["events"] != 2 {
		t.Fatalf("events = %v, want 2", e.Data["events"])
	}
	if e.Data["last_event_type"] != "unknown" {
		t.Fatalf("last_event_type = %v, want unknown", e.Data["last_event_type"])
	}
}

func TestCodexSSEDiagnosticsSkipsTerminalStreamAndClassifiesCancel(t *testing.T) {
	hook := test.NewGlobal()
	defer hook.Reset()

	d := NewCodexSSEDiagnostics(context.Background())
	d.ObserveLine([]byte(`data: {"type":"response.completed"}`))
	d.End(io.EOF)
	if len(hook.Entries) != 0 {
		t.Fatalf("expected no log on terminal stream, got %d", len(hook.Entries))
	}

	if got := codexSSEReadErrorClass(errors.New("http2: stream closed"), nil); got != "http2-stream-error" {
		t.Fatalf("class = %q, want http2-stream-error", got)
	}
	if got := codexSSEReadErrorClass(io.EOF, context.Canceled); got != "client-cancelled" {
		t.Fatalf("class = %q, want client-cancelled", got)
	}
}

func TestCodexSSEDiagnosticsClonesEventTypeAgainstBufferReuse(t *testing.T) {
	hook := test.NewGlobal()
	defer hook.Reset()

	d := NewCodexSSEDiagnostics(context.Background())
	buf := []byte(`data: {"type":"response.output_text.delta"}`)
	d.ObserveLine(buf)
	// Simulate scanner reusing its backing buffer with unrelated sensitive text.
	copy(buf, []byte(`data: {"type":"SECRET_UPSTREAM_TOKEN_DATA_!"}`))
	d.End(io.EOF)

	if len(hook.Entries) != 1 {
		t.Fatalf("log entries = %d, want 1", len(hook.Entries))
	}
	if got := hook.LastEntry().Data["last_event_type"]; got != "response.output_text.delta" {
		t.Fatalf("last_event_type = %q, want response.output_text.delta", got)
	}
}

func TestCodexSSEDiagnosticsFieldsRenderedByProductionFormatter(t *testing.T) {
	hook := test.NewGlobal()
	defer hook.Reset()

	d := NewCodexSSEDiagnostics(context.Background())
	d.ObserveLine([]byte(`data: {"type":"response.output_text.delta"}`))
	d.End(io.ErrUnexpectedEOF)

	if len(hook.Entries) != 1 {
		t.Fatalf("log entries = %d, want 1", len(hook.Entries))
	}
	formatter := &logging.LogFormatter{}
	entry := hook.LastEntry()
	outBytes, err := formatter.Format(entry)
	if err != nil {
		t.Fatalf("LogFormatter.Format() error = %v", err)
	}
	out := string(outBytes)
	for _, want := range []string{"read_error=unexpected-eof", "events=1", "last_event_type=response.output_text.delta", "idle_ms=", "total_ms="} {
		if !strings.Contains(out, want) {
			t.Fatalf("formatted log %q missing %q", out, want)
		}
	}
}
