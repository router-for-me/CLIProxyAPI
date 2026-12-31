package auth

import (
	"bytes"
	"context"
	"net/http"
	"runtime"
	"strings"
	"sync"
	"testing"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func buildIssue9232MultimodalResponsesPayload(imageCount, imageBytes int, escapeSlash bool, tailFragment string) []byte {
	var b strings.Builder
	b.Grow(imageCount*(imageBytes+64) + len(tailFragment) + 256)
	b.WriteString(`{"model":"gpt-5.4","stream":true,"input":[{"role":"user","content":[`)
	blob := strings.Repeat("A", imageBytes)
	prefix := "data:image/jpeg;base64,"
	if escapeSlash {
		prefix = `data:image\/jpeg;base64,`
	}
	for i := 0; i < imageCount; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(`{"type":"input_image","image_url":"`)
		b.WriteString(prefix)
		b.WriteString(blob)
		b.WriteString(`"}`)
	}
	b.WriteString(`]}]`)
	if tailFragment != "" {
		b.WriteByte(',')
		b.WriteString(tailFragment)
	}
	b.WriteByte('}')
	return []byte(b.String())
}

func measureIssue9232MinTotalAllocBytes(fn func()) uint64 {
	// Warm up once before measuring, then take the minimum of two runs to
	// eliminate one-time initialization noise.
	fn()
	var minAlloc uint64 = ^uint64(0)
	for i := 0; i < 2; i++ {
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		fn()
		runtime.ReadMemStats(&after)
		delta := after.TotalAlloc - before.TotalAlloc
		if delta < minAlloc {
			minAlloc = delta
		}
	}
	return minAlloc
}

type issue9232StubExecutor struct {
	id         string
	scrubbing  bool
	streamBody []byte
	execBody   []byte
	countBody  []byte

	mu        sync.Mutex
	execCalls []string
	execFn    func(ctx context.Context, auth *Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error)
}

func (e *issue9232StubExecutor) Identifier() string { return e.id }

func (e *issue9232StubExecutor) SupportsAntigravityCrossAccountSignatureScrubbing() bool {
	return e.scrubbing
}

func (e *issue9232StubExecutor) Execute(ctx context.Context, auth *Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	e.mu.Lock()
	if auth != nil {
		e.execCalls = append(e.execCalls, auth.ID)
	}
	fn := e.execFn
	e.mu.Unlock()
	if fn != nil {
		return fn(ctx, auth, req, opts)
	}
	return cliproxyexecutor.Response{Payload: e.execBody}, nil
}

func (e *issue9232StubExecutor) ExecuteStream(_ context.Context, _ *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	chunks := make(chan cliproxyexecutor.StreamChunk, 1)
	chunks <- cliproxyexecutor.StreamChunk{Payload: e.streamBody}
	close(chunks)
	return &cliproxyexecutor.StreamResult{Chunks: chunks}, nil
}

func (e *issue9232StubExecutor) Refresh(_ context.Context, auth *Auth) (*Auth, error) {
	return auth, nil
}

func (e *issue9232StubExecutor) CountTokens(_ context.Context, _ *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{Payload: e.countBody}, nil
}

func (e *issue9232StubExecutor) HttpRequest(_ context.Context, _ *Auth, _ *http.Request) (*http.Response, error) {
	return nil, nil
}

func (e *issue9232StubExecutor) snapshotExecCalls() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]string, len(e.execCalls))
	copy(out, e.execCalls)
	return out
}

