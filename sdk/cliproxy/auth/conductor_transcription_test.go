package auth

import (
	"context"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/transcription"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

type transcriptionTestExecutor struct {
	id       string
	toFormat sdktranslator.Format
	planFmt  sdktranslator.Format
	calls    *atomic.Int32
}

func (e *transcriptionTestExecutor) Identifier() string { return e.id }

func (e *transcriptionTestExecutor) RequestToFormat(_ cliproxyexecutor.Request, opts cliproxyexecutor.Options) sdktranslator.Format {
	if e.planFmt != "" {
		if planned, ok := opts.Metadata["test_planned_format"].(sdktranslator.Format); ok && planned != "" {
			return planned
		}
		return ""
	}
	return e.toFormat
}

func (e *transcriptionTestExecutor) PlanRequestRoute(_ *Auth, _ cliproxyexecutor.Request, opts cliproxyexecutor.Options) cliproxyexecutor.Options {
	if e.planFmt == "" {
		return opts
	}
	opts.EnsureMetadata()
	opts.Metadata["test_planned_format"] = e.planFmt
	return opts
}

func (e *transcriptionTestExecutor) Execute(_ context.Context, _ *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	if e.calls != nil {
		e.calls.Add(1)
	}
	return cliproxyexecutor.Response{Payload: []byte(`{"choices":[{"message":{"content":"ok"}}]}`)}, nil
}

func (e *transcriptionTestExecutor) ExecuteStream(_ context.Context, _ *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	return nil, nil
}

func (e *transcriptionTestExecutor) Refresh(_ context.Context, a *Auth) (*Auth, error) {
	return a, nil
}

func (e *transcriptionTestExecutor) CountTokens(_ context.Context, _ *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, nil
}

func (e *transcriptionTestExecutor) HttpRequest(_ context.Context, _ *Auth, _ *http.Request) (*http.Response, error) {
	return nil, nil
}

func registerTranscriptionTestProvider(t *testing.T, m *Manager, exec ProviderExecutor, model string) {
	t.Helper()
	m.RegisterExecutor(exec)
	id := t.Name() + "-" + exec.Identifier()
	if _, err := m.Register(context.Background(), &Auth{
		ID:       id,
		Provider: exec.Identifier(),
		Status:   StatusActive,
	}); err != nil {
		t.Fatalf("Register(%s): %v", exec.Identifier(), err)
	}
	registry.GetGlobalRegistry().RegisterClient(id, exec.Identifier(), []*registry.ModelInfo{{ID: model}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
	m.RefreshSchedulerEntry(id)
}

func TestManagerExecuteTranscriptionSkipsIncompatibleProviders(t *testing.T) {
	t.Run("interactions and gemini with webm skips interactions", func(t *testing.T) {
		m := NewManager(nil, nil, nil)
		var interactionsCalls, geminiCalls atomic.Int32
		registerTranscriptionTestProvider(t, m, &transcriptionTestExecutor{
			id:       "gemini-interactions",
			toFormat: sdktranslator.FormatInteractions,
			calls:    &interactionsCalls,
		}, "dual-asr")
		registerTranscriptionTestProvider(t, m, &transcriptionTestExecutor{
			id:       "gemini",
			toFormat: sdktranslator.FormatGemini,
			calls:    &geminiCalls,
		}, "dual-asr")

		req := cliproxyexecutor.Request{
			Model:   "dual-asr",
			Payload: []byte(`{"model":"dual-asr","file":{"filename":"clip.webm","data":"QUJD"}}`),
		}
		opts := cliproxyexecutor.Options{
			SourceFormat:   transcription.Format,
			ResponseFormat: transcription.Format,
		}
		resp, err := m.Execute(context.Background(), []string{"gemini-interactions", "gemini"}, req, opts)
		if err != nil {
			t.Fatalf("Execute failed: %v", err)
		}
		if len(resp.Payload) == 0 {
			t.Fatal("expected non-empty response payload")
		}
		if interactionsCalls.Load() != 0 {
			t.Fatalf("interactions calls = %d, want 0", interactionsCalls.Load())
		}
		if geminiCalls.Load() != 1 {
			t.Fatalf("gemini calls = %d, want 1", geminiCalls.Load())
		}
	})

	t.Run("claude and gemini with wav skips claude", func(t *testing.T) {
		m := NewManager(nil, nil, nil)
		var claudeCalls, geminiCalls atomic.Int32
		registerTranscriptionTestProvider(t, m, &transcriptionTestExecutor{
			id:       "claude",
			toFormat: sdktranslator.FormatClaude,
			calls:    &claudeCalls,
		}, "dual-asr")
		registerTranscriptionTestProvider(t, m, &transcriptionTestExecutor{
			id:       "gemini",
			toFormat: sdktranslator.FormatGemini,
			calls:    &geminiCalls,
		}, "dual-asr")

		req := cliproxyexecutor.Request{
			Model:   "dual-asr",
			Payload: []byte(`{"model":"dual-asr","file":{"filename":"clip.wav","data":"QUJD"}}`),
		}
		opts := cliproxyexecutor.Options{
			SourceFormat:   transcription.Format,
			ResponseFormat: transcription.Format,
		}
		if _, err := m.Execute(context.Background(), []string{"claude", "gemini"}, req, opts); err != nil {
			t.Fatalf("Execute failed: %v", err)
		}
		if claudeCalls.Load() != 0 {
			t.Fatalf("claude calls = %d, want 0", claudeCalls.Load())
		}
		if geminiCalls.Load() != 1 {
			t.Fatalf("gemini calls = %d, want 1", geminiCalls.Load())
		}
	})

	t.Run("only incompatible route returns 400 with zero calls", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			provider string
			toFormat sdktranslator.Format
			filename string
		}{
			{"interactions webm", "gemini-interactions", sdktranslator.FormatInteractions, "clip.webm"},
			{"claude wav", "claude", sdktranslator.FormatClaude, "clip.wav"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				m := NewManager(nil, nil, nil)
				var calls atomic.Int32
				registerTranscriptionTestProvider(t, m, &transcriptionTestExecutor{
					id:       tc.provider,
					toFormat: tc.toFormat,
					calls:    &calls,
				}, "solo-asr")
				req := cliproxyexecutor.Request{
					Model:   "solo-asr",
					Payload: []byte(`{"model":"solo-asr","file":{"filename":"` + tc.filename + `","data":"QUJD"}}`),
				}
				opts := cliproxyexecutor.Options{
					SourceFormat:   transcription.Format,
					ResponseFormat: transcription.Format,
				}
				_, err := m.Execute(context.Background(), []string{tc.provider}, req, opts)
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				if status := statusCodeFromError(err); status != http.StatusBadRequest {
					t.Fatalf("status = %d (%v), want 400", status, err)
				}
				if calls.Load() != 0 {
					t.Fatalf("calls = %d, want 0", calls.Load())
				}
			})
		}
	})
}

