package session

import (
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestExtractCanonicalTurnsProtocols(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		format sdktranslator.Format
		body   string
		roles  []string
	}{
		{
			name:   "openai chat",
			format: sdktranslator.FormatOpenAI,
			body:   `{"messages":[{"role":"system","content":"Be helpful"},{"role":"user","content":"hello"},{"role":"assistant","content":"hi"}]}`,
			roles:  []string{"system", "user", "assistant"},
		},
		{
			name:   "claude messages",
			format: sdktranslator.FormatClaude,
			body:   `{"system":[{"type":"text","text":"Be helpful"}],"messages":[{"role":"user","content":[{"type":"text","text":"hello"}]},{"role":"assistant","content":"hi"}]}`,
			roles:  []string{"system", "user", "assistant"},
		},
		{
			name:   "openai responses",
			format: sdktranslator.FormatOpenAIResponse,
			body:   `{"instructions":"Be helpful","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hello"}]},{"type":"message","role":"assistant","content":[{"type":"output_text","text":"hi"}]}]}`,
			roles:  []string{"system", "user", "assistant"},
		},
		{
			name:   "gemini",
			format: sdktranslator.FormatGemini,
			body:   `{"systemInstruction":{"parts":[{"text":"Be helpful"}]},"contents":[{"role":"user","parts":[{"text":"hello"}]},{"role":"model","parts":[{"text":"hi"}]}]}`,
			roles:  []string{"system", "user", "assistant"},
		},
		{
			name:   "interactions",
			format: sdktranslator.FormatInteractions,
			body:   `{"system_instruction":"Be helpful","input":[{"type":"user_input","content":[{"type":"text","text":"hello"}]},{"type":"model_output","content":[{"type":"text","text":"hi"}]}]}`,
			roles:  []string{"system", "user", "assistant"},
		},
	}

	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			turns := ExtractCanonicalTurns(test.format, []byte(test.body))
			if len(turns) != len(test.roles) {
				t.Fatalf("ExtractCanonicalTurns() returned %d turns, want %d: %#v", len(turns), len(test.roles), turns)
			}
			for index, wantRole := range test.roles {
				if turns[index].Role != wantRole {
					t.Fatalf("turn %d role = %q, want %q", index, turns[index].Role, wantRole)
				}
			}
		})
	}
}

func TestExtractCanonicalTurnsBoundsTurnAllocation(t *testing.T) {
	t.Parallel()

	var payload strings.Builder
	payload.WriteString(`{"messages":[`)
	for index := 0; index < maxCanonicalTurns+32; index++ {
		if index > 0 {
			payload.WriteByte(',')
		}
		_, _ = fmt.Fprintf(&payload, `{"role":"user","content":"turn-%d"}`, index)
	}
	payload.WriteString(`]}`)

	turns := ExtractCanonicalTurns(sdktranslator.FormatOpenAI, []byte(payload.String()))
	if len(turns) != maxCanonicalTurns {
		t.Fatalf("ExtractCanonicalTurns() returned %d turns, want %d", len(turns), maxCanonicalTurns)
	}
	if cap(turns) > 2*maxCanonicalTurns {
		t.Fatalf("ExtractCanonicalTurns() capacity = %d, want bounded by %d", cap(turns), 2*maxCanonicalTurns)
	}
}

func TestExtractCanonicalTurnsBoundsPartsPerTurn(t *testing.T) {
	t.Parallel()

	var payload strings.Builder
	payload.WriteString(`{"messages":[{"role":"user","content":[`)
	for index := 0; index < maxCanonicalPartsPerTurn+32; index++ {
		if index > 0 {
			payload.WriteByte(',')
		}
		_, _ = fmt.Fprintf(&payload, `"part-%d"`, index)
	}
	payload.WriteString(`]}]}`)

	turns := ExtractCanonicalTurns(sdktranslator.FormatOpenAI, []byte(payload.String()))
	if len(turns) != 1 {
		t.Fatalf("ExtractCanonicalTurns() returned %d turns, want 1", len(turns))
	}
	parts := turns[0].Parts
	if len(parts) != maxCanonicalPartsPerTurn+1 {
		t.Fatalf("turn has %d parts, want %d bounded parts plus one marker", len(parts), maxCanonicalPartsPerTurn+1)
	}
	marker := parts[len(parts)-1]
	if marker.Value != "<truncated:32 parts>" {
		t.Fatalf("truncation marker = %q, want <truncated:32 parts>", marker.Value)
	}

	// The bounded fingerprint must be deterministic across independent extractions.
	againTurns := ExtractCanonicalTurns(sdktranslator.FormatOpenAI, []byte(payload.String()))
	if len(againTurns) != 1 {
		t.Fatalf("ExtractCanonicalTurns() returned %d turns, want 1", len(againTurns))
	}
	if FastTurnFingerprint(againTurns[0]) != FastTurnFingerprint(turns[0]) {
		t.Fatal("FastTurnFingerprint() is not deterministic for truncated turns")
	}
	// A payload with one fewer part must produce a different fingerprint.
	var small strings.Builder
	small.WriteString(`{"messages":[{"role":"user","content":[`)
	for index := 0; index < maxCanonicalPartsPerTurn+31; index++ {
		if index > 0 {
			small.WriteByte(',')
		}
		_, _ = fmt.Fprintf(&small, `"part-%d"`, index)
	}
	small.WriteString(`]}]}`)
	smallTurns := ExtractCanonicalTurns(sdktranslator.FormatOpenAI, []byte(small.String()))
	if len(smallTurns) != 1 {
		t.Fatalf("ExtractCanonicalTurns() returned %d turns, want 1", len(smallTurns))
	}
	if FastTurnFingerprint(smallTurns[0]) == FastTurnFingerprint(turns[0]) {
		t.Fatal("truncation marker did not distinguish differently-sized part lists")
	}

	// External CanonicalTurn with unbounded Parts must also be safely bounded by normalizeCanonicalTurn / FastTurnFingerprint.
	rawParts := make([]CanonicalPart, 0, maxCanonicalPartsPerTurn+50)
	for index := 0; index < maxCanonicalPartsPerTurn+50; index++ {
		rawParts = append(rawParts, CanonicalPart{Kind: "text", Value: fmt.Sprintf("ext-part-%d", index)})
	}
	unboundedTurn := CanonicalTurn{Role: "user", Parts: rawParts}
	fp := FastTurnFingerprint(unboundedTurn)
	if fp == "" {
		t.Fatal("FastTurnFingerprint returned empty for unbounded turn")
	}
}

func TestExtractCanonicalTurnsGrowthAndCrossProtocolNormalization(t *testing.T) {
	t.Parallel()

	firstOpenAI := []byte(`{"messages":[{"role":"system","content":"Be helpful"},{"role":"user","content":"hello"}]}`)
	grownOpenAI := []byte(`{"messages":[{"role":"system","content":"Be helpful"},{"role":"user","content":"hello"},{"role":"assistant","content":"hi"},{"role":"user","content":"continue"}]}`)
	firstGemini := []byte(`{"systemInstruction":{"parts":[{"text":"Be helpful"}]},"contents":[{"role":"user","parts":[{"text":"hello"}]}]}`)

	openAITurns := ExtractCanonicalTurns(sdktranslator.FormatOpenAI, firstOpenAI)
	grownTurns := ExtractCanonicalTurns(sdktranslator.FormatOpenAI, grownOpenAI)
	geminiTurns := ExtractCanonicalTurns(sdktranslator.FormatGemini, firstGemini)
	if len(openAITurns) != 2 || len(grownTurns) != 4 || len(geminiTurns) != 2 {
		t.Fatalf("unexpected turn counts: openai=%d grown=%d gemini=%d", len(openAITurns), len(grownTurns), len(geminiTurns))
	}
	for index := range openAITurns {
		if FastTurnFingerprint(openAITurns[index]) != FastTurnFingerprint(geminiTurns[index]) {
			t.Fatalf("cross-protocol fingerprint %d differs", index)
		}
		if FastTurnFingerprint(openAITurns[index]) != FastTurnFingerprint(grownTurns[index]) {
			t.Fatalf("conversation growth changed prefix fingerprint %d", index)
		}
	}
}

func TestExtractCanonicalTurnsIgnoresStructuredReasoningParts(t *testing.T) {
	t.Parallel()

	left := []byte(`{"messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"private left","signature":"sig-left"},{"type":"text","text":"visible"}]}]}`)
	right := []byte(`{"messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"private right","signature":"sig-right"},{"type":"text","text":"visible"}]}]}`)
	leftTurns := ExtractCanonicalTurns(sdktranslator.FormatClaude, left)
	rightTurns := ExtractCanonicalTurns(sdktranslator.FormatClaude, right)
	if len(leftTurns) != 1 || len(rightTurns) != 1 {
		t.Fatalf("unexpected turn counts: left=%d right=%d", len(leftTurns), len(rightTurns))
	}
	if len(leftTurns[0].Parts) != 1 || len(rightTurns[0].Parts) != 1 {
		t.Fatalf("structured reasoning was retained: left=%#v right=%#v", leftTurns, rightTurns)
	}
	if FastTurnFingerprint(leftTurns[0]) != FastTurnFingerprint(rightTurns[0]) {
		t.Fatal("structured reasoning changed the canonical fingerprint")
	}
}

func TestFastTurnFingerprintNormalizesVolatileAndReasoningContent(t *testing.T) {
	t.Parallel()

	left := CanonicalTurn{
		Role: "developer",
		Parts: []CanonicalPart{{
			Kind:  "text",
			Value: "run <think>temporary reasoning</think> at 2026-08-24T10:20:30Z for 11111111-1111-4111-8111-111111111111",
		}},
	}
	right := CanonicalTurn{
		Role: "system",
		Parts: []CanonicalPart{{
			Kind:  "text",
			Value: "run at 2027-09-25T11:21:31Z for 22222222-2222-4222-8222-222222222222",
		}},
	}
	if FastTurnFingerprint(left) != FastTurnFingerprint(right) {
		t.Fatal("volatile system values or reasoning tags changed the fingerprint")
	}
}

func TestExtractCanonicalTurnsSortsParallelToolCalls(t *testing.T) {
	t.Parallel()

	left := []byte(`{"messages":[{"role":"assistant","content":[{"type":"tool_call","id":"b","name":"second"},{"type":"tool_call","id":"a","name":"first"}]}]}`)
	right := []byte(`{"messages":[{"role":"assistant","content":[{"type":"tool_call","id":"a","name":"first"},{"type":"tool_call","id":"b","name":"second"}]}]}`)
	leftTurns := ExtractCanonicalTurns(sdktranslator.FormatOpenAI, left)
	rightTurns := ExtractCanonicalTurns(sdktranslator.FormatOpenAI, right)
	if len(leftTurns) != 1 || len(rightTurns) != 1 {
		t.Fatalf("unexpected turn counts: left=%d right=%d", len(leftTurns), len(rightTurns))
	}
	if FastTurnFingerprint(leftTurns[0]) != FastTurnFingerprint(rightTurns[0]) {
		t.Fatal("parallel tool-call reordering changed the fingerprint")
	}
}

func TestExtractCanonicalTurnsSortsGeminiFunctionParts(t *testing.T) {
	t.Parallel()

	left := []byte(`{"contents":[{"role":"model","parts":[{"functionCall":{"name":"second","args":{"value":2}}},{"functionCall":{"name":"first","args":{"value":1}}}]}]}`)
	right := []byte(`{"contents":[{"role":"model","parts":[{"functionCall":{"name":"first","args":{"value":1}}},{"functionCall":{"name":"second","args":{"value":2}}}]}]}`)
	leftTurns := ExtractCanonicalTurns(sdktranslator.FormatGemini, left)
	rightTurns := ExtractCanonicalTurns(sdktranslator.FormatGemini, right)
	if len(leftTurns) != 1 || len(rightTurns) != 1 {
		t.Fatalf("unexpected turn counts: left=%d right=%d", len(leftTurns), len(rightTurns))
	}
	for _, part := range leftTurns[0].Parts {
		if part.Kind != "tool:function_call" {
			t.Fatalf("Gemini functionCall part kind = %q, want tool:function_call", part.Kind)
		}
	}
	if FastTurnFingerprint(leftTurns[0]) != FastTurnFingerprint(rightTurns[0]) {
		t.Fatal("Gemini functionCall reordering changed the fingerprint")
	}
}

func TestFastTurnFingerprintLargePartUsesBoundedSampling(t *testing.T) {
	t.Parallel()

	large := strings.Repeat("a", 40*1024)
	turns := ExtractCanonicalTurns(sdktranslator.FormatOpenAI, []byte(fmt.Sprintf(`{"messages":[{"role":"user","content":%q}]}`, large)))
	if len(turns) != 1 || len(turns[0].Parts) != 1 {
		t.Fatalf("unexpected extracted large turn: %#v", turns)
	}
	part := turns[0].Parts[0]
	if !part.Sampled || part.OriginalSize <= largePartThreshold || len(part.Value) > sparseFingerprintBytes {
		t.Fatalf("large part was not bounded: sampled=%v size=%d sample=%d", part.Sampled, part.OriginalSize, len(part.Value))
	}

	changed := large[:20*1024] + "b" + large[20*1024+1:]
	changedTurns := ExtractCanonicalTurns(sdktranslator.FormatOpenAI, []byte(fmt.Sprintf(`{"messages":[{"role":"user","content":%q}]}`, changed)))
	if FastTurnFingerprint(turns[0]) == FastTurnFingerprint(changedTurns[0]) {
		t.Fatal("middle change was not represented in sparse fingerprint")
	}
}

func TestFastTurnFingerprintLargePartDigestDetectsUnsampledDifference(t *testing.T) {
	t.Parallel()

	// 60 KiB payload: sparse sample takes 4 KiB head, 4 KiB middle (at 28 KiB..32 KiB), 4 KiB tail (56 KiB..60 KiB).
	// Modifying a byte at 10 KiB (in the unsampled gap between head and middle) would collide under naive sampling.
	base := strings.Repeat("a", 60*1024)
	modified := base[:10*1024] + "z" + base[10*1024+1:]

	leftTurns := ExtractCanonicalTurns(sdktranslator.FormatOpenAI, []byte(fmt.Sprintf(`{"messages":[{"role":"user","content":%q}]}`, base)))
	rightTurns := ExtractCanonicalTurns(sdktranslator.FormatOpenAI, []byte(fmt.Sprintf(`{"messages":[{"role":"user","content":%q}]}`, modified)))
	if len(leftTurns) != 1 || len(rightTurns) != 1 {
		t.Fatalf("unexpected turn counts: left=%d right=%d", len(leftTurns), len(rightTurns))
	}
	if leftTurns[0].Parts[0].Value != rightTurns[0].Parts[0].Value {
		t.Fatalf("sparse sample unexpectedly differed: gap modification was expected to produce equal sparse samples")
	}
	if leftTurns[0].Parts[0].Digest == rightTurns[0].Parts[0].Digest {
		t.Fatalf("digests unexpectedly matched for different payloads")
	}
	if FastTurnFingerprint(leftTurns[0]) == FastTurnFingerprint(rightTurns[0]) {
		t.Fatalf("full-payload digest failed to distinguish unsampled differences")
	}
}

func TestMerklePrefixMatcherLongestPrefixAndBranchAffinity(t *testing.T) {
	t.Parallel()

	matcher := NewMerklePrefixMatcher(time.Minute)
	defer matcher.Clear()
	namespace := "lcp:v1:test:model:caller"
	first := turnsFromTexts("one", "two")
	branch := turnsFromTexts("one", "two", "branch")
	other := turnsFromTexts("one", "different")

	sessionID := matcher.Bind(namespace, first, "auth-a")
	if sessionID == "" {
		t.Fatal("Bind() returned empty session ID")
	}
	if match, ok := matcher.Match(namespace, branch); !ok || match.AuthID != "auth-a" || match.PrefixLength != 2 || match.SessionID != sessionID {
		t.Fatalf("branch match = %#v, %v; want auth-a, prefix 2, session %q", match, ok, sessionID)
	}
	if got := matcher.Bind(namespace, branch, "auth-a"); got != sessionID {
		t.Fatalf("branch Bind() session = %q, want %q", got, sessionID)
	}
	if match, ok := matcher.Match(namespace, other); !ok || match.PrefixLength != 1 || match.AuthID != "auth-a" {
		t.Fatalf("rollback/divergence match = %#v, %v; want auth-a at prefix 1", match, ok)
	}
}

func TestMerklePrefixMatcherSkipsInstructionOnlyPrefixes(t *testing.T) {
	t.Parallel()

	matcher := NewMerklePrefixMatcher(time.Minute)
	defer matcher.Clear()
	namespace := "lcp:v1:instructions:model:caller"
	matcher.Bind(namespace, []CanonicalTurn{{Role: "system", Parts: []CanonicalPart{{Kind: "text", Value: "same instructions"}}}}, "auth-a")
	if _, ok := matcher.Match(namespace, []CanonicalTurn{{Role: "system", Parts: []CanonicalPart{{Kind: "text", Value: "same instructions"}}}}); ok {
		t.Fatal("system-only prefix should not create an affinity match")
	}

	first := []CanonicalTurn{
		{Role: "system", Parts: []CanonicalPart{{Kind: "text", Value: "same instructions"}}},
		{Role: "user", Parts: []CanonicalPart{{Kind: "text", Value: "first"}}},
	}
	other := []CanonicalTurn{
		{Role: "system", Parts: []CanonicalPart{{Kind: "text", Value: "same instructions"}}},
		{Role: "user", Parts: []CanonicalPart{{Kind: "text", Value: "different"}}},
	}
	matcher.Bind(namespace, first, "auth-a")
	if match, ok := matcher.Match(namespace, other); ok {
		t.Fatalf("generic system prefix incorrectly matched: %#v", match)
	}
}

func TestMerklePrefixMatcherPrefixEntryBound(t *testing.T) {
	t.Parallel()

	matcher := NewMerklePrefixMatcherWithConfig(MerklePrefixMatcherConfig{
		TTL:         time.Minute,
		MaxTurns:    4,
		MaxGroups:   10,
		MaxPrefixes: 5,
	})
	defer matcher.Clear()
	namespace := "lcp:v1:prefix-bound:model:caller"
	short := turnsFromTexts("short-1", "short-2")
	long := turnsFromTexts("long-1", "long-2", "long-3", "long-4")
	matcher.Bind(namespace, short, "auth-a")
	matcher.Bind(namespace, long, "auth-b")
	if _, ok := matcher.Match(namespace, short); ok {
		t.Fatal("oldest group survived the prefix-entry bound")
	}
	if match, ok := matcher.Match(namespace, long); !ok || match.AuthID != "auth-b" {
		t.Fatalf("newer group was evicted unexpectedly: %#v, %v", match, ok)
	}
}

