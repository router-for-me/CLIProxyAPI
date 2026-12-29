package helps

import (
	"context"
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestNormalizePluginUsageMeasurements(t *testing.T) {
	t.Parallel()

	negZero := math.Copysign(0, -1)
	nanVal := math.NaN()
	infVal := math.Inf(1)
	negInfVal := math.Inf(-1)

	got := NormalizePluginUsageMeasurements("workbuddy-oauth", []pluginapi.UsageMeasurement{
		{Name: "credits", Value: usage.Float64Ptr(0.01), Unit: "credits"},
		{Name: "workbuddy-oauth:requests", Value: usage.Float64Ptr(2), Unit: "requests"},
		{Name: "zero_value", Value: &negZero, Unit: "requests"},
		{Name: "missing_value", Value: nil, Unit: "credits"},
		{Name: "nan_value", Value: &nanVal},
		{Name: "pos_inf", Value: &infVal},
		{Name: "neg_inf", Value: &negInfVal},
		{Name: "", Value: usage.Float64Ptr(1)},
		{Name: ".leading", Value: usage.Float64Ptr(1)},
		{Name: "trailing.", Value: usage.Float64Ptr(1)},
		{Name: "double..dot", Value: usage.Float64Ptr(1)},
		{Name: "bad name", Value: usage.Float64Ptr(1)},
		{Name: "other:spoofed", Value: usage.Float64Ptr(1)},
		{Name: "bad_unit", Value: usage.Float64Ptr(1), Unit: "bad\nunit"},
		{Name: strings.Repeat("a", maxPluginUsageMeasurementNameLen+1), Value: usage.Float64Ptr(1)},
		{Name: "long_unit", Value: usage.Float64Ptr(1), Unit: strings.Repeat("u", maxPluginUsageMeasurementUnitLen+1)},
		// Duplicate update overwrites earlier value in place.
		{Name: "credits", Value: usage.Float64Ptr(0.05), Unit: "credits"},
	})

	if len(got) != 3 {
		t.Fatalf("len(got) = %d, want 3: %+v", len(got), got)
	}
	if got[0].Name != "workbuddy-oauth:credits" || got[0].Value == nil || *got[0].Value != 0.05 || got[0].Unit != "credits" {
		t.Fatalf("got[0] = %+v, want workbuddy-oauth:credits=0.05", got[0])
	}
	if got[1].Name != "workbuddy-oauth:requests" || got[1].Value == nil || *got[1].Value != 2 || got[1].Unit != "requests" {
		t.Fatalf("got[1] = %+v, want workbuddy-oauth:requests=2", got[1])
	}
	if got[2].Name != "workbuddy-oauth:zero_value" || got[2].Value == nil || *got[2].Value != 0 || math.Signbit(*got[2].Value) {
		t.Fatalf("got[2] = %+v, want positive zero", got[2])
	}
}

func TestNormalizePluginUsageMeasurementsIsolatesPluginNamespaces(t *testing.T) {
	t.Parallel()

	alpha := NormalizePluginUsageMeasurements("alpha", []pluginapi.UsageMeasurement{
		{Name: "beta.credits", Value: usage.Float64Ptr(0.5), Unit: "credits"},
		{Name: "beta:credits", Value: usage.Float64Ptr(0.9), Unit: "credits"},
	})
	alphaDotBeta := NormalizePluginUsageMeasurements("alpha.beta", []pluginapi.UsageMeasurement{
		{Name: "credits", Value: usage.Float64Ptr(0.01), Unit: "credits"},
	})
	doubleDotPlugin := NormalizePluginUsageMeasurements("a..b", []pluginapi.UsageMeasurement{
		{Name: "credits", Value: usage.Float64Ptr(0.02), Unit: "credits"},
	})
	invalidEmpty := NormalizePluginUsageMeasurements("", []pluginapi.UsageMeasurement{
		{Name: "credits", Value: usage.Float64Ptr(0.03), Unit: "credits"},
	})
	invalidColon := NormalizePluginUsageMeasurements("bad:id", []pluginapi.UsageMeasurement{
		{Name: "credits", Value: usage.Float64Ptr(0.03), Unit: "credits"},
	})

	if len(alpha) != 1 || alpha[0].Name != "alpha:beta.credits" {
		t.Fatalf("alpha measurements = %+v, want only alpha:beta.credits (foreign colon namespace rejected)", alpha)
	}
	if len(alphaDotBeta) != 1 || alphaDotBeta[0].Name != "alpha.beta:credits" {
		t.Fatalf("alpha.beta measurements = %+v, want alpha.beta:credits", alphaDotBeta)
	}
	if alpha[0].Name == alphaDotBeta[0].Name {
		t.Fatalf("dotted plugin ID namespace collision: %q", alpha[0].Name)
	}
	if len(doubleDotPlugin) != 1 || doubleDotPlugin[0].Name != "a..b:credits" {
		t.Fatalf("a..b measurements = %+v, want a..b:credits without unprefixed fallback", doubleDotPlugin)
	}
	if len(invalidEmpty) != 0 || len(invalidColon) != 0 {
		t.Fatalf("invalid plugin IDs must never publish unprefixed measurements: empty=%+v colon=%+v", invalidEmpty, invalidColon)
	}
}

func TestNormalizePluginUsageMeasurementsCapAndUpdateExisting(t *testing.T) {
	t.Parallel()

	items := make([]pluginapi.UsageMeasurement, 0, maxPluginUsageMeasurements+3)
	for i := 0; i < maxPluginUsageMeasurements+2; i++ {
		items = append(items, pluginapi.UsageMeasurement{
			Name:  fmt.Sprintf("m%d", i),
			Value: usage.Float64Ptr(float64(i)),
		})
	}
	// Updating an already recorded entry still succeeds at the cap.
	items = append(items, pluginapi.UsageMeasurement{
		Name:  "m0",
		Value: usage.Float64Ptr(99.5),
	})

	got := NormalizePluginUsageMeasurements("plug", items)
	if len(got) != maxPluginUsageMeasurements {
		t.Fatalf("len(got) = %d, want %d", len(got), maxPluginUsageMeasurements)
	}
	if got[0].Name != "plug:m0" || got[0].Value == nil || *got[0].Value != 99.5 {
		t.Fatalf("got[0] = %+v, want plug:m0=99.5", got[0])
	}
}

func TestStreamUsageBufferPreservesMeasurementsAcrossObservations(t *testing.T) {
	t.Parallel()

	var buf StreamUsageBuffer
	buf.ObserveMeasurements([]usage.Measurement{
		{Name: "workbuddy:credits", Value: usage.Float64Ptr(0.01), Unit: "credits"},
	})
	if _, ok := buf.Detail(); ok {
		t.Fatal("ObserveMeasurements must not mark token Detail() as observed")
	}
	buf.Observe(usage.Detail{
		InputTokens:  11,
		OutputTokens: 7,
		TotalTokens:  18,
	}, true)
	buf.ObserveMeasurements([]usage.Measurement{
		{Name: "workbuddy:credits", Value: usage.Float64Ptr(0.03), Unit: "credits"},
		{Name: "workbuddy:requests", Value: usage.Float64Ptr(1), Unit: "requests"},
	})

	detail, ok := buf.Detail()
	if !ok {
		t.Fatal("buf.Detail() = false, want true")
	}
	if detail.InputTokens != 11 || detail.OutputTokens != 7 || detail.TotalTokens != 18 {
		t.Fatalf("tokens = %+v, want 11/7/18", detail)
	}
	gotMeasurements := buf.Measurements()
	if len(gotMeasurements) != 2 {
		t.Fatalf("len(Measurements) = %d, want 2: %+v", len(gotMeasurements), gotMeasurements)
	}
	if gotMeasurements[0].Name != "workbuddy:credits" || *gotMeasurements[0].Value != 0.03 {
		t.Fatalf("Measurements[0] = %+v, want workbuddy:credits=0.03", gotMeasurements[0])
	}
	if gotMeasurements[1].Name != "workbuddy:requests" || *gotMeasurements[1].Value != 1 {
		t.Fatalf("Measurements[1] = %+v, want workbuddy:requests=1", gotMeasurements[1])
	}
	pubDetail := buf.publishDetail()
	if pubDetail.InputTokens != 11 || len(pubDetail.MeasurementSlice()) != 2 {
		t.Fatalf("publishDetail = %+v, want tokens and 2 measurements", pubDetail)
	}
}

func TestStreamUsageBufferMeasurementsDoNotAlterInteractionsTokenAccounting(t *testing.T) {
	t.Parallel()

	frame := []byte(`data: {"event_type":"interaction.complete","interaction":{"usage":{"total_input_tokens":10,"total_output_tokens":2,"total_tokens":9}}}` + "\n\n")

	var withoutMeasurements StreamUsageBuffer
	ObservePluginExecutorStreamUsage("interactions", frame, &withoutMeasurements)
	wantDetail, wantOK := withoutMeasurements.Detail()
	if !wantOK {
		t.Fatal("expected token usage detail without measurements")
	}

	var withMeasurements StreamUsageBuffer
	withMeasurements.ObserveMeasurements([]usage.Measurement{
		{Name: "workbuddy:credits", Value: usage.Float64Ptr(0.01), Unit: "credits"},
	})
	ObservePluginExecutorStreamUsage("interactions", frame, &withMeasurements)
	gotDetail, gotOK := withMeasurements.Detail()
	if !gotOK {
		t.Fatal("expected token usage detail with prior measurements")
	}

	if gotDetail.TotalTokens != wantDetail.TotalTokens || gotDetail.TotalTokens != 9 {
		t.Fatalf("TotalTokens = %d, want %d (exact same as without measurements)", gotDetail.TotalTokens, wantDetail.TotalTokens)
	}
	if gotDetail.TokenBreakdown != wantDetail.TokenBreakdown {
		t.Fatalf("TokenBreakdown = %+v, want %+v", gotDetail.TokenBreakdown, wantDetail.TokenBreakdown)
	}
	pub := withMeasurements.publishDetail()
	if pub.TotalTokens != wantDetail.TotalTokens || pub.TokenBreakdown != wantDetail.TokenBreakdown {
		t.Fatalf("publishDetail token accounting altered: got %+v, want %+v", pub, wantDetail)
	}
	if got := pub.MeasurementSlice(); len(got) != 1 || got[0].Name != "workbuddy:credits" || *got[0].Value != 0.01 {
		t.Fatalf("publishDetail measurements = %+v, want workbuddy:credits=0.01", got)
	}
}

func TestPluginUsageMeasurementCollectorIsolatesNestedScopes(t *testing.T) {
	t.Parallel()

	outerCtx, outerCollector := WithPluginUsageMeasurementCollector(context.Background())
	ObservePluginUsageMeasurements(outerCtx, "outer-plugin", []pluginapi.UsageMeasurement{
		{Name: "credits", Value: usage.Float64Ptr(0.25), Unit: "credits"},
	})

	innerCtx, innerCollector := WithPluginUsageMeasurementCollector(outerCtx)
	ObservePluginUsageMeasurements(innerCtx, "inner-plugin", []pluginapi.UsageMeasurement{
		{Name: "credits", Value: usage.Float64Ptr(0.01), Unit: "credits"},
	})

	outerGot := outerCollector.Snapshot()
	innerGot := innerCollector.Snapshot()
	if len(outerGot) != 1 || outerGot[0].Name != "outer-plugin:credits" || *outerGot[0].Value != 0.25 {
		t.Fatalf("outer collector = %+v, want only outer-plugin:credits=0.25", outerGot)
	}
	if len(innerGot) != 1 || innerGot[0].Name != "inner-plugin:credits" || *innerGot[0].Value != 0.01 {
		t.Fatalf("inner collector = %+v, want only inner-plugin:credits=0.01", innerGot)
	}
}

func TestPluginUsageMeasurementCollectorDefaultsNeverEvictRecordedAtCap(t *testing.T) {
	t.Parallel()

	_, collector := WithPluginUsageMeasurementCollector(context.Background())
	if !collector.Observe("workbuddy", []pluginapi.UsageMeasurement{
		{Name: "credits", Value: usage.Float64Ptr(0.01), Unit: "credits"},
	}) {
		t.Fatal("Observe() = false, want true")
	}

	defaults := make([]pluginapi.UsageMeasurement, 0, maxPluginUsageMeasurements+1)
	for i := 0; i < maxPluginUsageMeasurements; i++ {
		defaults = append(defaults, pluginapi.UsageMeasurement{
			Name:  fmt.Sprintf("default_%d", i),
			Value: usage.Float64Ptr(float64(i + 1)),
		})
	}
	defaults = append(defaults, pluginapi.UsageMeasurement{
		Name:  "credits",
		Value: usage.Float64Ptr(0),
		Unit:  "credits",
	})

	collector.ObserveDefaults("workbuddy", defaults)
	got := collector.Finalize()
	if len(got) != maxPluginUsageMeasurements {
		t.Fatalf("len(got) = %d, want %d", len(got), maxPluginUsageMeasurements)
	}
	if got[0].Name != "workbuddy:credits" || got[0].Value == nil || *got[0].Value != 0.01 {
		t.Fatalf("got[0] = %+v, want recorded workbuddy:credits=0.01 preserved over 32 defaults", got[0])
	}
	if collector.Observe("workbuddy", []pluginapi.UsageMeasurement{{Name: "late", Value: usage.Float64Ptr(1)}}) {
		t.Fatal("Observe() after Finalize() = true, want false")
	}
}
