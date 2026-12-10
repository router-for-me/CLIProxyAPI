package store

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/codex"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func TestRefreshProbeRecoversFromTransientOutage(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if n == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if n == 3 {
			w.WriteHeader(http.StatusPreconditionFailed)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	store, errNew := NewObjectTokenStore(ObjectStoreConfig{Endpoint: strings.TrimPrefix(server.URL, "http://"), Bucket: "test-bucket", AccessKey: "synthetic", SecretKey: "synthetic", Region: "us-east-1", PathStyle: true, LocalRoot: t.TempDir()})
	if errNew != nil {
		t.Fatal(errNew)
	}
	ctx := context.Background()
	if claimed, errClaim := store.RefreshClaim(ctx, strings.Repeat("a", 64)); errClaim == nil || claimed {
		t.Fatal("expected first transient failure to fail closed")
	}
	claimed, errClaim := store.RefreshClaim(ctx, strings.Repeat("b", 64))
	if errClaim != nil || !claimed {
		t.Fatalf("healthy backend cannot recover even with new authorization: claimed=%v error=%v HTTP calls=%d", claimed, errClaim, calls.Load())
	}
}

func TestRefreshProbeFailureIsPreSend(t *testing.T) {
	tests := []struct {
		name    string
		handler http.HandlerFunc
	}{
		{
			name: "http_400_rejected_conditional_put",
			handler: func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPut && r.Header.Get("If-None-Match") != "" {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				w.WriteHeader(http.StatusOK)
			},
		},
		{
			name: "ignored_conditional_header",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusOK)
			},
		},
		{
			name: "second_probe_put_fails",
			handler: func() http.HandlerFunc {
				var puts atomic.Int32
				return func(w http.ResponseWriter, r *http.Request) {
					if r.Method == http.MethodPut && puts.Add(1)%2 == 0 {
						w.WriteHeader(http.StatusInternalServerError)
						return
					}
					w.WriteHeader(http.StatusOK)
				}
			}(),
		},
		{
			name: "transient_503_probe",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusServiceUnavailable)
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			objects := map[string]struct{}{}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method {
				case http.MethodDelete:
					mu.Lock()
					delete(objects, r.URL.Path)
					mu.Unlock()
					w.WriteHeader(http.StatusNoContent)
					return
				case http.MethodPut:
					rec := httptest.NewRecorder()
					tc.handler(rec, r)
					if rec.Code >= 200 && rec.Code < 300 {
						mu.Lock()
						objects[r.URL.Path] = struct{}{}
						mu.Unlock()
					}
					w.WriteHeader(rec.Code)
					return
				default:
					tc.handler(w, r)
				}
			}))
			defer server.Close()

			store, errNew := NewObjectTokenStore(ObjectStoreConfig{
				Endpoint:  strings.TrimPrefix(server.URL, "http://"),
				Bucket:    "test-bucket",
				AccessKey: "synthetic",
				SecretKey: "synthetic",
				Region:    "us-east-1",
				PathStyle: true,
				LocalRoot: t.TempDir(),
			})
			if errNew != nil {
				t.Fatal(errNew)
			}

			ctx := context.Background()
			claimed, errClaim := store.RefreshClaim(ctx, strings.Repeat("a", 64))
			if claimed {
				t.Fatal("probe failure must not claim refresh")
			}
			if errClaim == nil {
				t.Fatal("probe failure must return an error")
			}
			if !codex.IsRefreshPreSendError(errClaim) || codex.IsRefreshOutcomeUnknown(errClaim) {
				t.Fatalf("RefreshClaim error = %v, want RefreshPreSendError without RefreshOutcomeUnknownError", errClaim)
			}

			svc := codex.NewCodexAuth(&config.Config{})
			svc.SetRefreshJournal(store)
			_, errRefresh := svc.RefreshTokens(ctx, "valid-refresh-token")
			if errRefresh == nil {
				t.Fatal("expected RefreshTokens to fail when probe fails")
			}
			if !codex.IsRefreshPreSendError(errRefresh) || codex.IsRefreshOutcomeUnknown(errRefresh) {
				t.Fatalf("RefreshTokens error = %v, want RefreshPreSendError without RefreshOutcomeUnknownError", errRefresh)
			}
			if strings.Contains(errRefresh.Error(), "sign in again") {
				t.Fatalf("RefreshTokens error unexpectedly prompts sign-in: %v", errRefresh)
			}

			// Repeated failed probes must not leak orphaned probe objects in the bucket.
			mu.Lock()
			remaining := len(objects)
			mu.Unlock()
			if remaining != 0 {
				t.Fatalf("failed probes leaked %d remote probe object(s)", remaining)
			}
		})
	}

	t.Run("second_probe_put_canceled_context", func(t *testing.T) {
		var mu sync.Mutex
		objects := map[string]struct{}{}
		var puts atomic.Int32
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		doneCh := make(chan struct{})

		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.Method {
			case http.MethodDelete:
				mu.Lock()
				delete(objects, r.URL.Path)
				mu.Unlock()
				w.WriteHeader(http.StatusNoContent)
			case http.MethodPut:
				if puts.Add(1) == 1 {
					mu.Lock()
					objects[r.URL.Path] = struct{}{}
					mu.Unlock()
					w.WriteHeader(http.StatusOK)
					return
				}
				cancel()
				select {
				case <-r.Context().Done():
				case <-doneCh:
				}
			default:
				w.WriteHeader(http.StatusOK)
			}
		}))
		defer server.Close()
		defer close(doneCh)

		store, errNew := NewObjectTokenStore(ObjectStoreConfig{
			Endpoint:  strings.TrimPrefix(server.URL, "http://"),
			Bucket:    "test-bucket",
			AccessKey: "synthetic",
			SecretKey: "synthetic",
			Region:    "us-east-1",
			PathStyle: true,
			LocalRoot: t.TempDir(),
		})
		if errNew != nil {
			t.Fatal(errNew)
		}

		claimed, errClaim := store.RefreshClaim(ctx, strings.Repeat("e", 64))
		if claimed || errClaim == nil {
			t.Fatalf("RefreshClaim() = (%v, %v), want (false, non-nil error)", claimed, errClaim)
		}
		if !codex.IsRefreshPreSendError(errClaim) || codex.IsRefreshOutcomeUnknown(errClaim) {
			t.Fatalf("RefreshClaim error = %v, want RefreshPreSendError without RefreshOutcomeUnknownError", errClaim)
		}

		mu.Lock()
		remaining := len(objects)
		mu.Unlock()
		if remaining != 0 {
			t.Fatalf("canceled probe leaked %d remote probe object(s)", remaining)
		}
	})
}