func TestMerklePrefixMatcherTTLAndAuthInvalidation(t *testing.T) {
	t.Parallel()

	current := time.Now()
	matcher := NewMerklePrefixMatcherWithConfig(MerklePrefixMatcherConfig{
		TTL: 5 * time.Minute,
		NowFunc: func() time.Time {
			return current
		},
	})
	namespace := "lcp:v1:ttl:model:caller"
	turns := turnsFromTexts("one")
	matcher.Bind(namespace, turns, "auth-a")
	if match, ok := matcher.Match(namespace, turns); !ok || match.AuthID != "auth-a" {
		t.Fatalf("initial match = %#v, %v", match, ok)
	}

	// Advance mock clock past TTL without wall-clock sleep
	current = current.Add(10 * time.Minute)
	if _, ok := matcher.Match(namespace, turns); ok {
		t.Fatal("expired matcher entry remained available")
	}

	matcher.Bind(namespace, turns, "auth-a")
	matcher.InvalidateAuth("auth-a")
	if _, ok := matcher.Match(namespace, turns); ok {
		t.Fatal("InvalidateAuth() left an auth binding behind")
	}
}

func TestMerklePrefixMatcherConcurrentAccess(t *testing.T) {
	matcher := NewMerklePrefixMatcher(time.Minute)
	defer matcher.Clear()
	namespace := "lcp:v1:concurrent:model:caller"
	turns := turnsFromTexts("one", "two", "three")
	var wg sync.WaitGroup
	for index := 0; index < 16; index++ {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			for iteration := 0; iteration < 100; iteration++ {
				if index%2 == 0 {
					matcher.Bind(namespace, turns, "auth-a")
				} else {
					matcher.Match(namespace, turns)
				}
			}
		}(index)
	}
	wg.Wait()
	if match, ok := matcher.Match(namespace, turns); !ok || match.AuthID == "" {
		t.Fatalf("final concurrent match = %#v, %v", match, ok)
	}
}

func TestMerklePrefixMatcherRollingPrefixSessionIDDifferentSystemPrompts(t *testing.T) {
	t.Parallel()

	matcher := NewMerklePrefixMatcher(time.Minute)
	defer matcher.Clear()
	namespace := "lcp:v1:test:model:caller"

	// Two conversations with different system instructions but identical first user prompt
	conv1 := []CanonicalTurn{
		{Role: "system", Parts: []CanonicalPart{{Kind: "text", Value: "system instruction AAA"}}},
		{Role: "user", Parts: []CanonicalPart{{Kind: "text", Value: "common question"}}},
	}
	conv2 := []CanonicalTurn{
		{Role: "system", Parts: []CanonicalPart{{Kind: "text", Value: "system instruction BBB"}}},
		{Role: "user", Parts: []CanonicalPart{{Kind: "text", Value: "common question"}}},
	}

	sessionID1 := matcher.Bind(namespace, conv1, "auth-1")
	sessionID2 := matcher.Bind(namespace, conv2, "auth-2")

	if sessionID1 == "" || sessionID2 == "" {
		t.Fatalf("expected non-empty session IDs, got sessionID1=%q, sessionID2=%q", sessionID1, sessionID2)
	}

	// Rolling prefix ensures that because turn 0 differs, the derived session ID for turn 2 differs
	if sessionID1 == sessionID2 {
		t.Fatalf("expected distinct session IDs for conversations with different system prompts, got same: %q", sessionID1)
	}
}

func TestMerklePrefixMatcherConfigBoundsSanitization(t *testing.T) {
	t.Parallel()

	matcher := NewMerklePrefixMatcherWithConfig(MerklePrefixMatcherConfig{
		MaxTurns:    10,
		MaxPrefixes: 2, // Less than MaxTurns
	})
	defer matcher.Clear()

	if matcher.maxPrefixes < matcher.maxTurns {
		t.Fatalf("matcher.maxPrefixes = %d, want >= maxTurns (%d)", matcher.maxPrefixes, matcher.maxTurns)
	}
}

func TestNormalizeCanonicalTurnToolPartsDigestTieBreak(t *testing.T) {
	t.Parallel()

	turn1 := CanonicalTurn{
		Role: "assistant",
		Parts: []CanonicalPart{
			{Kind: "tool:call", Value: "same_value", Digest: "digest_b"},
			{Kind: "tool:call", Value: "same_value", Digest: "digest_a"},
		},
	}
	turn2 := CanonicalTurn{
		Role: "assistant",
		Parts: []CanonicalPart{
			{Kind: "tool:call", Value: "same_value", Digest: "digest_a"},
			{Kind: "tool:call", Value: "same_value", Digest: "digest_b"},
		},
	}

	norm1 := normalizeCanonicalTurn(turn1)
	norm2 := normalizeCanonicalTurn(turn2)

	if norm1.Parts[0].Digest != "digest_a" || norm2.Parts[0].Digest != "digest_a" {
		t.Fatalf("tool parts were not sorted deterministically by Digest: %#v vs %#v", norm1, norm2)
	}
	if FastTurnFingerprint(norm1) != FastTurnFingerprint(norm2) {
		t.Fatal("fingerprints differed for tool parts in different input order")
	}
}

func BenchmarkFastTurnFingerprint(b *testing.B) {
	turn := CanonicalTurn{
		Role: "user",
		Parts: []CanonicalPart{{
			Kind:  "text",
			Value: strings.Repeat("benchmark ", 128),
		}},
	}
	b.ReportAllocs()
	for b.Loop() {
		_ = FastTurnFingerprint(turn)
	}
}

func TestFastTurnFingerprintLargeSystemPromptTimestampMasking(t *testing.T) {
	t.Parallel()

	base := strings.Repeat("System prompt instructions for large context payload. ", 400) // > 16 KiB
	prompt1 := base + "\nTimestamp: 2026-08-28T12:00:00Z\nUUID: 12345678-1234-4234-8234-123456789abc\n"
	prompt2 := base + "\nTimestamp: 2026-08-28T12:05:00Z\nUUID: 87654321-4321-4321-8321-cba987654321\n"

	payload1 := []byte(fmt.Sprintf(`{"messages":[{"role":"system","content":%q},{"role":"user","content":"hello"}]}`, prompt1))
	payload2 := []byte(fmt.Sprintf(`{"messages":[{"role":"system","content":%q},{"role":"user","content":"hello"}]}`, prompt2))

	turns1 := ExtractCanonicalTurns(sdktranslator.FormatOpenAI, payload1)
	turns2 := ExtractCanonicalTurns(sdktranslator.FormatOpenAI, payload2)

	if len(turns1) != 2 || len(turns2) != 2 {
		t.Fatalf("unexpected turn counts: %d vs %d", len(turns1), len(turns2))
	}
	if !turns1[0].Parts[0].Sampled {
		t.Fatal("expected system part to be sampled")
	}

	fp1 := FastTurnFingerprint(turns1[0])
	fp2 := FastTurnFingerprint(turns2[0])
	if fp1 != fp2 {
		t.Fatalf("large system prompt fingerprints differed across dynamic timestamps:\nfp1=%s\nfp2=%s", fp1, fp2)
	}
}

func TestMerklePrefixMatcherTouchFingerprintsDelayedSuccessProtection(t *testing.T) {
	t.Parallel()

	matcher := NewMerklePrefixMatcher(time.Hour)
	namespace := "lcp:v1:openai:model:caller-test"
	fingerprints := []string{"fp-1", "fp-2"}
	minPrefixLength := 1

	// Initial binding to auth-A
	matcher.BindFingerprints(namespace, fingerprints, minPrefixLength, "auth-A")
	match, ok := matcher.MatchFingerprints(namespace, fingerprints, minPrefixLength)
	if !ok || match.AuthID != "auth-A" {
		t.Fatalf("initial match = %v, want auth-A", match)
	}

	// Failover rebinds sequence to auth-B
	matcher.BindFingerprints(namespace, fingerprints, minPrefixLength, "auth-B")
	match, ok = matcher.MatchFingerprints(namespace, fingerprints, minPrefixLength)
	if !ok || match.AuthID != "auth-B" {
		t.Fatalf("rebound match = %v, want auth-B", match)
	}

	// Delayed success from old request on auth-A calls TouchFingerprints
	refreshed := matcher.TouchFingerprints(namespace, fingerprints, minPrefixLength, "auth-A")
	if refreshed {
		t.Fatal("TouchFingerprints with outdated auth-A succeeded unexpectedly")
	}

	// Active binding must remain auth-B
	match, ok = matcher.MatchFingerprints(namespace, fingerprints, minPrefixLength)
	if !ok || match.AuthID != "auth-B" {
		t.Fatalf("match after delayed success = %v, want auth-B", match)
	}

	// Success from current auth-B refreshes properly
	if !matcher.TouchFingerprints(namespace, fingerprints, minPrefixLength, "auth-B") {
		t.Fatal("TouchFingerprints with current auth-B failed")
	}
}

func TestMerklePrefixMatcherTouchExpiredEntry(t *testing.T) {
	t.Parallel()

	current := time.Now()
	matcher := NewMerklePrefixMatcherWithConfig(MerklePrefixMatcherConfig{
		TTL: 10 * time.Minute,
		NowFunc: func() time.Time {
			return current
		},
	})
	namespace := "lcp:v1:test:model:caller"
	turns := turnsFromTexts("alpha", "beta")
	fingerprints, minPrefixLength := matcher.Prepare(turns)
	if len(fingerprints) == 0 {
		t.Fatal("Prepare returned empty fingerprints")
	}

	matcher.BindFingerprints(namespace, fingerprints, minPrefixLength, "auth-A")
	// Advance mock clock past TTL without wall-clock sleep
	current = current.Add(25 * time.Minute)

	// After TTL expires, Match should not find the expired binding
	if _, ok := matcher.MatchFingerprints(namespace, fingerprints, minPrefixLength); ok {
		t.Fatal("expected match to fail after TTL expiry")
	}

	// Touch after expiration rebinds freshly with new TTL rather than reviving expired state
	if !matcher.TouchFingerprints(namespace, fingerprints, minPrefixLength, "auth-A") {
		t.Fatal("TouchFingerprints should succeed and re-bind")
	}

	match, ok := matcher.MatchFingerprints(namespace, fingerprints, minPrefixLength)
	if !ok || match.AuthID != "auth-A" {
		t.Fatalf("expected active match after fresh touch, got match=%v, ok=%v", match, ok)
	}
}

func TestExtractCanonicalTurnsAntigravityNestedRequest(t *testing.T) {
	t.Parallel()

	nested := []byte(`{
		"project_id": "proj-123",
		"request": {
			"systemInstruction": {"parts":[{"text":"system prompt"}]},
			"contents": [
				{"role":"user","parts":[{"text":"hello antigravity"}]}
			]
		}
	}`)
	turns := ExtractCanonicalTurns(sdktranslator.FormatAntigravity, nested)
	if len(turns) != 2 {
		t.Fatalf("len(turns) = %d, want 2", len(turns))
	}
	if turns[0].Role != "system" || turns[1].Role != "user" {
		t.Fatalf("unexpected turn roles: %+v", turns)
	}
}

func TestMerklePrefixMatcherFingerprintsBounding(t *testing.T) {
	t.Parallel()

	matcher := NewMerklePrefixMatcherWithConfig(MerklePrefixMatcherConfig{
		MaxTurns: 10,
		TTL:      time.Hour,
	})

	fps := make([]string, 50)
	for i := range fps {
		fps[i] = fmt.Sprintf("fp-%d", i)
	}

	// Binding 50 fingerprints with MaxTurns=10 should truncate to 10
	sid := matcher.BindFingerprints("ns", fps, 2, "auth-1")
	if sid == "" {
		t.Fatal("BindFingerprints failed")
	}

	// Match should succeed with 50 fingerprints (truncated to 10)
	match, ok := matcher.MatchFingerprints("ns", fps, 2)
	if !ok || match.PrefixLength != 10 {
		t.Fatalf("expected 10 matched turns, got %d (ok=%v)", match.PrefixLength, ok)
	}

	// Touch and Remove should also handle 50 fingerprints cleanly
	if !matcher.TouchFingerprints("ns", fps, 2, "auth-1") {
		t.Fatal("TouchFingerprints failed")
	}
	if !matcher.RemoveFingerprints("ns", fps, "auth-1") {
		t.Fatal("RemoveFingerprints failed")
	}
}

func BenchmarkExtractCanonicalTurns(b *testing.B) {
	payload := []byte(`{
		"messages": [
			{"role": "system", "content": "You are a helpful coding assistant with UUID 123e4567-e89b-12d3-a456-426614174000 at 2026-08-29T12:00:00Z."},
			{"role": "user", "content": "Write a fast Go function."},
			{"role": "assistant", "content": "Here is the code in Go."},
			{"role": "user", "content": "Now add benchmark tests."}
		]
	}`)
	b.ReportAllocs()
	for b.Loop() {
		_ = ExtractCanonicalTurns(sdktranslator.FormatOpenAI, payload)
	}
}

func BenchmarkMerklePrefixMatcherMatch(b *testing.B) {
	matcher := NewMerklePrefixMatcher(time.Hour)
	turns := turnsFromTexts("one", "two", "three", "four", "five", "six", "seven", "eight")
	matcher.Bind("lcp:v1:benchmark:model:caller", turns, "auth-a")
	b.ReportAllocs()
	for b.Loop() {
		_, _ = matcher.Match("lcp:v1:benchmark:model:caller", turns)
	}
}

func TestMerklePrefixMatcherForkLineageTree(t *testing.T) {
	t.Parallel()

	matcher := NewMerklePrefixMatcher(time.Hour)
	defer matcher.Clear()
	namespace := "lcp:v1:test-fork:model:caller"

	// 4 test sequences:
	// Seq 1: 1 2 3 4 5 6 7 A
	// Seq 2: 1 2 3 4 5 6 7 8
	// Seq 3: 1 2 3 C 12
	// Seq 4: 1 2 3 C D
	seq1 := turnsFromTexts("1", "2", "3", "4", "5", "6", "7", "A")
	seq2 := turnsFromTexts("1", "2", "3", "4", "5", "6", "7", "8")
	seq3 := turnsFromTexts("1", "2", "3", "C", "12")
	seq4 := turnsFromTexts("1", "2", "3", "C", "D")

	// 1. Seq 1: Initial root establishment
	res1 := matcher.BindWithResult(namespace, seq1, "auth-root")
	if res1.SessionID == "" {
		t.Fatal("seq1 bind returned empty session ID")
	}
	if res1.IsFork {
		t.Fatal("seq1 unexpectedly marked as fork")
	}
	if res1.ParentSessionID != "" {
		t.Fatalf("seq1 parentSessionID = %q, want empty", res1.ParentSessionID)
	}

	// 2. Seq 2: Forks from Seq 1 at depth 7 ("8" vs "A")
	match2, ok2 := matcher.Match(namespace, seq2)
	if !ok2 {
		t.Fatal("seq2 match failed")
	}
	if !match2.IsFork {
		t.Fatal("seq2 should be recognized as a true fork")
	}
	if match2.PrefixLength != 7 {
		t.Fatalf("seq2 prefix length = %d, want 7", match2.PrefixLength)
	}
	if match2.AuthID != "auth-root" {
		t.Fatalf("seq2 authID = %q, want auth-root", match2.AuthID)
	}
	if match2.SessionID == res1.SessionID {
		t.Fatalf("seq2 sessionID = %q should differ from seq1 root %q", match2.SessionID, res1.SessionID)
	}
	if match2.ParentSessionID == "" {
		t.Fatal("seq2 parentSessionID should not be empty")
	}
	res2 := matcher.BindWithResult(namespace, seq2, "auth-root")
	if res2.SessionID != match2.SessionID || res2.ParentSessionID != match2.ParentSessionID {
		t.Fatalf("seq2 bind result mismatch: bind=%+v, match=%+v", res2, match2)
	}

	// 3. Seq 3: Forks from root tree at depth 3 ("C" vs "4")
	match3, ok3 := matcher.Match(namespace, seq3)
	if !ok3 {
		t.Fatal("seq3 match failed")
	}
	if !match3.IsFork {
		t.Fatal("seq3 should be recognized as a true fork")
	}
	if match3.PrefixLength != 3 {
		t.Fatalf("seq3 prefix length = %d, want 3", match3.PrefixLength)
	}
	if match3.AuthID != "auth-root" {
		t.Fatalf("seq3 authID = %q, want auth-root", match3.AuthID)
	}
	if match3.SessionID == res1.SessionID || match3.SessionID == res2.SessionID {
		t.Fatalf("seq3 sessionID = %q collided with seq1=%q or seq2=%q", match3.SessionID, res1.SessionID, res2.SessionID)
	}
	if match3.ParentSessionID == "" || match3.ParentSessionID == match2.ParentSessionID {
		t.Fatalf("seq3 parentSessionID = %q, should point to prefix 3 (distinct from seq2 prefix 7 parent %q)", match3.ParentSessionID, match2.ParentSessionID)
	}
	res3 := matcher.BindWithResult(namespace, seq3, "auth-root")
	if res3.SessionID != match3.SessionID || res3.ParentSessionID != match3.ParentSessionID {
		t.Fatalf("seq3 bind result mismatch: bind=%+v, match=%+v", res3, match3)
	}

	// 4. Seq 4: Nested fork from Seq 3 at depth 4 ("D" vs "12")
	match4, ok4 := matcher.Match(namespace, seq4)
	if !ok4 {
		t.Fatal("seq4 match failed")
	}
	if !match4.IsFork {
		t.Fatal("seq4 should be recognized as a true fork")
	}
	if match4.PrefixLength != 4 {
		t.Fatalf("seq4 prefix length = %d, want 4", match4.PrefixLength)
	}
	if match4.AuthID != "auth-root" {
		t.Fatalf("seq4 authID = %q, want auth-root", match4.AuthID)
	}
	if match4.SessionID == res1.SessionID || match4.SessionID == res2.SessionID || match4.SessionID == res3.SessionID {
		t.Fatalf("seq4 sessionID = %q collided with earlier sessions", match4.SessionID)
	}
	// Crucial: seq4's parent should be seq3's branch session ID (prefix 4: 1 2 3 C)
	if match4.ParentSessionID != res3.SessionID {
		t.Fatalf("seq4 parentSessionID = %q, want seq3 session ID %q", match4.ParentSessionID, res3.SessionID)
	}
	res4 := matcher.BindWithResult(namespace, seq4, "auth-root")
	if res4.SessionID != match4.SessionID || res4.ParentSessionID != match4.ParentSessionID {
		t.Fatalf("seq4 bind result mismatch: bind=%+v, match=%+v", res4, match4)
	}

	// 5. Linear continuation of Seq 4 (Seq 4.2: 1 2 3 C D E)
	seq4Cont := turnsFromTexts("1", "2", "3", "C", "D", "E")
	match4Cont, ok4Cont := matcher.Match(namespace, seq4Cont)
	if !ok4Cont {
		t.Fatal("seq4Cont match failed")
	}
	if match4Cont.IsFork {
		t.Fatal("seq4Cont is a linear continuation, should NOT be marked as fork")
	}
	if match4Cont.PrefixLength != 5 {
		t.Fatalf("seq4Cont prefix length = %d, want 5", match4Cont.PrefixLength)
	}
	if match4Cont.SessionID != res4.SessionID {
		t.Fatalf("seq4Cont sessionID = %q, want identical to seq4 %q across linear growth", match4Cont.SessionID, res4.SessionID)
	}
	if match4Cont.ParentSessionID != res4.ParentSessionID {
		t.Fatalf("seq4Cont parentSessionID = %q, want %q", match4Cont.ParentSessionID, res4.ParentSessionID)
	}
}

