package interactions

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	translatorcommon "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/common"
)

func TestAntigravityInteractionsBuildsAndValidatesMedia(t *testing.T) {
	const payload = `{"input":[{"type":"user_input","content":[{"type":"text","text":"read it"},%s]}]}`
	for _, part := range []string{
		`{"type":"document","mime_type":"application/octet-stream","data":"QUJD"}`,
		`{"type":"audio","data":"QUJD"}`,
		`{"type":"document","mime_type":"APPLICATION/OCTET-STREAM","uri":"gs://bucket/doc"}`,
		`{"type":"file","file":{"file_data":"data:;base64,QUJD"}}`,
	} {
		body, err := ConvertInteractionsRequestToAntigravity("gemini-3-flash", []byte(strings.Replace(payload, "%s", part, 1)), false)
		var unsupported *translatorcommon.UnsupportedPartError
		if !errors.As(err, &unsupported) || unsupported.StatusCode() != 400 || !unsupported.IsRequestScoped() {
			t.Fatalf("expected MIME validation error, got %v; body: %s", err, body)
		}
	}
	// A JSON-valid control character must be encoded as JSON, not as a Go string literal.
	const part = `{"type":"document","mime_type":"application/pdf","data":"QUJD\u000bRA=="}`
	body, err := ConvertInteractionsRequestToAntigravity("gemini-3-flash", []byte(strings.Replace(payload, "%s", part, 1)), false)
	if err != nil || !ojson.ValidBytes(body) {
		t.Fatalf("invalid JSON construction: %v; body: %s", err, body)
	}
	media := ojson.GetBytesNoCopy(body, "request.contents.0.parts.1.inlineData")
	if media.Get("mimeType").String() != "application/pdf" || media.Get("data").String() != "QUJD\vRA==" {
		t.Fatalf("attachment data was changed: %s", body)
	}
}

func TestAntigravityInteractionsGeneratesUniqueFallbackIDs(t *testing.T) {
	response := []byte(`{"response":{"candidates":[{"content":{"parts":[{"functionCall":{"name":"first","args":{}}},{"functionCall":{"name":"second","args":{}}}]}}]}}`)
	seen := map[string]bool{}
	addID := func(id, prefix string) {
		t.Helper()
		if seen[id] || !strings.HasPrefix(id, prefix) {
			t.Fatalf("missing or repeated ID %q", id)
		}
		seen[id] = true
	}
	for range 64 {
		var state any
		frames := ConvertAntigravityResponseToInteractions(t.Context(), "gemini-3-flash", nil, nil, response, &state)
		interactionIDs, stepIDs := 0, 0
		for _, frame := range frames {
			_, data, _ := bytes.Cut(frame, []byte("\ndata: "))
			switch ojson.GetBytesNoCopy(data, "event_type").String() {
			case "interaction.created":
				addID(ojson.GetBytesNoCopy(data, "interaction.id").String(), "interaction_")
				interactionIDs++
			case "step.start":
				addID(ojson.GetBytesNoCopy(data, "step.id").String(), "step_")
				stepIDs++
			}
		}
		if interactionIDs != 1 || stepIDs != 2 {
			t.Fatalf("unexpected streaming IDs: %q", frames)
		}
		body := ConvertAntigravityResponseToInteractionsNonStream(t.Context(), "gemini-3-flash", nil, nil, response, nil)
		addID(ojson.GetBytesNoCopy(body, "id").String(), "interaction_")
		steps := ojson.GetBytesNoCopy(body, "steps").Array()
		if len(steps) != 2 {
			t.Fatalf("unexpected steps: %s", body)
		}
		for _, step := range steps {
			id := step.Get("id").String()
			addID(id, "step_")
			if step.Get("call_id").String() != id {
				t.Fatalf("tool call and step IDs differ: %s", body)
			}
		}
	}
}

