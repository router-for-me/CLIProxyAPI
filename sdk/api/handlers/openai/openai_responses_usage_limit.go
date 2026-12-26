package openai

import (
	"net/http"
	"strings"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/interfaces"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// codexMaxPoolWait is the longest pool recovery a Codex client is told to
// sleep on. Codex honors Retry-After without telling the user, so a quota
// reset hours away left turns hanging silently until someone noticed.
const codexMaxPoolWait = time.Minute

// WriteErrorResponse reports a credential pool that recovers only after
// codexMaxPoolWait to Codex clients as the terminal usage_limit_reached with
// the reset time. Per-attempt retry hints, explicit plugin or upstream bodies,
// and other clients keep the base behavior.
func (h *OpenAIResponsesAPIHandler) WriteErrorResponse(c *gin.Context, msg *interfaces.ErrorMessage) {
	if msg != nil && msg.Error != nil && !msg.DirectResponse && !c.Writer.Written() && isCodexResponsesClientRequest(c) {
		if resetIn, exhausted := coreauth.PoolRecoveryDelay(msg.Error); exhausted && resetIn > codexMaxPoolWait {
			writeResponsesUsageLimit(c, msg, resetIn, time.Now())
			return
		}
	}
	h.BaseAPIHandler.WriteErrorResponse(c, msg)
}

func writeResponsesUsageLimit(c *gin.Context, msg *interfaces.ErrorMessage, resetIn time.Duration, now time.Time) {
	seconds := int64((resetIn + time.Second - 1) / time.Second)
	doc := ojson.NewDoc([]byte(`{}`))
	_ = doc.Set("error.type", "usage_limit_reached")
	_ = doc.Set("error.code", "usage_limit_reached")
	_ = doc.Set("error.message", strings.TrimSpace(msg.Error.Error()))
	_ = doc.Set("error.resets_in_seconds", seconds)
	_ = doc.Set("error.resets_at", now.Unix()+seconds)
	c.Writer.Header().Del("Retry-After")
	c.Writer.Header().Set("Content-Type", "application/json")
	c.Status(http.StatusTooManyRequests)
	_, _ = c.Writer.Write(doc.Bytes())
}
