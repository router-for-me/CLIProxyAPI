package executor

import (
	"context"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

const (
	calibrationChunkCount     = 10
	calibrationChunkSpacing   = 30 * time.Millisecond
	calibrationDelay          = 300 * time.Millisecond
	calibrationTolerance      = 100 * time.Millisecond
	calibrationLegacyShift    = 200 * time.Millisecond
	calibrationTokensPerChunk = 10
)

type calibrationExecutor interface {
	ExecuteStream(context.Context, *cliproxyauth.Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error)
}

type calibrationUpstream struct {
	newExecutor func(*config.Config) calibrationExecutor
	model       string
	format      sdktranslator.Format
	payload     string
	headers     http.Header
	metadata    []string
	content     func(int) string
	terminal    []string
	websocket   bool
	drainPause  time.Duration
}

func TestOutputTimingCalibration(t *testing.T) {
	for _, provider := range []struct {
		name            string
		upstream        calibrationUpstream
		hiddenReasoning string
	}{
		{name: "claude", upstream: claudeTimingUpstream()},
		{name: "gemini", upstream: geminiTimingUpstream()},
		{name: "chat", upstream: chatTimingUpstream(), hiddenReasoning: usage.OutputTimingHiddenReasoningAbsent},
		{name: "codex_http", upstream: codexTimingUpstream(false), hiddenReasoning: usage.OutputTimingHiddenReasoningPresent},
		{name: "codex_websocket", upstream: codexTimingUpstream(true), hiddenReasoning: usage.OutputTimingHiddenReasoningPresent},
	} {
		t.Run(provider.name, func(t *testing.T) {
			for _, tc := range []struct {
				name           string
				preamble, tail time.Duration
			}{
				{name: "short"},
				{name: "metadata_preamble", preamble: calibrationDelay},
				{name: "usage_tail", tail: calibrationDelay},
			} {
				t.Run(tc.name, func(t *testing.T) {
					record, written := provider.upstream.run(t, calibrationChunkCount, tc.preamble, tc.tail, false)
					timing := requireCalibrationTiming(t, record, usage.OutputTimingMeasured, calibrationChunkCount)
					if timing.FirstOutputMs == nil || timing.LastOutputMs == nil || timing.UsageMs == nil || timing.TerminalMs == nil {
						t.Fatalf("missing output, usage, or terminal timestamp: %s", calibrationTimingSummary(timing))
					}
					measured := *timing.LastOutputMs - *timing.FirstOutputMs
					if diff := math.Abs(measured - calibrationMilliseconds(written)); diff > calibrationMilliseconds(calibrationTolerance) {
						t.Errorf("output span %.3f ms, upstream span %v, difference %.3f ms", measured, written, diff)
					}
					if tc.preamble > 0 && (timing.FirstEventMs == nil || *timing.FirstEventMs >= *timing.FirstOutputMs) {
						t.Errorf("metadata preamble missing: %s", calibrationTimingSummary(timing))
					}
					if tc.tail > 0 && *timing.UsageMs-*timing.LastOutputMs < calibrationMilliseconds(tc.tail-calibrationTolerance) {
						t.Errorf("usage tail missing: %s", calibrationTimingSummary(timing))
					}
					if (provider.name == "claude" && tc.preamble > 0) || (provider.name == "chat" && tc.tail > 0) {
						legacy := calibrationMilliseconds(record.Latency - record.TTFT)
						if math.Abs(legacy-measured) <= calibrationMilliseconds(calibrationLegacyShift) {
							t.Errorf("legacy span %.3f ms should diverge from measured %.3f ms", legacy, measured)
						}
					}
					if provider.name == "gemini" {
						want := int64((calibrationChunkCount - 1) * calibrationTokensPerChunk)
						if timing.IntervalTokenBasis != usage.OutputTimingBasisCumulativeUsageDelta || timing.IntervalTokens == nil || *timing.IntervalTokens != want {
							t.Errorf("interval tokens = %v (%s), want %d (%s)", timing.IntervalTokens, timing.IntervalTokenBasis, want, usage.OutputTimingBasisCumulativeUsageDelta)
						}
					} else {
						requireCalibrationIntervalUnavailable(t, timing, usage.OutputTimingReasonFirstOutputUsageUnreported)
					}
					if provider.hiddenReasoning != "" && timing.HiddenReasoning != provider.hiddenReasoning {
						t.Errorf("hidden reasoning = %s, want %s", timing.HiddenReasoning, provider.hiddenReasoning)
					}
				})
			}
		})
	}
}

func TestOutputTimingCalibrationClaudeThreadGate(t *testing.T) {
	upstream := claudeTimingUpstream()
	upstream.payload = `{"max_tokens":128,"thread":{"type":"create"},"messages":[{"role":"user","content":"hi"}]}`
	upstream.headers = http.Header{"Anthropic-Beta": []string{"message-threads-2026-08-12"}}
	upstream.metadata[0] = `{"type":"message_start","message":{"id":"msg_timing","model":"claude-haiku-5-5","role":"assistant","content":[]}}`
	content := upstream.content(0)
	closeBlock, messageDelta, messageStop := upstream.terminal[0], upstream.terminal[1], upstream.terminal[2]
	upstream.content = func(i int) string {
		if i == 0 {
			return content
		}
		return content + "\n\ndata: " + closeBlock + "\n\ndata: " + messageDelta
	}
	t.Run("completed", func(t *testing.T) {
		upstream.terminal = []string{messageStop}
		record, _ := upstream.run(t, 2, 0, calibrationDelay, false)
		timing := requireCalibrationTiming(t, record, usage.OutputTimingMeasured, 2)
		if timing.UsageMs == nil || timing.TerminalMs == nil ||
			*timing.TerminalMs-*timing.UsageMs < calibrationMilliseconds(calibrationDelay-calibrationTolerance) {
			t.Errorf("usage-bearing message_delta should precede delayed message_stop: %s", calibrationTimingSummary(timing))
		}
	})
	t.Run("truncated", func(t *testing.T) {
		upstream.terminal = nil
		record, _ := upstream.run(t, 2, 0, 0, true)
		timing := requireCalibrationTiming(t, record, usage.OutputTimingIncomplete, 2)
		if timing.UsageMs == nil || timing.TerminalMs != nil {
			t.Errorf("truncated thread should observe message_delta without message_stop: %s", calibrationTimingSummary(timing))
		}
	})
}

// A wired stream rejected before its body reports no_output, not unsupported.
func TestOutputTimingCalibrationRejectedBeforeStream(t *testing.T) {
	for name, upstream := range map[string]calibrationUpstream{
		"claude": claudeTimingUpstream(), "gemini": geminiTimingUpstream(),
		"chat": chatTimingUpstream(), "codex_http": codexTimingUpstream(false),
		"codex_websocket": codexTimingUpstream(true),
	} {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = io.WriteString(w, `{"error":{"message":"rate limit exceeded","type":"rate_limit_error"}}`)
			}))
			t.Cleanup(server.Close)
			capture := &multiProviderUsageCapture{alias: t.Name(), records: make(chan usage.Record, 1)}
			usage.RegisterNamedPlugin(t.Name(), capture)
			t.Cleanup(func() { usage.RegisterNamedPlugin(t.Name(), multiProviderNoopUsagePlugin{}) })
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			ctx = usage.WithRequestedModelAlias(usage.WithStream(ctx, true), capture.alias)
			auth := &cliproxyauth.Auth{ID: t.Name(), Attributes: map[string]string{"base_url": server.URL}}
			result, errStream := upstream.newExecutor(&config.Config{}).ExecuteStream(ctx, auth, cliproxyexecutor.Request{
				Model: upstream.model, Payload: []byte(upstream.payload),
			}, cliproxyexecutor.Options{SourceFormat: upstream.format, Headers: upstream.headers, Stream: true})
			if result != nil {
				for chunk := range result.Chunks {
					if chunk.Err != nil {
						errStream = chunk.Err
					}
				}
			}
			if errStream == nil {
				t.Fatal("rejected stream returned no error")
			}
			requireCalibrationTiming(t, capture.await(t), usage.OutputTimingNoOutput, 0)
		})
	}
}

