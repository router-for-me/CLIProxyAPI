package cmd

import (
	"context"
	"fmt"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/googleultra"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/constant"
	sdkAuth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	log "github.com/sirupsen/logrus"
)

// DoGoogleUltraLogin triggers the OAuth flow for the google-ultra provider and saves tokens.
func DoGoogleUltraLogin(cfg *config.Config, options *LoginOptions) {
	if _, errCfg := googleultra.ResolveClientSettings(cfg); errCfg != nil {
		fmt.Printf("Google AI Ultra login is disabled: %v\n", errCfg)
		log.Warnf("Google AI Ultra login is disabled: %v", errCfg)
		return
	}
	if options == nil {
		options = &LoginOptions{}
	}

	promptFn := options.Prompt
	if promptFn == nil {
		promptFn = defaultProjectPrompt()
	}

	manager := newAuthManager()
	authOpts := &sdkAuth.LoginOptions{
		NoBrowser:    options.NoBrowser,
		CallbackPort: options.CallbackPort,
		CallbackHost: options.CallbackHost,
		ProxyURL:     options.ProxyURL,
		Metadata:     map[string]string{},
		Prompt:       promptFn,
	}

	_, savedPath, errLogin := manager.Login(context.Background(), constant.GoogleUltra, cfg, authOpts)
	if errLogin != nil {
		log.Errorf("Google AI Ultra authentication failed: %v", errLogin)
		return
	}

	if savedPath != "" {
		fmt.Printf("Authentication saved to %s\n", savedPath)
	}
	fmt.Println("Google AI Ultra authentication successful!")
}
