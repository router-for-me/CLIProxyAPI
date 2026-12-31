package helps

import (
	"bytes"
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/signature/signaturetest"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestGoogleUltraThoughtReplayScope(t *testing.T) {
	ctx := usage.WithAPIKey(context.Background(), "fixture-caller")
	req := cliproxyexecutor.Request{Payload: []byte(`{"prompt_cache_key":"fixture-session","input":[]}`)}
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse, Metadata: map[string]any{cliproxyexecutor.ExecutionSessionMetadataKey: "connection-one"}}
	cache := NewGoogleUltraThoughtReplayCache()
	prepare := func(ctx context.Context, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, authID, credential, model string) *GoogleUltraThoughtReplay {
		return cache.Prepare(ctx, nil, req, opts, authID, credential, "https://fixture.invalid", model)
	}
	original := prepare(ctx, req, opts, "account-1", "credential-1", "model-1")
	if original == nil {
		t.Fatal("stable authenticated session was not recognized")
	}
	filtered := opts
	filtered.PayloadSnapshot = &config.PayloadConfig{Filter: []config.PayloadFilterRule{{
		Models: []config.PayloadModelRule{{Name: "model-1"}}, Params: []string{"model"},
	}}}
	if prepare(ctx, req, filtered, "account-1", "credential-1", "model-1") != nil {
		t.Fatal("replay allowed despite a runtime model filter")
	}
	opts.Metadata[cliproxyexecutor.ExecutionSessionMetadataKey] = "connection-two"
	if next := prepare(ctx, req, opts, "account-1", "credential-1", "model-1"); next == nil || next.scope != original.scope {
		t.Fatal("connection-local identity split stable session")
	}
	for _, tc := range []struct {
		name     string
		ctx      context.Context
		req      cliproxyexecutor.Request
		opts     cliproxyexecutor.Options
		auth     string
		cred     string
		model    string
		wantSkip bool
	}{
		{name: "caller", ctx: usage.WithAPIKey(context.Background(), "other-caller"), req: req, opts: opts, auth: "account-1", cred: "credential-1", model: "model-1"},
		{name: "session", ctx: ctx, req: cliproxyexecutor.Request{Payload: []byte(`{"prompt_cache_key":"other-session"}`)}, opts: opts, auth: "account-1", cred: "credential-1", model: "model-1"},
		{name: "credential id", ctx: ctx, req: req, opts: opts, auth: "account-2", cred: "credential-1", model: "model-1"},
		{name: "replaced credential", ctx: ctx, req: req, opts: opts, auth: "account-1", cred: "credential-2", model: "model-1"},
		{name: "model", ctx: ctx, req: req, opts: opts, auth: "account-1", cred: "credential-1", model: "model-2"},
		{name: "anonymous", ctx: context.Background(), req: req, opts: opts, auth: "account-1", cred: "credential-1", model: "model-1", wantSkip: true},
		{name: "missing session", ctx: ctx, req: cliproxyexecutor.Request{Payload: []byte(`{"input":[],"metadata":{"user_id":"generic-user"}}`)}, opts: opts, auth: "account-1", cred: "credential-1", model: "model-1", wantSkip: true},
		{name: "only request id", ctx: ctx, req: cliproxyexecutor.Request{Payload: []byte(`{"input":[]}`)}, opts: cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse, Headers: http.Header{"X-Client-Request-Id": {"request-only"}}}, auth: "account-1", cred: "credential-1", model: "model-1", wantSkip: true},
		{name: "missing credential", ctx: ctx, req: req, opts: opts, auth: "account-1", model: "model-1", wantSkip: true},
		{name: "missing account", ctx: ctx, req: req, opts: opts, cred: "credential-1", model: "model-1", wantSkip: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			replay := prepare(tc.ctx, tc.req, tc.opts, tc.auth, tc.cred, tc.model)
			if tc.wantSkip {
				if replay != nil {
					t.Fatal("unsafe replay scope")
				}
			} else if replay == nil || replay.scope == original.scope {
				t.Fatal("replay scope was not isolated")
			}
		})
	}
}

