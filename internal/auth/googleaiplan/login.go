package googleaiplan

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/MoeForge/moego/base64"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// PKCECodes contains the PKCE code verifier and code challenge pair.
type PKCECodes struct {
	CodeVerifier  string
	CodeChallenge string
}

// GeneratePKCECodes generates a random code verifier and its S256 challenge.
func GeneratePKCECodes() (*PKCECodes, error) {
	buf := make([]byte, 64)
	if _, err := rand.Read(buf); err != nil {
		return nil, fmt.Errorf("failed to generate random bytes: %w", err)
	}
	verifier := base64.RawURLEncoding.EncodeToString(buf)
	hash := sha256.Sum256([]byte(verifier))
	return &PKCECodes{
		CodeVerifier:  verifier,
		CodeChallenge: base64.RawURLEncoding.EncodeToString(hash[:]),
	}, nil
}

// BuildAuthorizationURL builds the Google accounts authorization URL for a
// plan sign-in. The plan scope is requested offline (refresh token) with a
// consent prompt so repeated sign-ins keep issuing refresh tokens.
func BuildAuthorizationURL(clientID, authorizeEndpoint, redirectURI, codeChallenge, state string) string {
	if authorizeEndpoint == "" {
		authorizeEndpoint = AuthorizeEndpoint
	}
	q := url.Values{
		"client_id":             {clientID},
		"redirect_uri":          {redirectURI},
		"response_type":         {"code"},
		"scope":                 {Scopes},
		"state":                 {state},
		"code_challenge":        {codeChallenge},
		"code_challenge_method": {"S256"},
		"access_type":           {"offline"},
		"prompt":                {"consent"},
	}
	return authorizeEndpoint + "?" + q.Encode()
}

