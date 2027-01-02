package auth

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/antigravity"
	log "github.com/sirupsen/logrus"
)

const (
	AntigravityOAuthTokenMaxResponseBytes = 1 << 20
	AntigravityOAuthTokenURL              = antigravity.TokenEndpoint
)

type AntigravityGrant struct {
	AccessToken  string    `json:"access_token"`
	RefreshToken string    `json:"refresh_token"`
	ExpiresIn    int64     `json:"expires_in"`
	TokenType    string    `json:"token_type"`
	Scope        string    `json:"scope"`
	RequestedAt  time.Time `json:"-"`
}

// AntigravityGrantError retains the bounded upstream evidence for the host's error projection.
type AntigravityGrantError struct {
	Status   int
	Header   http.Header
	Body     []byte
	message  string
	terminal antigravity.TerminalOAuthGrantError
}

func (e *AntigravityGrantError) Error() string { return e.message }
func (e *AntigravityGrantError) StatusCode() int {
	if e.terminal != "" {
		return http.StatusUnauthorized
	}
	return e.Status
}
func (e *AntigravityGrantError) Unwrap() error {
	if e.terminal != "" {
		return e.terminal
	}
	return nil
}
func NewAntigravityGrantError(status int, headers http.Header, body []byte, fallback string) *AntigravityGrantError {
	msg := antigravity.FormatOAuthErrorBody(body)
	if msg == "" {
		msg = fallback
	}
	return &AntigravityGrantError{Status: status, Header: headers, Body: body, message: msg, terminal: antigravity.ParseTerminalOAuthGrantError(status, body)}
}

// ExchangeAntigravityGrant exchanges one refresh token using the host's credential transport.
func ExchangeAntigravityGrant(ctx context.Context, client *http.Client, refreshToken string, now func() time.Time) (*AntigravityGrant, error) {
	return ExchangeAntigravityGrantForMetadata(ctx, client, refreshToken, nil, now)
}

// ExchangeAntigravityGrantForMetadata exchanges one refresh token using the OAuth client
// credentials matching metadata (Unified vs legacy Consumer). For Unified OAuth credentials,
// it explicitly names the requested scopes (matching agy CLI's refreshNamingScopes) and falls
// back to UnifiedBusinessScopes (without auth/aicode) if the token endpoint refuses the
// full consumer scope set due to organization policy.
func ExchangeAntigravityGrantForMetadata(ctx context.Context, client *http.Client, refreshToken string, metadata map[string]any, now func() time.Time) (*AntigravityGrant, error) {
	form := antigravityRefreshFormForMetadata(refreshToken, metadata)
	grant, errGrant := exchangeAntigravityGrantForm(ctx, client, form, now)
	if errGrant != nil && antigravity.IsUnifiedOAuthMetadata(metadata) && antigravity.HasAICodeScope(form.Get("scope")) {
		if grantErr, ok := errGrant.(*AntigravityGrantError); ok && antigravity.IsUnifiedOAuthScopeRefusal(grantErr.Status, grantErr.Body) {
			fallbackForm := antigravityRefreshFormForMetadata(refreshToken, metadata)
			fallbackForm.Set("scope", strings.Join(antigravity.UnifiedBusinessScopes, " "))
			return exchangeAntigravityGrantForm(ctx, client, fallbackForm, now)
		}
	}
	return grant, errGrant
}