func TestGoogleUltraThoughtReplayMatchesOrderedCallsAndExpires(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	cache := newGoogleUltraThoughtReplayCache(2, time.Minute, func() time.Time { return now })
	replay := &GoogleUltraThoughtReplay{cache: cache, scope: "fixture-scope"}
	sigA, sigB := signaturetest.GeminiTinkEnvelope(11), signaturetest.GeminiTinkEnvelope(12)
	output := ojson.Parse(`{"status":"completed","output":[{"type":"reasoning","encrypted_content":"` + sigA + `","summary":[]},{"type":"function_call","call_id":"call-a","name":"title","arguments":"{\"a\":1,\"b\":2}"},{"type":"reasoning","encrypted_content":"` + sigB + `","summary":[]},{"type":"function_call","call_id":"call-b","name":"other","arguments":"{}"}]}`)
	replay.ObserveInteractions([]byte(`{"event_type":"step.start","step":{"type":"function_call","id":"call-a"}}`))
	replay.ObserveInteractions([]byte(`{"event_type":"step.start","step":{"type":"function_call","id":"call-b"}}`))
	replay.ObserveInteractions([]byte(`{"event_type":"interaction.completed","interaction":{"status":"requires_action"}}`))
	replay.RecordCompleted(output)
	input := []byte(`{"input":[{"role":"user","content":"fixture"},{"type":"function_call","call_id":"call-a","name":"title","arguments":"{\"b\":2,\"a\":1}"},{"type":"function_call","call_id":"call-b","name":"other","arguments":"{}"},{"type":"function_call_output","call_id":"call-a","output":"ok"},{"type":"function_call_output","call_id":"call-b","output":"ok"}]}`)
	got := replay.Restore(input)
	if ojson.GetBytesNoCopy(got, "input.1.encrypted_content").String() != sigA || ojson.GetBytesNoCopy(got, "input.3.encrypted_content").String() != sigB || ojson.GetBytesNoCopy(got, "input.2.call_id").String() != "call-a" || ojson.GetBytesNoCopy(got, "input.4.call_id").String() != "call-b" {
		t.Fatal("thoughts were not restored in call order")
	}
	if again := replay.Restore(got); !bytes.Equal(again, got) {
		t.Fatal("explicit thoughts duplicated")
	}
	for _, bad := range []string{
		`{"input":[{"type":"function_call","call_id":"call-a","name":"title","arguments":"{\"a\":9,\"b\":2}"},{"type":"function_call_output","call_id":"call-a","output":"ok"}]}`,
		`{"input":[{"type":"function_call","call_id":"call-a","name":"renamed","arguments":"{\"a\":1,\"b\":2}"},{"type":"function_call_output","call_id":"call-a","output":"ok"}]}`,
		`{"input":[{"type":"function_call","call_id":"unknown","name":"title","arguments":"{\"a\":1,\"b\":2}"},{"type":"function_call_output","call_id":"unknown","output":"ok"}]}`,
		`{"input":[{"type":"function_call","call_id":"call-a","name":"title","arguments":"{\"a\":1,\"b\":2}"}]}`,
		`{"input":[{"type":"reasoning","encrypted_content":"explicit"},{"type":"function_call","call_id":"call-a","name":"title","arguments":"{\"a\":1,\"b\":2}"},{"type":"function_call_output","call_id":"call-a","output":"ok"}]}`,
		`{"input":[{"type":"function_call","call_id":"call-a","name":"title","arguments":"{\"a\":1,\"b\":2}"},{"role":"user","content":"different turn"},{"type":"function_call_output","call_id":"call-a","output":"ok"}]}`,
		`{"input":[{"type":"function_call","call_id":"call-a","name":"title","arguments":"{\"a\":0,\"a\":1,\"b\":2}"},{"type":"function_call_output","call_id":"call-a","output":"ok"}]}`,
		`{"input":[{"type":"function_call","call_id":"call-a","name":"title","arguments":"{\"a\":1,\"b\":2}"},{"type":"function_call_output","call_id":"call-a","call_id":"another-call","output":"ok"}]}`,
		`{"input":[{"type":"function_call","call_id":"call-a","name":"title","arguments":"{\"a\":1,\"b\":2}"},{"type":"function_call_output","call_id":"call-a","output":"ok"},{"type":"function_call_output","call_id":"call-a","output":"other"}]}`,
	} {
		if !bytes.Equal(replay.Restore([]byte(bad)), []byte(bad)) {
			t.Fatal("unsafe history was modified")
		}
	}
	other := &GoogleUltraThoughtReplay{cache: cache, scope: "other-scope"}
	if !bytes.Equal(other.Restore(input), input) {
		t.Fatal("foreign scope replayed")
	}
	now = now.Add(time.Minute)
	if !bytes.Equal(replay.Restore(input), input) {
		t.Fatal("expired entries replayed")
	}
}