type objectProbeTestCodexExecutor struct {
	journal codex.RefreshJournal
}

func (e *objectProbeTestCodexExecutor) Identifier() string { return "codex" }

func (e *objectProbeTestCodexExecutor) Execute(context.Context, *cliproxyauth.Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, nil
}

func (e *objectProbeTestCodexExecutor) ExecuteStream(context.Context, *cliproxyauth.Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	return nil, nil
}

func (e *objectProbeTestCodexExecutor) Refresh(ctx context.Context, auth *cliproxyauth.Auth) (*cliproxyauth.Auth, error) {
	svc := codex.NewCodexAuth(&config.Config{})
	svc.SetRefreshJournal(e.journal)
	token, _ := auth.Metadata["refresh_token"].(string)
	if _, errRefresh := svc.RefreshTokens(ctx, token); errRefresh != nil {
		return nil, errRefresh
	}
	return auth.Clone(), nil
}

func (e *objectProbeTestCodexExecutor) CountTokens(context.Context, *cliproxyauth.Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, nil
}

func (e *objectProbeTestCodexExecutor) HttpRequest(context.Context, *cliproxyauth.Auth, *http.Request) (*http.Response, error) {
	return nil, nil
}

func TestObjectRefreshProbeHTTP400DoesNotDisableValidCredential(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut && r.Header.Get("If-None-Match") != "" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	store, errNew := NewObjectTokenStore(ObjectStoreConfig{
		Endpoint:  strings.TrimPrefix(server.URL, "http://"),
		Bucket:    "test-bucket",
		AccessKey: "synthetic",
		SecretKey: "synthetic",
		Region:    "us-east-1",
		PathStyle: true,
		LocalRoot: t.TempDir(),
	})
	if errNew != nil {
		t.Fatal(errNew)
	}

	ctx := context.Background()
	manager := cliproxyauth.NewManager(store, nil, nil)
	manager.RegisterExecutor(&objectProbeTestCodexExecutor{journal: store})

	expiry := time.Now().Add(time.Hour).Truncate(time.Second)
	auth := &cliproxyauth.Auth{
		ID:       "codex-oss-probe-400",
		Provider: "codex",
		Status:   cliproxyauth.StatusActive,
		Metadata: map[string]any{
			"access_token":  "valid-access",
			"refresh_token": "valid-refresh-grant",
			"expired":       expiry.Format(time.RFC3339),
		},
	}
	if _, errRegister := manager.Register(ctx, auth); errRegister != nil {
		t.Fatal(errRegister)
	}

	_, errForce := manager.ForceRefreshAuth(ctx, auth.ID)
	if errForce == nil {
		t.Fatal("expected ForceRefreshAuth to fail when object store rejects conditional PUT")
	}
	if !codex.IsRefreshPreSendError(errForce) || codex.IsRefreshOutcomeUnknown(errForce) {
		t.Fatalf("ForceRefreshAuth error = %v, want RefreshPreSendError without RefreshOutcomeUnknownError", errForce)
	}
	if !strings.Contains(errForce.Error(), "OBJECTSTORE_ALLOW_UNCONDITIONAL=true") {
		t.Fatalf("ForceRefreshAuth error = %v, want actionable hint for OBJECTSTORE_ALLOW_UNCONDITIONAL=true", errForce)
	}

	updated, ok := manager.GetByID(auth.ID)
	if !ok || updated == nil {
		t.Fatal("credential disappeared after refresh probe failure")
	}
	if updated.RequiresSignIn {
		t.Fatalf("probe failure must not set RequiresSignIn: RefreshError=%+v LastError=%+v", updated.RefreshError, updated.LastError)
	}
	if updated.RejectedRefreshToken != "" {
		t.Fatalf("probe failure must not mark valid refresh token rejected: %q", updated.RejectedRefreshToken)
	}
	if updated.Unavailable || updated.Status != cliproxyauth.StatusActive {
		t.Fatalf("valid credential must remain active: Unavailable=%v Status=%s StatusMessage=%q", updated.Unavailable, updated.Status, updated.StatusMessage)
	}
	if strings.Contains(updated.StatusMessage, "refresh token invalid") {
		t.Fatalf("probe failure must not report refresh token invalid: %q", updated.StatusMessage)
	}
}

