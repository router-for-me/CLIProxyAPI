package translator

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
)

type fakePluginHooks struct {
	calls                 []string
	requestTranslateBody  []byte
	requestTranslateOK    bool
	responseTranslateBody []byte
	responseTranslateOK   bool
	normalizeRequest      func([]byte) []byte
	normalizeBefore       func([]byte) []byte
	normalizeAfter        func([]byte) []byte
}

func (h *fakePluginHooks) NormalizeRequest(ctx context.Context, from, to Format, model string, body []byte, stream bool) []byte {
	h.calls = append(h.calls, "normalize-request")
	if h.normalizeRequest != nil {
		return h.normalizeRequest(body)
	}
	return body
}

func (h *fakePluginHooks) TranslateRequest(ctx context.Context, from, to Format, model string, body []byte, stream bool) ([]byte, bool) {
	h.calls = append(h.calls, "translate-request")
	return h.requestTranslateBody, h.requestTranslateOK
}

func (h *fakePluginHooks) NormalizeResponseBefore(ctx context.Context, from, to Format, model string, originalRequestRawJSON, requestRawJSON, body []byte, stream bool) []byte {
	h.calls = append(h.calls, "normalize-response-before")
	if h.normalizeBefore != nil {
		return h.normalizeBefore(body)
	}
	return body
}

func (h *fakePluginHooks) TranslateResponse(ctx context.Context, from, to Format, model string, originalRequestRawJSON, requestRawJSON, body []byte, stream bool) ([]byte, bool) {
	h.calls = append(h.calls, "translate-response")
	return h.responseTranslateBody, h.responseTranslateOK
}

func (h *fakePluginHooks) NormalizeResponseAfter(ctx context.Context, from, to Format, model string, originalRequestRawJSON, requestRawJSON, body []byte, stream bool) []byte {
	h.calls = append(h.calls, "normalize-response-after")
	if h.normalizeAfter != nil {
		return h.normalizeAfter(body)
	}
	return body
}

func hasCall(calls []string, want string) bool {
	for _, call := range calls {
		if call == want {
			return true
		}
	}
	return false
}

func TestPrivateRegistryUsesLiveDefaultHooks(t *testing.T) {
	local := NewRegistryWithDefaultPluginHooks()
	const from, to Format = "local-client", "local-upstream"
	local.Register(from, to, func(_ string, _ []byte, _ bool) ([]byte, error) { return []byte(`{"native":true}`), nil }, ResponseTransform{})
	if Default().HasRequestTransformer(from, to) {
		t.Fatal("private registration reached default registry")
	}
	previous := Default().hooks
	t.Cleanup(func() { SetPluginHooks(previous) })
	for _, label := range []string{"first", "reloaded"} {
		hooks := &fakePluginHooks{normalizeRequest: func(body []byte) []byte {
			if !ojson.GetBytesNoCopy(body, "native").Bool() {
				t.Fatal("hook ran before native translation")
			}
			return []byte(label)
		}, requestTranslateBody: []byte("plugin fallback"), requestTranslateOK: true}
		SetPluginHooks(hooks)
		if !local.HasPluginHooks() || string(local.TranslateRequest(from, to, "m", nil, false)) != label || hasCall(hooks.calls, "translate-request") {
			t.Fatal("private route did not use current normalizer after native translation")
		}
		hooks.normalizeRequest = nil
		if string(TranslateRequest(from, to, "m", []byte("{}"), false)) != "plugin fallback" {
			t.Fatal("private route displaced default plugin translator")
		}
	}
	SetPluginHooks(nil)
	if local.HasPluginHooks() || !ojson.GetBytesNoCopy(local.TranslateRequest(from, to, "m", nil, false), "native").Bool() {
		t.Fatal("unloading hooks affected the private route")
	}
}

