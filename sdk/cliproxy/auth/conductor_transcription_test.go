package auth

import (
	"context"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/transcription"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executionregistry"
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

	t.Run("fails over even with HTTP 400 match-all stop rule configured", func(t *testing.T) {
		m := NewManager(nil, nil, nil)
		id1 := t.Name() + "-cred-1"
		id2 := t.Name() + "-cred-2"
		var calls1, calls2 atomic.Int32
		exec := &nativeFailoverTestExecutor{
			id:         "openai-compatible-rule-dual",
			failAuthID: id1,
			callsByID:  map[string]*atomic.Int32{id1: &calls1, id2: &calls2},
		}
		m.RegisterExecutor(exec)
		stopRule := []config.RequestScopedErrorRule{
			{
				Status:      http.StatusBadRequest,
				MatchRegexr: []string{".*"},
				Action:      RequestScopedActionStop,
			},
		}
		for _, id := range []string{id1, id2} {
			a := &Auth{
				ID:       id,
				Provider: exec.Identifier(),
				Status:   StatusActive,
				Metadata: map[string]any{
					"request_scoped_errors": stopRule,
				},
			}
			if _, err := m.Register(context.Background(), a); err != nil {
				t.Fatalf("Register(%s): %v", id, err)
			}
			registry.GetGlobalRegistry().RegisterClient(id, exec.Identifier(), []*registry.ModelInfo{{ID: "native-rule-asr"}})
			t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
			m.RefreshSchedulerEntry(id)
		}

		// Sanity check: the stop rule matches a real upstream 400 on cred-1.
		cred1, _ := m.GetByID(id1)
		if action, ok := MatchRequestScopedErrorAction(cred1, &Error{HTTPStatus: http.StatusBadRequest, Message: "upstream bad request"}, nil); !ok || action != RequestScopedActionStop {
			t.Fatalf("precondition failed: MatchRequestScopedErrorAction = (%q, %v), want (%q, true)", action, ok, RequestScopedActionStop)
		}

		req := cliproxyexecutor.Request{
			Model:   "native-rule-asr",
			Payload: []byte(`{"model":"native-rule-asr","response_format":"verbose_json","file":{"filename":"clip.wav","data":"QUJD"}}`),
		}
		opts := cliproxyexecutor.Options{
			SourceFormat:   transcription.Format,
			ResponseFormat: transcription.Format,
		}
		resp, err := m.Execute(context.Background(), []string{exec.Identifier()}, req, opts)
		if err != nil {
			t.Fatalf("Execute failed under HTTP 400 stop rule: %v", err)
		}
		if string(resp.Payload) != `{"text":"native-ok","segments":[]}` {
			t.Fatalf("payload = %s, want native-ok", resp.Payload)
		}
		if calls2.Load() != 1 {
			t.Fatalf("cred-2 calls = %d, want 1", calls2.Load())
		}
		if c1, ok := m.GetByID(id1); !ok || c1.Unavailable || c1.Status != StatusActive {
			t.Fatalf("cred-1 penalized under stop rule: ok=%v unavailable=%v status=%v", ok, c1.Unavailable, c1.Status)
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

func TestManagerExecuteTranscriptionAllowsOpenAIResponseRoute(t *testing.T) {
	m := NewManager(nil, nil, nil)
	var calls atomic.Int32
	registerTranscriptionTestProvider(t, m, &transcriptionTestExecutor{
		id:      "copilot-responses",
		planFmt: sdktranslator.FormatOpenAIResponse,
		calls:   &calls,
	}, "copilot-responses-asr")

	for _, filename := range []string{"clip.wav", "clip.webm"} {
		t.Run(filename, func(t *testing.T) {
			before := calls.Load()
			req := cliproxyexecutor.Request{
				Model:   "copilot-responses-asr",
				Payload: []byte(`{"model":"copilot-responses-asr","file":{"filename":"` + filename + `","data":"QUJD"}}`),
			}
			opts := cliproxyexecutor.Options{
				SourceFormat:   transcription.Format,
				ResponseFormat: transcription.Format,
			}
			resp, err := m.Execute(context.Background(), []string{"copilot-responses"}, req, opts)
			if err != nil {
				t.Fatalf("Execute(%s) failed: %v", filename, err)
			}
			if len(resp.Payload) == 0 {
				t.Fatalf("expected non-empty response payload for %s", filename)
			}
			if calls.Load() != before+1 {
				t.Fatalf("copilot calls = %d, want %d", calls.Load(), before+1)
			}
		})
	}
}

type aliasPoolNativeTestExecutor struct {
	id             string
	unsupported    map[string]bool
	attemptedModel *[]string
}

func (e *aliasPoolNativeTestExecutor) Identifier() string { return e.id }

func (e *aliasPoolNativeTestExecutor) SupportsAudioTranscriptions() bool { return true }

func (e *aliasPoolNativeTestExecutor) Execute(_ context.Context, _ *Auth, req cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	*e.attemptedModel = append(*e.attemptedModel, req.Model)
	if e.unsupported[req.Model] {
		return cliproxyexecutor.Response{}, NewIncompatibleRouteError("chat transcription supports only json or text without timestamps")
	}
	return cliproxyexecutor.Response{Payload: []byte(`{"text":"pool-native-ok","segments":[]}`)}, nil
}

func (e *aliasPoolNativeTestExecutor) ExecuteStream(_ context.Context, _ *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	return nil, nil
}

func (e *aliasPoolNativeTestExecutor) Refresh(_ context.Context, a *Auth) (*Auth, error) {
	return a, nil
}

func (e *aliasPoolNativeTestExecutor) CountTokens(_ context.Context, _ *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, nil
}

func (e *aliasPoolNativeTestExecutor) HttpRequest(_ context.Context, _ *Auth, _ *http.Request) (*http.Response, error) {
	return nil, nil
}

func TestManagerExecuteTranscriptionNativeOnlyAliasPoolFailover(t *testing.T) {
	t.Run("tries remaining alias pool model on same credential", func(t *testing.T) {
		m := NewManager(nil, nil, nil)
		m.SetConfig(&config.Config{
			OpenAICompatibility: []config.OpenAICompatibility{
				{
					Name: "PoolCompat",
					Models: []config.OpenAICompatibilityModel{
						{Name: "asr-no-native", Alias: "voice-pool"},
						{Name: "asr-native", Alias: "voice-pool"},
					},
				},
			},
		})
		var attempted []string
		exec := &aliasPoolNativeTestExecutor{
			id:             "openai-compatible-pool",
			unsupported:    map[string]bool{"asr-no-native": true},
			attemptedModel: &attempted,
		}
		m.RegisterExecutor(exec)
		id := t.Name() + "-cred"
		if _, err := m.Register(context.Background(), &Auth{
			ID:       id,
			Provider: exec.Identifier(),
			Status:   StatusActive,
			Attributes: map[string]string{
				"api_key":      "pool-key",
				"provider_key": exec.Identifier(),
				"compat_name":  "PoolCompat",
			},
		}); err != nil {
			t.Fatalf("Register: %v", err)
		}
		registry.GetGlobalRegistry().RegisterClient(id, exec.Identifier(), []*registry.ModelInfo{{ID: "voice-pool"}})
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
		m.RefreshSchedulerEntry(id)

		req := cliproxyexecutor.Request{
			Model:   "voice-pool",
			Payload: []byte(`{"model":"voice-pool","response_format":"verbose_json","file":{"filename":"clip.wav","data":"QUJD"}}`),
		}
		opts := cliproxyexecutor.Options{
			SourceFormat:   transcription.Format,
			ResponseFormat: transcription.Format,
		}
		resp, err := m.Execute(context.Background(), []string{exec.Identifier()}, req, opts)
		if err != nil {
			t.Fatalf("Execute failed: %v", err)
		}
		if string(resp.Payload) != `{"text":"pool-native-ok","segments":[]}` {
			t.Fatalf("payload = %s, want pool-native-ok", resp.Payload)
		}
		if len(attempted) != 2 || attempted[0] != "asr-no-native" || attempted[1] != "asr-native" {
			t.Fatalf("attempted models = %v, want [asr-no-native asr-native]", attempted)
		}
		if cred, ok := m.GetByID(id); !ok || cred.Unavailable || cred.Status != StatusActive {
			t.Fatalf("credential penalized unexpectedly: ok=%v unavailable=%v status=%v", ok, cred.Unavailable, cred.Status)
		}
	})

	t.Run("all alias pool models incompatible returns 400 and keeps credential healthy", func(t *testing.T) {
		m := NewManager(nil, nil, nil)
		m.SetConfig(&config.Config{
			OpenAICompatibility: []config.OpenAICompatibility{
				{
					Name: "PoolCompatAllBad",
					Models: []config.OpenAICompatibilityModel{
						{Name: "asr-bad-1", Alias: "voice-pool-bad"},
						{Name: "asr-bad-2", Alias: "voice-pool-bad"},
					},
				},
			},
		})
		var attempted []string
		exec := &aliasPoolNativeTestExecutor{
			id:             "openai-compatible-pool-bad",
			unsupported:    map[string]bool{"asr-bad-1": true, "asr-bad-2": true},
			attemptedModel: &attempted,
		}
		m.RegisterExecutor(exec)
		id := t.Name() + "-cred"
		if _, err := m.Register(context.Background(), &Auth{
			ID:       id,
			Provider: exec.Identifier(),
			Status:   StatusActive,
			Attributes: map[string]string{
				"api_key":      "pool-key",
				"provider_key": exec.Identifier(),
				"compat_name":  "PoolCompatAllBad",
			},
		}); err != nil {
			t.Fatalf("Register: %v", err)
		}
		registry.GetGlobalRegistry().RegisterClient(id, exec.Identifier(), []*registry.ModelInfo{{ID: "voice-pool-bad"}})
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
		m.RefreshSchedulerEntry(id)

		req := cliproxyexecutor.Request{
			Model:   "voice-pool-bad",
			Payload: []byte(`{"model":"voice-pool-bad","response_format":"verbose_json","file":{"filename":"clip.wav","data":"QUJD"}}`),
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
		if len(attempted) != 2 || attempted[0] != "asr-bad-1" || attempted[1] != "asr-bad-2" {
			t.Fatalf("attempted models = %v, want [asr-bad-1 asr-bad-2]", attempted)
		}
		if cred, ok := m.GetByID(id); !ok || cred.Unavailable || cred.Status != StatusActive {
			t.Fatalf("credential penalized unexpectedly: ok=%v unavailable=%v status=%v", ok, cred.Unavailable, cred.Status)
		}
	})
}

type sequenceHomeAuthDispatcher struct {
	provider string
	ids      []string
	calls    atomic.Int32
}

func (*sequenceHomeAuthDispatcher) HeartbeatOK() bool { return true }

func (d *sequenceHomeAuthDispatcher) RPopAuth(context.Context, string, string, http.Header, int) ([]byte, error) {
	idx := int(d.calls.Add(1)) - 1
	if idx >= len(d.ids) {
		return []byte(`{"error":{"type":"auth_not_found","message":"no auth available"}}`), nil
	}
	raw, _ := json.Marshal(homeAuthDispatchResponse{
		Auth: Auth{
			ID:       d.ids[idx],
			Provider: d.provider,
			Status:   StatusActive,
		},
	})
	return raw, nil
}

func (*sequenceHomeAuthDispatcher) AbortAmbiguousDispatch() {}

func TestManagerExecuteHomeTranscriptionNativeOnlyFailoverWithCredentialCap(t *testing.T) {
	t.Run("fails over to second credential despite max-retry-credentials=1", func(t *testing.T) {
		dispatcher := &sequenceHomeAuthDispatcher{
			provider: "openai-compatible-home",
			ids:      []string{"home-cred-1", "home-cred-2"},
		}
		oldDispatcher := currentHomeDispatcher
		currentHomeDispatcher = func() homeAuthDispatcher { return dispatcher }
		t.Cleanup(func() { currentHomeDispatcher = oldDispatcher })

		var calls1, calls2 atomic.Int32
		exec := &nativeFailoverTestExecutor{
			id:         "openai-compatible-home",
			failAuthID: "home-cred-1",
			callsByID:  map[string]*atomic.Int32{"home-cred-1": &calls1, "home-cred-2": &calls2},
		}
		m := NewManager(nil, nil, nil)
		m.SetConfig(&config.Config{
			MaxRetryCredentials: 1,
			Home:                config.HomeConfig{Enabled: true},
		})
		m.SetHomeExecutionRegistry(executionregistry.New())
		m.RegisterExecutor(exec)

		req := cliproxyexecutor.Request{
			Model:   "home-native-asr",
			Payload: []byte(`{"model":"home-native-asr","response_format":"verbose_json","file":{"filename":"clip.wav","data":"QUJD"}}`),
		}
		opts := cliproxyexecutor.Options{
			SourceFormat:   transcription.Format,
			ResponseFormat: transcription.Format,
		}
		resp, err := m.Execute(context.Background(), []string{exec.Identifier()}, req, opts)
		if err != nil {
			t.Fatalf("Execute failed under Home max-retry-credentials=1: %v", err)
		}
		if string(resp.Payload) != `{"text":"native-ok","segments":[]}` {
			t.Fatalf("payload = %s, want native-ok", resp.Payload)
		}
		if calls1.Load() != 1 || calls2.Load() != 1 {
			t.Fatalf("calls1=%d calls2=%d, want 1 and 1", calls1.Load(), calls2.Load())
		}
	})

	t.Run("all Home credentials incompatible terminates with 400", func(t *testing.T) {
		dispatcher := &sequenceHomeAuthDispatcher{
			provider: "openai-compatible-home-allbad",
			ids:      []string{"home-bad-1", "home-bad-1"},
		}
		oldDispatcher := currentHomeDispatcher
		currentHomeDispatcher = func() homeAuthDispatcher { return dispatcher }
		t.Cleanup(func() { currentHomeDispatcher = oldDispatcher })

		var calls1 atomic.Int32
		exec := &nativeFailoverTestExecutor{
			id:         "openai-compatible-home-allbad",
			failAuthID: "home-bad-1",
			callsByID:  map[string]*atomic.Int32{"home-bad-1": &calls1},
		}
		m := NewManager(nil, nil, nil)
		m.SetConfig(&config.Config{
			MaxRetryCredentials: 1,
			Home:                config.HomeConfig{Enabled: true},
		})
		m.SetHomeExecutionRegistry(executionregistry.New())
		m.RegisterExecutor(exec)

		req := cliproxyexecutor.Request{
			Model:   "home-native-asr",
			Payload: []byte(`{"model":"home-native-asr","response_format":"verbose_json","file":{"filename":"clip.wav","data":"QUJD"}}`),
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
			t.Fatalf("calls1 = %d, want 1", calls1.Load())
		}
	})
}
