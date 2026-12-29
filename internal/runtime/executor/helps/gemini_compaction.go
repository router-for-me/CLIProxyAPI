package helps

import (
	"bytes"
	"context"
	"fmt"
	"strings"

	"github.com/MoeForge/moego/ojson"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

type geminiCompactionSummaryContextKey struct{}

// WithGeminiCompactionSummary scopes the inert-tool requirement to one summary request.
func WithGeminiCompactionSummary(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, geminiCompactionSummaryContextKey{}, true)
}

func isGeminiCompactionSummary(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	flag, _ := ctx.Value(geminiCompactionSummaryContextKey{}).(bool)
	return flag
}

// PrepareGeminiCompactionSummaryPayload preserves signed history and its tool
// declarations while replacing the trigger with a text-summary prompt.
func PrepareGeminiCompactionSummaryPayload(source []byte, model string, decision cliproxyexecutor.CompactionHookResponse) ([]byte, error) {
	if decision.Handled && len(bytes.TrimSpace(decision.SummaryBody)) > 0 {
		return SanitizePluginCompactionSummaryBody(decision.SummaryBody, model)
	}
	doc := ojson.NewDoc(source)
	if doc.Get(sdkPersistentPath).Exists() {
		if errRemove := removeSDKPersistentSetting(doc, ""); errRemove != nil {
			return nil, errRemove
		}
	}
	prompt := ""
	if decision.Handled {
		prompt = decision.SummaryPrompt
	}
	PrepareCompactionSummaryPayloadWithToolsDocWithPrompt(doc, model, prompt)
	// Keep every declaration available for signed historical calls. Restrict fresh
	// calls after translation instead of filtering historical tools with allowed_tools.
	_ = doc.Set("tool_choice", "none")
	return doc.Bytes(), nil
}

// SetGeminiCompactionSummaryModeDoc runs before user payload rules, which retain
// the final opportunity to change the business payload.
func SetGeminiCompactionSummaryModeDoc(ctx context.Context, doc *ojson.Doc) {
	if isGeminiCompactionSummary(ctx) {
		_ = doc.Set("toolConfig.functionCallingConfig.mode", "NONE")
	}
}

// ValidateGeminiCompactionSummaryModeDoc only reads the finalized payload. A
// conflicting user rule fails explicitly instead of being overwritten.
func ValidateGeminiCompactionSummaryModeDoc(ctx context.Context, doc *ojson.Doc) error {
	if isGeminiCompactionSummary(ctx) && doc.Get("toolConfig.functionCallingConfig.mode").String() != "NONE" {
		return fmt.Errorf("Gemini compaction summary requires functionCallingConfig.mode NONE after payload rules")
	}
	return nil
}

// ValidateGeminiCompactionSummaryResponse accepts completed visible text only;
// an opaque reasoning signature or an unexpected tool call is not a summary.
func ValidateGeminiCompactionSummaryResponse(payload []byte) error {
	if errStatus := ValidateResponsesCompactionSummaryStatus(payload); errStatus != nil {
		return errStatus
	}
	for _, item := range ojson.GetBytes(payload, "output").Array() {
		switch item.Get("type").String() {
		case "function_call", "custom_tool_call", "shell_call", "tool_search_call":
			return fmt.Errorf("Gemini compaction summary returned an unexpected tool call")
		}
	}
	summary, errSummary := ExtractAntigravitySummaryText(payload)
	if errSummary != nil {
		return errSummary
	}
	if strings.TrimSpace(summary) == "" {
		return fmt.Errorf("Gemini compaction summary contains no visible text")
	}
	return nil
}
