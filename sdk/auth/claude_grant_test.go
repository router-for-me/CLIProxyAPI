package auth

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	claudeauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/claude"
	codexauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/codex"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type memoryJournalStore struct {
	codexauth.RefreshJournal
}

func (memoryJournalStore) List(context.Context) ([]*cliproxyauth.Auth, error)       { return nil, nil }
func (memoryJournalStore) Save(context.Context, *cliproxyauth.Auth) (string, error) { return "", nil }
func (memoryJournalStore) Delete(context.Context, string) error                     { return nil }

// offlineClaudeClient fails every request and counts those sent to the token endpoint, the only ones that spend a refresh grant. A refresh also looks up the account profile after it adopts a receipt, which is not counted.
func offlineClaudeClient(t *testing.T, tokenCalls *int) *http.Client {
	t.Helper()
	return &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.String() == claudeauth.RefreshTokenURL {
			*tokenCalls++
		}
		return nil, errors.New("offline test client")
	})}
}

func TestRefreshClaudeAndRefreshCredentialPendingPeerDeferral(t *testing.T) {
	journal := codexauth.NewMemoryRefreshJournal()
	prevStore := GetTokenStore()
	RegisterTokenStore(memoryJournalStore{RefreshJournal: journal})
	t.Cleanup(func() { RegisterTokenStore(prevStore) })

	// Claim the grant with a pending receipt so every call sees an in-flight peer.
	const rt, at = "refresh-pending-0", "access-pending-0"
	var claimCalls int
	client := offlineClaudeClient(t, &claimCalls)
	svc := NewClaudeGrantClient(nil, "", client)
	svc.SetRefreshJournal(journal)
	ctx := codexauth.WithRefreshJournal(context.Background(), journal)
	// Capture the derived journal key through a wrapper without keeping its failure state.
	var capturedKey string
	capture := &capturingJournal{RefreshJournal: journal, onClaim: func(key string) { capturedKey = key }}
	svc.SetRefreshJournal(capture)
	captureCtx := codexauth.WithRefreshJournal(context.Background(), capture)
	if _, err := svc.RefreshTokensForCredential(captureCtx, rt, at, 1); err == nil {
		t.Fatal("expected offline claim error")
	}
	if claimCalls != 1 || capturedKey == "" {
		t.Fatalf("claimCalls=%d capturedKey=%q, want 1 claim with non-empty key", claimCalls, capturedKey)
	}
	// Reset journal to hold a pure pending claim without sending any new HTTP calls.
	pendingJournal := codexauth.NewMemoryRefreshJournal()
	claimed, errClaim := pendingJournal.RefreshClaim(ctx, capturedKey)
	if errClaim != nil || !claimed {
		t.Fatalf("RefreshClaim: claimed=%v err=%v", claimed, errClaim)
	}
	RegisterTokenStore(memoryJournalStore{RefreshJournal: pendingJournal})

	var calls int
	offline := offlineClaudeClient(t, &calls)
	peerCtx := codexauth.WithRefreshJournal(context.Background(), pendingJournal)

	validAuth := &cliproxyauth.Auth{
		ID:       "claude-sdk-pending-valid",
		Provider: "claude",
		Metadata: map[string]any{
			"type":          "claude",
			"access_token":  at,
			"refresh_token": rt,
			"expired":       time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
		},
	}
	if _, err := RefreshClaude(peerCtx, nil, validAuth.Clone(), offline, nil); !errors.Is(err, claudeauth.ErrClaudeRefreshDeferred) || codexauth.IsRefreshOutcomeUnknown(err) {
		t.Fatalf("RefreshClaude(valid access) error = %v, want plain ErrClaudeRefreshDeferred", err)
	}
	if _, err := RefreshCredential(peerCtx, nil, validAuth.Clone(), offline); !errors.Is(err, claudeauth.ErrClaudeRefreshDeferred) || codexauth.IsRefreshOutcomeUnknown(err) {
		t.Fatalf("RefreshCredential(valid access) error = %v, want plain ErrClaudeRefreshDeferred", err)
	}

	expiredAuth := validAuth.Clone()
	expiredAuth.Metadata["expired"] = time.Now().Add(-time.Minute).UTC().Format(time.RFC3339)
	_, errExpired := RefreshCredential(peerCtx, nil, expiredAuth, offline)
	var outcome *codexauth.RefreshOutcomeUnknownError
	if !errors.As(errExpired, &outcome) || outcome.Stage != "pending" || errors.Is(errExpired, claudeauth.ErrClaudeRefreshDeferred) {
		t.Fatalf("RefreshCredential(expired access) error = %v, want pending RefreshOutcomeUnknownError", errExpired)
	}

	// Applying the pending failure through the public policy must keep the grant eligible for receipt adoption once the peer completes.
	cliproxyauth.ApplyCredentialRefreshFailure(expiredAuth, errExpired, time.Now(), cliproxyauth.RefreshFailureOptions{})
	if expiredAuth.AllRefreshGrantsRejected() {
		t.Fatalf("pending outcome marked all refresh grants rejected: %+v", expiredAuth)
	}
	if expiredAuth.RequiresSignIn {
		t.Fatalf("pending outcome unexpectedly required sign-in: %+v", expiredAuth)
	}
	if expiredAuth.LastError == nil || expiredAuth.LastError.Code != "refresh_outcome_unknown" || expiredAuth.LastError.HTTPStatus != http.StatusServiceUnavailable {
		t.Fatalf("LastError = %#v, want 503 refresh_outcome_unknown", expiredAuth.LastError)
	}

	// Write the peer's receipt and verify RefreshCredential adopts it with zero HTTP calls.
	newExpiry := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	receipt := []byte(`{"value":{"access_token":"access-pending-1","refresh_token":"refresh-pending-1","expired":"` + newExpiry + `"}}`)
	if errComplete := pendingJournal.RefreshComplete(ctx, capturedKey, receipt); errComplete != nil {
		t.Fatalf("RefreshComplete: %v", errComplete)
	}
	res, errAdopt := RefreshCredential(peerCtx, nil, expiredAuth, offline)
	if errAdopt != nil || !res.Acquired || res.Auth == nil {
		t.Fatalf("RefreshCredential(adopt) = (%+v, %v), want acquired receipt", res, errAdopt)
	}
	if got := res.Auth.Metadata["access_token"]; got != "access-pending-1" {
		t.Fatalf("adopted access_token = %v, want access-pending-1", got)
	}
	if got := res.Auth.Metadata["refresh_token"]; got != "refresh-pending-1" {
		t.Fatalf("adopted refresh_token = %v, want refresh-pending-1", got)
	}
	if calls != 0 {
		t.Fatalf("pending checks and receipt adoption sent %d token requests", calls)
	}

	// A non-pending unknown outcome (such as transport) must still reject the grant.
	nonPending := validAuth.Clone()
	nonPending.Metadata["expired"] = time.Now().Add(-time.Minute).UTC().Format(time.RFC3339)
	cliproxyauth.ApplyCredentialRefreshFailure(nonPending, &codexauth.RefreshOutcomeUnknownError{Stage: "transport"}, time.Now(), cliproxyauth.RefreshFailureOptions{})
	if !nonPending.AllRefreshGrantsRejected() || !nonPending.RequiresSignIn {
		t.Fatalf("non-pending transport outcome must still reject the grant: requiresSignIn=%v rejected=%q", nonPending.RequiresSignIn, nonPending.RejectedRefreshToken)
	}
}

