package aggregate

import (
	"strconv"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/cpauk/model"
)

func TestMatchModelPattern(t *testing.T) {
	for _, tc := range []struct {
		pattern, value string
		want           bool
	}{
		{"deepseek-v4.1-flash", "deepseek-v4.1-flash", true},
		{"deepseek-v4.1-flash", "deepseek-v4.1-flash-eco", false},
		{"deepseek-v4.1-flash*", "deepseek-v4.1-flash-eco", true},
		{"deepseek-v4.1-flash*", "deepseek-v4.1-flash", true},
		{"*-eco", "deepseek-v4.1-flash-eco", true},
		{"*-eco", "deepseek-v4.1-flash", false},
		{"gpt-*-mini*", "gpt-4o-mini-2024", true},
		{"gpt-*-mini*", "gpt-4o", false},
		{"a*b*c", "abc", true},
		{"a*bc", "abcbc", true},
		{"ab*ba", "aba", false},
		{"openai/*", "openai/gpt-oss", true},
	} {
		if got := matchModelPattern(tc.pattern, tc.value); got != tc.want {
			t.Errorf("matchModelPattern(%q, %q) = %t, want %t", tc.pattern, tc.value, got, tc.want)
		}
	}
}

func TestResolveModelPrecedence(t *testing.T) {
	book := PriceBook{ModelAliases: []ModelAlias{
		{Pattern: "flash*", Target: "flash"},
		{Provider: "opendesign", Pattern: "flash-*", Target: "flash-od"},
		{Pattern: "flash-eco", Target: "flash-exact"},
		{Provider: "opendesign", Pattern: "flash-eco", Target: "flash-od-exact"},
	}}
	for _, tc := range []struct{ provider, model, want string }{
		{"opendesign", "flash-eco", "flash-od-exact"}, // provider exact
		{"other", "flash-eco", "flash-exact"},         // global exact
		{"opendesign", "flash-lite", "flash-od"},      // provider pattern
		{"other", "flash-lite", "flash"},              // global pattern
		{"other", "pro", "pro"},                       // unmatched
	} {
		if got := book.ResolveModel(tc.provider, tc.model); got != tc.want {
			t.Errorf("ResolveModel(%q, %q) = %q, want %q", tc.provider, tc.model, got, tc.want)
		}
	}
}

func TestApplyModelAliasResolvesFromOriginal(t *testing.T) {
	book := PriceBook{ModelAliases: []ModelAlias{{Pattern: "*-eco", Target: "flash"}}}
	event := model.Event{Provider: "opendesign", Model: "flash-eco"}

	aliased := book.ApplyModelAlias(event)
	if aliased.Model != "flash" || aliased.ModelOriginal == nil || *aliased.ModelOriginal != "flash-eco" {
		t.Fatalf("aliased = %q original %v", aliased.Model, aliased.ModelOriginal)
	}
	if again := book.ApplyModelAlias(aliased); again.Model != "flash" || *again.ModelOriginal != "flash-eco" {
		t.Fatalf("reapplying must be idempotent: %q %v", again.Model, again.ModelOriginal)
	}
	// Removing the alias and reprocessing restores the observed model.
	restored := PriceBook{}.ApplyModelAlias(aliased)
	if restored.Model != "flash-eco" || restored.ModelOriginal != nil {
		t.Fatalf("restored = %q original %v", restored.Model, restored.ModelOriginal)
	}
}

func TestValidateModelAliases(t *testing.T) {
	valid := []ModelAlias{{Pattern: "flash*", Target: "flash"}, {Provider: "p", Pattern: "x-eco", Target: "x"}}
	if err := ValidateModelAliases(valid); err != nil {
		t.Fatalf("valid aliases rejected: %v", err)
	}
	for name, aliases := range map[string][]ModelAlias{
		"missing target": {{Pattern: "a"}},
		"wildcard only":  {{Pattern: "**", Target: "a"}},
		"pattern target": {{Pattern: "a", Target: "b*"}},
		"self":           {{Pattern: "a", Target: "a"}},
		"untrimmed":      {{Pattern: " a", Target: "b"}},
		"duplicate":      {{Pattern: "a", Target: "b"}, {Pattern: "a", Target: "c"}},
		"chain":          {{Pattern: "a", Target: "b"}, {Pattern: "b", Target: "c"}},
		"provider chain": {{Pattern: "a", Target: "b"}, {Provider: "p", Pattern: "b*", Target: "c"}},
		"too long":       {{Pattern: strings.Repeat("a", model.MaxStoredStringBytes+1), Target: "b"}},
	} {
		if err := ValidateModelAliases(aliases); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
	tooMany := make([]ModelAlias, MaxModelAliases+1)
	for index := range tooMany {
		tooMany[index] = ModelAlias{Pattern: "m" + strconv.Itoa(index), Target: "t"}
	}
	if err := ValidateModelAliases(tooMany[:MaxModelAliases]); err != nil {
		t.Fatalf("exactly MaxModelAliases must be accepted: %v", err)
	}
	if err := ValidateModelAliases(tooMany); err == nil {
		t.Error("more than MaxModelAliases must be rejected")
	}
}
