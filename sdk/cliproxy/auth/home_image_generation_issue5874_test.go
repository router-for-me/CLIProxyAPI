package auth

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"sync"
	"testing"

	"github.com/MoeForge/moego/json"
	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/home"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executionregistry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

type issue5874HomeDispatcher struct {
	mu     sync.Mutex
	auths  []Auth
	counts []int
}

func (*issue5874HomeDispatcher) HeartbeatOK() bool       { return true }
func (*issue5874HomeDispatcher) AbortAmbiguousDispatch() {}

func (d *issue5874HomeDispatcher) RPopAuth(ctx context.Context, model, sessionID string, headers http.Header, count int) ([]byte, error) {
	return d.RPopAuthWithConstraints(ctx, model, sessionID, headers, count, nil, "")
}

func (d *issue5874HomeDispatcher) RPopAuthWithConstraints(_ context.Context, _ string, _ string, _ http.Header, count int, excludedAuthIDs []string, pinnedAuthID string) ([]byte, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.counts = append(d.counts, count)
	for _, candidate := range d.auths {
		if pinnedAuthID != "" && candidate.ID != pinnedAuthID {
			continue
		}
		if slices.Contains(excludedAuthIDs, candidate.ID) {
			continue
		}
		return json.Marshal(homeAuthDispatchResponse{Auth: candidate})
	}
	return nil, home.ErrAuthNotFound
}

type issue5874HomeRecordingExecutor struct {
	mu    sync.Mutex
	calls []string
}

func (*issue5874HomeRecordingExecutor) Identifier() string { return "codex" }

func (e *issue5874HomeRecordingExecutor) Execute(_ context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	e.mu.Lock()
	e.calls = append(e.calls, auth.ID)
	e.mu.Unlock()
	return cliproxyexecutor.Response{Payload: []byte(`{"ok":true}`)}, nil
}

func (e *issue5874HomeRecordingExecutor) ExecuteStream(_ context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	e.mu.Lock()
	e.calls = append(e.calls, auth.ID)
	e.mu.Unlock()
	ch := make(chan cliproxyexecutor.StreamChunk, 1)
	ch <- cliproxyexecutor.StreamChunk{Payload: []byte("event: image_generation.completed\ndata: {\"type\":\"image_generation.completed\"}\n\n")}
	close(ch)
	return &cliproxyexecutor.StreamResult{Chunks: ch}, nil
}

func (*issue5874HomeRecordingExecutor) Refresh(_ context.Context, auth *Auth) (*Auth, error) {
	return auth, nil
}
func (*issue5874HomeRecordingExecutor) CountTokens(_ context.Context, _ *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, nil
}
func (*issue5874HomeRecordingExecutor) HttpRequest(_ context.Context, _ *Auth, _ *http.Request) (*http.Response, error) {
	return nil, nil
}

func (e *issue5874HomeRecordingExecutor) recordedCalls() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]string, len(e.calls))
	copy(out, e.calls)
	return out
}

func newIssue5874HomeManager(dispatcher homeAuthDispatcher, exec ProviderExecutor) *Manager {
	manager := NewManager(nil, nil, nil)
	cfg := &internalconfig.Config{}
	cfg.Home.Enabled = true
	manager.runtimeConfig.Store(cfg)
	manager.PublishHomeDispatch(dispatcher, executionregistry.New(), 1)
	manager.RegisterExecutor(exec)
	return manager
}

func TestHomeDispatchSkipsImageGenerationDisabledCredentialsBeforeExecutor(t *testing.T) {
	disabledAuth := Auth{
		ID:       "home-codex-disabled-5874",
		Provider: "codex",
		Status:   StatusActive,
		Attributes: map[string]string{
			AttributeAPIKey:                      "sk-disabled",
			AttributeCodexDisableImageGeneration: "true",
		},
	}
	enabledAuth := Auth{
		ID:       "home-codex-enabled-5874",
		Provider: "codex",
		Status:   StatusActive,
		Attributes: map[string]string{
			AttributeAPIKey: "sk-enabled",
		},
	}
	req := cliproxyexecutor.Request{
		Model:   "gpt-image-1.5",
		Payload: []byte(`{"model":"gpt-image-1.5","prompt":"cat"}`),
	}
	opts := cliproxyexecutor.Options{
		Metadata: map[string]any{
			cliproxyexecutor.RequestPathMetadataKey:            "/v1/images/generations",
			cliproxyexecutor.RequireImageGenerationMetadataKey: true,
		},
	}

	t.Run("mixed_pool_stream_skips_disabled_without_calling_executor", func(t *testing.T) {
		exec := &issue5874HomeRecordingExecutor{}
		disp := &issue5874HomeDispatcher{auths: []Auth{disabledAuth, enabledAuth}}
		mgr := newIssue5874HomeManager(disp, exec)
		streamOpts := opts
		streamOpts.Stream = true
		res, errStream := mgr.ExecuteStream(context.Background(), []string{"codex"}, req, streamOpts)
		if errStream != nil {
			t.Fatalf("ExecuteStream() error = %v", errStream)
		}
		for chunk := range res.Chunks {
			if chunk.Err != nil {
				t.Fatalf("stream chunk err = %v", chunk.Err)
			}
		}
		if calls := exec.recordedCalls(); len(calls) != 1 || calls[0] != enabledAuth.ID {
			t.Fatalf("stream executor calls = %v, want [%s]", calls, enabledAuth.ID)
		}
		if !slices.Equal(disp.counts, []int{1, 2}) {
			t.Fatalf("stream dispatch counts = %v, want [1 2]", disp.counts)
		}
	})

	t.Run("mixed_pool_non_stream_skips_disabled_without_calling_executor", func(t *testing.T) {
		exec := &issue5874HomeRecordingExecutor{}
		disp := &issue5874HomeDispatcher{auths: []Auth{disabledAuth, enabledAuth}}
		mgr := newIssue5874HomeManager(disp, exec)
		if _, errExec := mgr.Execute(context.Background(), []string{"codex"}, req, opts); errExec != nil {
			t.Fatalf("Execute() error = %v", errExec)
		}
		if calls := exec.recordedCalls(); len(calls) != 1 || calls[0] != enabledAuth.ID {
			t.Fatalf("non-stream executor calls = %v, want [%s]", calls, enabledAuth.ID)
		}
		if !slices.Equal(disp.counts, []int{1, 2}) {
			t.Fatalf("non-stream dispatch counts = %v, want [1 2]", disp.counts)
		}
	})

	t.Run("all_disabled_stream_and_non_stream_return_404_without_calling_executor", func(t *testing.T) {
		exec := &issue5874HomeRecordingExecutor{}
		mgr := newIssue5874HomeManager(&issue5874HomeDispatcher{auths: []Auth{disabledAuth}}, exec)

		_, errExec := mgr.Execute(context.Background(), []string{"codex"}, req, opts)
		var authErr *Error
		if !errors.As(errExec, &authErr) || authErr.HTTPStatus != http.StatusNotFound {
			t.Fatalf("Execute() error = %v, want HTTP 404", errExec)
		}

		streamOpts := opts
		streamOpts.Stream = true
		_, errStream := mgr.ExecuteStream(context.Background(), []string{"codex"}, req, streamOpts)
		var streamAuthErr *Error
		if !errors.As(errStream, &streamAuthErr) || streamAuthErr.HTTPStatus != http.StatusNotFound {
			t.Fatalf("ExecuteStream() error = %v, want HTTP 404", errStream)
		}

		if calls := exec.recordedCalls(); len(calls) != 0 {
			t.Fatalf("executor should never be called for disabled credentials, got %v", calls)
		}
	})
}
