package auth

import (
	"context"
	"os"
	"testing"

	codexauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/codex"
)

func TestMain(m *testing.M) {
	codexauth.CheckCodexWindowsReadiness = func(context.Context, string) error { return nil }
	os.Exit(m.Run())
}
