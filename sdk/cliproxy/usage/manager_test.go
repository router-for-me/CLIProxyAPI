package usage

import (
	"context"
	"net/http"
	"runtime"
	"sync"
	"testing"
	"time"
	"weak"
)

func TestStreamFromContextDefaultsMissingToFalse(t *testing.T) {
	if StreamFromContext(context.Background()) {
		t.Fatalf("StreamFromContext(background) = true, want false")
	}
}

func TestStreamFromContextHonorsExplicitTrue(t *testing.T) {
	ctx := WithStream(context.Background(), true)
	if !StreamFromContext(ctx) {
		t.Fatalf("StreamFromContext(true) = false, want true")
	}
}

func TestRecordStreamField(t *testing.T) {
	record := Record{
		Provider: "openai",
		Model:    "gpt-5.4",
		Stream:   true,
	}
	if !record.Stream {
		t.Fatalf("Record.Stream = false, want true")
	}
}

func TestRecordBaseURLField(t *testing.T) {
	record := Record{
		Provider: "openai",
		Model:    "gpt-5.4",
		BaseURL:  "https://custom-gateway.example.com/v1",
	}
	if record.BaseURL != "https://custom-gateway.example.com/v1" {
		t.Fatalf("Record.BaseURL = %q, want %q", record.BaseURL, "https://custom-gateway.example.com/v1")
	}
}

func TestGenerateEnabledDefaultsNilToTrue(t *testing.T) {
	if !GenerateEnabled(nil) {
		t.Fatalf("GenerateEnabled(nil) = false, want true")
	}
}

func TestGenerateEnabledHonorsExplicitFalse(t *testing.T) {
	if GenerateEnabled(GenerateFlag(false)) {
		t.Fatalf("GenerateEnabled(false) = true, want false")
	}
}

func TestGenerateEnabledHonorsExplicitTrue(t *testing.T) {
	if !GenerateEnabled(GenerateFlag(true)) {
		t.Fatalf("GenerateEnabled(true) = false, want true")
	}
}

func TestGenerateFromContextDefaultsMissingToTrue(t *testing.T) {
	if !GenerateFromContext(context.Background()) {
		t.Fatalf("GenerateFromContext(background) = false, want true")
	}
}

func TestGenerateFromContextHonorsExplicitFalse(t *testing.T) {
	ctx := WithGenerate(context.Background(), false)
	if GenerateFromContext(ctx) {
		t.Fatalf("GenerateFromContext(false) = true, want false")
	}
}

func TestRecordOmittedGenerateIsEnabled(t *testing.T) {
	// Existing callers construct Record without setting Generate.
	// Omission must remain distinguishable from explicit false and default to true.
	record := Record{
		Provider: "openai",
		Model:    "gpt-5.4",
	}
	if record.Generate != nil {
		t.Fatalf("Record.Generate = %v, want nil for omitted field", record.Generate)
	}
	if !GenerateEnabled(record.Generate) {
		t.Fatalf("GenerateEnabled(omitted) = false, want true")
	}
}

func TestAccessProviderAndIsNativeKeyFromContext(t *testing.T) {
	bg := context.Background()
	if provider := AccessProviderFromContext(bg); provider != "" {
		t.Fatalf("AccessProviderFromContext(bg) = %q, want empty", provider)
	}
	if _, ok := IsNativeKeyFromContext(bg); ok {
		t.Fatalf("IsNativeKeyFromContext(bg) reported ok, want false")
	}

	ctx := WithAccessProvider(bg, "config-inline")
	if provider := AccessProviderFromContext(ctx); provider != "config-inline" {
		t.Fatalf("AccessProviderFromContext(ctx) = %q, want %q", provider, "config-inline")
	}

	ctxNative := WithIsNativeKey(ctx, true)
	if val, ok := IsNativeKeyFromContext(ctxNative); !ok || !val {
		t.Fatalf("IsNativeKeyFromContext(ctxNative) = (%v, %v), want (true, true)", val, ok)
	}

	ctxNonNative := WithIsNativeKey(ctx, false)
	if val, ok := IsNativeKeyFromContext(ctxNonNative); !ok || val {
		t.Fatalf("IsNativeKeyFromContext(ctxNonNative) = (%v, %v), want (false, true)", val, ok)
	}
}