type capturingJournal struct {
	codexauth.RefreshJournal
	onClaim func(string)
}

func (c *capturingJournal) RefreshClaim(ctx context.Context, key string) (bool, error) {
	if c.onClaim != nil {
		c.onClaim(key)
	}
	return c.RefreshJournal.RefreshClaim(ctx, key)
}

func TestRefreshClaudeTrimsRefreshTokenWhitespace(t *testing.T) {
	t.Run("whitespace-only refresh_token falls back to legacy refreshToken", func(t *testing.T) {
		var seenRT string
		auth := &cliproxyauth.Auth{
			ID:       "claude-legacy-fallback",
			Provider: "claude",
			Metadata: map[string]any{
				"refresh_token": " \t\n ",
				"refreshToken":  " legacy-rt ",
			},
		}
		updated, err := RefreshClaude(context.Background(), nil, auth, nil, func(_ context.Context, _ *cliproxyauth.Auth, rt string) (*claudeauth.ClaudeTokenData, error) {
			seenRT = rt
			return &claudeauth.ClaudeTokenData{
				AccessToken:  "new-at",
				RefreshToken: "new-rt",
				Expire:       "2099-01-01T00:00:00Z",
			}, nil
		})
		if err != nil {
			t.Fatalf("RefreshClaude() error = %v", err)
		}
		if seenRT != "legacy-rt" {
			t.Fatalf("exchange refresh token = %q, want %q", seenRT, "legacy-rt")
		}
		if got := updated.Metadata["access_token"]; got != "new-at" {
			t.Fatalf("access_token = %#v, want new-at", got)
		}
	})

	t.Run("whitespace-only refresh tokens do not invoke exchange", func(t *testing.T) {
		called := false
		auth := &cliproxyauth.Auth{
			ID:       "claude-whitespace-only",
			Provider: "claude",
			Metadata: map[string]any{
				"refresh_token": "   ",
				"refreshToken":  "\t",
			},
		}
		_, err := RefreshClaude(context.Background(), nil, auth, nil, func(context.Context, *cliproxyauth.Auth, string) (*claudeauth.ClaudeTokenData, error) {
			called = true
			return nil, errors.New("unexpected exchange call")
		})
		if err != nil {
			t.Fatalf("RefreshClaude() error = %v", err)
		}
		if called {
			t.Fatal("RefreshClaude() invoked exchange for whitespace-only refresh tokens")
		}
	})
}