func TestClassifyAntigravityRequestMaterialAvoidsPayloadCopy_Issue9232(t *testing.T) {
	const (
		imageCount = 16
		imageBytes = 256 << 10 // 4 MiB total inline base64 data
		allocLimit = 64 << 10  // must stay far below payload size
	)
	payload := buildIssue9232MultimodalResponsesPayload(imageCount, imageBytes, false, "")
	origPayload := buildIssue9232MultimodalResponsesPayload(imageCount, imageBytes, false, `"store":false`)

	var bound, signed bool
	classifyAlloc := measureIssue9232MinTotalAllocBytes(func() {
		bound, signed = classifyAntigravityRequestMaterialForFormat(sdktranslator.FormatOpenAIResponse, payload)
	})
	if bound || signed {
		t.Fatalf("classifyAntigravityRequestMaterialForFormat() = (bound=%v, signed=%v), want (false, false)", bound, signed)
	}
	if classifyAlloc >= allocLimit {
		t.Fatalf("classifyAntigravityRequestMaterialForFormat() allocated %d bytes for %d-byte payload, want < %d bytes", classifyAlloc, len(payload), allocLimit)
	}

	req := cliproxyexecutor.Request{Model: "gpt-5.4", Payload: payload}
	opts := cliproxyexecutor.Options{
		SourceFormat:    sdktranslator.FormatOpenAIResponse,
		OriginalRequest: origPayload,
	}
	trackAlloc := measureIssue9232MinTotalAllocBytes(func() {
		ctx := withAntigravityRequestCredentialTracking(context.Background(), req, opts)
		attempts := requestAttemptedAuthsFromContext(ctx)
		if attempts == nil || attempts.boundRequestMaterial || attempts.signedRequestMaterial || !attempts.allowOrdinaryFailover {
			t.Fatalf("unexpected tracking state: %+v", attempts)
		}
	})
	if trackAlloc >= allocLimit {
		t.Fatalf("withAntigravityRequestCredentialTracking() allocated %d bytes for two %d-byte payloads, want < %d bytes", trackAlloc, len(payload), allocLimit)
	}

	tightenCtx := withAntigravityRequestCredentialTracking(context.Background(), cliproxyexecutor.Request{}, cliproxyexecutor.Options{})
	tightenAlloc := measureIssue9232MinTotalAllocBytes(func() {
		tightenAntigravityRequestMaterial(tightenCtx, sdktranslator.FormatOpenAIResponse, payload)
	})
	if tightenAlloc >= allocLimit {
		t.Fatalf("tightenAntigravityRequestMaterial() allocated %d bytes for %d-byte payload, want < %d bytes", tightenAlloc, len(payload), allocLimit)
	}
}

