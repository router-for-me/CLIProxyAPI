package thinking

import (
	"context"
	"io"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	log "github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
)

func installThinkingDebugHook(t *testing.T) *logtest.Hook {
	t.Helper()
	logger := log.StandardLogger()
	oldLevel := logger.GetLevel()
	oldHooks := logger.ReplaceHooks(make(log.LevelHooks))
	oldOut := logger.Out
	logger.SetLevel(log.DebugLevel)
	logger.SetOutput(io.Discard)
	hook := logtest.NewLocal(logger)
	t.Cleanup(func() {
		logger.SetLevel(oldLevel)
		logger.ReplaceHooks(oldHooks)
		logger.SetOutput(oldOut)
	})
	return hook
}

func TestApplyThinkingContextCarriesRequestIDOnApplyAndValidateLogs(t *testing.T) {
	hook := installThinkingDebugHook(t)

	const reqID = "019b9281-thinking-0001"
	ctx := util.WithRequestID(context.Background(), reqID)
	modelInfo := &registry.ModelInfo{
		ID: "gemini-test-model",
		Thinking: &registry.ThinkingSupport{
			Min:         128,
			Max:         1024,
			ZeroAllowed: false,
		},
	}

	body := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
	_, errApply := ApplyThinkingWithModelInfoAndSummaryContext(
		ctx,
		body,
		body,
		"gemini-test-model(99999)",
		"openai",
		"antigravity",
		"antigravity",
		modelInfo,
		SummaryConfig{},
	)
	if errApply != nil {
		t.Fatalf("ApplyThinkingWithModelInfoAndSummaryContext error = %v", errApply)
	}

	var sawApplyLog, sawClampLog bool
	for _, entry := range hook.AllEntries() {
		if !strings.HasPrefix(entry.Message, "thinking:") {
			continue
		}
		if got := entry.Data["request_id"]; got != reqID {
			t.Errorf("thinking log %q missing request_id: got %v, want %q", entry.Message, got, reqID)
		}
		if strings.Contains(entry.Message, "processed config to apply") {
			sawApplyLog = true
		}
		if strings.Contains(entry.Message, "budget clamped") {
			sawClampLog = true
		}
	}
	if !sawApplyLog {
		t.Error("expected thinking processed config log")
	}
	if !sawClampLog {
		t.Error("expected thinking budget clamped log from validate.go")
	}
}

func TestUnknownSuffixLoggingRequiresApplyContextAndQueryHelpersStaySilent(t *testing.T) {
	hook := installThinkingDebugHook(t)

	// Pure query helpers must not emit untagged [--------] debug logs for unknown suffixes.
	_ = HasThinkingSuffix("gemini-test-model(custom_unknown)")
	_ = RequestedAntigravityThinkingLevel([]byte(`{}`), "openai", "gemini-test-model(custom_unknown)")
	_ = ExtractReasoningEffort([]byte(`{}`), "openai", "gemini-test-model(custom_unknown)")
	if len(hook.AllEntries()) != 0 {
		t.Fatalf("expected pure suffix query helpers to emit no debug logs, got %d", len(hook.AllEntries()))
	}

	const reqID = "019b9281-thinking-suffix"
	ctx := util.WithRequestID(context.Background(), reqID)
	modelInfo := &registry.ModelInfo{
		ID: "gemini-test-model",
		Thinking: &registry.ThinkingSupport{
			Levels: []string{"low", "high"},
		},
	}
	body := []byte(`{"request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
	// Unknown suffix triggers unknown-suffix debug log and validation failure;
	// every emitted thinking log must carry request_id.
	_, _ = ApplyThinkingWithModelInfoAndSummaryContext(
		ctx,
		body,
		body,
		"gemini-test-model(custom_unknown)",
		"openai",
		"antigravity",
		"antigravity",
		modelInfo,
		SummaryConfig{},
	)

	var sawUnknownSuffix bool
	for _, entry := range hook.AllEntries() {
		if !strings.HasPrefix(entry.Message, "thinking:") {
			continue
		}
		if got := entry.Data["request_id"]; got != reqID {
			t.Errorf("thinking log %q missing request_id: got %v, want %q", entry.Message, got, reqID)
		}
		if strings.Contains(entry.Message, "unknown suffix format") {
			sawUnknownSuffix = true
		}
	}
	if !sawUnknownSuffix {
		t.Error("expected unknown suffix debug log with request_id during ApplyThinkingContext")
	}
}

func TestNativeResponsesConfigUpdateAndClampLevelContextCarryRequestID(t *testing.T) {
	hook := installThinkingDebugHook(t)

	const reqID = "019b9281-thinking-update"
	ctx := util.WithRequestID(context.Background(), reqID)
	modelInfo := &registry.ModelInfo{
		ID:                         "codex-test-model",
		SupportConfigurationUpdate: true,
		Thinking: &registry.ThinkingSupport{
			Levels:         []string{"low", "high"},
			DynamicAllowed: false,
		},
	}
	// Only configuration_update carries "auto" so the validation log must come
	// from normalizeNativeResponsesEffortDocWithItems -> validateConfig(ctx, ...).
	body := []byte(`{"model":"codex-test-model","input":[{"type":"configuration_update","reasoning":{"effort":"auto"}}]}`)
	_, errApply := ApplyThinkingWithModelInfoAndSummaryContext(
		ctx,
		body,
		body,
		"codex-test-model",
		"codex",
		"codex",
		"codex",
		modelInfo,
		SummaryConfig{},
	)
	if errApply != nil {
		t.Fatalf("ApplyThinkingWithModelInfoAndSummaryContext error = %v", errApply)
	}

	clamped := ClampLevelContext(ctx, LevelMedium, modelInfo, "devin")
	if clamped != LevelLow {
		t.Fatalf("ClampLevelContext() = %q, want %q", clamped, LevelLow)
	}

	var sawAutoConvert, sawLevelClamp bool
	for _, entry := range hook.AllEntries() {
		if !strings.HasPrefix(entry.Message, "thinking:") {
			continue
		}
		if got := entry.Data["request_id"]; got != reqID {
			t.Errorf("thinking log %q missing request_id: got %v, want %q", entry.Message, got, reqID)
		}
		if strings.Contains(entry.Message, "mode converted") {
			sawAutoConvert = true
		}
		if strings.Contains(entry.Message, "level clamped") {
			sawLevelClamp = true
		}
	}
	if !sawAutoConvert {
		t.Error("expected mode converted debug log from native responses configuration_update validation")
	}
	if !sawLevelClamp {
		t.Error("expected level clamped debug log from ClampLevelContext / validate.go")
	}
}
