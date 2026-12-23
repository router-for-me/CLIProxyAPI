package translator_test

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/pluginhost"
	codexresponses "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/codex/openai/responses"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

const issue9193PayloadBytes = 4 << 20

var (
	_ sdktranslator.OptionalRequestPluginHooks  = (*pluginhost.Host)(nil)
	_ sdktranslator.OptionalResponsePluginHooks = (*pluginhost.Host)(nil)
)

var (
	benchmarkIssue9193BytesSink  []byte
	benchmarkIssue9193ChunksSink [][]byte
)

type usageOnlyPluginFunc func(context.Context, pluginapi.UsageRecord)

func (f usageOnlyPluginFunc) HandleUsage(ctx context.Context, rec pluginapi.UsageRecord) {
	if f != nil {
		f(ctx, rec)
	}
}

type requestNormalizerPluginFunc func(context.Context, pluginapi.RequestTransformRequest) (pluginapi.PayloadResponse, error)

func (f requestNormalizerPluginFunc) NormalizeRequest(ctx context.Context, req pluginapi.RequestTransformRequest) (pluginapi.PayloadResponse, error) {
	return f(ctx, req)
}

type requestTranslatorPluginFunc func(context.Context, pluginapi.RequestTransformRequest) (pluginapi.PayloadResponse, error)

func (f requestTranslatorPluginFunc) TranslateRequest(ctx context.Context, req pluginapi.RequestTransformRequest) (pluginapi.PayloadResponse, error) {
	return f(ctx, req)
}

type responseNormalizerPluginFunc func(context.Context, pluginapi.ResponseTransformRequest) (pluginapi.PayloadResponse, error)

func (f responseNormalizerPluginFunc) NormalizeResponse(ctx context.Context, req pluginapi.ResponseTransformRequest) (pluginapi.PayloadResponse, error) {
	return f(ctx, req)
}

type responseTranslatorPluginFunc func(context.Context, pluginapi.ResponseTransformRequest) (pluginapi.PayloadResponse, error)

func (f responseTranslatorPluginFunc) TranslateResponse(ctx context.Context, req pluginapi.ResponseTransformRequest) (pluginapi.PayloadResponse, error) {
	return f(ctx, req)
}

type legacyPluginHooks struct {
	requestNormalized  bool
	requestTranslated  bool
	responseBefore     bool
	responseTranslated bool
	responseAfter      bool
}

func (h *legacyPluginHooks) NormalizeRequest(_ context.Context, _, _ sdktranslator.Format, _ string, body []byte, _ bool) []byte {
	h.requestNormalized = true
	return body
}

func (h *legacyPluginHooks) TranslateRequest(_ context.Context, _, _ sdktranslator.Format, _ string, body []byte, _ bool) ([]byte, bool) {
	h.requestTranslated = true
	return body, false
}

func (h *legacyPluginHooks) NormalizeResponseBefore(_ context.Context, _, _ sdktranslator.Format, _ string, _, _, body []byte, _ bool) []byte {
	h.responseBefore = true
	return body
}

func (h *legacyPluginHooks) TranslateResponse(_ context.Context, _, _ sdktranslator.Format, _ string, _, _, body []byte, _ bool) ([]byte, bool) {
	h.responseTranslated = true
	return body, false
}

func (h *legacyPluginHooks) NormalizeResponseAfter(_ context.Context, _, _ sdktranslator.Format, _ string, _, _, body []byte, _ bool) []byte {
	h.responseAfter = true
	return body
}

func makeNormalizedMultimodalResponsesPayload(imageBytes int) []byte {
	var builder strings.Builder
	builder.Grow(imageBytes + 256)
	builder.WriteString(`{"model":"gpt-5.4","stream":true,"store":false,"parallel_tool_calls":true,"include":["reasoning.encrypted_content"],"input":[{"type":"message","role":"user","content":[{"type":"input_image","image_url":"data:image/png;base64,`)
	builder.WriteString(strings.Repeat("A", imageBytes))
	builder.WriteString(`"}]}]}`)
	return []byte(builder.String())
}

func makeLargeResponsePayload(contentBytes int) []byte {
	var builder strings.Builder
	builder.Grow(contentBytes + 128)
	builder.WriteString(`{"id":"resp_1","output":[{"type":"message","content":[{"type":"output_text","text":"`)
	builder.WriteString(strings.Repeat("B", contentBytes))
	builder.WriteString(`"}]}]}`)
	return []byte(builder.String())
}