func TestObjectRefreshJournalAllowUnconditionalUsesLocalJournal(t *testing.T) {
	var remoteCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		remoteCalls.Add(1)
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer server.Close()

	localRoot := t.TempDir()
	store, errNew := NewObjectTokenStore(ObjectStoreConfig{
		Endpoint:           strings.TrimPrefix(server.URL, "http://"),
		Bucket:             "test-bucket",
		AccessKey:          "synthetic",
		SecretKey:          "synthetic",
		Region:             "us-east-1",
		PathStyle:          true,
		LocalRoot:          localRoot,
		AllowUnconditional: true,
	})
	if errNew != nil {
		t.Fatal(errNew)
	}

	ctx := context.Background()
	key := strings.Repeat("c", 64)
	claimed, errClaim := store.RefreshClaim(ctx, key)
	if errClaim != nil || !claimed {
		t.Fatalf("RefreshClaim() = (%v, %v), want (true, nil)", claimed, errClaim)
	}
	if remoteCalls.Load() != 0 {
		t.Fatalf("AllowUnconditional refresh journal unexpectedly called remote S3 %d times", remoteCalls.Load())
	}

	pending, errReadPending := store.RefreshRead(ctx, key)
	if errReadPending != nil || string(pending) != codex.PendingRefreshReceipt {
		t.Fatalf("RefreshRead(pending) = (%q, %v), want (%q, nil)", pending, errReadPending, codex.PendingRefreshReceipt)
	}

	reclaimed, errReclaim := store.RefreshClaim(ctx, key)
	if errReclaim != nil || reclaimed {
		t.Fatalf("second RefreshClaim() = (%v, %v), want (false, nil)", reclaimed, errReclaim)
	}

	receipt := []byte("{\"value\":{\"access_token\":\"fresh-token\"}}")
	if errComplete := store.RefreshComplete(ctx, key, receipt); errComplete != nil {
		t.Fatalf("RefreshComplete() error = %v", errComplete)
	}
	gotReceipt, errReadReceipt := store.RefreshRead(ctx, key)
	if errReadReceipt != nil || string(gotReceipt) != string(receipt) {
		t.Fatalf("RefreshRead(receipt) = (%q, %v), want (%q, nil)", gotReceipt, errReadReceipt, receipt)
	}

	releaseKey := strings.Repeat("d", 64)
	claimedRelease, errClaimRelease := store.RefreshClaim(ctx, releaseKey)
	if errClaimRelease != nil || !claimedRelease {
		t.Fatalf("RefreshClaim(releaseKey) = (%v, %v), want (true, nil)", claimedRelease, errClaimRelease)
	}
	if errRelease := store.RefreshRelease(ctx, releaseKey); errRelease != nil {
		t.Fatalf("RefreshRelease() error = %v", errRelease)
	}
	reclaimedRelease, errReclaimRelease := store.RefreshClaim(ctx, releaseKey)
	if errReclaimRelease != nil || !reclaimedRelease {
		t.Fatalf("reclaim after RefreshRelease() = (%v, %v), want (true, nil)", reclaimedRelease, errReclaimRelease)
	}
	if remoteCalls.Load() != 0 {
		t.Fatalf("AllowUnconditional refresh journal unexpectedly called remote S3 %d times", remoteCalls.Load())
	}

	// Ensure local journal files live under spoolRoot rather than authDir so the auth watcher is unaffected.
	if _, errStat := os.Stat(filepath.Join(store.spoolRoot, ".codex-refresh", key, "receipt")); errStat != nil {
		t.Fatalf("expected local journal receipt under spoolRoot: %v", errStat)
	}
	if _, errStat := os.Stat(filepath.Join(store.authDir, ".codex-refresh")); !os.IsNotExist(errStat) {
		t.Fatalf("expected no .codex-refresh directory inside authDir, stat err = %v", errStat)
	}
}
