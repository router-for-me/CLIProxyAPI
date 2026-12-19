package cmd

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/antigravity"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	sdkAuth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	log "github.com/sirupsen/logrus"
)

// DoAntigravityLogin triggers the OAuth flow for the antigravity provider and saves tokens.
func DoAntigravityLogin(cfg *config.Config, options *LoginOptions) {
	if options == nil {
		options = &LoginOptions{}
	}

	promptFn := options.Prompt
	if promptFn == nil {
		promptFn = defaultProjectPrompt()
	}

	authOpts, errOpts := antigravityLoginAuthOptions(options)
	if errOpts != nil {
		log.Errorf("Antigravity authentication failed: %v", errOpts)
		return
	}
	authOpts.Prompt = promptFn

	manager := newAuthManager()

	_, savedPath, err := manager.Login(context.Background(), "antigravity", cfg, authOpts)
	if errors.Is(err, sdkAuth.ErrAntigravityEnterpriseLoginRequired) {
		log.Errorf("Antigravity authentication failed: %v (pass -antigravity-auth-mode %s and -antigravity-project-id)", err, antigravity.AuthModeBusinessLicensedEnterprise)
		return
	}
	if err != nil {
		log.Errorf("Antigravity authentication failed: %v", err)
		return
	}

	if savedPath != "" {
		fmt.Printf("Authentication saved to %s\n", savedPath)
	}
	fmt.Println("Antigravity authentication successful!")
}

// antigravityLoginAuthOptions maps the command-line login options onto the SDK
// login options. A project without the enterprise mode is rejected instead of
// being dropped, because the consumer flow would silently ignore it.
func antigravityLoginAuthOptions(options *LoginOptions) (*sdkAuth.LoginOptions, error) {
	authMode := strings.ToLower(strings.TrimSpace(options.AntigravityAuthMode))
	projectID := strings.TrimSpace(options.AntigravityProjectID)
	if projectID != "" && authMode != antigravity.AuthModeBusinessLicensedEnterprise {
		return nil, fmt.Errorf("-antigravity-project-id requires -antigravity-auth-mode %s", antigravity.AuthModeBusinessLicensedEnterprise)
	}
	authOpts := &sdkAuth.LoginOptions{
		NoBrowser:    options.NoBrowser,
		CallbackPort: options.CallbackPort,
		ProxyURL:     options.ProxyURL,
		ProjectID:    projectID,
		Metadata:     map[string]string{},
	}
	if authMode != "" {
		authOpts.Metadata[sdkAuth.AntigravityAuthModeMetadataKey] = authMode
	}
	return authOpts, nil
}
