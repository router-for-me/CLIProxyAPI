package executor

import (
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestCodexExecutorRefreshDiskRotationWithoutLastRefreshRefreshesInsideWindow_Issue9385(t *testing.T) {
	previousTransport := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = previousTransport })

	now := time.Now().UTC().Truncate(time.Second)
	idToken := makeTestCodexRefreshJWT("plus", "acc-issue9385")
	var refreshCalls int
	http.DefaultTransport = roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		refreshCalls++
		payload, errMarshal := json.Marshal(map[string]any{
			"access_token":  "upstream-refreshed-at",
			"refresh_token": "upstream-refreshed-rt",
			"id_token":      idToken,
			"expires_in":    864000,
		})
		if errMarshal != nil {
			return nil, errMarshal
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(string(payload))),
		}, nil
	})

	authDir := t.TempDir()
	diskPath := filepath.Join(authDir, "codex-disk-rotate.json")
	// Disk has rotated outer tokens with an expiry inside Codex's 96h refresh window
	// and no last_refresh timestamp. Per Issue #9322, missing last_refresh inside the
	// refresh window must trigger an immediate upstream refresh instead of being
	// postponed by the old grant's recent in-memory LastRefreshedAt.
	diskPayload := map[string]any{
		"type":          "codex",
		"email":         "disk@example.com",
		"access_token":  "disk-rotated-at",
		"refresh_token": "disk-rotated-rt",
		"expired":       now.Add(24 * time.Hour).Format(time.RFC3339),
	}
	rawDisk, errMarshal := json.Marshal(diskPayload)
	if errMarshal != nil {
		t.Fatalf("marshal disk payload: %v", errMarshal)
	}
	if errWrite := os.WriteFile(diskPath, rawDisk, 0o600); errWrite != nil {
		t.Fatalf("write disk file: %v", errWrite)
	}

	oldLastRefresh := now.Add(-10 * time.Minute)
	auth := &cliproxyauth.Auth{
		ID:              "codex-disk-rotate.json",
		FileName:        "codex-disk-rotate.json",
		Provider:        "codex",
		Status:          cliproxyauth.StatusActive,
		LastRefreshedAt: oldLastRefresh,
		Attributes: map[string]string{
			cliproxyauth.AttributePath: diskPath,
			"last_refresh":             oldLastRefresh.Format(time.RFC3339),
		},
		Metadata: map[string]any{
			"type":          "codex",
			"email":         "disk@example.com",
			"access_token":  "old-memory-at",
			"refresh_token": "old-memory-rt",
			"expired":       now.Add(10 * 24 * time.Hour).Format(time.RFC3339),
			"last_refresh":  oldLastRefresh.Format(time.RFC3339),
		},
	}

	executor := NewCodexExecutor(&config.Config{AuthDir: authDir})
	refreshed, errRefresh := executor.Refresh(context.Background(), auth)
	if errRefresh != nil {
		t.Fatalf("Refresh() error = %v", errRefresh)
	}
	if refreshCalls != 1 {
		t.Fatalf("upstream token refresh calls = %d, want 1 (stale in-memory LastRefreshedAt must not postpone disk-rotated grant without last_refresh)", refreshCalls)
	}
	if refreshed == nil || refreshed.CodexRefreshPatch == nil || !refreshed.CodexRefreshPatch.UpstreamRefreshed() {
		t.Fatalf("expected UpstreamRefreshed=true after refreshing disk-rotated credential, got patch=%+v", refreshed.CodexRefreshPatch)
	}
	if gotTok, _ := refreshed.Metadata["access_token"].(string); gotTok != "upstream-refreshed-at" {
		t.Fatalf("refreshed access_token = %q, want upstream-refreshed-at", gotTok)
	}
}