func TestCodexOnlyExecutionSkipsAntigravityRequestClassification_Issue9232(t *testing.T) {
	const (
		model      = "gpt-5.4-issue9232-codex-only"
		authID     = "codex-auth-issue9232"
		imageCount = 16
		imageBytes = 256 << 10 // 4 MiB total inline base64 data
		allocLimit = 512 << 10 // covers manager/channel/header overhead while catching any 4 MiB copy/unescape
	)

	// Use escaped slashes in image_url so any eager ForEach scan of the request body
	// would unescape and allocate ~4 MiB even with zero-copy root parsing.
	payload := buildIssue9232MultimodalResponsesPayload(imageCount, imageBytes, true, "")
	origPayload := buildIssue9232MultimodalResponsesPayload(imageCount, imageBytes, true, `"store":false`)
	if !bytes.Contains(payload, []byte(`data:image\/jpeg;base64,`)) || !bytes.Contains(origPayload, []byte(`data:image\/jpeg;base64,`)) {
		t.Fatal("expected escaped slash sequence in synthetic test payloads")
	}

	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(authID, "codex", []*registry.ModelInfo{{ID: model}})
	t.Cleanup(func() { reg.UnregisterClient(authID) })

	mgr := NewManager(nil, &RoundRobinSelector{}, nil)
	mgr.SetConfig(&internalconfig.Config{})
	mgr.RegisterExecutor(&issue9232StubExecutor{
		id:         "codex",
		streamBody: []byte(`{"type":"response.completed"}`),
		execBody:   []byte(`{"id":"resp_1","status":"completed"}`),
		countBody:  []byte(`{"input_tokens":10}`),
	})
	if _, errReg := mgr.Register(t.Context(), &Auth{
		ID:       authID,
		Provider: "codex",
		Status:   StatusActive,
	}); errReg != nil {
		t.Fatalf("Register() error = %v", errReg)
	}

	headers := http.Header{"Session-Id": []string{"explicit-session-issue9232"}}
	baseReq := cliproxyexecutor.Request{Model: model, Payload: payload}
	baseOpts := cliproxyexecutor.Options{
		Stream:          true,
		SourceFormat:    sdktranslator.FormatOpenAIResponse,
		Headers:         headers,
		OriginalRequest: origPayload,
	}

	streamAlloc := measureIssue9232MinTotalAllocBytes(func() {
		res, errStream := mgr.ExecuteStream(context.Background(), []string{"codex"}, baseReq, baseOpts)
		if errStream != nil {
			t.Fatalf("ExecuteStream() error = %v", errStream)
		}
		for chunk := range res.Chunks {
			if chunk.Err != nil {
				t.Fatalf("ExecuteStream() chunk error = %v", chunk.Err)
			}
		}
	})
	if streamAlloc >= allocLimit {
		t.Fatalf("Codex-only ExecuteStream() allocated %d bytes for %d-byte escaped payload, want < %d bytes", streamAlloc, len(payload), allocLimit)
	}

	execOpts := baseOpts
	execOpts.Stream = false
	execAlloc := measureIssue9232MinTotalAllocBytes(func() {
		if _, errExec := mgr.Execute(context.Background(), []string{"codex"}, baseReq, execOpts); errExec != nil {
			t.Fatalf("Execute() error = %v", errExec)
		}
	})
	if execAlloc >= allocLimit {
		t.Fatalf("Codex-only Execute() allocated %d bytes for %d-byte escaped payload, want < %d bytes", execAlloc, len(payload), allocLimit)
	}

	countAlloc := measureIssue9232MinTotalAllocBytes(func() {
		if _, errCount := mgr.ExecuteCount(context.Background(), []string{"codex"}, baseReq, execOpts); errCount != nil {
			t.Fatalf("ExecuteCount() error = %v", errCount)
		}
	})
	if countAlloc >= allocLimit {
		t.Fatalf("Codex-only ExecuteCount() allocated %d bytes for %d-byte escaped payload, want < %d bytes", countAlloc, len(payload), allocLimit)
	}

	// Verify an after-auth interceptor rewriting a Codex-only request body also skips
	// Antigravity material classification.
	interceptOpts := execOpts
	interceptOpts.RequestAfterAuthInterceptor = func(_ context.Context, _ cliproxyexecutor.RequestAfterAuthInterceptRequest) cliproxyexecutor.RequestAfterAuthInterceptResponse {
		return cliproxyexecutor.RequestAfterAuthInterceptResponse{Body: payload}
	}
	interceptAlloc := measureIssue9232MinTotalAllocBytes(func() {
		if _, errIntercept := mgr.Execute(context.Background(), []string{"codex"}, baseReq, interceptOpts); errIntercept != nil {
			t.Fatalf("Execute(with interceptor) error = %v", errIntercept)
		}
	})
	if interceptAlloc >= allocLimit {
		t.Fatalf("Codex-only Execute() with interceptor allocated %d bytes for %d-byte escaped payload, want < %d bytes", interceptAlloc, len(payload), allocLimit)
	}
}

