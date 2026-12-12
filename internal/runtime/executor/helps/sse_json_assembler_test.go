package helps

import (
	"fmt"
	"runtime"
	"strings"
	"testing"
)

func TestSSEJSONAssembler_SingleLineAndMultilineWithControlLines(t *testing.T) {
	asm := NewSSEJSONAssembler(4096)

	single := asm.Push([]byte(`data: {"response":{"ok":true}}`))
	if string(single) != `{"response":{"ok":true}}` {
		t.Fatalf("single line payload = %q, want %q", string(single), `{"response":{"ok":true}}`)
	}

	lines := []string{
		`data: {"response":{"candidates":[{"content":{"role":"model",`,
		": keepalive",
		"   ",
		"\t",
		"event: message",
		"id: 99",
		"retry: 3000",
		"custom: ignored",
		"data:",
		`data: "parts":[{"text":"ok"}]}}]}}`,
	}
	var got []byte
	for i, line := range lines {
		got = asm.Push([]byte(line))
		if i < len(lines)-1 && got != nil {
			t.Fatalf("line %d returned premature payload %q", i, string(got))
		}
	}
	if got == nil || !strings.Contains(string(got), `"text":"ok"`) {
		t.Fatalf("reassembled payload = %q, want valid JSON containing ok", string(got))
	}
}

func TestSSEJSONAssembler_ResetsOnlyOnGenuineEmptyLineAndDataDone(t *testing.T) {
	asm := NewSSEJSONAssembler(4096)

	// Whitespace-only lines (spaces or multiple CRs) must NOT reset an in-progress multiline event.
	if got := asm.Push([]byte(`data: {"error":{"code":429,`)); got != nil {
		t.Fatalf("line 1 returned %q, want nil", string(got))
	}
	if got := asm.Push([]byte("   ")); got != nil {
		t.Fatalf("whitespace-only line returned %q, want nil", string(got))
	}
	if got := asm.Push([]byte("\r\r")); got != nil {
		t.Fatalf("multi-CR line returned %q, want nil", string(got))
	}
	errPayload := asm.Push([]byte(`data: "status":"RESOURCE_EXHAUSTED"}}`))
	if errPayload == nil || !strings.Contains(string(errPayload), `"code":429`) {
		t.Fatalf("multiline payload across whitespace-only line = %q, want valid 429 JSON", string(errPayload))
	}

	// Genuine empty line terminates an SSE event and resets truncated pending state.
	if got := asm.Push([]byte(`data: {"bad"`)); got != nil {
		t.Fatalf("truncated line returned %q, want nil", string(got))
	}
	if got := asm.Push([]byte("")); got != nil {
		t.Fatalf("empty line returned %q, want nil", string(got))
	}
	valid := asm.Push([]byte(`data: {"response":{"ok":1}}`))
	if string(valid) != `{"response":{"ok":1}}` {
		t.Fatalf("post-empty payload = %q, want %q", string(valid), `{"response":{"ok":1}}`)
	}

	// CR-only line also terminates an SSE event.
	if got := asm.Push([]byte(`data: {"bad2"`)); got != nil {
		t.Fatalf("truncated line returned %q, want nil", string(got))
	}
	if got := asm.Push([]byte("\r")); got != nil {
		t.Fatalf("CR-only line returned %q, want nil", string(got))
	}
	validCR := asm.Push([]byte(`data: {"response":{"ok":2}}`))
	if string(validCR) != `{"response":{"ok":2}}` {
		t.Fatalf("post-CR payload = %q, want %q", string(validCR), `{"response":{"ok":2}}`)
	}

	// Truncated frame followed by data: [DONE] must also reset pending state.
	if got := asm.Push([]byte(`data: {"truncated"`)); got != nil {
		t.Fatalf("truncated line returned %q, want nil", string(got))
	}
	if got := asm.Push([]byte("data: [DONE]")); got != nil {
		t.Fatalf("[DONE] line returned %q, want nil", string(got))
	}
	validDone := asm.Push([]byte(`data: {"response":{"ok":3}}`))
	if string(validDone) != `{"response":{"ok":3}}` {
		t.Fatalf("post-DONE payload = %q, want %q", string(validDone), `{"response":{"ok":3}}`)
	}
}

func TestSSEJSONAssembler_EnforcesMaxBytesCapAndDiscardsEventTailUntilEmptyLine(t *testing.T) {
	asm := NewSSEJSONAssembler(32)

	// Single oversized malformed SSE line must discard the remainder of the
	// same SSE event (even if a tail data: line happens to be valid JSON)
	// until the next genuine empty line.
	if got := asm.Push([]byte(`data: {"oversized":"` + strings.Repeat("x", 40))); got != nil {
		t.Fatalf("oversized malformed line returned %q, want nil", string(got))
	}
	if got := asm.Push([]byte(`data: {"error":{"code":503}}`)); got != nil {
		t.Fatalf("tail of oversized event returned %q, want nil (must discard until empty line)", string(got))
	}
	// Whitespace-only lines (spaces or multiple CRs) do not end the discarded event.
	if got := asm.Push([]byte("   ")); got != nil {
		t.Fatalf("whitespace-only line inside discarded event returned %q, want nil", string(got))
	}
	if got := asm.Push([]byte("\r\r")); got != nil {
		t.Fatalf("multi-CR line inside discarded event returned %q, want nil", string(got))
	}
	if got := asm.Push([]byte(`data: {"error":{"code":500}}`)); got != nil {
		t.Fatalf("tail after whitespace-only/multi-CR lines returned %q, want nil", string(got))
	}
	if got := asm.Push([]byte("")); got != nil {
		t.Fatalf("empty boundary line returned %q, want nil", string(got))
	}
	valid := asm.Push([]byte(`data: {"ok":true}`))
	if string(valid) != `{"ok":true}` {
		t.Fatalf("after empty line boundary got %q, want %q", string(valid), `{"ok":true}`)
	}

	// Multi-line SSE growth exceeding maxBytes must also discard the rest of
	// that event until the next genuine empty line.
	if got := asm.Push([]byte(`data: {"a":"` + strings.Repeat("a", 12))); got != nil {
		t.Fatalf("first fragment returned %q, want nil", string(got))
	}
	if got := asm.Push([]byte("data: " + strings.Repeat("b", 30))); got != nil {
		t.Fatalf("overflowing fragment returned %q, want nil", string(got))
	}
	if got := asm.Push([]byte(`data: {"error":{"code":503}}`)); got != nil {
		t.Fatalf("tail after multiline overflow returned %q, want nil", string(got))
	}
	if got := asm.Push([]byte("")); got != nil {
		t.Fatalf("empty boundary line returned %q, want nil", string(got))
	}
	valid2 := asm.Push([]byte(`data: {"ok":2}`))
	if string(valid2) != `{"ok":2}` {
		t.Fatalf("after multiline overflow boundary got %q, want %q", string(valid2), `{"ok":2}`)
	}
}

func TestSSEJSONAssembler_RawMultilineJSONAndNilReceiver(t *testing.T) {
	asm := NewSSEJSONAssembler(4096)

	if got := asm.Push([]byte("{")); got != nil {
		t.Fatalf("line 1 returned %q, want nil", string(got))
	}
	if got := asm.Push([]byte(": keepalive")); got != nil {
		t.Fatalf("comment line returned %q, want nil", string(got))
	}
	if got := asm.Push([]byte(`"error":{"code":500}`)); got != nil {
		t.Fatalf("line 2 returned %q, want nil", string(got))
	}
	got := asm.Push([]byte("}"))
	if got == nil || !strings.Contains(string(got), `"code":500`) {
		t.Fatalf("raw multiline JSON = %q, want complete error JSON", string(got))
	}

	var nilAsm *SSEJSONAssembler
	if nilAsm.HasPending() {
		t.Fatal("nil receiver HasPending() = true, want false")
	}
	nilAsm.Reset()
	if p := nilAsm.Push([]byte(`data: {"nil":true}`)); string(p) != `{"nil":true}` {
		t.Fatalf("nil receiver Push = %q, want %q", string(p), `{"nil":true}`)
	}

	asmPending := NewSSEJSONAssembler(32)
	if asmPending.HasPending() {
		t.Fatal("fresh assembler HasPending() = true, want false")
	}
	if gotPartial := asmPending.Push([]byte(`data: {"response":`)); gotPartial != nil {
		t.Fatalf("partial frame returned %q, want nil", string(gotPartial))
	}
	if !asmPending.HasPending() {
		t.Fatal("assembler with partial frame HasPending() = false, want true")
	}
	if gotComplete := asmPending.Push([]byte(`data: {"ok":true}}`)); string(gotComplete) != "{\"response\":\n{\"ok\":true}}" {
		t.Fatalf("completed frame = %q", string(gotComplete))
	}
	if asmPending.HasPending() {
		t.Fatal("completed assembler HasPending() = true, want false")
	}
	if gotOversized := asmPending.Push([]byte(`data: {"oversized":"` + strings.Repeat("x", 40))); gotOversized != nil {
		t.Fatalf("oversized frame returned %q, want nil", string(gotOversized))
	}
	if !asmPending.HasPending() {
		t.Fatal("discarding oversized event HasPending() = false, want true")
	}
	asmPending.Push([]byte(""))
	if asmPending.HasPending() {
		t.Fatal("assembler after empty event boundary HasPending() = true, want false")
	}
}

