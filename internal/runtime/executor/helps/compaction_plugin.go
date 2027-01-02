package helps

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	log "github.com/sirupsen/logrus"
)

// CompactionHookError represents an explicit request-scoped rejection returned by a compaction plugin.
type CompactionHookError struct {
	Code    int
	Message string
}

// Error implements the error interface.
func (e *CompactionHookError) Error() string {
	if e == nil {
		return "compaction rejected by plugin"
	}
	if strings.TrimSpace(e.Message) != "" {
		return e.Message
	}
	return fmt.Sprintf("compaction rejected with status %d", e.StatusCode())
}

// StatusCode returns the HTTP status code associated with the rejection.
func (e *CompactionHookError) StatusCode() int {
	if e == nil || e.Code < 400 || e.Code > 599 {
		return http.StatusBadRequest
	}
	return e.Code
}

// IsRequestScoped marks plugin rejections as request-scoped so AuthManager does not cool down healthy credentials.
func (e *CompactionHookError) IsRequestScoped() bool {
	return true
}

// IsRequestStop stops AuthManager from retrying other credentials after an explicit plugin rejection.
func (e *CompactionHookError) IsRequestStop() bool {
	return true
}

func requestedModelFromCompactionOptions(opts cliproxyexecutor.Options, fallback string) string {
	if opts.Metadata != nil {
		if raw, ok := opts.Metadata[cliproxyexecutor.RequestedModelMetadataKey].(string); ok && strings.TrimSpace(raw) != "" {
			return strings.TrimSpace(raw)
		}
	}
	return fallback
}

func resolveCompactionBaseModel(modelName, baseModel string) string {
	if strings.TrimSpace(baseModel) != "" {
		return strings.TrimSpace(baseModel)
	}
	parsed := strings.TrimSpace(thinking.ParseSuffix(modelName).ModelName)
	if parsed != "" {
		return parsed
	}
	return strings.TrimSpace(modelName)
}

// EvaluatePluginCompaction invokes the configured plugin compaction hook if available.
func EvaluatePluginCompaction(ctx context.Context, provider string, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, baseModel string, sourcePayload []byte) cliproxyexecutor.CompactionHookResponse {
	if opts.CompactionHooks == nil || opts.CompactionHooks.Compact == nil {
		return cliproxyexecutor.CompactionHookResponse{}
	}
	if len(sourcePayload) == 0 {
		sourcePayload = ResponsesCompactionSourcePayload(req, opts)
	}
	resolvedBaseModel := resolveCompactionBaseModel(req.Model, baseModel)
	hookReq := cliproxyexecutor.CompactionHookRequest{
		Provider:             strings.TrimSpace(provider),
		Model:                req.Model,
		BaseModel:            resolvedBaseModel,
		RequestedModel:       requestedModelFromCompactionOptions(opts, req.Model),
		SourceFormat:         opts.SourceFormat.String(),
		Alt:                  opts.Alt,
		Stream:               opts.Stream,
		Headers:              opts.Headers,
		Body:                 sourcePayload,
		DefaultSummaryPrompt: DefaultCompactionSummaryPrompt,
		Metadata:             opts.Metadata,
	}
	return opts.CompactionHooks.Compact(cliproxyexecutor.WithoutWebsocketTransport(ctx), hookReq)
}

// PluginCompactionHasTakeover reports whether decision supplies a final summary or sealed capsule.
func PluginCompactionHasTakeover(decision cliproxyexecutor.CompactionHookResponse) bool {
	return decision.Handled && !decision.Reject && (strings.TrimSpace(decision.EncryptedContent) != "" || strings.TrimSpace(decision.Summary) != "")
}

// PluginCompactionRejectionError returns a request-scoped stop error if decision rejects compaction.
func PluginCompactionRejectionError(decision cliproxyexecutor.CompactionHookResponse) error {
	if !decision.Handled || !decision.Reject {
		return nil
	}
	return &CompactionHookError{
		Code:    decision.RejectStatusCode,
		Message: decision.RejectMessage,
	}
}