func BenchmarkMerklePrefixMatcherFork(b *testing.B) {
	matcher := NewMerklePrefixMatcher(time.Hour)
	trunk := turnsFromTexts("1", "2", "3", "4", "5", "6", "7", "A")
	fork := turnsFromTexts("1", "2", "3", "4", "5", "6", "7", "8")
	matcher.Bind("lcp:v1:benchmark:fork", trunk, "auth-a")

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_, _ = matcher.Match("lcp:v1:benchmark:fork", fork)
	}
}

func TestMerklePrefixMatcherShorterGroupDoesNotMaskLongerTrajectory(t *testing.T) {
	t.Parallel()

	matcher := NewMerklePrefixMatcher(time.Hour)
	defer matcher.Clear()
	namespace := "lcp:v1:mask-test:model:caller"

	// 1. Bind long trajectory [1, 2, 3]
	longTrunk := turnsFromTexts("1", "2", "3")
	matcher.Bind(namespace, longTrunk, "auth-root")

	// 2. Bind shorter exact-prefix group [1, 2] afterwards (more recently accessed)
	shortPrefix := turnsFromTexts("1", "2")
	matcher.Bind(namespace, shortPrefix, "auth-root")

	// 3. Query a fork [1, 2, 4] diverging at turn 3 from the long trunk
	fork := turnsFromTexts("1", "2", "4")
	match, ok := matcher.Match(namespace, fork)
	if !ok {
		t.Fatal("fork match failed")
	}
	if !match.IsFork {
		t.Fatal("fork must NOT be masked by shorter exact-prefix group [1, 2]")
	}
	if match.PrefixLength != 2 {
		t.Fatalf("prefix length = %d, want 2", match.PrefixLength)
	}
}

func TestMerklePrefixMatcherRemoveFingerprintsBeforeGenerationGuard(t *testing.T) {
	t.Parallel()

	matcher := NewMerklePrefixMatcher(time.Hour)
	defer matcher.Clear()
	namespace := "lcp:v1:gen-test:model:caller"

	turns := turnsFromTexts("1", "2")
	fps, minPrefix := matcher.Prepare(turns)

	// 1. Initial bind at generation G1
	res1 := matcher.BindFingerprintsWithResult(namespace, fps, minPrefix, "auth-1")
	g1 := res1.AccessNumber
	if g1 == 0 {
		t.Fatal("expected non-zero access generation")
	}

	// 2. Concurrent success touches entry and advances to generation G2 > G1
	if !matcher.TouchFingerprints(namespace, fps, minPrefix, "auth-1") {
		t.Fatal("TouchFingerprints failed")
	}

	// 3. Stale failure from request 1 attempts to remove with generation G1
	removedStale := matcher.RemoveFingerprintsBefore(namespace, fps, "auth-1", g1)
	if removedStale {
		t.Fatal("stale RemoveFingerprintsBefore should not delete entry refreshed by newer touch")
	}

	// Entry must remain active
	if _, ok := matcher.MatchFingerprints(namespace, fps, minPrefix); !ok {
		t.Fatal("entry should still be present after stale removal attempt")
	}

	// 4. Current failure with generation 0 (unconditional) removes it
	removedCurrent := matcher.RemoveFingerprints(namespace, fps, "auth-1")
	if !removedCurrent {
		t.Fatal("unconditional RemoveFingerprints should succeed")
	}
	if _, ok := matcher.MatchFingerprints(namespace, fps, minPrefix); ok {
		t.Fatal("entry should be removed after unconditional removal")
	}
}

func TestMerklePrefixMatcherRemoveSessionBeforeGenerationGuard(t *testing.T) {
	t.Parallel()

	matcher := NewMerklePrefixMatcher(time.Hour)
	defer matcher.Clear()
	namespace := "lcp:v1:session-gen-test:model:caller"

	turns := turnsFromTexts("1", "2")
	fps, minPrefix := matcher.Prepare(turns)

	res1 := matcher.BindFingerprintsWithResult(namespace, fps, minPrefix, "auth-1")
	if res1.SessionID == "" || res1.AccessNumber == 0 {
		t.Fatalf("expected non-empty session and generation, got %+v", res1)
	}

	// Match advances generation of the group beyond res1.AccessNumber.
	match, ok := matcher.MatchFingerprints(namespace, fps, minPrefix)
	if !ok || match.AccessNumber <= res1.AccessNumber {
		t.Fatalf("expected match generation > %d, got ok=%v match=%+v", res1.AccessNumber, ok, match)
	}

	// Stale generation must not remove the session group.
	if matcher.RemoveSessionBefore(namespace, res1.SessionID, "auth-1", res1.AccessNumber) {
		t.Fatal("stale RemoveSessionBefore should not remove refreshed group")
	}
	if _, ok := matcher.MatchFingerprints(namespace, fps, minPrefix); !ok {
		t.Fatal("group should still be present after stale RemoveSessionBefore")
	}

	// Current generation removes the session group.
	latestMatch, ok := matcher.MatchFingerprints(namespace, fps, minPrefix)
	if !ok {
		t.Fatal("expected match before current-generation removal")
	}
	if !matcher.RemoveSessionBefore(namespace, res1.SessionID, "auth-1", latestMatch.AccessNumber) {
		t.Fatal("current-generation RemoveSessionBefore should succeed")
	}
	if _, ok := matcher.MatchFingerprints(namespace, fps, minPrefix); ok {
		t.Fatal("group should be removed after RemoveSessionBefore")
	}
}

func TestMerklePrefixMatcherClearPreservesMonotonicGeneration(t *testing.T) {
	t.Parallel()
	matcher := NewMerklePrefixMatcher(time.Hour)
	namespace := "lcp:v1:test:model:caller"
	fps := []string{"fp-1", "fp-2"}
	minPrefix := 1

	// Bind initial sequence and record generation
	res1 := matcher.BindFingerprintsWithResult(namespace, fps, minPrefix, "auth-old")
	if res1.AccessNumber == 0 {
		t.Fatal("expected non-zero generation for initial bind")
	}

	// Clear matcher
	matcher.Clear()

	// Rebind same sequence under new auth post-clear
	res2 := matcher.BindFingerprintsWithResult(namespace, fps, minPrefix, "auth-new")
	if res2.AccessNumber <= res1.AccessNumber {
		t.Fatalf("expected generation to increase monotonically across Clear(), got %d <= %d", res2.AccessNumber, res1.AccessNumber)
	}

	// Pre-clear generation should NOT be able to evict post-clear binding
	if matcher.RemoveFingerprintsBefore(namespace, fps, "auth-new", res1.AccessNumber) {
		t.Fatal("stale pre-clear generation should not evict post-clear binding")
	}

	// The binding must remain intact
	match, ok := matcher.MatchFingerprints(namespace, fps, minPrefix)
	if !ok || match.AuthID != "auth-new" {
		t.Fatalf("binding should remain intact, got ok=%v match=%+v", ok, match)
	}
}

func TestMerklePrefixMatcherCompactionSubsequenceContinuation(t *testing.T) {
	t.Parallel()

	matcher := NewMerklePrefixMatcher(time.Hour)
	defer matcher.Clear()
	namespace := "lcp:v1:test-compaction:model:caller"

	// Pre-compaction sequence: 5 turns
	initial := turnsFromTexts("turn1", "turn2", "turn3", "turn4", "turn5")
	initialRes := matcher.BindWithResult(namespace, initial, "auth-parent")
	if initialRes.SessionID == "" {
		t.Fatal("initial bind returned empty session ID")
	}

	// Post-compaction sequence: early turns (1..3) collapsed into summary, preserving turns 4..5 and appending turn 6
	compacted := turnsFromTexts("compacted-summary-of-1-to-3", "turn4", "turn5", "turn6")
	match, ok := matcher.Match(namespace, compacted)
	if !ok {
		t.Fatal("expected match across context compaction continuation, but got LCP miss")
	}
	if match.AuthID != "auth-parent" {
		t.Fatalf("authID = %q, want auth-parent", match.AuthID)
	}
	if match.ParentSessionID != initialRes.SessionID {
		t.Fatalf("parentSessionID = %q, want %q", match.ParentSessionID, initialRes.SessionID)
	}
	if !match.IsCompaction {
		t.Fatal("expected IsCompaction = true")
	}
	if match.IsFork {
		t.Fatal("expected IsFork = false for in-place compaction milestone")
	}
	if match.NodeKind != "compaction" {
		t.Fatalf("nodeKind = %q, want compaction", match.NodeKind)
	}

	// Bind post-compaction continuation
	resCompacted := matcher.BindWithResult(namespace, compacted, "auth-parent")
	if resCompacted.ParentSessionID != initialRes.SessionID {
		t.Fatalf("bind parentSessionID = %q, want %q", resCompacted.ParentSessionID, initialRes.SessionID)
	}
	if !resCompacted.IsCompaction {
		t.Fatal("expected bind IsCompaction = true")
	}
	if resCompacted.IsFork {
		t.Fatal("expected bind IsFork = false")
	}
	if resCompacted.NodeKind != "compaction" {
		t.Fatalf("bind nodeKind = %q, want compaction", resCompacted.NodeKind)
	}

	// Subsequent turn grows linearly from compaction boundary
	subsequent := turnsFromTexts("compacted-summary-of-1-to-3", "turn4", "turn5", "turn6", "turn7")
	subMatch, okSub := matcher.Match(namespace, subsequent)
	if !okSub {
		t.Fatal("subsequent turn match failed")
	}
	if subMatch.SessionID != resCompacted.SessionID {
		t.Fatalf("subMatch sessionID = %q, want %q", subMatch.SessionID, resCompacted.SessionID)
	}
	if subMatch.AuthID != "auth-parent" {
		t.Fatalf("subMatch authID = %q, want auth-parent", subMatch.AuthID)
	}
	if subMatch.IsFork {
		t.Fatal("subsequent turn should continue linearly on trunk, not fork")
	}

	// Multi-tenant isolation: other tenant in different caller namespace must not coalesce
	otherNamespace := "lcp:v1:test-compaction:model:other-caller"
	if _, okOther := matcher.Match(otherNamespace, compacted); okOther {
		t.Fatal("compacted sequence unexpectedly matched across caller namespaces")
	}
}

func TestMerklePrefixMatcherSlidingWindowTruncation(t *testing.T) {
	t.Parallel()

	matcher := NewMerklePrefixMatcher(time.Hour)
	defer matcher.Clear()
	namespace := "lcp:v1:test-sliding-window:model:caller"

	// Parent sequence: 4 turns [A, B, C, D]
	parent := turnsFromTexts("turnA", "turnB", "turnC", "turnD")
	parentRes := matcher.BindWithResult(namespace, parent, "auth-parent")

	// Sliding-window truncated continuation: [C, D, E] (turns A and B dropped without summary)
	truncated := turnsFromTexts("turnC", "turnD", "turnE")
	match, ok := matcher.Match(namespace, truncated)
	if !ok {
		t.Fatal("expected match across pure sliding-window truncation, got miss")
	}
	if match.AuthID != "auth-parent" {
		t.Fatalf("authID = %q, want auth-parent", match.AuthID)
	}
	if match.ParentSessionID != parentRes.SessionID {
		t.Fatalf("parentSessionID = %q, want %q", match.ParentSessionID, parentRes.SessionID)
	}
	if !match.IsCompaction {
		t.Fatal("expected IsCompaction = true")
	}
	if match.IsFork {
		t.Fatal("expected IsFork = false")
	}
	if match.NodeKind != "compaction" {
		t.Fatalf("nodeKind = %q, want compaction", match.NodeKind)
	}
}

func TestMerklePrefixMatcherCompactionSystemPromptIsolation(t *testing.T) {
	t.Parallel()

	matcher := NewMerklePrefixMatcher(time.Hour)
	defer matcher.Clear()
	namespace := "lcp:v1:test-sys-isolation:model:caller"

	// Session A with system instruction A
	sessA := []CanonicalTurn{
		{Role: "system", Parts: []CanonicalPart{{Kind: "text", Value: "System instruction A"}}},
		{Role: "user", Parts: []CanonicalPart{{Kind: "text", Value: "turn1"}}},
		{Role: "user", Parts: []CanonicalPart{{Kind: "text", Value: "turn2"}}},
		{Role: "user", Parts: []CanonicalPart{{Kind: "text", Value: "turn3"}}},
	}
	matcher.BindWithResult(namespace, sessA, "auth-A")

	// Candidate with DIFFERENT system instruction B, sharing common tail turns
	candB := []CanonicalTurn{
		{Role: "system", Parts: []CanonicalPart{{Kind: "text", Value: "System instruction B"}}},
		{Role: "user", Parts: []CanonicalPart{{Kind: "text", Value: "turn2"}}},
		{Role: "user", Parts: []CanonicalPart{{Kind: "text", Value: "turn3"}}},
		{Role: "user", Parts: []CanonicalPart{{Kind: "text", Value: "turn4"}}},
	}
	if _, ok := matcher.Match(namespace, candB); ok {
		t.Fatal("different system instructions in same namespace must not coalesce across compaction")
	}
}

func TestMerklePrefixMatcherCompactionAmbiguityRejection(t *testing.T) {
	t.Parallel()

	matcher := NewMerklePrefixMatcher(time.Hour)
	defer matcher.Clear()
	namespace := "lcp:v1:test-ambiguity:model:caller"

	// Two distinct active sessions in same namespace that happen to share identical tail turns
	sess1 := turnsFromTexts("branch1", "turn2", "turn3", "sharedTailA", "sharedTailB")
	sess2 := turnsFromTexts("branch2", "turnX", "turnY", "sharedTailA", "sharedTailB")
	matcher.BindWithResult(namespace, sess1, "auth-1")
	matcher.BindWithResult(namespace, sess2, "auth-2")

	// Candidate matching both with identical overlap length
	cand := turnsFromTexts("summary", "sharedTailA", "sharedTailB", "newTurn")
	if _, ok := matcher.Match(namespace, cand); ok {
		t.Fatal("ambiguous candidate matching multiple active sessions equally must be rejected")
	}
}

func TestMerklePrefixMatcherCompactionLongConversationActualTail(t *testing.T) {
	t.Parallel()

	matcher := NewMerklePrefixMatcher(time.Hour)
	defer matcher.Clear()
	namespace := "lcp:v1:test-long-tail:model:caller"

	// Long conversation with 1200 turns (exceeds default maxTurns=1024 prefix window)
	totalTurns := 1200
	texts := make([]string, totalTurns)
	for i := 0; i < totalTurns; i++ {
		texts[i] = fmt.Sprintf("turn-%d content for 1200-turn conversation", i)
	}
	parentTurns := turnsFromTexts(texts...)
	parentRes := matcher.BindWithResult(namespace, parentTurns, "auth-parent-long")
	if parentRes.SessionID == "" {
		t.Fatal("parent bind returned empty session ID")
	}

	// Compacted continuation: summary replaces early turns, keeping the actual tail (turns 1190..1199) and adding 1200
	candTexts := make([]string, 0, 15)
	candTexts = append(candTexts, "summary of turns 0-1189")
	for i := 1190; i < totalTurns; i++ {
		candTexts = append(candTexts, texts[i])
	}
	candTexts = append(candTexts, "new turn 1200")
	candTurns := turnsFromTexts(candTexts...)

	match, ok := matcher.Match(namespace, candTurns)
	if !ok {
		t.Fatal("expected match for compacted continuation of 1200-turn conversation")
	}
	if match.AuthID != "auth-parent-long" {
		t.Fatalf("authID = %q, want auth-parent-long", match.AuthID)
	}
	if match.ParentSessionID != parentRes.SessionID {
		t.Fatalf("parentSessionID = %q, want %q", match.ParentSessionID, parentRes.SessionID)
	}
	if !match.IsCompaction {
		t.Fatal("expected IsCompaction = true")
	}
	if match.IsFork {
		t.Fatal("expected IsFork = false")
	}
}

