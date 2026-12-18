package auth

import (
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	codexauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/codex"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestRefreshCodexGrantsNilAuth(t *testing.T) {
	acquired, errRefresh := RefreshCodexGrants(t.Context(), nil, nil, time.Now())
	if acquired || errRefresh != nil {
		t.Fatalf("RefreshCodexGrants(nil) = (%t, %v), want (false, nil)", acquired, errRefresh)
	}
}

func TestRefreshCodexGrantsSkippedRefreshAllowsDisable(t *testing.T) {
	store := NewFileTokenStore()
	store.SetBaseDir(t.TempDir())
	grant := &coreauth.Auth{
		ID:       "codex.json",
		Provider: "codex",
		Metadata: map[string]any{"type": "codex", "access_token": "access"},
	}
	path, errCreate := store.Save(t.Context(), grant)
	if errCreate != nil {
		t.Fatal(errCreate)
	}
	acquired, errRefresh := RefreshCodexGrants(t.Context(), nil, grant, time.Now())
	if acquired || errRefresh != nil {
		t.Fatalf("RefreshCodexGrants() = (%t, %v), want (false, nil)", acquired, errRefresh)
	}
	if grant.CodexRefreshPatch != nil {
		t.Error("skipped refresh left a pending credential patch")
	}
	grant.Disabled = true
	if _, errSave := store.Save(t.Context(), grant); errSave != nil {
		t.Fatal(errSave)
	}
	if saved := readCodexRefreshFixture(t, path); !grant.Disabled || saved["disabled"] != true {
		t.Fatalf("disable was lost: memory=%t, disk=%v", grant.Disabled, saved["disabled"])
	}
}

// pendingCodexGrant leaves A on disk and a successful A -> B rotation in memory.
func pendingCodexGrant(t *testing.T) (*FileTokenStore, string, *coreauth.Auth) {
	t.Helper()
	store := NewFileTokenStore()
	store.SetBaseDir(t.TempDir())
	grant := &coreauth.Auth{ID: "codex.json", Provider: "codex", Metadata: map[string]any{
		"type": "codex", "access_token": "access-A", "refresh_token": "A",
	}}
	path, errSave := store.Save(t.Context(), grant)
	if errSave != nil {
		t.Fatal(errSave)
	}
	svc := NewCodexGrantClient(nil, "", &http.Client{Transport: stubRoundTripper(func(req *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Request: req,
			Body: io.NopCloser(strings.NewReader(`{"access_token":"access-B","refresh_token":"B","id_token":"e30.e30.sig","expires_in":3600}`))}, nil
	})})
	svc.SetRefreshJournal(&codexauth.FileRefreshJournal{Dir: t.TempDir()})
	acquired, errRefresh := RefreshCodexGrants(t.Context(), svc, grant, time.Now())
	if errRefresh != nil || !acquired || grant.CodexRefreshPatch == nil || grant.Metadata["refresh_token"] != "B" {
		t.Fatalf("first rotation: acquired=%t err=%v", acquired, errRefresh)
	}
	return store, path, grant
}

func TestRefreshCodexGrantsReuseAfterCloneSave(t *testing.T) {
	for _, action := range []string{"skip", "fail"} {
		t.Run(action, func(t *testing.T) {
			store, path, grant := pendingCodexGrant(t)
			if _, errSave := store.Save(t.Context(), grant.Clone()); errSave != nil {
				t.Fatal(errSave)
			}
			if action == "skip" {
				grant.RejectedRefreshToken = "B"
			}
			calls := 0
			svc := NewCodexGrantClient(nil, "", &http.Client{Transport: stubRoundTripper(func(req *http.Request) (*http.Response, error) {
				calls++
				return &http.Response{StatusCode: http.StatusBadRequest, Request: req,
					Body: io.NopCloser(strings.NewReader(`{"error":"invalid_grant"}`))}, nil
			})})
			svc.SetRefreshJournal(&codexauth.FileRefreshJournal{Dir: t.TempDir()})
			acquired, errRefresh := RefreshCodexGrants(coreauth.WithForceRefresh(t.Context()), svc, grant, time.Now())
			if acquired || grant.CodexRefreshPatch != nil {
				t.Fatal("previously saved patch survived a new refresh attempt")
			}
			if action == "skip" && (calls != 0 || errRefresh != nil) {
				t.Fatalf("skipped refresh: calls=%d err=%v", calls, errRefresh)
			}
			if action == "fail" && (calls != 1 || !coreauth.IsTerminalCredentialRefresh(grant, errRefresh)) {
				t.Fatalf("rejected refresh: calls=%d err=%v", calls, errRefresh)
			}
			grant.Disabled = true
			if _, errSave := store.Save(t.Context(), grant); errSave != nil {
				t.Fatal(errSave)
			}
			saved := readCodexRefreshFixture(t, path)
			if !grant.Disabled || saved["disabled"] != true || grant.Metadata["refresh_token"] != "B" || saved["refresh_token"] != "B" {
				t.Fatal("configuration save lost the disable or the committed rotation")
			}
		})
	}
}

