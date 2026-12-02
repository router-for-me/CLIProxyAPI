package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	googleaiplan "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/googleaiplan"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/browser"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/misc"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

// GoogleAIPlanAuthenticator implements the OAuth sign-in for the Google AI plan
// (Google AI Ultra) per-user-quota provider.
type GoogleAIPlanAuthenticator struct {
	CallbackPort int
}

// NewGoogleAIPlanAuthenticator constructs a new Google AI plan authenticator.
func NewGoogleAIPlanAuthenticator() *GoogleAIPlanAuthenticator {
	return &GoogleAIPlanAuthenticator{CallbackPort: 0}
}

// Provider returns the unique provider identifier.
func (a *GoogleAIPlanAuthenticator) Provider() string {
	return "google-ai-plan"
}

// RefreshLead returns nil: the conductor refreshes from the stored expiry.
func (a *GoogleAIPlanAuthenticator) RefreshLead() *time.Duration {
	return nil
}

func planClientCredentials(cfg *config.Config) (clientID, clientSecret, authorizeEndpoint, tokenEndpoint, baseURL string, redirectPath string, redirectPort int, err error) {
	if cfg == nil {
		return "", "", "", "", "", "", 0, fmt.Errorf("google-ai-plan: configuration is required")
	}
	clientID = strings.TrimSpace(cfg.GoogleAIPlan.ClientID)
	if clientID == "" {
		return "", "", "", "", "", "", 0, fmt.Errorf("google-ai-plan: client-id is not configured; set google-ai-plan.client-id in the config file")
	}
	clientSecret = strings.TrimSpace(cfg.GoogleAIPlan.ClientSecret)
	authorizeEndpoint = strings.TrimSpace(cfg.GoogleAIPlan.AuthorizeEndpoint)
	tokenEndpoint = strings.TrimSpace(cfg.GoogleAIPlan.TokenEndpoint)
	baseURL = strings.TrimSpace(cfg.GoogleAIPlan.BaseURL)
	redirectPath = strings.TrimSpace(cfg.GoogleAIPlan.RedirectPath)
	if redirectPath == "" {
		redirectPath = "/callback"
	}
	if !strings.HasPrefix(redirectPath, "/") {
		redirectPath = "/" + redirectPath
	}
	redirectPort = cfg.GoogleAIPlan.RedirectPort
	return clientID, clientSecret, authorizeEndpoint, tokenEndpoint, baseURL, redirectPath, redirectPort, nil
}

