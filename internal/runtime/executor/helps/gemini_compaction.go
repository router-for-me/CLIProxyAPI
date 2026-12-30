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
type geminiCompactionSummaryStateContextKey struct{}

// GeminiCompactionSummaryState belongs to one selected-credential execution.
// Finalization precedes usage publication; streaming frames are built once.
type GeminiCompactionSummaryState struct {
	Provider, Model, BaseModel string
	ReplaySessionKey           string
	Options                    cliproxyexecutor.Options
	Decision                   cliproxyexecutor.CompactionHookResponse
	Stream                     bool
	Frames                     [][]byte
}

func WithGeminiCompactionSummaryState(ctx context.Context, state *GeminiCompactionSummaryState) context.Context {
	return WithGeminiCompactionStateCarrier(WithGeminiCompactionSummary(ctx), state)
}

// WithGeminiCompactionStateCarrier passes the result holder through the outer
// adapter without activating summary semantics for public plugin callbacks.
func WithGeminiCompactionStateCarrier(ctx context.Context, state *GeminiCompactionSummaryState) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, geminiCompactionSummaryStateContextKey{}, state)
}

func GeminiCompactionStateCarrierFromContext(ctx context.Context) *GeminiCompactionSummaryState {
	if ctx == nil {
		return nil
	}
	state, _ := ctx.Value(geminiCompactionSummaryStateContextKey{}).(*GeminiCompactionSummaryState)
	return state
}

func GeminiCompactionSummaryStateFromContext(ctx context.Context) *GeminiCompactionSummaryState {
	if !isGeminiCompactionSummary(ctx) {
		return nil
	}
	return GeminiCompactionStateCarrierFromContext(ctx)
}

func withoutGeminiCompactionSummary(ctx context.Context) context.Context {
	ctx = context.WithValue(ctx, geminiCompactionSummaryContextKey{}, false)
	return WithGeminiCompactionStateCarrier(ctx, nil)
}

// IsGeminiCompactionSummary distinguishes read-only summary execution from normal turns.
func IsGeminiCompactionSummary(ctx context.Context) bool { return isGeminiCompactionSummary(ctx) }

// FinalizeGeminiCompactionSummary validates, seals, and frames the result before
// the inner execution publishes either success or failure with consumed usage.
func FinalizeGeminiCompactionSummary(ctx context.Context, payload []byte) ([]byte, error) {
	state := GeminiCompactionSummaryStateFromContext(ctx)
	if state == nil {
		return payload, nil
	}
	if errValidate := ValidateGeminiCompactionSummaryResponse(payload); errValidate != nil {
		return nil, errValidate
	}
	compacted, errBuild := BuildResponsesCompactionResponseFromSummaryWithHooks(withoutGeminiCompactionSummary(ctx), state.Provider, state.Model, state.BaseModel, state.Options, state.Decision, payload)
	if errBuild != nil {
		return nil, errBuild
	}
	if state.Stream {
		frames, errFrames := BuildResponsesCompactionStreamChunksFromResponse(state.BaseModel, compacted)
		if errFrames != nil {
			return nil, errFrames
		}
		state.Frames = frames
	}
	return compacted, nil
}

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
	if !isGeminiCompactionSummary(ctx) {
		return nil
	}
	if doc == nil || doc.Get("toolConfig.functionCallingConfig.mode").String() != "NONE" {
		return fmt.Errorf("Gemini compaction summary requires functionCallingConfig.mode NONE after payload rules")
	}
	if !AntigravityCompactionToolsSafe(doc) {
		return fmt.Errorf("Gemini compaction summary requires unambiguous, disabled tool controls after payload rules")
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
		case "message", "reasoning":
		default:
			return fmt.Errorf("Gemini compaction summary returned a non-summary output item")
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

// ValidateGeminiCompactionSummaryFinishReason reads the same primary candidate
// as non-stream Responses translation, before an incomplete summary can be sealed.
func ValidateGeminiCompactionSummaryFinishReason(payload []byte) error {
	root := ojson.ParseBytes(payload)
	if !ojson.ValidBytes(payload) || !root.IsObject() {
		return fmt.Errorf("Gemini compaction summary returned an invalid response")
	}
	if response := root.Get("response"); response.Exists() {
		root = response
	}
	reason := root.Get("candidates.0.finishReason")
	if reason.Type != ojson.String || strings.ToUpper(strings.TrimSpace(reason.String())) != "STOP" {
		return fmt.Errorf("Gemini compaction summary requires an explicit STOP finish reason")
	}
	return nil
}