func TestHasPluginHooks(t *testing.T) {
	registry := NewRegistry()
	if registry.HasPluginHooks() {
		t.Fatal("new registry unexpectedly reports plugin hooks")
	}
	registry.SetPluginHooks(&fakePluginHooks{})
	if !registry.HasPluginHooks() {
		t.Fatal("registry did not report installed plugin hooks")
	}
	registry.SetPluginHooks(nil)
	if registry.HasPluginHooks() {
		t.Fatal("registry still reports cleared plugin hooks")
	}
}

func TestTranslateRequest_FallbackNormalizesModel(t *testing.T) {
	r := NewRegistry()

	tests := []struct {
		name          string
		model         string
		payload       string
		wantModel     string
		wantUnchanged bool
	}{
		{
			name:      "prefixed model is rewritten",
			model:     "gpt-5-mini",
			payload:   `{"model":"copilot/gpt-5-mini","input":"ping"}`,
			wantModel: "gpt-5-mini",
		},
		{
			name:          "matching model is left unchanged",
			model:         "gpt-5-mini",
			payload:       `{"model":"gpt-5-mini","input":"ping"}`,
			wantModel:     "gpt-5-mini",
			wantUnchanged: true,
		},
		{
			name:          "empty model leaves payload unchanged",
			model:         "",
			payload:       `{"model":"copilot/gpt-5-mini","input":"ping"}`,
			wantModel:     "copilot/gpt-5-mini",
			wantUnchanged: true,
		},
		{
			name:      "deeply prefixed model is rewritten",
			model:     "gpt-5.3-codex",
			payload:   `{"model":"team/gpt-5.3-codex","stream":true}`,
			wantModel: "gpt-5.3-codex",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			input := []byte(tt.payload)
			got := r.TranslateRequest(Format("a"), Format("b"), tt.model, input, false)

			gotModel := ojson.GetBytesNoCopy(got, "model").String()
			if gotModel != tt.wantModel {
				t.Errorf("model = %q, want %q", gotModel, tt.wantModel)
			}

			if tt.wantUnchanged && string(got) != tt.payload {
				t.Errorf("payload was modified when it should not have been:\ngot:  %s\nwant: %s", got, tt.payload)
			}

			// Verify other fields are preserved.
			for _, key := range []string{"input", "stream"} {
				orig := ojson.Get(tt.payload, key)
				if !orig.Exists() {
					continue
				}
				after := ojson.GetBytesNoCopy(got, key)
				if orig.Raw != after.Raw {
					t.Errorf("field %q changed: got %s, want %s", key, after.Raw, orig.Raw)
				}
			}
		})
	}
}

func TestTranslateRequest_RegisteredTransformTakesPrecedence(t *testing.T) {
	r := NewRegistry()
	from := Format("openai-response")
	to := Format("openai-response")

	r.Register(from, to, func(model string, rawJSON []byte, stream bool) ([]byte, error) {
		return []byte(`{"model":"from-transform"}`), nil
	}, ResponseTransform{})

	input := []byte(`{"model":"copilot/gpt-5-mini","input":"ping"}`)
	got := r.TranslateRequest(from, to, "gpt-5-mini", input, false)

	gotModel := ojson.GetBytesNoCopy(got, "model").String()
	if gotModel != "from-transform" {
		t.Errorf("expected registered transform to take precedence, got model = %q", gotModel)
	}
}

func TestHasRequestTransformer(t *testing.T) {
	r := NewRegistry()
	from := Format("from")
	to := Format("to")

	if r.HasRequestTransformer(from, to) {
		t.Fatal("request transformer exists before registration")
	}

	r.Register(from, to, func(model string, rawJSON []byte, stream bool) ([]byte, error) {
		return rawJSON, nil
	}, ResponseTransform{})

	if !r.HasRequestTransformer(from, to) {
		t.Fatal("request transformer is missing after registration")
	}
}