func TestRefreshCredentialStandardClientPreSendErrorDoesNotRejectGrant(t *testing.T) {
	journal := codexauth.NewMemoryRefreshJournal()
	prevStore := GetTokenStore()
	RegisterTokenStore(memoryJournalStore{RefreshJournal: journal})
	t.Cleanup(func() { RegisterTokenStore(prevStore) })

	standardClient := &http.Client{
		Transport: &http.Transport{
			DialContext: func(context.Context, string, string) (net.Conn, error) {
				return nil, &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}
			},
		},
	}
	auth := &cliproxyauth.Auth{
		ID:       "claude-sdk-presend",
		Provider: "claude",
		Metadata: map[string]any{
			"type":          "claude",
			"access_token":  "access-presend-0",
			"refresh_token": "refresh-presend-0",
			"expired":       time.Now().Add(-time.Minute).UTC().Format(time.RFC3339),
		},
	}
	ctx := codexauth.WithRefreshJournal(context.Background(), journal)
	_, err := RefreshCredential(ctx, nil, auth, standardClient)
	if !codexauth.IsRefreshPreSendError(err) || codexauth.IsRefreshOutcomeUnknown(err) {
		t.Fatalf("RefreshCredential(standard client dial error) = %v, want pre-send without unknown outcome", err)
	}
	cliproxyauth.ApplyCredentialRefreshFailure(auth, err, time.Now(), cliproxyauth.RefreshFailureOptions{})
	if auth.RequiresSignIn || auth.AllRefreshGrantsRejected() {
		t.Fatalf("pre-send dial failure must not reject grant or require sign-in: requiresSignIn=%v rejected=%q", auth.RequiresSignIn, auth.RejectedRefreshToken)
	}
}