func TestSSEJSONAssembler_ArrayWrappedErrorFrames(t *testing.T) {
	asm := NewSSEJSONAssembler(4096)

	single := asm.Push([]byte(`data: [{"error":{"code":429,"status":"RESOURCE_EXHAUSTED"}}]`))
	if string(single) != `[{"error":{"code":429,"status":"RESOURCE_EXHAUSTED"}}]` {
		t.Fatalf("single-line array frame = %q, want complete JSON array", string(single))
	}

	if done := asm.Push([]byte("data: [DONE]")); done != nil {
		t.Fatalf("data: [DONE] returned %q, want nil", string(done))
	}
	if asm.HasPending() {
		t.Fatal("data: [DONE] left HasPending() = true, want false")
	}

	if p := asm.Push([]byte("[")); p != nil {
		t.Fatalf("multiline array line 1 returned %q, want nil", string(p))
	}
	if p := asm.Push([]byte(`{"error":{"code":403,"status":"PERMISSION_DENIED"}}`)); p != nil {
		t.Fatalf("multiline array line 2 returned %q, want nil", string(p))
	}
	multi := asm.Push([]byte("]"))
	if multi == nil || !strings.Contains(string(multi), `"code":403`) {
		t.Fatalf("multiline array frame = %q, want complete JSON array with code 403", string(multi))
	}
}

func TestSSEJSONAssembler_RawMultilineJSONPreservesInternalBlankLines(t *testing.T) {
	t.Run("raw JSON object with internal blank lines and CRLF blank line", func(t *testing.T) {
		asm := NewSSEJSONAssembler(4096)
		lines := []string{
			"{",
			"",
			"\r",
			`  "error": {"code": 402, "message": "payment required"}`,
			"",
			"}",
		}
		var got []byte
		for i, line := range lines {
			got = asm.Push([]byte(line))
			if i < len(lines)-1 && got != nil {
				t.Fatalf("line %d returned premature payload %q", i, string(got))
			}
		}
		if got == nil || !strings.Contains(string(got), `"code": 402`) {
			t.Fatalf("raw multiline object across blank lines = %q, want complete JSON with code 402", string(got))
		}
	})

	t.Run("raw JSON array with internal blank lines", func(t *testing.T) {
		asm := NewSSEJSONAssembler(4096)
		lines := []string{
			"[",
			"",
			"  {",
			"",
			`    "error": {"code": 429, "status": "RESOURCE_EXHAUSTED"}`,
			"",
			"  }",
			"",
			"]",
		}
		var got []byte
		for i, line := range lines {
			got = asm.Push([]byte(line))
			if i < len(lines)-1 && got != nil {
				t.Fatalf("line %d returned premature payload %q", i, string(got))
			}
		}
		if got == nil || !strings.Contains(string(got), `"code": 429`) {
			t.Fatalf("raw multiline array across blank lines = %q, want complete JSON array with code 429", string(got))
		}
	})
}