func TestRefreshCodexGrantsProtectsPendingRotation(t *testing.T) {
	for _, action := range []string{"unsaved", "failed save", "skipped refresh"} {
		t.Run(action, func(t *testing.T) {
			store, path, grant := pendingCodexGrant(t)
			patch := grant.CodexRefreshPatch
			ctx := coreauth.WithForceRefresh(t.Context())
			switch action {
			case "failed save":
				original := readCodexRefreshFixture(t, path)
				if errWrite := os.WriteFile(path, []byte(`{`), 0o600); errWrite != nil {
					t.Fatal(errWrite)
				}
				if _, errSave := store.Save(ctx, grant.Clone()); errSave == nil {
					t.Fatal("save accepted invalid credential JSON")
				}
				writeCodexRefreshFixture(t, path, original)
			case "skipped refresh":
				grant.RejectedRefreshToken = "B"
				if acquired, errRefresh := RefreshCodexGrants(ctx, nil, grant, time.Now()); acquired || errRefresh != nil || grant.CodexRefreshPatch != patch {
					t.Fatal("skipped refresh did not preserve the pending rotation")
				}
				grant.RejectedRefreshToken = ""
			}
			calls := 0
			svc := NewCodexGrantClient(nil, "", &http.Client{Transport: stubRoundTripper(func(req *http.Request) (*http.Response, error) {
				calls++
				if errParse := req.ParseForm(); errParse != nil || req.Form.Get("refresh_token") != "B" {
					t.Fatal("expected the second rotation to consume B")
				}
				return &http.Response{StatusCode: http.StatusOK, Request: req,
					Body: io.NopCloser(strings.NewReader(`{"access_token":"access-C","refresh_token":"C","id_token":"e30.e30.sig","expires_in":3600}`))}, nil
			})})
			svc.SetRefreshJournal(&codexauth.FileRefreshJournal{Dir: t.TempDir()})
			acquired, errRefresh := RefreshCodexGrants(ctx, svc, grant, time.Now())
			if acquired || !errors.Is(errRefresh, ErrCodexRefreshPending) || calls != 0 || grant.CodexRefreshPatch != patch || grant.Metadata["refresh_token"] != "B" {
				t.Fatalf("pending rotation was not protected: acquired=%t calls=%d err=%v", acquired, calls, errRefresh)
			}
			if _, errSave := store.Save(ctx, grant.Clone()); errSave != nil {
				t.Fatal(errSave)
			}
			if readCodexRefreshFixture(t, path)["refresh_token"] != "B" {
				t.Fatal("pending rotation was not persisted")
			}
			if acquired, errRefresh = RefreshCodexGrants(ctx, svc, grant, time.Now()); !acquired || errRefresh != nil || calls != 1 {
				t.Fatalf("second rotation: acquired=%t calls=%d err=%v", acquired, calls, errRefresh)
			}
			if _, errSave := store.Save(ctx, grant); errSave != nil {
				t.Fatal(errSave)
			}
			saved := readCodexRefreshFixture(t, path)
			if grant.CodexRefreshPatch != nil || grant.Metadata["refresh_token"] != "C" || saved["refresh_token"] != "C" || saved["access_token"] != "access-C" {
				t.Fatal("second rotation was not persisted and synchronized")
			}
		})
	}
}