func TestCodexExecutorRefreshDiskRotationReplacesCompleteOuterSnapshotWithoutMixingTokens_Issue9385(t *testing.T) {
	t.Run("disk_with_only_new_access_token_drops_old_refresh_token_and_preserves_siwc", func(t *testing.T) {
		previousTransport := http.DefaultTransport
		t.Cleanup(func() { http.DefaultTransport = previousTransport })

		now := time.Now().UTC().Truncate(time.Second)
		var refreshCalls int
		http.DefaultTransport = roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			refreshCalls++
			t.Fatalf("unexpected upstream refresh using stale refresh_token: %s", req.URL.String())
			return nil, io.EOF
		})

		authDir := t.TempDir()
		diskPath := filepath.Join(authDir, "codex-access-only-disk.json")
		diskPayload := map[string]any{
			"type":         "codex",
			"email":        "disk@example.com",
			"access_token": "disk-only-new-at",
			"expired":      now.Add(24 * time.Hour).Format(time.RFC3339),
			"siwc": map[string]any{
				"access_token":  "siwc-keep-at",
				"refresh_token": "siwc-keep-rt",
				"expired":       now.Add(2 * time.Hour).Format(time.RFC3339),
			},
		}
		rawDisk, errMarshal := json.Marshal(diskPayload)
		if errMarshal != nil {
			t.Fatalf("marshal disk payload: %v", errMarshal)
		}
		if errWrite := os.WriteFile(diskPath, rawDisk, 0o600); errWrite != nil {
			t.Fatalf("write disk file: %v", errWrite)
		}

		oldLastRefresh := now.Add(-10 * time.Minute)
		auth := &cliproxyauth.Auth{
			ID:              "codex-access-only-disk.json",
			FileName:        "codex-access-only-disk.json",
			Provider:        "codex",
			Status:          cliproxyauth.StatusActive,
			LastRefreshedAt: oldLastRefresh,
			Attributes: map[string]string{
				cliproxyauth.AttributePath: diskPath,
			},
			Metadata: map[string]any{
				"type":          "codex",
				"email":         "disk@example.com",
				"account_id":    "old-account-id-must-be-cleared",
				"access_token":  "old-at",
				"refresh_token": "old-rt-must-be-cleared",
				"expired":       now.Add(10 * 24 * time.Hour).Format(time.RFC3339),
				"last_refresh":  oldLastRefresh.Format(time.RFC3339),
				"siwc": map[string]any{
					"access_token":  "siwc-keep-at",
					"refresh_token": "siwc-keep-rt",
					"expired":       now.Add(2 * time.Hour).Format(time.RFC3339),
				},
			},
		}
		// Capture immutable pre-refresh baseline BEFORE Refresh mutates auth in place.
		before := auth.Clone()

		executor := NewCodexExecutor(&config.Config{AuthDir: authDir})
		refreshed, errRefresh := executor.Refresh(context.Background(), auth)
		if errRefresh != nil {
			t.Fatalf("Refresh() error = %v", errRefresh)
		}
		if refreshCalls != 0 {
			t.Fatalf("refreshCalls = %d, want 0 (must not refresh with stale old refresh_token)", refreshCalls)
		}
		if _, hasRT := refreshed.Metadata["refresh_token"]; hasRT {
			t.Fatalf("stale refresh_token survived disk outer rotation: %#v", refreshed.Metadata)
		}
		if _, hasAcc := refreshed.Metadata["account_id"]; hasAcc {
			t.Fatalf("stale account_id survived disk outer rotation: %#v", refreshed.Metadata)
		}
		if gotAT, _ := refreshed.Metadata["access_token"].(string); gotAT != "disk-only-new-at" {
			t.Fatalf("access_token = %q, want disk-only-new-at", gotAT)
		}
		siwcMap, _ := refreshed.Metadata["siwc"].(map[string]any)
		if gotSIWC, _ := siwcMap["access_token"].(string); gotSIWC != "siwc-keep-at" {
			t.Fatalf("siwc partition was not preserved: %#v", siwcMap)
		}
		// Verify MergeRefreshedAuth and UpdateRefreshedAuth against the ORIGINAL pre-refresh baseline.
		merged := cliproxyauth.MergeRefreshedAuth(before, before.Clone(), refreshed)
		if _, hasRT := merged.Metadata["refresh_token"]; hasRT {
			t.Fatalf("MergeRefreshedAuth resurrected deleted refresh_token: %#v", merged.Metadata)
		}
		if _, hasAcc := merged.Metadata["account_id"]; hasAcc {
			t.Fatalf("MergeRefreshedAuth resurrected deleted account_id: %#v", merged.Metadata)
		}
		if !merged.LastRefreshedAt.IsZero() {
			t.Fatalf("MergeRefreshedAuth inherited stale LastRefreshedAt = %v, want zero", merged.LastRefreshedAt)
		}
		mgr := cliproxyauth.NewManager(nil, nil, nil)
		reg, errReg := mgr.Register(context.Background(), before.Clone())
		if errReg != nil {
			t.Fatalf("Register() error = %v", errReg)
		}
		refreshedForMgr := refreshed.Clone()
		refreshedForMgr.RegistrationEpoch = reg.RegistrationEpoch
		refreshedForMgr.CredentialVersion = reg.CredentialVersion
		committed, errUpd := mgr.UpdateRefreshedAuth(context.Background(), reg, refreshedForMgr)
		if errUpd != nil {
			t.Fatalf("UpdateRefreshedAuth() error = %v", errUpd)
		}
		if _, hasRT := committed.Metadata["refresh_token"]; hasRT {
			t.Fatalf("UpdateRefreshedAuth resurrected deleted refresh_token: %#v", committed.Metadata)
		}
		if _, hasAcc := committed.Metadata["account_id"]; hasAcc {
			t.Fatalf("UpdateRefreshedAuth resurrected deleted account_id: %#v", committed.Metadata)
		}
		if !committed.LastRefreshedAt.IsZero() {
			t.Fatalf("UpdateRefreshedAuth inherited stale LastRefreshedAt = %v, want zero", committed.LastRefreshedAt)
		}
	})

	t.Run("disk_with_only_new_refresh_token_drops_old_access_token_and_refreshes_immediately", func(t *testing.T) {
		previousTransport := http.DefaultTransport
		t.Cleanup(func() { http.DefaultTransport = previousTransport })

		now := time.Now().UTC().Truncate(time.Second)
		idToken := makeTestCodexRefreshJWT("plus", "acc-issue9385-rt-only")
		var seenRefreshToken string
		http.DefaultTransport = roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			bodyBytes, errRead := io.ReadAll(req.Body)
			if errRead != nil {
				return nil, errRead
			}
			seenRefreshToken = string(bodyBytes)
			payload, errMarshal := json.Marshal(map[string]any{
				"access_token":  "fresh-from-new-rt",
				"refresh_token": "rotated-new-rt",
				"id_token":      idToken,
				"expires_in":    864000,
			})
			if errMarshal != nil {
				return nil, errMarshal
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(string(payload))),
			}, nil
		})

		authDir := t.TempDir()
		diskPath := filepath.Join(authDir, "codex-refresh-only-disk.json")
		diskPayload := map[string]any{
			"type":          "codex",
			"email":         "disk@example.com",
			"refresh_token": "disk-only-new-rt",
		}
		rawDisk, errMarshal := json.Marshal(diskPayload)
		if errMarshal != nil {
			t.Fatalf("marshal disk payload: %v", errMarshal)
		}
		if errWrite := os.WriteFile(diskPath, rawDisk, 0o600); errWrite != nil {
			t.Fatalf("write disk file: %v", errWrite)
		}

		oldLastRefresh := now.Add(-10 * time.Minute)
		auth := &cliproxyauth.Auth{
			ID:              "codex-refresh-only-disk.json",
			FileName:        "codex-refresh-only-disk.json",
			Provider:        "codex",
			Status:          cliproxyauth.StatusActive,
			LastRefreshedAt: oldLastRefresh,
			Attributes: map[string]string{
				cliproxyauth.AttributePath: diskPath,
			},
			Metadata: map[string]any{
				"type":          "codex",
				"email":         "disk@example.com",
				"access_token":  "old-at-must-be-cleared",
				"refresh_token": "old-rt",
				"expired":       now.Add(10 * 24 * time.Hour).Format(time.RFC3339),
				"last_refresh":  oldLastRefresh.Format(time.RFC3339),
			},
		}

		executor := NewCodexExecutor(&config.Config{AuthDir: authDir})
		refreshed, errRefresh := executor.Refresh(context.Background(), auth)
		if errRefresh != nil {
			t.Fatalf("Refresh() error = %v", errRefresh)
		}
		if !strings.Contains(seenRefreshToken, "disk-only-new-rt") {
			t.Fatalf("expected immediate upstream refresh using disk-only-new-rt (after dropping old access_token/expired), got body %q", seenRefreshToken)
		}
		if gotAT, _ := refreshed.Metadata["access_token"].(string); gotAT != "fresh-from-new-rt" {
			t.Fatalf("access_token = %q, want fresh-from-new-rt", gotAT)
		}
	})
}