func TestHasResponseTransformerIgnoresEmptyRegistration(t *testing.T) {
	r := NewRegistry()
	from := Format("from")
	to := Format("to")

	r.Register(from, to, func(model string, rawJSON []byte, stream bool) ([]byte, error) {
		return rawJSON, nil
	}, ResponseTransform{})

	if r.HasResponseTransformer(from, to) {
		t.Fatal("empty response transform was reported as a response transformer")
	}
	if r.HasStreamResponseTransformer(from, to) {
		t.Fatal("empty response transform was reported as a stream response transformer")
	}
	if r.HasNonStreamResponseTransformer(from, to) {
		t.Fatal("empty response transform was reported as a non-stream response transformer")
	}
}

func TestHasResponseTransformerChecksConcreteResponseKinds(t *testing.T) {
	ctx := context.Background()
	r := NewRegistry()
	from := Format("from")
	streamOnlyTo := Format("stream-to")
	nonStreamOnlyTo := Format("non-stream-to")

	r.Register(from, streamOnlyTo, nil, ResponseTransform{
		Stream: func(ctx context.Context, model string, originalRequestRawJSON, requestRawJSON, rawJSON []byte, param *any) [][]byte {
			return [][]byte{rawJSON}
		},
	})
	r.Register(from, nonStreamOnlyTo, nil, ResponseTransform{
		NonStream: func(ctx context.Context, model string, originalRequestRawJSON, requestRawJSON, rawJSON []byte, param *any) []byte {
			return rawJSON
		},
	})

	if !r.HasResponseTransformer(from, streamOnlyTo) {
		t.Fatal("stream response transform was not reported as a response transformer")
	}
	if !r.HasStreamResponseTransformer(from, streamOnlyTo) {
		t.Fatal("stream response transform was not reported as a stream response transformer")
	}
	if r.HasNonStreamResponseTransformer(from, streamOnlyTo) {
		t.Fatal("stream-only transform was reported as a non-stream response transformer")
	}

	if !r.HasResponseTransformer(from, nonStreamOnlyTo) {
		t.Fatal("non-stream response transform was not reported as a response transformer")
	}
	if r.HasStreamResponseTransformer(from, nonStreamOnlyTo) {
		t.Fatal("non-stream-only transform was reported as a stream response transformer")
	}
	if !r.HasNonStreamResponseTransformer(from, nonStreamOnlyTo) {
		t.Fatal("non-stream response transform was not reported as a non-stream response transformer")
	}

	got := r.TranslateStream(ctx, streamOnlyTo, from, "model", nil, nil, []byte(`data: {"ok":true}`), nil)
	if len(got) != 1 || string(got[0]) != `data: {"ok":true}` {
		t.Fatalf("stream transform output = %q", got)
	}
}

func TestTranslateRequest_PluginTranslatorOnlyWhenNativeMissing(t *testing.T) {
	from := Format("from")
	to := Format("to")

	missingNative := NewRegistry()
	missingHooks := &fakePluginHooks{
		requestTranslateBody: []byte(`{"model":"plugin-request"}`),
		requestTranslateOK:   true,
	}
	missingNative.SetPluginHooks(missingHooks)

	gotMissing := missingNative.TranslateRequest(from, to, "resolved", []byte(`{"model":"prefixed/resolved"}`), false)
	if ojson.GetBytesNoCopy(gotMissing, "model").String() != "plugin-request" {
		t.Fatalf("plugin request translator was not used, got %s", gotMissing)
	}
	if !hasCall(missingHooks.calls, "translate-request") {
		t.Fatal("plugin request translator was not called when native transformer was missing")
	}

	withNative := NewRegistry()
	nativeHooks := &fakePluginHooks{
		requestTranslateBody: []byte(`{"model":"plugin-request"}`),
		requestTranslateOK:   true,
	}
	withNative.SetPluginHooks(nativeHooks)
	withNative.Register(from, to, func(model string, rawJSON []byte, stream bool) ([]byte, error) {
		return []byte(`{"model":"native-request"}`), nil
	}, ResponseTransform{})

	gotNative := withNative.TranslateRequest(from, to, "resolved", []byte(`{"model":"prefixed/resolved"}`), false)
	if ojson.GetBytesNoCopy(gotNative, "model").String() != "native-request" {
		t.Fatalf("native request transformer was not preserved, got %s", gotNative)
	}
	if hasCall(nativeHooks.calls, "translate-request") {
		t.Fatal("plugin request translator was called despite native transformer")
	}
}