func TestMerklePrefixMatcherCompactionMultiSystemTurnIsolation(t *testing.T) {
	t.Parallel()

	matcher := NewMerklePrefixMatcher(time.Hour)
	defer matcher.Clear()
	namespace := "lcp:v1:test-multi-sys:model:caller"

	// Parent session with two system turns
	parent := []CanonicalTurn{
		{Role: "system", Parts: []CanonicalPart{{Kind: "text", Value: "System instruction part 1"}}},
		{Role: "system", Parts: []CanonicalPart{{Kind: "text", Value: "Developer instruction part 2"}}},
		{Role: "user", Parts: []CanonicalPart{{Kind: "text", Value: "turn1"}}},
		{Role: "assistant", Parts: []CanonicalPart{{Kind: "text", Value: "ack1"}}},
		{Role: "user", Parts: []CanonicalPart{{Kind: "text", Value: "turn2"}}},
	}
	parentRes := matcher.BindWithResult(namespace, parent, "auth-multi-sys")

	// Candidate A: same first system turn, different second system turn -> REJECT
	candDiffSecond := []CanonicalTurn{
		{Role: "system", Parts: []CanonicalPart{{Kind: "text", Value: "System instruction part 1"}}},
		{Role: "system", Parts: []CanonicalPart{{Kind: "text", Value: "DIFFERENT second part"}}},
		{Role: "user", Parts: []CanonicalPart{{Kind: "text", Value: "summary"}}},
		{Role: "assistant", Parts: []CanonicalPart{{Kind: "text", Value: "ack1"}}},
		{Role: "user", Parts: []CanonicalPart{{Kind: "text", Value: "turn2"}}},
	}
	if _, ok := matcher.Match(namespace, candDiffSecond); ok {
		t.Fatal("candidate with different second system turn must be rejected")
	}

	// Candidate B: missing system turns completely -> REJECT
	candNoSys := []CanonicalTurn{
		{Role: "user", Parts: []CanonicalPart{{Kind: "text", Value: "summary without sys"}}},
		{Role: "assistant", Parts: []CanonicalPart{{Kind: "text", Value: "ack1"}}},
		{Role: "user", Parts: []CanonicalPart{{Kind: "text", Value: "turn2"}}},
	}
	if _, ok := matcher.Match(namespace, candNoSys); ok {
		t.Fatal("candidate missing system turns must be rejected against parent with system turns")
	}

	// Candidate C: identical system turns -> MATCH
	candIdenticalSys := []CanonicalTurn{
		{Role: "system", Parts: []CanonicalPart{{Kind: "text", Value: "System instruction part 1"}}},
		{Role: "system", Parts: []CanonicalPart{{Kind: "text", Value: "Developer instruction part 2"}}},
		{Role: "user", Parts: []CanonicalPart{{Kind: "text", Value: "summary with sys"}}},
		{Role: "assistant", Parts: []CanonicalPart{{Kind: "text", Value: "ack1"}}},
		{Role: "user", Parts: []CanonicalPart{{Kind: "text", Value: "turn2"}}},
		{Role: "user", Parts: []CanonicalPart{{Kind: "text", Value: "turn3"}}},
	}
	matchC, okC := matcher.Match(namespace, candIdenticalSys)
	if !okC {
		t.Fatal("candidate with identical multi-system turns must match")
	}
	if matchC.ParentSessionID != parentRes.SessionID {
		t.Fatalf("parentSessionID = %q, want %q", matchC.ParentSessionID, parentRes.SessionID)
	}
}

func TestMerklePrefixMatcherCompactionBucketBound(t *testing.T) {
	t.Parallel()

	matcher := NewMerklePrefixMatcher(time.Hour)
	defer matcher.Clear()
	namespace := "lcp:v1:test-bucket-bound:model:caller"

	// Register 25 distinct sessions sharing identical tail turns (exceeds maxTailsPerKey=16)
	for i := 0; i < 25; i++ {
		sess := turnsFromTexts(fmt.Sprintf("unique-head-%d", i), "turnX", "sharedTailA", "sharedTailB")
		matcher.BindWithResult(namespace, sess, fmt.Sprintf("auth-%d", i))
	}

	// Candidate matching the common tail: should be rejected due to ambiguity, without panicking or infinite loop
	cand := turnsFromTexts("summary", "sharedTailA", "sharedTailB", "newTurn")
	if _, ok := matcher.Match(namespace, cand); ok {
		t.Fatal("matching ambiguous bucket must be safely rejected")
	}
}

func TestMerklePrefixMatcherCompactionBucketBoundOverflowRemoval(t *testing.T) {
	t.Parallel()

	matcher := NewMerklePrefixMatcher(time.Hour)
	defer matcher.Clear()
	namespace := "lcp:v1:test-overflow-rem:model:caller"

	// 1. Register 18 distinct sessions sharing identical tail turns (maxTailsPerKey=16)
	sessList := make([][]CanonicalTurn, 18)
	for i := 0; i < 18; i++ {
		sessList[i] = turnsFromTexts(fmt.Sprintf("unique-head-%d", i), "turnX", "sharedTailA", "sharedTailB")
		matcher.BindWithResult(namespace, sessList[i], fmt.Sprintf("auth-%d", i))
	}

	cand := turnsFromTexts("summary", "sharedTailA", "sharedTailB", "newTurn")

	// 2. 18 sessions: overflow state. Match must be rejected.
	if _, ok := matcher.Match(namespace, cand); ok {
		t.Fatal("expected match to be rejected on overflowed bucket (18 items)")
	}

	// 3. Remove 1 session (leaving 17 items > 16): still overflowed. Match must be rejected.
	matcher.Remove(namespace, sessList[17], "auth-17")
	if _, ok := matcher.Match(namespace, cand); ok {
		t.Fatal("expected match to still be rejected on overflowed bucket (17 items)")
	}

	// 4. Re-add session 17 and remove sessions 1..15, leaving sessions 0, 16, 17 (count 3 <= 16)
	matcher.BindWithResult(namespace, sessList[17], "auth-17")
	for i := 1; i < 16; i++ {
		matcher.Remove(namespace, sessList[i], fmt.Sprintf("auth-%d", i))
	}
	// With 3 remaining sessions sharing tail, must still be rejected due to ambiguity
	if _, okAmbiguous := matcher.Match(namespace, cand); okAmbiguous {
		t.Fatal("expected match to be rejected due to ambiguity between remaining sessions 0, 16, 17")
	}

	// 5. Remove sessions 0 and 16, leaving ONLY session 17 (which was added when bucket had > 16 items)
	matcher.Remove(namespace, sessList[0], "auth-0")
	matcher.Remove(namespace, sessList[16], "auth-16")
	matchUnique, okUnique := matcher.Match(namespace, cand)
	if !okUnique {
		t.Fatal("expected unique match for session 17 after removing all other competitors")
	}
	if matchUnique.AuthID != "auth-17" {
		t.Fatalf("authID = %q, want auth-17", matchUnique.AuthID)
	}
}

func TestMerklePrefixMatcherCompactionBucketOverflowExpirationRecovery(t *testing.T) {
	t.Parallel()

	nowMu := sync.Mutex{}
	currentTime := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	matcher := NewMerklePrefixMatcherWithConfig(MerklePrefixMatcherConfig{
		TTL: time.Hour,
		NowFunc: func() time.Time {
			nowMu.Lock()
			defer nowMu.Unlock()
			return currentTime
		},
	})
	defer matcher.Clear()
	namespace := "lcp:v1:test-overflow-exp:model:caller"

	// 1. Register 18 distinct sessions sharing identical tail turns at T0
	sessList := make([][]CanonicalTurn, 18)
	for i := 0; i < 18; i++ {
		sessList[i] = turnsFromTexts(fmt.Sprintf("unique-head-%d", i), "turnX", "sharedTailA", "sharedTailB")
		matcher.BindWithResult(namespace, sessList[i], fmt.Sprintf("auth-%d", i))
	}

	cand := turnsFromTexts("summary", "sharedTailA", "sharedTailB", "newTurn")

	// 2. All 18 sessions alive at T0: overflow rejected
	if _, ok := matcher.Match(namespace, cand); ok {
		t.Fatal("expected match to be rejected on overflowed bucket (18 live items)")
	}

	// 3. Advance clock by 30 minutes, touch session 0 so it expires at T0 + 1h30m
	nowMu.Lock()
	currentTime = currentTime.Add(30 * time.Minute)
	nowMu.Unlock()
	if !matcher.Touch(namespace, sessList[0], "auth-0") {
		t.Fatal("Touch failed on session 0")
	}

	// 4. Advance clock past T0 + 1h (to T0 + 1h15m): sessions 1..17 are now expired, only session 0 is alive
	nowMu.Lock()
	currentTime = currentTime.Add(45 * time.Minute)
	nowMu.Unlock()

	// 5. Match must immediately recover unique affinity to session 0 without waiting for lazy cleanup cycle
	matchUnique, okUnique := matcher.Match(namespace, cand)
	if !okUnique {
		t.Fatal("expected unique match after 17 competing sessions expired")
	}
	if matchUnique.AuthID != "auth-0" {
		t.Fatalf("authID = %q, want auth-0", matchUnique.AuthID)
	}
}

func TestMerklePrefixMatcherCompactionCandidateOver1024Turns(t *testing.T) {
	t.Parallel()

	matcher := NewMerklePrefixMatcher(time.Hour)
	defer matcher.Clear()
	namespace := "lcp:v1:test-long-candidate:model:caller"

	// 1. Parent session with 2000 turns
	totalParentTurns := 2000
	parentTexts := make([]string, totalParentTurns)
	for i := 0; i < totalParentTurns; i++ {
		parentTexts[i] = fmt.Sprintf("parent-turn-%d-payload", i)
	}
	parentTurns := turnsFromTexts(parentTexts...)
	parentRes := matcher.BindWithResult(namespace, parentTurns, "auth-parent-2000")

	// 2. Candidate post-compaction request that is STILL 1100 turns long (> 1024 maxTurns prefix limit)
	candTexts := make([]string, 0, 1100)
	candTexts = append(candTexts, "summary of earlier turns 0..900")
	for i := 901; i < totalParentTurns; i++ {
		candTexts = append(candTexts, parentTexts[i])
	}
	candTexts = append(candTexts, "new-turn-2001") // 1 + 1099 + 1 = 1101 turns
	candTurns := turnsFromTexts(candTexts...)

	match, ok := matcher.Match(namespace, candTurns)
	if !ok {
		t.Fatalf("expected candidate with %d turns (> 1024) to match compaction continuation", len(candTurns))
	}
	if match.AuthID != "auth-parent-2000" {
		t.Fatalf("authID = %q, want auth-parent-2000", match.AuthID)
	}
	if match.ParentSessionID != parentRes.SessionID {
		t.Fatalf("parentSessionID = %q, want %q", match.ParentSessionID, parentRes.SessionID)
	}
	if !match.IsCompaction {
		t.Fatal("expected IsCompaction = true")
	}
}

func TestMerklePrefixMatcherCompactionMiddleSystemTurnIsolation(t *testing.T) {
	t.Parallel()

	matcher := NewMerklePrefixMatcher(time.Hour)
	defer matcher.Clear()
	namespace := "lcp:v1:test-middle-sys:model:caller"

	// Parent has system instruction inserted in the middle of conversation
	parent := []CanonicalTurn{
		{Role: "user", Parts: []CanonicalPart{{Kind: "text", Value: "start user"}}},
		{Role: "assistant", Parts: []CanonicalPart{{Kind: "text", Value: "start ack"}}},
		{Role: "system", Parts: []CanonicalPart{{Kind: "text", Value: "middle developer directive"}}},
		{Role: "user", Parts: []CanonicalPart{{Kind: "text", Value: "step 3"}}},
		{Role: "assistant", Parts: []CanonicalPart{{Kind: "text", Value: "step 3 ack"}}},
	}
	parentRes := matcher.BindWithResult(namespace, parent, "auth-middle-sys")

	// Candidate A: does NOT have the middle developer directive -> REJECT
	candWithout := []CanonicalTurn{
		{Role: "user", Parts: []CanonicalPart{{Kind: "text", Value: "summary without middle sys"}}},
		{Role: "user", Parts: []CanonicalPart{{Kind: "text", Value: "step 3"}}},
		{Role: "assistant", Parts: []CanonicalPart{{Kind: "text", Value: "step 3 ack"}}},
		{Role: "user", Parts: []CanonicalPart{{Kind: "text", Value: "step 4"}}},
	}
	if _, ok := matcher.Match(namespace, candWithout); ok {
		t.Fatal("candidate missing middle system directive must be rejected")
	}

	// Candidate B: HAS the identical middle developer directive -> MATCH
	candWith := []CanonicalTurn{
		{Role: "user", Parts: []CanonicalPart{{Kind: "text", Value: "summary with middle sys"}}},
		{Role: "system", Parts: []CanonicalPart{{Kind: "text", Value: "middle developer directive"}}},
		{Role: "user", Parts: []CanonicalPart{{Kind: "text", Value: "step 3"}}},
		{Role: "assistant", Parts: []CanonicalPart{{Kind: "text", Value: "step 3 ack"}}},
		{Role: "user", Parts: []CanonicalPart{{Kind: "text", Value: "step 4"}}},
	}
	matchWith, okWith := matcher.Match(namespace, candWith)
	if !okWith {
		t.Fatal("candidate with matching middle system directive must match")
	}
	if matchWith.ParentSessionID != parentRes.SessionID {
		t.Fatalf("parentSessionID = %q, want %q", matchWith.ParentSessionID, parentRes.SessionID)
	}
}

func TestMerklePrefixMatcherCompactionLongSessionTouchEnvironmentUpdate(t *testing.T) {
	t.Parallel()

	matcher := NewMerklePrefixMatcher(time.Hour)
	defer matcher.Clear()
	namespace := "lcp:v1:test-long-touch-env:model:caller"

	// 1. Initial 1100-turn conversation without system instructions
	totalTurns := 1100
	initialTexts := make([]string, totalTurns)
	for i := 0; i < totalTurns; i++ {
		initialTexts[i] = fmt.Sprintf("initial-turn-%d-text", i)
	}
	initialTurns := turnsFromTexts(initialTexts...)
	parentRes := matcher.BindWithResult(namespace, initialTurns, "auth-long-env")

	// 2. Conversation continues past 1024 turns and appends a new developer/system instruction in later turns
	updatedTurns := make([]CanonicalTurn, 0, totalTurns+3)
	updatedTurns = append(updatedTurns, initialTurns...)
	updatedTurns = append(updatedTurns, CanonicalTurn{
		Role:  "system",
		Parts: []CanonicalPart{{Kind: "text", Value: "Appended mid-conversation developer directive"}},
	})
	updatedTurns = append(updatedTurns, CanonicalTurn{
		Role:  "user",
		Parts: []CanonicalPart{{Kind: "text", Value: "turn 1101"}},
	})
	updatedTurns = append(updatedTurns, CanonicalTurn{
		Role:  "assistant",
		Parts: []CanonicalPart{{Kind: "text", Value: "turn 1101 ack"}},
	})

	// Touch updates the long trajectory with both new tail turns and the updated environment digest
	if !matcher.Touch(namespace, updatedTurns, "auth-long-env") {
		t.Fatal("Touch failed on updated long conversation")
	}

	// 3a. Compacted continuation candidate preserving the new system instruction + tail turns: MUST MATCH
	candMatching := []CanonicalTurn{
		{Role: "user", Parts: []CanonicalPart{{Kind: "text", Value: "summary of turns 0..1095"}}},
		{Role: "system", Parts: []CanonicalPart{{Kind: "text", Value: "Appended mid-conversation developer directive"}}},
		{Role: "user", Parts: []CanonicalPart{{Kind: "text", Value: "turn 1101"}}},
		{Role: "assistant", Parts: []CanonicalPart{{Kind: "text", Value: "turn 1101 ack"}}},
		{Role: "user", Parts: []CanonicalPart{{Kind: "text", Value: "turn 1102"}}},
	}
	match, ok := matcher.Match(namespace, candMatching)
	if !ok {
		t.Fatal("expected candidate with updated environment digest to match")
	}
	if match.ParentSessionID != parentRes.SessionID {
		t.Fatalf("parentSessionID = %q, want %q", match.ParentSessionID, parentRes.SessionID)
	}

	// 3b. Stale candidate without the updated system instruction: MUST BE REJECTED
	candStale := []CanonicalTurn{
		{Role: "user", Parts: []CanonicalPart{{Kind: "text", Value: "summary of turns 0..1095"}}},
		{Role: "user", Parts: []CanonicalPart{{Kind: "text", Value: "turn 1101"}}},
		{Role: "assistant", Parts: []CanonicalPart{{Kind: "text", Value: "turn 1101 ack"}}},
		{Role: "user", Parts: []CanonicalPart{{Kind: "text", Value: "turn 1102"}}},
	}
	if _, okStale := matcher.Match(namespace, candStale); okStale {
		t.Fatal("stale candidate missing the updated system directive must be rejected")
	}
}

func TestMerklePrefixMatcherCompactionSystemPromptRemovalViaTouch(t *testing.T) {
	t.Parallel()

	matcher := NewMerklePrefixMatcher(time.Hour)
	defer matcher.Clear()
	namespace := "lcp:v1:test-sys-removal:model:caller"

	// 1. Initial 1100-turn session without system instructions
	totalTurns := 1100
	initialTexts := make([]string, totalTurns)
	for i := 0; i < totalTurns; i++ {
		initialTexts[i] = fmt.Sprintf("sys-rem-turn-%d-text", i)
	}
	initialTurns := turnsFromTexts(initialTexts...)

	// 2. Initial state includes an appended mid-conversation developer directive at turn 1100
	withSysTurns := make([]CanonicalTurn, 0, totalTurns+1)
	withSysTurns = append(withSysTurns, initialTurns...)
	withSysTurns = append(withSysTurns, CanonicalTurn{
		Role:  "system",
		Parts: []CanonicalPart{{Kind: "text", Value: "Temporary developer instruction"}},
	})
	parentRes := matcher.BindWithResult(namespace, withSysTurns, "auth-sys-rem")

	// 3. Conversation continues past 1024 turns and DROPS the temporary developer instruction (empty envDigest)
	withoutSysTurns := make([]CanonicalTurn, 0, totalTurns+2)
	withoutSysTurns = append(withoutSysTurns, initialTurns...)
	withoutSysTurns = append(withoutSysTurns, CanonicalTurn{
		Role:  "user",
		Parts: []CanonicalPart{{Kind: "text", Value: "turn 1101"}},
	})
	withoutSysTurns = append(withoutSysTurns, CanonicalTurn{
		Role:  "assistant",
		Parts: []CanonicalPart{{Kind: "text", Value: "turn 1101 ack"}},
	})

	if !matcher.Touch(namespace, withoutSysTurns, "auth-sys-rem") {
		t.Fatal("Touch failed on updated turns with system instruction removed")
	}

	// 4a. Candidate WITHOUT system prompt: MUST MATCH (envDigest matches updated empty state)
	candNoSys := []CanonicalTurn{
		{Role: "user", Parts: []CanonicalPart{{Kind: "text", Value: "summary of turns 0..1095"}}},
		{Role: "user", Parts: []CanonicalPart{{Kind: "text", Value: "turn 1101"}}},
		{Role: "assistant", Parts: []CanonicalPart{{Kind: "text", Value: "turn 1101 ack"}}},
		{Role: "user", Parts: []CanonicalPart{{Kind: "text", Value: "turn 1102"}}},
	}
	match, ok := matcher.Match(namespace, candNoSys)
	if !ok {
		t.Fatal("expected candidate without system prompt to match updated state")
	}
	if match.ParentSessionID != parentRes.SessionID {
		t.Fatalf("parentSessionID = %q, want %q", match.ParentSessionID, parentRes.SessionID)
	}

	// 4b. Stale candidate with the old temporary system prompt: MUST BE REJECTED
	candWithOldSys := []CanonicalTurn{
		{Role: "system", Parts: []CanonicalPart{{Kind: "text", Value: "Temporary developer instruction"}}},
		{Role: "user", Parts: []CanonicalPart{{Kind: "text", Value: "summary of turns 0..1095"}}},
		{Role: "user", Parts: []CanonicalPart{{Kind: "text", Value: "turn 1101"}}},
		{Role: "assistant", Parts: []CanonicalPart{{Kind: "text", Value: "turn 1101 ack"}}},
		{Role: "user", Parts: []CanonicalPart{{Kind: "text", Value: "turn 1102"}}},
	}
	if _, okOld := matcher.Match(namespace, candWithOldSys); okOld {
		t.Fatal("stale candidate with old system prompt must be rejected")
	}
}

