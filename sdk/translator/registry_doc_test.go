package translator

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
)

type stubNormalizePluginHooks struct {
	normalize func(ctx context.Context, from, to Format, model string, rawJSON []byte, stream bool) []byte
}

func (s stubNormalizePluginHooks) NormalizeRequest(ctx context.Context, from, to Format, model string, rawJSON []byte, stream bool) []byte {
	if s.normalize != nil {
		return s.normalize(ctx, from, to, model, rawJSON, stream)
	}
	return rawJSON
}

func (s stubNormalizePluginHooks) TranslateRequest(_ context.Context, _, _ Format, _ string, _ []byte, _ bool) ([]byte, bool) {
	return nil, false
}

func (s stubNormalizePluginHooks) NormalizeResponseBefore(_ context.Context, _, _ Format, _ string, _, _, body []byte, _ bool) []byte {
	return body
}

func (s stubNormalizePluginHooks) TranslateResponse(_ context.Context, _, _ Format, _ string, _, _, _ []byte, _ bool) ([]byte, bool) {
	return nil, false
}

func (s stubNormalizePluginHooks) NormalizeResponseAfter(_ context.Context, _, _ Format, _ string, _, _, body []byte, _ bool) []byte {
	return body
}

type stubOptionalPluginHooks struct {
	stubNormalizePluginHooks
	activeNormalizer bool
	activeTranslator bool
}

func (s stubOptionalPluginHooks) HasActiveRequestNormalizer() bool { return s.activeNormalizer }
func (s stubOptionalPluginHooks) HasActiveRequestTranslator() bool { return s.activeTranslator }

func setJSONFieldWithDoc(rawJSON []byte, path string, value any) []byte {
	doc := ojson.NewDoc(rawJSON)
	_ = doc.Set(path, value)
	return doc.Bytes()
}

func TestRegistryTranslateRequestEnvelopeDocAvoidsIntermediateSerialization(t *testing.T) {
	r := NewRegistry()
	r.RegisterRequestDoc(FormatOpenAIResponse, FormatCodex, func(_ context.Context, req RequestEnvelope) RequestDocEnvelope {
		doc := ojson.NewDoc(req.Body)
		_ = doc.Set("stream", true)
		_ = doc.Set("store", false)
		return RequestDocEnvelope{
			Format: req.Format,
			Model:  req.Model,
			Stream: req.Stream,
			Doc:    doc,
		}
	})

	payload := []byte(`{"model":"gpt-5.4","input":[{"type":"message","role":"user","content":[{"type":"input_image","image_url":"data:image/png;base64,` + strings.Repeat("Q", 4<<20) + `"}]}]}`)
	env := RequestEnvelope{
		Format: FormatOpenAIResponse,
		Model:  "gpt-5.4",
		Stream: true,
		Body:   payload,
	}

	docEnv := r.TranslateRequestEnvelopeDoc(context.Background(), FormatOpenAIResponse, FormatCodex, env)
	byteEnv := r.TranslateRequestEnvelope(context.Background(), FormatOpenAIResponse, FormatCodex, env)

	if docEnv.Format != FormatCodex {
		t.Fatalf("docEnv.Format = %q, want %q", docEnv.Format, FormatCodex)
	}
	if !bytes.Equal(docEnv.Doc.Bytes(), byteEnv.Body) {
		t.Fatalf("doc and byte request translation diverged")
	}

	// Also verify an inactive OptionalRequestPluginHooks keeps the zero-copy doc fast path.
	r.SetPluginHooks(stubOptionalPluginHooks{activeNormalizer: false, activeTranslator: false})

	res := testing.Benchmark(func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			out := r.TranslateRequestEnvelopeDoc(context.Background(), FormatOpenAIResponse, FormatCodex, env)
			if out.Doc == nil {
				b.Fatal("expected non-nil doc")
			}
		}
	})
	if res.AllocedBytesPerOp() > 512<<10 {
		t.Fatalf("TranslateRequestEnvelopeDoc allocated %d B/op for 4 MiB payload with inactive plugin host, want <= %d", res.AllocedBytesPerOp(), 512<<10)
	}
}