// SanitizePluginCompactionSummaryBody validates a plugin-supplied summary request body and removes compaction triggers to prevent recursion.
func SanitizePluginCompactionSummaryBody(body []byte, modelName string) ([]byte, error) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || !ojson.ValidBytes(trimmed) {
		return nil, fmt.Errorf("plugin compaction summary_body must be valid JSON")
	}
	doc := ojson.NewDoc(trimmed)
	if !doc.Get("@this").IsObject() {
		return nil, fmt.Errorf("plugin compaction summary_body must be a JSON object")
	}
	if input := doc.Get("input"); input.IsArray() {
		items := input.Array()
		filtered := make([]string, 0, len(items))
		removed := false
		for _, item := range items {
			if strings.TrimSpace(item.Get("type").String()) == "compaction_trigger" {
				removed = true
				continue
			}
			filtered = append(filtered, item.Raw)
		}
		if removed {
			_ = doc.SetRaw("input", "["+strings.Join(filtered, ",")+"]")
		}
	}
	if strings.TrimSpace(modelName) != "" && strings.TrimSpace(doc.Get("model").String()) == "" {
		_ = doc.Set("model", modelName)
	}
	_ = doc.Set("stream", false)
	return doc.Bytes(), nil
}

// PreparePluginOrDefaultCompactionSummaryPayload builds the summary request payload using a plugin override when present or the built-in helper otherwise.
func PreparePluginOrDefaultCompactionSummaryPayload(sourcePayload []byte, baseModel string, decision cliproxyexecutor.CompactionHookResponse, publicMode bool) ([]byte, error) {
	if decision.Handled && len(bytes.TrimSpace(decision.SummaryBody)) > 0 {
		return SanitizePluginCompactionSummaryBody(decision.SummaryBody, baseModel)
	}
	customPrompt := ""
	if decision.Handled {
		customPrompt = decision.SummaryPrompt
	}
	if publicMode {
		return PrepareAntigravityPublicCompactionSummaryPayloadWithPrompt(sourcePayload, baseModel, customPrompt), nil
	}
	doc := ojson.NewDoc(sourcePayload)
	// A tool-free summary cannot inherit the client's clock-dependent mode.
	if doc.Get(sdkPersistentPath).Exists() {
		if err := removeSDKPersistentSetting(doc, ""); err != nil {
			return nil, err
		}
	}
	PrepareAntigravityCompactionSummaryPayloadDocWithPrompt(doc, baseModel, customPrompt)
	return doc.Bytes(), nil
}

// PreparePluginOrDefaultCompactionSummaryPayloadWithTools builds the summary
// request payload while keeping tool declarations and reasoning items intact.
func PreparePluginOrDefaultCompactionSummaryPayloadWithTools(sourcePayload []byte, baseModel string, decision cliproxyexecutor.CompactionHookResponse) ([]byte, error) {
	if decision.Handled && len(bytes.TrimSpace(decision.SummaryBody)) > 0 {
		return SanitizePluginCompactionSummaryBody(decision.SummaryBody, baseModel)
	}
	customPrompt := ""
	if decision.Handled {
		customPrompt = decision.SummaryPrompt
	}
	doc := ojson.NewDoc(sourcePayload)
	if doc.Get(sdkPersistentPath).Exists() {
		if errRemove := removeSDKPersistentSetting(doc, ""); errRemove != nil {
			return nil, errRemove
		}
	}
	PrepareCompactionSummaryPayloadWithToolsDocWithPrompt(doc, baseModel, customPrompt)
	return doc.Bytes(), nil
}