func (upstream calibrationUpstream) run(t *testing.T, chunks int, preamble, tail time.Duration, wantFailure bool) (usage.Record, time.Duration) {
	t.Helper()
	written := make(chan time.Duration, 1)
	script := func(write func(string) error) error {
		for _, frame := range upstream.metadata {
			if errWrite := write(frame); errWrite != nil {
				return errWrite
			}
		}
		time.Sleep(preamble)
		var first, last time.Time
		for i := range chunks {
			if i > 0 {
				time.Sleep(calibrationChunkSpacing)
			}
			frame := upstream.content(i)
			last = time.Now()
			if i == 0 {
				first = last
			}
			if errWrite := write(frame); errWrite != nil {
				return errWrite
			}
		}
		written <- last.Sub(first)
		time.Sleep(tail)
		for _, frame := range upstream.terminal {
			if errWrite := write(frame); errWrite != nil {
				return errWrite
			}
		}
		return nil
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if upstream.websocket {
			if errScript := serveCalibrationWebsocket(w, r, script); errScript != nil {
				t.Errorf("websocket upstream: %v", errScript)
			}
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		if errScript := script(func(frame string) error {
			if _, errWrite := io.WriteString(w, "data: "+frame+"\n\n"); errWrite != nil {
				return errWrite
			}
			w.(http.Flusher).Flush()
			return nil
		}); errScript != nil {
			t.Errorf("SSE upstream: %v", errScript)
		}
	}))
	t.Cleanup(server.Close)

	capture := &multiProviderUsageCapture{alias: t.Name(), records: make(chan usage.Record, 1)}
	usage.RegisterNamedPlugin(t.Name(), capture)
	t.Cleanup(func() { usage.RegisterNamedPlugin(t.Name(), multiProviderNoopUsagePlugin{}) })
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	ctx = usage.WithRequestedModelAlias(usage.WithStream(ctx, true), capture.alias)
	cfg := &config.Config{}
	// Exercise Codex bootstrap buffering in the preamble case.
	cfg.Codex.StreamBootstrapBuffering = preamble > 0
	auth := &cliproxyauth.Auth{ID: t.Name(), Attributes: map[string]string{"base_url": server.URL}}
	result, streamErr := upstream.newExecutor(cfg).ExecuteStream(ctx, auth, cliproxyexecutor.Request{
		Model: upstream.model, Payload: []byte(upstream.payload),
	}, cliproxyexecutor.Options{SourceFormat: upstream.format, Headers: upstream.headers, Stream: true})
	if result != nil {
		pause := upstream.drainPause
		for chunk := range result.Chunks {
			if chunk.Err != nil {
				streamErr = chunk.Err
			}
			time.Sleep(pause)
			pause = 0
		}
	}
	if (streamErr != nil) != wantFailure {
		t.Fatalf("stream error = %v, want failure = %v", streamErr, wantFailure)
	}
	record := capture.await(t)
	select {
	case span := <-written:
		return record, span
	case <-ctx.Done():
		t.Fatalf("upstream did not finish writing content: %v", ctx.Err())
		return usage.Record{}, 0
	}
}