func newUsageOnlyPluginHost() *pluginhost.Host {
	host := pluginhost.New()
	host.RegisterPluginForTest("usage-only", pluginapi.Plugin{
		Metadata: pluginapi.Metadata{Name: "Usage Only"},
		Capabilities: pluginapi.Capabilities{
			UsagePlugin: usageOnlyPluginFunc(func(context.Context, pluginapi.UsageRecord) {}),
		},
	})
	return host
}

func newCodexResponsesTestRegistry() *sdktranslator.Registry {
	reg := sdktranslator.NewRegistry()
	reg.Register(
		sdktranslator.FormatOpenAIResponse,
		sdktranslator.FormatCodex,
		codexresponses.ConvertOpenAIResponsesRequestToCodex,
		sdktranslator.ResponseTransform{},
	)
	reg.RegisterRequestDoc(
		sdktranslator.FormatOpenAIResponse,
		sdktranslator.FormatCodex,
		codexresponses.ConvertOpenAIResponsesRequestToCodexDoc,
	)
	return reg
}

func TestTranslateRequestEnvelopeEmptyPluginHostAvoidsFullBodyAllocation(t *testing.T) {
	payload := makeNormalizedMultimodalResponsesPayload(issue9193PayloadBytes)
	env := sdktranslator.RequestEnvelope{
		Format: sdktranslator.FormatOpenAIResponse,
		Model:  "gpt-5.4",
		Stream: true,
		Body:   payload,
	}

	const maxAllowedBytes = 64 << 10

	regNil := newCodexResponsesTestRegistry()
	expected := regNil.TranslateRequestEnvelope(context.Background(), sdktranslator.FormatOpenAIResponse, sdktranslator.FormatCodex, env)

	for _, tc := range []struct {
		name string
		host *pluginhost.Host
	}{
		{name: "empty_plugin_host", host: pluginhost.New()},
		{name: "non_translator_plugin_host", host: newUsageOnlyPluginHost()},
	} {
		t.Run("native_transform_"+tc.name, func(t *testing.T) {
			reg := newCodexResponsesTestRegistry()
			reg.SetPluginHooks(tc.host)

			got := reg.TranslateRequestEnvelope(context.Background(), sdktranslator.FormatOpenAIResponse, sdktranslator.FormatCodex, env)
			if !bytes.Equal(got.Body, expected.Body) {
				t.Fatal("TranslateRequestEnvelope output diverged from nil hooks")
			}

			res := testing.Benchmark(func(b *testing.B) {
				b.ReportAllocs()
				for i := 0; i < b.N; i++ {
					out := reg.TranslateRequestEnvelope(context.Background(), sdktranslator.FormatOpenAIResponse, sdktranslator.FormatCodex, env)
					benchmarkIssue9193BytesSink = out.Body
				}
			})
			if res.AllocedBytesPerOp() > maxAllowedBytes {
				t.Fatalf("TranslateRequestEnvelope(%s) allocated %d B/op (%d allocs/op), want <= %d B/op",
					tc.name, res.AllocedBytesPerOp(), res.AllocsPerOp(), maxAllowedBytes)
			}
		})

		t.Run("fallback_route_"+tc.name, func(t *testing.T) {
			reg := sdktranslator.NewRegistry()
			reg.SetPluginHooks(tc.host)

			got := reg.TranslateRequestEnvelope(context.Background(), sdktranslator.FormatOpenAIResponse, sdktranslator.FormatCodex, env)
			if !bytes.Equal(got.Body, payload) {
				t.Fatal("fallback TranslateRequestEnvelope output diverged from payload")
			}

			res := testing.Benchmark(func(b *testing.B) {
				b.ReportAllocs()
				for i := 0; i < b.N; i++ {
					out := reg.TranslateRequestEnvelope(context.Background(), sdktranslator.FormatOpenAIResponse, sdktranslator.FormatCodex, env)
					benchmarkIssue9193BytesSink = out.Body
				}
			})
			if res.AllocedBytesPerOp() > maxAllowedBytes {
				t.Fatalf("fallback TranslateRequestEnvelope(%s) allocated %d B/op (%d allocs/op), want <= %d B/op",
					tc.name, res.AllocedBytesPerOp(), res.AllocsPerOp(), maxAllowedBytes)
			}
		})

		t.Run("normalize_request_"+tc.name, func(t *testing.T) {
			reg := sdktranslator.NewRegistry()
			reg.SetPluginHooks(tc.host)

			got := reg.NormalizeRequest(context.Background(), sdktranslator.FormatOpenAIResponse, sdktranslator.FormatCodex, "gpt-5.4", payload, true)
			if !bytes.Equal(got, payload) {
				t.Fatal("NormalizeRequest output diverged from payload")
			}

			res := testing.Benchmark(func(b *testing.B) {
				b.ReportAllocs()
				for i := 0; i < b.N; i++ {
					benchmarkIssue9193BytesSink = reg.NormalizeRequest(context.Background(), sdktranslator.FormatOpenAIResponse, sdktranslator.FormatCodex, "gpt-5.4", payload, true)
				}
			})
			if res.AllocedBytesPerOp() > maxAllowedBytes {
				t.Fatalf("NormalizeRequest(%s) allocated %d B/op (%d allocs/op), want <= %d B/op",
					tc.name, res.AllocedBytesPerOp(), res.AllocsPerOp(), maxAllowedBytes)
			}
		})
	}
}