// SealResponsesCompactionSummary seals summary text via the configured plugin hook when handled, falling back to core AES-GCM sealing.
func SealResponsesCompactionSummary(ctx context.Context, provider, modelName, baseModel string, opts cliproxyexecutor.Options, summary string) (capsule, responseID, itemID string, err error) {
	resolvedBaseModel := resolveCompactionBaseModel(modelName, baseModel)
	if opts.CompactionHooks != nil && opts.CompactionHooks.Seal != nil {
		sealResp := opts.CompactionHooks.Seal(cliproxyexecutor.WithoutWebsocketTransport(ctx), cliproxyexecutor.CompactionSealHookRequest{
			Provider:       strings.TrimSpace(provider),
			Model:          modelName,
			BaseModel:      resolvedBaseModel,
			RequestedModel: requestedModelFromCompactionOptions(opts, modelName),
			Summary:        summary,
			Metadata:       opts.Metadata,
		})
		if sealResp.Handled && strings.TrimSpace(sealResp.EncryptedContent) != "" {
			capsule = strings.TrimSpace(sealResp.EncryptedContent)
			responseID = strings.TrimSpace(sealResp.ResponseID)
			itemID = strings.TrimSpace(sealResp.ItemID)
			if itemID == "" && !RecognizedAntigravityCompactionCapsule(capsule) {
				itemID = pluginCompactionItemIDPrefix + uuid.NewString()
			}
			return capsule, responseID, itemID, nil
		}
	}
	sealed, errSeal := SealAntigravityCompaction(summary, resolvedBaseModel)
	if errSeal != nil {
		return "", "", "", errSeal
	}
	return sealed, "", "", nil
}

// BuildPluginCompactionResponse builds a sealed response.compaction Response from a plugin takeover decision and publishes usage when not already accounted by nested execution.
func BuildPluginCompactionResponse(ctx context.Context, reporter *UsageReporter, auth *cliproxyauth.Auth, provider string, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, baseModel string, decision cliproxyexecutor.CompactionHookResponse) (cliproxyexecutor.Response, error) {
	if errReject := PluginCompactionRejectionError(decision); errReject != nil {
		return cliproxyexecutor.Response{}, errReject
	}
	resolvedBaseModel := resolveCompactionBaseModel(req.Model, baseModel)
	capsule := strings.TrimSpace(decision.EncryptedContent)
	responseID := strings.TrimSpace(decision.ResponseID)
	itemID := strings.TrimSpace(decision.ItemID)
	if capsule == "" {
		if strings.TrimSpace(decision.Summary) == "" {
			return cliproxyexecutor.Response{}, fmt.Errorf("plugin compaction returned empty summary and encrypted_content")
		}
		sealedCapsule, sealedRespID, sealedItemID, errSeal := SealResponsesCompactionSummary(ctx, provider, req.Model, resolvedBaseModel, opts, decision.Summary)
		if errSeal != nil {
			return cliproxyexecutor.Response{}, fmt.Errorf("seal compaction capsule: %w", errSeal)
		}
		capsule = sealedCapsule
		if responseID == "" {
			responseID = sealedRespID
		}
		if itemID == "" {
			itemID = sealedItemID
		}
	} else if itemID == "" && !RecognizedAntigravityCompactionCapsule(capsule) {
		itemID = pluginCompactionItemIDPrefix + uuid.NewString()
	}

	var (
		inputTokens     int
		outputTokens    int
		totalTokens     int
		cachedTokens    int
		reasoningTokens int
	)
	if decision.Usage != nil {
		inputTokens = int(decision.Usage.InputTokens)
		outputTokens = int(decision.Usage.OutputTokens)
		totalTokens = int(decision.Usage.TotalTokens)
		if totalTokens == 0 && (inputTokens > 0 || outputTokens > 0) {
			totalTokens = inputTokens + outputTokens
		}
		cachedTokens = int(decision.Usage.CachedTokens)
		reasoningTokens = int(decision.Usage.ReasoningTokens)
	}

	respPayload := BuildAntigravityCompactionResponseWithIDs(resolvedBaseModel, capsule, responseID, itemID, inputTokens, outputTokens, totalTokens)
	if cachedTokens != 0 || reasoningTokens != 0 {
		respDoc := ojson.NewDoc(respPayload)
		_ = respDoc.Set("usage.input_tokens_details.cached_tokens", cachedTokens)
		_ = respDoc.Set("usage.output_tokens_details.reasoning_tokens", reasoningTokens)
		respPayload = respDoc.Bytes()
	}

	if !decision.NestedExecution && decision.Usage != nil && (inputTokens > 0 || outputTokens > 0 || totalTokens > 0 || cachedTokens > 0 || reasoningTokens > 0) {
		if reporter == nil && auth != nil {
			reporter = NewUsageReporter(ctx, provider, req.Model, auth)
		}
		if reporter != nil {
			reporter.Publish(ctx, usage.Detail{
				InputTokens:     int64(inputTokens),
				OutputTokens:    int64(outputTokens),
				TotalTokens:     int64(totalTokens),
				CachedTokens:    int64(cachedTokens),
				ReasoningTokens: int64(reasoningTokens),
			})
		}
	}

	return cliproxyexecutor.Response{
		Payload: respPayload,
		Headers: decision.Headers.Clone(),
	}, nil
}