func TestMerklePrefixMatcherCompactionPreservingInitialPrefix(t *testing.T) {
	t.Parallel()

	matcher := NewMerklePrefixMatcher(time.Hour)
	defer matcher.Clear()
	namespace := "lcp:v1:test-prefix-compaction:model:caller"

	// Parent session with system turn + 4 turns [Sys, A, B, C, D]
	parent := []CanonicalTurn{
		{Role: "system", Parts: []CanonicalPart{{Kind: "text", Value: "System instruction directive"}}},
		{Role: "user", Parts: []CanonicalPart{{Kind: "text", Value: "turn A"}}},
		{Role: "assistant", Parts: []CanonicalPart{{Kind: "text", Value: "ack B"}}},
		{Role: "user", Parts: []CanonicalPart{{Kind: "text", Value: "turn C"}}},
		{Role: "assistant", Parts: []CanonicalPart{{Kind: "text", Value: "ack D"}}},
	}
	parentRes := matcher.BindWithResult(namespace, parent, "auth-parent-prefix")

	// Compacted continuation preserves system turn (prefix length 1), summarizes A-B, preserves C-D, and appends E
	// Under naive fork logic, prefix length 1 would be falsely classified as a divergent fork.
	// Compaction tail matching must recognize it as in-place compaction continuation.
	compacted := []CanonicalTurn{
		{Role: "system", Parts: []CanonicalPart{{Kind: "text", Value: "System instruction directive"}}},
		{Role: "user", Parts: []CanonicalPart{{Kind: "text", Value: "summary of turns A and B"}}},
		{Role: "user", Parts: []CanonicalPart{{Kind: "text", Value: "turn C"}}},
		{Role: "assistant", Parts: []CanonicalPart{{Kind: "text", Value: "ack D"}}},
		{Role: "user", Parts: []CanonicalPart{{Kind: "text", Value: "turn E"}}},
	}

	match, ok := matcher.Match(namespace, compacted)
	if !ok {
		t.Fatal("expected match across compaction preserving initial system prefix")
	}
	if match.AuthID != "auth-parent-prefix" {
		t.Fatalf("authID = %q, want auth-parent-prefix", match.AuthID)
	}
	if match.ParentSessionID != parentRes.SessionID {
		t.Fatalf("parentSessionID = %q, want %q", match.ParentSessionID, parentRes.SessionID)
	}
	if !match.IsCompaction {
		t.Fatal("expected IsCompaction = true")
	}
	if match.IsFork {
		t.Fatal("compaction preserving initial prefix must NOT be classified as fork")
	}
	if match.NodeKind != "compaction" {
		t.Fatalf("nodeKind = %q, want compaction", match.NodeKind)
	}
	if match.SessionID == match.ParentSessionID {
		t.Fatalf("sessionID must be distinct from parentSessionID: got %q", match.SessionID)
	}
}

func TestMerklePrefixMatcherCompactionMultiToolBatchTrailingTurns(t *testing.T) {
	t.Parallel()

	matcher := NewMerklePrefixMatcher(time.Hour)
	defer matcher.Clear()
	namespace := "lcp:v1:test-multi-tool:model:caller"

	// Parent sequence [A, B, C, D]
	parent := turnsFromTexts("msgA", "msgB", "msgC", "msgD")
	parentRes := matcher.BindWithResult(namespace, parent, "auth-multi-tool")

	// Compacted sequence preserving C, D, followed by 6 appended turns (multiple tool calls/results + prompt)
	compacted := turnsFromTexts(
		"compacted summary",
		"msgC",
		"msgD",
		"tool_call_1",
		"tool_result_1",
		"tool_call_2",
		"tool_result_2",
		"tool_call_3",
		"tool_result_3",
		"assistant_final_prompt",
	)

	match, ok := matcher.Match(namespace, compacted)
	if !ok {
		t.Fatal("expected match for compaction continuation with 7+ trailing tool turns")
	}
	if match.ParentSessionID != parentRes.SessionID {
		t.Fatalf("parentSessionID = %q, want %q", match.ParentSessionID, parentRes.SessionID)
	}
	if !match.IsCompaction || match.IsFork {
		t.Fatalf("expected (IsCompaction=true, IsFork=false), got (%v, %v)", match.IsCompaction, match.IsFork)
	}
}

func TestMerklePrefixMatcherCompactionPreservingUserPrefix(t *testing.T) {
	t.Parallel()

	matcher := NewMerklePrefixMatcher(time.Hour)
	defer matcher.Clear()
	namespace := "lcp:v1:test-user-prefix:model:caller"

	// Parent session [UserA, UserB, UserC, UserD] (turn 0 is a user message)
	parent := turnsFromTexts("userA", "userB", "userC", "userD")
	parentRes := matcher.BindWithResult(namespace, parent, "auth-user-prefix")

	// Compacted continuation preserves turn 0 ("userA"), summarizes B, preserves C-D, and appends E
	compacted := turnsFromTexts("userA", "summary of turn B", "userC", "userD", "userE")
	match, ok := matcher.Match(namespace, compacted)
	if !ok {
		t.Fatal("expected match for compaction preserving user turn 0")
	}
	if match.ParentSessionID != parentRes.SessionID {
		t.Fatalf("parentSessionID = %q, want %q", match.ParentSessionID, parentRes.SessionID)
	}
	if match.SessionID == match.ParentSessionID {
		t.Fatalf("sessionID must be distinct from parentSessionID: got %q", match.SessionID)
	}
	if !match.IsCompaction || match.IsFork {
		t.Fatalf("expected (IsCompaction=true, IsFork=false), got (%v, %v)", match.IsCompaction, match.IsFork)
	}
}

func TestMerklePrefixMatcherSingleTurnTruncation(t *testing.T) {
	t.Parallel()

	matcher := NewMerklePrefixMatcher(time.Hour)
	defer matcher.Clear()
	namespace := "lcp:v1:test-single-trunc:model:caller"

	// Parent [A, B, C]
	parent := turnsFromTexts("turnA", "turnB", "turnC")
	parentRes := matcher.BindWithResult(namespace, parent, "auth-single-trunc")

	// Candidate [B, C, D] (only 1 turn, turnA, dropped)
	truncated := turnsFromTexts("turnB", "turnC", "turnD")
	match, ok := matcher.Match(namespace, truncated)
	if !ok {
		t.Fatal("expected match for single-turn sliding window truncation [A, B, C] -> [B, C, D]")
	}
	if match.ParentSessionID != parentRes.SessionID {
		t.Fatalf("parentSessionID = %q, want %q", match.ParentSessionID, parentRes.SessionID)
	}
	if match.SessionID == match.ParentSessionID {
		t.Fatalf("sessionID must be distinct from parentSessionID: got %q", match.SessionID)
	}
	if !match.IsCompaction || match.IsFork {
		t.Fatalf("expected (IsCompaction=true, IsFork=false), got (%v, %v)", match.IsCompaction, match.IsFork)
	}
}

func TestMerklePrefixMatcherConsecutiveCompactionSharedTailLineageResolution(t *testing.T) {
	t.Parallel()

	matcher := NewMerklePrefixMatcher(time.Hour)
	defer matcher.Clear()
	namespace := "lcp:v1:test-consec-comp:model:caller"

	// 1. Initial parent session [A, B, C, D]
	sess1 := turnsFromTexts("turnA", "turnB", "turnC", "turnD")
	res1 := matcher.BindWithResult(namespace, sess1, "auth-root")

	// 2. First compaction continuation: [Summary1, C, D]
	sess2 := turnsFromTexts("summary-1", "turnC", "turnD")
	res2 := matcher.BindWithResult(namespace, sess2, "auth-root")
	if res2.ParentSessionID != res1.SessionID {
		t.Fatalf("first compaction parent = %q, want %q", res2.ParentSessionID, res1.SessionID)
	}

	// 3. Second compaction continuation: [Summary2, C, D, E]
	// Both sess1 and sess2 share tail [turnC, turnD] and are active in the namespace.
	// Because sess2 is the direct descendant of sess1 on the same conversation trunk,
	// the matcher must resolve the ambiguity in favor of the leaf session sess2.
	sess3 := turnsFromTexts("summary-2", "turnC", "turnD", "turnE")
	match3, ok3 := matcher.Match(namespace, sess3)
	if !ok3 {
		t.Fatal("expected match for consecutive compaction sharing tail with ancestor")
	}
	if match3.ParentSessionID != res2.SessionID {
		t.Fatalf("second compaction parent = %q, want leaf session %q", match3.ParentSessionID, res2.SessionID)
	}
	if match3.SessionID == match3.ParentSessionID {
		t.Fatalf("sessionID must be distinct from parentSessionID: got %q", match3.SessionID)
	}
	if !match3.IsCompaction || match3.IsFork {
		t.Fatalf("expected (IsCompaction=true, IsFork=false), got (%v, %v)", match3.IsCompaction, match3.IsFork)
	}
}

func TestMerklePrefixMatcherCompactionAmbiguityWithAncestorAndUnrelatedCompetitor(t *testing.T) {
	t.Parallel()

	matcher := NewMerklePrefixMatcher(time.Hour)
	defer matcher.Clear()
	namespace := "lcp:v1:test-comp-ambig-unrel:model:caller"

	// 1. Ancestor A [turnA, turnB, turnC, turnD]
	sessA := turnsFromTexts("turnA", "turnB", "turnC", "turnD")
	resA := matcher.BindWithResult(namespace, sessA, "auth-A")

	// 2. Descendant A_child [summary-A, turnC, turnD]
	sessAChild := turnsFromTexts("summary-A", "turnC", "turnD")
	resAChild := matcher.BindWithResult(namespace, sessAChild, "auth-A")
	if resAChild.ParentSessionID != resA.SessionID {
		t.Fatalf("A_child parent = %q, want %q", resAChild.ParentSessionID, resA.SessionID)
	}

	// 3. Completely unrelated session R [unrel1, unrel2, turnC, turnD]
	sessR := turnsFromTexts("unrel1", "unrel2", "turnC", "turnD")
	matcher.BindWithResult(namespace, sessR, "auth-R")

	// 4. Candidate [summary-new, turnC, turnD, turnE]
	// Matches A, A_child, and R with overlap 2.
	// A is ancestor of A_child, leaving A_child and R as surviving leaves.
	// Because A_child and R are distinct leaves, this must be safely rejected due to ambiguity.
	cand := turnsFromTexts("summary-new", "turnC", "turnD", "turnE")
	if _, ok := matcher.Match(namespace, cand); ok {
		t.Fatal("expected candidate matching both descendant leaf and unrelated competitor to be rejected")
	}
}

func TestMerklePrefixMatcherLongCandidateWithDivergentHeadRejected(t *testing.T) {
	t.Parallel()

	matcher := NewMerklePrefixMatcher(time.Hour)
	defer matcher.Clear()
	namespace := "lcp:v1:test-long-unrelated:model:caller"

	// Parent session [A, B, C, D]
	parent := turnsFromTexts("turnA", "turnB", "turnC", "turnD")
	matcher.BindWithResult(namespace, parent, "auth-parent")

	// Unrelated long candidate with 40 turns: [Q0 ... Q37, C, D]
	// Shares tail [turnC, turnD], but has 38 non-matching turns preceding the tail.
	// Must NOT be treated as compaction continuation.
	unrelTexts := make([]string, 0, 40)
	for i := 0; i < 38; i++ {
		unrelTexts = append(unrelTexts, fmt.Sprintf("unrelated-turn-%d", i))
	}
	unrelTexts = append(unrelTexts, "turnC", "turnD")
	cand := turnsFromTexts(unrelTexts...)

	if _, ok := matcher.Match(namespace, cand); ok {
		t.Fatal("unrelated 40-turn session sharing only 2 trailing turns must be rejected")
	}
}

func BenchmarkMerklePrefixMatcherMatch_100Turns(b *testing.B) {
	matcher := NewMerklePrefixMatcher(time.Hour)
	texts := make([]string, 100)
	for i := 0; i < 100; i++ {
		texts[i] = fmt.Sprintf("turn-%d content for long conversation benchmark", i)
	}
	turns := turnsFromTexts(texts...)
	matcher.Bind("lcp:v1:benchmark:model:caller", turns, "auth-a")
	b.ReportAllocs()
	for b.Loop() {
		_, _ = matcher.Match("lcp:v1:benchmark:model:caller", turns)
	}
}

func TestMerklePrefixMatcherUnbindSessionBeforePreservesLineage(t *testing.T) {
	t.Parallel()

	matcher := NewMerklePrefixMatcher(time.Hour)
	defer matcher.Clear()
	namespace := "lcp:v1:test-unbind-lineage:model:caller"

	// 1. Bind parent conversation trajectory.
	parentTurns := turnsFromTexts("p1", "p2", "p3", "p4", "p5", "p6")
	parentRes := matcher.BindWithResult(namespace, parentTurns, "auth-1")
	if parentRes.SessionID == "" {
		t.Fatal("expected non-empty parent session ID")
	}

	// 2. Bind compacted continuation and extend it by one turn.
	comp1 := turnsFromTexts("summary-of-p1-p3", "p4", "p5", "p6", "c1")
	comp1Res := matcher.BindWithResult(namespace, comp1, "auth-1")
	if !comp1Res.IsCompaction || comp1Res.ParentSessionID != parentRes.SessionID {
		t.Fatalf("comp1 bind = %+v, want compaction with parent %q", comp1Res, parentRes.SessionID)
	}
	comp2 := turnsFromTexts("summary-of-p1-p3", "p4", "p5", "p6", "c1", "c2")
	fps2, min2, tails2, env2 := matcher.PrepareExt(comp2)
	if !matcher.TouchFingerprintsWithSessionID(namespace, fps2, tails2, env2, min2, "auth-1", comp1Res.SessionID) {
		t.Fatal("expected TouchFingerprintsWithSessionID to bind comp2")
	}

	// 3. Stale UnbindSessionBefore with older generation must not unbind comp2.
	if matcher.UnbindSessionBefore(namespace, comp1Res.SessionID, "auth-1", comp1Res.AccessNumber) {
		// comp1 has generation == comp1Res.AccessNumber so it may unbind, while comp2 remains bound.
	}
	if latest, okLatest := matcher.PeekLatestSessionBinding(comp1Res.SessionID); !okLatest || latest.AuthID != "auth-1" {
		t.Fatalf("comp2 should remain bound after stale-generation unbind: (%+v, %v)", latest, okLatest)
	}

	// 4. Match comp3 (extending comp2), then unbind at the current access generation.
	comp3 := turnsFromTexts("summary-of-p1-p3", "p4", "p5", "p6", "c1", "c2", "c3")
	matchBefore, okBefore := matcher.Match(namespace, comp3)
	if !okBefore || matchBefore.SessionID != comp1Res.SessionID || matchBefore.PrefixLength != len(comp2) {
		t.Fatalf("match before unbind = (%+v, %v), want session=%q prefix=%d", matchBefore, okBefore, comp1Res.SessionID, len(comp2))
	}
	if !matcher.UnbindSessionBefore(namespace, comp1Res.SessionID, "auth-1", matchBefore.AccessNumber) {
		t.Fatal("expected UnbindSessionBefore to unbind session at current generation")
	}

	// 5. Route bindings are cleared for read-only session lookups (keepalive must not route).
	if _, okLatest := matcher.PeekLatestSessionBinding(comp1Res.SessionID); okLatest {
		t.Fatal("PeekLatestSessionBinding should report unbound after UnbindSessionBefore")
	}
	if authIDs, _, okLookup := matcher.LookupSession(comp1Res.SessionID); okLookup || len(authIDs) != 0 {
		t.Fatalf("LookupSession after unbind = (%v, %v), want empty/false", authIDs, okLookup)
	}
	if authIDs, _, okPeek := matcher.PeekSession(comp1Res.SessionID); okPeek || len(authIDs) != 0 {
		t.Fatalf("PeekSession after unbind = (%v, %v), want empty/false", authIDs, okPeek)
	}

	// 6. Prefix lineage and compaction identity remain intact with PreviousAuthID preserved.
	matchAfter, okAfter := matcher.Match(namespace, comp3)
	if !okAfter {
		t.Fatal("expected comp3 to keep matching preserved lineage after UnbindSessionBefore")
	}
	if matchAfter.AuthID != "" {
		t.Fatalf("matchAfter.AuthID = %q, want empty", matchAfter.AuthID)
	}
	if matchAfter.PreviousAuthID != "auth-1" {
		t.Fatalf("matchAfter.PreviousAuthID = %q, want auth-1", matchAfter.PreviousAuthID)
	}
	if matchAfter.SessionID != comp1Res.SessionID {
		t.Fatalf("matchAfter.SessionID = %q, want %q", matchAfter.SessionID, comp1Res.SessionID)
	}
	if matchAfter.ParentSessionID != parentRes.SessionID {
		t.Fatalf("matchAfter.ParentSessionID = %q, want %q", matchAfter.ParentSessionID, parentRes.SessionID)
	}
	if !matchAfter.IsCompaction || matchAfter.PrefixLength != len(comp2) {
		t.Fatalf("matchAfter = %+v, want IsCompaction=true PrefixLength=%d", matchAfter, len(comp2))
	}

	// 7. Rebinding to the same auth keeps CrossAccount=false; rebinding to a different auth sets CrossAccount=true.
	fps3, min3, tails3, env3 := matcher.PrepareExt(comp3)
	sameBind := matcher.BindFingerprintsWithSessionID(namespace, fps3, tails3, env3, min3, "auth-1", matchAfter.SessionID)
	if sameBind.SessionID != comp1Res.SessionID || sameBind.CrossAccount {
		t.Fatalf("same-auth rebind = %+v, want session=%q CrossAccount=false", sameBind, comp1Res.SessionID)
	}
	if !matcher.UnbindSessionBefore(namespace, comp1Res.SessionID, "auth-1", sameBind.AccessNumber) {
		t.Fatal("expected second UnbindSessionBefore to succeed")
	}
	otherBind := matcher.BindFingerprintsWithSessionID(namespace, fps3, tails3, env3, min3, "auth-2", comp1Res.SessionID)
	if otherBind.SessionID != comp1Res.SessionID || !otherBind.CrossAccount {
		t.Fatalf("cross-auth rebind = %+v, want session=%q CrossAccount=true", otherBind, comp1Res.SessionID)
	}

	// 8. If auth-2 is later unbound while an older trajectory still points to auth-1,
	// PeekLatestSessionBinding must report unbound rather than falling back to stale auth-1.
	comp4 := turnsFromTexts("summary-of-p1-p3", "p4", "p5", "p6", "c1", "c2", "c3", "c4")
	fps4, min4, tails4, env4 := matcher.PrepareExt(comp4)
	matcher.BindFingerprintsWithSessionID(namespace, fps2, tails2, env2, min2, "auth-1", comp1Res.SessionID)
	latestBind := matcher.BindFingerprintsWithSessionID(namespace, fps4, tails4, env4, min4, "auth-2", comp1Res.SessionID)
	if !matcher.UnbindSessionBefore(namespace, comp1Res.SessionID, "auth-2", latestBind.AccessNumber) {
		t.Fatal("expected UnbindSessionBefore(auth-2) to succeed")
	}
	if latest, okLatest := matcher.PeekLatestSessionBinding(comp1Res.SessionID); okLatest {
		t.Fatalf("PeekLatestSessionBinding fell back to stale older auth after latest auth unbound: %+v", latest)
	}
	if authIDs, _, okLookup := matcher.LookupSession(comp1Res.SessionID); okLookup || len(authIDs) != 0 {
		t.Fatalf("LookupSession fell back to stale older auth after latest auth unbound: (%v, %v)", authIDs, okLookup)
	}

	// Rebinding a newer trajectory must not be invalidated if an older unbound group is later matched.
	comp5 := turnsFromTexts("summary-of-p1-p3", "p4", "p5", "p6", "c1", "c2", "c3", "c4", "c5")
	fps5, min5, tails5, env5 := matcher.PrepareExt(comp5)
	matcher.BindFingerprintsWithSessionID(namespace, fps5, tails5, env5, min5, "auth-3", comp1Res.SessionID)
	// Mutating Match on older unbound comp4 bumps comp4.lastAccessNumber but must NOT invalidate auth-3.
	_, _ = matcher.Match(namespace, comp4)
	if latest, okLatest := matcher.PeekLatestSessionBinding(comp1Res.SessionID); !okLatest || latest.AuthID != "auth-3" {
		t.Fatalf("PeekLatestSessionBinding after matching older unbound group = (%+v, %v), want auth-3", latest, okLatest)
	}

	// 9. Touching an unbound group with a different auth must mark CrossAccount=true.
	matcher2 := NewMerklePrefixMatcher(time.Hour)
	defer matcher2.Clear()
	root := turnsFromTexts("t1", "t2")
	fpsRoot, minRoot, tailsRoot, envRoot := matcher2.PrepareExt(root)
	rootRes := matcher2.BindFingerprintsWithContext(namespace, fpsRoot, tailsRoot, envRoot, minRoot, "auth-a")
	if !matcher2.UnbindSessionBefore(namespace, rootRes.SessionID, "auth-a", rootRes.AccessNumber) {
		t.Fatal("expected UnbindSessionBefore(auth-a) to succeed")
	}
	if !matcher2.TouchFingerprintsWithSessionID(namespace, fpsRoot, tailsRoot, envRoot, minRoot, "auth-b", rootRes.SessionID) {
		t.Fatal("expected TouchFingerprintsWithSessionID(auth-b) on unbound group to succeed")
	}
	if latest, okLatest := matcher2.PeekLatestSessionBinding(rootRes.SessionID); !okLatest || latest.AuthID != "auth-b" || !latest.CrossAccount {
		t.Fatalf("PeekLatestSessionBinding after cross-auth touch on unbound group = (%+v, %v), want auth-b CrossAccount=true", latest, okLatest)
	}
}