func TestTranslateNonStream_PluginTranslatorOnlyWhenNativeMissing(t *testing.T) {
	ctx := context.Background()
	from := Format("client")
	to := Format("upstream")

	missingNative := NewRegistry()
	missingHooks := &fakePluginHooks{
		responseTranslateBody: []byte(`{"output":"plugin-response"}`),
		responseTranslateOK:   true,
	}
	missingNative.SetPluginHooks(missingHooks)

	gotMissing := missingNative.TranslateNonStream(ctx, from, to, "model", nil, nil, []byte(`{"output":"raw"}`), nil)
	if ojson.GetBytesNoCopy(gotMissing, "output").String() != "plugin-response" {
		t.Fatalf("plugin response translator was not used, got %s", gotMissing)
	}
	if !hasCall(missingHooks.calls, "translate-response") {
		t.Fatal("plugin response translator was not called when native transformer was missing")
	}

	withNative := NewRegistry()
	nativeHooks := &fakePluginHooks{
		responseTranslateBody: []byte(`{"output":"plugin-response"}`),
		responseTranslateOK:   true,
	}
	withNative.SetPluginHooks(nativeHooks)
	withNative.Register(to, from, nil, ResponseTransform{
		NonStream: func(ctx context.Context, model string, originalRequestRawJSON, requestRawJSON, rawJSON []byte, param *any) []byte {
			return []byte(`{"output":"native-response"}`)
		},
	})

	gotNative := withNative.TranslateNonStream(ctx, from, to, "model", nil, nil, []byte(`{"output":"raw"}`), nil)
	if ojson.GetBytesNoCopy(gotNative, "output").String() != "native-response" {
		t.Fatalf("native response transformer was not preserved, got %s", gotNative)
	}
	if hasCall(nativeHooks.calls, "translate-response") {
		t.Fatal("plugin response translator was called despite native transformer")
	}
}

func TestTranslateStream_NativeEmptyOutputSuppressesRawFallback(t *testing.T) {
	ctx := context.Background()
	from := Format("client")
	to := Format("upstream")

	r := NewRegistry()
	r.Register(to, from, nil, ResponseTransform{
		Stream: func(ctx context.Context, model string, originalRequestRawJSON, requestRawJSON, rawJSON []byte, param *any) [][]byte {
			return nil
		},
	})

	got := r.TranslateStream(ctx, from, to, "model", nil, nil, []byte(`data: {"raw":true}`), nil)
	if len(got) != 0 {
		t.Fatalf("native stream transformer returned empty output, got raw fallback %q", got)
	}
}

func TestTranslateStream_PluginTranslatorUsedWhenNativeStreamMissing(t *testing.T) {
	ctx := context.Background()
	from := Format("client")
	to := Format("upstream")

	r := NewRegistry()
	hooks := &fakePluginHooks{
		responseTranslateBody: []byte(`data: {"plugin":true}`),
		responseTranslateOK:   true,
	}
	r.SetPluginHooks(hooks)
	r.Register(to, from, nil, ResponseTransform{
		NonStream: func(ctx context.Context, model string, originalRequestRawJSON, requestRawJSON, rawJSON []byte, param *any) []byte {
			return []byte(`{"native-non-stream":true}`)
		},
	})

	got := r.TranslateStream(ctx, from, to, "model", nil, nil, []byte(`data: {"raw":true}`), nil)
	if len(got) != 1 || string(got[0]) != `data: {"plugin":true}` {
		t.Fatalf("plugin stream translator was not used, got %q", got)
	}
	if !hasCall(hooks.calls, "translate-response") {
		t.Fatal("plugin response translator was not called when native stream transformer was missing")
	}
}