func TestManagerExecuteTranscriptionSkipsDynamicIncompatibleRoute(t *testing.T) {
	t.Run("skips dynamic claude route and succeeds on gemini", func(t *testing.T) {
		m := NewManager(nil, nil, nil)
		var dynamicCalls, geminiCalls atomic.Int32
		registerTranscriptionTestProvider(t, m, &transcriptionTestExecutor{
			id:      "dynamic-copilot",
			planFmt: sdktranslator.FormatClaude,
			calls:   &dynamicCalls,
		}, "dyn-asr")
		registerTranscriptionTestProvider(t, m, &transcriptionTestExecutor{
			id:       "gemini",
			toFormat: sdktranslator.FormatGemini,
			calls:    &geminiCalls,
		}, "dyn-asr")

		req := cliproxyexecutor.Request{
			Model:   "dyn-asr",
			Payload: []byte(`{"model":"dyn-asr","file":{"filename":"clip.wav","data":"QUJD"}}`),
		}
		opts := cliproxyexecutor.Options{
			SourceFormat:   transcription.Format,
			ResponseFormat: transcription.Format,
		}
		if _, err := m.Execute(context.Background(), []string{"dynamic-copilot", "gemini"}, req, opts); err != nil {
			t.Fatalf("Execute failed: %v", err)
		}
		if dynamicCalls.Load() != 0 {
			t.Fatalf("dynamic-copilot calls = %d, want 0", dynamicCalls.Load())
		}
		if geminiCalls.Load() != 1 {
			t.Fatalf("gemini calls = %d, want 1", geminiCalls.Load())
		}
	})

	t.Run("dynamic claude route alone returns 400 with zero calls", func(t *testing.T) {
		m := NewManager(nil, nil, nil)
		var dynamicCalls atomic.Int32
		registerTranscriptionTestProvider(t, m, &transcriptionTestExecutor{
			id:      "dynamic-copilot",
			planFmt: sdktranslator.FormatClaude,
			calls:   &dynamicCalls,
		}, "dyn-asr")

		req := cliproxyexecutor.Request{
			Model:   "dyn-asr",
			Payload: []byte(`{"model":"dyn-asr","file":{"filename":"clip.wav","data":"QUJD"}}`),
		}
		opts := cliproxyexecutor.Options{
			SourceFormat:   transcription.Format,
			ResponseFormat: transcription.Format,
		}
		_, err := m.Execute(context.Background(), []string{"dynamic-copilot"}, req, opts)
		if err == nil {
			t.Fatal("expected error, got nil")
		}
		if status := statusCodeFromError(err); status != http.StatusBadRequest {
			t.Fatalf("status = %d (%v), want 400", status, err)
		}
		if dynamicCalls.Load() != 0 {
			t.Fatalf("dynamic-copilot calls = %d, want 0", dynamicCalls.Load())
		}
	})
}

type nativeFailoverTestExecutor struct {
	id         string
	failAuthID string
	callsByID  map[string]*atomic.Int32
}

func (e *nativeFailoverTestExecutor) Identifier() string { return e.id }

