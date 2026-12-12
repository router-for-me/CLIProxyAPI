package executor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/cache"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	internalsignature "github.com/router-for-me/CLIProxyAPI/v8/internal/signature"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/signature/signaturetest"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	"google.golang.org/protobuf/encoding/protowire"
)

func newRegisteredAntigravityAuth(baseURL, id, projectID, refreshToken string) *cliproxyauth.Auth {
	a := testAntigravityAuth(baseURL)
	a.ID = id
	a.Provider = "antigravity"
	a.Status = cliproxyauth.StatusActive
	a.Metadata["project_id"] = projectID
	if refreshToken != "" {
		a.Metadata["refresh_token"] = refreshToken
	}
	return a
}

func registerAntigravityTestModels(t *testing.T, authID string, modelIDs ...string) {
	t.Helper()
	models := make([]*registry.ModelInfo, 0, len(modelIDs))
	for _, id := range modelIDs {
		models = append(models, &registry.ModelInfo{ID: id})
	}
	registry.GetGlobalRegistry().RegisterClient(authID, "antigravity", models)
	t.Cleanup(func() {
		registry.GetGlobalRegistry().UnregisterClient(authID)
	})
}

func testValidGeminiTinkSignature(seed byte) string {
	ciphertext := make([]byte, 48)
	ciphertext[0] = 0x01
	for i := 1; i < len(ciphertext); i++ {
		ciphertext[i] = seed + byte(i)
	}
	inner := protowire.AppendTag(nil, 1, protowire.BytesType)
	inner = protowire.AppendBytes(inner, ciphertext)
	encoded := protowire.AppendTag(nil, 2, protowire.BytesType)
	encoded = protowire.AppendBytes(encoded, inner)
	return base64.StdEncoding.EncodeToString(encoded)
}