func TestClassifyAntigravityRequestMaterialEdgeCasesAndOwnership_Issue9232(t *testing.T) {
	const (
		imageCount = 8
		imageBytes = 256 << 10 // 2 MiB inline base64 payload
		allocLimit = 64 << 10
	)

	cases := []struct {
		name         string
		sourceFormat sdktranslator.Format
		payload      []byte
		wantBound    bool
		wantSigned   bool
	}{
		{
			name:         "empty_payload",
			sourceFormat: sdktranslator.FormatOpenAIResponse,
			payload:      nil,
			wantBound:    false,
			wantSigned:   false,
		},
		{
			name:         "whitespace_only",
			sourceFormat: sdktranslator.FormatOpenAIResponse,
			payload:      []byte("   \n\t  "),
			wantBound:    false,
			wantSigned:   false,
		},
		{
			name:         "json_primitive_null",
			sourceFormat: sdktranslator.FormatOpenAIResponse,
			payload:      []byte("null"),
			wantBound:    false,
			wantSigned:   false,
		},
		{
			name:         "malformed_garbage",
			sourceFormat: sdktranslator.FormatOpenAIResponse,
			payload:      []byte("{{{not valid json"),
			wantBound:    false,
			wantSigned:   false,
		},
		{
			name:         "malformed_truncated_after_continuation_token",
			sourceFormat: sdktranslator.FormatAntigravity,
			payload:      []byte(`{"continuationToken":"tok-partial","broken":`),
			wantBound:    true,
			wantSigned:   false,
		},
		{
			name:         "leading_whitespace_before_object",
			sourceFormat: sdktranslator.FormatAntigravity,
			payload:      []byte("  \n\t " + `{"continuation_token":"tok-ws"}`),
			wantBound:    true,
			wantSigned:   false,
		},
		{
			name:         "top_level_array_with_bound_signature",
			sourceFormat: sdktranslator.FormatOpenAIResponse,
			payload:      []byte(`[{"signature":"arr-sig"}]`),
			wantBound:    true,
			wantSigned:   false,
		},
		{
			name:         "keepalive_nested_v1internal",
			sourceFormat: sdktranslator.FormatAntigravity,
			payload:      []byte(`{"request":{"labels":{"prompt_cache_keep_alive":"true"},"contents":[{"role":"user","parts":[{"text":"ping"}]}]}}`),
			wantBound:    true,
			wantSigned:   false,
		},
		{
			name:         "keepalive_flat_request_id",
			sourceFormat: sdktranslator.FormatAntigravity,
			payload:      []byte(`{"labels":{"request_id":"req-keepalive-1"},"contents":[{"role":"user","parts":[{"text":"ping"}]}]}`),
			wantBound:    true,
			wantSigned:   false,
		},
		{
			name:         "keepalive_plus_scrubbable_signature",
			sourceFormat: sdktranslator.FormatAntigravity,
			payload:      []byte(`{"request":{"labels":{"prompt_cache_keep_alive":"true"},"contents":[{"role":"model","parts":[{"thoughtSignature":"sig-scrubbable"}]}]}}`),
			wantBound:    true,
			wantSigned:   true,
		},
		{
			name:         "openai_responses_scrubbable_encrypted_content",
			sourceFormat: sdktranslator.FormatOpenAIResponse,
			payload:      []byte(`{"input":[{"type":"reasoning","encrypted_content":"sig-resp"}]}`),
			wantBound:    false,
			wantSigned:   true,
		},
		{
			name:         "claude_scrubbable_thinking_signature",
			sourceFormat: sdktranslator.FormatClaude,
			payload:      []byte(`{"messages":[{"role":"assistant","content":[{"type":"thinking","signature":"sig-claude"}]}]}`),
			wantBound:    false,
			wantSigned:   true,
		},
		{
			name:         "aicode_bound_signature",
			sourceFormat: sdktranslator.FormatAntigravity,
			payload:      []byte(`{"aicode":{"thoughtSignature":"sig-aicode"}}`),
			wantBound:    true,
			wantSigned:   false,
		},
		{
			name:         "bypass_sentinel_ignored",
			sourceFormat: sdktranslator.FormatAntigravity,
			payload:      []byte(`{"request":{"contents":[{"role":"model","parts":[{"thoughtSignature":"skip_thought_signature_validator"}]}]}}`),
			wantBound:    false,
			wantSigned:   false,
		},
		{
			name:         "large_payload_with_trailing_continuation_token",
			sourceFormat: sdktranslator.FormatOpenAIResponse,
			payload:      buildIssue9232MultimodalResponsesPayload(imageCount, imageBytes, false, `"continuation_token":"tok-large"`),
			wantBound:    true,
			wantSigned:   false,
		},
		{
			name:         "large_payload_with_scrubbable_reasoning_signature",
			sourceFormat: sdktranslator.FormatOpenAIResponse,
			payload: []byte(
				strings.TrimSuffix(string(buildIssue9232MultimodalResponsesPayload(imageCount, imageBytes, false, "")), `]}`) +
					`,{"type":"reasoning","encrypted_content":"sig-large-resp"}]}`,
			),
			wantBound:  false,
			wantSigned: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var gotBound, gotSigned bool
			allocBytes := measureIssue9232MinTotalAllocBytes(func() {
				gotBound, gotSigned = classifyAntigravityRequestMaterialForFormat(tc.sourceFormat, tc.payload)
			})
			if gotBound != tc.wantBound || gotSigned != tc.wantSigned {
				t.Fatalf("classifyAntigravityRequestMaterialForFormat(%q) = (bound=%v, signed=%v), want (bound=%v, signed=%v)",
					tc.sourceFormat, gotBound, gotSigned, tc.wantBound, tc.wantSigned)
			}
			if allocBytes >= allocLimit {
				t.Fatalf("classifyAntigravityRequestMaterialForFormat(%s) allocated %d bytes for %d-byte payload, want < %d bytes",
					tc.name, allocBytes, len(tc.payload), allocLimit)
			}
		})
	}
}

