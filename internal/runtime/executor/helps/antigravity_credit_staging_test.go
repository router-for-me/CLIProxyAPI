package helps_test

import (
	"context"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func TestAICodeStagingPreservesMixedCredits(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
	}{
		{"nested", `{"request":{"enabledCreditTypes":[2,4,"GOOGLE_ONE_AI"]}}`},
		{"top_level_alias", `{"enabled_credit_types":[2,4,"GOOGLE_ONE_AI"],"request":{}}`},
		{"separate_paid_signal", `{"request":{"enabledCreditTypes":[2,4],"aicode":{"enabledCredits":["GOOGLE_ONE_AI"]}}}`},
		{"aicode_only_mixed", `{"request":{"aicode":{"experience":"antigravity","enabledCredits":[2,4,"GOOGLE_ONE_AI"]}}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc := ojson.NewDocString(tc.body)
			staged := helps.StageAntigravityAICodeDefaultsDoc(doc, helps.AICodeFramingOptions{})
			if got := doc.Get("request.enabledCreditTypes").Raw; got != `[2,"GOOGLE_ONE_AI"]` {
				t.Fatalf("staged request.enabledCreditTypes = %s; want [2,\"GOOGLE_ONE_AI\"]", got)
			}
			if got := doc.Get("request.aicode.enabledCredits").Raw; got != `[2,"GOOGLE_ONE_AI"]` {
				t.Fatalf("staged request.aicode.enabledCredits = %s; want [2,\"GOOGLE_ONE_AI\"]", got)
			}
			flatDoc, _, errFrame := helps.ToAICodeGenerateContentDocWithOptions(doc, helps.AICodeFramingOptions{
				Staged: &staged,
			})
			if errFrame != nil {
				t.Fatalf("ToAICodeGenerateContentDocWithOptions error: %v", errFrame)
			}
			if got := flatDoc.Get("aicode.enabledCredits").Raw; got != `[2,"GOOGLE_ONE_AI"]` {
				t.Fatalf("wire aicode.enabledCredits = %s; want [2,\"GOOGLE_ONE_AI\"]", got)
			}
		})
	}
}

func TestAICodePreservesNonPaidCreditsWithoutGoogleOneAI(t *testing.T) {
	for _, tc := range []struct {
		name      string
		body      string
		stageOpts helps.AICodeFramingOptions
		wantRaw   string
	}{
		{
			name:    "native_aicode_non_paid_with_helium_filtered",
			body:    `{"model":"gemini-2.5-pro","request":{"aicode":{"experience":"antigravity","enabledCredits":[2,4]},"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`,
			wantRaw: `[2]`,
		},
		{
			name:      "mapped_experience_with_native_aicode_non_paid_string",
			body:      `{"model":"gemini-2.5-pro","request":{"aicode":{"enabledCredits":["OTHER_CREDIT"]},"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`,
			stageOpts: helps.AICodeFramingOptions{Experience: "antigravity"},
			wantRaw:   `["OTHER_CREDIT"]`,
		},
		{
			name:      "mapped_experience_with_enabledCreditTypes_non_paid",
			body:      `{"model":"gemini-2.5-pro","enabledCreditTypes":[2,4],"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`,
			stageOpts: helps.AICodeFramingOptions{Experience: "antigravity"},
			wantRaw:   `[2]`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc := ojson.NewDocString(tc.body)
			helps.CanonicalizeAntigravityAICodeRequestDoc(doc)
			staged := helps.StageAntigravityAICodeDefaultsDoc(doc, tc.stageOpts)
			if got := doc.Get("request.aicode.enabledCredits").Raw; got != tc.wantRaw {
				t.Fatalf("staged request.aicode.enabledCredits = %s, want %s (doc=%s)", got, tc.wantRaw, doc.String())
			}
			fin := helps.NewPayloadFinalizer(&config.Config{}, "antigravity", "gemini-2.5-pro", "antigravity", "request", []byte(tc.body), cliproxyexecutor.Request{Model: "gemini-2.5-pro"}, cliproxyexecutor.Options{})
			ctx := helps.WithPayloadFinalizer(context.Background(), fin)
			helps.FinalizePayloadDoc(ctx, doc)
			flatDoc, _, errFrame := helps.ToAICodeGenerateContentDocWithOptions(doc, helps.AICodeFramingOptions{
				Staged:               &staged,
				AICodeFiltered:       helps.PayloadFiltersPath(ctx, "aicode") || helps.PayloadFiltersPath(ctx, "aicode.experience"),
				CreditsFiltered:      helps.AntigravityPayloadFiltersCredits(ctx),
				ExperienceOverridden: helps.PayloadOverridesPath(ctx, "aicode.experience") || helps.PayloadOverridesPath(ctx, "aicode"),
			})
			if errFrame != nil {
				t.Fatalf("ToAICodeGenerateContentDocWithOptions error: %v", errFrame)
			}
			if got := flatDoc.Get("aicode.enabledCredits").Raw; got != tc.wantRaw {
				t.Fatalf("wire aicode.enabledCredits = %s, want %s (body=%s)", got, tc.wantRaw, flatDoc.String())
			}
		})
	}
}

func TestToAICodeGenerateContentDocDirectPreservesNonPaidCredits(t *testing.T) {
	t.Run("mixed_paid_and_non_paid", func(t *testing.T) {
		doc := ojson.NewDocString(`{"model":"gemini-2.5-pro","enabledCreditTypes":[2,"GOOGLE_ONE_AI"],"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
		helps.CanonicalizeAntigravityAICodeRequestDoc(doc)
		flatDoc, _, errFrame := helps.ToAICodeGenerateContentDoc(doc, "antigravity", "", false)
		if errFrame != nil {
			t.Fatalf("ToAICodeGenerateContentDoc error: %v", errFrame)
		}
		if got := flatDoc.Get("aicode.enabledCredits").Raw; got != `[2,"GOOGLE_ONE_AI"]` {
			t.Fatalf("wire aicode.enabledCredits = %s, want [2,\"GOOGLE_ONE_AI\"]", got)
		}
	})

	t.Run("non_paid_only_with_experience", func(t *testing.T) {
		doc := ojson.NewDocString(`{"model":"gemini-2.5-pro","request":{"aicode":{"experience":"antigravity","enabledCredits":[2]},"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
		helps.CanonicalizeAntigravityAICodeRequestDoc(doc)
		flatDoc, _, errFrame := helps.ToAICodeGenerateContentDoc(doc, "", "", false)
		if errFrame != nil {
			t.Fatalf("ToAICodeGenerateContentDoc error: %v", errFrame)
		}
		if got := flatDoc.Get("aicode.enabledCredits").Raw; got != `[2]` {
			t.Fatalf("wire aicode.enabledCredits = %s, want [2]", got)
		}
	})

	t.Run("top_level_paid_and_nested_non_paid_both_preserved", func(t *testing.T) {
		doc := ojson.NewDocString(`{"model":"gemini-2.5-pro","enabledCreditTypes":["GOOGLE_ONE_AI"],"request":{"enabledCreditTypes":[2],"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
		helps.CanonicalizeAntigravityAICodeRequestDoc(doc)
		flatDoc, _, errFrame := helps.ToAICodeGenerateContentDoc(doc, "antigravity", "", false)
		if errFrame != nil {
			t.Fatalf("ToAICodeGenerateContentDoc error: %v", errFrame)
		}
		if got := flatDoc.Get("aicode.enabledCredits").Raw; got != `[2,"GOOGLE_ONE_AI"]` {
			t.Fatalf("wire aicode.enabledCredits = %s, want [2,\"GOOGLE_ONE_AI\"]", got)
		}
	})
}

func TestAICodeNonPaidCreditsPayloadBarrier(t *testing.T) {
	run := func(t *testing.T, inputJSON string, cfg *config.Config, stageOpts helps.AICodeFramingOptions) (*ojson.Doc, error) {
		t.Helper()
		doc := ojson.NewDocString(inputJSON)
		helps.CanonicalizeAntigravityAICodeRequestDoc(doc)
		staged := helps.StageAntigravityAICodeDefaultsDoc(doc, stageOpts)
		fin := helps.NewPayloadFinalizer(cfg, "antigravity", "gemini-2.5-pro", "antigravity", "request", []byte(inputJSON), cliproxyexecutor.Request{Model: "gemini-2.5-pro"}, cliproxyexecutor.Options{})
		ctx := helps.WithPayloadFinalizer(context.Background(), fin)
		helps.FinalizePayloadDoc(ctx, doc)
		flatDoc, _, errFrame := helps.ToAICodeGenerateContentDocWithOptions(doc, helps.AICodeFramingOptions{
			Staged:               &staged,
			AICodeFiltered:       helps.PayloadFiltersPath(ctx, "aicode") || helps.PayloadFiltersPath(ctx, "aicode.experience"),
			CreditsFiltered:      helps.AntigravityPayloadFiltersCredits(ctx),
			ExperienceOverridden: helps.PayloadOverridesPath(ctx, "aicode.experience") || helps.PayloadOverridesPath(ctx, "aicode"),
		})
		return flatDoc, errFrame
	}

	t.Run("removing_only_GOOGLE_ONE_AI_preserves_non_paid_credit", func(t *testing.T) {
		in := `{"model":"gemini-2.5-pro","enabledCreditTypes":[2,"GOOGLE_ONE_AI"],"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`
		cfg := &config.Config{Payload: config.PayloadConfig{
			Filter: []config.PayloadFilterRule{{
				Models: []config.PayloadModelRule{{Name: "gemini-2.5-pro", Protocol: "antigravity"}},
				Params: []string{"enabledCreditTypes.1"},
			}},
		}}
		flatDoc, err := run(t, in, cfg, helps.AICodeFramingOptions{Experience: "antigravity"})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got := flatDoc.Get("aicode.enabledCredits").Raw; got != `[2]` {
			t.Fatalf("wire aicode.enabledCredits = %s, want [2] (body=%s)", got, flatDoc.String())
		}
	})

	t.Run("filter_aicode_enabledCredits_clears_non_paid_credits", func(t *testing.T) {
		in := `{"model":"gemini-2.5-pro","request":{"aicode":{"experience":"antigravity","enabledCredits":[2]},"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`
		cfg := &config.Config{Payload: config.PayloadConfig{
			Filter: []config.PayloadFilterRule{{
				Models: []config.PayloadModelRule{{Name: "gemini-2.5-pro", Protocol: "antigravity"}},
				Params: []string{"aicode.enabledCredits"},
			}},
		}}
		flatDoc, err := run(t, in, cfg, helps.AICodeFramingOptions{})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if flatDoc.Get("aicode.enabledCredits").Exists() {
			t.Fatalf("expected aicode.enabledCredits filtered out, got: %s", flatDoc.String())
		}
	})

	t.Run("override_aicode_enabledCredits_empty_clears_non_paid_credits", func(t *testing.T) {
		in := `{"model":"gemini-2.5-pro","request":{"aicode":{"experience":"antigravity","enabledCredits":[2]},"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`
		cfg := &config.Config{Payload: config.PayloadConfig{
			Override: []config.PayloadRule{{
				Models: []config.PayloadModelRule{{Name: "gemini-2.5-pro", Protocol: "antigravity"}},
				Params: map[string]any{"aicode.enabledCredits": []any{}},
			}},
		}}
		flatDoc, err := run(t, in, cfg, helps.AICodeFramingOptions{})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if flatDoc.Get("aicode.enabledCredits").Exists() {
			t.Fatalf("expected aicode.enabledCredits cleared by override [], got: %s", flatDoc.String())
		}
	})

	t.Run("override_enabledCreditTypes_paid_merges_with_staged_non_paid_aicode_credits", func(t *testing.T) {
		in := `{"model":"gemini-2.5-pro","request":{"aicode":{"experience":"antigravity","enabledCredits":[2]},"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`
		cfg := &config.Config{Payload: config.PayloadConfig{
			Override: []config.PayloadRule{{
				Models: []config.PayloadModelRule{{Name: "gemini-2.5-pro", Protocol: "antigravity"}},
				Params: map[string]any{"enabledCreditTypes": []any{"GOOGLE_ONE_AI"}},
			}},
		}}
		flatDoc, err := run(t, in, cfg, helps.AICodeFramingOptions{})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got := flatDoc.Get("aicode.enabledCredits").Raw; got != `[2,"GOOGLE_ONE_AI"]` {
			t.Fatalf("wire aicode.enabledCredits = %s, want [2,\"GOOGLE_ONE_AI\"] (body=%s)", got, flatDoc.String())
		}
	})

	t.Run("input_empty_enabledCreditTypes_does_not_wipe_native_aicode_non_paid_credits", func(t *testing.T) {
		in := `{"model":"gemini-2.5-pro","request":{"enabledCreditTypes":[],"aicode":{"experience":"antigravity","enabledCredits":[2]},"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`
		flatDoc, err := run(t, in, &config.Config{}, helps.AICodeFramingOptions{})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got := flatDoc.Get("aicode.enabledCredits").Raw; got != `[2]` {
			t.Fatalf("wire aicode.enabledCredits = %s, want [2] (body=%s)", got, flatDoc.String())
		}
	})

	t.Run("override_enabledCreditTypes_empty_clears_native_aicode_non_paid_credits", func(t *testing.T) {
		in := `{"model":"gemini-2.5-pro","request":{"enabledCreditTypes":[],"aicode":{"experience":"antigravity","enabledCredits":[2]},"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`
		cfg := &config.Config{Payload: config.PayloadConfig{
			Override: []config.PayloadRule{{
				Models: []config.PayloadModelRule{{Name: "gemini-2.5-pro", Protocol: "antigravity"}},
				Params: map[string]any{"enabledCreditTypes": []any{}},
			}},
		}}
		flatDoc, err := run(t, in, cfg, helps.AICodeFramingOptions{})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if flatDoc.Get("aicode.enabledCredits").Exists() {
			t.Fatalf("expected aicode.enabledCredits cleared by override enabledCreditTypes=[], got: %s", flatDoc.String())
		}
	})

	t.Run("cross_alias_index_filters_do_not_resurrect_filtered_credits", func(t *testing.T) {
		in := `{"model":"gemini-2.5-pro","enabledCreditTypes":[2,"GOOGLE_ONE_AI"],"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`
		cfg := &config.Config{Payload: config.PayloadConfig{
			Filter: []config.PayloadFilterRule{{
				Models: []config.PayloadModelRule{{Name: "gemini-2.5-pro", Protocol: "antigravity"}},
				Params: []string{"enabledCreditTypes.0", "aicode.enabledCredits.1"},
			}},
		}}
		flatDoc, err := run(t, in, cfg, helps.AICodeFramingOptions{Experience: "antigravity"})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if flatDoc.Get("aicode.enabledCredits").Exists() {
			t.Fatalf("expected both filtered credits omitted without resurrection, got: %s", flatDoc.String())
		}
	})

	t.Run("cross_alias_index_filters_on_three_item_array_preserve_only_unfiltered", func(t *testing.T) {
		in := `{"model":"gemini-2.5-pro","enabledCreditTypes":[2,3,"GOOGLE_ONE_AI"],"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`
		cfg := &config.Config{Payload: config.PayloadConfig{
			Filter: []config.PayloadFilterRule{{
				Models: []config.PayloadModelRule{{Name: "gemini-2.5-pro", Protocol: "antigravity"}},
				Params: []string{"enabledCreditTypes.0", "aicode.enabledCredits.1"},
			}},
		}}
		flatDoc, err := run(t, in, cfg, helps.AICodeFramingOptions{Experience: "antigravity"})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got := flatDoc.Get("aicode.enabledCredits").Raw; got != `["GOOGLE_ONE_AI"]` {
			t.Fatalf("wire aicode.enabledCredits = %s, want [\"GOOGLE_ONE_AI\"] (body=%s)", got, flatDoc.String())
		}
	})
}

func TestAICodeAndV1InternalSplitAliasStagingParity(t *testing.T) {
	cfg := &config.Config{Payload: config.PayloadConfig{
		Filter: []config.PayloadFilterRule{{
			Models: []config.PayloadModelRule{{Name: "gemini-2.5-pro", Protocol: "antigravity"}},
			Params: []string{"aicode.enabledCredits.0"},
		}},
	}}
	raw := `{"model":"gemini-2.5-pro","enabledCreditTypes":["GOOGLE_ONE_AI"],"request":{"aicode":{"experience":"antigravity","enabledCredits":[2]},"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`

	v1alphaDoc := ojson.NewDocString(raw)
	helps.CanonicalizeAntigravityAICodeRequestDoc(v1alphaDoc)
	stagedV1Alpha := helps.StageAntigravityAICodeDefaultsDoc(v1alphaDoc, helps.AICodeFramingOptions{Experience: "antigravity"})

	directV1InternalDoc := ojson.NewDocString(raw)
	stagedDirectV1Internal := helps.StageAntigravityV1InternalCreditsDoc(directV1InternalDoc, "antigravity")

	hoistedV1InternalDoc := ojson.NewDocString(raw)
	helps.HoistAntigravityAICodeInitialCreditsDoc(hoistedV1InternalDoc)
	helps.StripAntigravityAICodeOnlyFieldsDoc(hoistedV1InternalDoc)
	stagedHoistedV1Internal := helps.StageAntigravityV1InternalCreditsDoc(hoistedV1InternalDoc, "antigravity")

	wantStaged := `["GOOGLE_ONE_AI",2]`
	if stagedV1Alpha.StagedAICodeEnabledCreditsRaw != wantStaged ||
		stagedDirectV1Internal.StagedAICodeRaw != wantStaged ||
		stagedHoistedV1Internal.StagedAICodeRaw != wantStaged {
		t.Fatalf("staged aicode.enabledCredits mismatch: v1alpha=%s directV1Internal=%s hoistedV1Internal=%s",
			stagedV1Alpha.StagedAICodeEnabledCreditsRaw,
			stagedDirectV1Internal.StagedAICodeRaw,
			stagedHoistedV1Internal.StagedAICodeRaw)
	}

	finV1Alpha := helps.NewPayloadFinalizer(cfg, "antigravity", "gemini-2.5-pro", "antigravity", "request", []byte(raw), cliproxyexecutor.Request{Model: "gemini-2.5-pro"}, cliproxyexecutor.Options{})
	ctxV1Alpha := helps.WithPayloadFinalizer(context.Background(), finV1Alpha)
	helps.FinalizePayloadDoc(ctxV1Alpha, v1alphaDoc)
	v1alphaWire, _, errFrame := helps.ToAICodeGenerateContentDocWithOptions(v1alphaDoc, helps.AICodeFramingOptions{
		Experience: "antigravity",
		Staged:     &stagedV1Alpha,
	})
	if errFrame != nil {
		t.Fatalf("v1alpha frame failed: %v", errFrame)
	}

	finV1Internal := helps.NewPayloadFinalizer(cfg, "antigravity", "gemini-2.5-pro", "antigravity", "request", []byte(raw), cliproxyexecutor.Request{Model: "gemini-2.5-pro"}, cliproxyexecutor.Options{})
	ctxV1Internal := helps.WithPayloadFinalizer(context.Background(), finV1Internal)
	helps.FinalizePayloadDoc(ctxV1Internal, hoistedV1InternalDoc)
	v1internalWire := helps.FrameAntigravityV1InternalDocForContext(ctxV1Internal, hoistedV1InternalDoc, stagedHoistedV1Internal)

	if got := v1alphaWire.Get("aicode.enabledCredits").Raw; got != `[2]` {
		t.Fatalf("expected v1alpha aicode.enabledCredits=[2] after filtering index 0, got %s", got)
	}
	if got := v1internalWire.Get("enabledCreditTypes").Raw; got != `[2]` {
		t.Fatalf("expected v1internal enabledCreditTypes=[2] after filtering index 0, got %s", got)
	}

	t.Run("duplicate_native_aicode_credits_preserve_index_positions_across_paths", func(t *testing.T) {
		dupCfg := &config.Config{Payload: config.PayloadConfig{
			Filter: []config.PayloadFilterRule{{
				Models: []config.PayloadModelRule{{Name: "gemini-2.5-pro", Protocol: "antigravity"}},
				Params: []string{"aicode.enabledCredits.1"},
			}},
		}}
		dupRaw := `{"model":"gemini-2.5-pro","request":{"aicode":{"experience":"antigravity","enabledCredits":[2,2,"GOOGLE_ONE_AI"]},"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`

		v1aDoc := ojson.NewDocString(dupRaw)
		helps.CanonicalizeAntigravityAICodeRequestDoc(v1aDoc)
		stagedV1A := helps.StageAntigravityAICodeDefaultsDoc(v1aDoc, helps.AICodeFramingOptions{Experience: "antigravity"})

		v1iDoc := ojson.NewDocString(dupRaw)
		helps.HoistAntigravityAICodeInitialCreditsDoc(v1iDoc)
		helps.StripAntigravityAICodeOnlyFieldsDoc(v1iDoc)
		stagedV1I := helps.StageAntigravityV1InternalCreditsDoc(v1iDoc, "antigravity")

		wantDupStaged := `[2,2,"GOOGLE_ONE_AI"]`
		if stagedV1A.StagedAICodeEnabledCreditsRaw != wantDupStaged || stagedV1I.StagedAICodeRaw != wantDupStaged {
			t.Fatalf("staged array mismatch for duplicates: v1alpha=%s v1internal=%s", stagedV1A.StagedAICodeEnabledCreditsRaw, stagedV1I.StagedAICodeRaw)
		}

		finV1A := helps.NewPayloadFinalizer(dupCfg, "antigravity", "gemini-2.5-pro", "antigravity", "request", []byte(dupRaw), cliproxyexecutor.Request{Model: "gemini-2.5-pro"}, cliproxyexecutor.Options{})
		helps.FinalizePayloadDoc(helps.WithPayloadFinalizer(context.Background(), finV1A), v1aDoc)
		v1aWire, _, errV1A := helps.ToAICodeGenerateContentDocWithOptions(v1aDoc, helps.AICodeFramingOptions{Experience: "antigravity", Staged: &stagedV1A})
		if errV1A != nil {
			t.Fatalf("v1alpha frame failed: %v", errV1A)
		}

		finV1I := helps.NewPayloadFinalizer(dupCfg, "antigravity", "gemini-2.5-pro", "antigravity", "request", []byte(dupRaw), cliproxyexecutor.Request{Model: "gemini-2.5-pro"}, cliproxyexecutor.Options{})
		ctxV1I := helps.WithPayloadFinalizer(context.Background(), finV1I)
		helps.FinalizePayloadDoc(ctxV1I, v1iDoc)
		v1iWire := helps.FrameAntigravityV1InternalDocForContext(ctxV1I, v1iDoc, stagedV1I)

		wantAfterFilter := `[2,"GOOGLE_ONE_AI"]`
		if got := v1aWire.Get("aicode.enabledCredits").Raw; got != wantAfterFilter {
			t.Fatalf("v1alpha aicode.enabledCredits = %s, want %s", got, wantAfterFilter)
		}
		if got := v1iWire.Get("enabledCreditTypes").Raw; got != wantAfterFilter {
			t.Fatalf("v1internal enabledCreditTypes = %s, want %s", got, wantAfterFilter)
		}
	})
}