func requireCalibrationTiming(t *testing.T, record usage.Record, status string, events int) *usage.OutputTiming {
	t.Helper()
	timing := record.OutputTiming
	if timing == nil || timing.Status != status || timing.OutputEvents != events {
		t.Fatalf("output timing = %s, want status %s with %d events (failed=%v)", calibrationTimingSummary(timing), status, events, record.Failed)
	}
	return timing
}

func requireCalibrationIntervalUnavailable(t *testing.T, timing *usage.OutputTiming, reason string) {
	t.Helper()
	if timing.IntervalTokenBasis != usage.OutputTimingBasisUnavailable || timing.IntervalTokens != nil || timing.IntervalTokensReason != reason {
		t.Errorf("interval = %v (%s, %s), want unavailable (%s)", timing.IntervalTokens, timing.IntervalTokenBasis, timing.IntervalTokensReason, reason)
	}
}

func calibrationTimingSummary(timing *usage.OutputTiming) string {
	payload, _ := json.Marshal(timing)
	return string(payload)
}

func calibrationMilliseconds(d time.Duration) float64 {
	return float64(d) / float64(time.Millisecond)
}

func claudeTimingUpstream() calibrationUpstream {
	return calibrationUpstream{
		newExecutor: func(cfg *config.Config) calibrationExecutor { return NewClaudeExecutor(cfg) },
		model:       "claude-haiku-5-5",
		format:      sdktranslator.FormatClaude,
		payload:     `{"max_tokens":128,"messages":[{"role":"user","content":"hi"}]}`,
		metadata: []string{
			`{"type":"message_start","message":{"id":"msg_timing","model":"claude-haiku-5-5","role":"assistant","content":[],"usage":{"input_tokens":5,"output_tokens":0}}}`,
			`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		},
		content: func(int) string {
			return `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hello"}}`
		},
		terminal: []string{
			`{"type":"content_block_stop","index":0}`,
			`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":100}}`,
			`{"type":"message_stop"}`,
		},
	}
}

func geminiTimingUpstream() calibrationUpstream {
	return calibrationUpstream{
		newExecutor: func(cfg *config.Config) calibrationExecutor { return NewGeminiExecutor(cfg) },
		model:       "gemini-3.8-flash",
		format:      sdktranslator.FormatGemini,
		payload:     `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`,
		metadata:    []string{`{"modelVersion":"gemini-3.8-flash","candidates":[{"index":0,"content":{"role":"model","parts":[]}}]}`},
		content: func(i int) string {
			tokens := (i + 1) * calibrationTokensPerChunk
			return fmt.Sprintf(`{"candidates":[{"index":0,"content":{"role":"model","parts":[{"text":"hello"}]}}],"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":%d}}`, tokens)
		},
		terminal: []string{
			`{"candidates":[{"index":0,"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":100,"totalTokenCount":105}}`,
		},
	}
}

func chatTimingUpstream() calibrationUpstream {
	return calibrationUpstream{
		newExecutor: func(cfg *config.Config) calibrationExecutor {
			return NewOpenAICompatExecutor("openai-compatibility", cfg)
		},
		model:    "test-chat",
		format:   sdktranslator.FormatOpenAI,
		payload:  `{"model":"test-chat","messages":[{"role":"user","content":"hi"}]}`,
		metadata: []string{`{"id":"chatcmpl_timing","choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":null}]}`},
		content: func(i int) string {
			if i == 0 {
				return `{"choices":[{"index":0,"delta":{"reasoning_content":"thinking"}}]}`
			}
			return `{"choices":[{"index":0,"delta":{"content":"hello"}}]}`
		},
		terminal: []string{
			`{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
			`{"choices":[],"usage":{"prompt_tokens":5,"completion_tokens":100,"total_tokens":105,"completion_tokens_details":{"reasoning_tokens":10}}}`,
			"[DONE]",
		},
	}
}