func TestSSEJSONAssembler_ResyncsFromCorruptedRawJSONOnSSEFraming(t *testing.T) {
	t.Run("corrupted raw JSON then blank line then data: line recovers cleanly", func(t *testing.T) {
		asm := NewSSEJSONAssembler(4096)
		if got := asm.Push([]byte(`{"corrupted`)); got != nil {
			t.Fatalf("corrupted raw line returned %q, want nil", string(got))
		}
		if got := asm.Push([]byte("")); got != nil {
			t.Fatalf("blank line after corrupted raw JSON returned %q, want nil", string(got))
		}
		valid := asm.Push([]byte(`data: {"ok":true}`))
		if string(valid) != `{"ok":true}` {
			t.Fatalf("post-corrupted data: line = %q, want %q", string(valid), `{"ok":true}`)
		}
	})

	t.Run("corrupted raw JSON followed directly by data: line recovers cleanly", func(t *testing.T) {
		asm := NewSSEJSONAssembler(4096)
		if got := asm.Push([]byte(`{"corrupted`)); got != nil {
			t.Fatalf("corrupted raw line returned %q, want nil", string(got))
		}
		valid := asm.Push([]byte(`data: {"ok":2}`))
		if string(valid) != `{"ok":2}` {
			t.Fatalf("direct data: line after corrupted raw JSON = %q, want %q", string(valid), `{"ok":2}`)
		}
	})

	t.Run("corrupted raw JSON followed by event: control line resets cleanly", func(t *testing.T) {
		asm := NewSSEJSONAssembler(4096)
		if got := asm.Push([]byte(`{"corrupted`)); got != nil {
			t.Fatalf("corrupted raw line returned %q, want nil", string(got))
		}
		if got := asm.Push([]byte("event: message")); got != nil {
			t.Fatalf("event: line returned %q, want nil", string(got))
		}
		valid := asm.Push([]byte(`data: {"ok":3}`))
		if string(valid) != `{"ok":3}` {
			t.Fatalf("data: after event: resync = %q, want %q", string(valid), `{"ok":3}`)
		}
	})

	t.Run("valid multiline raw JSON with colon line after blank line emits complete frame", func(t *testing.T) {
		asm := NewSSEJSONAssembler(4096)
		if got := asm.Push([]byte(`{"value"`)); got != nil {
			t.Fatalf("line 1 returned %q, want nil", string(got))
		}
		if got := asm.Push([]byte("")); got != nil {
			t.Fatalf("blank line returned %q, want nil", string(got))
		}
		// No trailing newline at EOF; ": 1}" completes the raw JSON object.
		got := asm.Push([]byte(": 1}"))
		if string(got) != "{\"value\"\n: 1}" {
			t.Fatalf("raw multiline JSON with colon line = %q, want %q", string(got), "{\"value\"\n: 1}")
		}
		if asm.HasPending() {
			t.Fatal("assembler still has pending state after completing raw JSON frame")
		}
	})

	t.Run("corrupted raw JSON then blank line then data: 402 error resyncs cleanly", func(t *testing.T) {
		asm := NewSSEJSONAssembler(4096)
		if got := asm.Push([]byte("{bad")); got != nil {
			t.Fatalf("corrupted raw line returned %q, want nil", string(got))
		}
		if got := asm.Push([]byte("")); got != nil {
			t.Fatalf("blank line returned %q, want nil", string(got))
		}
		valid := asm.Push([]byte(`data: {"error":{"code":402}}`))
		if string(valid) != `{"error":{"code":402}}` {
			t.Fatalf("data: 402 after {bad + blank line = %q, want %q", string(valid), `{"error":{"code":402}}`)
		}
	})

	t.Run("valid multiline raw JSON with lone colon line emits complete frame", func(t *testing.T) {
		asm := NewSSEJSONAssembler(4096)
		if got := asm.Push([]byte(`{"error"`)); got != nil {
			t.Fatalf("line 1 returned %q, want nil", string(got))
		}
		if got := asm.Push([]byte(":")); got != nil {
			t.Fatalf("lone colon line returned %q, want nil", string(got))
		}
		got := asm.Push([]byte(`{"code":402}}`))
		if string(got) != "{\"error\"\n:\n{\"code\":402}}" {
			t.Fatalf("raw multiline JSON with lone colon = %q, want %q", string(got), "{\"error\"\n:\n{\"code\":402}}")
		}
		if asm.HasPending() {
			t.Fatal("assembler still has pending state after completing raw JSON frame")
		}
	})

	t.Run("empty SSE heartbeat colon before JSON colon value drops heartbeat and emits complete frame", func(t *testing.T) {
		asm := NewSSEJSONAssembler(4096)
		if got := asm.Push([]byte(`{"error"`)); got != nil {
			t.Fatalf("line 1 returned %q, want nil", string(got))
		}
		if got := asm.Push([]byte(":")); got != nil {
			t.Fatalf("empty heartbeat colon line returned %q, want nil", string(got))
		}
		got := asm.Push([]byte(`: {"code":402}}`))
		if string(got) != "{\"error\"\n: {\"code\":402}}" {
			t.Fatalf("raw multiline JSON after empty heartbeat colon = %q, want %q", string(got), "{\"error\"\n: {\"code\":402}}")
		}
		if asm.HasPending() {
			t.Fatal("assembler still has pending state after completing raw JSON frame")
		}
	})

	t.Run("multiple empty SSE heartbeats and blank line before JSON colon value emit complete frame", func(t *testing.T) {
		asm := NewSSEJSONAssembler(4096)
		for _, line := range []string{`{"error"`, ":", ":", "", ": keepalive"} {
			if got := asm.Push([]byte(line)); got != nil {
				t.Fatalf("line %q returned %q, want nil", line, string(got))
			}
		}
		got := asm.Push([]byte(`: {"code":402}}`))
		if string(got) != "{\"error\"\n: {\"code\":402}}" {
			t.Fatalf("raw multiline JSON after repeated heartbeats = %q, want %q", string(got), "{\"error\"\n: {\"code\":402}}")
		}
		if asm.HasPending() {
			t.Fatal("assembler still has pending state after completing raw JSON frame")
		}
	})

	t.Run("lone colon with numeric SSE heartbeat comments and multiline colon values", func(t *testing.T) {
		cases := []struct {
			name  string
			lines []string
			want  string
		}{
			{
				name:  "lone colon followed by object value",
				lines: []string{`{"error"`, ":", `{"code":402}}`},
				want:  "{\"error\"\n:\n{\"code\":402}}",
			},
			{
				name:  "empty heartbeat colon followed by inline colon object value",
				lines: []string{`{"error"`, ":", `: {"code":402}}`},
				want:  "{\"error\"\n: {\"code\":402}}",
			},
			{
				name:  "lone colon followed by numeric keepalive comment and object value",
				lines: []string{`{"error"`, ":", ": 1700000000 keepalive", `{"code":402}}`},
				want:  "{\"error\"\n:\n{\"code\":402}}",
			},
			{
				name:  "lone colon followed by bare numeric heartbeat comment and object value",
				lines: []string{`{"error"`, ":", ": 1700000000", `{"code":402}}`},
				want:  "{\"error\"\n:\n{\"code\":402}}",
			},
			{
				name:  "empty heartbeat colon followed by multiline colon object value",
				lines: []string{`{"error"`, ":", ": {", `"code":402`, "}}"},
				want:  "{\"error\"\n: {\n\"code\":402\n}}",
			},
			{
				name:  "lone colon followed by bare numeric heartbeat and multiline object value",
				lines: []string{`{"error"`, ":", ": 1700000000", "{", `"code":402`, "}", "}"},
				want:  "{\"error\"\n:\n{\n\"code\":402\n}\n}",
			},
			{
				name:  "lone colon followed by bare numeric heartbeat and inline colon object value",
				lines: []string{`{"error"`, ":", ": 1700000000", `: {"code":402}}`},
				want:  "{\"error\"\n: {\"code\":402}}",
			},
			{
				name:  "lone colon followed by consecutive bare numeric heartbeats and object value",
				lines: []string{`{"error"`, ":", ": 1700000000", ": 1700000001", `{"code":402}}`},
				want:  "{\"error\"\n:\n{\"code\":402}}",
			},
			{
				name:  "lone colon followed by consecutive bare numeric heartbeats and inline colon object value",
				lines: []string{`{"error"`, ":", ": 1700000000", ": 1700000001", `: {"code":402}}`},
				want:  "{\"error\"\n: {\"code\":402}}",
			},
			{
				name:  "lone colon followed by bare numeric heartbeat and multiline colon object value",
				lines: []string{`{"error"`, ":", ": 1700000000", ": {", `"code":402`, "}}"},
				want:  "{\"error\"\n: {\n\"code\":402\n}}",
			},
			{
				name:  "lone colon replaced by nested object key followed by inner colon value",
				lines: []string{`{"error"`, ":", `: {"nested"`, `: 1}}`},
				want:  "{\"error\"\n: {\"nested\"\n: 1}}",
			},
			{
				name:  "lone colon followed by colon object start then numeric heartbeat then object body",
				lines: []string{`{"error"`, ":", ": {", ": 1700000000", `"code":402}}`},
				want:  "{\"error\"\n: {\n\"code\":402}}",
			},
			{
				name: "colon object start preserved across many consecutive numeric heartbeats",
				lines: []string{
					`{"error"`, ":", ": {",
					": 1700000000", ": 1700000001", ": 1700000002", ": 1700000003",
					": 1700000004", ": 1700000005", ": 1700000006", ": 1700000007",
					": 1700000008", ": 1700000009", ": 1700000010", ": 1700000011",
					`"code":402}}`,
				},
				want: "{\"error\"\n: {\n\"code\":402}}",
			},
			{
				name: "many consecutive numeric heartbeats before inline colon object value",
				lines: []string{
					`{"error"`, ":",
					": 1700000000", ": 1700000001", ": 1700000002", ": 1700000003",
					": 1700000004", ": 1700000005", ": 1700000006", ": 1700000007",
					": 1700000008", ": 1700000009", ": 1700000010", ": 1700000011",
					`: {"code":402}}`,
				},
				want: "{\"error\"\n: {\"code\":402}}",
			},
			{
				name: "many consecutive numeric heartbeats before non-colon object value",
				lines: []string{
					`{"error"`, ":",
					": 1700000000", ": 1700000001", ": 1700000002", ": 1700000003",
					": 1700000004", ": 1700000005", ": 1700000006", ": 1700000007",
					": 1700000008", ": 1700000009", ": 1700000010", ": 1700000011",
					`{"code":402}}`,
				},
				want: "{\"error\"\n:\n{\"code\":402}}",
			},
			{
				name: "many consecutive numeric heartbeats before multiline colon object value",
				lines: []string{
					`{"error"`, ":",
					": 1700000000", ": 1700000001", ": 1700000002", ": 1700000003",
					": 1700000004", ": 1700000005", ": 1700000006", ": 1700000007",
					": 1700000008", ": 1700000009", ": 1700000010", ": 1700000011",
					": {", `"code":402}}`,
				},
				want: "{\"error\"\n: {\n\"code\":402}}",
			},
			{
				name: "completed nested object value preserved across many consecutive numeric heartbeats",
				lines: []string{
					`{"error"`, ":", `: {"code":402}`,
					": 1700000000", ": 1700000001", ": 1700000002", ": 1700000003",
					": 1700000004", ": 1700000005", ": 1700000006", ": 1700000007",
					": 1700000008", ": 1700000009", ": 1700000010", ": 1700000011",
					"}",
				},
				want: "{\"error\"\n: {\"code\":402}\n}",
			},
			{
				name:  "numeric heartbeat before completed nested object value prefers structured object on close",
				lines: []string{`{"error"`, ":", ": 1700000000", `: {"code":402}`, "}"},
				want:  "{\"error\"\n: {\"code\":402}\n}",
			},
			{
				name:  "comment-free multiline nested object with colon lines does not preempt full verbatim branch",
				lines: []string{`{"error"`, `: {"code"`, `: 402}`, "}"},
				want:  "{\"error\"\n: {\"code\"\n: 402}\n}",
			},
			{
				name:  "leading empty heartbeat before multiline nested object with colon lines does not preempt",
				lines: []string{`{"error"`, ":", `: {"code"`, `: 402}`, "}"},
				want:  "{\"error\"\n: {\"code\"\n: 402}\n}",
			},
			{
				name:  "unambiguous keepalive comment does not preempt deferred nested object branch",
				lines: []string{`{"error"`, `: {"code"`, `: 402}`, ": keepalive", "}"},
				want:  "{\"error\"\n: {\"code\"\n: 402}\n}",
			},
			{
				name:  "deep 5-level colon-prefixed multiline object never evicts full verbatim branch",
				lines: []string{`{"a"`, `:{"b"`, `:{"c"`, `:{"d"`, `:{"e"`, `:402}}}}}`},
				want:  "{\"a\"\n:{\"b\"\n:{\"c\"\n:{\"d\"\n:{\"e\"\n:402}}}}}",
			},
			{
				name: "deep 10-level colon-prefixed multiline object never evicts full verbatim branch",
				lines: []string{
					`{"a"`, `:{"b"`, `:{"c"`, `:{"d"`, `:{"e"`,
					`:{"f"`, `:{"g"`, `:{"h"`, `:{"i"`, `:{"j"`,
					`:402}}}}}}}}}}`,
				},
				want: "{\"a\"\n:{\"b\"\n:{\"c\"\n:{\"d\"\n:{\"e\"\n:{\"f\"\n:{\"g\"\n:{\"h\"\n:{\"i\"\n:{\"j\"\n:402}}}}}}}}}}",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				asm := NewSSEJSONAssembler(4096)
				var got []byte
				for i, line := range tc.lines {
					got = asm.Push([]byte(line))
					if i < len(tc.lines)-1 && got != nil {
						t.Fatalf("line %d (%q) returned premature payload %q", i, line, string(got))
					}
				}
				if string(got) != tc.want {
					t.Fatalf("reassembled payload = %q, want %q", string(got), tc.want)
				}
				if asm.HasPending() {
					t.Fatal("assembler still has pending state after completing raw JSON frame")
				}
			})
		}
	})

	t.Run("raw JSON value followed by SSE keepalive comment ignores comment and completes object", func(t *testing.T) {
		asm := NewSSEJSONAssembler(4096)
		if got := asm.Push([]byte(`{"v":"hi"`)); got != nil {
			t.Fatalf("line 1 returned %q, want nil", string(got))
		}
		if got := asm.Push([]byte(": keepalive")); got != nil {
			t.Fatalf("keepalive comment line returned %q, want nil", string(got))
		}
		got := asm.Push([]byte("}"))
		if string(got) != "{\"v\":\"hi\"\n}" {
			t.Fatalf("raw JSON across : keepalive = %q, want %q", string(got), "{\"v\":\"hi\"\n}")
		}
		if asm.HasPending() {
			t.Fatal("assembler still has pending state after completing raw JSON frame")
		}
	})

	t.Run("valid raw JSON prefix followed by blank line and SSE keepalive comment completes object", func(t *testing.T) {
		asm := NewSSEJSONAssembler(4096)
		if got := asm.Push([]byte(`{"v":"hi"`)); got != nil {
			t.Fatalf("line 1 returned %q, want nil", string(got))
		}
		if got := asm.Push([]byte("")); got != nil {
			t.Fatalf("blank line returned %q, want nil", string(got))
		}
		if got := asm.Push([]byte(": keepalive")); got != nil {
			t.Fatalf("keepalive comment line returned %q, want nil", string(got))
		}
		if !asm.HasPending() {
			t.Fatal("keepalive comment after blank line must not clear syntactically valid raw JSON prefix")
		}
		got := asm.Push([]byte("}"))
		if string(got) != "{\"v\":\"hi\"\n}" {
			t.Fatalf("valid raw JSON across blank + : keepalive = %q, want %q", string(got), "{\"v\":\"hi\"\n}")
		}
		if asm.HasPending() {
			t.Fatal("assembler still has pending state after completing raw JSON frame")
		}
	})

	t.Run("corrupted raw JSON then blank line then keepalive comment resyncs for raw 402 error", func(t *testing.T) {
		asm := NewSSEJSONAssembler(4096)
		if got := asm.Push([]byte("{bad")); got != nil {
			t.Fatalf("corrupted raw line returned %q, want nil", string(got))
		}
		if got := asm.Push([]byte("")); got != nil {
			t.Fatalf("blank line returned %q, want nil", string(got))
		}
		if got := asm.Push([]byte(": keepalive")); got != nil {
			t.Fatalf("keepalive comment after blank line returned %q, want nil", string(got))
		}
		if asm.HasPending() {
			t.Fatal("keepalive SSE comment after blank line must reset corrupted raw JSON buffer")
		}
		valid := asm.Push([]byte(`{"error":{"code":402}}`))
		if string(valid) != `{"error":{"code":402}}` {
			t.Fatalf("raw 402 after {bad + blank + : keepalive = %q, want %q", string(valid), `{"error":{"code":402}}`)
		}
	})

	t.Run("invalid string escape in raw JSON then blank line then keepalive comment resyncs for raw 402 error", func(t *testing.T) {
		for _, badPrefix := range []string{
			`{"x":"\q",`,
			`{"x":"\uZZZZ",`,
			`{"x":"\u123",`,
			"{\"x\":\"a\x01b\",",
		} {
			asm := NewSSEJSONAssembler(4096)
			if got := asm.Push([]byte(badPrefix)); got != nil {
				t.Fatalf("bad prefix %q returned %q, want nil", badPrefix, string(got))
			}
			if got := asm.Push([]byte("")); got != nil {
				t.Fatalf("blank line after %q returned %q, want nil", badPrefix, string(got))
			}
			if got := asm.Push([]byte(": keepalive")); got != nil {
				t.Fatalf("keepalive comment after %q returned %q, want nil", badPrefix, string(got))
			}
			if asm.HasPending() {
				t.Fatalf("keepalive after blank line must reset invalid escape prefix %q", badPrefix)
			}
			valid := asm.Push([]byte(`{"error":{"code":402}}`))
			if string(valid) != `{"error":{"code":402}}` {
				t.Fatalf("raw 402 after %q + blank + : keepalive = %q, want %q", badPrefix, string(valid), `{"error":{"code":402}}`)
			}
		}
	})

	t.Run("explicit id: field line resets corrupted raw JSON buffer", func(t *testing.T) {
		asm := NewSSEJSONAssembler(4096)
		if got := asm.Push([]byte(`{"corrupted`)); got != nil {
			t.Fatalf("corrupted raw line returned %q, want nil", string(got))
		}
		if got := asm.Push([]byte("id: 42")); got != nil {
			t.Fatalf("id: line returned %q, want nil", string(got))
		}
		if asm.HasPending() {
			t.Fatal("id: line must reset corrupted raw JSON buffer")
		}
		valid := asm.Push([]byte(`data: {"ok":5}`))
		if string(valid) != `{"ok":5}` {
			t.Fatalf("data: after id: resync = %q, want %q", string(valid), `{"ok":5}`)
		}
	})
}