// Login executes the interactive browser-based or headless sign-in flow.
func (a *GoogleAIPlanAuthenticator) Login(ctx context.Context, cfg *config.Config, opts *LoginOptions) (*coreauth.Auth, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if opts == nil {
		opts = &LoginOptions{}
	}
	clientID, clientSecret, authorizeEndpoint, tokenEndpoint, baseURL, redirectPath, redirectPort, errCreds := planClientCredentials(cfg)
	if errCreds != nil {
		return nil, errCreds
	}
	httpClient := util.SetProxy(&cfg.SDKConfig, &http.Client{Timeout: 30 * time.Second})

	pkceCodes, errPKCE := googleaiplan.GeneratePKCECodes()
	if errPKCE != nil {
		return nil, fmt.Errorf("google-ai-plan: PKCE generation failed: %w", errPKCE)
	}
	state, errState := misc.GenerateRandomState()
	if errState != nil {
		return nil, fmt.Errorf("google-ai-plan: state generation failed: %w", errState)
	}
	dpopKey, errKey := googleaiplan.GenerateDPoPKey()
	if errKey != nil {
		return nil, fmt.Errorf("google-ai-plan: DPoP key generation failed: %w", errKey)
	}

	exchange := func(code, redirectURI string) (*coreauth.Auth, error) {
		result, errExchange := googleaiplan.ExchangeCode(ctx, httpClient, googleaiplan.ExchangeRequest{
			Code:          code,
			CodeVerifier:  pkceCodes.CodeVerifier,
			RedirectURI:   redirectURI,
			ClientID:      clientID,
			ClientSecret:  clientSecret,
			DPoPKey:       dpopKey,
			TokenEndpoint: tokenEndpoint,
		})
		if errExchange != nil {
			return nil, fmt.Errorf("google-ai-plan: code exchange failed: %w", errExchange)
		}
		return googleaiplan.CreateAuthRecord(googleaiplan.RecordRequest{
			Token:         result,
			DPoPKey:       dpopKey,
			IDToken:       result.IDToken,
			ClientID:      clientID,
			ClientSecret:  clientSecret,
			TokenEndpoint: tokenEndpoint,
			BaseURL:       baseURL,
		})
	}

	// Always bind a loopback redirect: Google no longer offers the OOB flow, so
	// even no-browser sign-ins redirect to 127.0.0.1 (SSH-tunnelable when the
	// browser runs elsewhere). The code stays bound to this redirect URI.
	// A config-pinned redirect port only applies when the caller has no
	// stronger opinion (the flag or the authenticator's CallbackPort).
	callbackPort := redirectPort
	if a.CallbackPort > 0 {
		callbackPort = a.CallbackPort
	}
	if opts.CallbackPort > 0 {
		callbackPort = opts.CallbackPort
	}
	oauthServer := googleaiplan.NewOAuthServerWithPath(callbackPort, redirectPath)
	actualPort, errStart := oauthServer.Start()
	if errStart != nil {
		return nil, fmt.Errorf("google-ai-plan: failed to start loopback callback server: %w", errStart)
	}
	defer oauthServer.Stop()

	redirectURI := fmt.Sprintf("http://127.0.0.1:%d%s", actualPort, redirectPath)
	authURL := googleaiplan.BuildAuthorizationURL(clientID, authorizeEndpoint, redirectURI, pkceCodes.CodeChallenge, state)

	if opts.NoBrowser {
		fmt.Printf("Visit the following URL to continue Google AI plan authentication:\n%s\n\n", authURL)
		util.PrintSSHTunnelInstructions(actualPort)
		if opts.Prompt == nil {
			return nil, fmt.Errorf("google-ai-plan: no-browser mode requires an interactive prompt")
		}
		input, errInput := opts.Prompt("Paste the Google AI plan callback URL or authorization code: ")
		if errInput != nil {
			return nil, fmt.Errorf("google-ai-plan: failed to read pasted input: %w", errInput)
		}
		code, pastedRedirect, errParse := parsePlanManualPaste(input, state)
		if errParse != nil {
			return nil, errParse
		}
		if pastedRedirect != "" {
			redirectURI = pastedRedirect
		}
		if code == "" {
			return nil, fmt.Errorf("google-ai-plan: authentication canceled: no authorization code received")
		}
		return exchange(code, redirectURI)
	}

	fmt.Println("Opening browser for Google AI plan authentication...")
	if !browser.IsAvailable() {
		log.Warn("No browser available; please open the URL manually")
		util.PrintSSHTunnelInstructions(actualPort)
		fmt.Printf("Visit the following URL to continue authentication:\n%s\n", authURL)
	} else if errOpen := browser.OpenURL(authURL); errOpen != nil {
		log.Warnf("Failed to open browser automatically: %v", errOpen)
		util.PrintSSHTunnelInstructions(actualPort)
		fmt.Printf("Visit the following URL to continue authentication:\n%s\n", authURL)
	}

	var result *googleaiplan.OAuthResult
	if opts.Prompt != nil {
		// Offer a manual paste while the loopback server keeps waiting.
		resultCh := make(chan *googleaiplan.OAuthResult, 1)
		go func() {
			res, _ := oauthServer.WaitForCallbackWithContext(ctx, 5*time.Minute)
			resultCh <- res // nil on timeout; unblocks the wait below
		}()
		promptC := time.After(10 * time.Second)
	waitForResult:
		for {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case res := <-resultCh:
				if res == nil {
					return nil, fmt.Errorf("google-ai-plan: timed out waiting for the sign-in redirect")
				}
				result = res
				break waitForResult
			case <-promptC:
				input, errInput := opts.Prompt("Paste the Google AI plan callback URL or authorization code (or press Enter to keep waiting): ")
				if errInput != nil {
					log.Debugf("google-ai-plan manual prompt error: %v", errInput)
					continue
				}
				code, pastedRedirect, errParse := parsePlanManualPaste(input, state)
				if errParse != nil {
					return nil, errParse
				}
				if code == "" {
					continue
				}
				if pastedRedirect != "" {
					redirectURI = pastedRedirect
				}
				result = &googleaiplan.OAuthResult{Code: code, State: state}
				break waitForResult
			}
		}
	} else {
		var errWait error
		result, errWait = oauthServer.WaitForCallbackWithContext(ctx, 5*time.Minute)
		if errWait != nil {
			return nil, fmt.Errorf("google-ai-plan: %w", errWait)
		}
	}

	if result.Error != "" {
		return nil, fmt.Errorf("google-ai-plan: authorization denied: %s", result.Error)
	}
	if result.State != state {
		return nil, fmt.Errorf("google-ai-plan: state mismatch (possible CSRF)")
	}
	if strings.TrimSpace(result.Code) == "" {
		return nil, fmt.Errorf("google-ai-plan: no authorization code received")
	}
	return exchange(result.Code, redirectURI)
}

var errPlanUnrecognizedPaste = errors.New("unrecognized google-ai-plan authorization code or callback URL")

// parsePlanManualPaste classifies a pasted authorization code or full callback
// URL. The redirect URI must be sent back at exchange time, so a pasted URL's
// origin is returned when it looks like our loopback.
func parsePlanManualPaste(input, expectedState string) (code, redirectURI string, err error) {
	trimmed := strings.TrimSpace(strings.Trim(strings.TrimSpace(input), "\"'"))
	if trimmed == "" {
		return "", "", nil
	}
	if parsed, errParse := misc.ParseOAuthCallback(trimmed); errParse == nil && parsed != nil {
		if errMsg := strings.TrimSpace(parsed.Error); errMsg != "" {
			return "", "", fmt.Errorf("google-ai-plan: authorization denied: %s", errMsg)
		}
		if parsed.Code != "" {
			if expectedState != "" && parsed.State != "" && parsed.State != expectedState {
				return "", "", fmt.Errorf("google-ai-plan: state mismatch (possible CSRF)")
			}
			redirectURI = ""
			if u, errURL := url.Parse(trimmed); errURL == nil && u != nil {
				redirectURI = u.Scheme + "://" + u.Host + u.Path
			}
			return parsed.Code, redirectURI, nil
		}
	}
	if !strings.ContainsAny(trimmed, " \t\r\n/?#=") {
		return trimmed, "", nil
	}
	return "", "", errPlanUnrecognizedPaste
}