func TestCodexExecutorRefreshDetectsCamelCaseDiskRotationWithoutOverwriting_Issue9385(t *testing.T) {
	var upstreamCalls int
	origTransport := http.DefaultTransport
	http.DefaultTransport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		upstreamCalls++
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"access_token":"stale-refresh-at","refresh_token":"stale-refresh-rt","expires_in":3600}`)),
		}, nil
	})
	t.Cleanup(func() {
		http.DefaultTransport = origTransport
	})

	authDir := t.TempDir()
	diskPath := filepath.Join(authDir, "codex-camel-rotated.json")
	camelDisk := `{"type":"codex","email":"camel@example.com","accessToken":"at-camel-new","refreshToken":"rt-camel-new"}`
	if errWrite := os.WriteFile(diskPath, []byte(camelDisk), 0o600); errWrite != nil {
		t.Fatalf("WriteFile() error = %v", errWrite)
	}

	oldLastRefresh := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	auth := &cliproxyauth.Auth{
		ID:              "codex-camel-rotated.json",
		FileName:        "codex-camel-rotated.json",
		Provider:        "codex",
		Status:          cliproxyauth.StatusActive,
		LastRefreshedAt: oldLastRefresh,
		Attributes: map[string]string{
			cliproxyauth.AttributePath: diskPath,
		},
		Metadata: map[string]any{
			"type":          "codex",
			"email":         "camel@example.com",
			"access_token":  "at-old-snake",
			"refresh_token": "rt-old-snake",
			"last_refresh":  oldLastRefresh.Format(time.RFC3339),
		},
	}

	executor := NewCodexExecutor(&config.Config{AuthDir: authDir})
	refreshed, errRefresh := executor.Refresh(context.Background(), auth)
	if errRefresh != nil {
		t.Fatalf("Refresh() error = %v", errRefresh)
	}
	if upstreamCalls != 0 {
		t.Fatalf("expected 0 upstream refresh calls after detecting camelCase disk rotation, got %d", upstreamCalls)
	}
	if gotCamelAT, _ := refreshed.Metadata["accessToken"].(string); gotCamelAT != "at-camel-new" {
		t.Fatalf("refreshed Metadata[accessToken] = %q, want at-camel-new (%#v)", gotCamelAT, refreshed.Metadata)
	}
	if gotCamelRT, _ := refreshed.Metadata["refreshToken"].(string); gotCamelRT != "rt-camel-new" {
		t.Fatalf("refreshed Metadata[refreshToken] = %q, want rt-camel-new (%#v)", gotCamelRT, refreshed.Metadata)
	}
	if _, leakedOld := refreshed.Metadata["refresh_token"]; leakedOld {
		t.Fatalf("stale snake_case refresh_token survived camelCase disk adoption: %#v", refreshed.Metadata)
	}
	if !refreshed.LastRefreshedAt.IsZero() {
		t.Fatalf("LastRefreshedAt = %v, want zero after adopting camelCase disk credentials without last_refresh", refreshed.LastRefreshedAt)
	}
	if refreshed.CodexRefreshPatch != nil {
		var diskMap map[string]any
		if errUnmarshal := json.Unmarshal([]byte(camelDisk), &diskMap); errUnmarshal != nil {
			t.Fatalf("Unmarshal(camelDisk) error = %v", errUnmarshal)
		}
		applied := refreshed.CodexRefreshPatch.Apply(diskMap)
		if gotAT, _ := applied["accessToken"].(string); gotAT != "at-camel-new" {
			t.Fatalf("patch.Apply overwrote camelCase disk accessToken: %#v", applied)
		}
	}
}