func TestRequestEnvelopePreservesRegisteredTransformDispatch(t *testing.T) {
	r := NewRegistry()
	from := FormatOpenAIResponse
	to := FormatAntigravity
	modelInfo := &registry.ModelInfo{ID: "home-model"}

	r.RegisterRequestEnvelope(from, to, func(_ context.Context, req RequestEnvelope) RequestEnvelope {
		if req.ModelInfo == nil {
			req.Body = []byte(`{"source":"native"}`)
		} else {
			req.Body = []byte(`{"source":"model-info"}`)
		}
		return req
	})

	withoutMetadata := r.TranslateRequest(from, to, "home-model", []byte(`{"input":"hello"}`), false)
	if ojson.GetBytesNoCopy(withoutMetadata, "source").String() != "native" {
		t.Fatalf("without metadata used unexpected transform: %s", withoutMetadata)
	}
	withMetadata, err := NewPipeline(r).TranslateRequest(context.Background(), from, to, RequestEnvelope{
		Format: from, Model: "home-model", Body: []byte(`{"input":"hello"}`), ModelInfo: modelInfo,
	})
	if err != nil {
		t.Fatalf("pipeline translation failed: %v", err)
	}
	if ojson.GetBytesNoCopy(withMetadata.Body, "source").String() != "model-info" {
		t.Fatalf("envelope metadata was not used: %s", withMetadata.Body)
	}
	if withMetadata.ModelInfo != modelInfo {
		t.Fatal("pipeline did not preserve request-scoped model info")
	}

	// A custom registration replaces the envelope-aware native route.
	r.Register(from, to, func(string, []byte, bool) ([]byte, error) {
		return []byte(`{"source":"custom"}`), nil
	}, ResponseTransform{})
	for _, payload := range [][]byte{
		[]byte(`{"input":"hello"}`),
		[]byte(`{"input":"weather","tools":[{"type":"web_search"}]}`),
	} {
		customWithMetadata := r.TranslateRequestEnvelope(context.Background(), from, to, RequestEnvelope{
			Format: from, Model: "home-model", Body: payload, ModelInfo: modelInfo,
		})
		if ojson.GetBytesNoCopy(customWithMetadata.Body, "source").String() != "custom" {
			t.Fatalf("request metadata bypassed custom transform for %s: %s", payload, customWithMetadata.Body)
		}
	}
}

func TestPluginNormalizersChainAfterNative(t *testing.T) {
	ctx := context.Background()
	r := NewRegistry()
	from := Format("client")
	to := Format("upstream")
	hooks := &fakePluginHooks{
		normalizeRequest: func(body []byte) []byte {
			if string(body) != `{"stage":"native-request"}` {
				t.Fatalf("request normalizer saw %s", body)
			}
			return []byte(`{"stage":"normalized-request"}`)
		},
		normalizeBefore: func(body []byte) []byte {
			if string(body) != `{"stage":"raw-response"}` {
				t.Fatalf("response before normalizer saw %s", body)
			}
			return []byte(`{"stage":"before-response"}`)
		},
		normalizeAfter: func(body []byte) []byte {
			if string(body) != `{"stage":"native-response"}` {
				t.Fatalf("response after normalizer saw %s", body)
			}
			return []byte(`{"stage":"after-response"}`)
		},
	}
	r.SetPluginHooks(hooks)
	r.Register(from, to, func(model string, rawJSON []byte, stream bool) ([]byte, error) {
		return []byte(`{"stage":"native-request"}`), nil
	}, ResponseTransform{})
	r.Register(to, from, nil, ResponseTransform{
		NonStream: func(ctx context.Context, model string, originalRequestRawJSON, requestRawJSON, rawJSON []byte, param *any) []byte {
			if string(rawJSON) != `{"stage":"before-response"}` {
				t.Fatalf("native response transformer saw %s", rawJSON)
			}
			return []byte(`{"stage":"native-response"}`)
		},
	})

	gotRequest := r.TranslateRequest(from, to, "model", []byte(`{"stage":"raw-request"}`), false)
	if string(gotRequest) != `{"stage":"normalized-request"}` {
		t.Fatalf("request normalizer did not run after native transformer, got %s", gotRequest)
	}

	gotResponse := r.TranslateNonStream(ctx, from, to, "model", nil, nil, []byte(`{"stage":"raw-response"}`), nil)
	if string(gotResponse) != `{"stage":"after-response"}` {
		t.Fatalf("response normalizers did not wrap native transformer, got %s", gotResponse)
	}
	if hasCall(hooks.calls, "translate-request") || hasCall(hooks.calls, "translate-response") {
		t.Fatalf("plugin translators should not run when native transformers exist, calls=%v", hooks.calls)
	}
}