func TestAntigravityManagerFailoverMultiTurnABBandABA(t *testing.T) {
	sigA := issue4959GeminiThoughtSignature()
	sigB := testValidGeminiTinkSignature(0x42)
	if sigA == sigB {
		t.Fatal("test signatures must be distinct")
	}
	if d := internalsignature.DecideSignatureCompatibility(internalsignature.SignatureProviderGemini, sigB, internalsignature.SignatureBlockKindGeminiFunctionCall); !d.Compatible {
		t.Fatalf("sigB is not Gemini-compatible: %+v", d)
	}
	sentinel := internalsignature.GeminiSkipThoughtSignatureValidator

	newUpstream := func(t *testing.T, emitSig string, failFlag *atomic.Bool) (*httptest.Server, *sync.Mutex, *[][]byte) {
		t.Helper()
		var mu sync.Mutex
		var bodies [][]byte
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, errRead := io.ReadAll(r.Body)
			if errRead != nil {
				t.Errorf("read body: %v", errRead)
				return
			}
			mu.Lock()
			bodies = append(bodies, body)
			mu.Unlock()
			if failFlag != nil && failFlag.Load() {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(`{"error":{"code":429,"message":"quota exhausted","status":"RESOURCE_EXHAUSTED"}}`))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"reply","thoughtSignature":%q}]},"finishReason":"STOP"}]}}`, emitSig)
		}))
		t.Cleanup(srv.Close)
		return srv, &mu, &bodies
	}

	t.Run("A_to_B_to_B_keeps_scrubbing_A_and_preserves_B_signatures", func(t *testing.T) {
		cache.ClearAntigravityCredentialSignatures()
		t.Cleanup(cache.ClearAntigravityCredentialSignatures)
		var failA atomic.Bool
		srvA, muA, bodiesA := newUpstream(t, sigA, &failA)
		srvB, muB, bodiesB := newUpstream(t, sigB, nil)

		cfg := &config.Config{RequestRetry: 1}
		selector := cliproxyauth.NewSessionAffinitySelectorWithConfig(cliproxyauth.SessionAffinityConfig{
			Fallback: &cliproxyauth.RoundRobinSelector{},
			TTL:      time.Hour,
		})
		t.Cleanup(selector.Stop)

		mgr := cliproxyauth.NewManager(nil, selector, nil)
		mgr.SetConfig(cfg)
		mgr.RegisterExecutor(NewAntigravityExecutor(cfg))

		authA := newRegisteredAntigravityAuth(srvA.URL, "auth-abb-a", "proj-abb-a", "rt-abb-a")
		authB := newRegisteredAntigravityAuth(srvB.URL, "auth-abb-b", "proj-abb-b", "rt-abb-b")
		const model = "gemini-4-carbon-high"
		if _, errReg := mgr.Register(context.Background(), authA); errReg != nil {
			t.Fatalf("register authA: %v", errReg)
		}
		if _, errReg := mgr.Register(context.Background(), authB); errReg != nil {
			t.Fatalf("register authB: %v", errReg)
		}
		registerAntigravityTestModels(t, authA.ID, model)
		registerAntigravityTestModels(t, authB.ID, model)
		const sessionID = "sess-e2e-abb"

		// Turn 1: lands on Account A and records sigA as owned by authA.
		turn1 := []byte(`{"request":{"sessionId":"` + sessionID + `","contents":[{"role":"user","parts":[{"text":"turn 1"}]}]}}`)
		if _, errExec := mgr.Execute(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{
			Model:   model,
			Payload: turn1,
		}, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatAntigravity,
			ResponseFormat:  sdktranslator.FormatAntigravity,
			OriginalRequest: turn1,
		}); errExec != nil {
			t.Fatalf("turn 1 Execute() error = %v", errExec)
		}
		muA.Lock()
		countA1 := len(*bodiesA)
		muA.Unlock()
		if countA1 != 1 {
			t.Fatalf("turn 1 Account A calls = %d, want 1", countA1)
		}

		// Turn 2: put Account A in cooldown so the selector routes Turn 2 to Account B.
		// Account B must NOT see sigA and records sigB from its response.
		_ = failA
		cooldownAuthA, okGet := mgr.GetByID(authA.ID)
		if !okGet || cooldownAuthA == nil {
			t.Fatal("authA missing from manager")
		}
		cooldownAuthA.ModelStates = map[string]*cliproxyauth.ModelState{
			model: {
				Unavailable:    true,
				NextRetryAfter: time.Now().Add(time.Minute),
				LastError:      &cliproxyauth.Error{HTTPStatus: http.StatusServiceUnavailable, Message: "transient 503"},
			},
		}
		if _, errUpd := mgr.Update(context.Background(), cooldownAuthA); errUpd != nil {
			t.Fatalf("update authA cooldown: %v", errUpd)
		}
		turn2 := []byte(`{"request":{"sessionId":"` + sessionID + `","contents":[
			{"role":"user","parts":[{"text":"turn 1"}]},
			{"role":"model","parts":[{"functionCall":{"id":"call-1","name":"read","args":{}},"thoughtSignature":"` + sigA + `"}]},
			{"role":"user","parts":[{"functionResponse":{"id":"call-1","name":"read","response":{"ok":true}}}]}
		]}}`)
		if _, errExec := mgr.Execute(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{
			Model:   model,
			Payload: turn2,
		}, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatAntigravity,
			ResponseFormat:  sdktranslator.FormatAntigravity,
			OriginalRequest: turn2,
		}); errExec != nil {
			t.Fatalf("turn 2 failover Execute() error = %v", errExec)
		}
		muB.Lock()
		if len(*bodiesB) != 1 {
			muB.Unlock()
			t.Fatalf("turn 2 Account B calls = %d, want 1", len(*bodiesB))
		}
		bodyBTurn2 := string((*bodiesB)[0])
		muB.Unlock()
		if strings.Contains(bodyBTurn2, sigA) {
			t.Fatalf("turn 2 failover leaked Account A signature to Account B: %s", bodyBTurn2)
		}
		if got := ojson.Get(bodyBTurn2, "request.contents.1.parts.0.thoughtSignature").String(); got != sentinel {
			t.Fatalf("turn 2 first functionCall thoughtSignature = %q, want %q", got, sentinel)
		}

		// Turn 3 (A -> B -> B): normal cache hit on Account B with history carrying BOTH sigA and sigB.
		// Account B MUST STILL scrub sigA while preserving its own sigB!
		turn3 := []byte(`{"request":{"sessionId":"` + sessionID + `","contents":[
			{"role":"user","parts":[{"text":"turn 1"}]},
			{"role":"model","parts":[{"functionCall":{"id":"call-1","name":"read","args":{}},"thoughtSignature":"` + sigA + `"}]},
			{"role":"user","parts":[{"functionResponse":{"id":"call-1","name":"read","response":{"ok":true}}}]},
			{"role":"model","parts":[{"text":"reply B","thoughtSignature":"` + sigB + `"}]},
			{"role":"user","parts":[{"text":"turn 3"}]}
		]}}`)
		if _, errExec := mgr.Execute(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{
			Model:   model,
			Payload: turn3,
		}, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatAntigravity,
			ResponseFormat:  sdktranslator.FormatAntigravity,
			OriginalRequest: turn3,
		}); errExec != nil {
			t.Fatalf("turn 3 Execute() error = %v", errExec)
		}
		muB.Lock()
		if len(*bodiesB) != 2 {
			muB.Unlock()
			t.Fatalf("turn 3 Account B calls = %d, want 2", len(*bodiesB))
		}
		bodyBTurn3 := string((*bodiesB)[1])
		muB.Unlock()
		if strings.Contains(bodyBTurn3, sigA) {
			t.Fatalf("turn 3 (A->B->B) leaked Account A signature to Account B: %s", bodyBTurn3)
		}
		if got := ojson.Get(bodyBTurn3, "request.contents.1.parts.0.thoughtSignature").String(); got != sentinel {
			t.Fatalf("turn 3 (A->B->B) turn 1 functionCall signature = %q, want %q", got, sentinel)
		}
		if got := ojson.Get(bodyBTurn3, "request.contents.3.parts.0.thoughtSignature").String(); got != sigB {
			t.Fatalf("turn 3 (A->B->B) dropped Account B's own signature: got %q, want %q", got, sigB)
		}
	})

	t.Run("A_to_B_to_A_transient_failover_scrubs_B_and_preserves_A_signatures", func(t *testing.T) {
		cache.ClearAntigravityCredentialSignatures()
		t.Cleanup(cache.ClearAntigravityCredentialSignatures)
		srvA, muA, bodiesA := newUpstream(t, sigA, nil)
		srvB, muB, bodiesB := newUpstream(t, sigB, nil)

		cfg := &config.Config{RequestRetry: 1}
		selector := cliproxyauth.NewSessionAffinitySelectorWithConfig(cliproxyauth.SessionAffinityConfig{
			Fallback: &cliproxyauth.RoundRobinSelector{},
			TTL:      time.Hour,
			RebindOn: cliproxyauth.SessionAffinityRebindOnQuota,
		})
		t.Cleanup(selector.Stop)

		mgr := cliproxyauth.NewManager(nil, selector, nil)
		mgr.SetConfig(cfg)
		mgr.RegisterExecutor(NewAntigravityExecutor(cfg))

		authA := newRegisteredAntigravityAuth(srvA.URL, "auth-aba-a", "proj-aba-a", "rt-aba-a")
		authB := newRegisteredAntigravityAuth(srvB.URL, "auth-aba-b", "proj-aba-b", "rt-aba-b")
		const model = "gemini-4-carbon-high"
		if _, errReg := mgr.Register(context.Background(), authA); errReg != nil {
			t.Fatalf("register authA: %v", errReg)
		}
		if _, errReg := mgr.Register(context.Background(), authB); errReg != nil {
			t.Fatalf("register authB: %v", errReg)
		}
		registerAntigravityTestModels(t, authA.ID, model)
		registerAntigravityTestModels(t, authB.ID, model)
		const sessionID = "sess-e2e-aba"

		// Turn 1: binds session to Account A and records sigA.
		turn1 := []byte(`{"request":{"sessionId":"` + sessionID + `","contents":[{"role":"user","parts":[{"text":"turn 1"}]}]}}`)
		if _, errExec := mgr.Execute(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{
			Model:   model,
			Payload: turn1,
		}, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatAntigravity,
			ResponseFormat:  sdktranslator.FormatAntigravity,
			OriginalRequest: turn1,
		}); errExec != nil {
			t.Fatalf("turn 1 Execute() error = %v", errExec)
		}

		// Put Account A into a transient non-quota cooldown so RebindOnQuota preserves A's binding while failing over to B.
		cooldownAuthA, okGet := mgr.GetByID(authA.ID)
		if !okGet || cooldownAuthA == nil {
			t.Fatal("authA missing from manager")
		}
		cooldownAuthA.ModelStates = map[string]*cliproxyauth.ModelState{
			model: {
				Unavailable:    true,
				NextRetryAfter: time.Now().Add(time.Minute),
				LastError:      &cliproxyauth.Error{HTTPStatus: http.StatusServiceUnavailable, Message: "transient 503"},
			},
		}
		if _, errUpd := mgr.Update(context.Background(), cooldownAuthA); errUpd != nil {
			t.Fatalf("update authA cooldown: %v", errUpd)
		}

		// Turn 2: transient failover to Account B (preserves binding on A, marks session cross-account).
		turn2 := []byte(`{"request":{"sessionId":"` + sessionID + `","contents":[
			{"role":"user","parts":[{"text":"turn 1"}]},
			{"role":"model","parts":[{"text":"reply A","thoughtSignature":"` + sigA + `"}]},
			{"role":"user","parts":[{"text":"turn 2"}]}
		]}}`)
		if _, errExec := mgr.Execute(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{
			Model:   model,
			Payload: turn2,
		}, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatAntigravity,
			ResponseFormat:  sdktranslator.FormatAntigravity,
			OriginalRequest: turn2,
		}); errExec != nil {
			t.Fatalf("turn 2 transient failover Execute() error = %v", errExec)
		}
		muB.Lock()
		if len(*bodiesB) != 1 {
			muB.Unlock()
			t.Fatalf("turn 2 Account B calls = %d, want 1", len(*bodiesB))
		}
		bodyBTurn2 := string((*bodiesB)[0])
		muB.Unlock()
		if strings.Contains(bodyBTurn2, sigA) {
			t.Fatalf("turn 2 leaked Account A signature to Account B: %s", bodyBTurn2)
		}

		// Recover Account A.
		recoveredAuthA, _ := mgr.GetByID(authA.ID)
		recoveredAuthA.ModelStates = map[string]*cliproxyauth.ModelState{
			model: {Unavailable: false},
		}
		if _, errUpd := mgr.Update(context.Background(), recoveredAuthA); errUpd != nil {
			t.Fatalf("recover authA: %v", errUpd)
		}

		// Turn 3 (A -> B -> A): returns to Account A with history carrying BOTH sigA and sigB.
		// Account A MUST preserve sigA and scrub sigB!
		turn3 := []byte(`{"request":{"sessionId":"` + sessionID + `","contents":[
			{"role":"user","parts":[{"text":"turn 1"}]},
			{"role":"model","parts":[{"text":"reply A","thoughtSignature":"` + sigA + `"}]},
			{"role":"user","parts":[{"text":"turn 2"}]},
			{"role":"model","parts":[{"functionCall":{"id":"call-b","name":"read","args":{}},"thoughtSignature":"` + sigB + `"}]},
			{"role":"user","parts":[{"functionResponse":{"id":"call-b","name":"read","response":{"ok":true}}}]}
		]}}`)
		if _, errExec := mgr.Execute(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{
			Model:   model,
			Payload: turn3,
		}, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatAntigravity,
			ResponseFormat:  sdktranslator.FormatAntigravity,
			OriginalRequest: turn3,
		}); errExec != nil {
			t.Fatalf("turn 3 (A->B->A) Execute() error = %v", errExec)
		}
		muA.Lock()
		if len(*bodiesA) != 2 {
			muA.Unlock()
			t.Fatalf("turn 3 Account A calls = %d, want 2", len(*bodiesA))
		}
		bodyATurn3 := string((*bodiesA)[1])
		muA.Unlock()
		if strings.Contains(bodyATurn3, sigB) {
			t.Fatalf("turn 3 (A->B->A) leaked Account B signature to Account A: %s", bodyATurn3)
		}
		if got := ojson.Get(bodyATurn3, "request.contents.1.parts.0.thoughtSignature").String(); got != sigA {
			t.Fatalf("turn 3 (A->B->A) dropped Account A's own signature: got %q, want %q", got, sigA)
		}
		if got := ojson.Get(bodyATurn3, "request.contents.3.parts.0.thoughtSignature").String(); got != sentinel {
			t.Fatalf("turn 3 (A->B->A) foreign B functionCall signature = %q, want %q", got, sentinel)
		}
	})
}

func TestAntigravityDefaultNonAffinitySelectorThirdRequestScrubsHistoricalForeignSignature(t *testing.T) {
	cache.ClearAntigravityCredentialSignatures()
	t.Cleanup(cache.ClearAntigravityCredentialSignatures)

	sentinel := internalsignature.GeminiSkipThoughtSignatureValidator

	t.Run("gemini A->B->B under default round-robin selector", func(t *testing.T) {
		sigA := issue4959GeminiThoughtSignature()
		sigB := testValidGeminiTinkSignature(0x71)
		var aFail atomic.Bool

		newServer := func(emitSig string, failFlag *atomic.Bool) (*httptest.Server, *sync.Mutex, *[][]byte) {
			var mu sync.Mutex
			var bodies [][]byte
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, errRead := io.ReadAll(r.Body)
				if errRead != nil {
					t.Errorf("read body: %v", errRead)
					return
				}
				mu.Lock()
				bodies = append(bodies, body)
				mu.Unlock()
				if failFlag != nil && failFlag.Load() {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusTooManyRequests)
					_, _ = w.Write([]byte(`{"error":{"code":429,"message":"quota exhausted","status":"RESOURCE_EXHAUSTED"}}`))
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"id":"call-srv","name":"read","args":{}},"thoughtSignature":"` + emitSig + `"}]},"finishReason":"STOP"}]}}`))
			}))
			t.Cleanup(srv.Close)
			return srv, &mu, &bodies
		}

		srvA, _, _ := newServer(sigA, &aFail)
		srvB, muB, bodiesB := newServer(sigB, nil)

		// Default non-affinity selector (plain RoundRobinSelector, NO SessionAffinitySelector).
		cfg := &config.Config{RequestRetry: 1}
		mgr := cliproxyauth.NewManager(nil, &cliproxyauth.RoundRobinSelector{}, nil)
		mgr.SetConfig(cfg)
		mgr.RegisterExecutor(NewAntigravityExecutor(cfg))

		authA := newRegisteredAntigravityAuth(srvA.URL, "auth-rr-gem-a", "proj-rr-gem-a", "rt-rr-gem-a")
		authB := newRegisteredAntigravityAuth(srvB.URL, "auth-rr-gem-b", "proj-rr-gem-b", "rt-rr-gem-b")
		if _, errReg := mgr.Register(context.Background(), authA); errReg != nil {
			t.Fatalf("register authA: %v", errReg)
		}
		if _, errReg := mgr.Register(context.Background(), authB); errReg != nil {
			t.Fatalf("register authB: %v", errReg)
		}
		registerAntigravityTestModels(t, authA.ID, "gemini-4-carbon-high")
		registerAntigravityTestModels(t, authB.ID, "gemini-4-carbon-high")

		// Turn 1 -> Account A (records sigA under authA scope).
		turn1 := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"turn 1"}]}]}}`)
		if _, err1 := mgr.Execute(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{
			Model:   "gemini-4-carbon-high",
			Payload: turn1,
		}, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatAntigravity,
			ResponseFormat:  sdktranslator.FormatAntigravity,
			OriginalRequest: turn1,
		}); err1 != nil {
			t.Fatalf("Turn 1 Execute() error = %v", err1)
		}

		// Turn 2 -> RoundRobin routes directly to Account B (no CrossAccountFailoverMetadataKey set!).
		// History carries sigA from Turn 1 -> Account B emits sigB (recorded under authB scope).
		turn2 := []byte(`{"request":{"contents":[
			{"role":"user","parts":[{"text":"turn 1"}]},
			{"role":"model","parts":[{"functionCall":{"id":"call-1","name":"read","args":{}},"thoughtSignature":"` + sigA + `"}]},
			{"role":"user","parts":[{"functionResponse":{"id":"call-1","name":"read","response":{"ok":true}}}]}
		]}}`)
		if _, err2 := mgr.Execute(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{
			Model:   "gemini-4-carbon-high",
			Payload: turn2,
		}, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatAntigravity,
			ResponseFormat:  sdktranslator.FormatAntigravity,
			OriginalRequest: turn2,
		}); err2 != nil {
			t.Fatalf("Turn 2 Execute() error = %v", err2)
		}

		// Turn 3 -> Disable Account A so RoundRobin picks Account B directly (no failover retry in Turn 3!).
		// History carries BOTH Turn 1 (sigA) and Turn 2 (sigB).
		// Account B MUST NOT receive sigA, MUST substitute bypass sentinel on Turn 1, and MUST keep sigB on Turn 2.
		authA.Disabled = true
		if _, errUpd := mgr.Update(context.Background(), authA); errUpd != nil {
			t.Fatalf("update authA disabled: %v", errUpd)
		}
		turn3 := []byte(`{"request":{"contents":[
			{"role":"user","parts":[{"text":"turn 1"}]},
			{"role":"model","parts":[{"functionCall":{"id":"call-1","name":"read","args":{}},"thoughtSignature":"` + sigA + `"}]},
			{"role":"user","parts":[{"functionResponse":{"id":"call-1","name":"read","response":{"ok":true}}}]},
			{"role":"model","parts":[{"functionCall":{"id":"call-2","name":"write","args":{}},"thoughtSignature":"` + sigB + `"}]},
			{"role":"user","parts":[{"functionResponse":{"id":"call-2","name":"write","response":{"ok":true}}}]}
		]}}`)
		if _, err3 := mgr.Execute(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{
			Model:   "gemini-4-carbon-high",
			Payload: turn3,
		}, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatAntigravity,
			ResponseFormat:  sdktranslator.FormatAntigravity,
			OriginalRequest: turn3,
		}); err3 != nil {
			t.Fatalf("Turn 3 Execute() error = %v", err3)
		}

		muB.Lock()
		defer muB.Unlock()
		if len(*bodiesB) != 2 {
			t.Fatalf("Account B calls = %d, want 2 (Turn 2 + Turn 3)", len(*bodiesB))
		}
		for idx, raw := range *bodiesB {
			bodyStr := string(raw)
			if strings.Contains(bodyStr, sigA) {
				t.Fatalf("non-affinity Account B call %d leaked Account A signature: %s", idx+2, bodyStr)
			}
			if got := ojson.Get(bodyStr, "request.contents.1.parts.0.thoughtSignature").String(); got != sentinel {
				t.Fatalf("non-affinity Account B call %d Turn 1 signature = %q, want %q", idx+2, got, sentinel)
			}
		}
		turn3Body := string((*bodiesB)[1])
		if got := ojson.Get(turn3Body, "request.contents.3.parts.0.thoughtSignature").String(); got != sigB {
			t.Fatalf("non-affinity Account B Turn 3 lost its own Turn 2 signature: got %q, want %q", got, sigB)
		}
	})

	t.Run("claude A->B->B under default round-robin selector strips foreign thought block", func(t *testing.T) {
		sigA := signaturetest.AntigravityCAQSWithChannel(27)
		sigB := signaturetest.AntigravityCAQSWithChannel(28)

		newClaudeServer := func(emitSig, thoughtText string) (*httptest.Server, *sync.Mutex, *[][]byte) {
			var mu sync.Mutex
			var bodies [][]byte
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, errRead := io.ReadAll(r.Body)
				if errRead != nil {
					t.Errorf("read body: %v", errRead)
					return
				}
				mu.Lock()
				bodies = append(bodies, body)
				mu.Unlock()
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write([]byte(`data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"` + thoughtText + `","thought":true,"thoughtSignature":"` + emitSig + `"},{"text":"done"}]},"finishReason":"STOP"}]}}` + "\n\n"))
			}))
			t.Cleanup(srv.Close)
			return srv, &mu, &bodies
		}

		srvA, _, _ := newClaudeServer(sigA, "claude thought A")
		srvB, muB, bodiesB := newClaudeServer(sigB, "claude thought B")

		cfg := &config.Config{}
		mgr := cliproxyauth.NewManager(nil, &cliproxyauth.RoundRobinSelector{}, nil)
		mgr.SetConfig(cfg)
		mgr.RegisterExecutor(NewAntigravityExecutor(cfg))

		authA := newRegisteredAntigravityAuth(srvA.URL, "auth-rr-claude-a", "proj-rr-claude-a", "rt-rr-claude-a")
		authB := newRegisteredAntigravityAuth(srvB.URL, "auth-rr-claude-b", "proj-rr-claude-b", "rt-rr-claude-b")
		if _, errReg := mgr.Register(context.Background(), authA); errReg != nil {
			t.Fatalf("register authA: %v", errReg)
		}
		if _, errReg := mgr.Register(context.Background(), authB); errReg != nil {
			t.Fatalf("register authB: %v", errReg)
		}
		registerAntigravityTestModels(t, authA.ID, "claude-sonnet-5-5-high")
		registerAntigravityTestModels(t, authB.ID, "claude-sonnet-5-5-high")

		turn1 := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"turn 1"}]}]}}`)
		if _, err1 := mgr.Execute(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{
			Model:   "claude-sonnet-5-5-high",
			Payload: turn1,
		}, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatAntigravity,
			ResponseFormat:  sdktranslator.FormatAntigravity,
			OriginalRequest: turn1,
		}); err1 != nil {
			t.Fatalf("Turn 1 Execute() error = %v", err1)
		}

		turn2 := []byte(`{"request":{"contents":[
			{"role":"user","parts":[{"text":"turn 1"}]},
			{"role":"model","parts":[{"text":"claude thought A","thought":true,"thoughtSignature":"` + sigA + `"},{"text":"reply A"}]},
			{"role":"user","parts":[{"text":"turn 2"}]}
		]}}`)
		if _, err2 := mgr.Execute(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{
			Model:   "claude-sonnet-5-5-high",
			Payload: turn2,
		}, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatAntigravity,
			ResponseFormat:  sdktranslator.FormatAntigravity,
			OriginalRequest: turn2,
		}); err2 != nil {
			t.Fatalf("Turn 2 Execute() error = %v", err2)
		}

		authA.Disabled = true
		if _, errUpd := mgr.Update(context.Background(), authA); errUpd != nil {
			t.Fatalf("disable authA: %v", errUpd)
		}
		turn3 := []byte(`{"request":{"contents":[
			{"role":"user","parts":[{"text":"turn 1"}]},
			{"role":"model","parts":[{"text":"claude thought A","thought":true,"thoughtSignature":"` + sigA + `"},{"text":"reply A"}]},
			{"role":"user","parts":[{"text":"turn 2"}]},
			{"role":"model","parts":[{"text":"claude thought B","thought":true,"thoughtSignature":"` + sigB + `"},{"text":"reply B"}]},
			{"role":"user","parts":[{"text":"turn 3"}]}
		]}}`)
		if _, err3 := mgr.Execute(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{
			Model:   "claude-sonnet-5-5-high",
			Payload: turn3,
		}, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatAntigravity,
			ResponseFormat:  sdktranslator.FormatAntigravity,
			OriginalRequest: turn3,
		}); err3 != nil {
			t.Fatalf("Turn 3 Execute() error = %v", err3)
		}

		muB.Lock()
		defer muB.Unlock()
		if len(*bodiesB) != 2 {
			t.Fatalf("Account B calls = %d, want 2", len(*bodiesB))
		}
		turn3Body := string((*bodiesB)[1])
		if strings.Contains(turn3Body, sigA) || strings.Contains(turn3Body, "claude thought A") {
			t.Fatalf("Claude non-affinity Turn 3 leaked Account A signed thinking block: %s", turn3Body)
		}
		if strings.Contains(turn3Body, sentinel) {
			t.Fatalf("Claude non-affinity Turn 3 must never inject Gemini bypass sentinel: %s", turn3Body)
		}
		if !strings.Contains(turn3Body, sigB) || !strings.Contains(turn3Body, "claude thought B") {
			t.Fatalf("Claude non-affinity Turn 3 lost Account B's own thinking block: %s", turn3Body)
		}
	})
}

