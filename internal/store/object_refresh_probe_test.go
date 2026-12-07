package store

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/codex"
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
	} else if !codex.IsRefreshPreSendError(errClaim) || codex.IsRefreshOutcomeUnknown(errClaim) {
		t.Fatalf("expected transient probe failure to classify as pre-send, got: %v", errClaim)
	}
	claimed, errClaim := store.RefreshClaim(ctx, strings.Repeat("b", 64))
	if errClaim != nil || !claimed {
		t.Fatalf("healthy backend cannot recover even with new authorization: claimed=%v error=%v HTTP calls=%d", claimed, errClaim, calls.Load())
	}
}

func TestObjectRefreshClaimPreSendClassification(t *testing.T) {
	ctx := context.Background()
	claimKey := strings.Repeat("c", 64)

	t.Run("nil store is pre-send", func(t *testing.T) {
		var store *ObjectTokenStore
		claimed, errClaim := store.RefreshClaim(ctx, claimKey)
		if claimed || errClaim == nil {
			t.Fatalf("expected unavailable error, got claimed=%v err=%v", claimed, errClaim)
		}
		if !codex.IsRefreshPreSendError(errClaim) || codex.IsRefreshOutcomeUnknown(errClaim) {
			t.Fatalf("expected pre-send error, got: %v", errClaim)
		}
	})

	t.Run("HTTP 400 rejecting conditional PUT probe is pre-send", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusBadRequest)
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
		claimed, errClaim := store.RefreshClaim(ctx, claimKey)
		if claimed || errClaim == nil {
			t.Fatalf("expected probe failure, got claimed=%v err=%v", claimed, errClaim)
		}
		if !codex.IsRefreshPreSendError(errClaim) || codex.IsRefreshOutcomeUnknown(errClaim) {
			t.Fatalf("expected pre-send error for rejected probe, got: %v", errClaim)
		}
	})

	t.Run("backend ignoring If-None-Match during probe is pre-send", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
		claimed, errClaim := store.RefreshClaim(ctx, claimKey)
		if claimed || errClaim == nil {
			t.Fatalf("expected probe refusal, got claimed=%v err=%v", claimed, errClaim)
		}
		if !codex.IsRefreshPreSendError(errClaim) || codex.IsRefreshOutcomeUnknown(errClaim) {
			t.Fatalf("expected pre-send error when backend ignores conditional create, got: %v", errClaim)
		}
	})

	t.Run("error on real claim PUT after probe succeeds stays non-pre-send", func(t *testing.T) {
		var puts atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodDelete {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			switch puts.Add(1) {
			case 1:
				w.WriteHeader(http.StatusOK)
			case 2:
				w.WriteHeader(http.StatusPreconditionFailed)
			default:
				w.WriteHeader(http.StatusInternalServerError)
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
		claimed, errClaim := store.RefreshClaim(ctx, claimKey)
		if claimed || errClaim == nil {
			t.Fatalf("expected claim PUT error, got claimed=%v err=%v", claimed, errClaim)
		}
		if codex.IsRefreshPreSendError(errClaim) {
			t.Fatalf("real claim PUT error after probe passed must remain fail-closed, got: %v", errClaim)
		}
	})
}