func TestTranslateResponsesEmptyPluginHostAvoidsFullBodyAllocation(t *testing.T) {
	rawResp := makeLargeResponsePayload(issue9193PayloadBytes)
	const maxAllowedBytes = 64 << 10

	for _, tc := range []struct {
		name string
		host *pluginhost.Host
	}{
		{name: "empty_plugin_host", host: pluginhost.New()},
		{name: "non_translator_plugin_host", host: newUsageOnlyPluginHost()},
	} {
		t.Run("non_stream_"+tc.name, func(t *testing.T) {
			reg := sdktranslator.NewRegistry()
			reg.SetPluginHooks(tc.host)

			var param any
			got := reg.TranslateNonStream(context.Background(), sdktranslator.FormatCodex, sdktranslator.FormatOpenAIResponse, "gpt-5.4", nil, nil, rawResp, &param)
			if !bytes.Equal(got, rawResp) {
				t.Fatal("TranslateNonStream output diverged from raw response")
			}

			res := testing.Benchmark(func(b *testing.B) {
				b.ReportAllocs()
				for i := 0; i < b.N; i++ {
					var p any
					benchmarkIssue9193BytesSink = reg.TranslateNonStream(context.Background(), sdktranslator.FormatCodex, sdktranslator.FormatOpenAIResponse, "gpt-5.4", nil, nil, rawResp, &p)
				}
			})
			if res.AllocedBytesPerOp() > maxAllowedBytes {
				t.Fatalf("TranslateNonStream(%s) allocated %d B/op (%d allocs/op), want <= %d B/op",
					tc.name, res.AllocedBytesPerOp(), res.AllocsPerOp(), maxAllowedBytes)
			}
		})

		t.Run("stream_"+tc.name, func(t *testing.T) {
			reg := sdktranslator.NewRegistry()
			reg.SetPluginHooks(tc.host)

			var param any
			got := reg.TranslateStream(context.Background(), sdktranslator.FormatCodex, sdktranslator.FormatOpenAIResponse, "gpt-5.4", nil, nil, rawResp, &param)
			if len(got) != 1 || !bytes.Equal(got[0], rawResp) {
				t.Fatal("TranslateStream output diverged from raw response")
			}

			res := testing.Benchmark(func(b *testing.B) {
				b.ReportAllocs()
				for i := 0; i < b.N; i++ {
					var p any
					benchmarkIssue9193ChunksSink = reg.TranslateStream(context.Background(), sdktranslator.FormatCodex, sdktranslator.FormatOpenAIResponse, "gpt-5.4", nil, nil, rawResp, &p)
				}
			})
			if res.AllocedBytesPerOp() > maxAllowedBytes {
				t.Fatalf("TranslateStream(%s) allocated %d B/op (%d allocs/op), want <= %d B/op",
					tc.name, res.AllocedBytesPerOp(), res.AllocsPerOp(), maxAllowedBytes)
			}
		})
	}
}