type e2eHomeSequenceDispatcher struct {
	seq   atomic.Int32
	auths []*cliproxyauth.Auth
}

func (*e2eHomeSequenceDispatcher) HeartbeatOK() bool { return true }

func (d *e2eHomeSequenceDispatcher) RPopAuth(context.Context, string, string, http.Header, int) ([]byte, error) {
	idx := int(d.seq.Add(1)) - 1
	if idx >= len(d.auths) {
		return nil, &cliproxyauth.Error{Code: "auth_not_found", Message: "no more auths", HTTPStatus: http.StatusNotFound}
	}
	return json.Marshal(map[string]any{"auth": d.auths[idx]})
}

func (*e2eHomeSequenceDispatcher) AbortAmbiguousDispatch() {}

func TestAntigravityCreditsFallbackDoesNotSendAcrossAccounts(t *testing.T) {
	sigA := signaturetest.AntigravityCAQSWithChannel(29)

	for _, streamMode := range []bool{false, true} {
		modeName := "non_stream"
		if streamMode {
			modeName = "stream"
		}
		t.Run(modeName, func(t *testing.T) {
			cache.ClearAntigravityCredentialSignatures()
			t.Cleanup(cache.ClearAntigravityCredentialSignatures)
			var aCalls, bCalls atomic.Int32
			srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				aCalls.Add(1)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(`{"error":{"code":429,"message":"quota exhausted","status":"RESOURCE_EXHAUSTED"}}`))
			}))
			defer srvA.Close()

			var muB sync.Mutex
			var capturedB []byte
			srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				bCalls.Add(1)
				body, errRead := io.ReadAll(r.Body)
				if errRead != nil {
					t.Errorf("read body: %v", errRead)
					return
				}
				muB.Lock()
				capturedB = body
				muB.Unlock()
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write([]byte(`data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}]}}` + "\n\n"))
			}))
			defer srvB.Close()

			cfg := &config.Config{
				QuotaExceeded: config.QuotaExceeded{AntigravityCredits: true},
			}
			mgr := cliproxyauth.NewManager(nil, &cliproxyauth.FillFirstSelector{}, nil)
			mgr.SetConfig(cfg)
			mgr.RegisterExecutor(NewAntigravityExecutor(cfg))

			// Account A is active and gets attempted first -> exhausts quota (429).
			// Account B is in quota cooldown and must not receive any part of Account A’s request.
			authA := newRegisteredAntigravityAuth(srvA.URL, "auth-credits-a-"+modeName, "proj-credits-a", "rt-credits-a")
			authB := newRegisteredAntigravityAuth(srvB.URL, "auth-credits-b-"+modeName, "proj-credits-b", "rt-credits-b")
			authB.ModelStates = map[string]*cliproxyauth.ModelState{
				"claude-sonnet-5-5-high": {
					Status:         cliproxyauth.StatusActive,
					Unavailable:    true,
					NextRetryAfter: time.Now().Add(10 * time.Minute),
					Quota: cliproxyauth.QuotaState{
						Exceeded:      true,
						NextRecoverAt: time.Now().Add(10 * time.Minute),
					},
				},
			}
			registeredA, errReg := mgr.Register(t.Context(), authA)
			if errReg != nil {
				t.Fatalf("register authA: %v", errReg)
			}
			registeredB, errReg := mgr.Register(t.Context(), authB)
			if errReg != nil {
				t.Fatalf("register authB: %v", errReg)
			}
			registerAntigravityTestModels(t, authA.ID, "claude-sonnet-5-5-high")
			registerAntigravityTestModels(t, authB.ID, "claude-sonnet-5-5-high")
			cache.RecordAntigravityCredentialSignatureContext(t.Context(), antigravitySignatureOwnershipScope(registeredA), sigA)

			// A known credit balance on B does not authorize sending a request from A.
			cliproxyauth.SetAntigravityCreditsHintForAuth(registeredA, cliproxyauth.AntigravityCreditsHint{Known: true, Available: false, UpdatedAt: time.Now()})
			cliproxyauth.SetAntigravityCreditsHintForAuth(registeredB, cliproxyauth.AntigravityCreditsHint{Known: true, Available: true, CreditAmount: 100, MinCreditAmount: 1, UpdatedAt: time.Now()})
			t.Cleanup(func() {
				cliproxyauth.EvictAntigravityCreditsHint(authA.ID)
				cliproxyauth.EvictAntigravityCreditsHint(authB.ID)
			})

			if hint, ok := cliproxyauth.GetAntigravityCreditsHintForAuth(registeredB); !ok || !hint.Known || !hint.Available {
				t.Fatal("fixture did not record credit availability for the cooled-down credential")
			}

			// Include prior conversation data to check that nothing leaves the selected account.
			payload := []byte(`{"request":{"sessionId":"sess-credits-` + modeName + `","contents":[
				{"role":"user","parts":[{"text":"turn 1"}]},
				{"role":"model","parts":[
					{"text":"account A thinking","thought":true,"thoughtSignature":"` + sigA + `"},
					{"text":"account A answer"}
				]},
				{"role":"user","parts":[{"text":"turn 2"}]}
			]}}`)

			req := cliproxyexecutor.Request{Model: "claude-sonnet-5-5-high", Payload: payload}
			opts := cliproxyexecutor.Options{
				SourceFormat:    sdktranslator.FormatAntigravity,
				ResponseFormat:  sdktranslator.FormatAntigravity,
				Stream:          streamMode,
				OriginalRequest: payload,
			}

			call := func(m *cliproxyauth.Manager, request cliproxyexecutor.Request, options cliproxyexecutor.Options) error {
				if !streamMode {
					_, errExec := m.Execute(t.Context(), []string{"antigravity"}, request, options)
					return errExec
				}
				result, errStream := m.ExecuteStream(t.Context(), []string{"antigravity"}, request, options)
				if errStream != nil {
					return errStream
				}
				var chunkErr error
				for chunk := range result.Chunks {
					if chunk.Err != nil {
						chunkErr = chunk.Err
					}
				}
				return chunkErr
			}
			responseErr := call(mgr, req, opts)
			var status interface{ StatusCode() int }
			if !errors.As(responseErr, &status) || status.StatusCode() != http.StatusTooManyRequests || aCalls.Load() != 1 {
				t.Fatalf("request error = %v, calls to A = %d, want original 429 after one attempt", responseErr, aCalls.Load())
			}
			if bCalls.Load() != 0 {
				t.Fatal("quota-denied request reached a different account")
			}

			// A separate request with one authorized credential still works normally.
			allowed := cliproxyauth.NewManager(nil, &cliproxyauth.FillFirstSelector{}, nil)
			allowed.SetConfig(&config.Config{})
			allowed.RegisterExecutor(NewAntigravityExecutor(&config.Config{}))
			standalone := authB.Clone()
			standalone.ID += "-standalone"
			standalone.ModelStates = nil
			registerAntigravityTestModels(t, standalone.ID, req.Model)
			if _, errReg := allowed.Register(t.Context(), standalone); errReg != nil {
				t.Fatal(errReg)
			}
			req.Payload = []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"normal request"}]}]}}`)
			opts.OriginalRequest = req.Payload
			if errAllowed := call(allowed, req, opts); errAllowed != nil {
				t.Fatalf("single-authorized request: %v", errAllowed)
			}
			muB.Lock()
			bodyB := string(capturedB)
			muB.Unlock()
			if bCalls.Load() != 1 || !strings.Contains(bodyB, "normal request") || strings.Contains(bodyB, sigA) || strings.Contains(bodyB, "enabledCreditTypes") {
				t.Fatal("unexpected payload for the independent request")
			}
		})
	}
}

func TestIssue8943_AntigravityThoughtSignatureMidRequest429FailoverScrubsForeignSignature(t *testing.T) {
	sigA := signaturetest.AntigravityCAQSWithChannel(31)
	const sentinel = "skip_thought_signature_validator"

	const quotaBody = `{"error":{"code":429,"message":"Individual quota reached. Please upgrade your subscription to increase your limits. Resets in 2h26m5s.","status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"QUOTA_EXHAUSTED","domain":"cloudcode-pa.googleapis.com"},{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"8765s"}]}}`

	type familyCase struct {
		name         string
		model        string
		turn2Payload []byte
		verifyBodyB  func(t *testing.T, bodyB string)
	}

	families := []familyCase{
		{
			name:  "gemini_function_call",
			model: "gemini-4-neon-xhigh",
			turn2Payload: []byte(`{"request":{"contents":[
				{"role":"user","parts":[{"text":"turn 1 alpha"}]},
				{"role":"model","parts":[
					{"text":"gemini thought A","thought":true,"thoughtSignature":"` + sigA + `"},
					{"functionCall":{"name":"get_weather","args":{"city":"Tokyo"}},"thoughtSignature":"` + sigA + `"}
				]},
				{"role":"user","parts":[{"functionResponse":{"name":"get_weather","response":{"temp":"22C"}}}]}
			]}}`),
			verifyBodyB: func(t *testing.T, bodyB string) {
				t.Helper()
				if strings.Contains(bodyB, sigA) {
					t.Fatalf("Account B received foreign Gemini signature %q: %s", sigA, bodyB)
				}
				if !strings.Contains(bodyB, sentinel) {
					t.Fatalf("Account B did not replace foreign Gemini functionCall signature with %q: %s", sentinel, bodyB)
				}
			},
		},
		{
			name:  "claude_thinking_block",
			model: "claude-sonnet-5-5-high",
			turn2Payload: []byte(`{"request":{"contents":[
				{"role":"user","parts":[{"text":"turn 1 alpha"}]},
				{"role":"model","parts":[
					{"text":"claude thought A","thought":true,"thoughtSignature":"` + sigA + `"},
					{"text":"answer from A"}
				]},
				{"role":"user","parts":[{"text":"turn 2 beta"}]}
			]}}`),
			verifyBodyB: func(t *testing.T, bodyB string) {
				t.Helper()
				if strings.Contains(bodyB, sigA) || strings.Contains(bodyB, "claude thought A") {
					t.Fatalf("Account B received foreign Claude thinking block: %s", bodyB)
				}
				if strings.Contains(bodyB, sentinel) {
					t.Fatalf("Account B must never inject Gemini bypass sentinel for Claude models: %s", bodyB)
				}
			},
		},
	}

	for _, fam := range families {
		for _, streamMode := range []bool{false, true} {
			modeName := "non_stream"
			if streamMode {
				modeName = "stream"
			}
			t.Run(fam.name+"_"+modeName, func(t *testing.T) {
				cache.ClearAntigravityCredentialSignatures()
				t.Cleanup(cache.ClearAntigravityCredentialSignatures)

				var aFail429 atomic.Bool
				var aCalls, bCalls atomic.Int32
				srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					aCalls.Add(1)
					if aFail429.Load() {
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(http.StatusTooManyRequests)
						_, _ = w.Write([]byte(quotaBody))
						return
					}
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = w.Write([]byte(`data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"turn 1 ok"}]},"finishReason":"STOP"}]}}` + "\n\n"))
				}))
				defer srvA.Close()

				var muB sync.Mutex
				var bodiesB [][]byte
				srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					bCalls.Add(1)
					body, errRead := io.ReadAll(r.Body)
					if errRead != nil {
						t.Errorf("read body B: %v", errRead)
						return
					}
					muB.Lock()
					bodiesB = append(bodiesB, body)
					muB.Unlock()
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = w.Write([]byte(`data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"failover ok"}]},"finishReason":"STOP"}]}}` + "\n\n"))
				}))
				defer srvB.Close()

				cfg := &config.Config{
					RequestRetry:     3,
					MaxRetryInterval: 30,
				}
				selector := cliproxyauth.NewSessionAffinitySelector(&cliproxyauth.FillFirstSelector{})
				t.Cleanup(selector.Stop)
				mgr := cliproxyauth.NewManager(nil, selector, nil)
				mgr.SetRetryConfig(3, 30*time.Second, 0)
				mgr.SetConfig(cfg)
				mgr.RegisterExecutor(NewAntigravityExecutor(cfg))

				idSuffix := fam.name + "-" + modeName
				authA := newRegisteredAntigravityAuth(srvA.URL, "auth-8943-a-"+idSuffix, "proj-8943-a", "rt-8943-a")
				authB := newRegisteredAntigravityAuth(srvB.URL, "auth-8943-b-"+idSuffix, "proj-8943-b", "rt-8943-b")
				registeredA, errRegA := mgr.Register(t.Context(), authA)
				if errRegA != nil {
					t.Fatalf("register authA: %v", errRegA)
				}
				if _, errRegB := mgr.Register(t.Context(), authB); errRegB != nil {
					t.Fatalf("register authB: %v", errRegB)
				}
				registerAntigravityTestModels(t, authA.ID, fam.model)
				registerAntigravityTestModels(t, authB.ID, fam.model)
				cache.RecordAntigravityCredentialSignatureContext(t.Context(), antigravitySignatureOwnershipScope(registeredA), sigA)

				// Turn 1 establishes LCP session binding on Account A.
				callerScope := "caller-8943-" + idSuffix
				turn1Payload := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"turn 1 alpha"}]}]}}`)
				if _, err1 := mgr.Execute(t.Context(), []string{"antigravity"}, cliproxyexecutor.Request{
					Model:   fam.model,
					Payload: turn1Payload,
				}, cliproxyexecutor.Options{
					SourceFormat:    sdktranslator.FormatAntigravity,
					ResponseFormat:  sdktranslator.FormatAntigravity,
					OriginalRequest: turn1Payload,
					Metadata:        map[string]any{cliproxyexecutor.CallerScopeMetadataKey: callerScope},
				}); err1 != nil {
					t.Fatalf("Turn 1 Execute() error = %v", err1)
				}
				if aCalls.Load() != 1 || bCalls.Load() != 0 {
					t.Fatalf("after Turn 1: aCalls=%d bCalls=%d, want 1 and 0", aCalls.Load(), bCalls.Load())
				}

				// Account A now hits 429 QUOTA_EXHAUSTED with a 2h26m5s retry delay on Turn 2.
				aFail429.Store(true)

				req2 := cliproxyexecutor.Request{
					Model:   fam.model,
					Payload: fam.turn2Payload,
				}
				opts2 := cliproxyexecutor.Options{
					SourceFormat:    sdktranslator.FormatAntigravity,
					ResponseFormat:  sdktranslator.FormatAntigravity,
					Stream:          streamMode,
					OriginalRequest: fam.turn2Payload,
					Metadata:        map[string]any{cliproxyexecutor.CallerScopeMetadataKey: callerScope},
				}
				var err2 error
				if !streamMode {
					_, err2 = mgr.Execute(t.Context(), []string{"antigravity"}, req2, opts2)
				} else {
					res, errStream := mgr.ExecuteStream(t.Context(), []string{"antigravity"}, req2, opts2)
					if errStream != nil {
						err2 = errStream
					} else {
						for chunk := range res.Chunks {
							if chunk.Err != nil {
								err2 = chunk.Err
							}
						}
					}
				}
				if err2 != nil {
					t.Fatalf("Turn 2 error = %v, want mid-request failover success on Account B", err2)
				}
				if aCalls.Load() != 2 || bCalls.Load() != 1 {
					t.Fatalf("after Turn 2: aCalls=%d bCalls=%d, want 2 and 1", aCalls.Load(), bCalls.Load())
				}

				muB.Lock()
				defer muB.Unlock()
				if len(bodiesB) != 1 {
					t.Fatalf("Account B recorded %d bodies, want 1", len(bodiesB))
				}
				fam.verifyBodyB(t, string(bodiesB[0]))
			})
		}
	}
}

type issue8943RoundTripperProvider struct {
	rt http.RoundTripper
}

func (p issue8943RoundTripperProvider) RoundTripperFor(*cliproxyauth.Auth) http.RoundTripper {
	return p.rt
}

func TestIssue8943_FullConfigWeightedRoundRobinForkAliasAndAICodeWireProof(t *testing.T) {
	sigA := signaturetest.AntigravityCAQSWithChannel(33)
	const sentinel = "skip_thought_signature_validator"
	const aliasModel = "gemini-4-neon"
	const targetModel = "gemini-4-neon-xhigh"
	const quotaBody = `{"error":{"code":429,"message":"Individual quota reached. Please upgrade your subscription to increase your limits. Resets in 2h26m5s.","status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"QUOTA_EXHAUSTED","domain":"cloudcode-pa.googleapis.com"},{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"8765s"}]}}`

	t.Run("weighted_round_robin_fork_alias_gemini_native_v1internal_wire_proof", func(t *testing.T) {
		cache.ClearAntigravityCredentialSignatures()
		t.Cleanup(cache.ClearAntigravityCredentialSignatures)

		var mu sync.Mutex
		var failAuthID string
		var turnOrder []string
		bodiesByAuth := make(map[string][][]byte)

		makeServer := func(authID string) *httptest.Server {
			return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, errRead := io.ReadAll(r.Body)
				if errRead != nil {
					t.Errorf("read body for %s: %v", authID, errRead)
					return
				}
				mu.Lock()
				turnOrder = append(turnOrder, authID)
				bodiesByAuth[authID] = append(bodiesByAuth[authID], body)
				shouldFail := failAuthID == authID
				mu.Unlock()

				if shouldFail {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusTooManyRequests)
					_, _ = w.Write([]byte(quotaBody))
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write([]byte(`data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}]}}` + "\n\n"))
			}))
		}

		idA := "auth-8943-wrr-a"
		idB := "auth-8943-wrr-b"
		srvA := makeServer(idA)
		defer srvA.Close()
		srvB := makeServer(idB)
		defer srvB.Close()

		cfg := &config.Config{
			RequestRetry:     3,
			MaxRetryInterval: 30,
		}
		selector := cliproxyauth.NewSessionAffinitySelector(&cliproxyauth.WeightedRoundRobinSelector{})
		t.Cleanup(selector.Stop)
		mgr := cliproxyauth.NewManager(nil, selector, nil)
		mgr.SetRetryConfig(3, 30*time.Second, 0)
		mgr.SetConfig(cfg)
		mgr.SetOAuthModelAlias(map[string][]config.OAuthModelAlias{
			"antigravity": {{Name: targetModel, Alias: aliasModel, Fork: true}},
		})
		mgr.RegisterExecutor(NewAntigravityExecutor(cfg))

		authA := newRegisteredAntigravityAuth(srvA.URL, idA, "proj-8943-wrr-a", "rt-8943-wrr-a")
		authB := newRegisteredAntigravityAuth(srvB.URL, idB, "proj-8943-wrr-b", "rt-8943-wrr-b")
		regA, errRegA := mgr.Register(t.Context(), authA)
		if errRegA != nil {
			t.Fatalf("register authA: %v", errRegA)
		}
		regB, errRegB := mgr.Register(t.Context(), authB)
		if errRegB != nil {
			t.Fatalf("register authB: %v", errRegB)
		}
		registerAntigravityTestModels(t, authA.ID, targetModel, aliasModel)
		registerAntigravityTestModels(t, authB.ID, targetModel, aliasModel)

		// Turn 1 (Gemini-native input) establishes LCP binding on one credential.
		// Under WeightedRoundRobinSelector with equal weights, an unbound Turn 2 would
		// rotate to the other credential; hitting Turn 1's credential first on Turn 2
		// independently proves the LCP binding hit.
		callerScope := "caller-8943-wrr-fork"
		turn1Gemini := []byte(`{"contents":[{"role":"user","parts":[{"text":"turn 1 wrr alpha"}]}]}`)
		if _, err1 := mgr.Execute(t.Context(), []string{"antigravity"}, cliproxyexecutor.Request{
			Model:   aliasModel,
			Payload: turn1Gemini,
		}, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatGemini,
			ResponseFormat:  sdktranslator.FormatGemini,
			OriginalRequest: turn1Gemini,
			Metadata:        map[string]any{cliproxyexecutor.CallerScopeMetadataKey: callerScope},
		}); err1 != nil {
			t.Fatalf("Turn 1 Execute() error = %v", err1)
		}

		mu.Lock()
		if len(turnOrder) != 1 {
			mu.Unlock()
			t.Fatalf("Turn 1 calls = %v, want 1", turnOrder)
		}
		boundID := turnOrder[0]
		siblingID := idB
		boundAuth := regA
		if boundID == idB {
			siblingID = idA
			boundAuth = regB
		}
		turnOrder = nil
		failAuthID = boundID
		mu.Unlock()

		cache.RecordAntigravityCredentialSignatureContext(t.Context(), antigravitySignatureOwnershipScope(boundAuth), sigA)

		// Turn 2 (Gemini-native streaming) carries boundAuth's thoughtSignature.
		turn2Gemini := []byte(`{"contents":[
			{"role":"user","parts":[{"text":"turn 1 wrr alpha"}]},
			{"role":"model","parts":[
				{"text":"gemini thought","thought":true,"thoughtSignature":"` + sigA + `"},
				{"functionCall":{"name":"read_file","args":{"path":"README.md"}},"thoughtSignature":"` + sigA + `"}
			]},
			{"role":"user","parts":[{"functionResponse":{"name":"read_file","response":{"content":"ok"}}}]}
		]}`)
		res, errStream := mgr.ExecuteStream(t.Context(), []string{"antigravity"}, cliproxyexecutor.Request{
			Model:   aliasModel,
			Payload: turn2Gemini,
		}, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatGemini,
			ResponseFormat:  sdktranslator.FormatGemini,
			Stream:          true,
			OriginalRequest: turn2Gemini,
			Metadata:        map[string]any{cliproxyexecutor.CallerScopeMetadataKey: callerScope},
		})
		if errStream != nil {
			t.Fatalf("Turn 2 ExecuteStream() error = %v, want failover success", errStream)
		}
		for chunk := range res.Chunks {
			if chunk.Err != nil {
				t.Fatalf("Turn 2 stream chunk error = %v", chunk.Err)
			}
		}

		mu.Lock()
		defer mu.Unlock()
		if len(turnOrder) != 2 || turnOrder[0] != boundID || turnOrder[1] != siblingID {
			t.Fatalf("Turn 2 order = %v, want [%s, %s] (must hit bound auth first, then fail over to sibling)", turnOrder, boundID, siblingID)
		}
		siblingBodies := bodiesByAuth[siblingID]
		if len(siblingBodies) != 1 {
			t.Fatalf("sibling %s recorded %d bodies, want 1", siblingID, len(siblingBodies))
		}
		wireB := string(siblingBodies[0])
		if strings.Contains(wireB, sigA) {
			t.Fatalf("sibling %s v1internal wire body leaked foreign signature %q: %s", siblingID, sigA, wireB)
		}
		if !strings.Contains(wireB, sentinel) {
			t.Fatalf("sibling %s v1internal wire body missing Gemini bypass sentinel %q: %s", siblingID, sentinel, wireB)
		}
	})

	t.Run("aicode_transport_scrubs_contents_signature_and_blocks_raw_aicode_signature", func(t *testing.T) {
		resetAntigravityAICodeCaches()
		t.Cleanup(resetAntigravityAICodeCaches)
		cache.ClearAntigravityCredentialSignatures()
		t.Cleanup(cache.ClearAntigravityCredentialSignatures)
		t.Setenv("USE_AICODE", "")

		var mu sync.Mutex
		var aicodeBodiesB [][]byte
		var aCalls, bCalls atomic.Int32

		rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			body, errRead := io.ReadAll(req.Body)
			if errRead != nil {
				return nil, errRead
			}
			switch req.URL.String() {
			case "https://oauth2.googleapis.com/token":
				bodyStr := string(body)
				tok := "aicode-tok-a"
				if strings.Contains(bodyStr, "rt-aicode-8943-b") {
					tok = "aicode-tok-b"
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"access_token":"` + tok + `","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
				}, nil
			case "https://aicode.googleapis.com/v1alpha:streamGenerateContent?alt=sse":
				authHdr := req.Header.Get("Authorization")
				if strings.Contains(authHdr, "aicode-tok-a") {
					aCalls.Add(1)
					return &http.Response{
						StatusCode: http.StatusTooManyRequests,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(quotaBody)),
					}, nil
				}
				bCalls.Add(1)
				mu.Lock()
				aicodeBodiesB = append(aicodeBodiesB, body)
				mu.Unlock()
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
					Body:       io.NopCloser(strings.NewReader(`data: {"candidates":[{"content":{"role":"model","parts":[{"text":"aicode failover ok"}]},"finishReason":"STOP"}]}` + "\n\n")),
				}, nil
			default:
				return nil, fmt.Errorf("unexpected URL: %s", req.URL.String())
			}
		})

		cfg := &config.Config{
			RequestRetry:     3,
			MaxRetryInterval: 30,
			Antigravity: config.AntigravityConfig{
				AICodeEndpointMode: config.AntigravityAICodeEndpointModeV1Alpha,
			},
		}
		exec := NewAntigravityExecutor(cfg)
		mgr := cliproxyauth.NewManager(nil, &cliproxyauth.FillFirstSelector{}, nil)
		mgr.SetRetryConfig(3, 30*time.Second, 0)
		mgr.SetConfig(cfg)
		mgr.SetRoundTripperProvider(issue8943RoundTripperProvider{rt: rt})
		mgr.RegisterExecutor(exec)

		makeAICodeAuth := func(id, rtToken string) *cliproxyauth.Auth {
			return &cliproxyauth.Auth{
				ID:                id,
				Provider:          "antigravity",
				Status:            cliproxyauth.StatusActive,
				RegistrationEpoch: 1,
				Metadata: map[string]any{
					"access_token":  "broad-" + id,
					"refresh_token": rtToken,
					"project_id":    "proj-" + id,
					"paid_tier":     "g1-pro-tier",
					"expired":       time.Now().Add(time.Hour).Format(time.RFC3339),
				},
			}
		}
		regA, errA := mgr.Register(t.Context(), makeAICodeAuth("auth-aicode-8943-a", "rt-aicode-8943-a"))
		if errA != nil {
			t.Fatalf("register aicode authA: %v", errA)
		}
		if _, errB := mgr.Register(t.Context(), makeAICodeAuth("auth-aicode-8943-b", "rt-aicode-8943-b")); errB != nil {
			t.Fatalf("register aicode authB: %v", errB)
		}
		registerAntigravityTestModels(t, regA.ID, targetModel)
		registerAntigravityTestModels(t, "auth-aicode-8943-b", targetModel)
		cache.RecordAntigravityCredentialSignatureContext(t.Context(), antigravitySignatureOwnershipScope(regA), sigA)

		// 1. Standard contents thoughtSignature fails over over AICode and scrubs sigA from the actual wire body.
		contentsSigned := []byte(`{"request":{"contents":[
			{"role":"user","parts":[{"text":"turn 1"}]},
			{"role":"model","parts":[{"functionCall":{"name":"ls","args":{}},"thoughtSignature":"` + sigA + `"}]},
			{"role":"user","parts":[{"functionResponse":{"name":"ls","response":{"ok":true}}}]}
		]}}`)
		res, errStream := mgr.ExecuteStream(t.Context(), []string{"antigravity"}, cliproxyexecutor.Request{
			Model:   targetModel,
			Payload: contentsSigned,
		}, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatAntigravity,
			ResponseFormat:  sdktranslator.FormatAntigravity,
			Stream:          true,
			OriginalRequest: contentsSigned,
		})
		if errStream != nil {
			t.Fatalf("AICode contents thoughtSignature ExecuteStream() error = %v", errStream)
		}
		for chunk := range res.Chunks {
			if chunk.Err != nil {
				t.Fatalf("AICode stream chunk error = %v", chunk.Err)
			}
		}
		if aCalls.Load() != 1 || bCalls.Load() != 1 {
			t.Fatalf("AICode calls = (A=%d B=%d), want (1, 1)", aCalls.Load(), bCalls.Load())
		}
		mu.Lock()
		if len(aicodeBodiesB) != 1 {
			mu.Unlock()
			t.Fatalf("AICode B recorded %d bodies, want 1", len(aicodeBodiesB))
		}
		wireAICodeB := string(aicodeBodiesB[0])
		mu.Unlock()
		if strings.Contains(wireAICodeB, sigA) {
			t.Fatalf("AICode wire body on Account B leaked foreign signature %q: %s", sigA, wireAICodeB)
		}
		if !strings.Contains(wireAICodeB, sentinel) {
			t.Fatalf("AICode wire body on Account B missing Gemini bypass sentinel %q: %s", sentinel, wireAICodeB)
		}

		// 2. Unscrubbed raw aicode.thoughtSignature remains bound and must NEVER fail over onto Account B.
		// Reset Account A's cooldown so A runs Attempt 1 again on a fresh manager.
		aCalls2 := atomic.Int32{}
		bCalls2 := atomic.Int32{}
		rt2 := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			body, errRead := io.ReadAll(req.Body)
			if errRead != nil {
				return nil, errRead
			}
			switch req.URL.String() {
			case "https://oauth2.googleapis.com/token":
				tok := "aicode-tok-2a"
				if strings.Contains(string(body), "rt-aicode-8943-2b") {
					tok = "aicode-tok-2b"
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"access_token":"` + tok + `","expires_in":3600,"scope":"https://www.googleapis.com/auth/aicode"}`)),
				}, nil
			case "https://aicode.googleapis.com/v1alpha:streamGenerateContent?alt=sse":
				if strings.Contains(req.Header.Get("Authorization"), "aicode-tok-2a") {
					aCalls2.Add(1)
					return &http.Response{
						StatusCode: http.StatusTooManyRequests,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(quotaBody)),
					}, nil
				}
				bCalls2.Add(1)
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
					Body:       io.NopCloser(strings.NewReader(`data: {"candidates":[{"content":{"role":"model","parts":[{"text":"should not happen"}]},"finishReason":"STOP"}]}` + "\n\n")),
				}, nil
			default:
				return nil, fmt.Errorf("unexpected URL: %s", req.URL.String())
			}
		})
		mgr2 := cliproxyauth.NewManager(nil, &cliproxyauth.FillFirstSelector{}, nil)
		mgr2.SetRetryConfig(3, 30*time.Second, 0)
		mgr2.SetConfig(cfg)
		mgr2.SetRoundTripperProvider(issue8943RoundTripperProvider{rt: rt2})
		mgr2.RegisterExecutor(NewAntigravityExecutor(cfg))
		if _, errReg := mgr2.Register(t.Context(), makeAICodeAuth("auth-aicode-8943-2a", "rt-aicode-8943-2a")); errReg != nil {
			t.Fatalf("register 2a: %v", errReg)
		}
		if _, errReg := mgr2.Register(t.Context(), makeAICodeAuth("auth-aicode-8943-2b", "rt-aicode-8943-2b")); errReg != nil {
			t.Fatalf("register 2b: %v", errReg)
		}
		registerAntigravityTestModels(t, "auth-aicode-8943-2a", targetModel)
		registerAntigravityTestModels(t, "auth-aicode-8943-2b", targetModel)

		rawAICodeSig := []byte(`{"aicode":{"experience":"antigravity","thoughtSignature":"` + sigA + `"},"request":{"contents":[{"role":"user","parts":[{"text":"turn 1"}]}]}}`)
		_, errBound := mgr2.ExecuteStream(t.Context(), []string{"antigravity"}, cliproxyexecutor.Request{
			Model:   targetModel,
			Payload: rawAICodeSig,
		}, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatAntigravity,
			ResponseFormat:  sdktranslator.FormatAntigravity,
			Stream:          true,
			OriginalRequest: rawAICodeSig,
		})
		var sc interface{ StatusCode() int }
		if !errors.As(errBound, &sc) || sc.StatusCode() != http.StatusTooManyRequests {
			t.Fatalf("raw aicode.thoughtSignature error = %v, want HTTP 429", errBound)
		}
		if aCalls2.Load() != 1 || bCalls2.Load() != 0 {
			t.Fatalf("raw aicode.thoughtSignature calls = (A=%d B=%d), want (1, 0)", aCalls2.Load(), bCalls2.Load())
		}
	})
}

func TestIssue8943_SignedCreditsFallbackExcludesPreBusinessTokenFailureAndUnselectedSibling(t *testing.T) {
	const model = "claude-sonnet-5-5-high"
	sigA := signaturetest.AntigravityCAQSWithChannel(29)
	quotaBody := `{"error":{"code":429,"message":"Individual quota reached. Resets in 2h26m5s.","status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"QUOTA_EXHAUSTED","domain":"cloudcode-pa.googleapis.com","metadata":{"quotaResetDelay":"2h26m5s"}}]}}`
	creditsExhaustedBody := `{"error":{"code":429,"message":"Insufficient credits","status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"INSUFFICIENT_G1_CREDITS_BALANCE","domain":"cloudcode-pa.googleapis.com"}]}}`
	successSSE := `data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"credits-ok-on-a"}]},"finishReason":"STOP"}]}}` + "\n\n"

	for _, tc := range []struct {
		name               string
		failCreditsOnAuthA bool
	}{
		{name: "credits_succeeds_only_on_executed_account", failCreditsOnAuthA: false},
		// Even when Account A's paid credits call also fails (forcing the credits loop to
		// iterate through every remaining candidate) AND Accounts B/C sort alphabetically
		// ahead of Account A, neither B nor C may ever receive a paid credits attempt.
		{name: "credits_exhaustion_on_executed_account_never_spills_to_b_or_c", failCreditsOnAuthA: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var (
				mu             sync.Mutex
				businessTokens []string
				creditsTokens  []string
				oauthRefreshB  atomic.Int32
			)
			rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				body, errRead := io.ReadAll(req.Body)
				if errRead != nil {
					return nil, errRead
				}
				if req.URL.String() == "https://oauth2.googleapis.com/token" {
					// Account B fails during pre-business token acquisition with a 429 body that
					// matches QUOTA_EXHAUSTED before ever reaching the business upstream endpoint.
					if strings.Contains(string(body), "rt-f4-b-"+tc.name) {
						oauthRefreshB.Add(1)
						return &http.Response{
							StatusCode: http.StatusTooManyRequests,
							Header:     http.Header{"Content-Type": []string{"application/json"}},
							Body:       io.NopCloser(strings.NewReader(quotaBody)),
						}, nil
					}
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"access_token":"refreshed-tok","expires_in":3600}`)),
					}, nil
				}
				authHeader := req.Header.Get("Authorization")
				isCredits := strings.Contains(string(body), "enabledCreditTypes")
				mu.Lock()
				if isCredits {
					creditsTokens = append(creditsTokens, authHeader)
				} else {
					businessTokens = append(businessTokens, authHeader)
				}
				mu.Unlock()
				if isCredits {
					if strings.Contains(authHeader, "tok-f4-a") {
						if tc.failCreditsOnAuthA {
							return &http.Response{
								StatusCode: http.StatusTooManyRequests,
								Header:     http.Header{"Content-Type": []string{"application/json"}},
								Body:       io.NopCloser(strings.NewReader(creditsExhaustedBody)),
							}, nil
						}
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
							Body:       io.NopCloser(strings.NewReader(successSSE)),
						}, nil
					}
					return nil, fmt.Errorf("unexpected paid credits attempt for %s", authHeader)
				}
				if strings.Contains(authHeader, "tok-f4-a") {
					return &http.Response{
						StatusCode: http.StatusTooManyRequests,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(quotaBody)),
					}, nil
				}
				return nil, fmt.Errorf("unexpected non-credits business attempt for %s", authHeader)
			})

			cfg := &config.Config{
				RequestRetry:        3,
				MaxRetryInterval:    30,
				MaxRetryCredentials: 0,
				QuotaExceeded:       config.QuotaExceeded{AntigravityCredits: true},
			}
			mgr := cliproxyauth.NewManager(nil, &cliproxyauth.FillFirstSelector{}, nil)
			mgr.SetRetryConfig(3, 30*time.Second, 0)
			mgr.SetConfig(cfg)
			mgr.SetRoundTripperProvider(issue8943RoundTripperProvider{rt: rt})
			mgr.RegisterExecutor(NewAntigravityExecutor(cfg))

			futureExp := time.Now().Add(time.Hour).Format(time.RFC3339)
			// Expiring within the proactive refresh skew window: selectable by the scheduler,
			// yet forces AntigravityExecutor.ensureAccessToken to refresh before business send.
			soonExp := time.Now().Add(2 * time.Minute).Format(time.RFC3339)
			makeAuth := func(id, tok, rtTok, exp, priority string) *cliproxyauth.Auth {
				return &cliproxyauth.Auth{
					ID:         id,
					Provider:   "antigravity",
					Status:     cliproxyauth.StatusActive,
					Attributes: map[string]string{"priority": priority},
					Metadata: map[string]any{
						"access_token":  tok,
						"refresh_token": rtTok,
						"expired":       exp,
						"project_id":    "proj-" + id,
						"email":         id + "@example.com",
					},
				}
			}
			// Deliberately name B ("ag-f4-a-tokenfail") and C ("ag-f4-b-unselected") so they
			// sort alphabetically BEFORE A ("ag-f4-z-executed") in credits candidate ordering.
			idA := "ag-f4-z-executed-" + tc.name
			idB := "ag-f4-a-tokenfail-" + tc.name
			idC := "ag-f4-b-unselected-" + tc.name
			authA := makeAuth(idA, "tok-f4-a", "rt-f4-a-"+tc.name, futureExp, "30")
			authB := makeAuth(idB, "tok-f4-b-expired", "rt-f4-b-"+tc.name, soonExp, "20")
			authC := makeAuth(idC, "tok-f4-c", "rt-f4-c-"+tc.name, futureExp, "10")
			// Put Account C in quota cooldown so it is never selected during ordinary failover,
			// yet would be eligible for credits fallback if signed-request isolation regressed.
			authC.ModelStates = map[string]*cliproxyauth.ModelState{
				model: {
					Status:         cliproxyauth.StatusActive,
					Unavailable:    true,
					NextRetryAfter: time.Now().Add(10 * time.Minute),
					Quota: cliproxyauth.QuotaState{
						Exceeded:      true,
						NextRecoverAt: time.Now().Add(10 * time.Minute),
					},
				},
			}
			for _, spec := range []struct {
				auth   *cliproxyauth.Auth
				amount float64
			}{
				{authA, 100},
				{authB, 500},
				{authC, 500},
			} {
				registered, errReg := mgr.Register(t.Context(), spec.auth)
				if errReg != nil {
					t.Fatalf("register %s: %v", spec.auth.ID, errReg)
				}
				registerAntigravityTestModels(t, spec.auth.ID, model)
				cliproxyauth.SetAntigravityCreditsHintForAuth(registered, cliproxyauth.AntigravityCreditsHint{
					Known:           true,
					Available:       true,
					CreditAmount:    spec.amount,
					MinCreditAmount: 1,
					UpdatedAt:       time.Now(),
				})
				id := spec.auth.ID
				t.Cleanup(func() {
					cliproxyauth.EvictAntigravityCreditsHint(id)
				})
				if id == idA {
					cache.RecordAntigravityCredentialSignatureContext(t.Context(), antigravitySignatureOwnershipScope(registered), sigA)
				}
			}

			signedPayload := []byte(`{"request":{"contents":[{"role":"model","parts":[{"thought":true,"text":"thinking","thoughtSignature":"` + sigA + `"},{"text":"prior answer"}]},{"role":"user","parts":[{"text":"continue"}]}]}}`)
			resp, errExec := mgr.Execute(t.Context(), []string{"antigravity"}, cliproxyexecutor.Request{
				Model:   model,
				Payload: signedPayload,
			}, cliproxyexecutor.Options{
				SourceFormat:    sdktranslator.FormatAntigravity,
				ResponseFormat:  sdktranslator.FormatAntigravity,
				OriginalRequest: signedPayload,
			})
			if tc.failCreditsOnAuthA {
				var sc interface{ StatusCode() int }
				if !errors.As(errExec, &sc) || sc.StatusCode() != http.StatusTooManyRequests {
					t.Fatalf("Execute() error = %v, want HTTP 429 after Account A credits exhaustion", errExec)
				}
			} else {
				if errExec != nil {
					t.Fatalf("Execute() error = %v, want credits fallback success on Account A", errExec)
				}
				if !strings.Contains(string(resp.Payload), "credits-ok-on-a") {
					t.Fatalf("Execute() payload = %s, want credits-ok-on-a", string(resp.Payload))
				}
			}
			// Exactly 1 OAuth refresh for Account B (during the ordinary failover loop):
			// if Account B had been admitted into the credits candidate list, the unlimited
			// credits loop would have attempted B a second time (oauthRefreshB >= 2).
			if got := oauthRefreshB.Load(); got != 1 {
				t.Fatalf("oauthRefreshB = %d, want exactly 1 (Account B must not be retried during paid credits fallback)", got)
			}
			mu.Lock()
			defer mu.Unlock()
			if len(businessTokens) != 1 || businessTokens[0] != "Bearer tok-f4-a" {
				t.Fatalf("businessTokens = %v, want [Bearer tok-f4-a] (B failed before business send, C was unselected)", businessTokens)
			}
			if len(creditsTokens) != 1 || creditsTokens[0] != "Bearer tok-f4-a" {
				t.Fatalf("creditsTokens = %v, want [Bearer tok-f4-a] (neither B nor C may receive paid credits fallback)", creditsTokens)
			}
		})
	}
}