func TestRefreshCredentialReusesFileTokenStoreJournalResolver(t *testing.T) {
	baseDir := t.TempDir()
	subDir := filepath.Join(baseDir, "team")
	if errMkdir := os.MkdirAll(subDir, 0o700); errMkdir != nil {
		t.Fatal(errMkdir)
	}
	fs := NewFileTokenStore()
	fs.SetBaseDir(baseDir)
	prevStore := GetTokenStore()
	RegisterTokenStore(fs)
	t.Cleanup(func() { RegisterTokenStore(prevStore) })

	const rt, at = "refresh-filestore-0", "access-filestore-0"
	auth := &cliproxyauth.Auth{
		ID:       "team/claude.json",
		Provider: "claude",
		Attributes: map[string]string{
			cliproxyauth.AttributePath: filepath.Join(subDir, "claude.json"),
		},
		Metadata: map[string]any{
			"type":          "claude",
			"access_token":  at,
			"refresh_token": rt,
			"expired":       time.Now().Add(-time.Minute).UTC().Format(time.RFC3339),
		},
	}

	journal, errJournal := fs.RefreshJournalFor(auth)
	if errJournal != nil {
		t.Fatal(errJournal)
	}
	var capturedKey string
	capture := &capturingJournal{RefreshJournal: journal, onClaim: func(key string) { capturedKey = key }}
	var captureCalls int
	svc := NewClaudeGrantClient(nil, "", offlineClaudeClient(t, &captureCalls))
	svc.SetRefreshJournal(capture)
	if _, err := svc.RefreshTokensForCredential(codexauth.WithRefreshJournal(context.Background(), capture), rt, at, 1); err == nil {
		t.Fatal("expected offline claim error")
	}
	if captureCalls != 1 || capturedKey == "" {
		t.Fatalf("captureCalls=%d capturedKey=%q, want 1 claim with non-empty key", captureCalls, capturedKey)
	}
	newExpiry := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	receipt := []byte(`{"value":{"access_token":"access-filestore-1","refresh_token":"refresh-filestore-1","expired":"` + newExpiry + `"}}`)
	if errComplete := journal.RefreshComplete(context.Background(), capturedKey, receipt); errComplete != nil {
		t.Fatalf("RefreshComplete: %v", errComplete)
	}

	var calls int
	res, errAdopt := RefreshCredential(context.Background(), nil, auth, offlineClaudeClient(t, &calls))
	if errAdopt != nil || !res.Acquired || res.Auth == nil {
		t.Fatalf("RefreshCredential(filestore resolver) = (%+v, %v), want acquired receipt", res, errAdopt)
	}
	if got := res.Auth.Metadata["access_token"]; got != "access-filestore-1" {
		t.Fatalf("adopted access_token = %v, want access-filestore-1", got)
	}
	if calls != 0 {
		t.Fatalf("receipt adoption sent %d token requests", calls)
	}
	if _, errStat := os.Stat(filepath.Join(subDir, ".codex-refresh")); !os.IsNotExist(errStat) {
		t.Fatalf("expected no subdirectory refresh journal at %s, stat err=%v", filepath.Join(subDir, ".codex-refresh"), errStat)
	}
}

func TestApplyCredentialRefreshFailureKeepsReceiptReadEligible(t *testing.T) {
	auth := &cliproxyauth.Auth{
		ID:       "claude-sdk-receipt-read",
		Provider: "claude",
		Metadata: map[string]any{
			"type":          "claude",
			"access_token":  "access-rr-0",
			"refresh_token": "refresh-rr-0",
			"expired":       time.Now().Add(-time.Minute).UTC().Format(time.RFC3339),
		},
	}
	errRead := &codexauth.RefreshOutcomeUnknownError{Stage: "receipt-read", Cause: errors.New("db timeout")}
	cliproxyauth.ApplyCredentialRefreshFailure(auth, errRead, time.Now(), cliproxyauth.RefreshFailureOptions{})
	if auth.RequiresSignIn || auth.AllRefreshGrantsRejected() {
		t.Fatalf("receipt-read failure must stay eligible for rechecks: requiresSignIn=%v rejected=%q", auth.RequiresSignIn, auth.RejectedRefreshToken)
	}
	if auth.LastError == nil || auth.LastError.Code != "refresh_outcome_unknown" || auth.LastError.HTTPStatus != http.StatusServiceUnavailable {
		t.Fatalf("LastError = %#v, want 503 refresh_outcome_unknown", auth.LastError)
	}
}

type failToggleClaimJournal struct {
	codexauth.RefreshJournal
	fail     bool
	claimErr error
}

func (j *failToggleClaimJournal) RefreshClaim(ctx context.Context, key string) (bool, error) {
	if j.fail {
		return false, j.claimErr
	}
	return j.RefreshJournal.RefreshClaim(ctx, key)
}