func TestIsRawJSONColonContinuation(t *testing.T) {
	cases := []struct {
		name      string
		buf       string
		colonLine string
		want      bool
	}{
		{name: "key followed by number value", buf: `{"value"`, colonLine: ": 1}", want: true},
		{name: "second key followed by string value", buf: `{"a":1, "b"`, colonLine: `: "ok"}`, want: true},
		{name: "key followed by object starter", buf: `{"a"`, colonLine: ": {", want: true},
		{name: "key followed by array starter", buf: `{"a"`, colonLine: ": [", want: true},
		{name: "key followed by negative number", buf: `{"a"`, colonLine: ": -42}", want: true},
		{name: "key followed by true delimiter", buf: `{"a"`, colonLine: ": true}", want: true},
		{name: "key followed by false delimiter", buf: `{"a"`, colonLine: ": false,", want: true},
		{name: "key followed by null EOF", buf: `{"a"`, colonLine: ": null", want: true},
		{name: "escaped backslash key followed by value", buf: `{"k\\"`, colonLine: ": 1}", want: true},
		{name: "string value followed by keepalive comment", buf: `{"v":"hi"`, colonLine: ": keepalive", want: false},
		{name: "string value followed by numeric comment", buf: `{"v":"hi"`, colonLine: ": 1}", want: false},
		{name: "key followed by keepalive comment", buf: `{"value"`, colonLine: ": keepalive", want: false},
		{name: "key followed by keyword prefix word", buf: `{"value"`, colonLine: ": trueStory", want: false},
		{name: "key followed by bare minus comment", buf: `{"value"`, colonLine: ": - keepalive", want: false},
		{name: "key followed by lone colon separator", buf: `{"value"`, colonLine: ":", want: true},
		{name: "string value followed by lone colon comment", buf: `{"v":"hi"`, colonLine: ":", want: false},
		{name: "malformed buffer", buf: "{bad", colonLine: ": 1}", want: false},
		{name: "array string element cannot take colon", buf: `["a", "b"`, colonLine: ": 1]", want: false},
		{name: "unclosed escaped quote key", buf: `{"k\"`, colonLine: ": 1}", want: false},
		{name: "valid unicode escape key", buf: `{"\u0041\n\t"`, colonLine: ": 1}", want: true},
		{name: "invalid escape sequence key", buf: `{"\q"`, colonLine: ": 1}", want: false},
		{name: "invalid unicode hex escape key", buf: `{"\uZZZZ"`, colonLine: ": 1}", want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isRawJSONColonContinuation([]byte(tc.buf), tc.colonLine); got != tc.want {
				t.Fatalf("isRawJSONColonContinuation(%q, %q) = %v, want %v", tc.buf, tc.colonLine, got, tc.want)
			}
		})
	}
}