func TestAntigravityInteractionsPreservesExplicitToolIDsAndDisambiguatesRepeats(t *testing.T) {
	response := []byte(`{"response":{"candidates":[{"content":{"parts":[
		{"functionCall":{"id":"upstream","name":"first","args":{}}},
		{"functionCall":{"call_id":"upstream","name":"second","args":{}},"thoughtSignature":"sig"},
		{"functionCall":{"name":"third","args":{}}}
	]}}]}}`)
	check := func(steps []ojson.Result) {
		t.Helper()
		if len(steps) != 3 {
			t.Fatalf("unexpected call steps: %v", steps)
		}
		first, second, third := steps[0].Get("id").String(), steps[1].Get("id").String(), steps[2].Get("id").String()
		if first != "upstream" || !strings.HasPrefix(second, "step_") || !strings.HasSuffix(second, "_2") ||
			!strings.HasPrefix(third, "step_") || !strings.HasSuffix(third, "_3") || second == third {
			t.Fatalf("invalid tool IDs: %q, %q, %q", first, second, third)
		}
		for _, step := range steps {
			if step.Get("call_id").String() != step.Get("id").String() {
				t.Fatalf("call ID differs from step ID: %s", step.Raw)
			}
		}
	}
	var state any
	frames := ConvertAntigravityResponseToInteractions(t.Context(), "gemini-3-flash", nil, nil, response, &state)
	var calls []ojson.Result
	for _, payload := range findAntigravityInteractionsEventPayloads(frames, "step.start") {
		if step := ojson.GetBytesNoCopy(payload, "step"); step.Get("type").String() == "function_call" {
			calls = append(calls, step)
		}
	}
	check(calls)
	body := ConvertAntigravityResponseToInteractionsNonStream(t.Context(), "gemini-3-flash", nil, nil, response, nil)
	calls = nil
	for _, step := range ojson.GetBytesNoCopy(body, "steps").Array() {
		if step.Get("type").String() == "function_call" {
			calls = append(calls, step)
		}
	}
	check(calls)
}

func TestAntigravityInteractionsSniffsRealMediaAndWarnsOnUnsupportedParts(t *testing.T) {
	const gif = "R0lGODlhAQABAIAAAAAAAP///yH5BAEAAAAALAAAAAABAAEAAAIBRAA7"
	const png = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+jRZkAAAAASUVORK5CYII="
	const response = `{"response":{"candidates":[{"content":{"parts":[
		{"text":"here"},
		{"inlineData":{"data":"` + png + `"}},
		{"inline_data":{"mime_type":"application/octet-stream","data":"` + gif + `"}},
		{"inlineData":{"data":"AAAA"}},
		{"inlineData":{"mimeType":"application/octet-stream","data":"QUJD"}},
		{"inlineData":{"mimeType":"application/pdf","data":"JVBERi0="}},
		{"text":"done"}
	]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":5,"totalTokenCount":8}}}`
	check := func(parts []ojson.Result) {
		t.Helper()
		if len(parts) != 5 || parts[0].Get("text").String() != "here" || parts[4].Get("text").String() != "done" {
			t.Fatalf("content was lost, reordered, or emitted for unknown media: %v", parts)
		}
		for i, want := range [][3]string{{"image", "image/png", png}, {"image", "image/gif", gif}, {"document", "application/pdf", "JVBERi0="}} {
			part := parts[i+1]
			if part.Get("type").String() != want[0] || part.Get("mime_type").String() != want[1] || part.Get("data").String() != want[2] {
				t.Fatalf("invalid media part %d: %s", i, part.Raw)
			}
		}
	}
	body := ConvertAntigravityResponseToInteractionsNonStream(t.Context(), "gemini-3-flash", nil, nil, []byte(response), nil)
	var parts []ojson.Result
	for _, step := range ojson.GetBytesNoCopy(body, "steps").Array() {
		parts = append(parts, step.Get("content.0"))
	}
	check(parts)
	if ojson.GetBytesNoCopy(body, "warnings.0.code").String() != "unsupported_inline_media" || ojson.GetBytesNoCopy(body, "status").String() != "completed" {
		t.Fatalf("non-stream response is missing the diagnostic or completion: %s", body)
	}
	var state any
	frames := ConvertAntigravityResponseToInteractions(t.Context(), "gemini-3-flash", nil, nil, []byte(response), &state)
	parts = nil
	for _, delta := range findAntigravityInteractionsEventPayloads(frames, "step.delta") {
		parts = append(parts, ojson.GetBytesNoCopy(delta, "delta"))
	}
	check(parts)
	completed := findAntigravityInteractionsEventPayloads(frames, "interaction.completed")
	if len(completed) != 1 || ojson.GetBytesNoCopy(completed[0], "warnings.0.code").String() != "unsupported_inline_media" ||
		ojson.GetBytesNoCopy(completed[0], "interaction.status").String() != "completed" || countAntigravityInteractionsEvents(frames, "done") != 1 {
		t.Fatalf("stream lost diagnostic or terminal events: %q", frames)
	}
}
