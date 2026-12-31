package pluginhost

import (
	"net/http"
	"testing"
)

func TestCanonicalHeaderMergesKeysThatDifferOnlyInCase(t *testing.T) {
	got := canonicalHeader(http.Header{
		"content-encoding": []string{"br"},
		"Content-Encoding": []string{"gzip"},
		"bad key":          []string{"kept verbatim"},
	})
	if values := got["Content-Encoding"]; len(values) != 2 || values[0] != "gzip" || values[1] != "br" {
		t.Fatalf("Content-Encoding = %v, want [gzip br] with the canonical key first", values)
	}
	if got.Get("bad key") != "kept verbatim" {
		t.Fatalf("invalid header name was rewritten: %v", got)
	}
	if got == nil || len(got) != 2 {
		t.Fatalf("header count = %d, want 2: %v", len(got), got)
	}
	if canonicalHeader(nil) != nil {
		t.Fatal("canonicalHeader(nil) = non-nil, want nil")
	}
}