func TestUnregisterRestoresFormatPair(t *testing.T) {
	from := Format("unregister-default-from")
	to := Format("unregister-default-to")
	other := Format("unregister-default-other")
	if HasRequestTransformer(from, to) || HasRequestTransformer(from, other) {
		t.Fatal("test formats are already registered")
	}
	identity := func(_ string, rawJSON []byte, _ bool) ([]byte, error) {
		return append([]byte(nil), rawJSON...), nil
	}
	Register(from, to, identity, ResponseTransform{
		NonStream: func(context.Context, string, []byte, []byte, []byte, *any) []byte {
			return []byte(`{"removed":true}`)
		},
	})
	Register(from, other, identity, ResponseTransform{})
	t.Cleanup(func() {
		Unregister(from, to)
		Unregister(from, other)
	})

	if !HasRequestTransformer(from, to) || !HasNonStreamResponseTransformer(from, to) || !HasRequestTransformer(from, other) {
		t.Fatal("register did not store transforms")
	}
	Unregister(from, to)
	if HasRequestTransformer(from, to) || HasNonStreamResponseTransformer(from, to) || HasResponseTransformer(from, to) {
		t.Fatal("unregister left transforms behind")
	}
	if !HasRequestTransformer(from, other) {
		t.Fatal("unregister removed a different format pair")
	}
}

type patchRegistryError struct{ err error }

func (s *patchRegistryError) ToolInputError() error { return s.err }

func TestApplyPatchRegistryNilAndRetainedFailure(t *testing.T) {
	for _, native := range []bool{false, true} {
		r := NewRegistry()
		r.SetPluginHooks(&fakePluginHooks{normalizeAfter: func([]byte) []byte { return []byte(`{"success":true}`) }})
		if native {
			r.Register(FormatOpenAI, FormatOpenAIResponse, nil, ResponseTransform{
				Stream: func(_ context.Context, _ string, _, _, _ []byte, param *any) [][]byte {
					*param = &patchRegistryError{errors.New("invalid")}
					return nil
				},
				NonStream: func(_ context.Context, _ string, _, _, _ []byte, param *any) []byte {
					*param = &patchRegistryError{errors.New("invalid")}
					return nil
				},
			})
		}
		var param any = &patchRegistryError{errors.New("invalid")}
		if got := r.TranslateStream(context.Background(), FormatOpenAIResponse, FormatOpenAI, "m", nil, nil, []byte(`{"RAW_SECRET":true}`), &param); got != nil {
			t.Errorf("native=%v: stream failure recovered as %s", native, got)
		}
		if got := r.TranslateNonStream(context.Background(), FormatOpenAIResponse, FormatOpenAI, "m", nil, nil, []byte(`{"RAW_SECRET":true}`), &param); got != nil {
			t.Errorf("native=%v: nonstream failure recovered as %s", native, got)
		}
	}
}

