package helps

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

type fakeUsageClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeUsageClock(t *testing.T, start time.Time) *fakeUsageClock {
	t.Helper()
	c := &fakeUsageClock{now: start}
	restore := SetUsageNowForTest(c.Now)
	t.Cleanup(restore)
	return c
}

func (c *fakeUsageClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeUsageClock) Advance(d time.Duration) time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
	return c.now
}

func TestUsageReporterStartResponseTTFTAtWriteOnce(t *testing.T) {
	t0 := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	clock := newFakeUsageClock(t, t0)

	// Nil receiver must be safe.
	var nilReporter *UsageReporter
	nilReporter.StartResponseTTFTAt(t0)
	nilReporter.SetRequestedAt(t0)

	// Advance past t0 before constructing reporter, simulating a follow-up turn
	// whose send timestamp precedes response.created.
	clock.Advance(250 * time.Millisecond)
	reporter := NewUsageReporter(context.Background(), "codex", "gpt-5.4", nil)
	reporter.StartResponseTTFTAt(t0)

	// Subsequent starts must be ignored to preserve write-once semantics.
	clock.Advance(50 * time.Millisecond) // t0 + 300ms
	reporter.StartResponseTTFTAt(clock.Now())
	reporter.StartResponseTTFT()

	reporter.ObserveTokenEvent(false)
	if !reporter.IsFirstPacketSet() {
		t.Fatal("expected IsFirstPacketSet() == true after non-token frame")
	}
	if reporter.IsTTFTSet() {
		t.Fatal("expected IsTTFTSet() == false after non-token frame")
	}
	if got := reporter.firstPacketDuration; got != 300*time.Millisecond {
		t.Fatalf("firstPacketDuration = %v, want %v", got, 300*time.Millisecond)
	}

	clock.Advance(150 * time.Millisecond) // t0 + 450ms
	reporter.ObserveTokenEvent(true)
	if !reporter.IsTTFTSet() {
		t.Fatal("expected IsTTFTSet() == true after substantive token frame")
	}
	if got := reporter.ttftDuration(); got != 450*time.Millisecond {
		t.Fatalf("ttftDuration = %v, want %v", got, 450*time.Millisecond)
	}

	// Calls after TTFT is finalized must not reset or overwrite TTFT.
	clock.Advance(150 * time.Millisecond) // t0 + 600ms
	reporter.StartResponseTTFTAt(t0.Add(500 * time.Millisecond))
	reporter.ObserveTokenEvent(true)
	if got := reporter.ttftDuration(); got != 450*time.Millisecond {
		t.Fatalf("ttftDuration after post-finalization start = %v, want %v", got, 450*time.Millisecond)
	}

	// Zero start timestamp falls back to current clock and stays write-once.
	fallbackReporter := NewUsageReporter(context.Background(), "codex", "gpt-5.4", nil)
	fallbackStart := clock.Now()
	fallbackReporter.StartResponseTTFTAt(time.Time{})
	clock.Advance(80 * time.Millisecond)
	fallbackReporter.StartResponseTTFTAt(t0) // ignored
	fallbackReporter.ObserveTokenEvent(true)
	if got := fallbackReporter.ttftDuration(); got != clock.Now().Sub(fallbackStart) {
		t.Fatalf("fallback ttftDuration = %v, want %v", got, clock.Now().Sub(fallbackStart))
	}
}