// BuildPluginCompactionStreamResult converts a sealed compaction Response into a StreamResult.
func BuildPluginCompactionStreamResult(modelName string, resp cliproxyexecutor.Response) (*cliproxyexecutor.StreamResult, error) {
	chunks, errChunks := BuildResponsesCompactionStreamChunksFromResponse(modelName, resp.Payload)
	if errChunks != nil {
		return nil, errChunks
	}
	out := make(chan cliproxyexecutor.StreamChunk, len(chunks))
	for _, chunk := range chunks {
		out <- cliproxyexecutor.StreamChunk{Payload: chunk}
	}
	close(out)
	return &cliproxyexecutor.StreamResult{
		Headers: resp.Headers,
		Chunks:  out,
	}, nil
}

// ResolveCompactionIDs selects response and item IDs with Compact decision IDs taking precedence over Seal IDs.
func ResolveCompactionIDs(decision cliproxyexecutor.CompactionHookResponse, sealedResponseID, sealedItemID, capsule string) (responseID, itemID string) {
	if decision.Handled {
		responseID = strings.TrimSpace(decision.ResponseID)
		itemID = strings.TrimSpace(decision.ItemID)
	}
	if responseID == "" {
		responseID = strings.TrimSpace(sealedResponseID)
	}
	if itemID == "" {
		itemID = strings.TrimSpace(sealedItemID)
	}
	if itemID == "" && !RecognizedAntigravityCompactionCapsule(capsule) {
		itemID = pluginCompactionItemIDPrefix + uuid.NewString()
	}
	return responseID, itemID
}

// BuildResponsesCompactionResponseFromSummaryWithHooks seals summary text from an OpenAI Responses payload using plugin sealing hooks when present and preserving explicit IDs from decision.
func BuildResponsesCompactionResponseFromSummaryWithHooks(ctx context.Context, provider, modelName, baseModel string, opts cliproxyexecutor.Options, decision cliproxyexecutor.CompactionHookResponse, summaryPayload []byte) ([]byte, error) {
	if errStatus := ValidateResponsesCompactionSummaryStatus(summaryPayload); errStatus != nil {
		return nil, errStatus
	}
	summaryText, errExtract := ExtractAntigravitySummaryText(summaryPayload)
	if errExtract != nil {
		return nil, fmt.Errorf("extract summary: %w", errExtract)
	}
	resolvedBaseModel := resolveCompactionBaseModel(modelName, baseModel)
	capsule, sealedResponseID, sealedItemID, errSeal := SealResponsesCompactionSummary(ctx, provider, modelName, resolvedBaseModel, opts, summaryText)
	if errSeal != nil {
		return nil, fmt.Errorf("seal compaction capsule: %w", errSeal)
	}
	responseID, itemID := ResolveCompactionIDs(decision, sealedResponseID, sealedItemID, capsule)
	inputTokens, outputTokens, totalTokens, cachedTokens, reasoningTokens := ExtractResponsesCompactionUsage(summaryPayload)
	respPayload := BuildAntigravityCompactionResponseWithIDs(resolvedBaseModel, capsule, responseID, itemID, inputTokens, outputTokens, totalTokens)
	respDoc := ojson.NewDoc(respPayload)
	_ = respDoc.Set("usage.input_tokens_details.cached_tokens", cachedTokens)
	_ = respDoc.Set("usage.output_tokens_details.reasoning_tokens", reasoningTokens)
	return respDoc.Bytes(), nil
}