func TestApplyPatchRegistryNativeNilDoesNotInvokeRecovery(t *testing.T) {
	r := NewRegistry()
	r.SetPluginHooks(&fakePluginHooks{normalizeAfter: func([]byte) []byte {
		t.Error("nil native output passed through plugin recovery")
		return []byte(`{"success":true}`)
	}})
	r.Register(FormatOpenAI, FormatOpenAIResponse, nil, ResponseTransform{
		Stream:    func(context.Context, string, []byte, []byte, []byte, *any) [][]byte { return nil },
		NonStream: func(context.Context, string, []byte, []byte, []byte, *any) []byte { return nil },
	})
	var param any
	if r.TranslateStream(context.Background(), FormatOpenAIResponse, FormatOpenAI, "m", nil, nil, []byte(`{"RAW_SECRET":true}`), &param) != nil {
		t.Fatal("native stream nil became raw success")
	}
	if r.TranslateNonStream(context.Background(), FormatOpenAIResponse, FormatOpenAI, "m", nil, nil, []byte(`{"RAW_SECRET":true}`), &param) != nil {
		t.Fatal("native nonstream nil became raw success")
	}
}

func TestModelOnlyStreamRequiresOptInAndNoHooks(t *testing.T) {
	r := NewRegistry()
	from, to := FormatOpenAIResponse, FormatCodex
	transform := ResponseTransform{Stream: func(_ context.Context, _ string, _, _, event []byte, _ *any) [][]byte { return [][]byte{event} }}
	r.RegisterModelOnlyStream(from, to, nil, transform)
	if r.ModelOnlyStream(to, from) == nil {
		t.Fatal("missing model-only transform")
	}
	r.SetPluginHooks(&fakePluginHooks{})
	if r.ModelOnlyStream(to, from) != nil {
		t.Fatal("plugin hooks require full request bodies")
	}
	r.SetPluginHooks(nil)
	r.Register(from, to, nil, transform)
	if r.ModelOnlyStream(to, from) != nil {
		t.Fatal("a replacement transform inherited the previous opt-in")
	}
}

func TestModelOnlyNonStreamRequiresOptInAndNoHooks(t *testing.T) {
	r := NewRegistry()
	from, to := FormatOpenAIResponse, FormatCodex
	transform := ResponseTransform{
		Stream:    func(_ context.Context, _ string, _, _, event []byte, _ *any) [][]byte { return [][]byte{event} },
		NonStream: func(_ context.Context, _ string, _, _, raw []byte, _ *any) []byte { return raw },
	}

	// Stream-only opt-in must not grant non-stream opt-in.
	r.RegisterModelOnlyStream(from, to, nil, transform)
	if r.ModelOnlyNonStream(to, from) != nil {
		t.Fatal("RegisterModelOnlyStream must not authorize ModelOnlyNonStream")
	}

	r.RegisterModelOnlyResponse(from, to, nil, transform)
	if r.ModelOnlyStream(to, from) == nil || r.ModelOnlyNonStream(to, from) == nil {
		t.Fatal("RegisterModelOnlyResponse must authorize both stream and non-stream")
	}

	r.SetPluginHooks(&fakePluginHooks{})
	if r.ModelOnlyNonStream(to, from) != nil {
		t.Fatal("plugin hooks require full request bodies")
	}
	if r.ModelOnlyNonStream(from, from) != nil {
		t.Fatal("plugin hooks must disable same-format identity passthrough")
	}
	r.SetPluginHooks(nil)

	// Same-format identity passthrough works without custom transform or hooks.
	idFn := r.ModelOnlyNonStream(from, from)
	if idFn == nil {
		t.Fatal("expected identity passthrough for same format")
	}
	var param any
	if got := idFn(context.Background(), "m", nil, nil, []byte("ok"), &param); string(got) != "ok" {
		t.Fatalf("identity passthrough returned %q, want ok", got)
	}

	// Replacing with plain Register revokes opt-in.
	r.Register(from, to, nil, transform)
	if r.ModelOnlyNonStream(to, from) != nil {
		t.Fatal("a replacement transform inherited the previous non-stream opt-in")
	}
}