func exchangeAntigravityGrantForm(ctx context.Context, client *http.Client, form url.Values, now func() time.Time) (*AntigravityGrant, error) {
	httpReq, errReq := http.NewRequestWithContext(ctx, http.MethodPost, antigravity.TokenEndpoint, strings.NewReader(form.Encode()))
	if errReq != nil {
		return nil, errReq
	}
	httpReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	// Leave User-Agent unset so net/http emits Go-http-client/2.0 on HTTP/2
	// and Go-http-client/1.1 on HTTP/1.1, matching the negotiated wire protocol.

	reqStart := now()
	httpResp, errDo := client.Do(httpReq)
	if errDo != nil {
		return nil, errDo
	}
	defer func() {
		if errClose := httpResp.Body.Close(); errClose != nil {
			log.Errorf("antigravity executor: close response body error: %v", errClose)
		}
	}()

	bodyBytes, errRead := io.ReadAll(io.LimitReader(httpResp.Body, AntigravityOAuthTokenMaxResponseBytes+1))
	if errRead != nil {
		return nil, &GrantAcquisitionError{Stage: "response_read", Err: errRead}
	}
	if len(bodyBytes) > AntigravityOAuthTokenMaxResponseBytes {
		return nil, NewAntigravityGrantError(http.StatusBadGateway, nil, nil, "antigravity token refresh response exceeded size limit")
	}

	if httpResp.StatusCode < http.StatusOK || httpResp.StatusCode >= http.StatusMultipleChoices {
		// Token refresh failures are credential-scoped unless a request-terminal
		// policy detail overrides scope; classify raw bounded policy metadata
		// before building the strictly allowlisted and redacted public message.
		fallbackMsg := fmt.Sprintf("antigravity token refresh failed with status %d", httpResp.StatusCode)
		return nil, NewAntigravityGrantError(httpResp.StatusCode, httpResp.Header, bodyBytes, fallbackMsg)
	}

	if rpcErr, hasRPC := antigravity.ParseGoogleInBandRPCError(bodyBytes); hasRPC {
		mappedCode := antigravity.MapGoogleRPCErrorToHTTPCode(rpcErr.Code, rpcErr.Status, rpcErr.IsScopeInsufficient)
		return nil, NewAntigravityGrantError(mappedCode, httpResp.Header, bodyBytes, "antigravity token refresh returned in-band error")
	}

	var tokenResp AntigravityGrant
	if errUnmarshal := json.Unmarshal(bodyBytes, &tokenResp); errUnmarshal != nil {
		return nil, &GrantAcquisitionError{Stage: "response_decode", Err: errUnmarshal}
	}
	tokenResp.AccessToken = strings.TrimSpace(tokenResp.AccessToken)
	if tokenResp.AccessToken == "" {
		return nil, NewAntigravityGrantError(http.StatusBadGateway, nil, nil, "antigravity token refresh returned empty access_token")
	}
	if tokenResp.ExpiresIn <= 0 {
		return nil, NewAntigravityGrantError(http.StatusBadGateway, nil, nil, "antigravity token refresh returned non-positive expires_in")
	}
	if tokenResp.ExpiresIn > antigravity.AICodeTokenMaxTTLSeconds {
		tokenResp.ExpiresIn = antigravity.AICodeTokenMaxTTLSeconds
	}
	tokenResp.RefreshToken = strings.TrimSpace(tokenResp.RefreshToken)
	tokenResp.Scope = strings.TrimSpace(tokenResp.Scope)
	if tokenResp.Scope == "" {
		if requestedScope := strings.TrimSpace(form.Get("scope")); requestedScope != "" {
			tokenResp.Scope = requestedScope
		}
	}
	tokenResp.RequestedAt = reqStart

	return &tokenResp, nil
}

// ApplyAntigravityGrant timestamps the token from the start of the exchange.
func ApplyAntigravityGrant(metadata map[string]any, grant *AntigravityGrant) {
	metadata["access_token"] = grant.AccessToken
	if grant.RefreshToken != "" {
		metadata["refresh_token"] = grant.RefreshToken
	}
	metadata["expires_in"] = grant.ExpiresIn
	metadata["timestamp"] = grant.RequestedAt.UnixMilli()
	metadata["expired"] = grant.RequestedAt.Add(time.Duration(grant.ExpiresIn) * time.Second).Format(time.RFC3339)
	metadata["type"] = "antigravity"
	metadata["last_refresh"] = grant.RequestedAt.Format(time.RFC3339)
}

// GrantAcquisitionError identifies a failed exchange stage without altering the underlying cause.
type GrantAcquisitionError struct {
	Stage string
	Err   error
}

func (e *GrantAcquisitionError) Error() string { return e.Err.Error() }
func (e *GrantAcquisitionError) Unwrap() error { return e.Err }

const AntigravityAICodeScope = antigravity.AICodeScope

// AntigravityBusinessAICodeScope is the single scope a Business AICode host
// accepts in place of AntigravityAICodeScope.
const AntigravityBusinessAICodeScope = antigravity.BusinessAICodeScope

// AntigravityAICodeTokenScope returns the single scope of the downscoped token
// the AICode route at baseURL accepts. Pass it to
// NewAntigravityAICodeGrantRequestForScope and
// ParseAntigravityAICodeGrantForScope so the exchange asks for, and then
// requires, the same scope.
func AntigravityAICodeTokenScope(baseURL string) string {
	return antigravity.AICodeTokenScope(IsBusinessAICodeBaseURL(baseURL))
}

func antigravityRefreshForm(grant string) url.Values {
	return antigravityRefreshFormForMetadata(grant, nil)
}

func antigravityRefreshFormForMetadata(grant string, metadata map[string]any) url.Values {
	clientID, clientSecret := antigravity.OAuthClientCredentials(metadata)
	form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {grant}, "client_id": {clientID}, "client_secret": {clientSecret}}
	if scope := antigravity.UnifiedRefreshScopeForMetadata(metadata); scope != "" {
		form.Set("scope", scope)
	}
	return form
}

// AntigravityAICodeGrantForm restricts the exchange to the single AICode scope.
func AntigravityAICodeGrantForm(grant string) url.Values {
	return AntigravityAICodeGrantFormForMetadata(grant, nil)
}