func TestRegistryTranslateRequestEnvelopeDocMetadataAndErrorParity(t *testing.T) {
	sentinelErr := errors.New("upstream pre-error")

	t.Run("doc transform preserves incoming metadata and errors", func(t *testing.T) {
		r := NewRegistry()
		// Intentionally return only Doc to verify defaults match TranslateRequestEnvelope.
		r.RegisterRequestDoc(FormatOpenAIResponse, FormatCodex, func(_ context.Context, req RequestEnvelope) RequestDocEnvelope {
			doc := ojson.NewDoc(req.Body)
			_ = doc.Set("from_doc", true)
			return RequestDocEnvelope{Doc: doc}
		})
		in := RequestEnvelope{
			Format:                      FormatOpenAIResponse,
			Model:                       "gpt-5.4",
			Stream:                      true,
			Body:                        []byte(`{"model":"gpt-5.4"}`),
			ConfigurationUpdatesChanged: true,
			Err:                         sentinelErr,
		}
		docOut := r.TranslateRequestEnvelopeDoc(context.Background(), FormatOpenAIResponse, FormatCodex, in)
		byteOut := r.TranslateRequestEnvelope(context.Background(), FormatOpenAIResponse, FormatCodex, in)

		if docOut.Format != byteOut.Format || docOut.Model != byteOut.Model || docOut.Stream != byteOut.Stream ||
			docOut.ConfigurationUpdatesChanged != byteOut.ConfigurationUpdatesChanged || !errors.Is(docOut.Err, byteOut.Err) {
			t.Fatalf("metadata mismatch: doc=%+v byte=%+v", docOut, byteOut)
		}
		if !bytes.Equal(docOut.Doc.Bytes(), byteOut.Body) {
			t.Fatalf("body mismatch: doc=%s byte=%s", docOut.Doc.Bytes(), byteOut.Body)
		}
	})

	t.Run("unregistered fallback preserves metadata and errors", func(t *testing.T) {
		r := NewRegistry()
		r.SetPluginHooks(stubOptionalPluginHooks{activeNormalizer: false, activeTranslator: false})
		in := RequestEnvelope{
			Format:                      FormatOpenAIResponse,
			Model:                       "gpt-5.4",
			Stream:                      true,
			Body:                        []byte(`{"model":"prefix/gpt-5.4"}`),
			ConfigurationUpdatesChanged: true,
			Err:                         sentinelErr,
		}
		docOut := r.TranslateRequestEnvelopeDoc(context.Background(), FormatOpenAIResponse, FormatCodex, in)
		if docOut.Format != FormatCodex || docOut.Model != "gpt-5.4" || !docOut.Stream || !docOut.ConfigurationUpdatesChanged || !errors.Is(docOut.Err, sentinelErr) {
			t.Fatalf("fallback lost metadata/err: %+v", docOut)
		}
		if gotModel := docOut.Doc.Get("model").String(); gotModel != "gpt-5.4" {
			t.Fatalf("fallback model = %q, want gpt-5.4", gotModel)
		}
	})
}

func TestRegistryTranslateRequestEnvelopeDocPluginHooksAndLifecycle(t *testing.T) {
	r := NewRegistry()
	r.RegisterRequestDoc(FormatOpenAIResponse, FormatCodex, func(_ context.Context, req RequestEnvelope) RequestDocEnvelope {
		doc := ojson.NewDoc(req.Body)
		_ = doc.Set("from_doc", true)
		return RequestDocEnvelope{
			Format: req.Format,
			Model:  req.Model,
			Stream: req.Stream,
			Doc:    doc,
		}
	})

	// RegisterRequestDoc(nil) is a no-op and preserves existing registrations.
	r.RegisterRequestDoc(FormatOpenAIResponse, FormatCodex, nil)

	r.SetPluginHooks(stubNormalizePluginHooks{
		normalize: func(_ context.Context, _, _ Format, _ string, rawJSON []byte, _ bool) []byte {
			return setJSONFieldWithDoc(rawJSON, "normalized_by_hook", true)
		},
	})

	out := r.TranslateRequestEnvelopeDoc(context.Background(), FormatOpenAIResponse, FormatCodex, RequestEnvelope{
		Format: FormatOpenAIResponse,
		Model:  "gpt-5.4",
		Body:   []byte(`{"model":"gpt-5.4","input":[]}`),
	})
	body := out.Doc.Bytes()
	if !ojson.GetBytesNoCopy(body, "from_doc").Bool() || !ojson.GetBytesNoCopy(body, "normalized_by_hook").Bool() {
		t.Fatalf("expected both doc transform and plugin hook applied, got %s", body)
	}

	// Overwriting via Register clears stale doc transform.
	r.SetPluginHooks(nil)
	r.Register(FormatOpenAIResponse, FormatCodex, func(_ string, rawJSON []byte, _ bool) ([]byte, error) {
		return setJSONFieldWithDoc(rawJSON, "from_bytes", true), nil
	}, ResponseTransform{})
	outOverwritten := r.TranslateRequestEnvelopeDoc(context.Background(), FormatOpenAIResponse, FormatCodex, RequestEnvelope{
		Format: FormatOpenAIResponse,
		Model:  "gpt-5.4",
		Body:   []byte(`{"model":"gpt-5.4"}`),
	})
	overwrittenBody := outOverwritten.Doc.Bytes()
	if ojson.GetBytesNoCopy(overwrittenBody, "from_doc").Exists() || !ojson.GetBytesNoCopy(overwrittenBody, "from_bytes").Bool() {
		t.Fatalf("expected Register to supersede RegisterRequestDoc, got %s", overwrittenBody)
	}

	// Unregister clears both tables and falls back to model normalization.
	r.Unregister(FormatOpenAIResponse, FormatCodex)
	outFallback := r.TranslateRequestEnvelopeDoc(context.Background(), FormatOpenAIResponse, FormatCodex, RequestEnvelope{
		Format: FormatOpenAIResponse,
		Model:  "gpt-5.4",
		Body:   []byte(`{"model":"prefix/gpt-5.4"}`),
	})
	if gotModel := outFallback.Doc.Get("model").String(); gotModel != "gpt-5.4" {
		t.Fatalf("fallback model = %q, want gpt-5.4", gotModel)
	}
}