func TestTranslateTokenCount_CallbackCanMutateRegistry(t *testing.T) {
	const (
		client   Format = "client"
		upstream Format = "upstream"
	)

	t.Run("unregister self", func(t *testing.T) {
		r := NewRegistry()
		r.Register(client, upstream, nil, ResponseTransform{
			TokenCount: func(context.Context, int64) []byte {
				r.Unregister(client, upstream)
				return []byte("converted")
			},
		})

		done := make(chan []byte, 1)
		go func() {
			done <- r.TranslateTokenCount(context.Background(), upstream, client, 42, []byte("original"))
		}()

		timer := time.NewTimer(2 * time.Second)
		defer timer.Stop()

		select {
		case got := <-done:
			if string(got) != "converted" {
				t.Fatalf("in-flight TranslateTokenCount = %q, want %q", got, "converted")
			}
		case <-timer.C:
			t.Fatal("TranslateTokenCount blocked when callback called Unregister")
		}

		if r.HasTokenCountTransformer(upstream, client) {
			t.Fatal("token count transformer remained registered after Unregister")
		}
		if got := r.TranslateTokenCount(context.Background(), upstream, client, 42, []byte("original")); string(got) != "original" {
			t.Fatalf("subsequent TranslateTokenCount = %q, want %q", got, "original")
		}
	})

	t.Run("register replacement", func(t *testing.T) {
		r := NewRegistry()
		r.Register(client, upstream, nil, ResponseTransform{
			TokenCount: func(context.Context, int64) []byte {
				r.Register(client, upstream, nil, ResponseTransform{
					TokenCount: func(context.Context, int64) []byte {
						return []byte("replacement")
					},
				})
				return []byte("converted")
			},
		})

		done := make(chan []byte, 1)
		go func() {
			done <- r.TranslateTokenCount(context.Background(), upstream, client, 42, []byte("original"))
		}()

		timer := time.NewTimer(2 * time.Second)
		defer timer.Stop()

		select {
		case got := <-done:
			if string(got) != "converted" {
				t.Fatalf("in-flight TranslateTokenCount = %q, want %q", got, "converted")
			}
		case <-timer.C:
			t.Fatal("TranslateTokenCount blocked when callback called Register")
		}

		if got := r.TranslateTokenCount(context.Background(), upstream, client, 42, []byte("original")); string(got) != "replacement" {
			t.Fatalf("subsequent TranslateTokenCount = %q, want %q", got, "replacement")
		}
	})

	t.Run("does not hold lock while callback runs", func(t *testing.T) {
		r := NewRegistry()
		entered := make(chan struct{})
		unregistered := make(chan struct{})
		r.Register(client, upstream, nil, ResponseTransform{
			TokenCount: func(context.Context, int64) []byte {
				close(entered)
				<-unregistered
				return []byte("converted")
			},
		})

		done := make(chan []byte, 1)
		go func() {
			done <- r.TranslateTokenCount(context.Background(), upstream, client, 42, []byte("original"))
		}()

		<-entered

		mutateDone := make(chan struct{})
		go func() {
			r.Unregister(client, upstream)
			close(mutateDone)
		}()

		timer := time.NewTimer(2 * time.Second)
		defer timer.Stop()

		select {
		case <-mutateDone:
			close(unregistered)
		case <-timer.C:
			close(unregistered)
			t.Fatal("concurrent Unregister blocked while TokenCount callback was running")
		}

		if got := <-done; string(got) != "converted" {
			t.Fatalf("in-flight TranslateTokenCount = %q, want %q", got, "converted")
		}
		if got := r.TranslateTokenCount(context.Background(), upstream, client, 42, []byte("original")); string(got) != "original" {
			t.Fatalf("subsequent TranslateTokenCount = %q, want %q", got, "original")
		}
	})
}