func TestRefreshCredentialClaimFailureRecoversWithoutReplayingClaim(t *testing.T) {
	t.Run("peer receipt adopted after storage recovers", func(t *testing.T) {
		underlying := codexauth.NewMemoryRefreshJournal()
		const rt, at = "refresh-claim-peer-0", "access-claim-peer-0"
		var capturedKey string
		capture := &capturingJournal{RefreshJournal: underlying, onClaim: func(key string) { capturedKey = key }}
		var captureCalls int
		svc := NewClaudeGrantClient(nil, "", offlineClaudeClient(t, &captureCalls))
		svc.SetRefreshJournal(capture)
		if _, err := svc.RefreshTokensForCredential(codexauth.WithRefreshJournal(context.Background(), capture), rt, at, 1); err == nil {
			t.Fatal("expected offline claim error")
		}
		if captureCalls != 1 || capturedKey == "" {
			t.Fatalf("captureCalls=%d capturedKey=%q, want 1 claim with non-empty key", captureCalls, capturedKey)
		}

		peerJournal := codexauth.NewMemoryRefreshJournal()
		claimed, errClaim := peerJournal.RefreshClaim(context.Background(), capturedKey)
		if errClaim != nil || !claimed {
			t.Fatalf("RefreshClaim: claimed=%v err=%v", claimed, errClaim)
		}
		newExpiry := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
		receipt := []byte(`{"value":{"access_token":"access-claim-1","refresh_token":"refresh-claim-1","expired":"` + newExpiry + `"}}`)
		if errComplete := peerJournal.RefreshComplete(context.Background(), capturedKey, receipt); errComplete != nil {
			t.Fatalf("RefreshComplete: %v", errComplete)
		}

		journal := &failToggleClaimJournal{
			RefreshJournal: peerJournal,
			fail:           true,
			claimErr:       errors.New("postgres disconnected during insert"),
		}
		prevStore := GetTokenStore()
		RegisterTokenStore(memoryJournalStore{RefreshJournal: journal})
		t.Cleanup(func() { RegisterTokenStore(prevStore) })

		auth := &cliproxyauth.Auth{
			ID:       "claude-sdk-claim-peer",
			Provider: "claude",
			Metadata: map[string]any{
				"type":          "claude",
				"access_token":  at,
				"refresh_token": rt,
				"expired":       time.Now().Add(-time.Minute).UTC().Format(time.RFC3339),
			},
		}
		var calls int
		offline := offlineClaudeClient(t, &calls)
		ctx := codexauth.WithRefreshJournal(context.Background(), journal)

		_, errFirst := RefreshCredential(ctx, nil, auth, offline)
		var outcome *codexauth.RefreshOutcomeUnknownError
		if !errors.As(errFirst, &outcome) || outcome.Stage != "claim" {
			t.Fatalf("first RefreshCredential error = %v, want RefreshOutcomeUnknownError{Stage: claim}", errFirst)
		}
		cliproxyauth.ApplyCredentialRefreshFailure(auth, errFirst, time.Now(), cliproxyauth.RefreshFailureOptions{})
		if auth.RequiresSignIn || auth.AllRefreshGrantsRejected() {
			t.Fatalf("claim failure must stay eligible for recovery: requiresSignIn=%v rejected=%q", auth.RequiresSignIn, auth.RejectedRefreshToken)
		}
		if auth.LastError == nil || auth.LastError.Code != "refresh_outcome_unknown" || auth.LastError.HTTPStatus != http.StatusServiceUnavailable {
			t.Fatalf("LastError = %#v, want 503 refresh_outcome_unknown", auth.LastError)
		}

		journal.fail = false
		res, errAdopt := RefreshCredential(ctx, nil, auth, offline)
		if errAdopt != nil || !res.Acquired || res.Auth == nil {
			t.Fatalf("RefreshCredential(adopt after claim recovery) = (%+v, %v), want acquired receipt", res, errAdopt)
		}
		if got := res.Auth.Metadata["access_token"]; got != "access-claim-1" {
			t.Fatalf("adopted access_token = %v, want access-claim-1", got)
		}
		if calls != 0 {
			t.Fatalf("receipt adoption sent %d token requests", calls)
		}
	})

	t.Run("uncommitted claim exchanged once after storage recovers", func(t *testing.T) {
		journal := &failToggleClaimJournal{
			RefreshJournal: codexauth.NewMemoryRefreshJournal(),
			fail:           true,
			claimErr:       errors.New("postgres disconnected during insert"),
		}
		prevStore := GetTokenStore()
		RegisterTokenStore(memoryJournalStore{RefreshJournal: journal})
		t.Cleanup(func() { RegisterTokenStore(prevStore) })

		auth := &cliproxyauth.Auth{
			ID:       "claude-sdk-claim-retry",
			Provider: "claude",
			Metadata: map[string]any{
				"type":          "claude",
				"access_token":  "access-claim-retry-0",
				"refresh_token": "refresh-claim-retry-0",
				"expired":       time.Now().Add(-time.Minute).UTC().Format(time.RFC3339),
			},
		}
		var tokenCalls int
		client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			switch req.URL.String() {
			case claudeauth.RefreshTokenURL:
				tokenCalls++
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"access_token":"access-claim-fresh","refresh_token":"refresh-claim-fresh","expires_in":3600}`)),
					Request:    req,
				}, nil
			case claudeauth.ProfileURL:
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"account":{"uuid":"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa","email":"user@example.com"},"organization":{"uuid":"bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb","name":"Org"}}`)),
					Request:    req,
				}, nil
			default:
				return nil, errors.New("unexpected OAuth request URL " + req.URL.String())
			}
		})}
		ctx := codexauth.WithRefreshJournal(context.Background(), journal)

		_, errFirst := RefreshCredential(ctx, nil, auth, client)
		var outcome *codexauth.RefreshOutcomeUnknownError
		if !errors.As(errFirst, &outcome) || outcome.Stage != "claim" {
			t.Fatalf("first RefreshCredential error = %v, want RefreshOutcomeUnknownError{Stage: claim}", errFirst)
		}
		cliproxyauth.ApplyCredentialRefreshFailure(auth, errFirst, time.Now(), cliproxyauth.RefreshFailureOptions{})
		if auth.RequiresSignIn || auth.AllRefreshGrantsRejected() {
			t.Fatalf("claim failure must stay eligible for recovery: requiresSignIn=%v rejected=%q", auth.RequiresSignIn, auth.RejectedRefreshToken)
		}
		if tokenCalls != 0 {
			t.Fatalf("failed claim sent %d token requests, want 0", tokenCalls)
		}

		journal.fail = false
		res, errRetry := RefreshCredential(ctx, nil, auth, client)
		if errRetry != nil || !res.Acquired || res.Auth == nil {
			t.Fatalf("RefreshCredential(retry after claim recovery) = (%+v, %v), want acquired token", res, errRetry)
		}
		if got := res.Auth.Metadata["access_token"]; got != "access-claim-fresh" {
			t.Fatalf("refreshed access_token = %v, want access-claim-fresh", got)
		}
		if tokenCalls != 1 {
			t.Fatalf("tokenCalls = %d, want 1", tokenCalls)
		}
	})
}

