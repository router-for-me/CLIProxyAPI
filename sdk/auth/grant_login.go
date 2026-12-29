package auth

import (
	"context"
	"net/http"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/claude"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/codex"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/devin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/kimi"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/meta"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

// LoginCredentialMetadata returns the credential-store fields of a completed login.
// The returned metadata is confidential and belongs in the authoritative store.
func LoginCredentialMetadata(record *coreauth.Auth) (map[string]any, error) {
	fields := make(map[string]any)
	if record.Storage != nil {
		wire, err := json.Marshal(record.Storage)
		if err != nil {
			return nil, err
		}
		if err = json.Unmarshal(wire, &fields); err != nil {
			return nil, err
		}
	}
	for k, v := range record.Metadata {
		fields[k] = v
	}
	fields["type"] = record.Provider
	return fields, nil
}

func CompleteCodexCode(ctx context.Context, svc *codex.CodexAuth, code, redirect string, pkce *CodexPKCE) (*coreauth.Auth, error) {
	bundle, err := svc.ExchangeCodeForTokensWithRedirect(ctx, code, redirect, pkce)
	if err != nil {
		return nil, err
	}
	return NewCodexAuthenticator().buildAuthRecord(svc, bundle)
}

func CompleteClaudeCode(ctx context.Context, svc *claude.ClaudeAuth, code, state string, pkce *ClaudePKCE) (*coreauth.Auth, error) {
	bundle, err := svc.ExchangeCodeForTokens(ctx, code, state, pkce)
	if err != nil {
		return nil, err
	}
	return buildClaudeLoginRecord(svc, bundle)
}

type KimiLogin = kimi.KimiAuth
type KimiDeviceCode = kimi.DeviceCodeResponse

func NewKimiLogin(cfg *config.Config, domain string) *KimiLogin {
	return kimi.NewKimiAuthWithDomain(cfg, domain)
}

type MetaLogin = meta.MetaAuth
type MetaDeviceCode = meta.DeviceCodeResponse

func NewMetaLogin(cfg *config.Config) *MetaLogin { return meta.NewMetaAuth(cfg) }

func NewDevinLogin(client *http.Client) *devin.DevinAuthService {
	return devin.NewDevinAuthService(client)
}
func GenerateDevinPKCE() (*devin.PKCECodes, error) { return devin.GeneratePKCECodes() }
