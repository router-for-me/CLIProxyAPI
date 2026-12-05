package usage

const (
	OutputTimingVersion = 1

	OutputTimingMeasured    = "measured"
	OutputTimingSingleChunk = "single_chunk"
	OutputTimingNoOutput    = "no_output"
	OutputTimingIncomplete  = "incomplete"
	OutputTimingUnsupported = "unsupported"

	OutputTimingBasisCumulativeUsageDelta = "cumulative_usage_delta"
	OutputTimingBasisUnavailable          = "unavailable"

	OutputTimingReasonNotMeasured                = "not_measured"
	OutputTimingReasonFirstOutputUsageUnreported = "first_output_usage_unreported"
	OutputTimingReasonFinalUsageUnreported       = "final_usage_unreported"
	OutputTimingReasonAmbiguousUsage             = "ambiguous_usage"

	OutputTimingHiddenReasoningPresent = "present"
	OutputTimingHiddenReasoningAbsent  = "absent"
	OutputTimingHiddenReasoningUnknown = "unknown"
)

// OutputTiming describes substantive frames in an upstream generation stream.
type OutputTiming struct {
	Version              int      `json:"version"`
	Status               string   `json:"status"`
	FirstOutputMs        *float64 `json:"first_output_ms"`
	LastOutputMs         *float64 `json:"last_output_ms"`
	FirstEventMs         *float64 `json:"first_event_ms"`
	TerminalMs           *float64 `json:"terminal_ms"`
	UsageMs              *float64 `json:"usage_ms"`
	OutputEvents         int      `json:"output_events"`
	GeneratedTokens      *int64   `json:"generated_tokens"`
	FirstOutputTokens    *int64   `json:"first_output_tokens"`
	IntervalTokens       *int64   `json:"interval_tokens"`
	IntervalTokenBasis   string   `json:"interval_token_basis"`
	IntervalTokensReason string   `json:"interval_tokens_reason,omitempty"`
	HiddenReasoning      string   `json:"hidden_reasoning"`
}

// UnsupportedOutputTiming returns the timing for a non-stream or unwired attempt.
func UnsupportedOutputTiming() OutputTiming {
	return OutputTiming{
		Version:              OutputTimingVersion,
		Status:               OutputTimingUnsupported,
		IntervalTokenBasis:   OutputTimingBasisUnavailable,
		IntervalTokensReason: OutputTimingReasonNotMeasured,
		HiddenReasoning:      OutputTimingHiddenReasoningUnknown,
	}
}