func TestTranslatePipelinePreservesActivePluginHooks(t *testing.T) {
	t.Run("active_request_normalizer_and_translator", func(t *testing.T) {
		host := pluginhost.New()
		host.RegisterPluginForTest("req-hooks", pluginapi.Plugin{
			Metadata: pluginapi.Metadata{Name: "Req Hooks"},
			Capabilities: pluginapi.Capabilities{
				RequestNormalizer: requestNormalizerPluginFunc(func(_ context.Context, req pluginapi.RequestTransformRequest) (pluginapi.PayloadResponse, error) {
					return pluginapi.PayloadResponse{Body: append(bytes.Clone(req.Body), "|norm"...)}, nil
				}),
				RequestTranslator: requestTranslatorPluginFunc(func(_ context.Context, req pluginapi.RequestTransformRequest) (pluginapi.PayloadResponse, error) {
					return pluginapi.PayloadResponse{Body: append(bytes.Clone(req.Body), "|xlat"...)}, nil
				}),
			},
		})

		reg := sdktranslator.NewRegistry()
		reg.SetPluginHooks(host)

		out := reg.TranslateRequestEnvelope(context.Background(), sdktranslator.FormatOpenAIResponse, sdktranslator.FormatCodex, sdktranslator.RequestEnvelope{
			Format: sdktranslator.FormatOpenAIResponse,
			Model:  "gpt-5.4",
			Body:   []byte(`{"model":"gpt-5.4"}`),
		})
		if string(out.Body) != `{"model":"gpt-5.4"}|norm|xlat` {
			t.Fatalf("TranslateRequestEnvelope() = %q, want %q", out.Body, `{"model":"gpt-5.4"}|norm|xlat`)
		}

		normOut := reg.NormalizeRequest(context.Background(), sdktranslator.FormatOpenAIResponse, sdktranslator.FormatCodex, "gpt-5.4", []byte("raw"), false)
		if string(normOut) != "raw|norm" {
			t.Fatalf("NormalizeRequest() = %q, want %q", normOut, "raw|norm")
		}
	})

	t.Run("active_response_hooks_stream_and_non_stream", func(t *testing.T) {
		host := pluginhost.New()
		host.RegisterPluginForTest("resp-hooks", pluginapi.Plugin{
			Metadata: pluginapi.Metadata{Name: "Resp Hooks"},
			Capabilities: pluginapi.Capabilities{
				ResponseBeforeTranslator: responseNormalizerPluginFunc(func(_ context.Context, req pluginapi.ResponseTransformRequest) (pluginapi.PayloadResponse, error) {
					return pluginapi.PayloadResponse{Body: append(bytes.Clone(req.Body), "|before"...)}, nil
				}),
				ResponseTranslator: responseTranslatorPluginFunc(func(_ context.Context, req pluginapi.ResponseTransformRequest) (pluginapi.PayloadResponse, error) {
					return pluginapi.PayloadResponse{Body: append(bytes.Clone(req.Body), "|resp"...)}, nil
				}),
				ResponseAfterTranslator: responseNormalizerPluginFunc(func(_ context.Context, req pluginapi.ResponseTransformRequest) (pluginapi.PayloadResponse, error) {
					return pluginapi.PayloadResponse{Body: append(bytes.Clone(req.Body), "|after"...)}, nil
				}),
			},
		})

		reg := sdktranslator.NewRegistry()
		reg.SetPluginHooks(host)

		var p1 any
		nonStream := reg.TranslateNonStream(context.Background(), sdktranslator.FormatCodex, sdktranslator.FormatOpenAIResponse, "gpt-5.4", nil, nil, []byte("chunk"), &p1)
		if string(nonStream) != "chunk|before|resp|after" {
			t.Fatalf("TranslateNonStream() = %q, want %q", nonStream, "chunk|before|resp|after")
		}

		var p2 any
		stream := reg.TranslateStream(context.Background(), sdktranslator.FormatCodex, sdktranslator.FormatOpenAIResponse, "gpt-5.4", nil, nil, []byte("chunk"), &p2)
		if len(stream) != 1 || string(stream[0]) != "chunk|before|resp|after" {
			t.Fatalf(`TranslateStream() = %q, want ["chunk|before|resp|after"]`, stream)
		}
	})

	t.Run("partial_request_and_response_capabilities_run_independently", func(t *testing.T) {
		normOnlyHost := pluginhost.New()
		normOnlyHost.RegisterPluginForTest("norm-only", pluginapi.Plugin{
			Metadata: pluginapi.Metadata{Name: "Norm Only"},
			Capabilities: pluginapi.Capabilities{
				RequestNormalizer: requestNormalizerPluginFunc(func(_ context.Context, req pluginapi.RequestTransformRequest) (pluginapi.PayloadResponse, error) {
					return pluginapi.PayloadResponse{Body: append(bytes.Clone(req.Body), "|norm-only"...)}, nil
				}),
			},
		})
		regNormOnly := sdktranslator.NewRegistry()
		regNormOnly.SetPluginHooks(normOnlyHost)
		outNormOnly := regNormOnly.TranslateRequestEnvelope(context.Background(), sdktranslator.FormatOpenAIResponse, sdktranslator.FormatCodex, sdktranslator.RequestEnvelope{
			Format: sdktranslator.FormatOpenAIResponse,
			Model:  "gpt-5.4",
			Body:   []byte(`{"model":"gpt-5.4"}`),
		})
		if string(outNormOnly.Body) != `{"model":"gpt-5.4"}|norm-only` {
			t.Fatalf("norm-only fallback = %q, want %q", outNormOnly.Body, `{"model":"gpt-5.4"}|norm-only`)
		}

		xlatOnlyHost := pluginhost.New()
		xlatOnlyHost.RegisterPluginForTest("xlat-only", pluginapi.Plugin{
			Metadata: pluginapi.Metadata{Name: "Xlat Only"},
			Capabilities: pluginapi.Capabilities{
				RequestTranslator: requestTranslatorPluginFunc(func(_ context.Context, req pluginapi.RequestTransformRequest) (pluginapi.PayloadResponse, error) {
					return pluginapi.PayloadResponse{Body: append(bytes.Clone(req.Body), "|xlat-only"...)}, nil
				}),
				ResponseAfterTranslator: responseNormalizerPluginFunc(func(_ context.Context, req pluginapi.ResponseTransformRequest) (pluginapi.PayloadResponse, error) {
					return pluginapi.PayloadResponse{Body: append(bytes.Clone(req.Body), "|after-only"...)}, nil
				}),
			},
		})
		regXlatOnly := sdktranslator.NewRegistry()
		regXlatOnly.SetPluginHooks(xlatOnlyHost)
		outXlatOnly := regXlatOnly.TranslateRequestEnvelope(context.Background(), sdktranslator.FormatOpenAIResponse, sdktranslator.FormatCodex, sdktranslator.RequestEnvelope{
			Format: sdktranslator.FormatOpenAIResponse,
			Model:  "gpt-5.4",
			Body:   []byte(`{"model":"gpt-5.4"}`),
		})
		if string(outXlatOnly.Body) != `{"model":"gpt-5.4"}|xlat-only` {
			t.Fatalf("xlat-only fallback = %q, want %q", outXlatOnly.Body, `{"model":"gpt-5.4"}|xlat-only`)
		}
		var p any
		respAfterOnly := regXlatOnly.TranslateNonStream(context.Background(), sdktranslator.FormatCodex, sdktranslator.FormatOpenAIResponse, "gpt-5.4", nil, nil, []byte("chunk"), &p)
		if string(respAfterOnly) != "chunk|after-only" {
			t.Fatalf("after-only TranslateNonStream = %q, want %q", respAfterOnly, "chunk|after-only")
		}
	})

	t.Run("typed_nil_plugin_host_is_safe_and_inactive", func(t *testing.T) {
		var nilHost *pluginhost.Host
		reg := sdktranslator.NewRegistry()
		reg.SetPluginHooks(nilHost)

		payload := []byte(`{"model":"gpt-5.4"}`)
		gotReq := reg.TranslateRequestEnvelope(context.Background(), sdktranslator.FormatOpenAIResponse, sdktranslator.FormatCodex, sdktranslator.RequestEnvelope{
			Format: sdktranslator.FormatOpenAIResponse,
			Model:  "gpt-5.4",
			Body:   payload,
		})
		if !bytes.Equal(gotReq.Body, payload) {
			t.Fatalf("typed-nil host TranslateRequestEnvelope = %q, want %q", gotReq.Body, payload)
		}
		var p any
		gotResp := reg.TranslateNonStream(context.Background(), sdktranslator.FormatCodex, sdktranslator.FormatOpenAIResponse, "gpt-5.4", nil, nil, payload, &p)
		if !bytes.Equal(gotResp, payload) {
			t.Fatalf("typed-nil host TranslateNonStream = %q, want %q", gotResp, payload)
		}
	})

	t.Run("legacy_plugin_hooks_without_optional_interfaces_remain_invoked", func(t *testing.T) {
		hooks := &legacyPluginHooks{}
		reg := sdktranslator.NewRegistry()
		reg.SetPluginHooks(hooks)

		_ = reg.TranslateRequestEnvelope(context.Background(), sdktranslator.FormatOpenAIResponse, sdktranslator.FormatCodex, sdktranslator.RequestEnvelope{
			Format: sdktranslator.FormatOpenAIResponse,
			Model:  "gpt-5.4",
			Body:   []byte(`{"model":"gpt-5.4"}`),
		})
		var p any
		_ = reg.TranslateNonStream(context.Background(), sdktranslator.FormatCodex, sdktranslator.FormatOpenAIResponse, "gpt-5.4", nil, nil, []byte("resp"), &p)

		if !hooks.requestNormalized || !hooks.requestTranslated || !hooks.responseBefore || !hooks.responseTranslated || !hooks.responseAfter {
			t.Fatalf("expected all legacy hook methods to be called, got %+v", hooks)
		}
	})

	t.Run("fused_plugin_falls_back_to_zero_copy_fast_path", func(t *testing.T) {
		host := pluginhost.New()
		host.RegisterPluginForTest("panicking-norm", pluginapi.Plugin{
			Metadata: pluginapi.Metadata{Name: "Panicking Norm"},
			Capabilities: pluginapi.Capabilities{
				RequestNormalizer: requestNormalizerPluginFunc(func(context.Context, pluginapi.RequestTransformRequest) (pluginapi.PayloadResponse, error) {
					panic("boom")
				}),
				ResponseBeforeTranslator: responseNormalizerPluginFunc(func(context.Context, pluginapi.ResponseTransformRequest) (pluginapi.PayloadResponse, error) {
					panic("boom")
				}),
			},
		})

		reg := sdktranslator.NewRegistry()
		reg.SetPluginHooks(host)

		// First call triggers panic recovery and fuses the plugin.
		_ = reg.NormalizeRequest(context.Background(), sdktranslator.FormatOpenAIResponse, sdktranslator.FormatCodex, "gpt-5.4", []byte("small"), false)
		var p any
		_ = reg.TranslateNonStream(context.Background(), sdktranslator.FormatCodex, sdktranslator.FormatOpenAIResponse, "gpt-5.4", nil, nil, []byte("small"), &p)

		payload := makeNormalizedMultimodalResponsesPayload(issue9193PayloadBytes)
		const maxAllowedBytes = 64 << 10
		resReq := testing.Benchmark(func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				benchmarkIssue9193BytesSink = reg.NormalizeRequest(context.Background(), sdktranslator.FormatOpenAIResponse, sdktranslator.FormatCodex, "gpt-5.4", payload, true)
			}
		})
		if resReq.AllocedBytesPerOp() > maxAllowedBytes {
			t.Fatalf("NormalizeRequest after fuse allocated %d B/op, want <= %d B/op", resReq.AllocedBytesPerOp(), maxAllowedBytes)
		}

		resResp := testing.Benchmark(func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				var lp any
				benchmarkIssue9193BytesSink = reg.TranslateNonStream(context.Background(), sdktranslator.FormatCodex, sdktranslator.FormatOpenAIResponse, "gpt-5.4", nil, nil, payload, &lp)
			}
		})
		if resResp.AllocedBytesPerOp() > maxAllowedBytes {
			t.Fatalf("TranslateNonStream after fuse allocated %d B/op, want <= %d B/op", resResp.AllocedBytesPerOp(), maxAllowedBytes)
		}
	})
}

