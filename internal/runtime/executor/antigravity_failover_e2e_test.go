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
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executionregistry"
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

		// Turn 2: force Account A to fail with 429 -> Manager fails over to Account B.
		// Account B must NOT see sigA and records sigB from its response.
		failA.Store(true)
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

func TestAntigravityManagerForcedFailoverPropagatesToExecuteStreamAndCountTokens(t *testing.T) {
	sigA := issue4959GeminiThoughtSignature()
	sentinel := internalsignature.GeminiSkipThoughtSignatureValidator

	for _, mode := range []string{"execute", "stream", "count_tokens"} {
		t.Run(mode, func(t *testing.T) {
			cache.ClearAntigravityCredentialSignatures()
			t.Cleanup(cache.ClearAntigravityCredentialSignatures)
			var aCalls atomic.Int32
			srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				aCalls.Add(1)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(`{"error":{"code":429,"message":"rate limited","status":"RESOURCE_EXHAUSTED"}}`))
			}))
			defer srvA.Close()

			var muB sync.Mutex
			var capturedB []byte
			srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, errRead := io.ReadAll(r.Body)
				if errRead != nil {
					t.Errorf("read body: %v", errRead)
					return
				}
				muB.Lock()
				capturedB = body
				muB.Unlock()
				switch mode {
				case "stream":
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = w.Write([]byte(`data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}]}}` + "\n\n"))
				case "count_tokens":
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"totalTokens": 77}`))
				default:
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}]}}`))
				}
			}))
			defer srvB.Close()

			cfg := &config.Config{RequestRetry: 1}
			mgr := cliproxyauth.NewManager(nil, &cliproxyauth.FillFirstSelector{}, nil)
			mgr.SetConfig(cfg)
			mgr.RegisterExecutor(NewAntigravityExecutor(cfg))

			authA := newRegisteredAntigravityAuth(srvA.URL, "auth-forced-a-"+mode, "proj-forced-a", "rt-forced-a")
			authB := newRegisteredAntigravityAuth(srvB.URL, "auth-forced-b-"+mode, "proj-forced-b", "rt-forced-b")
			if _, errReg := mgr.Register(context.Background(), authA); errReg != nil {
				t.Fatalf("register authA: %v", errReg)
			}
			if _, errReg := mgr.Register(context.Background(), authB); errReg != nil {
				t.Fatalf("register authB: %v", errReg)
			}
			cache.RecordAntigravityCredentialSignatureContext(t.Context(), antigravitySignatureOwnershipScope(authA), sigA)
			registerAntigravityTestModels(t, authA.ID, "gemini-4-carbon-high")
			registerAntigravityTestModels(t, authB.ID, "gemini-4-carbon-high")

			payload := []byte(`{"request":{"sessionId":"sess-forced-` + mode + `","contents":[
				{"role":"user","parts":[{"text":"turn 1"}]},
				{"role":"model","parts":[{"functionCall":{"id":"call-1","name":"read","args":{}},"thoughtSignature":"` + sigA + `"}]},
				{"role":"user","parts":[{"functionResponse":{"id":"call-1","name":"read","response":{"ok":true}}}]}
			]}}`)

			// Deliberately NO hand-set CrossAccountFailoverMetadataKey — Manager must detect
			// that authA was attempted and failed, and propagate failover metadata to authB!
			req := cliproxyexecutor.Request{Model: "gemini-4-carbon-high", Payload: payload}
			opts := cliproxyexecutor.Options{
				SourceFormat:    sdktranslator.FormatAntigravity,
				ResponseFormat:  sdktranslator.FormatAntigravity,
				Stream:          mode == "stream",
				OriginalRequest: payload,
			}

			switch mode {
			case "execute":
				if _, errExec := mgr.Execute(context.Background(), []string{"antigravity"}, req, opts); errExec != nil {
					t.Fatalf("Manager.Execute() error = %v", errExec)
				}
			case "stream":
				streamRes, errStream := mgr.ExecuteStream(context.Background(), []string{"antigravity"}, req, opts)
				if errStream != nil {
					t.Fatalf("Manager.ExecuteStream() error = %v", errStream)
				}
				for chunk := range streamRes.Chunks {
					if chunk.Err != nil {
						t.Fatalf("stream chunk error = %v", chunk.Err)
					}
				}
			case "count_tokens":
				if _, errCount := mgr.ExecuteCount(context.Background(), []string{"antigravity"}, req, opts); errCount != nil {
					t.Fatalf("Manager.ExecuteCount() error = %v", errCount)
				}
			}

			if aCalls.Load() < 1 {
				t.Fatalf("expected Account A to be attempted first, calls = %d", aCalls.Load())
			}
			muB.Lock()
			bodyB := string(capturedB)
			muB.Unlock()
			if bodyB == "" {
				t.Fatal("Account B never received failover request")
			}
			if strings.Contains(bodyB, sigA) {
				t.Fatalf("%s Manager failover leaked Account A signature to Account B: %s", mode, bodyB)
			}
			if got := ojson.Get(bodyB, "request.contents.1.parts.0.thoughtSignature").String(); got != sentinel {
				t.Fatalf("%s Manager failover first functionCall signature = %q, want %q; body=%s", mode, got, sentinel, bodyB)
			}
		})
	}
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