func TestProviderScopedTrackingPreservesFailoverAndOwnership_Issue9232(t *testing.T) {
	t.Run("codex_only_still_tracks_attempted_auths_for_failover", func(t *testing.T) {
		const model = "gpt-5.4-issue9232-codex-failover"
		reg := registry.GetGlobalRegistry()
		for _, id := range []string{"codex-failover-a", "codex-failover-b"} {
			reg.RegisterClient(id, "codex", []*registry.ModelInfo{{ID: model}})
			cid := id
			t.Cleanup(func() { reg.UnregisterClient(cid) })
		}

		mgr := NewManager(nil, &FillFirstSelector{}, nil)
		mgr.SetConfig(&internalconfig.Config{})
		exec := &issue9232StubExecutor{
			id: "codex",
			execFn: func(_ context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
				if auth.ID == "codex-failover-a" {
					return cliproxyexecutor.Response{}, &Error{HTTPStatus: http.StatusTooManyRequests, Message: "quota exceeded"}
				}
				return cliproxyexecutor.Response{Payload: []byte(`{"status":"completed"}`)}, nil
			},
		}
		mgr.RegisterExecutor(exec)
		for _, id := range []string{"codex-failover-a", "codex-failover-b"} {
			if _, errReg := mgr.Register(t.Context(), &Auth{ID: id, Provider: "codex", Status: StatusActive}); errReg != nil {
				t.Fatalf("Register(%s) error = %v", id, errReg)
			}
		}

		resp, errExec := mgr.Execute(context.Background(), []string{"codex"}, cliproxyexecutor.Request{
			Model:   model,
			Payload: []byte(`{"continuationToken":"not-antigravity","input":[]}`),
		}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse})
		if errExec != nil {
			t.Fatalf("Execute() error = %v", errExec)
		}
		if string(resp.Payload) != `{"status":"completed"}` {
			t.Fatalf("Execute() payload = %s", string(resp.Payload))
		}
		calls := exec.snapshotExecCalls()
		if len(calls) != 2 || calls[0] != "codex-failover-a" || calls[1] != "codex-failover-b" {
			t.Fatalf("codex failover calls = %v, want [codex-failover-a codex-failover-b]", calls)
		}
	})

	t.Run("mixed_antigravity_bound_payload_still_blocks_cross_account_replay", func(t *testing.T) {
		const model = "claude-sonnet-5-5-issue9232-bound"
		reg := registry.GetGlobalRegistry()
		for _, id := range []string{"ag-bound-a", "ag-bound-b"} {
			reg.RegisterClient(id, "antigravity", []*registry.ModelInfo{{ID: model}})
			cid := id
			t.Cleanup(func() { reg.UnregisterClient(cid) })
		}

		mgr := NewManager(nil, &FillFirstSelector{}, nil)
		mgr.SetConfig(&internalconfig.Config{})
		agExec := &issue9232StubExecutor{
			id:        "antigravity",
			scrubbing: true,
			execFn: func(_ context.Context, _ *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
				return cliproxyexecutor.Response{}, &Error{HTTPStatus: http.StatusTooManyRequests, Message: "quota exceeded"}
			},
		}
		mgr.RegisterExecutor(agExec)
		mgr.RegisterExecutor(&issue9232StubExecutor{id: "codex"})
		for _, id := range []string{"ag-bound-a", "ag-bound-b"} {
			if _, errReg := mgr.Register(t.Context(), &Auth{
				ID:       id,
				Provider: "antigravity",
				Status:   StatusActive,
				Metadata: map[string]any{"refresh_token": "rt-" + id, "access_token": "at-" + id},
			}); errReg != nil {
				t.Fatalf("Register(%s) error = %v", id, errReg)
			}
		}

		boundPayload := []byte(`{"aicode":{"thoughtSignature":"bound-sig-issue9232"}}`)
		_, errExec := mgr.Execute(context.Background(), []string{"codex", "antigravity"}, cliproxyexecutor.Request{
			Model:   model,
			Payload: boundPayload,
		}, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatAntigravity,
			OriginalRequest: boundPayload,
		})
		if errExec == nil {
			t.Fatal("Execute() error = nil, want quota error without cross-account replay")
		}
		calls := agExec.snapshotExecCalls()
		if len(calls) != 1 || calls[0] != "ag-bound-a" {
			t.Fatalf("bound antigravity calls = %v, want single attempt [ag-bound-a]", calls)
		}
	})

	t.Run("mixed_antigravity_scrubbable_signed_payload_allows_scrubbing_failover", func(t *testing.T) {
		const model = "claude-sonnet-5-5-issue9232-signed"
		reg := registry.GetGlobalRegistry()
		for _, id := range []string{"ag-signed-a", "ag-signed-b"} {
			reg.RegisterClient(id, "antigravity", []*registry.ModelInfo{{ID: model}})
			cid := id
			t.Cleanup(func() { reg.UnregisterClient(cid) })
		}

		mgr := NewManager(nil, &FillFirstSelector{}, nil)
		mgr.SetConfig(&internalconfig.Config{})
		agExec := &issue9232StubExecutor{
			id:        "antigravity",
			scrubbing: true,
			execFn: func(_ context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
				if auth.ID == "ag-signed-a" {
					return cliproxyexecutor.Response{}, &Error{HTTPStatus: http.StatusTooManyRequests, Message: "quota exceeded"}
				}
				return cliproxyexecutor.Response{Payload: []byte(`{"status":"completed"}`)}, nil
			},
		}
		mgr.RegisterExecutor(agExec)
		mgr.RegisterExecutor(&issue9232StubExecutor{id: "codex"})
		for _, id := range []string{"ag-signed-a", "ag-signed-b"} {
			if _, errReg := mgr.Register(t.Context(), &Auth{
				ID:       id,
				Provider: "antigravity",
				Status:   StatusActive,
				Metadata: map[string]any{"refresh_token": "rt-" + id, "access_token": "at-" + id},
			}); errReg != nil {
				t.Fatalf("Register(%s) error = %v", id, errReg)
			}
		}

		signedPayload := []byte(`{"input":[{"type":"reasoning","encrypted_content":"scrubbable-sig-issue9232"}]}`)
		resp, errExec := mgr.Execute(context.Background(), []string{"codex", "antigravity"}, cliproxyexecutor.Request{
			Model:   model,
			Payload: signedPayload,
		}, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatOpenAIResponse,
			OriginalRequest: signedPayload,
		})
		if errExec != nil {
			t.Fatalf("Execute() error = %v", errExec)
		}
		if string(resp.Payload) != `{"status":"completed"}` {
			t.Fatalf("Execute() payload = %s", string(resp.Payload))
		}
		calls := agExec.snapshotExecCalls()
		if len(calls) != 2 || calls[0] != "ag-signed-a" || calls[1] != "ag-signed-b" {
			t.Fatalf("scrubbable signed antigravity calls = %v, want [ag-signed-a ag-signed-b]", calls)
		}
	})

	t.Run("home_mode_classifies_eagerly_without_payload_copy", func(t *testing.T) {
		const (
			imageCount = 8
			imageBytes = 256 << 10 // 2 MiB inline base64 payload
			allocLimit = 64 << 10
		)
		homeMgr := NewManager(nil, &RoundRobinSelector{}, nil)
		homeMgr.SetConfig(&internalconfig.Config{Home: internalconfig.HomeConfig{Enabled: true}})
		largeBoundPayload := buildIssue9232MultimodalResponsesPayload(imageCount, imageBytes, false, `"continuation_token":"tok-home"`)

		var ctx context.Context
		allocBytes := measureIssue9232MinTotalAllocBytes(func() {
			ctx = homeMgr.withRequestCredentialTrackingForProviders(
				context.Background(),
				[]string{"home"},
				cliproxyexecutor.Request{Model: "gpt-5.4", Payload: largeBoundPayload},
				cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse},
			)
		})
		attempts := requestAttemptedAuthsFromContext(ctx)
		if attempts == nil || !attempts.boundRequestMaterial || attempts.allowOrdinaryFailover || attempts.skipAntigravityMaterial {
			t.Fatalf("home mode tracking state = %+v, want bound=true allowOrdinary=false skip=false", attempts)
		}
		if allocBytes >= allocLimit {
			t.Fatalf("home mode tracking allocated %d bytes for %d-byte payload, want < %d bytes", allocBytes, len(largeBoundPayload), allocLimit)
		}
	})

	t.Run("reused_skipped_context_upgrades_when_delegating_to_antigravity", func(t *testing.T) {
		const model = "claude-sonnet-5-5-issue9232-nested-upgrade"
		reg := registry.GetGlobalRegistry()
		for _, id := range []string{"ag-nested-a", "ag-nested-b"} {
			reg.RegisterClient(id, "antigravity", []*registry.ModelInfo{{ID: model}})
			cid := id
			t.Cleanup(func() { reg.UnregisterClient(cid) })
		}
		reg.RegisterClient("custom-outer-auth", "codex", []*registry.ModelInfo{{ID: model}})
		t.Cleanup(func() { reg.UnregisterClient("custom-outer-auth") })

		mgr := NewManager(nil, &FillFirstSelector{}, nil)
		mgr.SetConfig(&internalconfig.Config{})

		agExec := &issue9232StubExecutor{
			id:        "antigravity",
			scrubbing: true,
			execFn: func(_ context.Context, _ *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
				return cliproxyexecutor.Response{}, &Error{HTTPStatus: http.StatusTooManyRequests, Message: "quota exceeded"}
			},
		}
		outerExec := &issue9232StubExecutor{
			id: "codex",
			execFn: func(ctx context.Context, _ *Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
				// Simulate a non-Antigravity executor delegating to Manager.Execute with
				// Antigravity using the same request context.
				return mgr.Execute(ctx, []string{"antigravity"}, req, opts)
			},
		}
		mgr.RegisterExecutor(agExec)
		mgr.RegisterExecutor(outerExec)

		if _, errReg := mgr.Register(t.Context(), &Auth{ID: "custom-outer-auth", Provider: "codex", Status: StatusActive}); errReg != nil {
			t.Fatalf("Register(custom-outer-auth) error = %v", errReg)
		}
		for _, id := range []string{"ag-nested-a", "ag-nested-b"} {
			if _, errReg := mgr.Register(t.Context(), &Auth{
				ID:       id,
				Provider: "antigravity",
				Status:   StatusActive,
				Metadata: map[string]any{"refresh_token": "rt-" + id, "access_token": "at-" + id},
			}); errReg != nil {
				t.Fatalf("Register(%s) error = %v", id, errReg)
			}
		}

		boundPayload := []byte(`{"aicode":{"thoughtSignature":"bound-sig-nested"}}`)
		// Case A: an outer non-Antigravity executor already committed its credential and
		// delegates with the same context to Antigravity; upgrading must classify the
		// bound payload and block cross-provider replay before calling Antigravity.
		_, errDelegated := mgr.Execute(context.Background(), []string{"codex"}, cliproxyexecutor.Request{
			Model:   model,
			Payload: boundPayload,
		}, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatAntigravity,
			OriginalRequest: boundPayload,
		})
		if errDelegated == nil {
			t.Fatal("delegated Execute() error = nil, want cross-provider replay rejection")
		}
		if calls := agExec.snapshotExecCalls(); len(calls) != 0 {
			t.Fatalf("delegated antigravity calls after committed outer credential = %v, want none", calls)
		}

		// Case B: a pre-initialized skipped context (before any credential commit) enters
		// an Antigravity route; upgrading must preserve prior attempted auths, classify
		// bound material to block failover to ag-nested-b, and re-enable tightening.
		skippedCtx := mgr.withRequestCredentialTrackingForProviders(
			context.Background(),
			[]string{"codex"},
			cliproxyexecutor.Request{Model: model, Payload: boundPayload},
			cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatAntigravity},
		)
		recordRequestAttemptedAuth(skippedCtx, "custom-outer-auth")
		_, errUpgraded := mgr.Execute(skippedCtx, []string{"antigravity"}, cliproxyexecutor.Request{
			Model:   model,
			Payload: boundPayload,
		}, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatAntigravity,
			OriginalRequest: boundPayload,
		})
		if errUpgraded == nil {
			t.Fatal("upgraded Execute() error = nil, want quota error without cross-account replay")
		}
		if calls := agExec.snapshotExecCalls(); len(calls) != 1 || calls[0] != "ag-nested-a" {
			t.Fatalf("upgraded antigravity calls = %v, want single attempt [ag-nested-a]", calls)
		}
		attempts := requestAttemptedAuthsFromContext(skippedCtx)
		if attempts == nil || attempts.skipAntigravityMaterial || !attempts.boundRequestMaterial || attempts.allowOrdinaryFailover {
			t.Fatalf("upgraded tracking state = %+v, want skip=false bound=true allowOrdinary=false", attempts)
		}
		attempts.mu.Lock()
		_, hasOuter := attempts.ids["custom-outer-auth"]
		attempts.mu.Unlock()
		if !hasOuter {
			t.Fatalf("upgraded tracking lost previously recorded attempted auth %q", "custom-outer-auth")
		}

		// Case C: an unbound skipped context upgraded on an Antigravity route must
		// re-enable tightenAntigravityRequestMaterial for post-interceptor rewrites.
		unboundSkippedCtx := mgr.withRequestCredentialTrackingForProviders(
			context.Background(),
			[]string{"codex"},
			cliproxyexecutor.Request{Model: model, Payload: []byte(`{"input":[]}`)},
			cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse},
		)
		recordRequestAttemptedAuth(unboundSkippedCtx, "custom-outer-auth")
		upgradedUnboundCtx := mgr.withRequestCredentialTrackingForProviders(
			unboundSkippedCtx,
			[]string{"antigravity"},
			cliproxyexecutor.Request{Model: model, Payload: []byte(`{"input":[]}`)},
			cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse},
		)
		unboundAttempts := requestAttemptedAuthsFromContext(upgradedUnboundCtx)
		if unboundAttempts == nil || unboundAttempts.skipAntigravityMaterial || unboundAttempts.soleID() != "custom-outer-auth" {
			t.Fatalf("upgraded unbound state = %+v (soleID=%q), want skip=false and preserved soleID", unboundAttempts, unboundAttempts.soleID())
		}
		tightenAntigravityRequestMaterial(upgradedUnboundCtx, sdktranslator.FormatAntigravity, boundPayload)
		if !unboundAttempts.boundRequestMaterial || unboundAttempts.allowOrdinaryFailover {
			t.Fatalf("tightenAntigravityRequestMaterial() after upgrade did not tighten restrictions: %+v", unboundAttempts)
		}
	})
}
