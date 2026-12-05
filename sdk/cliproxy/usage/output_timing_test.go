package usage

import (
	"maps"
	"testing"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
)

func TestOutputTimingJSON(t *testing.T) {
	want := map[string]string{
		"version": "1", "status": "\"unsupported\"", "output_events": "0",
		"first_output_ms": "null", "last_output_ms": "null", "first_event_ms": "null",
		"terminal_ms": "null", "usage_ms": "null", "generated_tokens": "null",
		"first_output_tokens": "null", "interval_tokens": "null",
		"interval_token_basis": "\"unavailable\"", "interval_tokens_reason": "\"not_measured\"",
		"hidden_reasoning": "\"unknown\"",
	}
	timing := UnsupportedOutputTiming()
	data, err := json.Marshal(timing)
	if err != nil {
		t.Fatal(err)
	}
	got := make(map[string]string)
	ojson.ParseBytes(data).ForEach(func(key, value ojson.Result) bool {
		got[key.String()] = value.Raw
		return true
	})
	if !maps.Equal(got, want) {
		t.Fatalf("unsupported output timing JSON = %s, want fields %v", data, want)
	}

	timing.Status = OutputTimingMeasured
	timing.IntervalTokenBasis = OutputTimingBasisCumulativeUsageDelta
	timing.IntervalTokensReason = ""
	timing.IntervalTokens = Int64Ptr(0)
	data, err = json.Marshal(timing)
	if err != nil {
		t.Fatal(err)
	}
	interval := ojson.GetBytes(data, "interval_tokens")
	if ojson.GetBytes(data, "interval_tokens_reason").Exists() || interval.Type != ojson.Number || interval.Int() != 0 {
		t.Fatalf("measured output timing JSON = %s, want interval zero and no reason", data)
	}
}