func TestRefreshCodexGrantsBothFailed(t *testing.T) {
	grant := codexRefreshFixture()
	client := &http.Client{Transport: stubRoundTripper(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusBadRequest,
			Body:       io.NopCloser(strings.NewReader(`{"error":"invalid_grant"}`)),
			Request:    req,
		}, nil
	})}
	svc := NewCodexGrantClient(nil, "", client)
	svc.SetRefreshJournal(&codexauth.FileRefreshJournal{Dir: t.TempDir()})
	acquired, errRefresh := RefreshCodexGrants(coreauth.WithForceRefresh(t.Context()), svc, grant, time.Now())
	var failures *codexauth.PartitionRefreshError
	if acquired || !errors.As(errRefresh, &failures) || failures.OuterRefreshError() == nil || failures.SIWCRefreshError() == nil {
		t.Fatalf("RefreshCodexGrants() = (%t, %v), want both partition errors", acquired, errRefresh)
	}
	if grant.CodexRefreshPatch != nil {
		t.Fatal("failed refresh left a pending credential patch")
	}
}

func TestRefreshCodexGrantsPreservesPartitionErrorsOnPartialSuccess(t *testing.T) {
	for _, tc := range []struct {
		name              string
		useSIWC, failSIWC bool
	}{
		{name: "inactive SIWC rejected", failSIWC: true},
		{name: "inactive outer rejected", useSIWC: true},
		{name: "active SIWC failed", useSIWC: true, failSIWC: true},
		{name: "active outer failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			grant := codexRefreshFixture()
			grant.Metadata["use_siwc"] = tc.useSIWC
			store := NewFileTokenStore()
			store.SetBaseDir(t.TempDir())
			path, errSave := store.Save(t.Context(), grant)
			if errSave != nil {
				t.Fatal(errSave)
			}
			activeFailed := tc.useSIWC == tc.failSIWC
			partitionErr := errors.New("test partition transport failure")
			client := &http.Client{Transport: stubRoundTripper(func(req *http.Request) (*http.Response, error) {
				status := http.StatusOK
				body := `{"access_token":"rotated-access","refresh_token":"rotated-grant","id_token":"e30.e30.sig","expires_in":3600}`
				if (req.URL.Path == "/api/accounts/oauth/token") == tc.failSIWC {
					if activeFailed {
						return nil, partitionErr
					}
					status = http.StatusBadRequest
					body = `{"error":"invalid_grant"}`
				}
				return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
			})}
			svc := NewCodexGrantClient(nil, "", client)
			svc.SetRefreshJournal(&codexauth.FileRefreshJournal{Dir: t.TempDir()})
			acquired, errRefresh := RefreshCodexGrants(coreauth.WithForceRefresh(t.Context()), svc, grant, time.Now())
			patch := grant.CodexRefreshPatch
			if !acquired || !patch.UpstreamRefreshed() || !patch.Pending() {
				t.Fatalf("missing partial rotation: acquired=%t err=%v", acquired, errRefresh)
			}
			if patch.RefreshedOuter() != tc.failSIWC || patch.RefreshedSIWC() == tc.failSIWC {
				t.Fatal("wrong partition marked as refreshed")
			}
			failedErr, otherErr := patch.OuterError(), patch.SIWCError()
			failedToken := patch.FailedOuterRefreshToken()
			wantOuter, wantSIWC := "outer-ref-old", "rotated-grant"
			if tc.failSIWC {
				failedErr, otherErr = patch.SIWCError(), patch.OuterError()
				failedToken = patch.FailedSIWCRefreshToken()
				wantOuter, wantSIWC = "rotated-grant", "siwc-ref-old"
			}
			if failedErr == nil || otherErr != nil || (tc.failSIWC && failedToken != wantSIWC) || (!tc.failSIWC && failedToken != wantOuter) {
				t.Fatal("failed partition lost its original grant or error")
			}
			if activeFailed {
				if !errors.Is(failedErr, partitionErr) || !errors.Is(errRefresh, partitionErr) {
					t.Fatal("active partition failure was not retained on both error chains")
				}
			} else if errRefresh != nil || !coreauth.IsTerminalCredentialRefresh(grant, failedErr) {
				t.Fatalf("inactive rejection must be terminal only for the failed grant: %v", errRefresh)
			}
			if _, errSave = store.Save(t.Context(), grant.Clone()); errSave != nil {
				t.Fatal(errSave)
			}
			saved := readCodexRefreshFixture(t, path)
			if patch.Pending() || saved["refresh_token"] != wantOuter || saved["siwc"].(map[string]any)["refresh_token"] != wantSIWC {
				t.Fatal("partial refresh did not commit exactly the successful partition")
			}
		})
	}
}