// AntigravityAICodeGrantFormForMetadata restricts the exchange to the single AICode scope
// using the OAuth client credentials matching metadata (Unified vs legacy Consumer).
func AntigravityAICodeGrantFormForMetadata(grant string, metadata map[string]any) url.Values {
	form := antigravityRefreshFormForMetadata(grant, metadata)
	form.Set("scope", antigravity.AICodeScope)
	return form
}

// NewAntigravityAICodeGrantRequest creates the restricted OAuth exchange. Hosts
// retain their own token cache, timeouts, transport and redirect policy.
func NewAntigravityAICodeGrantRequest(ctx context.Context, endpoint, grant, userAgent string) (*http.Request, error) {
	return NewAntigravityAICodeGrantRequestForMetadata(ctx, endpoint, grant, userAgent, nil)
}

// NewAntigravityAICodeGrantRequestForMetadata creates the restricted OAuth exchange
// using the OAuth client credentials matching metadata.
func NewAntigravityAICodeGrantRequestForMetadata(ctx context.Context, endpoint, grant, userAgent string, metadata map[string]any) (*http.Request, error) {
	return NewAntigravityAICodeGrantRequestForScope(ctx, endpoint, grant, userAgent, metadata, antigravity.AICodeScope)
}

// NewAntigravityAICodeGrantRequestForScope creates the restricted OAuth exchange
// for the scope the target AICode route requires, using the OAuth client
// credentials matching metadata: Business AICode rejects the AICode-only token
// the consumer hosts accept.
func NewAntigravityAICodeGrantRequestForScope(ctx context.Context, endpoint, grant, userAgent string, metadata map[string]any, scope string) (*http.Request, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(grant) == "" {
		return nil, fmt.Errorf("antigravity: missing refresh grant")
	}
	form := AntigravityAICodeGrantFormForMetadata(grant, metadata)
	if scope = strings.TrimSpace(scope); scope != "" {
		form.Set("scope", scope)
	}
	req, errReq := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if errReq != nil {
		return nil, errReq
	}
	if userAgent = strings.TrimSpace(userAgent); userAgent == "" {
		userAgent = AntigravityUserAgent()
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("User-Agent", userAgent)
	return req, nil
}

const AntigravityAICodeGrantMaxBytes = antigravity.AICodeTokenMaxResponseBytes
const AntigravityAICodeGrantMaxSeconds = antigravity.AICodeTokenMaxTTLSeconds

var ErrAntigravityAICodeScope = antigravity.ErrUnusableAICodeTokenGrant

// ErrAntigravityAICodeTokenInvalid indicates that the exchange returned no
// usable access token or lifetime.
var ErrAntigravityAICodeTokenInvalid = antigravity.ErrInvalidAICodeToken

// ParseAntigravityAICodeGrant validates the exact scope, token and bounded expiry.
func ParseAntigravityAICodeGrant(body []byte, requestedAt time.Time) (string, time.Time, error) {
	return ParseAntigravityAICodeGrantForScope(body, requestedAt, antigravity.AICodeScope)
}

// ParseAntigravityAICodeGrantForScope validates the response to an exchange
// made with NewAntigravityAICodeGrantRequestForScope: the grant must carry
// exactly scope, or ErrAntigravityAICodeScope is returned. An empty scope is the
// consumer AICode scope, as it is for the request.
func ParseAntigravityAICodeGrantForScope(body []byte, requestedAt time.Time, scope string) (string, time.Time, error) {
	if scope = strings.TrimSpace(scope); scope == "" {
		scope = antigravity.AICodeScope
	}
	token, seconds, err := antigravity.ParseAICodeTokenGrantForScope(body, scope)
	if err != nil {
		return "", time.Time{}, err
	}
	return token, antigravity.AICodeTokenExpiresAt(requestedAt, seconds), nil
}

// AntigravityOAuthClient isolates an OAuth exchange from shared idle pools.
// Preserve custom transports and the caller's proxy, cookies and timeout.
func AntigravityOAuthClient(client *http.Client) (*http.Client, func()) {
	var isolated http.Client
	if client != nil {
		isolated = *client
	}
	rt := isolated.Transport
	if rt == nil {
		rt = http.DefaultTransport
	}
	base, ok := rt.(*http.Transport)
	if !ok && rt != nil {
		return &isolated, func() {}
	}
	owned := &http.Transport{}
	if base != nil {
		owned = base.Clone()
	}
	configureAntigravityHTTP11Transport(owned)
	var protocols http.Protocols
	protocols.SetHTTP1(true)
	owned.Protocols = &protocols
	owned.MaxIdleConnsPerHost = -1
	isolated.Transport = owned
	return &isolated, owned.CloseIdleConnections
}
