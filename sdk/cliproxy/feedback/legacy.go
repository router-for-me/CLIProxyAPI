// Package feedback decodes the scheduler facts retained by older CPA nodes.
package feedback

import (
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

// LegacyFailure uses the executor's provider classification when structured feedback is absent.
func LegacyFailure(provider string, status int, body string, modelLevelCooling bool, observed time.Time) *usage.CredentialFailure {
	var err error
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "codex":
		err = executor.CodexReportedFailure(status, []byte(body), modelLevelCooling, observed)
	case "antigravity":
		err = executor.AntigravityReportedFailure(status, []byte(body))
	case "devin":
		err = executor.DevinReportedFailure(status, []byte(body), observed)
	default:
		return nil
	}
	return auth.CredentialFailureFromError(err)
}