// MergeCompactionHeaders merges plugin-supplied response headers into target without dropping existing headers.
func MergeCompactionHeaders(target, extra http.Header) http.Header {
	if len(extra) == 0 {
		return target
	}
	if target == nil {
		return extra.Clone()
	}
	out := target.Clone()
	for k, vals := range extra {
		out[k] = append([]string(nil), vals...)
	}
	return out
}

// ExpandResponsesCompactionCapsulesWithContext expands plugin and core CPA compaction capsules while dropping unrecognized foreign compaction items.
func ExpandResponsesCompactionCapsulesWithContext(ctx context.Context, req *cliproxyexecutor.Request, opts *cliproxyexecutor.Options, provider string) error {
	return expandResponsesCompactionCapsulesWithContext(ctx, req, opts, provider, true)
}

// ExpandRecognizedResponsesCompactionCapsulesWithContext expands plugin and core CPA compaction capsules while preserving unrecognized foreign compaction items.
func ExpandRecognizedResponsesCompactionCapsulesWithContext(ctx context.Context, req *cliproxyexecutor.Request, opts *cliproxyexecutor.Options, provider string) error {
	return expandResponsesCompactionCapsulesWithContext(ctx, req, opts, provider, false)
}

func expandResponsesCompactionCapsulesWithContext(ctx context.Context, req *cliproxyexecutor.Request, opts *cliproxyexecutor.Options, provider string, dropForeign bool) error {
	hasPluginExpand := opts != nil && opts.CompactionHooks != nil && opts.CompactionHooks.Expand != nil
	if !hasPluginExpand {
		if dropForeign {
			return ExpandResponsesCompactionCapsules(req, opts, provider)
		}
		return ExpandRecognizedResponsesCompactionCapsules(req, opts)
	}

	reqHasItem := req != nil && HasResponsesCompactionItem(req.Payload)
	origHasItem := opts != nil && HasResponsesCompactionItem(opts.OriginalRequest)
	if !reqHasItem && !origHasItem {
		return nil
	}

	modelName := ""
	if req != nil {
		modelName = req.Model
	}
	baseModel := resolveCompactionBaseModel(modelName, "")
	var hookOpts cliproxyexecutor.Options
	if opts != nil {
		hookOpts = *opts
	}
	cache := make(map[string]cliproxyexecutor.CompactionExpandHookResponse)

	sameOriginal := req != nil && opts != nil && len(opts.OriginalRequest) > 0 && bytes.Equal(req.Payload, opts.OriginalRequest)
	if reqHasItem {
		doc := ojson.NewDoc(req.Payload)
		changed, errExpand := expandCompactionCapsulesDocWithHooks(ctx, doc, provider, modelName, baseModel, hookOpts, dropForeign, cache)
		if errExpand != nil {
			return errExpand
		}
		if changed {
			req.Payload = doc.Bytes()
		}
	}
	if opts != nil && len(opts.OriginalRequest) > 0 {
		if sameOriginal {
			if req != nil {
				opts.OriginalRequest = req.Payload
			}
			return nil
		}
		if origHasItem {
			doc := ojson.NewDoc(opts.OriginalRequest)
			changed, errExpand := expandCompactionCapsulesDocWithHooks(ctx, doc, provider, modelName, baseModel, hookOpts, dropForeign, cache)
			if errExpand != nil {
				return errExpand
			}
			if changed {
				opts.OriginalRequest = doc.Bytes()
			}
		}
	}
	return nil
}

