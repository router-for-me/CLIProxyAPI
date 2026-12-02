package handlers

import (
	"errors"
	"net/http"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/interfaces"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	"golang.org/x/net/context"
)

func validateHTTPResponsesContinuation(ctx context.Context, entryProtocol string, providers []string, payload []byte) *interfaces.ErrorMessage {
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
			// Native HTTP adapters discard this pointer and cannot reconstruct its history.
			return &interfaces.ErrorMessage{
				StatusCode: http.StatusBadRequest,
				Error:      errors.New(`{"error":{"type":"invalid_request_error","code":"full_replay_required","message":"Replay the full conversation input without previous_response_id for native HTTP model routes."}}`),
			}
		}
	}
	return nil
}