func BenchmarkIssue9193TranslateRequestEnvelope(b *testing.B) {
	payload := makeNormalizedMultimodalResponsesPayload(issue9193PayloadBytes)
	env := sdktranslator.RequestEnvelope{
		Format: sdktranslator.FormatOpenAIResponse,
		Model:  "gpt-5.4",
		Stream: true,
		Body:   payload,
	}

	cases := []struct {
		name  string
		hooks sdktranslator.PluginHooks
	}{
		{name: "nil", hooks: nil},
		{name: "empty_host", hooks: pluginhost.New()},
		{name: "usage_only_host", hooks: newUsageOnlyPluginHost()},
	}

	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			reg := newCodexResponsesTestRegistry()
			reg.SetPluginHooks(tc.hooks)
			b.ReportAllocs()
			b.SetBytes(int64(len(payload)))
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				out := reg.TranslateRequestEnvelope(context.Background(), sdktranslator.FormatOpenAIResponse, sdktranslator.FormatCodex, env)
				benchmarkIssue9193BytesSink = out.Body
			}
		})
	}
}

func BenchmarkIssue9193TranslateRequestEnvelopeFallback(b *testing.B) {
	payload := makeNormalizedMultimodalResponsesPayload(issue9193PayloadBytes)
	env := sdktranslator.RequestEnvelope{
		Format: sdktranslator.FormatOpenAIResponse,
		Model:  "gpt-5.4",
		Stream: true,
		Body:   payload,
	}

	cases := []struct {
		name  string
		hooks sdktranslator.PluginHooks
	}{
		{name: "nil", hooks: nil},
		{name: "empty_host", hooks: pluginhost.New()},
	}

	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			reg := sdktranslator.NewRegistry()
			reg.SetPluginHooks(tc.hooks)
			b.ReportAllocs()
			b.SetBytes(int64(len(payload)))
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				out := reg.TranslateRequestEnvelope(context.Background(), sdktranslator.FormatOpenAIResponse, sdktranslator.FormatCodex, env)
				benchmarkIssue9193BytesSink = out.Body
			}
		})
	}
}