type failingSDKJournalResolverStore struct {
	err error
}

func (s failingSDKJournalResolverStore) List(context.Context) ([]*cliproxyauth.Auth, error) {
	return nil, nil
}
func (s failingSDKJournalResolverStore) Save(context.Context, *cliproxyauth.Auth) (string, error) {
	return "", nil
}
func (s failingSDKJournalResolverStore) Delete(context.Context, string) error { return nil }
func (s failingSDKJournalResolverStore) RefreshJournalFor(*cliproxyauth.Auth) (codexauth.RefreshJournal, error) {
	return nil, s.err
}

func TestRefreshCredentialFailsClosedOnAuthoritativeJournalResolutionError(t *testing.T) {
	t.Run("custom resolver error aborts refresh even with AuthDir set", func(t *testing.T) {
		errResolver := errors.New("authoritative journal unavailable")
		prevStore := GetTokenStore()
		RegisterTokenStore(failingSDKJournalResolverStore{err: errResolver})
		t.Cleanup(func() { RegisterTokenStore(prevStore) })

		auth := &cliproxyauth.Auth{
			ID:       "claude-sdk-resolve-fail",
			Provider: "claude",
			Metadata: map[string]any{
				"type":          "claude",
				"access_token":  "access-resolve-0",
				"refresh_token": "refresh-resolve-0",
				"expired":       time.Now().Add(-time.Minute).UTC().Format(time.RFC3339),
			},
		}
		var calls int
		cfg := &config.Config{AuthDir: t.TempDir()}
		_, err := RefreshCredential(context.Background(), cfg, auth, offlineClaudeClient(t, &calls))
		if !errors.Is(err, errResolver) || !codexauth.IsRefreshPreSendError(err) {
			t.Fatalf("RefreshCredential error = %v, want pre-send error wrapping %v", err, errResolver)
		}
		if calls != 0 {
			t.Fatalf("calls = %d, want 0", calls)
		}
		cliproxyauth.ApplyCredentialRefreshFailure(auth, err, time.Now(), cliproxyauth.RefreshFailureOptions{})
		if auth.RequiresSignIn || auth.AllRefreshGrantsRejected() {
			t.Fatalf("journal resolution error must not reject grant: requiresSignIn=%v rejected=%q", auth.RequiresSignIn, auth.RejectedRefreshToken)
		}
	})

	t.Run("unconfigured file store fails closed on symlink cycle path", func(t *testing.T) {
		fs := NewFileTokenStore()
		prevStore := GetTokenStore()
		RegisterTokenStore(fs)
		t.Cleanup(func() { RegisterTokenStore(prevStore) })

		dir := t.TempDir()
		linkA := filepath.Join(dir, "linkA.json")
		linkB := filepath.Join(dir, "linkB.json")
		if err := os.Symlink(linkB, linkA); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		if err := os.Symlink(linkA, linkB); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		auth := &cliproxyauth.Auth{
			ID:       "claude-sdk-symlink-cycle",
			Provider: "claude",
			Attributes: map[string]string{
				cliproxyauth.AttributePath: linkA,
			},
			Metadata: map[string]any{
				"type":          "claude",
				"access_token":  "access-cycle-0",
				"refresh_token": "refresh-cycle-0",
				"expired":       time.Now().Add(-time.Minute).UTC().Format(time.RFC3339),
			},
		}
		var calls int
		_, err := RefreshCredential(context.Background(), nil, auth, offlineClaudeClient(t, &calls))
		if err == nil || !codexauth.IsRefreshPreSendError(err) {
			t.Fatalf("RefreshCredential(symlink cycle) error = %v, want pre-send error", err)
		}
		if calls != 0 {
			t.Fatalf("calls = %d, want 0", calls)
		}
	})

	t.Run("unconfigured file store allows in-memory credential without file location", func(t *testing.T) {
		fs := NewFileTokenStore()
		prevStore := GetTokenStore()
		RegisterTokenStore(fs)
		t.Cleanup(func() { RegisterTokenStore(prevStore) })

		auth := &cliproxyauth.Auth{
			ID:       "claude-sdk-in-memory",
			Provider: "claude",
			Metadata: map[string]any{
				"type":          "claude",
				"access_token":  "access-mem-0",
				"refresh_token": "refresh-mem-0",
				"expired":       time.Now().Add(-time.Minute).UTC().Format(time.RFC3339),
			},
		}
		var tokenCalls int
		client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			switch req.URL.String() {
			case claudeauth.RefreshTokenURL:
				tokenCalls++
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"access_token":"access-mem-1","refresh_token":"refresh-mem-1","expires_in":3600}`)),
					Request:    req,
				}, nil
			case claudeauth.ProfileURL:
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"account":{"uuid":"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa","email":"user@example.com"},"organization":{"uuid":"bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb","name":"Org"}}`)),
					Request:    req,
				}, nil
			default:
				return nil, errors.New("unexpected OAuth request URL " + req.URL.String())
			}
		})}
		res, err := RefreshCredential(context.Background(), nil, auth, client)
		if err != nil || !res.Acquired || res.Auth == nil {
			t.Fatalf("RefreshCredential(in-memory) = (%+v, %v), want acquired token", res, err)
		}
		if got := res.Auth.Metadata["access_token"]; got != "access-mem-1" {
			t.Fatalf("refreshed access_token = %v, want access-mem-1", got)
		}
		if tokenCalls != 1 {
			t.Fatalf("tokenCalls = %d, want 1", tokenCalls)
		}
	})
}