func TestUsageReporterSetRequestedAtPreventsTTFTLatencyInversion(t *testing.T) {
	t0 := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	clock := newFakeUsageClock(t, t0)

	// Simulate follow-up reporter created 200ms after the request frame was sent.
	clock.Advance(200 * time.Millisecond)
	reporter := NewUsageReporter(context.Background(), "codex", "gpt-5.4", nil)
	reporter.SetRequestedAt(t0)
	// Zero time must be ignored without clearing requestedAt.
	reporter.SetRequestedAt(time.Time{})
	reporter.StartResponseTTFTAt(t0)

	reporter.ObserveTokenEvent(false) // t0 + 200ms (first packet)
	clock.Advance(150 * time.Millisecond)
	reporter.ObserveTokenEvent(true) // t0 + 350ms (effective TTFT)
	clock.Advance(150 * time.Millisecond)
	record := reporter.buildRecord(usage.Detail{InputTokens: 10, OutputTokens: 5, TotalTokens: 15}, false)

	if !record.RequestedAt.Equal(t0) {
		t.Fatalf("RequestedAt = %v, want %v", record.RequestedAt, t0)
	}
	if reporter.firstPacketDuration != 200*time.Millisecond {
		t.Fatalf("firstPacketDuration = %v, want 200ms", reporter.firstPacketDuration)
	}
	if record.TTFT != 350*time.Millisecond {
		t.Fatalf("TTFT = %v, want 350ms", record.TTFT)
	}
	if record.Latency != 500*time.Millisecond {
		t.Fatalf("Latency = %v, want 500ms", record.Latency)
	}
	if !(0 <= reporter.firstPacketDuration && reporter.firstPacketDuration <= record.TTFT && record.TTFT <= record.Latency) {
		t.Fatalf("timing ordering violated: firstPacket=%v ttft=%v latency=%v",
			reporter.firstPacketDuration, record.TTFT, record.Latency)
	}

	// MarkUpstreamComplete freezes latency at completion time while honoring SetRequestedAt.
	clock.Advance(20 * time.Millisecond) // t0 + 520ms
	reporter.MarkUpstreamComplete()
	clock.Advance(200 * time.Millisecond) // t0 + 720ms
	completedRec := reporter.buildRecord(usage.Detail{}, false)
	if completedRec.Latency != 520*time.Millisecond {
		t.Fatalf("completed Latency = %v, want 520ms", completedRec.Latency)
	}
}

func TestUsageReporterSetRequestedAtConcurrentSafety(t *testing.T) {
	t0 := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	clock := newFakeUsageClock(t, t0)
	clock.Advance(100 * time.Millisecond)

	reporter := NewUsageReporter(context.Background(), "codex", "gpt-5.4", nil)
	const iterations = 64
	var wg sync.WaitGroup
	wg.Add(6)
	go func() {
		defer wg.Done()
		for range iterations {
			reporter.SetRequestedAt(t0)
		}
	}()
	go func() {
		defer wg.Done()
		for range iterations {
			reporter.StartResponseTTFTAt(t0)
		}
	}()
	go func() {
		defer wg.Done()
		for range iterations {
			reporter.ObserveTokenEvent(false)
			reporter.ObserveTokenEvent(true)
		}
	}()
	go func() {
		defer wg.Done()
		for range iterations {
			reporter.MarkUpstreamComplete()
		}
	}()
	go func() {
		defer wg.Done()
		for range iterations {
			_ = reporter.IsFirstPacketSet()
			_ = reporter.IsTTFTSet()
		}
	}()
	go func() {
		defer wg.Done()
		for range iterations {
			_ = reporter.buildRecord(usage.Detail{}, false)
		}
	}()
	wg.Wait()

	// Ensure a final token observation after StartResponseTTFTAt has settled.
	reporter.ObserveTokenEvent(true)
	record := reporter.buildRecord(usage.Detail{}, false)
	if !record.RequestedAt.Equal(t0) {
		t.Fatalf("RequestedAt = %v, want %v", record.RequestedAt, t0)
	}
	if !reporter.IsTTFTSet() {
		t.Fatal("expected IsTTFTSet() == true")
	}
	if record.TTFT != 100*time.Millisecond {
		t.Fatalf("TTFT = %v, want 100ms", record.TTFT)
	}
	if record.Latency != 100*time.Millisecond {
		t.Fatalf("Latency = %v, want 100ms", record.Latency)
	}
}