// parseIDTokenClaims extracts the email and subject from a Google ID token.
// The token was received directly from the token endpoint over TLS, so the
// claims are only used to name and label the stored credential.
func parseIDTokenClaims(idToken string) (email, subject string) {
	parts := strings.Split(idToken, ".")
	if len(parts) != 3 {
		return "", ""
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return "", ""
	}
	var claims struct {
		Email string `json:"email"`
		Sub   string `json:"sub"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil {
		return "", ""
	}
	return strings.TrimSpace(claims.Email), strings.TrimSpace(claims.Sub)
}

// RecordRequest carries everything a completed sign-in needs to persist.
type RecordRequest struct {
	Token         *RefreshResult
	DPoPKey       *DPoPKey
	IDToken       string
	ClientID      string
	ClientSecret  string
	TokenEndpoint string
	BaseURL       string
}

// CreateAuthRecord builds the credential record shared by the CLI and the
// management OAuth flow. The DPoP key is stored next to the tokens: the plan's
// refresh tokens are bound to it and become useless without it.
func CreateAuthRecord(req RecordRequest) (*coreauth.Auth, error) {
	if req.Token == nil || strings.TrimSpace(req.Token.AccessToken) == "" {
		return nil, fmt.Errorf("google-ai-plan: sign-in did not produce an access token")
	}
	if req.DPoPKey == nil || req.DPoPKey.D == "" {
		return nil, fmt.Errorf("google-ai-plan: sign-in did not produce a DPoP key")
	}
	email, subject := parseIDTokenClaims(req.IDToken)
	identifier := email
	if identifier == "" {
		identifier = subject
	}
	if identifier == "" {
		digest := sha256.Sum256([]byte(req.Token.AccessToken))
		identifier = fmt.Sprintf("user-%x", digest[:8])
	}
	// Profile values must never introduce path components into filenames.
	fileIdentifier := strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' || r == '.' || r == '@' {
			return r
		}
		return '_'
	}, identifier)
	if fileIdentifier != identifier || len(fileIdentifier) > 160 {
		digest := sha256.Sum256([]byte(identifier))
		fileIdentifier = fmt.Sprintf("user-%x", digest[:8])
	}
	fileName := fmt.Sprintf("google-ai-plan-%s.json", fileIdentifier)
	label := "Google AI Plan"
	if email != "" {
		label = fmt.Sprintf("Google AI Plan (%s)", email)
	}

	dpopKeyJSON, err := json.Marshal(req.DPoPKey)
	if err != nil {
		return nil, fmt.Errorf("google-ai-plan: failed to serialize DPoP key: %w", err)
	}
	if req.Token.ExpiresIn <= 0 {
		return nil, fmt.Errorf("google-ai-plan: token response had no expires_in")
	}
	expires := time.Now().Add(time.Duration(req.Token.ExpiresIn) * time.Second).UTC().Format(time.RFC3339)

	attributes := map[string]string{
		"client_id":     req.ClientID,
		"client_secret": req.ClientSecret,
		"auth_kind":     "oauth",
	}
	if req.TokenEndpoint != "" {
		attributes["token_endpoint"] = req.TokenEndpoint
	}
	if req.BaseURL != "" {
		attributes["base_url"] = req.BaseURL
	}
	if email != "" {
		attributes["email"] = email
	}
	metadata := map[string]any{
		"type":          "google-ai-plan",
		"access_token":  req.Token.AccessToken,
		"refresh_token": req.Token.RefreshToken,
		"expires":       expires,
		"dpop_key":      string(dpopKeyJSON),
		"dpop_nonce":    req.Token.DPoPNonce,
		"auth_kind":     "oauth",
	}
	if email != "" {
		metadata["email"] = email
	}

	return &coreauth.Auth{
		ID:         fileName,
		Provider:   "google-ai-plan",
		FileName:   fileName,
		Label:      label,
		Status:     coreauth.StatusActive,
		Attributes: attributes,
		Metadata:   metadata,
	}, nil
}

// OAuthResult is the outcome of a loopback callback.
type OAuthResult struct {
	Code  string
	State string
	Error string
}

// OAuthServer is a minimal loopback redirect receiver for CLI sign-in.
type OAuthServer struct {
	port       int
	path       string
	listener   net.Listener
	server     *http.Server
	resultChan chan *OAuthResult
}

// NewOAuthServer creates a loopback server on /callback; port 0 picks an
// ephemeral port.
func NewOAuthServer(port int) *OAuthServer {
	return NewOAuthServerWithPath(port, "/callback")
}

// NewOAuthServerWithPath creates a loopback server serving a custom redirect
// path, for clients whose registered callback is not /callback.
func NewOAuthServerWithPath(port int, path string) *OAuthServer {
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	return &OAuthServer{port: port, path: path, resultChan: make(chan *OAuthResult, 1)}
}

// Start binds the loopback listener and returns the actual port.
func (s *OAuthServer) Start() (int, error) {
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", s.port))
	if err != nil {
		return 0, fmt.Errorf("failed to bind local OAuth server: %w", err)
	}
	s.listener = ln
	s.port = ln.Addr().(*net.TCPAddr).Port
	mux := http.NewServeMux()
	mux.HandleFunc(s.path, func(w http.ResponseWriter, r *http.Request) {
		result := &OAuthResult{
			Code:  strings.TrimSpace(r.URL.Query().Get("code")),
			State: strings.TrimSpace(r.URL.Query().Get("state")),
			Error: strings.TrimSpace(r.URL.Query().Get("error")),
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("<html><body><p>Sign-in complete. You can close this tab.</p></body></html>"))
		select {
		case s.resultChan <- result:
		default:
		}
	})
	s.server = &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		WriteTimeout:      5 * time.Second,
	}
	go func() { _ = s.server.Serve(ln) }()
	return s.port, nil
}

// Stop shuts the loopback server down.
func (s *OAuthServer) Stop() {
	if s.server != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = s.server.Shutdown(ctx)
	}
}

// WaitForCallback blocks until the browser redirect lands or the timeout hits.
func (s *OAuthServer) WaitForCallback(timeout time.Duration) (*OAuthResult, error) {
	return s.WaitForCallbackWithContext(context.Background(), timeout)
}

// WaitForCallbackWithContext is WaitForCallback with a caller-supplied context.
func (s *OAuthServer) WaitForCallbackWithContext(ctx context.Context, timeout time.Duration) (*OAuthResult, error) {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case result := <-s.resultChan:
		return result, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-timer.C:
		return nil, fmt.Errorf("timed out waiting for sign-in redirect")
	}
}
