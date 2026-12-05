package helps

import (
	"bytes"
	"sync"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

// OutputProtocol identifies the format of the upstream stream.
type OutputProtocol uint8

const (
	OutputProtocolClaude OutputProtocol = iota + 1
	OutputProtocolChat
	OutputProtocolGemini
	OutputProtocolResponses
)

type outputFrame struct {
	output, outputDone, terminal, terminalError, usage bool
	rawReasoning, summaryReasoning, opaqueReasoning    bool
}

type outputTimingTracker struct {
	mu                     sync.Mutex
	protocol               OutputProtocol
	timing                 usage.OutputTiming
	lastOutputTokens       *int64
	successfulTerminal     bool
	terminalError          bool
	rawReasoning           bool
	summaryReasoning       bool
	opaqueReasoning        bool
	claudeThinking         map[int64]claudeThinkingBlock
	responsesOutputIndexes map[int64]struct{}
}

// BeginOutputTiming opts a stream into output timing, even if no frames arrive.
func (r *UsageReporter) BeginOutputTiming(p OutputProtocol) {
	if r == nil {
		return
	}
	tracker := &r.outputTiming
	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	tracker.begin(p)
}

func (t *outputTimingTracker) begin(p OutputProtocol) {
	if t.protocol == 0 {
		t.protocol = p
		t.timing = usage.UnsupportedOutputTiming()
	}
}

func (r *UsageReporter) outputTimingBegun() bool {
	r.outputTiming.mu.Lock()
	defer r.outputTiming.mu.Unlock()
	return r.outputTiming.protocol != 0
}

// ObserveOutputFrame captures an upstream frame before translation or delivery.
func ObserveOutputFrame(r *UsageReporter, p OutputProtocol, payload []byte) {
	ObserveOutputFrameAt(r, p, payload, time.Now())
}

// ObserveOutputFrameAt captures an upstream frame using its receipt time.
func ObserveOutputFrameAt(r *UsageReporter, p OutputProtocol, payload []byte, at time.Time) {
	if r == nil || len(payload) == 0 {
		return
	}
	// Signed: a duplex follow-up reporter can start after its first frames were stamped.
	elapsed := at.Sub(r.requestedAt).Round(time.Microsecond)
	offset := float64(elapsed) / float64(time.Millisecond)
	tracker := &r.outputTiming
	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	tracker.begin(p)
	if tracker.protocol != p {
		return
	}

	payload = bytes.TrimSpace(payload)
	if bytes.HasPrefix(payload, []byte("event:")) {
		payload = claudeThreadEventPayload(payload)
	}
	if data, ok := bytes.CutPrefix(payload, []byte("data:")); ok {
		payload = bytes.TrimSpace(data)
	}
	root := util.ParseGJSONBytesNoCopy(payload)
	timing := &tracker.timing
	var frame outputFrame
	var parseUsage func([]byte) (usage.Detail, bool)
	switch p {
	case OutputProtocolClaude:
		frame, parseUsage = tracker.classifyClaudeOutputFrame(root), ParseClaudeStreamUsage
	case OutputProtocolChat:
		frame, parseUsage = classifyChatOutputFrame(root, bytes.Equal(payload, []byte("[DONE]"))), ParseOpenAIStreamUsage
	case OutputProtocolGemini:
		frame, parseUsage = classifyGeminiOutputFrame(root), ParseGeminiStreamUsage
		if root.Get("response.usageMetadata").IsObject() {
			parseUsage = ParseAntigravityStreamUsage
		}
	case OutputProtocolResponses:
		frame, parseUsage = classifyResponsesOutputFrame(root, payload, timing.OutputEvents != 0), ParseCodexUsage
	default:
		return
	}

	if timing.FirstEventMs == nil {
		timing.FirstEventMs = &offset
	}
	if frame.usage {
		timing.UsageMs = &offset
	}
	if frame.terminal || frame.terminalError {
		if timing.TerminalMs == nil {
			timing.TerminalMs = &offset
		}
		tracker.successfulTerminal = tracker.successfulTerminal || frame.terminal
		tracker.terminalError = tracker.terminalError || frame.terminalError
	}
	tracker.rawReasoning = tracker.rawReasoning || frame.rawReasoning
	tracker.summaryReasoning = tracker.summaryReasoning || frame.summaryReasoning
	tracker.opaqueReasoning = tracker.opaqueReasoning || frame.opaqueReasoning
	if !frame.output && !frame.outputDone {
		return
	}
	if p == OutputProtocolResponses {
		if index := root.Get("output_index"); index.Type == ojson.Number {
			outputIndex := index.Int()
			if _, seen := tracker.responsesOutputIndexes[outputIndex]; frame.outputDone && seen {
				return
			}
			if tracker.responsesOutputIndexes == nil {
				tracker.responsesOutputIndexes = make(map[int64]struct{})
			}
			tracker.responsesOutputIndexes[outputIndex] = struct{}{}
		} else if frame.outputDone && timing.OutputEvents != 0 {
			return
		}
	}
	var tokens *int64
	if frame.usage {
		if detail, ok := parseUsage(payload); ok {
			if generated := generatedOutputTokens(detail); generated != nil && *generated > 0 {
				tokens = generated
			}
		}
	}
	if timing.OutputEvents == 0 {
		timing.FirstOutputMs = &offset
		timing.FirstOutputTokens = tokens
	}
	timing.OutputEvents++
	timing.LastOutputMs = &offset
	tracker.lastOutputTokens = tokens
}

// MarkOutputTerminalError records a terminal error the executor detected outside the
// frame payload, such as an SSE `event: error` name. No-op unless timing has begun.
func (r *UsageReporter) MarkOutputTerminalError() {
	if r == nil {
		return
	}
	elapsed := time.Since(r.requestedAt).Round(time.Microsecond)
	offset := float64(elapsed) / float64(time.Millisecond)
	tracker := &r.outputTiming
	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	if tracker.protocol == 0 {
		return
	}
	if tracker.timing.TerminalMs == nil {
		tracker.timing.TerminalMs = &offset
	}
	tracker.terminalError = true
}

func (r *UsageReporter) outputTimingForRecord(detail usage.Detail, failed bool) *usage.OutputTiming {
	timing := usage.UnsupportedOutputTiming()
	if r == nil || !r.stream {
		return &timing
	}
	tracker := &r.outputTiming
	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	if tracker.protocol == 0 {
		return &timing
	}

	timing = tracker.timing
	if hasUsageDetail(detail) {
		timing.GeneratedTokens = generatedOutputTokens(detail)
	}
	timing.HiddenReasoning = tracker.hiddenReasoning(detail)
	switch {
	case timing.OutputEvents == 0:
		timing.Status = usage.OutputTimingNoOutput
	case failed || tracker.terminalError || !tracker.successfulTerminal:
		timing.Status = usage.OutputTimingIncomplete
	case timing.OutputEvents == 1:
		timing.Status = usage.OutputTimingSingleChunk
	default:
		timing.Status = usage.OutputTimingMeasured
		end := tracker.lastOutputTokens
		if end == nil {
			end = timing.GeneratedTokens
		}
		setOutputTimingInterval(&timing, end)
	}
	return &timing
}

func setOutputTimingInterval(timing *usage.OutputTiming, end *int64) {
	start := timing.FirstOutputTokens
	switch {
	case start == nil:
		timing.IntervalTokensReason = usage.OutputTimingReasonFirstOutputUsageUnreported
	case end == nil:
		timing.IntervalTokensReason = usage.OutputTimingReasonFinalUsageUnreported
	case *end < *start:
		timing.IntervalTokensReason = usage.OutputTimingReasonAmbiguousUsage
	default:
		timing.IntervalTokens = usage.Int64Ptr(*end - *start)
		timing.IntervalTokenBasis = usage.OutputTimingBasisCumulativeUsageDelta
		timing.IntervalTokensReason = ""
	}
}

func (t *outputTimingTracker) hiddenReasoning(detail usage.Detail) string {
	// A signature-only thinking block still open at EOF is opaque reasoning too.
	opaque := t.opaqueReasoning
	for _, block := range t.claudeThinking {
		opaque = opaque || (block.signature && !block.text)
	}
	switch {
	case opaque:
		return usage.OutputTimingHiddenReasoningPresent
	case detail.ReasoningTokensReported && detail.ReasoningTokens > 0 && !t.rawReasoning:
		return usage.OutputTimingHiddenReasoningPresent
	case detail.ReasoningTokensReported && (detail.ReasoningTokens == 0 || (detail.ReasoningTokens > 0 && t.rawReasoning)):
		return usage.OutputTimingHiddenReasoningAbsent
	case !detail.ReasoningTokensReported && !t.summaryReasoning && t.protocol == OutputProtocolClaude && t.timing.OutputEvents > 0:
		return usage.OutputTimingHiddenReasoningAbsent
	default:
		return usage.OutputTimingHiddenReasoningUnknown
	}
}

func generatedOutputTokens(detail usage.Detail) *int64 {
	if !detail.TokenBreakdown.Valid() {
		return nil
	}
	return usage.Int64Ptr(detail.TokenBreakdown.Output.TotalTokens)
}

func hasOutputText(node ojson.Result, paths ...string) bool {
	for _, path := range paths {
		if text := node.Get(path); text.Type == ojson.String && text.String() != "" {
			return true
		}
	}
	return false
}