func TestGoogleUltraThoughtReplayBoundedParallelGroup(t *testing.T) {
	cache := newGoogleUltraThoughtReplayCache(1, time.Minute, time.Now)
	replay := &GoogleUltraThoughtReplay{cache: cache, scope: "fixture-scope"}
	sigA, sigB := signaturetest.GeminiTinkEnvelope(21), signaturetest.GeminiTinkEnvelope(22)
	replay.ObserveInteractions([]byte(`{"status":"requires_action","steps":[{"type":"function_call","id":"call-a"},{"type":"function_call","id":"call-b"}]}`))
	replay.RecordCompleted(ojson.Parse(`{"status":"completed","output":[{"type":"reasoning","encrypted_content":"` + sigA + `"},{"type":"reasoning","encrypted_content":"` + sigB + `"},{"type":"function_call","call_id":"call-a","name":"title","arguments":"{}"},{"type":"function_call","call_id":"call-b","name":"title","arguments":"{}"}]}`))
	input := []byte(`{"input":[{"type":"function_call","call_id":"call-a","name":"title","arguments":"{}"},{"type":"function_call","call_id":"call-b","name":"title","arguments":"{}"},{"type":"function_call_output","call_id":"call-a","output":"ok"},{"type":"function_call_output","call_id":"call-b","output":"ok"}]}`)
	got := replay.Restore(input)
	if ojson.GetBytesNoCopy(got, "input.0.encrypted_content").String() != sigA || ojson.GetBytesNoCopy(got, "input.1.encrypted_content").String() != sigB || ojson.GetBytesNoCopy(got, "input.2.call_id").String() != "call-a" {
		t.Fatal("parallel call thought order changed")
	}
	partial := []byte(`{"input":[{"type":"function_call","call_id":"call-a","name":"title","arguments":"{}"},{"type":"function_call_output","call_id":"call-a","output":"ok"}]}`)
	if !bytes.Equal(replay.Restore(partial), partial) {
		t.Fatal("partial parallel group was replayed")
	}
	replay.ObserveInteractions([]byte(`{"status":"requires_action","steps":[{"type":"function_call","id":"call-c"}]}`))
	replay.RecordCompleted(ojson.Parse(`{"status":"completed","output":[{"type":"reasoning","encrypted_content":"` + sigA + `"},{"type":"function_call","call_id":"call-c","name":"title","arguments":"{}"}]}`))
	if cache.entries.Len() != 1 || !bytes.Equal(replay.Restore(input), input) {
		t.Fatal("cache capacity did not evict the previous group")
	}
}

func TestGoogleUltraThoughtReplayRequiresNativeCallAndSuccessfulCompletion(t *testing.T) {
	cache := NewGoogleUltraThoughtReplayCache()
	sig := signaturetest.GeminiTinkEnvelope(42)
	response := ojson.Parse(`{"status":"completed","output":[{"type":"reasoning","encrypted_content":"` + sig + `","summary":[]},{"type":"function_call","call_id":"call-fixture","name":"title","arguments":"{}"}]}`)
	input := []byte(`{"input":[{"type":"function_call","call_id":"call-fixture","name":"title","arguments":"{}"},{"type":"function_call_output","call_id":"call-fixture","output":"ok"}]}`)
	for _, frames := range [][]string{
		{`{"event_type":"step.start","step":{"type":"function_call","id":"call-fixture"}}`},
		{`{"event_type":"interaction.completed","interaction":{"status":"requires_action"}}`},
		{`{"event_type":"step.start","step":{"type":"function_call","id":"call-fixture"}}`, `{"event_type":"interaction.completed","interaction":{"status":"incomplete"}}`},
	} {
		replay := &GoogleUltraThoughtReplay{cache: cache, scope: "fixture-scope"}
		for _, frame := range frames {
			replay.ObserveInteractions([]byte(frame))
		}
		replay.RecordCompleted(response)
		if !bytes.Equal(replay.Restore(input), input) {
			t.Fatal("unsuccessful or unverified response was cached")
		}
	}
}
