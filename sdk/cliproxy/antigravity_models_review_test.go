package cliproxy

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

func TestAntigravityStaleAuthCannotRestoreExcludedModel(t *testing.T) {
	resetAntigravityCapabilityCache()
	t.Cleanup(resetAntigravityCapabilityCache)
	svc := &Service{cfg: &config.Config{}, coreManager: coreauth.NewManager(nil, nil, nil)}
	auth, _ := svc.coreManager.Register(t.Context(), antigravityTestAuth("stale-auth-models", "http://127.0.0.1:1"))
	t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(auth.ID) })
	const model = "gemini-3.1-flash-lite"
	hints := antigravityModelCapabilityHints{ModelIDs: map[string]struct{}{model: {}}, revision: 1}
	key := svc.antigravityCapabilityKey(auth)
	antigravityCapabilityMu.Lock()
	antigravityCapabilityCache[key] = antigravityCapabilityCacheEntry{hints: hints, expiresAt: time.Now().Add(antigravityCapabilityCacheTTL)}
	antigravityCapabilityMu.Unlock()
	oldEpoch := GlobalModelRegistry().ClientRegistrationEpoch(auth.ID)
	updated := auth.Clone()
	updated.Attributes["excluded_models"] = model
	updated, _ = svc.coreManager.Update(t.Context(), updated)
	svc.registerModelsForAuth(t.Context(), updated)
	svc.WaitAntigravityProbes()
	svc.applyAntigravityModelHints(t.Context(), auth, "antigravity", hints, key, auth.RegistrationEpoch, oldEpoch)
	svc.refreshAntigravityModels(t.Context())
	svc.WaitAntigravityProbes()
	if len(GlobalModelRegistry().GetModelsForClient(auth.ID)) != 0 {
		t.Fatal("stale publisher reinstated excluded model")
	}
	// Even when a stale queued task captures the new registry epoch it must not
	// publish the old account-level model settings.
	currentEpoch := GlobalModelRegistry().ClientRegistrationEpoch(auth.ID)
	svc.applyAntigravityModelHints(t.Context(), auth, "antigravity", hints, key, auth.RegistrationEpoch, currentEpoch)
	if len(GlobalModelRegistry().GetModelsForClient(auth.ID)) != 0 {
		t.Fatal("stale auth accepted with current registry epoch")
	}
}

func TestAntigravityRemovedAccountsReleaseProbeSlots(t *testing.T) {
	resetAntigravityCapabilityCache()
	t.Cleanup(resetAntigravityCapabilityCache)
	started := make(chan struct{}, modelRegistrationMaxWorkersPerCategory)
	healthy := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer token-healthy" {
			healthy <- struct{}{}
			_, _ = w.Write([]byte(`{"models":{}}`))
			return
		}
		w.WriteHeader(200)
		w.(http.Flusher).Flush()
		started <- struct{}{}
		<-r.Context().Done()
	}))
	ctx, cancel := context.WithCancel(t.Context())
	svc := &Service{cfg: &config.Config{}, coreManager: coreauth.NewManager(nil, nil, nil)}
	t.Cleanup(func() { cancel(); svc.WaitAntigravityProbes(); server.Close() })
	for i := range modelRegistrationMaxWorkersPerCategory {
		auth, _ := svc.coreManager.Register(ctx, antigravityTestAuth(fmt.Sprint("removed-", i), server.URL))
		svc.registerModelsForAuth(ctx, auth)
	}
	for range modelRegistrationMaxWorkersPerCategory {
		<-started
	}
	for i := range modelRegistrationMaxWorkersPerCategory {
		svc.applyCoreAuthRemoval(ctx, fmt.Sprint("removed-", i))
	}
	auth, _ := svc.coreManager.Register(ctx, antigravityTestAuth("healthy", server.URL))
	t.Cleanup(func() { GlobalModelRegistry().UnregisterClient(auth.ID) })
	svc.registerModelsForAuth(ctx, auth)
	select {
	case <-healthy:
	case <-time.After(time.Second):
		t.Fatal("removed accounts still occupy all probe slots")
	}
}

