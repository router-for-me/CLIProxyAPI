package auth

import (
	"net/http"
	"testing"
	"time"
)

func TestModelCooldownRetryAfterIsCappedForClients(t *testing.T) {
	err := newModelCooldownError("gpt-6.2-sol", "codex", 90*time.Hour)
	if got := SafeResponseHeaders(err).Get("Retry-After"); got != "600" {
		t.Fatalf("Retry-After = %q, want 600", got)
	}
	if err.resetIn != 90*time.Hour {
		t.Fatalf("internal resetIn changed to %v", err.resetIn)
	}
}

func TestShortRetryAfterHintsAreUnchanged(t *testing.T) {
	if got := newModelCooldownError("m", "p", 5*time.Second).Headers().Get("Retry-After"); got != "5" {
		t.Fatalf("model cooldown Retry-After = %q, want 5", got)
	}
	if got := SafeResponseHeaders(NewHomeConcurrencyBusyError("busy", 5*time.Second)).Get("Retry-After"); got != "5" {
		t.Fatalf("busy Retry-After = %q, want 5", got)
	}
}

func TestHomeConcurrencyBusyRetryAfterIsCapped(t *testing.T) {
	if got := SafeResponseHeaders(NewHomeConcurrencyBusyError("busy", 3*time.Hour)).Get("Retry-After"); got != "600" {
		t.Fatalf("busy Retry-After = %q, want 600", got)
	}
}

func TestCapRetryAfterHeaders(t *testing.T) {
	src := http.Header{}
	src.Set("Retry-After", "324267")
	src.Set("Retry-After-Ms", "324267000")
	src.Set("X-Other", "324267")
	clone := src.Clone()
	CapRetryAfterHeaders(clone)
	if got := clone.Get("Retry-After"); got != "600" {
		t.Fatalf("Retry-After = %q, want 600", got)
	}
	if got := clone.Get("Retry-After-Ms"); got != "600000" {
		t.Fatalf("Retry-After-Ms = %q, want 600000", got)
	}
	if got := clone.Get("X-Other"); got != "324267" {
		t.Fatalf("X-Other = %q, want unchanged", got)
	}

	cases := map[string][2]string{
		"short seconds":  {"Retry-After", "5"},
		"exact cap":      {"Retry-After", "600"},
		"short ms":       {"Retry-After-Ms", "1500"},
		"near date":      {"Retry-After", time.Now().Add(time.Minute).UTC().Format(http.TimeFormat)},
		"unparseable":    {"Retry-After", "soon"},
		"other header":   {"X-Ratelimit-Reset", "999999"},
		"lowercase name": {"retry-after", "7"},
	}
	for name, tc := range cases {
		if got := CapRetryAfterValue(tc[0], tc[1]); got != tc[1] {
			t.Fatalf("%s: CapRetryAfterValue(%q, %q) = %q, want unchanged", name, tc[0], tc[1], got)
		}
	}
	far := time.Now().Add(48 * time.Hour).UTC().Format(http.TimeFormat)
	if got := CapRetryAfterValue("Retry-After", far); got != "600" {
		t.Fatalf("far HTTP-date = %q, want 600", got)
	}
}