func TestSSEJSONAssembler_EnforcesMaxBytesBeforeJoinAllocation(t *testing.T) {
	oversizedColon := []byte(`: {"msg":"` + strings.Repeat("x", 64*1024) + `"}}`)
	oversizedObj := []byte(`{"msg":"` + strings.Repeat("x", 64*1024) + `"}}`)
	keyLine := []byte(`{"error"`)
	loneColon := []byte(":")
	heartbeat := []byte(": 1700000000")
	okLine := []byte(`{"ok":true}`)

	cases := []struct {
		name         string
		setup        [][]byte
		oversized    []byte
		expectReset  bool
		followUp     []byte
		wantFollowUp string
	}{
		{
			name:         "pending lone colon skips oversized colon candidate without resetting",
			setup:        [][]byte{keyLine, loneColon},
			oversized:    oversizedColon,
			expectReset:  false,
			followUp:     []byte(`{"code":402}}`),
			wantFollowUp: "{\"error\"\n:\n{\"code\":402}}",
		},
		{
			name:         "consecutive heartbeat skips oversized colon candidate without resetting",
			setup:        [][]byte{keyLine, loneColon, heartbeat},
			oversized:    oversizedColon,
			expectReset:  false,
			followUp:     []byte(`{"code":402}}`),
			wantFollowUp: "{\"error\"\n:\n{\"code\":402}}",
		},
		{
			name:         "expecting colon skips oversized colon candidate without resetting",
			setup:        [][]byte{keyLine},
			oversized:    oversizedColon,
			expectReset:  false,
			followUp:     []byte(`: {"code":402}}`),
			wantFollowUp: "{\"error\"\n: {\"code\":402}}",
		},
		{
			name:         "speculative candidates overflow cleanly on oversized non-colon value",
			setup:        [][]byte{keyLine, loneColon, heartbeat},
			oversized:    oversizedObj,
			expectReset:  true,
			followUp:     okLine,
			wantFollowUp: string(okLine),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			asm := NewSSEJSONAssembler(32)
			for _, line := range tc.setup {
				if got := asm.Push(line); got != nil {
					t.Fatalf("setup line %q returned %q, want nil", string(line), string(got))
				}
			}
			if got := asm.Push(tc.oversized); got != nil {
				t.Fatalf("oversized line returned %q, want nil", string(got))
			}
			if tc.expectReset && asm.HasPending() {
				t.Fatal("oversized non-colon line left HasPending() = true, want false")
			}
			if !tc.expectReset && !asm.HasPending() {
				t.Fatal("oversized colon line cleared surviving candidates, want HasPending() = true")
			}
			if got := asm.Push(tc.followUp); string(got) != tc.wantFollowUp {
				t.Fatalf("follow-up frame = %q, want %q", string(got), tc.wantFollowUp)
			}

			// Verify repeated oversized pushes do not allocate a joined buffer
			// proportional to the oversized input line.
			const iterations = 32
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			for i := 0; i < iterations; i++ {
				asm.Reset()
				for _, line := range tc.setup {
					asm.Push(line)
				}
				asm.Push(tc.oversized)
			}
			runtime.ReadMemStats(&after)
			bytesPerOp := (after.TotalAlloc - before.TotalAlloc) / iterations
			if bytesPerOp >= 4096 {
				t.Fatalf("allocated %d bytes/op on %d-byte oversized candidate (maxBytes=32); expected < 4096 bytes/op", bytesPerOp, len(tc.oversized))
			}
		})
	}

	t.Run("oversized numeric keepalive comment does not wipe valid 24-byte frame under maxBytes=25", func(t *testing.T) {
		// {"error" (8) + \n + : 1700000000 keepalive (22) = 31 > 25 must be
		// skipped without resetting {"error"\n: (10), so {"code":402}} (13)
		// still emits the valid 24-byte frame.
		asm := NewSSEJSONAssembler(25)
		for _, line := range [][]byte{keyLine, loneColon, []byte(": 1700000000 keepalive")} {
			if got := asm.Push(line); got != nil {
				t.Fatalf("line %q returned %q, want nil", string(line), string(got))
			}
		}
		got := asm.Push([]byte(`{"code":402}}`))
		want := "{\"error\"\n:\n{\"code\":402}}"
		if string(got) != want {
			t.Fatalf("frame after oversized keepalive = %q, want %q", string(got), want)
		}
		if asm.HasPending() {
			t.Fatal("assembler still has pending state after completing frame")
		}
	})

	t.Run("speculative buffer exceeding maxBytes still falls back to lone colon when fallback fits", func(t *testing.T) {
		// {"error"\n: 1700000000 (21) + \n + {"code":402}} (13) = 35 > 25,
		// while fallback {"error"\n: (10) + \n + {"code":402}} (13) = 24 <= 25.
		asm := NewSSEJSONAssembler(25)
		for _, line := range [][]byte{keyLine, loneColon, heartbeat} {
			if got := asm.Push(line); got != nil {
				t.Fatalf("setup line %q returned %q, want nil", string(line), string(got))
			}
		}
		got := asm.Push([]byte(`{"code":402}}`))
		want := "{\"error\"\n:\n{\"code\":402}}"
		if string(got) != want {
			t.Fatalf("fallback payload = %q, want %q", string(got), want)
		}
		if asm.HasPending() {
			t.Fatal("assembler still has pending state after completing fallback frame")
		}
	})
}