func TestIsNativeAccessProvider(t *testing.T) {
	tests := []struct {
		provider string
		want     bool
	}{
		{"config-inline", true},
		{"CONFIG-INLINE", true},
		{"config-api-key", true},
		{"CONFIG-API-KEY", true},
		{"  config-inline  ", true},
		{"custom-plugin", false},
		{"realtime-client-secret", false},
		{"", false},
	}
	for _, tt := range tests {
		if got := IsNativeAccessProvider(tt.provider); got != tt.want {
			t.Errorf("IsNativeAccessProvider(%q) = %v, want %v", tt.provider, got, tt.want)
		}
	}
}

func TestRecordNativeKeyFields(t *testing.T) {
	record := Record{
		Provider:       "openai",
		Model:          "gpt-5.4",
		APIKey:         "sk-test-123",
		IsNativeKey:    true,
		AccessProvider: "config-inline",
	}
	if !record.IsNativeKey {
		t.Fatalf("Record.IsNativeKey = false, want true")
	}
	if record.AccessProvider != "config-inline" {
		t.Fatalf("Record.AccessProvider = %q, want %q", record.AccessProvider, "config-inline")
	}
}

type captureUsagePlugin struct {
	records chan Record
}

func (p *captureUsagePlugin) HandleUsage(_ context.Context, record Record) {
	p.records <- record
}