func expandCompactionCapsulesDocWithHooks(ctx context.Context, doc *ojson.Doc, provider, modelName, baseModel string, opts cliproxyexecutor.Options, dropForeign bool, cache map[string]cliproxyexecutor.CompactionExpandHookResponse) (bool, error) {
	if doc == nil || doc.Len() == 0 {
		return false, nil
	}
	input := doc.Get("input")
	if !input.IsArray() {
		return false, nil
	}

	items := input.Array()
	retained := make([]string, 0, len(items))
	changed := false
	dropped := 0

	for _, item := range items {
		if item.Get("type").String() != "compaction" {
			retained = append(retained, item.Raw)
			continue
		}

		itemID := strings.TrimSpace(item.Get("id").String())
		encryptedContent := item.Get("encrypted_content").String()

		pluginHandled := false
		if opts.CompactionHooks != nil && opts.CompactionHooks.Expand != nil {
			key := item.Raw
			expandResp, cached := cache[key]
			if !cached {
				expandResp = opts.CompactionHooks.Expand(cliproxyexecutor.WithoutWebsocketTransport(ctx), cliproxyexecutor.CompactionExpandHookRequest{
					Provider:         strings.TrimSpace(provider),
					Model:            modelName,
					BaseModel:        baseModel,
					RequestedModel:   requestedModelFromCompactionOptions(opts, modelName),
					ItemID:           itemID,
					EncryptedContent: encryptedContent,
					RawItem:          []byte(item.Raw),
					Metadata:         opts.Metadata,
				})
				cache[key] = expandResp
			}
			if expandResp.Handled {
				if expandResp.Reject {
					return false, &CompactionHookError{
						Code:    expandResp.RejectStatusCode,
						Message: expandResp.RejectMessage,
					}
				}
				if len(expandResp.ReplacementItems) > 0 {
					for _, raw := range expandResp.ReplacementItems {
						trimmed := bytes.TrimSpace(raw)
						if len(trimmed) == 0 || !ojson.ValidBytes(trimmed) {
							return false, fmt.Errorf("plugin compaction expansion returned invalid JSON item")
						}
						parsed := ojson.ParseBytes(trimmed)
						if !parsed.IsObject() {
							return false, fmt.Errorf("plugin compaction expansion item must be a JSON object")
						}
						itemType := strings.TrimSpace(parsed.Get("type").String())
						if itemType == "compaction" || itemType == "compaction_trigger" {
							return false, fmt.Errorf("plugin compaction expansion item type %q is not allowed", itemType)
						}
						retained = append(retained, string(trimmed))
					}
					changed = true
					pluginHandled = true
				} else if strings.TrimSpace(expandResp.Summary) != "" {
					retained = append(retained, buildCompactionDeveloperMessageJSON(expandResp.Summary))
					changed = true
					pluginHandled = true
				}
			}
		}
		if pluginHandled {
			continue
		}

		if isRecognizedCPACompactionItem(item) {
			summary, errUnseal := UnsealAntigravityCompaction(encryptedContent)
			if errUnseal != nil {
				return false, fmt.Errorf("invalid compaction capsule: %w", errUnseal)
			}
			retained = append(retained, buildCompactionDeveloperMessageJSON(summary))
			changed = true
			continue
		}

		if dropForeign {
			dropped++
			changed = true
			continue
		}
		retained = append(retained, item.Raw)
	}

	if dropped > 0 {
		log.Warnf("%s compaction: dropped %d non-CPA compaction item(s)", provider, dropped)
	}
	if !changed {
		return false, nil
	}
	if errSet := doc.SetRaw("input", "["+strings.Join(retained, ",")+"]"); errSet != nil {
		return false, errSet
	}
	return true, nil
}

func buildCompactionDeveloperMessageJSON(summary string) string {
	msgDoc := ojson.NewDocString(`{"type":"message","role":"developer","content":[{"type":"input_text"}]}`)
	_ = msgDoc.Set("content.0.text", "Context summary from previous turns:\n"+summary)
	return msgDoc.String()
}