func TestSSEJSONAssembler_DeferredCompleteFallbackOnFlushAndInvalidation(t *testing.T) {
	t.Run("emits deferred skipped-comment completion on Flush at EOF", func(t *testing.T) {
		asm := NewSSEJSONAssembler(4096)
		for _, line := range []string{`{"error"`, `: {"code"`, `: 402}`} {
			if got := asm.Push([]byte(line)); got != nil {
				t.Fatalf("line %q returned premature payload %q", line, string(got))
			}
		}
		if !asm.HasPending() {
			t.Fatal("HasPending() = false before Flush, want true")
		}
		flushed := asm.Flush()
		want := "{\"error\"\n: 402}"
		if string(flushed) != want {
			t.Fatalf("Flush() = %q, want %q", string(flushed), want)
		}
		if asm.HasPending() {
			t.Fatal("HasPending() = true after Flush, want false")
		}
		if second := asm.Flush(); second != nil {
			t.Fatalf("second Flush() = %q, want nil", string(second))
		}
	})

	t.Run("emits deferred skipped-comment completion when full verbatim branch becomes invalid", func(t *testing.T) {
		asm := NewSSEJSONAssembler(4096)
		for _, line := range []string{`{"error"`, `: {"code"`, `: 402}`} {
			if got := asm.Push([]byte(line)); got != nil {
				t.Fatalf("line %q returned premature payload %q", line, string(got))
			}
		}
		got := asm.Push([]byte(`not-json`))
		want := "{\"error\"\n: 402}"
		if string(got) != want {
			t.Fatalf("invalidation payload = %q, want %q", string(got), want)
		}
		if asm.HasPending() {
			t.Fatal("HasPending() = true after deferred emission, want false")
		}
	})

	t.Run("preserves deferred frame and boundary-triggering frames across Push+Flush and PushFrames+Drain", func(t *testing.T) {
		deferredSetup := []string{`{"error"`, `: {"code"`, `: 402}`}
		wantDeferred := "{\"error\"\n: 402}"

		cases := []struct {
			name  string
			lines []string
			want  []string
		}{
			{
				name:  "deferred 402 followed by EOF",
				lines: deferredSetup,
				want:  []string{wantDeferred},
			},
			{
				name:  "deferred 402 followed by data: [DONE]",
				lines: append(append([]string(nil), deferredSetup...), "data: [DONE]"),
				want:  []string{wantDeferred},
			},
			{
				name:  "deferred 402 followed by raw [DONE]",
				lines: append(append([]string(nil), deferredSetup...), "[DONE]"),
				want:  []string{wantDeferred},
			},
			{
				name:  "deferred 402 followed by data: {n:1}",
				lines: append(append([]string(nil), deferredSetup...), `data: {"n":1}`),
				want:  []string{wantDeferred, `{"n":1}`},
			},
			{
				name:  "deferred 402 followed by event: and data: {n:1}",
				lines: append(append([]string(nil), deferredSetup...), "event: message", `data: {"n":1}`),
				want:  []string{wantDeferred, `{"n":1}`},
			},
			{
				name:  "deferred 402 followed by multiline data: frame",
				lines: append(append([]string(nil), deferredSetup...), `data: {"n":`, `data: 1}`),
				want:  []string{wantDeferred, "{\"n\":\n1}"},
			},
			{
				name:  "deferred 402 followed by raw {n:1}",
				lines: append(append([]string(nil), deferredSetup...), `{"n":1}`),
				want:  []string{wantDeferred, `{"n":1}`},
			},
			{
				name:  "deferred 402 followed by multiline raw {n: then 1}",
				lines: append(append([]string(nil), deferredSetup...), `{"n":`, `1}`),
				want:  []string{wantDeferred, "{\"n\":\n1}"},
			},
			{
				name:  "deferred 402 followed by data: {n:1} then data: {n:2}",
				lines: append(append([]string(nil), deferredSetup...), `data: {"n":1}`, `data: {"n":2}`),
				want:  []string{wantDeferred, `{"n":1}`, `{"n":2}`},
			},
		}

		for _, tc := range cases {
			t.Run("Push+Flush/"+tc.name, func(t *testing.T) {
				asm := NewSSEJSONAssembler(4096)
				// Reuse a single mutable scratch buffer to mirror bufio.Scanner.Bytes()
				// and ensure queued frames are cloned before the next Push overwrites it.
				var scratch []byte
				var got []string
				for _, line := range tc.lines {
					scratch = append(scratch[:0], line...)
					if frame := asm.Push(scratch); frame != nil {
						got = append(got, string(frame))
					}
				}
				for frame := asm.Flush(); frame != nil; frame = asm.Flush() {
					got = append(got, string(frame))
				}
				if asm.HasPending() {
					t.Fatal("HasPending() = true after draining with Flush(), want false")
				}
				if len(got) != len(tc.want) {
					t.Fatalf("Push+Flush emitted %d frames %q, want %d frames %q", len(got), got, len(tc.want), tc.want)
				}
				for i := range tc.want {
					if got[i] != tc.want[i] {
						t.Fatalf("Push+Flush frame[%d] = %q, want %q (all=%q)", i, got[i], tc.want[i], got)
					}
				}
			})

			t.Run("PushFrames+Drain/"+tc.name, func(t *testing.T) {
				asm := NewSSEJSONAssembler(4096)
				var scratch []byte
				var got []string
				for _, line := range tc.lines {
					scratch = append(scratch[:0], line...)
					for _, frame := range asm.PushFrames(scratch) {
						got = append(got, string(frame))
					}
				}
				for _, frame := range asm.Drain() {
					got = append(got, string(frame))
				}
				if asm.HasPending() {
					t.Fatal("HasPending() = true after Drain(), want false")
				}
				if second := asm.Drain(); len(second) != 0 {
					t.Fatalf("second Drain() = %q, want nil", second)
				}
				if len(got) != len(tc.want) {
					t.Fatalf("PushFrames+Drain emitted %d frames %q, want %d frames %q", len(got), got, len(tc.want), tc.want)
				}
				for i := range tc.want {
					if got[i] != tc.want[i] {
						t.Fatalf("PushFrames+Drain frame[%d] = %q, want %q (all=%q)", i, got[i], tc.want[i], got)
					}
				}
			})
		}

		// Replay trailing raw lines absorbed by an open lower-skipped candidate
		// when deferredComplete is ultimately selected at EOF or on invalidation.
		trailingSetup := []string{
			`{"response"`,
			`: {"nested"`,
			":",
			`: {"candidates":[]}}`,
		}
		wantTrailingResponse := "{\"response\"\n: {\"candidates\":[]}}"
		trailingCases := []struct {
			name  string
			lines []string
			want  []string
		}{
			{
				name:  "deferred response with trailing raw 402 absorbed by open candidate at EOF",
				lines: append(append([]string(nil), trailingSetup...), `{"error":{"code":402}}`),
				want:  []string{wantTrailingResponse, `{"error":{"code":402}}`},
			},
			{
				name:  "deferred response with trailing multiline raw 402 absorbed by open candidate at EOF",
				lines: append(append([]string(nil), trailingSetup...), `{"error":`, `{"code":402}}`),
				want:  []string{wantTrailingResponse, "{\"error\":\n{\"code\":402}}"},
			},
			{
				name:  "deferred response with trailing raw 402 followed by data: [DONE]",
				lines: append(append([]string(nil), trailingSetup...), `{"error":{"code":402}}`, "data: [DONE]"),
				want:  []string{wantTrailingResponse, `{"error":{"code":402}}`},
			},
			{
				name:  "deferred response with trailing raw 402 followed by invalidating line",
				lines: append(append([]string(nil), trailingSetup...), `{"error":{"code":402}}`, "not-json"),
				want:  []string{wantTrailingResponse, `{"error":{"code":402}}`},
			},
			{
				name:  "deferred response with trailing raw 402 followed by data: {n:1}",
				lines: append(append([]string(nil), trailingSetup...), `{"error":{"code":402}}`, `data: {"n":1}`),
				want:  []string{wantTrailingResponse, `{"error":{"code":402}}`, `{"n":1}`},
			},
			{
				name:  "open lower-skipped candidate completing cleanly does not replay absorbed line",
				lines: append(append([]string(nil), trailingSetup...), `{"error":{"code":402}}`, "}}"),
				want:  []string{"{\"response\"\n: {\"nested\"\n:\n{\"error\":{\"code\":402}}\n}}"},
			},
		}

		for _, tc := range trailingCases {
			t.Run("Push+Flush/"+tc.name, func(t *testing.T) {
				asm := NewSSEJSONAssembler(4096)
				var scratch []byte
				var got []string
				for _, line := range tc.lines {
					scratch = append(scratch[:0], line...)
					if frame := asm.Push(scratch); frame != nil {
						got = append(got, string(frame))
					}
				}
				for frame := asm.Flush(); frame != nil; frame = asm.Flush() {
					got = append(got, string(frame))
				}
				if asm.HasPending() {
					t.Fatal("HasPending() = true after Flush(), want false")
				}
				if len(got) != len(tc.want) {
					t.Fatalf("Push+Flush emitted %d frames %q, want %d frames %q", len(got), got, len(tc.want), tc.want)
				}
				for i := range tc.want {
					if got[i] != tc.want[i] {
						t.Fatalf("Push+Flush frame[%d] = %q, want %q (all=%q)", i, got[i], tc.want[i], got)
					}
				}
			})

			t.Run("PushFrames+Drain/"+tc.name, func(t *testing.T) {
				asm := NewSSEJSONAssembler(4096)
				var scratch []byte
				var got []string
				for _, line := range tc.lines {
					scratch = append(scratch[:0], line...)
					for _, frame := range asm.PushFrames(scratch) {
						got = append(got, string(frame))
					}
				}
				for _, frame := range asm.Drain() {
					got = append(got, string(frame))
				}
				if asm.HasPending() {
					t.Fatal("HasPending() = true after Drain(), want false")
				}
				if len(got) != len(tc.want) {
					t.Fatalf("PushFrames+Drain emitted %d frames %q, want %d frames %q", len(got), got, len(tc.want), tc.want)
				}
				for i := range tc.want {
					if got[i] != tc.want[i] {
						t.Fatalf("PushFrames+Drain frame[%d] = %q, want %q (all=%q)", i, got[i], tc.want[i], got)
					}
				}
			})
		}

		t.Run("deferredTrailing stays strictly bounded by maxBytes", func(t *testing.T) {
			const maxTrailingBytes = 64
			const entryOverhead = 24
			asm := NewSSEJSONAssembler(maxTrailingBytes)
			for _, line := range trailingSetup {
				if frames := asm.PushFrames([]byte(line)); frames != nil {
					t.Fatalf("setup line %q returned %q, want nil", line, frames)
				}
			}
			// Repeatedly feed comment lines that keep the open candidate alive;
			// overflowing maxBytes must flush deferredComplete and replay cleanly
			// while keeping buffered trailing memory strictly <= maxBytes.
			var got []string
			for i := 0; i < 200; i++ {
				for _, frame := range asm.PushFrames([]byte(": keepalive")) {
					got = append(got, string(frame))
				}
				if realBytes := cap(asm.deferredTrailing)*entryOverhead + asm.deferredTrailingDataBytes; realBytes > maxTrailingBytes {
					t.Fatalf("iteration %d: cap(%d)*%d + data(%d) = %d, want <= %d", i, cap(asm.deferredTrailing), entryOverhead, asm.deferredTrailingDataBytes, realBytes, maxTrailingBytes)
				}
			}
			for _, frame := range asm.Drain() {
				got = append(got, string(frame))
			}
			if len(got) != 1 || got[0] != wantTrailingResponse {
				t.Fatalf("PushFrames+Drain = %q, want [%q]", got, wantTrailingResponse)
			}
			if asm.HasPending() {
				t.Fatal("HasPending() = true after Drain(), want false")
			}
		})

		t.Run("trailing budget overflow flushes deferred response and delivers subsequent 402", func(t *testing.T) {
			const maxTrailingBytes = 64
			const entryOverhead = 24
			lines := append([]string(nil), trailingSetup...)
			for i := 0; i < 6; i++ {
				lines = append(lines, ": keepalive")
			}
			lines = append(lines, `{"error":{"code":402}}`)
			want := []string{wantTrailingResponse, `{"error":{"code":402}}`}

			t.Run("PushFrames+Drain", func(t *testing.T) {
				asm := NewSSEJSONAssembler(maxTrailingBytes)
				var scratch []byte
				var got []string
				for i, line := range lines {
					scratch = append(scratch[:0], line...)
					for _, frame := range asm.PushFrames(scratch) {
						got = append(got, string(frame))
					}
					if realBytes := cap(asm.deferredTrailing)*entryOverhead + asm.deferredTrailingDataBytes; realBytes > maxTrailingBytes {
						t.Fatalf("line %d (%q): cap(%d)*%d + data(%d) = %d, want <= %d", i, line, cap(asm.deferredTrailing), entryOverhead, asm.deferredTrailingDataBytes, realBytes, maxTrailingBytes)
					}
				}
				for _, frame := range asm.Drain() {
					got = append(got, string(frame))
				}
				if asm.HasPending() {
					t.Fatal("HasPending() = true after Drain(), want false")
				}
				if len(got) != len(want) {
					t.Fatalf("PushFrames+Drain emitted %d frames %q, want %d frames %q", len(got), got, len(want), want)
				}
				for i := range want {
					if got[i] != want[i] {
						t.Fatalf("PushFrames+Drain frame[%d] = %q, want %q (all=%q)", i, got[i], want[i], got)
					}
				}
			})

			t.Run("Push+Flush", func(t *testing.T) {
				asm := NewSSEJSONAssembler(maxTrailingBytes)
				var scratch []byte
				var got []string
				for i, line := range lines {
					scratch = append(scratch[:0], line...)
					if frame := asm.Push(scratch); frame != nil {
						got = append(got, string(frame))
					}
					if realBytes := cap(asm.deferredTrailing)*entryOverhead + asm.deferredTrailingDataBytes; realBytes > maxTrailingBytes {
						t.Fatalf("line %d (%q): cap(%d)*%d + data(%d) = %d, want <= %d", i, line, cap(asm.deferredTrailing), entryOverhead, asm.deferredTrailingDataBytes, realBytes, maxTrailingBytes)
					}
				}
				for frame := asm.Flush(); frame != nil; frame = asm.Flush() {
					got = append(got, string(frame))
				}
				if asm.HasPending() {
					t.Fatal("HasPending() = true after Flush(), want false")
				}
				if len(got) != len(want) {
					t.Fatalf("Push+Flush emitted %d frames %q, want %d frames %q", len(got), got, len(want), want)
				}
				for i := range want {
					if got[i] != want[i] {
						t.Fatalf("Push+Flush frame[%d] = %q, want %q (all=%q)", i, got[i], want[i], got)
					}
				}
			})
		})

		t.Run("repeated empty lines account for 24-byte slice header overhead and flush cleanly", func(t *testing.T) {
			const maxTrailingBytes = 64
			const entryOverhead = 24
			const emptyLineCount = 20
			want := []string{wantTrailingResponse, `{"error":{"code":402}}`}

			t.Run("PushFrames+Drain", func(t *testing.T) {
				asm := NewSSEJSONAssembler(maxTrailingBytes)
				for _, line := range trailingSetup {
					if frames := asm.PushFrames([]byte(line)); frames != nil {
						t.Fatalf("setup line %q returned %q, want nil", line, frames)
					}
				}
				var got []string
				flushedAt := -1
				for i := 0; i < emptyLineCount; i++ {
					frames := asm.PushFrames([]byte(""))
					if len(frames) > 0 && flushedAt < 0 {
						flushedAt = i
					}
					for _, frame := range frames {
						got = append(got, string(frame))
					}
					if realBytes := cap(asm.deferredTrailing)*entryOverhead + asm.deferredTrailingDataBytes; realBytes > maxTrailingBytes {
						t.Fatalf("empty line %d: cap(%d)*%d + data(%d) = %d, want <= %d", i, cap(asm.deferredTrailing), entryOverhead, asm.deferredTrailingDataBytes, realBytes, maxTrailingBytes)
					}
				}
				// With maxBytes=64 and 24-byte overhead per entry, 2 empty lines take
				// 48 bytes and the 3rd empty line (index 2 -> 72 > 64) triggers flush.
				if flushedAt != 2 {
					t.Fatalf("empty-line flush triggered at index %d, want 2", flushedAt)
				}
				for _, frame := range asm.PushFrames([]byte(`{"error":{"code":402}}`)) {
					got = append(got, string(frame))
				}
				for _, frame := range asm.Drain() {
					got = append(got, string(frame))
				}
				if asm.HasPending() {
					t.Fatal("HasPending() = true after Drain(), want false")
				}
				if len(got) != len(want) {
					t.Fatalf("PushFrames+Drain emitted %d frames %q, want %d frames %q", len(got), got, len(want), want)
				}
				for i := range want {
					if got[i] != want[i] {
						t.Fatalf("PushFrames+Drain frame[%d] = %q, want %q (all=%q)", i, got[i], want[i], got)
					}
				}
			})

			t.Run("Push+Flush", func(t *testing.T) {
				asm := NewSSEJSONAssembler(maxTrailingBytes)
				for _, line := range trailingSetup {
					if frame := asm.Push([]byte(line)); frame != nil {
						t.Fatalf("setup line %q returned %q, want nil", line, string(frame))
					}
				}
				var got []string
				flushedAt := -1
				for i := 0; i < emptyLineCount; i++ {
					if frame := asm.Push([]byte("")); frame != nil {
						if flushedAt < 0 {
							flushedAt = i
						}
						got = append(got, string(frame))
					}
					if realBytes := cap(asm.deferredTrailing)*entryOverhead + asm.deferredTrailingDataBytes; realBytes > maxTrailingBytes {
						t.Fatalf("empty line %d: cap(%d)*%d + data(%d) = %d, want <= %d", i, cap(asm.deferredTrailing), entryOverhead, asm.deferredTrailingDataBytes, realBytes, maxTrailingBytes)
					}
				}
				if flushedAt != 2 {
					t.Fatalf("empty-line flush triggered at index %d, want 2", flushedAt)
				}
				if frame := asm.Push([]byte(`{"error":{"code":402}}`)); frame != nil {
					got = append(got, string(frame))
				}
				for frame := asm.Flush(); frame != nil; frame = asm.Flush() {
					got = append(got, string(frame))
				}
				if asm.HasPending() {
					t.Fatal("HasPending() = true after Flush(), want false")
				}
				if len(got) != len(want) {
					t.Fatalf("Push+Flush emitted %d frames %q, want %d frames %q", len(got), got, len(want), want)
				}
				for i := range want {
					if got[i] != want[i] {
						t.Fatalf("Push+Flush frame[%d] = %q, want %q (all=%q)", i, got[i], want[i], got)
					}
				}
			})
		})

		t.Run("deferredTrailing slice capacity stays strictly within maxBytes budget", func(t *testing.T) {
			const entryOverhead = 24
			trailingPayloadBytes := func(asm *SSEJSONAssembler) int {
				total := 0
				for _, entry := range asm.deferredTrailing {
					total += len(entry)
				}
				return total
			}

			t.Run("maxBytes=72 exact cap=3 across 3 empty lines then flushes on 4th", func(t *testing.T) {
				const maxTrailingBytes = 72
				want := []string{wantTrailingResponse, `{"error":{"code":402}}`}

				for _, useFrames := range []bool{true, false} {
					mode := "PushFrames+Drain"
					if !useFrames {
						mode = "Push+Flush"
					}
					t.Run(mode, func(t *testing.T) {
						asm := NewSSEJSONAssembler(maxTrailingBytes)
						var got []string
						pushLine := func(line string) int {
							if useFrames {
								frames := asm.PushFrames([]byte(line))
								for _, f := range frames {
									got = append(got, string(f))
								}
								return len(frames)
							}
							if f := asm.Push([]byte(line)); f != nil {
								got = append(got, string(f))
								return 1
							}
							return 0
						}

						for _, line := range trailingSetup {
							if n := pushLine(line); n != 0 {
								t.Fatalf("setup line %q emitted %d frames, want 0", line, n)
							}
						}
						for i := 1; i <= 3; i++ {
							if n := pushLine(""); n != 0 {
								t.Fatalf("empty line %d emitted %d frames prematurely, want 0", i, n)
							}
							payloadBytes := trailingPayloadBytes(asm)
							realBytes := cap(asm.deferredTrailing)*entryOverhead + payloadBytes
							if realBytes > maxTrailingBytes {
								t.Fatalf("empty line %d: cap(%d)*%d + payload(%d) = %d, want <= %d", i, cap(asm.deferredTrailing), entryOverhead, payloadBytes, realBytes, maxTrailingBytes)
							}
							if len(asm.deferredTrailing) != i {
								t.Fatalf("empty line %d: len(deferredTrailing) = %d, want %d", i, len(asm.deferredTrailing), i)
							}
						}
						if cap(asm.deferredTrailing) != 3 {
							t.Fatalf("after 3 empty lines with maxBytes=72: cap(deferredTrailing) = %d, want 3", cap(asm.deferredTrailing))
						}

						// 4th empty line overflows 72 bytes and must flush deferredComplete cleanly.
						if n := pushLine(""); n != 1 {
							t.Fatalf("4th empty line emitted %d frames, want 1", n)
						}
						if cap(asm.deferredTrailing) != 0 {
							t.Fatalf("after overflow flush: cap(deferredTrailing) = %d, want 0", cap(asm.deferredTrailing))
						}
						pushLine(`{"error":{"code":402}}`)
						if useFrames {
							for _, f := range asm.Drain() {
								got = append(got, string(f))
							}
						} else {
							for f := asm.Flush(); f != nil; f = asm.Flush() {
								got = append(got, string(f))
							}
						}
						if asm.HasPending() {
							t.Fatal("HasPending() = true after EOF drain, want false")
						}
						if len(got) != len(want) {
							t.Fatalf("%s emitted %d frames %q, want %d frames %q", mode, len(got), got, len(want), want)
						}
						for i := range want {
							if got[i] != want[i] {
								t.Fatalf("%s frame[%d] = %q, want %q (all=%q)", mode, i, got[i], want[i], got)
							}
						}
					})
				}
			})

			t.Run("non-empty line with len<cap exceeding cap*24+dataBytes flushes cleanly", func(t *testing.T) {
				const maxTrailingBytes = 200
				want := []string{wantTrailingResponse, `{"error":{"code":402}}`}

				for _, useFrames := range []bool{true, false} {
					mode := "PushFrames+Drain"
					if !useFrames {
						mode = "Push+Flush"
					}
					t.Run(mode, func(t *testing.T) {
						asm := NewSSEJSONAssembler(maxTrailingBytes)
						var got []string
						pushLine := func(line string) int {
							if useFrames {
								frames := asm.PushFrames([]byte(line))
								for _, f := range frames {
									got = append(got, string(f))
								}
								return len(frames)
							}
							if f := asm.Push([]byte(line)); f != nil {
								got = append(got, string(f))
								return 1
							}
							return 0
						}

						for _, line := range trailingSetup {
							if n := pushLine(line); n != 0 {
								t.Fatalf("setup line %q emitted %d frames, want 0", line, n)
							}
						}
						// 5 empty lines grow cap to 8 (8*24 = 192 <= 200) while len=5 < cap=8.
						for i := 1; i <= 5; i++ {
							if n := pushLine(""); n != 0 {
								t.Fatalf("empty line %d emitted %d frames, want 0", i, n)
							}
							if realBytes := cap(asm.deferredTrailing)*entryOverhead + trailingPayloadBytes(asm); realBytes > maxTrailingBytes {
								t.Fatalf("empty line %d: realBytes = %d, want <= %d", i, realBytes, maxTrailingBytes)
							}
						}
						if len(asm.deferredTrailing) != 5 || cap(asm.deferredTrailing) != 8 {
							t.Fatalf("after 5 empty lines: len=%d cap=%d, want len=5 cap=8", len(asm.deferredTrailing), cap(asm.deferredTrailing))
						}
						// 11-byte comment fits len-based budget (6*24+11=155<=200) but would
						// push cap*24 + dataBytes = 8*24 + 11 = 203 > 200, so it must flush.
						if n := pushLine(": keepalive"); n != 1 {
							t.Fatalf("overflowing non-empty line emitted %d frames, want 1", n)
						}
						if realBytes := cap(asm.deferredTrailing)*entryOverhead + trailingPayloadBytes(asm); realBytes > maxTrailingBytes {
							t.Fatalf("after non-empty overflow: realBytes = %d, want <= %d", realBytes, maxTrailingBytes)
						}
						pushLine(`{"error":{"code":402}}`)
						if useFrames {
							for _, f := range asm.Drain() {
								got = append(got, string(f))
							}
						} else {
							for f := asm.Flush(); f != nil; f = asm.Flush() {
								got = append(got, string(f))
							}
						}
						if asm.HasPending() {
							t.Fatal("HasPending() = true after EOF drain, want false")
						}
						if len(got) != len(want) {
							t.Fatalf("%s emitted %d frames %q, want %d frames %q", mode, len(got), got, len(want), want)
						}
						for i := range want {
							if got[i] != want[i] {
								t.Fatalf("%s frame[%d] = %q, want %q (all=%q)", mode, i, got[i], want[i], got)
							}
						}
					})
				}
			})
		})

		t.Run("truncated trailing raw JSON preserves HasPending after Drain and Flush at EOF", func(t *testing.T) {
			lines := append(append([]string(nil), trailingSetup...), `{"error":`)

			t.Run("PushFrames+Drain", func(t *testing.T) {
				asm := NewSSEJSONAssembler(4096)
				var scratch []byte
				for _, line := range lines {
					scratch = append(scratch[:0], line...)
					if frames := asm.PushFrames(scratch); len(frames) != 0 {
						t.Fatalf("line %q returned premature frames %q, want nil", line, frames)
					}
				}
				frames := asm.Drain()
				if len(frames) != 1 || string(frames[0]) != wantTrailingResponse {
					t.Fatalf("Drain() = %q, want [%q]", frames, wantTrailingResponse)
				}
				if !asm.HasPending() {
					t.Fatal("HasPending() = false after Drain() with truncated trailing JSON, want true")
				}
				if second := asm.Drain(); len(second) != 0 {
					t.Fatalf("second Drain() = %q, want nil", second)
				}
				if !asm.HasPending() {
					t.Fatal("HasPending() = false after second Drain() with truncated trailing JSON, want true")
				}
			})

			t.Run("Push+Flush", func(t *testing.T) {
				asm := NewSSEJSONAssembler(4096)
				var scratch []byte
				for _, line := range lines {
					scratch = append(scratch[:0], line...)
					if frame := asm.Push(scratch); frame != nil {
						t.Fatalf("line %q returned premature frame %q, want nil", line, string(frame))
					}
				}
				var got []string
				for frame := asm.Flush(); frame != nil; frame = asm.Flush() {
					got = append(got, string(frame))
				}
				if len(got) != 1 || got[0] != wantTrailingResponse {
					t.Fatalf("Flush() emitted %q, want [%q]", got, wantTrailingResponse)
				}
				if !asm.HasPending() {
					t.Fatal("HasPending() = false after Flush() with truncated trailing JSON, want true")
				}
			})
		})

		// Verify nil receiver safety for PushFrames and Drain.
		var nilAsm *SSEJSONAssembler
		if frames := nilAsm.PushFrames([]byte(`data: {"nil":true}`)); len(frames) != 1 || string(frames[0]) != `{"nil":true}` {
			t.Fatalf("nil receiver PushFrames = %q, want [{\"nil\":true}]", frames)
		}
		if frames := nilAsm.PushFrames([]byte("data: [DONE]")); frames != nil {
			t.Fatalf("nil receiver PushFrames([DONE]) = %q, want nil", frames)
		}
		if frames := nilAsm.Drain(); frames != nil {
			t.Fatalf("nil receiver Drain() = %q, want nil", frames)
		}
		if frame := nilAsm.Flush(); frame != nil {
			t.Fatalf("nil receiver Flush() = %q, want nil", frame)
		}
	})
}