func TestMerklePrefixMatcherCompactionSessionIDStableAcrossTurnGrowth(t *testing.T) {
	t.Parallel()

	t.Run("head_summary_compaction", func(t *testing.T) {
		t.Parallel()
		matcher := NewMerklePrefixMatcher(time.Hour)
		defer matcher.Clear()
		namespace := "lcp:v1:test-comp-stable-head:model:caller"

		parent := []CanonicalTurn{
			{Role: "system", Parts: []CanonicalPart{{Kind: "text", Value: "sys"}}},
			{Role: "user", Parts: []CanonicalPart{{Kind: "text", Value: "u1"}}},
			{Role: "assistant", Parts: []CanonicalPart{{Kind: "text", Value: "a1"}}},
			{Role: "user", Parts: []CanonicalPart{{Kind: "text", Value: "u2"}}},
			{Role: "assistant", Parts: []CanonicalPart{{Kind: "text", Value: "a2"}}},
			{Role: "user", Parts: []CanonicalPart{{Kind: "text", Value: "u3"}}},
			{Role: "assistant", Parts: []CanonicalPart{{Kind: "text", Value: "a3"}}},
		}
		parentRes := matcher.BindWithResult(namespace, parent, "auth-1")

		compShort := []CanonicalTurn{
			{Role: "system", Parts: []CanonicalPart{{Kind: "text", Value: "sys"}}},
			{Role: "user", Parts: []CanonicalPart{{Kind: "text", Value: "summary-A"}}},
			{Role: "user", Parts: []CanonicalPart{{Kind: "text", Value: "u3"}}},
			{Role: "assistant", Parts: []CanonicalPart{{Kind: "text", Value: "a3"}}},
			{Role: "user", Parts: []CanonicalPart{{Kind: "text", Value: "u4"}}},
		}
		compLong := append(append([]CanonicalTurn(nil), compShort...),
			CanonicalTurn{Role: "assistant", Parts: []CanonicalPart{{Kind: "text", Value: "a4"}}},
			CanonicalTurn{Role: "user", Parts: []CanonicalPart{{Kind: "text", Value: "u5"}}},
		)
		compDifferentSummary := []CanonicalTurn{
			{Role: "system", Parts: []CanonicalPart{{Kind: "text", Value: "sys"}}},
			{Role: "user", Parts: []CanonicalPart{{Kind: "text", Value: "summary-B"}}},
			{Role: "user", Parts: []CanonicalPart{{Kind: "text", Value: "u3"}}},
			{Role: "assistant", Parts: []CanonicalPart{{Kind: "text", Value: "a3"}}},
			{Role: "user", Parts: []CanonicalPart{{Kind: "text", Value: "u4"}}},
		}

		mShort, okShort := matcher.Peek(namespace, compShort)
		mLong, okLong := matcher.Peek(namespace, compLong)
		mDiff, okDiff := matcher.Peek(namespace, compDifferentSummary)
		if !okShort || !okLong || !okDiff {
			t.Fatalf("expected all compaction matches to succeed: short=%v long=%v diff=%v", okShort, okLong, okDiff)
		}
		if mShort.ParentSessionID != parentRes.SessionID || mLong.ParentSessionID != parentRes.SessionID {
			t.Fatalf("unexpected parent session IDs: short=%q long=%q want=%q", mShort.ParentSessionID, mLong.ParentSessionID, parentRes.SessionID)
		}
		if mShort.SessionID != mLong.SessionID {
			t.Fatalf("head compaction sessionID drifted across turn growth: short=%q long=%q", mShort.SessionID, mLong.SessionID)
		}
		if mShort.SessionID == mDiff.SessionID {
			t.Fatalf("distinct compaction summaries collided on sessionID %q", mShort.SessionID)
		}
	})

	t.Run("mid_conversation_compaction_preserving_initial_prefix", func(t *testing.T) {
		t.Parallel()
		matcher := NewMerklePrefixMatcher(time.Hour)
		defer matcher.Clear()
		namespace := "lcp:v1:test-comp-stable-mid:model:caller"

		parent := []CanonicalTurn{
			{Role: "system", Parts: []CanonicalPart{{Kind: "text", Value: "sys"}}},
			{Role: "user", Parts: []CanonicalPart{{Kind: "text", Value: "keep-u0"}}},
			{Role: "assistant", Parts: []CanonicalPart{{Kind: "text", Value: "keep-a0"}}},
			{Role: "user", Parts: []CanonicalPart{{Kind: "text", Value: "drop-u1"}}},
			{Role: "assistant", Parts: []CanonicalPart{{Kind: "text", Value: "drop-a1"}}},
			{Role: "user", Parts: []CanonicalPart{{Kind: "text", Value: "tail-u2"}}},
			{Role: "assistant", Parts: []CanonicalPart{{Kind: "text", Value: "tail-a2"}}},
		}
		matcher.BindWithResult(namespace, parent, "auth-1")

		midShort := []CanonicalTurn{
			{Role: "system", Parts: []CanonicalPart{{Kind: "text", Value: "sys"}}},
			{Role: "user", Parts: []CanonicalPart{{Kind: "text", Value: "keep-u0"}}},
			{Role: "assistant", Parts: []CanonicalPart{{Kind: "text", Value: "keep-a0"}}},
			{Role: "user", Parts: []CanonicalPart{{Kind: "text", Value: "mid-summary-1"}}},
			{Role: "user", Parts: []CanonicalPart{{Kind: "text", Value: "tail-u2"}}},
			{Role: "assistant", Parts: []CanonicalPart{{Kind: "text", Value: "tail-a2"}}},
			{Role: "user", Parts: []CanonicalPart{{Kind: "text", Value: "new-u3"}}},
		}
		midLong := append(append([]CanonicalTurn(nil), midShort...),
			CanonicalTurn{Role: "assistant", Parts: []CanonicalPart{{Kind: "text", Value: "new-a3"}}},
			CanonicalTurn{Role: "user", Parts: []CanonicalPart{{Kind: "text", Value: "new-u4"}}},
		)
		midOther := []CanonicalTurn{
			{Role: "system", Parts: []CanonicalPart{{Kind: "text", Value: "sys"}}},
			{Role: "user", Parts: []CanonicalPart{{Kind: "text", Value: "keep-u0"}}},
			{Role: "assistant", Parts: []CanonicalPart{{Kind: "text", Value: "keep-a0"}}},
			{Role: "user", Parts: []CanonicalPart{{Kind: "text", Value: "mid-summary-2"}}},
			{Role: "user", Parts: []CanonicalPart{{Kind: "text", Value: "tail-u2"}}},
			{Role: "assistant", Parts: []CanonicalPart{{Kind: "text", Value: "tail-a2"}}},
			{Role: "user", Parts: []CanonicalPart{{Kind: "text", Value: "new-u3"}}},
		}

		mShort, okShort := matcher.Peek(namespace, midShort)
		mLong, okLong := matcher.Peek(namespace, midLong)
		mOther, okOther := matcher.Peek(namespace, midOther)
		if !okShort || !okLong || !okOther {
			t.Fatalf("expected all mid-compaction matches to succeed: short=%v long=%v other=%v", okShort, okLong, okOther)
		}
		if mShort.SessionID != mLong.SessionID {
			t.Fatalf("mid compaction sessionID drifted across turn growth: short=%q long=%q", mShort.SessionID, mLong.SessionID)
		}
		if mShort.SessionID == mOther.SessionID {
			t.Fatalf("distinct mid-compaction summaries collided on sessionID %q", mShort.SessionID)
		}
	})
}

func TestExtractCanonicalTurnsEmptyTextBesideGeminiToolPart(t *testing.T) {
	t.Parallel()

	withEmptyCall := []byte(`{"contents":[{"role":"user","parts":[{"text":"read a.go"}]},{"role":"model","parts":[{"text":"","functionCall":{"name":"read_file","args":{"path":"a.go"}}}]}]}`)
	withoutEmptyCall := []byte(`{"contents":[{"role":"user","parts":[{"text":"read a.go"}]},{"role":"model","parts":[{"functionCall":{"name":"read_file","args":{"path":"a.go"}}}]}]}`)

	turnsWithEmpty := ExtractCanonicalTurns(sdktranslator.FormatGemini, withEmptyCall)
	turnsWithoutEmpty := ExtractCanonicalTurns(sdktranslator.FormatGemini, withoutEmptyCall)
	if len(turnsWithEmpty) != 2 || len(turnsWithoutEmpty) != 2 {
		t.Fatalf("turn counts mismatch: withEmpty=%d (%#v), withoutEmpty=%d (%#v)", len(turnsWithEmpty), turnsWithEmpty, len(turnsWithoutEmpty), turnsWithoutEmpty)
	}
	if len(turnsWithEmpty[1].Parts) != 1 || turnsWithEmpty[1].Parts[0].Kind != "tool:function_call" {
		t.Fatalf("unexpected assistant parts with empty text: %#v", turnsWithEmpty[1].Parts)
	}
	if FastTurnFingerprint(turnsWithEmpty[1]) != FastTurnFingerprint(turnsWithoutEmpty[1]) {
		t.Fatalf("empty text beside functionCall changed fingerprint: %s != %s", FastTurnFingerprint(turnsWithEmpty[1]), FastTurnFingerprint(turnsWithoutEmpty[1]))
	}

	withEmptyResp := []byte(`{"contents":[{"role":"user","parts":[{"text":"","functionResponse":{"name":"read_file","response":{"ok":true}}}]}]}`)
	withoutEmptyResp := []byte(`{"contents":[{"role":"user","parts":[{"functionResponse":{"name":"read_file","response":{"ok":true}}}]}]}`)
	respWithEmpty := ExtractCanonicalTurns(sdktranslator.FormatGemini, withEmptyResp)
	respWithoutEmpty := ExtractCanonicalTurns(sdktranslator.FormatGemini, withoutEmptyResp)
	if len(respWithEmpty) != 1 || len(respWithoutEmpty) != 1 {
		t.Fatalf("functionResponse turn counts mismatch: withEmpty=%d withoutEmpty=%d", len(respWithEmpty), len(respWithoutEmpty))
	}
	if FastTurnFingerprint(respWithEmpty[0]) != FastTurnFingerprint(respWithoutEmpty[0]) {
		t.Fatalf("empty text beside functionResponse changed fingerprint: %s != %s", FastTurnFingerprint(respWithEmpty[0]), FastTurnFingerprint(respWithoutEmpty[0]))
	}

	combined := []byte(`{"contents":[{"role":"model","parts":[{"text":"calling tool","functionCall":{"name":"read_file","args":{"path":"a.go"}}}]}]}`)
	separate := []byte(`{"contents":[{"role":"model","parts":[{"text":"calling tool"},{"functionCall":{"name":"read_file","args":{"path":"a.go"}}}]}]}`)
	combinedTurns := ExtractCanonicalTurns(sdktranslator.FormatGemini, combined)
	separateTurns := ExtractCanonicalTurns(sdktranslator.FormatGemini, separate)
	if len(combinedTurns) != 1 || len(combinedTurns[0].Parts) != 2 {
		t.Fatalf("expected non-empty text and functionCall to both be preserved: %#v", combinedTurns)
	}
	if FastTurnFingerprint(combinedTurns[0]) != FastTurnFingerprint(separateTurns[0]) {
		t.Fatalf("non-empty text beside functionCall differed from separate parts: %s != %s", FastTurnFingerprint(combinedTurns[0]), FastTurnFingerprint(separateTurns[0]))
	}

	sigOnlyEmptyText := []byte(`{"contents":[{"role":"user","parts":[{"text":"hello"}]},{"role":"model","parts":[{"text":"","thoughtSignature":"sig-only"}]}]}`)
	sigOnlyTurns := ExtractCanonicalTurns(sdktranslator.FormatGemini, sigOnlyEmptyText)
	if len(sigOnlyTurns) != 1 {
		t.Fatalf("empty text with only thoughtSignature should be dropped, got %#v", sigOnlyTurns)
	}
}

