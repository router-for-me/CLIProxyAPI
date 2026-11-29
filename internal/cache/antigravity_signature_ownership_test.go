package cache

import (
	"context"
	"testing"

	internalsignature "github.com/router-for-me/CLIProxyAPI/v8/internal/signature"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/signature/signaturetest"
)

func TestAntigravityCredentialSignatureOwnershipIsolation(t *testing.T) {
	ClearAntigravityCredentialSignatures()
	t.Cleanup(ClearAntigravityCredentialSignatures)

	sigA := signaturetest.AntigravityCAQSWithChannel(18)
	sigB := signaturetest.AntigravityCAQSWithChannel(19)

	RecordAntigravityCredentialSignature("scope-a", sigA)
	RecordAntigravityCredentialSignature("scope-b", sigB)

	if !HasAntigravityCredentialSignature("scope-a", sigA) {
		t.Fatal("expected scope-a to own sigA")
	}
	if HasAntigravityCredentialSignature("scope-b", sigA) {
		t.Fatal("scope-b must not own sigA")
	}
	if !HasAntigravityCredentialSignature("scope-b", sigB) {
		t.Fatal("expected scope-b to own sigB")
	}
	if HasAntigravityCredentialSignature("scope-a", sigB) {
		t.Fatal("scope-a must not own sigB")
	}

	// Bypass sentinels and empty values must never be recorded as owned signatures.
	RecordAntigravityCredentialSignature("scope-a", internalsignature.GeminiSkipThoughtSignatureValidator)
	RecordAntigravityCredentialSignature("scope-a", internalsignature.GeminiContextEngineeringBypass)
	if HasAntigravityCredentialSignature("scope-a", internalsignature.GeminiSkipThoughtSignatureValidator) {
		t.Fatal("bypass sentinel must not be recorded as credential-owned signature")
	}
	if HasAntigravityCredentialSignature("scope-a", internalsignature.GeminiContextEngineeringBypass) {
		t.Fatal("context engineering bypass sentinel must not be recorded as credential-owned signature")
	}

	ctx := context.Background()
	if IsForeignAntigravityThoughtSignature(ctx, sigA, "scope-a") {
		t.Fatal("sigA must not be reported foreign for its owner scope-a")
	}
	if !IsForeignAntigravityThoughtSignature(ctx, sigA, "scope-b") {
		t.Fatal("sigA must be reported foreign for distinct scope-b")
	}
	if !IsForeignAntigravityThoughtSignature(WithSignatureCacheScope(ctx, "scope-b"), sigA, "") {
		t.Fatal("sigA must be reported foreign when currentScope resolves from ctx")
	}
	if IsForeignAntigravityThoughtSignature(ctx, sigA, "") {
		t.Fatal("empty currentScope without ctx scope must not report foreign")
	}
	unknownSig := signaturetest.AntigravityCAQSWithChannel(20)
	if IsForeignAntigravityThoughtSignature(ctx, unknownSig, "scope-b") {
		t.Fatal("unrecorded signature must not be reported foreign")
	}
	if IsForeignAntigravityThoughtSignature(ctx, internalsignature.GeminiSkipThoughtSignatureValidator, "scope-b") {
		t.Fatal("bypass sentinel must not be reported foreign")
	}
	// If a signature is legitimately observed under both scope-a and scope-b, neither is foreign, while scope-c is.
	RecordAntigravityCredentialSignature("scope-b", sigA)
	if IsForeignAntigravityThoughtSignature(ctx, sigA, "scope-a") || IsForeignAntigravityThoughtSignature(ctx, sigA, "scope-b") {
		t.Fatal("signature owned by both scope-a and scope-b must not be foreign for either")
	}
	if !IsForeignAntigravityThoughtSignature(ctx, sigA, "scope-c") {
		t.Fatal("signature owned by scope-a/scope-b must be foreign for scope-c")
	}
}