func TestAntigravityHomeLCPThirdRequestScrubsHistoricalForeignSignature(t *testing.T) {
	cache.ClearAntigravityCredentialSignatures()
	t.Cleanup(cache.ClearAntigravityCredentialSignatures)

	sigA := issue4959GeminiThoughtSignature()
	sigB := testValidGeminiTinkSignature(0x75)
	sentinel := internalsignature.GeminiSkipThoughtSignatureValidator

	newServer := func(emitSig string) (*httptest.Server, *sync.Mutex, *[][]byte) {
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
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"response":{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"id":"call-srv","name":"read","args":{}},"thoughtSignature":"` + emitSig + `"}]},"finishReason":"STOP"}]}}`))
		}))
		t.Cleanup(srv.Close)
		return srv, &mu, &bodies
	}

	srvA, _, _ := newServer(sigA)
	srvB, muB, bodiesB := newServer(sigB)

	authA := newRegisteredAntigravityAuth(srvA.URL, "home-e2e-lcp-a", "proj-home-e2e-a", "rt-home-e2e-a")
	authB := newRegisteredAntigravityAuth(srvB.URL, "home-e2e-lcp-b", "proj-home-e2e-b", "rt-home-e2e-b")
	registerAntigravityTestModels(t, authA.ID, "gemini-4-carbon-high")
	registerAntigravityTestModels(t, authB.ID, "gemini-4-carbon-high")

	selector := cliproxyauth.NewSessionAffinitySelectorWithConfig(cliproxyauth.SessionAffinityConfig{
		Fallback: &cliproxyauth.RoundRobinSelector{},
		TTL:      time.Hour,
	})
	defer selector.Stop()

	cfg := &config.Config{Home: config.HomeConfig{Enabled: true}}
	mgr := cliproxyauth.NewManager(nil, selector, nil)
	mgr.SetConfig(cfg)
	mgr.RegisterExecutor(NewAntigravityExecutor(cfg))
	mgr.PublishHomeDispatch(&e2eHomeSequenceDispatcher{
		auths: []*cliproxyauth.Auth{authA, authB, authB},
	}, executionregistry.New(), 1)

	turn1 := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"home lcp turn 1"}]}]}}`)
	turn2 := []byte(`{"request":{"contents":[
		{"role":"user","parts":[{"text":"home lcp turn 1"}]},
		{"role":"model","parts":[{"functionCall":{"id":"call-1","name":"read","args":{}},"thoughtSignature":"` + sigA + `"}]},
		{"role":"user","parts":[{"functionResponse":{"id":"call-1","name":"read","response":{"ok":true}}}]}
	]}}`)
	turn3 := []byte(`{"request":{"contents":[
		{"role":"user","parts":[{"text":"home lcp turn 1"}]},
		{"role":"model","parts":[{"functionCall":{"id":"call-1","name":"read","args":{}},"thoughtSignature":"` + sigA + `"}]},
		{"role":"user","parts":[{"functionResponse":{"id":"call-1","name":"read","response":{"ok":true}}}]},
		{"role":"model","parts":[{"functionCall":{"id":"call-2","name":"write","args":{}},"thoughtSignature":"` + sigB + `"}]},
		{"role":"user","parts":[{"functionResponse":{"id":"call-2","name":"write","response":{"ok":true}}}]}
	]}}`)

	for i, payload := range [][]byte{turn1, turn2, turn3} {
		if _, errExec := mgr.Execute(context.Background(), []string{"antigravity"}, cliproxyexecutor.Request{
			Model:   "gemini-4-carbon-high",
			Payload: payload,
		}, cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatAntigravity,
			ResponseFormat:  sdktranslator.FormatAntigravity,
			OriginalRequest: payload,
			Metadata:        map[string]any{cliproxyexecutor.CallerScopeMetadataKey: "caller-home-e2e-lcp"},
		}); errExec != nil {
			t.Fatalf("Home LCP Turn %d Execute() error = %v", i+1, errExec)
		}
	}

	muB.Lock()
	defer muB.Unlock()
	if len(*bodiesB) != 2 {
		t.Fatalf("Home LCP Account B calls = %d, want 2 (Turn 2 + Turn 3)", len(*bodiesB))
	}
	for idx, raw := range *bodiesB {
		bodyStr := string(raw)
		if strings.Contains(bodyStr, sigA) {
			t.Fatalf("Home LCP Account B Turn %d leaked Account A signature: %s", idx+2, bodyStr)
		}
		if got := ojson.Get(bodyStr, "request.contents.1.parts.0.thoughtSignature").String(); got != sentinel {
			t.Fatalf("Home LCP Account B Turn %d Turn 1 signature = %q, want %q", idx+2, got, sentinel)
		}
	}
	turn3Body := string((*bodiesB)[1])
	if got := ojson.Get(turn3Body, "request.contents.3.parts.0.thoughtSignature").String(); got != sigB {
		t.Fatalf("Home LCP Account B Turn 3 lost its own Turn 2 signature: got %q, want %q", got, sigB)
	}
}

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
