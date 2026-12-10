package cmd

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	sdkAuth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	log "github.com/sirupsen/logrus"
)

// DoKiroLogin imports the token the Kiro IDE/CLI saved after sign-in and stores it as a "kiro" auth file.
// KIRO_TOKEN_FILE overrides the default ~/.aws/sso/cache/kiro-auth-token.json location.
func DoKiroLogin(cfg *config.Config, options *LoginOptions) {
	if options == nil {
		options = &LoginOptions{}
	}
	metadata := map[string]string{}
	if tokenFile := strings.TrimSpace(os.Getenv("KIRO_TOKEN_FILE")); tokenFile != "" {
		metadata[sdkAuth.KiroTokenFileMetadataKey] = tokenFile
	}
	authOpts := &sdkAuth.LoginOptions{
		NoBrowser: options.NoBrowser,
		ProxyURL:  options.ProxyURL,
		Metadata:  metadata,
		Prompt:    options.Prompt,
	}

	record, savedPath, err := newAuthManager().Login(context.Background(), "kiro", cfg, authOpts)
	if err != nil {
		log.Errorf("Kiro authentication failed: %v", err)
		return
	}
	if savedPath != "" {
		fmt.Printf("Authentication saved to %s\n", savedPath)
	}
	if record != nil && record.Label != "" {
		fmt.Printf("Imported %s\n", record.Label)
	}
	fmt.Println("Kiro authentication successful!")
}