func TestUsageReporterStartResponseTTFTPreservesHTTPChainSemantics(t *testing.T) {
	t0 := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	clock := newFakeUsageClock(t, t0)

	t.Run("TrackHTTPClient keeps RoundTrip anchor across ObserveResponse", func(t *testing.T) {
		ctx := cliproxyexecutor.WithUpstreamAttemptTracker(context.Background())
		reporter := NewUsageReporter(ctx, "openai", "gpt-5.4", nil)
		client := reporter.TrackHTTPClient(&http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				clock.Advance(120 * time.Millisecond)
				return &http.Response{
					StatusCode: http.StatusOK,
					Status:     "200 OK",
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader("ok")),
					Request:    req,
				}, nil
			}),
		})

		req, errReq := http.NewRequestWithContext(ctx, http.MethodPost, "https://example.invalid/v1/responses", strings.NewReader("{}"))
		if errReq != nil {
			t.Fatalf("NewRequestWithContext() error = %v", errReq)
		}
		resp, errDo := client.Do(req)
		if errDo != nil {
			t.Fatalf("Do() error = %v", errDo)
		}
		clock.Advance(30 * time.Millisecond)
		if _, errRead := io.ReadAll(resp.Body); errRead != nil {
			t.Fatalf("ReadAll() error = %v", errRead)
		}
		if errClose := resp.Body.Close(); errClose != nil {
			t.Fatalf("Body.Close() error = %v", errClose)
		}
		if got := reporter.ttftDuration(); got != 150*time.Millisecond {
			t.Fatalf("ttft = %v, want 150ms", got)
		}
	})

	t.Run("TrackHTTPClientRoundTripOnly preserves anchor until token event", func(t *testing.T) {
		start := clock.Now()
		reporter := NewUsageReporter(context.Background(), "codex", "gpt-5.4", nil)
		client := reporter.TrackHTTPClientRoundTripOnly(&http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				clock.Advance(100 * time.Millisecond)
				return &http.Response{
					StatusCode: http.StatusOK,
					Status:     "200 OK",
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader("data: {\"type\":\"response.created\"}\n\n")),
					Request:    req,
				}, nil
			}),
		})

		req, errReq := http.NewRequestWithContext(context.Background(), http.MethodPost, "https://example.invalid/v1/responses", strings.NewReader("{}"))
		if errReq != nil {
			t.Fatalf("NewRequestWithContext() error = %v", errReq)
		}
		resp, errDo := client.Do(req)
		if errDo != nil {
			t.Fatalf("Do() error = %v", errDo)
		}
		clock.Advance(10 * time.Millisecond)
		bodyBytes, errRead := io.ReadAll(resp.Body)
		if errRead != nil {
			t.Fatalf("ReadAll() error = %v", errRead)
		}
		if errClose := resp.Body.Close(); errClose != nil {
			t.Fatalf("Body.Close() error = %v", errClose)
		}

		ObserveResponsesTokenEvent(reporter, bodyBytes)
		if reporter.IsTTFTSet() {
			t.Fatal("metadata event must not finalize effective TTFT")
		}
		if got := reporter.ttftDuration(); got != 110*time.Millisecond {
			t.Fatalf("fallback firstPacket = %v, want 110ms", got)
		}

		clock.Advance(150 * time.Millisecond) // start + 260ms
		ObserveResponsesTokenEvent(reporter, []byte(`{"type":"response.output_text.delta","delta":"hello"}`))
		if !reporter.IsTTFTSet() {
			t.Fatal("token delta must finalize effective TTFT")
		}
		clock.Advance(140 * time.Millisecond) // start + 400ms
		record := reporter.buildRecord(usage.Detail{}, false)
		if !record.RequestedAt.Equal(start) {
			t.Fatalf("RequestedAt = %v, want %v", record.RequestedAt, start)
		}
		if record.TTFT != 260*time.Millisecond {
			t.Fatalf("TTFT = %v, want 260ms", record.TTFT)
		}
		if record.Latency != 400*time.Millisecond {
			t.Fatalf("Latency = %v, want 400ms", record.Latency)
		}
	})
}

func TestUsageReporterClampsNegativeElapsedToZero(t *testing.T) {
	t0 := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	_ = newFakeUsageClock(t, t0)

	future := t0.Add(100 * time.Millisecond)
	reporter := NewUsageReporter(context.Background(), "codex", "gpt-5.4", nil)
	reporter.SetRequestedAt(future)
	reporter.StartResponseTTFTAt(future)
	reporter.ObserveTokenEvent(true)

	record := reporter.buildRecord(usage.Detail{}, false)
	if record.TTFT != 0 {
		t.Fatalf("TTFT = %v, want 0", record.TTFT)
	}
	if record.Latency != 0 {
		t.Fatalf("Latency = %v, want 0", record.Latency)
	}
}
