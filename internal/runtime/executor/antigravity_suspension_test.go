package executor

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestAntigravitySuspension403IsCredentialScopedWithoutTOSPause(t *testing.T) {
	const errorInfo = `"@type":"type.googleapis.com/google.rpc.ErrorInfo"`
	bodies := map[string]string{
		"enforcement id without recognized reason (array-wrapped)": `[{"error":{"code":403,"status":"PERMISSION_DENIED","message":"suspended","details":[{` + errorInfo + `,"reason":"SOMETHING_NEW","metadata":{"service_suspended_enforcement_id":"enf-123"}}]}}]`,
		"enforcement id without reason (object)":                   `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"suspended","details":[{` + errorInfo + `,"metadata":{"service_suspended_enforcement_id":"enf-123"}}]}}`,
		"SERVICE_SUSPENDED (array-wrapped)":                        `[{"error":{"code":403,"status":"PERMISSION_DENIED","message":"suspended","details":[{` + errorInfo + `,"reason":"SERVICE_SUSPENDED"}]}}]`,
	}
	payload := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
	for name, body := range bodies {
		for _, stream := range []bool{false, true} {
			mode := "execute"
			if stream {
				mode = "stream"
			}
			t.Run(name+"/"+mode, func(t *testing.T) {
				resetAntigravityCreditsRetryState()
				t.Cleanup(resetAntigravityCreditsRetryState)
				sleeps := installFakeTPUSleeper(t, nil)

				var attempts atomic.Int32
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					_, _ = io.ReadAll(r.Body)
					attempts.Add(1)
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusForbidden)
					_, _ = w.Write([]byte(body))
				}))
				defer server.Close()

				exec := NewAntigravityExecutor(&config.Config{})
				auth := newIssue7882Auth("suspension-"+mode, server.URL)
				t.Cleanup(func() { closeAntigravityAuthIdleTransports(auth) })

				req := cliproxyexecutor.Request{Model: "gemini-4-argon", Payload: payload}
				opts := cliproxyexecutor.Options{
					SourceFormat:   sdktranslator.FormatAntigravity,
					ResponseFormat: sdktranslator.FormatAntigravity,
					Stream:         stream,
				}
				var errRun error
				if stream {
					_, errRun = exec.ExecuteStream(context.Background(), auth, req, opts)
				} else {
					_, errRun = exec.Execute(context.Background(), auth, req, opts)
				}
				var got statusErr
				if !errors.As(errRun, &got) {
					t.Fatalf("error = %#v, want statusErr", errRun)
				}
				if got.code != http.StatusForbidden || !got.IsCredentialScoped() || got.IsRequestStop() || got.tosViolation {
					t.Fatalf("err = %+v, want 403 credentialScoped without requestStop/tosViolation", got)
				}
				if attempts.Load() != 1 || len(*sleeps) != 0 {
					t.Fatalf("attempts=%d sleeps=%v, want 1 attempt and no sleeps", attempts.Load(), *sleeps)
				}
				if _, paused := antigravityTOSPauseUntil.Load(antigravityTOSPauseKey(auth)); paused {
					t.Fatal("suspension armed the pool-wide TOS pause")
				}
			})
		}
	}
}
