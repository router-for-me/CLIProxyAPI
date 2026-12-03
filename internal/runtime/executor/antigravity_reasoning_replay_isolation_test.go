package executor

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	internalcache "github.com/router-for-me/CLIProxyAPI/v8/internal/cache"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func testAntigravityScopedReplayKey(auth *cliproxyauth.Auth, baseKey string) string {
	sigScope := antigravitySignatureCacheScope(auth)
	if sigScope == "" {
		return baseKey
	}
	sum := sha256.Sum256([]byte(sigScope))
	return "auth:" + hex.EncodeToString(sum[:]) + ":" + baseKey
}

func TestAntigravityReasoningReplayIsolatedAcrossAccounts(t *testing.T) {
	const (
		model       = "gemini-4-carbon-high"
		callerScope = "caller-shared-api-key"
	)
	sigA := issue4959GeminiThoughtSignature()

	opts := cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FormatOpenAI,
		Metadata: map[string]any{
			cliproxyexecutor.CallerScopeMetadataKey: callerScope,
		},
	}

	ctxA := internalcache.WithSignatureCacheScope(context.Background(), "auth-a\x00grant-a\x00project-111")
	ctxB := internalcache.WithSignatureCacheScope(context.Background(), "auth-b\x00grant-b\x00project-222")

	turn1Payload := []byte(`{"sessionId":"sess-cross-tenant-iso","request":{"contents":[{"role":"user","parts":[{"text":"turn one"}]}]}}`)
	turn2Payload := []byte(`{"sessionId":"sess-cross-tenant-iso","request":{"contents":[{"role":"user","parts":[{"text":"turn one"}]},{"role":"model","parts":[{"text":"answer one"}]},{"role":"user","parts":[{"text":"turn two"}]}]}}`)

	// Verify both request and doc scope builders isolate by credential scope.
	reqScopeA := antigravityReasoningReplayScopeFromRequest(ctxA, model, cliproxyexecutor.Request{}, opts, turn1Payload)
	reqScopeB := antigravityReasoningReplayScopeFromRequest(ctxB, model, cliproxyexecutor.Request{}, opts, turn1Payload)
	if reqScopeA.sessionKey == reqScopeB.sessionKey {
		t.Fatalf("request replay scope collided across accounts: both %q", reqScopeA.sessionKey)
	}
	if !strings.HasPrefix(reqScopeA.sessionKey, "auth:") || !strings.HasPrefix(reqScopeB.sessionKey, "auth:") {
		t.Fatalf("request replay scope missing auth: prefix: A=%q B=%q", reqScopeA.sessionKey, reqScopeB.sessionKey)
	}

	docScopeA := antigravityReasoningReplayScopeFromRequestDoc(ctxA, model, cliproxyexecutor.Request{}, opts, ojson.NewDoc(turn1Payload))
	docScopeB := antigravityReasoningReplayScopeFromRequestDoc(ctxB, model, cliproxyexecutor.Request{}, opts, ojson.NewDoc(turn1Payload))
	if docScopeA.sessionKey != reqScopeA.sessionKey || docScopeB.sessionKey != reqScopeB.sessionKey {
		t.Fatalf("doc scope mismatch: reqA=%q docA=%q reqB=%q docB=%q", reqScopeA.sessionKey, docScopeA.sessionKey, reqScopeB.sessionKey, docScopeB.sessionKey)
	}

	// Commit Account A's valid Tink signature into the reasoning replay cache.
	turn1DocA := ojson.NewDoc(turn1Payload)
	scopeA, _, errPrep1 := prepareAntigravityGeminiReasoningReplayPayloadDoc(ctxA, model, cliproxyexecutor.Request{}, opts, turn1DocA)
	if errPrep1 != nil {
		t.Fatalf("turn 1 prepare on Account A error = %v", errPrep1)
	}
	accA := newAntigravityReasoningReplayAccumulator(scopeA, turn1DocA.Bytes())
	accA.ObserveSSELine([]byte(`data: {"response":{"candidates":[{"content":{"parts":[{"text":"answer one"}]}}]}}`))
	accA.ObserveSSELine([]byte(`data: {"response":{"candidates":[{"content":{"parts":[{"text":"","thoughtSignature":"` + sigA + `"}]},"finishReason":"STOP"}]}}`))
	accA.Commit(ctxA)

	// Same Account A must hit its own cached signature on Turn 2.
	turn2DocA := ojson.NewDoc(turn2Payload)
	if _, _, errPrepA := prepareAntigravityGeminiReasoningReplayPayloadDoc(ctxA, model, cliproxyexecutor.Request{}, opts, turn2DocA); errPrepA != nil {
		t.Fatalf("turn 2 prepare on Account A error = %v", errPrepA)
	}
	if got := turn2DocA.Get("request.contents.1.parts.0.thoughtSignature").String(); got != sigA {
		t.Fatalf("Account A turn 2 thoughtSignature = %q, want %q", got, sigA)
	}

	// Account B under the exact same API key, sessionId, and model must NOT receive Account A's signature.
	turn2DocB := ojson.NewDoc(turn2Payload)
	if _, _, errPrepB := prepareAntigravityGeminiReasoningReplayPayloadDoc(ctxB, model, cliproxyexecutor.Request{}, opts, turn2DocB); errPrepB != nil {
		t.Fatalf("turn 2 prepare on Account B error = %v", errPrepB)
	}
	if got := turn2DocB.Get("request.contents.1.parts.0.thoughtSignature").String(); got != "" {
		t.Fatalf("Account B leaked Account A thoughtSignature %q; body=%s", got, turn2DocB.String())
	}
}