func TestManagerPublishBackfillsContextAuthFields(t *testing.T) {
	mgr := NewManager(10)
	t.Cleanup(mgr.Stop)
	plugin := &captureUsagePlugin{records: make(chan Record, 1)}
	mgr.Register(plugin)

	ctx := WithAPIKey(context.Background(), "sk-ctx-key")
	ctx = WithAccessProvider(ctx, "config-inline")

	mgr.Publish(ctx, Record{
		Provider: "openai",
		Model:    "gpt-5.4",
	})

	select {
	case got := <-plugin.records:
		if got.APIKey != "sk-ctx-key" {
			t.Fatalf("got.APIKey = %q, want sk-ctx-key", got.APIKey)
		}
		if got.AccessProvider != "config-inline" {
			t.Fatalf("got.AccessProvider = %q, want config-inline", got.AccessProvider)
		}
		if !got.IsNativeKey {
			t.Fatalf("got.IsNativeKey = false, want true")
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for usage record")
	}
}

type notifyUsagePlugin struct {
	delivered chan struct{}
}

func (p *notifyUsagePlugin) HandleUsage(_ context.Context, _ Record) {
	p.delivered <- struct{}{}
}

// gateUsagePlugin holds every record until release is closed, so the queue cannot
// drain behind the test's back.
type gateUsagePlugin struct {
	release   <-chan struct{}
	first     chan struct{}
	delivered chan Record
	firstOnce sync.Once
}

func (p *gateUsagePlugin) HandleUsage(_ context.Context, record Record) {
	p.firstOnce.Do(func() { close(p.first) })
	<-p.release
	p.delivered <- record
}

// Stop closes the queue. Done has to stay open until every record accepted before
// Stop has been handed to the plugins.
func TestManagerDoneClosesOnlyAfterAcceptedRecordsAreDelivered(t *testing.T) {
	release := make(chan struct{})
	const records = 3
	plugin := &gateUsagePlugin{
		release:   release,
		first:     make(chan struct{}),
		delivered: make(chan Record, records),
	}
	mgr := NewManager(10)
	mgr.Register(plugin)
	mgr.Start(context.Background())
	for i := 0; i < records; i++ {
		mgr.Publish(context.Background(), Record{Provider: "openai", Model: "gpt-5.4"})
	}

	mgr.Stop()
	select {
	case <-plugin.first:
	case <-time.After(5 * time.Second):
		t.Fatal("dispatcher did not pick up the first record")
	}
	select {
	case <-mgr.Done():
		t.Fatal("Done() closed while accepted records are still queued")
	default:
	}

	close(release)
	select {
	case <-mgr.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("Done() did not close after the queue drained")
	}
	if got := len(plugin.delivered); got != records {
		t.Fatalf("delivered %d of %d accepted records", got, records)
	}
}

// Shutdown waits on Done right after Stop, also when no record was ever published.
func TestManagerStopClosesDoneWithoutStart(t *testing.T) {
	mgr := NewManager(10)
	mgr.Stop()

	select {
	case <-mgr.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("Done() did not close after Stop() on a manager that never started")
	}
}

type retainedRequestPayload struct {
	data [64 << 10]byte
}

type retainedRequestContextKey struct{}

//go:noinline
func publishConsumableRecord(mgr *Manager) (weak.Pointer[retainedRequestPayload], weak.Pointer[CacheDetails], weak.Pointer[string]) {
	ctxPayload := &retainedRequestPayload{}
	cacheDetails := &CacheDetails{}
	headerSlice := []string{"req-header-value"}

	ctx := context.WithValue(context.Background(), retainedRequestContextKey{}, ctxPayload)
	mgr.Publish(ctx, Record{
		Provider:        "openai",
		Model:           "gpt-5.4",
		ResponseHeaders: http.Header{"X-Request-Id": headerSlice},
		Detail: Detail{
			CacheDetails: cacheDetails,
		},
	})

	return weak.Make(ctxPayload), weak.Make(cacheDetails), weak.Make(&headerSlice[0])
}

func TestManagerReleasesConsumedQueueItemReferencesWhenIdle(t *testing.T) {
	mgr := NewManager(10)
	t.Cleanup(mgr.Stop)

	plugin := &notifyUsagePlugin{delivered: make(chan struct{}, 1)}
	mgr.Register(plugin)

	ctxWeak, detailWeak, headerWeak := publishConsumableRecord(mgr)

	select {
	case <-plugin.delivered:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for usage record dispatch")
	}

	for range 10 {
		runtime.Gosched()
		runtime.GC()
		if ctxWeak.Value() == nil && detailWeak.Value() == nil && headerWeak.Value() == nil {
			break
		}
	}

	if ctxWeak.Value() != nil {
		t.Fatalf("consumed request context payload is still retained while manager is idle")
	}
	if detailWeak.Value() != nil {
		t.Fatalf("consumed record Detail.CacheDetails is still retained while manager is idle")
	}
	if headerWeak.Value() != nil {
		t.Fatalf("consumed record ResponseHeaders backing value is still retained while manager is idle")
	}
}

type measurementCapturePlugin struct {
	mutate    bool
	delivered chan Record
}

func (p *measurementCapturePlugin) HandleUsage(_ context.Context, record Record) {
	if p.mutate && record.Detail.Measurements != nil && len(*record.Detail.Measurements) > 0 {
		items := *record.Detail.Measurements
		items[0].Name = "mutated.name"
		if items[0].Value != nil {
			*items[0].Value = 999
		}
	}
	p.delivered <- record
}

func TestManagerDeepClonesMeasurementsAcrossConsumersAndCaller(t *testing.T) {
	mgr := NewManager(10)
	t.Cleanup(mgr.Stop)

	first := &measurementCapturePlugin{mutate: true, delivered: make(chan Record, 1)}
	second := &measurementCapturePlugin{delivered: make(chan Record, 1)}
	mgr.Register(first)
	mgr.Register(second)

	val := 0.01
	src := []Measurement{{Name: "workbuddy.credits", Value: &val, Unit: "credits"}}
	mgr.Publish(context.Background(), Record{
		Provider: "workbuddy",
		Model:    "wb-model",
		Detail: Detail{
			Measurements: &src,
		},
	})
	// Mutate caller's slice and pointer immediately after Publish.
	src[0].Name = "caller.mutated"
	val = 777

	select {
	case <-first.delivered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for first consumer")
	}

	var gotSecond Record
	select {
	case gotSecond = <-second.delivered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for second consumer")
	}

	measurements := gotSecond.Detail.MeasurementSlice()
	if len(measurements) != 1 {
		t.Fatalf("second consumer measurements = %+v, want 1", measurements)
	}
	if measurements[0].Name != "workbuddy.credits" || measurements[0].Value == nil || *measurements[0].Value != 0.01 || measurements[0].Unit != "credits" {
		t.Fatalf("second consumer saw mutated measurement: %+v, want workbuddy.credits=0.01 credits", measurements[0])
	}
}
