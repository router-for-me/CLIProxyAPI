package openai

import (
	"context"
	"net/http"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/interfaces"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

const overloadWithNestedRetryAfter = `{"error":{"message":"Our servers are currently overloaded. Please try again later.","type":"service_unavailable_error","param":null,"code":"server_is_overloaded","headers":{"retry-after":"344","retry-after-ms":"344000"}},"sequence_number":3}`

func TestBuildResponsesWebsocketErrorPayloadDropsNestedRetryAfterWhenSiblingCredentialReady(t *testing.T) {
	const model = "overload-nested-retry-after-model"
	modelRegistry := registry.GetGlobalRegistry()
	for _, id := range []string{"overload-a", "overload-b"} {
		modelRegistry.RegisterClient(id, "codex", []*registry.ModelInfo{{ID: model}})
	}
	t.Cleanup(func() {
		modelRegistry.UnregisterClient("overload-a")
		modelRegistry.UnregisterClient("overload-b")
	})

	ctx := context.Background()
	manager := coreauth.NewManager(nil, nil, nil)
	manager.RegisterExecutor(&homeCallbackStreamExecutor{provider: "codex"})
	for _, id := range []string{"overload-a", "overload-b"} {
		if _, err := manager.Register(ctx, &coreauth.Auth{ID: id, Provider: "codex", Status: coreauth.StatusActive}); err != nil {
			t.Fatalf("Register(%s) error = %v", id, err)
		}
	}

	upstreamErr := websocketHintTestError{status: http.StatusBadGateway, msg: overloadWithNestedRetryAfter}
	annotated := manager.AnnotateMidStreamOverloadRetryAfter(ctx, []string{"codex"}, model, coreexecutor.Options{}, "overload-a", upstreamErr)
	if !coreauth.HasTrustedRetryDeadline(annotated) {
		t.Fatalf("expected pool reconciliation to own Retry-After when overload-b is ready; got %T", annotated)
	}

	payload, errBuild := buildResponsesWebsocketErrorPayload(&interfaces.ErrorMessage{StatusCode: http.StatusBadGateway, Error: annotated})
	if errBuild != nil {
		t.Fatalf("buildResponsesWebsocketErrorPayload() error = %v", errBuild)
	}
	for _, path := range []string{"headers.retry-after", "headers.Retry-After", "error.headers.retry-after", "error.headers.retry-after-ms"} {
		if got := ojson.GetBytesNoCopy(payload, path); got.Exists() {
			t.Fatalf("%s = %q leaked a failed credential's Retry-After (%s)", path, got.String(), payload)
		}
	}
	if got := ojson.GetBytesNoCopy(payload, "error.code").String(); got != "server_is_overloaded" {
		t.Fatalf("error.code = %q, want server_is_overloaded (%s)", got, payload)
	}
}

func reconcileRetryAfterForTest(t *testing.T, errObj string, trusted http.Header) []byte {
	t.Helper()
	doc := ojson.NewDoc([]byte(`{"type":"error"}`))
	if err := doc.SetRawBytes("error", []byte(errObj)); err != nil {
		t.Fatalf("SetRawBytes() error = %v", err)
	}
	if err := reconcileResponsesWebsocketErrorRetryAfterDoc(doc, []byte(errObj), trusted); err != nil {
		t.Fatalf("reconcileResponsesWebsocketErrorRetryAfterDoc() error = %v", err)
	}
	return doc.Bytes()
}

func TestReconcileResponsesWebsocketErrorRetryAfterDoc(t *testing.T) {
	const errObj = `{"code":"server_is_overloaded","headers":{"retry-after":"344","retry-after-ms":"344000","x-request-id":"req-1"}}`

	suppressed := reconcileRetryAfterForTest(t, errObj, nil)
	if ojson.GetBytesNoCopy(suppressed, "error.headers.retry-after").Exists() || ojson.GetBytesNoCopy(suppressed, "error.headers.retry-after-ms").Exists() {
		t.Fatalf("retry-after not removed: %s", suppressed)
	}
	if got := ojson.GetBytesNoCopy(suppressed, "error.headers.x-request-id").String(); got != "req-1" {
		t.Fatalf("x-request-id = %q, want req-1 (%s)", got, suppressed)
	}

	clamped := reconcileRetryAfterForTest(t, errObj, http.Header{"Retry-After": {"12"}, "Retry-After-Ms": {"12000"}})
	if got := ojson.GetBytesNoCopy(clamped, "error.headers.retry-after").String(); got != "12" {
		t.Fatalf("retry-after = %q, want 12 (%s)", got, clamped)
	}
	if got := ojson.GetBytesNoCopy(clamped, "error.headers.retry-after-ms").String(); got != "12000" {
		t.Fatalf("retry-after-ms = %q, want 12000 (%s)", got, clamped)
	}

	onlyRetry := reconcileRetryAfterForTest(t, `{"headers":{"Retry-After":"344"}}`, nil)
	if ojson.GetBytesNoCopy(onlyRetry, "error.headers").Exists() {
		t.Fatalf("empty headers object should be removed: %s", onlyRetry)
	}
}
