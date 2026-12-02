package handlers

import (
	"errors"
	"net/http"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/interfaces"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	"golang.org/x/net/context"
)

// validateHTTPResponsesContinuation rejects an HTTP POST Responses request that
// continues a conversation through previous_response_id when a resolved native
// provider would drop the pointer and silently answer without prior history.
// WebSocket continuations (GET upgrades) and SDK callers without a gin request
// keep their own continuation handling and are not checked here.
func validateHTTPResponsesContinuation(ctx context.Context, entryProtocol, alt string, stream bool, providers []string, payload []byte) *interfaces.ErrorMessage {
	if entryProtocol != sdktranslator.FormatOpenAIResponse.String() {
		return nil
	}
	ginCtx, ok := ctx.Value("gin").(*gin.Context)
	if !ok || ginCtx == nil || ginCtx.Request == nil || ginCtx.Request.Method != http.MethodPost {
		return nil
	}
	if strings.TrimSpace(ojson.GetBytesNoCopy(payload, "previous_response_id").String()) == "" {
		return nil
	}
	for _, provider := range providers {
		switch provider {
		case "codex", "claude", "xai", "antigravity":
			// Native HTTP adapters discard this pointer and cannot reconstruct its
			// history, except on the compaction routes that forward it upstream.
			if !forwardsResponsesContinuation(provider, alt, stream, payload) {
				return fullReplayRequiredError()
			}
		}
	}
	return nil
}

// forwardsResponsesContinuation reports whether the provider's executor sends
// previous_response_id upstream for this request: Codex and xAI keep it on
// /responses/compact, and xAI also keeps it on streaming compaction_trigger turns.
// Keep it in sync with the executors: CodexExecutor.executeCompact and
// XAIExecutor.executeCompactRequest forward the pointer, while their regular
// request builders delete it.
func forwardsResponsesContinuation(provider, alt string, stream bool, payload []byte) bool {
	switch provider {
	case "codex":
		return alt == "responses/compact"
	case "xai":
		return alt == "responses/compact" || (stream && helps.HasResponsesCompactionTrigger(payload))
	default:
		return false
	}
}

func fullReplayRequiredError() *interfaces.ErrorMessage {
	return &interfaces.ErrorMessage{
		StatusCode: http.StatusBadRequest,
		Error:      errors.New(`{"error":{"message":"previous_response_id is not supported for this model over HTTP; resend the full conversation input without previous_response_id","type":"invalid_request_error","code":"full_replay_required","param":"previous_response_id"}}`),
	}
}