func TestSSEJSONAssembler_SingleCandidateMultilineArrayLinearAllocs(t *testing.T) {
	const itemCount = 512
	lines := make([][]byte, 0, itemCount+2)
	lines = append(lines, []byte("["))
	for i := 0; i < itemCount; i++ {
		sep := ","
		if i == itemCount-1 {
			sep = ""
		}
		lines = append(lines, []byte(fmt.Sprintf(`{"id":%d,"text":"item-%d"}%s`, i, i, sep)))
	}
	lines = append(lines, []byte("]"))

	asm := NewSSEJSONAssembler(1024 * 1024)
	var got []byte
	for i, line := range lines {
		got = asm.Push(line)
		if i < len(lines)-1 && got != nil {
			t.Fatalf("line %d returned premature payload", i)
		}
	}
	if got == nil || !strings.Contains(string(got), `"id":0`) || !strings.Contains(string(got), `"id":511`) {
		t.Fatalf("reassembled 512-item array missing expected items (len=%d)", len(got))
	}
	if asm.HasPending() {
		t.Fatal("HasPending() = true after completing 512-item array")
	}

	allocs := testing.AllocsPerRun(5, func() {
		a := NewSSEJSONAssembler(1024 * 1024)
		for _, line := range lines {
			a.Push(line)
		}
	})
	if allocs >= 100 {
		t.Fatalf("512-item multiline array performed %.1f allocs/run, want < 100", allocs)
	}

	const runs = 5
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for r := 0; r < runs; r++ {
		a := NewSSEJSONAssembler(1024 * 1024)
		for _, line := range lines {
			a.Push(line)
		}
	}
	runtime.ReadMemStats(&after)
	bytesPerRun := (after.TotalAlloc - before.TotalAlloc) / runs
	if bytesPerRun >= 200*1024 {
		t.Fatalf("512-item multiline array allocated %d bytes/run, want < %d", bytesPerRun, 200*1024)
	}
}