type lostAckCompleteJournal struct {
	codexauth.RefreshJournal
	failComplete bool
	completeErr  error
}

func (j *lostAckCompleteJournal) RefreshComplete(ctx context.Context, key string, receipt []byte) error {
	if errWrite := j.RefreshJournal.RefreshComplete(ctx, key, receipt); errWrite != nil {
		return errWrite
	}
	if j.failComplete {
		return j.completeErr
	}
	return nil
}

func TestRefreshCredentialReceiptWriteFailureRecoversWithoutReplayingClaim(t *testing.T) {
	underlying := codexauth.NewMemoryRefreshJournal()
	journal := &lostAckCompleteJournal{
		RefreshJournal: underlying,
		failComplete:   true,
		completeErr:    errors.New("completion ack lost"),
	}
	prevStore := GetTokenStore()
	RegisterTokenStore(memoryJournalStore{RefreshJournal: journal})
	t.Cleanup(func() { RegisterTokenStore(prevStore) })

	var tokenCalls int
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.String() {
		case claudeauth.RefreshTokenURL:
			tokenCalls++
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"access_token":"access-ack-1","refresh_token":"refresh-ack-1","expires_in":3600}`)),
				Request:    req,
			}, nil
		case claudeauth.ProfileURL:
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"account":{"uuid":"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa","email":"user@example.com"},"organization":{"uuid":"bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb","name":"Org"}}`)),
				Request:    req,
			}, nil
		default:
			return nil, errors.New("unexpected OAuth request URL " + req.URL.String())
		}
	})}

	auth := &cliproxyauth.Auth{
		ID:       "claude-sdk-receipt-write",
		Provider: "claude",
		Metadata: map[string]any{
			"type":          "claude",
			"access_token":  "access-ack-0",
			"refresh_token": "refresh-ack-0",
			"expired":       time.Now().Add(-time.Minute).UTC().Format(time.RFC3339),
		},
	}
	ctx := codexauth.WithRefreshJournal(context.Background(), journal)

	_, errFirst := RefreshCredential(ctx, nil, auth, client)
	var outcome *codexauth.RefreshOutcomeUnknownError
	if !errors.As(errFirst, &outcome) || outcome.Stage != "receipt-write" {
		t.Fatalf("first RefreshCredential error = %v, want RefreshOutcomeUnknownError{Stage: receipt-write}", errFirst)
	}
	if tokenCalls != 1 {
		t.Fatalf("tokenCalls after first attempt = %d, want 1", tokenCalls)
	}

	cliproxyauth.ApplyCredentialRefreshFailure(auth, errFirst, time.Now(), cliproxyauth.RefreshFailureOptions{})
	if auth.RequiresSignIn || auth.AllRefreshGrantsRejected() {
		t.Fatalf("receipt-write failure must stay eligible for recovery: requiresSignIn=%v rejected=%q", auth.RequiresSignIn, auth.RejectedRefreshToken)
	}
	if auth.LastError == nil || auth.LastError.Code != "refresh_outcome_unknown" || auth.LastError.HTTPStatus != http.StatusServiceUnavailable {
		t.Fatalf("LastError = %#v, want 503 refresh_outcome_unknown", auth.LastError)
	}

	resSecond, errSecond := RefreshCredential(ctx, nil, auth, client)
	if errSecond != nil || !resSecond.Acquired || resSecond.Auth == nil {
		t.Fatalf("second RefreshCredential = (%+v, %v), want committed receipt adopted", resSecond, errSecond)
	}
	if got := resSecond.Auth.Metadata["access_token"]; got != "access-ack-1" {
		t.Fatalf("recovered access_token = %v, want access-ack-1", got)
	}
	if got := resSecond.Auth.Metadata["refresh_token"]; got != "refresh-ack-1" {
		t.Fatalf("recovered refresh_token = %v, want refresh-ack-1", got)
	}
	if tokenCalls != 1 {
		t.Fatalf("tokenCalls after recovery = %d, want 1 (must not replay claimed grant)", tokenCalls)
	}
}