func TestFastTurnFingerprintStripsVolatileThoughtSignatureMetadata(t *testing.T) {
	t.Parallel()

	baseCall := []byte(`{"contents":[{"role":"model","parts":[{"functionCall":{"name":"read_file","args":{"path":"a.go"}}}]}]}`)
	variants := []struct {
		name    string
		payload []byte
	}{
		{
			name:    "camelCase thoughtSignature",
			payload: []byte(`{"contents":[{"role":"model","parts":[{"functionCall":{"name":"read_file","args":{"path":"a.go"}},"thoughtSignature":"sig-abc-123"}]}]}`),
		},
		{
			name:    "snake_case thought_signature",
			payload: []byte(`{"contents":[{"role":"model","parts":[{"functionCall":{"name":"read_file","args":{"path":"a.go"}},"thought_signature":"sig-xyz-456"}]}]}`),
		},
		{
			name:    "extra_content google thoughtSignature",
			payload: []byte(`{"contents":[{"role":"model","parts":[{"functionCall":{"name":"read_file","args":{"path":"a.go"}},"extra_content":{"google":{"thoughtSignature":"sig-extra-1"}}}]}]}`),
		},
		{
			name:    "extra_content google thought_signature",
			payload: []byte(`{"contents":[{"role":"model","parts":[{"functionCall":{"name":"read_file","args":{"path":"a.go"}},"extra_content":{"google":{"thought_signature":"sig-extra-2"}}}]}]}`),
		},
		{
			name:    "empty text plus thoughtSignature",
			payload: []byte(`{"contents":[{"role":"model","parts":[{"text":"","functionCall":{"name":"read_file","args":{"path":"a.go"}},"thoughtSignature":"sig-combo"}]}]}`),
		},
		{
			name:    "duplicate thoughtSignature keys",
			payload: []byte(`{"contents":[{"role":"model","parts":[{"functionCall":{"name":"read_file","args":{"path":"a.go"}},"thoughtSignature":"sig-dup-1","thoughtSignature":"sig-dup-2","thought_signature":"sig-dup-3"}]}]}`),
		},
	}

	baseTurns := ExtractCanonicalTurns(sdktranslator.FormatGemini, baseCall)
	if len(baseTurns) != 1 {
		t.Fatalf("unexpected base turns: %#v", baseTurns)
	}
	baseFP := FastTurnFingerprint(baseTurns[0])

	for _, tc := range variants {
		turns := ExtractCanonicalTurns(sdktranslator.FormatGemini, tc.payload)
		if len(turns) != 1 {
			t.Fatalf("%s: unexpected turn count %d: %#v", tc.name, len(turns), turns)
		}
		if got := FastTurnFingerprint(turns[0]); got != baseFP {
			t.Fatalf("%s: fingerprint = %s, want %s (part=%#v)", tc.name, got, baseFP, turns[0].Parts)
		}
	}

	// Verify >16 KiB tool call parts also strip volatile signature metadata before sampling/hashing.
	largeArg := strings.Repeat("x", 20*1024)
	largeUnsigned := []byte(fmt.Sprintf(`{"contents":[{"role":"model","parts":[{"functionCall":{"name":"write_file","args":{"content":%q}}}]}]}`, largeArg))
	largeSigned := []byte(fmt.Sprintf(`{"contents":[{"role":"model","parts":[{"functionCall":{"name":"write_file","args":{"content":%q}},"thoughtSignature":"volatile-large-sig"}]}]}`, largeArg))
	largeUnsignedTurns := ExtractCanonicalTurns(sdktranslator.FormatGemini, largeUnsigned)
	largeSignedTurns := ExtractCanonicalTurns(sdktranslator.FormatGemini, largeSigned)
	if FastTurnFingerprint(largeUnsignedTurns[0]) != FastTurnFingerprint(largeSignedTurns[0]) {
		t.Fatalf("large functionCall fingerprint changed with thoughtSignature")
	}

	// Verify Gemini functionResponse also strips volatile signature metadata.
	respUnsigned := []byte(`{"contents":[{"role":"user","parts":[{"functionResponse":{"name":"read_file","response":{"ok":true}}}]}]}`)
	respSigned := []byte(`{"contents":[{"role":"user","parts":[{"functionResponse":{"name":"read_file","response":{"ok":true}},"thoughtSignature":"resp-sig"}]}]}`)
	if FastTurnFingerprint(ExtractCanonicalTurns(sdktranslator.FormatGemini, respUnsigned)[0]) !=
		FastTurnFingerprint(ExtractCanonicalTurns(sdktranslator.FormatGemini, respSigned)[0]) {
		t.Fatalf("functionResponse fingerprint changed with thoughtSignature")
	}

	// Verify non-signature metadata under extra_content.google is preserved while signatures are stripped.
	metaWithoutSig := []byte(`{"contents":[{"role":"model","parts":[{"functionCall":{"name":"read_file","args":{"path":"a.go"}},"extra_content":{"google":{"trace_id":"keep-me"}}}]}]}`)
	metaWithSig := []byte(`{"contents":[{"role":"model","parts":[{"functionCall":{"name":"read_file","args":{"path":"a.go"}},"extra_content":{"google":{"thought_signature":"drop-me","trace_id":"keep-me"}}}]}]}`)
	metaFP := FastTurnFingerprint(ExtractCanonicalTurns(sdktranslator.FormatGemini, metaWithoutSig)[0])
	if got := FastTurnFingerprint(ExtractCanonicalTurns(sdktranslator.FormatGemini, metaWithSig)[0]); got != metaFP {
		t.Fatalf("extra_content non-signature metadata + signature mismatch: got %s, want %s", got, metaFP)
	}
	if metaFP == baseFP {
		t.Fatalf("non-signature extra_content metadata was unexpectedly stripped")
	}

	// Verify OpenAI tool_calls extra_content.google.thought_signature is stripped.
	openAIUnsigned := []byte(`{"messages":[{"role":"assistant","tool_calls":[{"id":"call_1","type":"function","function":{"name":"lookup","arguments":"{}"}}]}]}`)
	openAISigned := []byte(`{"messages":[{"role":"assistant","tool_calls":[{"id":"call_1","type":"function","function":{"name":"lookup","arguments":"{}"},"extra_content":{"google":{"thought_signature":"sig-openai"}}}]}]}`)
	if FastTurnFingerprint(ExtractCanonicalTurns(sdktranslator.FormatOpenAI, openAIUnsigned)[0]) !=
		FastTurnFingerprint(ExtractCanonicalTurns(sdktranslator.FormatOpenAI, openAISigned)[0]) {
		t.Fatalf("OpenAI tool_call fingerprint changed with extra_content.google.thought_signature")
	}

	// Verify Matcher prefix match succeeds without false fork when thoughtSignature is scrubbed on follow-up.
	matcher := NewMerklePrefixMatcher(time.Hour)
	ns := "lcp:v1:gemini:test:sig"
	turn1 := []byte(`{"contents":[{"role":"user","parts":[{"text":"read a.go"}]},{"role":"model","parts":[{"functionCall":{"name":"read_file","args":{"path":"a.go"}},"thoughtSignature":"sig-turn1"}]}]}`)
	turn2 := []byte(`{"contents":[{"role":"user","parts":[{"text":"read a.go"}]},{"role":"model","parts":[{"functionCall":{"name":"read_file","args":{"path":"a.go"}}}]},{"role":"user","parts":[{"functionResponse":{"name":"read_file","response":{"content":"ok"}}}]}]}`)
	matcher.Bind(ns, ExtractCanonicalTurns(sdktranslator.FormatGemini, turn1), "auth-1")
	match, ok := matcher.Match(ns, ExtractCanonicalTurns(sdktranslator.FormatGemini, turn2))
	if !ok || match.AuthID != "auth-1" || match.PrefixLength != 2 || match.IsFork {
		t.Fatalf("expected non-fork prefix match of length 2 after signature scrubbing, got ok=%v match=%+v", ok, match)
	}
}

func TestFastTurnFingerprintLargeSystemPromptVariableLengthTimestamp(t *testing.T) {
	t.Parallel()

	base := strings.Repeat("System prompt instructions for large context payload. ", 400) // > 16 KiB

	// Tail timestamps with different byte lengths ("Z" vs ".123456Z" vs ".123456+08:00").
	promptTail1 := base + "\nTimestamp: 2026-08-28T12:00:00Z\n"
	promptTail2 := base + "\nTimestamp: 2026-08-28T12:00:00.123456Z\n"
	promptTail3 := base + "\nTimestamp: 2026-08-28T12:00:00.123456+08:00\n"

	for _, tc := range []struct {
		name   string
		format sdktranslator.Format
		wrap   func(string) []byte
	}{
		{
			name:   "openai",
			format: sdktranslator.FormatOpenAI,
			wrap: func(s string) []byte {
				return []byte(fmt.Sprintf(`{"messages":[{"role":"system","content":%q},{"role":"user","content":"hello"}]}`, s))
			},
		},
		{
			name:   "gemini",
			format: sdktranslator.FormatGemini,
			wrap: func(s string) []byte {
				return []byte(fmt.Sprintf(`{"systemInstruction":{"parts":[{"text":%q}]},"contents":[{"role":"user","parts":[{"text":"hello"}]}]}`, s))
			},
		},
	} {
		t1 := ExtractCanonicalTurns(tc.format, tc.wrap(promptTail1))
		t2 := ExtractCanonicalTurns(tc.format, tc.wrap(promptTail2))
		t3 := ExtractCanonicalTurns(tc.format, tc.wrap(promptTail3))
		if len(t1) != 2 || len(t2) != 2 || len(t3) != 2 {
			t.Fatalf("%s: unexpected turn counts: %d %d %d", tc.name, len(t1), len(t2), len(t3))
		}
		if !t1[0].Parts[0].Sampled || !t2[0].Parts[0].Sampled || !t3[0].Parts[0].Sampled {
			t.Fatalf("%s: expected large system prompts to be sampled", tc.name)
		}
		if t1[0].Parts[0].OriginalSize != t2[0].Parts[0].OriginalSize || t1[0].Parts[0].OriginalSize != t3[0].Parts[0].OriginalSize {
			t.Fatalf("%s: normalized OriginalSize differed across variable-length timestamps: %d vs %d vs %d",
				tc.name, t1[0].Parts[0].OriginalSize, t2[0].Parts[0].OriginalSize, t3[0].Parts[0].OriginalSize)
		}
		fp1 := FastTurnFingerprint(t1[0])
		fp2 := FastTurnFingerprint(t2[0])
		fp3 := FastTurnFingerprint(t3[0])
		if fp1 != fp2 || fp1 != fp3 {
			t.Fatalf("%s: large system prompt fingerprints differed across variable-length tail timestamps:\nfp1=%s (size=%d)\nfp2=%s (size=%d)\nfp3=%s (size=%d)",
				tc.name, fp1, t1[0].Parts[0].OriginalSize, fp2, t2[0].Parts[0].OriginalSize, fp3, t3[0].Parts[0].OriginalSize)
		}
	}

	// Head timestamps with different byte lengths should not shift sparseSample offsets either.
	promptHead1 := "Timestamp: 2026-08-28T12:00:00Z\n" + base
	promptHead2 := "Timestamp: 2026-08-28T12:00:00.987654321+08:00\n" + base
	h1 := ExtractCanonicalTurns(sdktranslator.FormatOpenAI, []byte(fmt.Sprintf(`{"messages":[{"role":"system","content":%q}]}`, promptHead1)))
	h2 := ExtractCanonicalTurns(sdktranslator.FormatOpenAI, []byte(fmt.Sprintf(`{"messages":[{"role":"system","content":%q}]}`, promptHead2)))
	if FastTurnFingerprint(h1[0]) != FastTurnFingerprint(h2[0]) {
		t.Fatalf("large system prompt fingerprints differed across variable-length head timestamps: size1=%d size2=%d",
			h1[0].Parts[0].OriginalSize, h2[0].Parts[0].OriginalSize)
	}

	// Distinct normalized lengths with identical sparse samples (e.g. 20 KiB vs 24 KiB of 'A') must stay distinguishable.
	sys20K := ExtractCanonicalTurns(sdktranslator.FormatOpenAI, []byte(fmt.Sprintf(`{"messages":[{"role":"system","content":%q}]}`, strings.Repeat("A", 20*1024))))
	sys24K := ExtractCanonicalTurns(sdktranslator.FormatOpenAI, []byte(fmt.Sprintf(`{"messages":[{"role":"system","content":%q}]}`, strings.Repeat("A", 24*1024))))
	if sys20K[0].Parts[0].Value != sys24K[0].Parts[0].Value {
		t.Fatalf("expected identical sparse samples for repeated-char system prompts")
	}
	if FastTurnFingerprint(sys20K[0]) == FastTurnFingerprint(sys24K[0]) {
		t.Fatalf("distinct normalized system prompt lengths collided in FastTurnFingerprint")
	}
	if EnvironmentDigest(sys20K) == EnvironmentDigest(sys24K) {
		t.Fatalf("distinct normalized system prompt lengths collided in EnvironmentDigest")
	}
}

func TestExtractCanonicalTurnsIgnoresProtoJSONNullFields(t *testing.T) {
	t.Parallel()

	baseGemini := []byte(`{"contents":[{"role":"user","parts":[{"text":"hello"}]}]}`)
	baseTurns := ExtractCanonicalTurns(sdktranslator.FormatGemini, baseGemini)
	if len(baseTurns) != 1 {
		t.Fatalf("unexpected base turns: %#v", baseTurns)
	}
	baseFP := FastTurnFingerprint(baseTurns[0])

	t.Run("null systemInstruction does not emit null turn or shift LCP prefix", func(t *testing.T) {
		t.Parallel()
		withNullSys := []byte(`{"systemInstruction":null,"contents":[{"role":"user","parts":[{"text":"hello"}]}]}`)
		turns := ExtractCanonicalTurns(sdktranslator.FormatGemini, withNullSys)
		if len(turns) != 1 {
			t.Fatalf("expected 1 turn when systemInstruction is null, got %d: %#v", len(turns), turns)
		}
		if turns[0].Role != "user" || FastTurnFingerprint(turns[0]) != baseFP {
			t.Fatalf("null systemInstruction altered turn or fingerprint: %#v", turns[0])
		}

		matcher := NewMerklePrefixMatcher(time.Hour)
		ns := "lcp:v1:gemini:null-system"
		matcher.Bind(ns, baseTurns, "auth-1")
		match, ok := matcher.Match(ns, turns)
		if !ok || match.AuthID != "auth-1" || match.PrefixLength != 1 || match.IsFork {
			t.Fatalf("expected non-fork prefix match with systemInstruction:null, got ok=%v match=%+v", ok, match)
		}
	})

	t.Run("null systemInstruction falls back to system_instruction", func(t *testing.T) {
		t.Parallel()
		snakeOnly := []byte(`{"system_instruction":{"parts":[{"text":"Be helpful"}]},"contents":[{"role":"user","parts":[{"text":"hello"}]}]}`)
		withNullCamel := []byte(`{"systemInstruction":null,"system_instruction":{"parts":[{"text":"Be helpful"}]},"contents":[{"role":"user","parts":[{"text":"hello"}]}]}`)
		wantTurns := ExtractCanonicalTurns(sdktranslator.FormatGemini, snakeOnly)
		gotTurns := ExtractCanonicalTurns(sdktranslator.FormatGemini, withNullCamel)
		if len(gotTurns) != len(wantTurns) || len(gotTurns) != 2 {
			t.Fatalf("expected 2 turns, got %d (want %d): %#v", len(gotTurns), len(wantTurns), gotTurns)
		}
		for i := range wantTurns {
			if gotTurns[i].Role != wantTurns[i].Role || FastTurnFingerprint(gotTurns[i]) != FastTurnFingerprint(wantTurns[i]) {
				t.Fatalf("turn %d mismatch: got=%#v want=%#v", i, gotTurns[i], wantTurns[i])
			}
		}
	})

	t.Run("null cachedContent falls back to cached_content", func(t *testing.T) {
		t.Parallel()
		snakeOnly := []byte(`{"cached_content":"cachedContents/abc","contents":[{"role":"user","parts":[{"text":"hello"}]}]}`)
		withNullCamel := []byte(`{"cachedContent":null,"cached_content":"cachedContents/abc","contents":[{"role":"user","parts":[{"text":"hello"}]}]}`)
		wantTurns := ExtractCanonicalTurns(sdktranslator.FormatGemini, snakeOnly)
		gotTurns := ExtractCanonicalTurns(sdktranslator.FormatGemini, withNullCamel)
		if len(gotTurns) != len(wantTurns) || len(gotTurns) != 2 {
			t.Fatalf("expected 2 turns, got %d (want %d): %#v", len(gotTurns), len(wantTurns), gotTurns)
		}
		if FastTurnFingerprint(gotTurns[0]) != FastTurnFingerprint(wantTurns[0]) {
			t.Fatalf("cached_content fallback turn mismatch: got=%#v want=%#v", gotTurns[0], wantTurns[0])
		}
	})

	t.Run("null parts and null part elements are ignored", func(t *testing.T) {
		t.Parallel()
		withNullParts := []byte(`{"contents":[{"role":"user","parts":null},{"role":"user","parts":[null,{"text":"hello"}]}]}`)
		turns := ExtractCanonicalTurns(sdktranslator.FormatGemini, withNullParts)
		if len(turns) != 1 {
			t.Fatalf("expected 1 turn after ignoring null parts, got %d: %#v", len(turns), turns)
		}
		if FastTurnFingerprint(turns[0]) != baseFP {
			t.Fatalf("null parts changed fingerprint: got=%#v want=%#v", turns[0], baseTurns[0])
		}
	})

	t.Run("null contents unwraps nested request and null request does not clobber root", func(t *testing.T) {
		t.Parallel()
		nullContentsWithReq := []byte(`{"contents":null,"request":{"contents":[{"role":"user","parts":[{"text":"hello"}]}]}}`)
		turns := ExtractCanonicalTurns(sdktranslator.FormatGemini, nullContentsWithReq)
		if len(turns) != 1 || FastTurnFingerprint(turns[0]) != baseFP {
			t.Fatalf("expected unwrapped request turn when contents is null, got %#v", turns)
		}

		nullReqWithSys := []byte(`{"request":null,"systemInstruction":{"parts":[{"text":"Be helpful"}]}}`)
		sysTurns := ExtractCanonicalTurns(sdktranslator.FormatGemini, nullReqWithSys)
		if len(sysTurns) != 1 || sysTurns[0].Role != "system" {
			t.Fatalf("expected system turn preserved when request is null, got %#v", sysTurns)
		}
	})

	t.Run("null systemInstruction does not mis-infer format as Gemini", func(t *testing.T) {
		t.Parallel()
		openAIWithNullSys := []byte(`{"systemInstruction":null,"messages":[{"role":"user","content":"hello"}]}`)
		turns := ExtractCanonicalTurns("", openAIWithNullSys)
		if len(turns) != 1 || turns[0].Role != "user" || FastTurnFingerprint(turns[0]) != baseFP {
			t.Fatalf("expected OpenAI messages turn when systemInstruction is null, got %#v", turns)
		}
	})

	t.Run("interactions null system_instruction falls back to systemInstruction", func(t *testing.T) {
		t.Parallel()
		payload := []byte(`{"system_instruction":null,"systemInstruction":"Be helpful","input":"hello"}`)
		turns := ExtractCanonicalTurns(sdktranslator.FormatInteractions, payload)
		if len(turns) != 2 || turns[0].Role != "system" || turns[1].Role != "user" {
			t.Fatalf("expected system + user turns for interactions fallback, got %#v", turns)
		}
		if len(turns[0].Parts) != 1 || turns[0].Parts[0].Value != "Be helpful" {
			t.Fatalf("unexpected system turn parts: %#v", turns[0].Parts)
		}
	})

	t.Run("null tool and media fields on text part do not misclassify part", func(t *testing.T) {
		t.Parallel()
		payload := []byte(`{"contents":[{"role":"user","parts":[{"text":"hello","functionCall":null,"inlineData":null}]}]}`)
		turns := ExtractCanonicalTurns(sdktranslator.FormatGemini, payload)
		if len(turns) != 1 || len(turns[0].Parts) != 1 || turns[0].Parts[0].Kind != "text" || FastTurnFingerprint(turns[0]) != baseFP {
			t.Fatalf("expected plain text part when tool/media fields are null, got %#v", turns)
		}
	})

	t.Run("trailing null beyond maxCanonicalPartsPerTurn does not trigger truncation marker", func(t *testing.T) {
		t.Parallel()
		var exact, withTrailingNull strings.Builder
		exact.WriteString(`{"contents":[{"role":"user","parts":[`)
		withTrailingNull.WriteString(`{"contents":[{"role":"user","parts":[`)
		for i := 0; i < maxCanonicalPartsPerTurn; i++ {
			if i > 0 {
				exact.WriteByte(',')
				withTrailingNull.WriteByte(',')
			}
			part := fmt.Sprintf(`{"text":"p-%d"}`, i)
			exact.WriteString(part)
			withTrailingNull.WriteString(part)
		}
		exact.WriteString(`]}]}`)
		withTrailingNull.WriteString(`,null]}]}`)

		exactTurns := ExtractCanonicalTurns(sdktranslator.FormatGemini, []byte(exact.String()))
		nullTurns := ExtractCanonicalTurns(sdktranslator.FormatGemini, []byte(withTrailingNull.String()))
		if len(exactTurns) != 1 || len(nullTurns) != 1 {
			t.Fatalf("unexpected turn counts: exact=%d withNull=%d", len(exactTurns), len(nullTurns))
		}
		if len(nullTurns[0].Parts) != maxCanonicalPartsPerTurn {
			t.Fatalf("trailing null created extra/truncation part: len=%d last=%#v", len(nullTurns[0].Parts), nullTurns[0].Parts[len(nullTurns[0].Parts)-1])
		}
		if FastTurnFingerprint(exactTurns[0]) != FastTurnFingerprint(nullTurns[0]) {
			t.Fatalf("trailing null beyond maxCanonicalPartsPerTurn changed LCP fingerprint")
		}
	})
}

