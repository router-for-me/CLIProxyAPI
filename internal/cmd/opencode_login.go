package cmd

import (
	"context"
	"fmt"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	sdkAuth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	log "github.com/sirupsen/logrus"
)

// DoOpenCodeLogin triggers the OpenCode device flow and saves the credential.
func DoOpenCodeLogin(cfg *config.Config, options *LoginOptions) {
	if options == nil {
		options = &LoginOptions{}
	}
	manager := newAuthManager()
	metadata := map[string]string{}
	if server := strings.TrimSpace(options.Server); server != "" {
		metadata["server"] = server
	}
	authOpts := &sdkAuth.LoginOptions{
		NoBrowser: options.NoBrowser,
		ProxyURL:  options.ProxyURL,
		Metadata:  metadata,
		Prompt:    options.Prompt,
	}
	record, savedPath, errLogin := manager.Login(context.Background(), "opencode", cfg, authOpts)
	if errLogin != nil {
		log.Errorf("OpenCode authentication failed: %v", errLogin)
		return
	}
	if savedPath != "" {
		fmt.Printf("Authentication saved to %s\n", savedPath)
	}
	if record != nil && record.Label != "" {
		fmt.Printf("Authenticated as %s\n", record.Label)
	}
	fmt.Println("OpenCode authentication successful!")
}
