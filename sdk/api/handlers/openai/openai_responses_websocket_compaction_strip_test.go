package openai

import (
	"testing"

	"github.com/MoeForge/moego/ojson"
)

func TestNormalizeResponseSubsequentRequestReplacesAndStripsCompactionMarkers(t *testing.T) {
	lastReq := []byte(`{"model":"gpt-5","input":[{"type":"message","role":"user","content":"old"}]}`)
	nextReq := []byte(`{"type":"response.create","input":[{"type":"compaction","encrypted_content":"abc"},{"type":"message","role":"user","content":"new"}]}`)

	// Without compaction replay bypass, explicit compaction items replace the stale
	// transcript and are stripped so unsupported targets never receive them.
	got, _, errMsg := normalizeResponseSubsequentRequest(nextReq, lastReq, nil, "resp_1", nil, false, false)
	if errMsg != nil {
		t.Fatalf("normalizeResponseSubsequentRequest() error = %v", errMsg)
	}
	input := ojson.GetBytesNoCopy(got, "input").Array()
	if len(input) != 1 || input[0].Get("type").String() != "message" || input[0].Get("content").String() != "new" {
		t.Fatalf("got input = %s, want only the replacement message without compaction marker", ojson.GetBytesNoCopy(got, "input").Raw)
	}

	// With bypass enabled, the compaction marker is preserved verbatim.
	kept, _, errMsg := normalizeResponseSubsequentRequest(nextReq, lastReq, nil, "resp_1", nil, false, true)
	if errMsg != nil {
		t.Fatalf("normalizeResponseSubsequentRequest(bypass=true) error = %v", errMsg)
	}
	keptInput := ojson.GetBytesNoCopy(kept, "input").Array()
	if len(keptInput) != 2 || keptInput[0].Get("type").String() != "compaction" {
		t.Fatalf("got input = %s, want compaction marker preserved when bypass=true", ojson.GetBytesNoCopy(kept, "input").Raw)
	}
}
