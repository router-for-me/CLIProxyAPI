package executor

import (
	"math"
	"net/http"
	"testing"

	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestOutputTimingCalibrationCodexWebsocketBackpressure(t *testing.T) {
	upstream := codexTimingUpstream(true)
	upstream.metadata = nil
	upstream.drainPause = 2 * calibrationDelay
	record, written := upstream.run(t, calibrationChunkCount, 0, 0, false)
	timing := requireCalibrationTiming(t, record, usage.OutputTimingMeasured, calibrationChunkCount)
	measured := *timing.LastOutputMs - *timing.FirstOutputMs
	if diff := math.Abs(measured - calibrationMilliseconds(written)); diff > calibrationMilliseconds(calibrationTolerance) {
		t.Errorf("output span %.3f ms, upstream span %v, difference %.3f ms", measured, written, diff)
	}
}

func codexTimingUpstream(ws bool) calibrationUpstream {
	return calibrationUpstream{
		newExecutor: func(cfg *config.Config) calibrationExecutor {
			if ws {
				return NewCodexWebsocketsExecutor(cfg)
			}
			return NewCodexExecutor(cfg)
		},
		model:     "gpt-5.6-luna",
		format:    sdktranslator.FormatOpenAIResponse,
		payload:   `{"model":"gpt-5.6-luna","input":"hi"}`,
		websocket: ws,
		metadata:  []string{`{"type":"response.created","response":{"id":"resp_timing","status":"in_progress","model":"gpt-5.6-luna"}}`},
		content: func(int) string {
			return `{"type":"response.output_text.delta","output_index":0,"delta":"hello"}`
		},
		terminal: []string{
			`{"type":"response.completed","response":{"id":"resp_timing","status":"completed","model":"gpt-5.6-luna","output":[],"usage":{"input_tokens":5,"output_tokens":100,"total_tokens":105,"output_tokens_details":{"reasoning_tokens":10}}}}`,
		},
	}
}

func serveCalibrationWebsocket(w http.ResponseWriter, r *http.Request, script func(func(string) error) error) error {
	conn, errUpgrade := (&websocket.Upgrader{}).Upgrade(w, r, nil)
	if errUpgrade != nil {
		return errUpgrade
	}
	defer func() { _ = conn.Close() }()
	if _, _, errRead := conn.ReadMessage(); errRead != nil {
		return errRead
	}
	return script(func(frame string) error {
		return conn.WriteMessage(websocket.TextMessage, []byte(frame))
	})
}

func TestOutputTimingCalibrationOutcomes(t *testing.T) {
	t.Run("claude_incomplete", func(t *testing.T) {
		upstream := claudeTimingUpstream()
		upstream.terminal = nil
		record, _ := upstream.run(t, 2, 0, 0, true)
		timing := requireCalibrationTiming(t, record, usage.OutputTimingIncomplete, 2)
		if timing.TerminalMs != nil {
			t.Errorf("missing upstream terminal produced terminal_ms = %v", *timing.TerminalMs)
		}
	})
	t.Run("codex_failed", func(t *testing.T) {
		upstream := codexTimingUpstream(false)
		upstream.terminal = []string{`{"type":"response.failed","response":{"id":"resp_timing","status":"failed","error":{"code":"server_error","message":"upstream failure"}}}`}
		record, _ := upstream.run(t, 2, 0, 0, true)
		timing := requireCalibrationTiming(t, record, usage.OutputTimingIncomplete, 2)
		if timing.TerminalMs == nil {
			t.Error("response.failed did not set terminal_ms")
		}
	})
	t.Run("chat_error", func(t *testing.T) {
		upstream := chatTimingUpstream()
		upstream.terminal = []string{`{"detail":"upstream failure"}` + "\nevent: error"}
		record, _ := upstream.run(t, 2, 0, 0, true)
		timing := requireCalibrationTiming(t, record, usage.OutputTimingIncomplete, 2)
		if timing.TerminalMs == nil {
			t.Error("chat error did not set terminal_ms")
		}
	})
	t.Run("single_multiline_chunk", func(t *testing.T) {
		upstream := claudeTimingUpstream()
		upstream.content = func(int) string {
			return "{\"type\":\"content_block_delta\",\"index\":0,\ndata: \"delta\":{\"type\":\"text_delta\",\"text\":\"hello\"}}"
		}
		record, _ := upstream.run(t, 1, 0, 0, false)
		timing := requireCalibrationTiming(t, record, usage.OutputTimingSingleChunk, 1)
		requireCalibrationIntervalUnavailable(t, timing, usage.OutputTimingReasonNotMeasured)
	})
	t.Run("metadata_only", func(t *testing.T) {
		upstream := chatTimingUpstream()
		record, _ := upstream.run(t, 0, 0, 0, false)
		timing := requireCalibrationTiming(t, record, usage.OutputTimingNoOutput, 0)
		if timing.FirstEventMs == nil || timing.TerminalMs == nil {
			t.Errorf("metadata-only stream missing first or terminal event: %s", calibrationTimingSummary(timing))
		}
	})
	t.Run("no_frames", func(t *testing.T) {
		upstream := chatTimingUpstream()
		upstream.metadata, upstream.terminal = nil, nil
		record, _ := upstream.run(t, 0, 0, 0, false)
		timing := requireCalibrationTiming(t, record, usage.OutputTimingNoOutput, 0)
		if timing.FirstEventMs != nil {
			t.Errorf("empty stream has first event at %.3f ms", *timing.FirstEventMs)
		}
	})
}