func (e *nativeFailoverTestExecutor) SupportsAudioTranscriptions() bool { return true }

func (e *nativeFailoverTestExecutor) Execute(_ context.Context, a *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	if c := e.callsByID[a.ID]; c != nil {
		c.Add(1)
	}
	if a.ID == e.failAuthID {
		return cliproxyexecutor.Response{}, NewIncompatibleRouteError("chat transcription supports only json or text without timestamps")
	}
	return cliproxyexecutor.Response{Payload: []byte(`{"text":"native-ok","segments":[]}`)}, nil
}

func (e *nativeFailoverTestExecutor) ExecuteStream(_ context.Context, _ *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	return nil, nil
}

func (e *nativeFailoverTestExecutor) Refresh(_ context.Context, a *Auth) (*Auth, error) {
	return a, nil
}

func (e *nativeFailoverTestExecutor) CountTokens(_ context.Context, _ *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, nil
}

func (e *nativeFailoverTestExecutor) HttpRequest(_ context.Context, _ *Auth, _ *http.Request) (*http.Response, error) {
	return nil, nil
}

func TestManagerExecuteTranscriptionNativeOnlyFailover(t *testing.T) {
	t.Run("fails over to second credential and keeps first healthy", func(t *testing.T) {
		m := NewManager(nil, nil, nil)
		id1 := t.Name() + "-cred-1"
		id2 := t.Name() + "-cred-2"
		var calls1, calls2 atomic.Int32
		exec := &nativeFailoverTestExecutor{
			id:         "openai-compatible-dual",
			failAuthID: id1,
			callsByID:  map[string]*atomic.Int32{id1: &calls1, id2: &calls2},
		}
		m.RegisterExecutor(exec)
		for _, id := range []string{id1, id2} {
			if _, err := m.Register(context.Background(), &Auth{
				ID:       id,
				Provider: exec.Identifier(),
				Status:   StatusActive,
			}); err != nil {
				t.Fatalf("Register(%s): %v", id, err)
			}
			registry.GetGlobalRegistry().RegisterClient(id, exec.Identifier(), []*registry.ModelInfo{{ID: "native-asr"}})
			t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
			m.RefreshSchedulerEntry(id)
		}

		req := cliproxyexecutor.Request{
			Model:   "native-asr",
			Payload: []byte(`{"model":"native-asr","response_format":"verbose_json","file":{"filename":"clip.wav","data":"QUJD"}}`),
		}
		opts := cliproxyexecutor.Options{
			SourceFormat:   transcription.Format,
			ResponseFormat: transcription.Format,
		}
		resp, err := m.Execute(context.Background(), []string{exec.Identifier()}, req, opts)
		if err != nil {
			t.Fatalf("Execute failed: %v", err)
		}
		if string(resp.Payload) != `{"text":"native-ok","segments":[]}` {
			t.Fatalf("payload = %s, want native-ok", resp.Payload)
		}
		if calls2.Load() != 1 {
			t.Fatalf("cred-2 calls = %d, want 1", calls2.Load())
		}
		if cred1, ok := m.GetByID(id1); !ok || cred1.Unavailable || cred1.Status != StatusActive {
			t.Fatalf("cred-1 penalized after incompatible route: ok=%v unavailable=%v status=%v", ok, cred1.Unavailable, cred1.Status)
		}
	})

	t.Run("all credentials incompatible returns 400 without retry loop", func(t *testing.T) {
		m := NewManager(nil, nil, nil)
		id1 := t.Name() + "-cred-1"
		var calls1 atomic.Int32
		exec := &nativeFailoverTestExecutor{
			id:         "openai-compatible-solo",
			failAuthID: id1,
			callsByID:  map[string]*atomic.Int32{id1: &calls1},
		}
		m.RegisterExecutor(exec)
		if _, err := m.Register(context.Background(), &Auth{
			ID:       id1,
			Provider: exec.Identifier(),
			Status:   StatusActive,
		}); err != nil {
			t.Fatalf("Register(%s): %v", id1, err)
		}
		registry.GetGlobalRegistry().RegisterClient(id1, exec.Identifier(), []*registry.ModelInfo{{ID: "native-asr"}})
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id1) })
		m.RefreshSchedulerEntry(id1)

		req := cliproxyexecutor.Request{
			Model:   "native-asr",
			Payload: []byte(`{"model":"native-asr","response_format":"verbose_json","file":{"filename":"clip.wav","data":"QUJD"}}`),
		}
		opts := cliproxyexecutor.Options{
			SourceFormat:   transcription.Format,
			ResponseFormat: transcription.Format,
		}
		_, err := m.Execute(context.Background(), []string{exec.Identifier()}, req, opts)
		if err == nil {
			t.Fatal("expected 400 error, got nil")
		}
		if status := statusCodeFromError(err); status != http.StatusBadRequest {
			t.Fatalf("status = %d (%v), want 400", status, err)
		}
		if calls1.Load() != 1 {
			t.Fatalf("cred-1 calls = %d, want 1", calls1.Load())
		}
	})
}