func TestExtractCanonicalTurnsGeminiOmittedRoleDefaultsToUser(t *testing.T) {
	t.Parallel()

	explicitUser := []byte(`{"contents":[{"role":"user","parts":[{"text":"hello"}]}]}`)
	baseTurns := ExtractCanonicalTurns(sdktranslator.FormatGemini, explicitUser)
	if len(baseTurns) != 1 {
		t.Fatalf("unexpected base turns: %#v", baseTurns)
	}
	baseFP := FastTurnFingerprint(baseTurns[0])

	cases := []struct {
		name    string
		payload []byte
	}{
		{
			name:    "omitted role",
			payload: []byte(`{"contents":[{"parts":[{"text":"hello"}]}]}`),
		},
		{
			name:    "empty string role",
			payload: []byte(`{"contents":[{"role":"","parts":[{"text":"hello"}]}]}`),
		},
		{
			name:    "null role",
			payload: []byte(`{"contents":[{"role":null,"parts":[{"text":"hello"}]}]}`),
		},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			turns := ExtractCanonicalTurns(sdktranslator.FormatGemini, tc.payload)
			if len(turns) != 1 {
				t.Fatalf("expected 1 turn, got %d: %#v", len(turns), turns)
			}
			if turns[0].Role != "user" {
				t.Fatalf("role = %q, want user", turns[0].Role)
			}
			if FastTurnFingerprint(turns[0]) != baseFP {
				t.Fatalf("fingerprint mismatch for %s: got=%s want=%s", tc.name, FastTurnFingerprint(turns[0]), baseFP)
			}
		})
	}
}

func TestFastTurnFingerprintStripsCamelCaseExtraContentAndMediaThoughtSignatures(t *testing.T) {
	t.Parallel()

	t.Run("tool parts strip camelCase extraContent signatures while preserving sibling metadata", func(t *testing.T) {
		t.Parallel()
		baseCall := []byte(`{"contents":[{"role":"model","parts":[{"functionCall":{"name":"read_file","args":{"path":"a.go"}}}]}]}`)
		baseFP := FastTurnFingerprint(ExtractCanonicalTurns(sdktranslator.FormatGemini, baseCall)[0])

		variants := []struct {
			name    string
			payload []byte
		}{
			{
				name:    "extraContent google thoughtSignature",
				payload: []byte(`{"contents":[{"role":"model","parts":[{"functionCall":{"name":"read_file","args":{"path":"a.go"}},"extraContent":{"google":{"thoughtSignature":"sig-camel-1"}}}]}]}`),
			},
			{
				name:    "extraContent google thought_signature",
				payload: []byte(`{"contents":[{"role":"model","parts":[{"functionCall":{"name":"read_file","args":{"path":"a.go"}},"extraContent":{"google":{"thought_signature":"sig-camel-2"}}}]}]}`),
			},
			{
				name:    "extraContent direct thoughtSignature",
				payload: []byte(`{"contents":[{"role":"model","parts":[{"functionCall":{"name":"read_file","args":{"path":"a.go"}},"extraContent":{"thoughtSignature":"sig-camel-3"}}]}]}`),
			},
		}
		for _, tc := range variants {
			got := FastTurnFingerprint(ExtractCanonicalTurns(sdktranslator.FormatGemini, tc.payload)[0])
			if got != baseFP {
				t.Fatalf("%s: fingerprint = %s, want %s", tc.name, got, baseFP)
			}
		}

		metaWithoutSig := []byte(`{"contents":[{"role":"model","parts":[{"functionCall":{"name":"read_file","args":{"path":"a.go"}},"extraContent":{"google":{"trace_id":"keep-me"}}}]}]}`)
		metaWithSig := []byte(`{"contents":[{"role":"model","parts":[{"functionCall":{"name":"read_file","args":{"path":"a.go"}},"extraContent":{"google":{"thoughtSignature":"drop-me","trace_id":"keep-me"}}}]}]}`)
		metaFP := FastTurnFingerprint(ExtractCanonicalTurns(sdktranslator.FormatGemini, metaWithoutSig)[0])
		if got := FastTurnFingerprint(ExtractCanonicalTurns(sdktranslator.FormatGemini, metaWithSig)[0]); got != metaFP {
			t.Fatalf("extraContent sibling metadata mismatch: got %s, want %s", got, metaFP)
		}
		if metaFP == baseFP {
			t.Fatalf("non-signature extraContent metadata was unexpectedly stripped")
		}

		openAIUnsigned := []byte(`{"messages":[{"role":"assistant","tool_calls":[{"id":"call_1","type":"function","function":{"name":"lookup","arguments":"{}"}}]}]}`)
		openAISigned := []byte(`{"messages":[{"role":"assistant","tool_calls":[{"id":"call_1","type":"function","function":{"name":"lookup","arguments":"{}"},"extraContent":{"google":{"thoughtSignature":"sig-openai-camel"}}}]}]}`)
		if FastTurnFingerprint(ExtractCanonicalTurns(sdktranslator.FormatOpenAI, openAIUnsigned)[0]) !=
			FastTurnFingerprint(ExtractCanonicalTurns(sdktranslator.FormatOpenAI, openAISigned)[0]) {
			t.Fatalf("OpenAI tool_call fingerprint changed with extraContent.google.thoughtSignature")
		}
	})

	t.Run("media parts strip thoughtSignature and extraContent signatures", func(t *testing.T) {
		t.Parallel()
		inlineBase := []byte(`{"contents":[{"role":"model","parts":[{"inlineData":{"mimeType":"image/png","data":"RklOQUxfSU1BR0U="}}]}]}`)
		inlineBaseFP := FastTurnFingerprint(ExtractCanonicalTurns(sdktranslator.FormatGemini, inlineBase)[0])

		inlineVariants := []struct {
			name    string
			payload []byte
		}{
			{
				name:    "inlineData thoughtSignature",
				payload: []byte(`{"contents":[{"role":"model","parts":[{"inlineData":{"mimeType":"image/png","data":"RklOQUxfSU1BR0U="},"thoughtSignature":"EjQKDg=="}]}]}`),
			},
			{
				name:    "inlineData thought_signature",
				payload: []byte(`{"contents":[{"role":"model","parts":[{"inlineData":{"mimeType":"image/png","data":"RklOQUxfSU1BR0U="},"thought_signature":"sig-snake"}]}]}`),
			},
			{
				name:    "inlineData extraContent google thoughtSignature",
				payload: []byte(`{"contents":[{"role":"model","parts":[{"inlineData":{"mimeType":"image/png","data":"RklOQUxfSU1BR0U="},"extraContent":{"google":{"thoughtSignature":"sig-extra"}}}]}]}`),
			},
		}
		for _, tc := range inlineVariants {
			got := FastTurnFingerprint(ExtractCanonicalTurns(sdktranslator.FormatGemini, tc.payload)[0])
			if got != inlineBaseFP {
				t.Fatalf("%s: fingerprint = %s, want %s", tc.name, got, inlineBaseFP)
			}
		}

		fileBase := []byte(`{"contents":[{"role":"model","parts":[{"fileData":{"mimeType":"image/png","fileUri":"gs://bucket/a.png"}}]}]}`)
		fileSigned := []byte(`{"contents":[{"role":"model","parts":[{"fileData":{"mimeType":"image/png","fileUri":"gs://bucket/a.png"},"thoughtSignature":"sig-file"}]}]}`)
		if FastTurnFingerprint(ExtractCanonicalTurns(sdktranslator.FormatGemini, fileBase)[0]) !=
			FastTurnFingerprint(ExtractCanonicalTurns(sdktranslator.FormatGemini, fileSigned)[0]) {
			t.Fatalf("fileData media part fingerprint changed with thoughtSignature")
		}

		largeImg := strings.Repeat("QUJD", 5*1024)
		largeUnsigned := []byte(fmt.Sprintf(`{"contents":[{"role":"model","parts":[{"inlineData":{"mimeType":"image/png","data":%q}}]}]}`, largeImg))
		largeSigned := []byte(fmt.Sprintf(`{"contents":[{"role":"model","parts":[{"inlineData":{"mimeType":"image/png","data":%q},"thoughtSignature":"sig-large-img"}]}]}`, largeImg))
		if FastTurnFingerprint(ExtractCanonicalTurns(sdktranslator.FormatGemini, largeUnsigned)[0]) !=
			FastTurnFingerprint(ExtractCanonicalTurns(sdktranslator.FormatGemini, largeSigned)[0]) {
			t.Fatalf("large media part fingerprint changed with thoughtSignature")
		}

		// Pretty-printed/spaced large media part must produce identical fingerprints with or without volatile signatures.
		largeSpacedUnsigned := []byte(fmt.Sprintf(`{ "contents": [ { "role": "model", "parts": [ { "inlineData": { "mimeType": "image/png", "data": %q } } ] } ] }`, largeImg))
		largeSpacedSigned := []byte(fmt.Sprintf(`{ "contents": [ { "role": "model", "parts": [ { "inlineData": { "mimeType": "image/png", "data": %q }, "thoughtSignature": "sig-large-spaced" } ] } ] }`, largeImg))
		if FastTurnFingerprint(ExtractCanonicalTurns(sdktranslator.FormatGemini, largeSpacedUnsigned)[0]) !=
			FastTurnFingerprint(ExtractCanonicalTurns(sdktranslator.FormatGemini, largeSpacedSigned)[0]) {
			t.Fatalf("spaced large media part fingerprint changed with thoughtSignature")
		}

		largeSpacedMetaUnsigned := []byte(fmt.Sprintf(`{ "contents": [ { "role": "model", "parts": [ { "inlineData": { "mimeType": "image/png", "data": %q }, "extraContent": { "google": { "trace_id": "keep" } } } ] } ] }`, largeImg))
		largeSpacedMetaSigned := []byte(fmt.Sprintf(`{ "contents": [ { "role": "model", "parts": [ { "inlineData": { "mimeType": "image/png", "data": %q }, "extraContent": { "google": { "thoughtSignature": "drop", "trace_id": "keep" } } } ] } ] }`, largeImg))
		if FastTurnFingerprint(ExtractCanonicalTurns(sdktranslator.FormatGemini, largeSpacedMetaUnsigned)[0]) !=
			FastTurnFingerprint(ExtractCanonicalTurns(sdktranslator.FormatGemini, largeSpacedMetaSigned)[0]) {
			t.Fatalf("spaced large media part with extraContent metadata changed fingerprint with thoughtSignature")
		}

		execBase := []byte(`{"contents":[{"role":"model","parts":[{"executableCode":{"language":"PYTHON","code":"print(1)"}}]}]}`)
		execSigned := []byte(`{"contents":[{"role":"model","parts":[{"executableCode":{"language":"PYTHON","code":"print(1)"},"thoughtSignature":"sig-code"}]}]}`)
		if FastTurnFingerprint(ExtractCanonicalTurns(sdktranslator.FormatGemini, execBase)[0]) !=
			FastTurnFingerprint(ExtractCanonicalTurns(sdktranslator.FormatGemini, execSigned)[0]) {
			t.Fatalf("generic Gemini JSON part fingerprint changed with thoughtSignature")
		}
	})
}

func turnsFromTexts(values ...string) []CanonicalTurn {
	turns := make([]CanonicalTurn, 0, len(values))
	for _, value := range values {
		turns = append(turns, CanonicalTurn{
			Role: "user",
			Parts: []CanonicalPart{{
				Kind:  "text",
				Value: value,
			}},
		})
	}
	return turns
}

func TestMerklePrefixMatcherRemoveFingerprintsBeforePreservesFailedOwner(t *testing.T) {
	t.Parallel()

	matcher := NewMerklePrefixMatcher(time.Hour)
	defer matcher.Clear()
	namespace := "lcp:v1:test-failed-owner:model:caller"
	turns := turnsFromTexts("sys", "first-user-turn")
	res := matcher.BindWithResult(namespace, turns, "auth-a")
	fps, minLen, _, _ := matcher.PrepareExt(turns)
	if !matcher.RemoveFingerprintsBefore(namespace, fps, "auth-a", res.AccessNumber) {
		t.Fatal("expected RemoveFingerprintsBefore to remove the sole prefix group")
	}
	if owner, ok := matcher.FailedOwner(namespace, fps, minLen); !ok || owner != "auth-a" {
		t.Fatalf("FailedOwner after RemoveFingerprintsBefore = (%q, %v), want (auth-a, true)", owner, ok)
	}

	// Rebinding and then manually releasing the session clears failed owner while keeping released history.
	rebound := matcher.BindWithResult(namespace, turns, "auth-b")
	if owner, ok := matcher.FailedOwner(namespace, fps, minLen); ok || owner != "" {
		t.Fatalf("FailedOwner after rebind = (%q, %v), want empty", owner, ok)
	}
	if removed := matcher.InvalidateSession(rebound.SessionID); removed != 1 {
		t.Fatalf("InvalidateSession removed = %d, want 1", removed)
	}
	if owner, ok := matcher.FailedOwner(namespace, fps, minLen); ok || owner != "" {
		t.Fatalf("FailedOwner after InvalidateSession = (%q, %v), want empty", owner, ok)
	}
	if prev, _, hasReleased := matcher.ReleasedHistory(namespace, fps, minLen); !hasReleased || prev != "auth-b" {
		t.Fatalf("ReleasedHistory after InvalidateSession = (%q, %v), want (auth-b, true)", prev, hasReleased)
	}
}

func TestMerklePrefixMatcherFailedOwnerExpiresWithTTL(t *testing.T) {
	t.Parallel()

	base := time.Date(2026, time.January, 1, 12, 0, 0, 0, time.UTC)
	var nowNano atomic.Int64
	nowNano.Store(base.UnixNano())
	clock := func() time.Time { return time.Unix(0, nowNano.Load()).UTC() }

	matcher := NewMerklePrefixMatcherWithConfig(MerklePrefixMatcherConfig{
		TTL:     10 * time.Minute,
		NowFunc: clock,
	})
	defer matcher.Clear()

	namespace := "lcp:v1:test-failed-owner-ttl:model:caller"
	turns := turnsFromTexts("sys", "first-user-turn")
	res := matcher.BindWithResult(namespace, turns, "auth-a")
	fps, minLen, _, _ := matcher.PrepareExt(turns)
	if !matcher.RemoveFingerprintsBefore(namespace, fps, "auth-a", res.AccessNumber) {
		t.Fatal("expected RemoveFingerprintsBefore to remove prefix group")
	}

	nowNano.Store(base.Add(5 * time.Minute).UnixNano())
	if owner, ok := matcher.FailedOwner(namespace, fps, minLen); !ok || owner != "auth-a" {
		t.Fatalf("FailedOwner before TTL = (%q, %v), want (auth-a, true)", owner, ok)
	}

	nowNano.Store(base.Add(10 * time.Minute).UnixNano())
	if owner, ok := matcher.FailedOwner(namespace, fps, minLen); ok || owner != "" {
		t.Fatalf("FailedOwner at TTL = (%q, %v), want empty", owner, ok)
	}

	matcher.mu.Lock()
	matcher.cleanupLocked(clock())
	remaining := len(matcher.failedOwners.entries)
	matcher.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("cleanupLocked left %d expired failed-owner entries, want 0", remaining)
	}
}

func TestMerklePrefixMatcherInvalidateUnboundSessionClearsFailedOwner(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name  string
		evict func(m *MerklePrefixMatcher, namespace string, fps []string, res MerklePrefixBindResult)
	}{
		{
			name: "after InvalidateAuthCount",
			evict: func(m *MerklePrefixMatcher, _ string, _ []string, _ MerklePrefixBindResult) {
				if removed := m.InvalidateAuthCount("auth-a"); removed != 1 {
					t.Fatalf("InvalidateAuthCount removed = %d, want 1", removed)
				}
			},
		},
		{
			name: "after RemoveFingerprintsBefore",
			evict: func(m *MerklePrefixMatcher, namespace string, fps []string, res MerklePrefixBindResult) {
				if !m.RemoveFingerprintsBefore(namespace, fps, "auth-a", res.AccessNumber) {
					t.Fatal("expected RemoveFingerprintsBefore to remove prefix group")
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			matcher := NewMerklePrefixMatcherWithConfig(MerklePrefixMatcherConfig{TTL: 10 * time.Minute})
			defer matcher.Clear()

			namespace := "lcp:v1:test-unbound-invalidate:model:caller"
			turns := turnsFromTexts("sys", "first-user-turn")
			res := matcher.BindWithResult(namespace, turns, "auth-a")
			fps, minLen, _, _ := matcher.PrepareExt(turns)
			tc.evict(matcher, namespace, fps, res)

			if owner, ok := matcher.FailedOwner(namespace, fps, minLen); !ok || owner != "auth-a" {
				t.Fatalf("FailedOwner before InvalidateSession = (%q, %v), want (auth-a, true)", owner, ok)
			}
			if removed := matcher.InvalidateSession(res.SessionID); removed != 0 {
				t.Fatalf("InvalidateSession removed = %d, want 0 for already-unbound session", removed)
			}
			if owner, ok := matcher.FailedOwner(namespace, fps, minLen); ok || owner != "" {
				t.Fatalf("FailedOwner after InvalidateSession = (%q, %v), want empty", owner, ok)
			}
		})
	}
}