func BenchmarkIssue9193NormalizeRequest(b *testing.B) {
	payload := makeNormalizedMultimodalResponsesPayload(issue9193PayloadBytes)

	cases := []struct {
		name  string
		hooks sdktranslator.PluginHooks
	}{
		{name: "nil", hooks: nil},
		{name: "empty_host", hooks: pluginhost.New()},
	}

	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			reg := sdktranslator.NewRegistry()
			reg.SetPluginHooks(tc.hooks)
			b.ReportAllocs()
			b.SetBytes(int64(len(payload)))
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				benchmarkIssue9193BytesSink = reg.NormalizeRequest(context.Background(), sdktranslator.FormatOpenAIResponse, sdktranslator.FormatCodex, "gpt-5.4", payload, true)
			}
		})
	}
}

func BenchmarkIssue9193TranslateNonStream(b *testing.B) {
	rawResp := makeLargeResponsePayload(issue9193PayloadBytes)

	cases := []struct {
		name  string
		hooks sdktranslator.PluginHooks
	}{
		{name: "nil", hooks: nil},
		{name: "empty_host", hooks: pluginhost.New()},
		{name: "usage_only_host", hooks: newUsageOnlyPluginHost()},
	}

	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			reg := sdktranslator.NewRegistry()
			reg.SetPluginHooks(tc.hooks)
			b.ReportAllocs()
			b.SetBytes(int64(len(rawResp)))
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				var p any
				benchmarkIssue9193BytesSink = reg.TranslateNonStream(context.Background(), sdktranslator.FormatCodex, sdktranslator.FormatOpenAIResponse, "gpt-5.4", nil, nil, rawResp, &p)
			}
		})
	}
}

func BenchmarkIssue9193TranslateStream(b *testing.B) {
	rawResp := makeLargeResponsePayload(issue9193PayloadBytes)

	cases := []struct {
		name  string
		hooks sdktranslator.PluginHooks
	}{
		{name: "nil", hooks: nil},
		{name: "empty_host", hooks: pluginhost.New()},
		{name: "usage_only_host", hooks: newUsageOnlyPluginHost()},
	}

	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			reg := sdktranslator.NewRegistry()
			reg.SetPluginHooks(tc.hooks)
			b.ReportAllocs()
			b.SetBytes(int64(len(rawResp)))
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				var p any
				benchmarkIssue9193ChunksSink = reg.TranslateStream(context.Background(), sdktranslator.FormatCodex, sdktranslator.FormatOpenAIResponse, "gpt-5.4", nil, nil, rawResp, &p)
			}
		})
	}
}
