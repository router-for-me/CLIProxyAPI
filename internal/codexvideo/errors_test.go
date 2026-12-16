package codexvideo

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
)

func TestVideoCredentialFailureScope(t *testing.T) {
	for _, code := range []int{401, 429} {
		for _, stage := range []string{"create", "finalize", "inference", "view"} {
			tr := &fakeTransport{handle: func(req recordedRequest, _ int) *http.Response {
				if (stage == "create" && req.URL == filesURL) || (stage == "finalize" && strings.HasSuffix(req.URL, "/uploaded")) || (stage == "view" && req.URL == mcpURL) {
					return response(code, "application/json", `{"detail":"sensitive"}`)
				}
				switch {
				case req.URL == filesURL:
					return response(200, "application/json", `{"file_id":"file_test","upload_url":"https://acct.blob.core.windows.net/video"}`)
				case req.Method == "PUT":
					return response(201, "", "")
				case strings.HasSuffix(req.URL, "/uploaded"):
					return response(200, "application/json", `{"status":"success","download_url":"https://example.invalid/video"}`)
				default:
					t.Fatalf("unexpected request in stage %s", stage)
					return nil
				}
			}}
			remote := Remote{Token: "fixture", AccountID: "test", Client: &http.Client{Transport: tr}}
			_, err := runVideoFixture(WithFile(t.Context(), "file-control", []byte("control")), []byte(requestBody), remote, func([]byte) ([]byte, error) {
				if stage == "inference" {
					return nil, syntheticFailure(code)
				}
				return []byte(callBody), nil
			})
			status, ok := errors.AsType[upstreamStatus](err)
			if !ok || status.StatusCode() != code || status.IsRequestScoped() != (stage != "create") || status.IsRequestStop() != (stage != "create") || strings.Contains(err.Error(), "sensitive") {
				t.Errorf("stage %s code %d got %#v", stage, code, err)
			}
		}
	}
}

type syntheticFailure int

func (e syntheticFailure) StatusCode() int { return int(e) }
func (syntheticFailure) Error() string     { return "sensitive" }
func TestVideoFailureCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if !errors.Is(videoFailure(ctx, nil), context.Canceled) {
		t.Fatal("lost cancellation")
	}
}
