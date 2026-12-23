package redisqueue

import (
	"context"
	"net/http"
	"testing"

	internallogging "github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

func TestUsageQueuePluginPropagatesAccountID(t *testing.T) {
	withEnabledQueue(t, func() {
		ctx := internallogging.WithResponseStatusHolder(context.Background())
		internallogging.SetResponseStatus(ctx, http.StatusOK)

		plugin := &usageQueuePlugin{}
		plugin.HandleUsage(ctx, coreusage.Record{
			Provider:  "claude",
			Model:     "claude-sonnet-4",
			AuthID:    "claude:apikey:123456",
			AccountID: "  acct-billing-1  ",
			Detail:    coreusage.Detail{InputTokens: 5, OutputTokens: 5, TotalTokens: 10},
		})
		payload := popSinglePayload(t)
		requireStringField(t, payload, "account_id", "acct-billing-1")

		plugin.HandleUsage(ctx, coreusage.Record{
			Provider: "claude",
			Model:    "claude-sonnet-4",
			AuthID:   "claude:apikey:789012",
			Detail:   coreusage.Detail{InputTokens: 5, OutputTokens: 5, TotalTokens: 10},
		})
		payloadEmpty := popSinglePayload(t)
		requireMissingField(t, payloadEmpty, "account_id")
	})
}