type antigravityReviewTransport func(*http.Request) (*http.Response, error)

func (f antigravityReviewTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestAntigravityRetrySchedulerPreservesJitterDeadlines(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		resetAntigravityCapabilityCache()
		defer resetAntigravityCapabilityCache()
		svc := &Service{cfg: &config.Config{}, coreManager: coreauth.NewManager(nil, nil, nil)}
		start := time.Now()
		type observation struct {
			id      string
			elapsed time.Duration
		}
		observed := make(chan observation, 2)
		transport := http.DefaultTransport
		http.DefaultTransport = antigravityReviewTransport(func(r *http.Request) (*http.Response, error) {
			observed <- observation{strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer token-"), time.Since(start)}
			return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"models":{}}`)), Request: r}, nil
		})
		defer func() { http.DefaultTransport = transport }()
		deadlines := map[string]time.Duration{"early": 70 * time.Second, "late": 110 * time.Second}
		for id, deadline := range deadlines {
			auth, _ := svc.coreManager.Register(t.Context(), antigravityTestAuth(id, "https://daily.invalid"))
			defer GlobalModelRegistry().UnregisterClient(auth.ID)
			key := svc.antigravityCapabilityKey(auth) + fmt.Sprintf("/%x", sha256.Sum256([]byte("token-"+id)))
			antigravityCapabilityMu.Lock()
			antigravityAuthFailureCache[key] = antigravityFailureState{failures: 1, lastFailure: start, nextRetry: start.Add(deadline)}
			antigravityCapabilityMu.Unlock()
		}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() { defer close(done); svc.runAntigravityModelRefresh(ctx) }()
		synctest.Wait()
		time.Sleep(130 * time.Second) // Synthetic time: exercise actual scheduler, not just delay arithmetic.
		synctest.Wait()
		cancel()
		<-done
		if len(observed) != 2 {
			t.Fatalf("observed %d retries", len(observed))
		}
		for range 2 {
			got := <-observed
			if got.elapsed != deadlines[got.id] {
				t.Errorf("%s retried at %s, want %s", got.id, got.elapsed, deadlines[got.id])
			}
		}
	})
}

func TestAntigravityAICodeProbeBaseURLRejectsCleartextAndQuotaProjectParity(t *testing.T) {
	t.Setenv("USE_AICODE", "")
	t.Setenv("AICODE_ENDPOINT_URL", "")

	unsafeAuth := &coreauth.Auth{
		ID:         "probe-cleartext-business",
		Provider:   "antigravity",
		Attributes: map[string]string{"base_url": "http://businessaicode.googleapis.com"},
		Metadata:   map[string]any{"project_id": "proj-valid"},
	}
	if urls := coreauth.AntigravityEffectiveModelProbeBaseURLs(unsafeAuth); len(urls) != 1 || urls[0] != antigravityModelBaseURLDaily {
		t.Fatalf("CCPA probe URLs did not exclude http://businessaicode.googleapis.com: %v", urls)
	}
	baseURL, explicit := resolveAntigravityAICodeProbeBaseURL(unsafeAuth)
	if explicit || baseURL != antigravityAICodeProdEndpoint {
		t.Fatalf("resolveAntigravityAICodeProbeBaseURL(http businessaicode) = (%q, %v), want (%q, false)", baseURL, explicit, antigravityAICodeProdEndpoint)
	}

	safeAuth := &coreauth.Auth{
		ID:         "probe-https-business",
		Provider:   "antigravity",
		Attributes: map[string]string{"base_url": "HTTPS://BUSINESSAICODE.GOOGLEAPIS.COM:443/"},
	}
	safeBase, safeExplicit := resolveAntigravityAICodeProbeBaseURL(safeAuth)
	if !safeExplicit || safeBase != "https://businessaicode.googleapis.com" {
		t.Fatalf("resolveAntigravityAICodeProbeBaseURL(https businessaicode) = (%q, %v), want (https://businessaicode.googleapis.com, true)", safeBase, safeExplicit)
	}

	// Invalid quota_project values are skipped consistently across probe quota header and route fingerprint.
	cfgV1Alpha := &config.Config{}
	cfgV1Alpha.Antigravity.AICodeEndpointMode = "v1alpha"
	baseline := &coreauth.Auth{
		ID:       "probe-quota-baseline",
		Provider: "antigravity",
		Metadata: map[string]any{"project_id": "proj-clean-1"},
	}
	baselineFP := coreauth.AntigravitySnapshotRouteFingerprint(baseline, cfgV1Alpha)
	for _, bad := range []string{"projects/", "projects/projects/p", "projects/ proj-a", "proj-a\r\n"} {
		auth := &coreauth.Auth{
			ID:         "probe-quota-skip",
			Provider:   "antigravity",
			Attributes: map[string]string{"quota_project": bad},
			Metadata:   map[string]any{"quota_project": bad, "project_id": "projects/proj-clean-1"},
		}
		if got := resolveAntigravityAICodeProbeQuotaProject(auth); got != "proj-clean-1" {
			t.Fatalf("resolveAntigravityAICodeProbeQuotaProject(%q) = %q, want proj-clean-1", bad, got)
		}
		if gotFP := coreauth.AntigravitySnapshotRouteFingerprint(auth, cfgV1Alpha); gotFP != baselineFP {
			t.Fatalf("AntigravitySnapshotRouteFingerprint(%q) mismatch: got %q, want %q", bad, gotFP, baselineFP)
		}
	}

	// Invalid Attributes["base_url"] (http:// or trailing CRLF) skips to valid HTTPS Metadata["base_url"].
	skipBaseAuth := &coreauth.Auth{
		ID:         "probe-skip-http-to-meta",
		Provider:   "antigravity",
		Attributes: map[string]string{"base_url": "http://businessaicode.googleapis.com"},
		Metadata:   map[string]any{"base_url": "https://businessaicode.googleapis.com"},
	}
	if gotBase, gotExplicit := resolveAntigravityAICodeProbeBaseURL(skipBaseAuth); !gotExplicit || gotBase != "https://businessaicode.googleapis.com" {
		t.Fatalf("resolveAntigravityAICodeProbeBaseURL(http attr + https meta) = (%q, %v), want (https://businessaicode.googleapis.com, true)", gotBase, gotExplicit)
	}
	crlfBaseAuth := &coreauth.Auth{
		ID:         "probe-crlf-only",
		Provider:   "antigravity",
		Attributes: map[string]string{"base_url": "https://businessaicode.googleapis.com\r\n"},
	}
	if gotBase, gotExplicit := resolveAntigravityAICodeProbeBaseURL(crlfBaseAuth); gotExplicit || gotBase != antigravityAICodeProdEndpoint {
		t.Fatalf("resolveAntigravityAICodeProbeBaseURL(crlf only) = (%q, %v), want (%q, false)", gotBase, gotExplicit, antigravityAICodeProdEndpoint)
	}

	// Legacy Metadata["quotaProject"]-only auth computes identical quota project and routeFingerprint.
	legacyQuotaAuth := &coreauth.Auth{
		ID:       "probe-legacy-quotaProject",
		Provider: "antigravity",
		Metadata: map[string]any{"quotaProject": "projects/proj-clean-1"},
	}
	if got := resolveAntigravityAICodeProbeQuotaProject(legacyQuotaAuth); got != "proj-clean-1" {
		t.Fatalf("resolveAntigravityAICodeProbeQuotaProject(quotaProject-only) = %q, want proj-clean-1", got)
	}
	if gotFP := coreauth.AntigravitySnapshotRouteFingerprint(legacyQuotaAuth, cfgV1Alpha); gotFP != baselineFP {
		t.Fatalf("AntigravitySnapshotRouteFingerprint(quotaProject-only) = %q, want %q", gotFP, baselineFP)
	}
}
