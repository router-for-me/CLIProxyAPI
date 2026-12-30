package claude

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/codex"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// claudeRefreshAdoptRounds bounds how many expired receipts a caller follows before giving up. Each round either returns a usable token or claims the next unused grant, so more than a few rounds means the chain is not advancing.
const claudeRefreshAdoptRounds = 3

// claudeProcessJournal coordinates refreshes inside one process when neither the context nor the ClaudeAuth carries a shared journal.
var claudeProcessJournal = codex.NewMemoryRefreshJournal()

type oauthHTTPClientContextKey struct{}

// WithOAuthHTTPClient makes Claude OAuth refreshes and profile lookups made with ctx use client instead of the built-in Claude Code TLS client. It exists for embedders and tests that must route the OAuth control plane elsewhere.
func WithOAuthHTTPClient(ctx context.Context, client *http.Client) context.Context {
	return context.WithValue(ctx, oauthHTTPClientContextKey{}, client)
}

func oauthHTTPClientFromContext(ctx context.Context) *http.Client {
	client, _ := ctx.Value(oauthHTTPClientContextKey{}).(*http.Client)
	return client
}

// SetRefreshJournal sets the journal used when the context carries none.
func (o *ClaudeAuth) SetRefreshJournal(journal codex.RefreshJournal) { o.refreshJournal = journal }

func (o *ClaudeAuth) journal(ctx context.Context) codex.RefreshJournal {
	if journal := codex.RefreshJournalFromContext(ctx); journal != nil {
		return journal
	}
	if o.refreshJournal != nil {
		return o.refreshJournal
	}
	return claudeProcessJournal
}

// claudeJournalIdentity names the journal a refresh coordinates through, so the in-process single flight never hands one journal's result to a caller that must coordinate through another.
func claudeJournalIdentity(journal codex.RefreshJournal) string {
	if file, ok := journal.(*codex.FileRefreshJournal); ok {
		return "file:" + file.Dir
	}
	return fmt.Sprintf("%T:%p", journal, journal)
}

// claudeGrantKey identifies one Claude refresh grant in the shared journal. The access token is part of the key because Anthropic may omit refresh_token from a response, which keeps the refresh token unchanged; the new access token still gives the next exchange its own key. The "claude" domain keeps the keys apart from Codex keys in the same journal.
func claudeGrantKey(refreshToken, accessToken string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte("claude\x00"+ClientID+"\x00"+refreshToken+"\x00"+accessToken)))
}

func claudeReceiptNextKey(value ojson.Result) string {
	return claudeGrantKey(value.Get("refresh_token").String(), value.Get("access_token").String())
}

func decodeClaudeRefreshReceipt(value ojson.Result) (*ClaudeTokenData, error) {
	if !value.IsObject() {
		return nil, fmt.Errorf("claude refresh receipt value is not an object")
	}
	var tokenData ClaudeTokenData
	if errUnmarshal := json.Unmarshal([]byte(value.Raw), &tokenData); errUnmarshal != nil {
		return nil, errUnmarshal
	}
	if tokenData.AccessToken == "" || tokenData.RefreshToken == "" || tokenData.Expire == "" {
		return nil, fmt.Errorf("claude refresh receipt is incomplete")
	}
	return &tokenData, nil
}

// claudeRefreshRejectionCode keeps only the status and an allowlisted OAuth error code, so receipts never carry response body text.
func claudeRefreshRejectionCode(err error) string {
	var httpErr *refreshHTTPError
	if !errors.As(err, &httpErr) {
		return "refresh_failed"
	}
	code := fmt.Sprintf("status %d", httpErr.status)
	if httpErr.status == http.StatusBadRequest && cliproxyauth.IsClaudeAccountOnHoldOAuthBody(httpErr.message) {
		return code + " " + cliproxyauth.ClaudeAccountOnHoldErrorCode
	}
	lower := strings.ToLower(httpErr.message)
	switch {
	case strings.Contains(lower, "refresh token expired") || strings.Contains(lower, "refresh_token_expired"):
		return code + " refresh_token_expired"
	case strings.Contains(lower, "invalid_grant"):
		return code + " invalid_grant"
	case strings.Contains(lower, "invalid_client"):
		return code + " invalid_client"
	case strings.Contains(lower, "token_revoked"):
		return code + " token_revoked"
	}
	return code
}

func claudeTokenUnexpired(expire string, now time.Time) bool {
	expiresAt, errParse := time.Parse(time.RFC3339, expire)
	return errParse == nil && expiresAt.After(now)
}

// refreshThroughJournal claims the grant identified by the refresh and access tokens, runs the exchange only when this caller owns the claim, and otherwise adopts the saved receipt. A receipt whose access token has already expired still names an unused refresh grant, so the caller claims that grant next.
func (o *ClaudeAuth) refreshThroughJournal(ctx context.Context, journal codex.RefreshJournal, refreshToken, accessToken string) (*ClaudeTokenData, error) {
	for round := 0; round < claudeRefreshAdoptRounds; round++ {
		if blockedUntil := claudeRefreshBlockedUntil(refreshToken); blockedUntil.After(time.Now()) {
			return nil, &refreshHTTPError{
				status:  http.StatusTooManyRequests,
				message: fmt.Sprintf("refresh temporarily blocked until %s", blockedUntil.Format(time.RFC3339)),
			}
		}
		grantRefreshToken := refreshToken
		tokenData, errRefresh := codex.JournalRefresh(ctx, journal, codex.RefreshGrant[*ClaudeTokenData]{
			Key:     claudeGrantKey(refreshToken, accessToken),
			NextKey: claudeReceiptNextKey,
			Run: func() (*ClaudeTokenData, error) {
				return o.exchangeRefreshToken(ctx, grantRefreshToken)
			},
			Decode:        decodeClaudeRefreshReceipt,
			Reject:        claudeRefreshRejectionCode,
			AcceptExpired: true,
		})
		if errRefresh != nil {
			if errRefresh.Error() == "token refresh rejected: status 400 "+cliproxyauth.ClaudeAccountOnHoldErrorCode {
				return nil, &refreshHTTPError{
					status:    http.StatusBadRequest,
					errorCode: cliproxyauth.ClaudeAccountOnHoldErrorCode,
					message:   cliproxyauth.ClaudeAccountOnHoldErrorCode,
				}
			}
			return nil, errRefresh
		}
		if claudeTokenUnexpired(tokenData.Expire, time.Now()) {
			return tokenData, nil
		}
		refreshToken, accessToken = tokenData.RefreshToken, tokenData.AccessToken
	}
	return nil, &codex.RefreshOutcomeUnknownError{Stage: "receipt-adopt-limit"}
}

// exchangeRefreshToken sends one refresh grant to the token endpoint. Errors are classified for the journal: a pre-send error releases the claim, an unknown outcome keeps it, and any other error is recorded as a rejection.
func (o *ClaudeAuth) exchangeRefreshToken(ctx context.Context, refreshToken string) (*ClaudeTokenData, error) {
	if blockedUntil := claudeRefreshBlockedUntil(refreshToken); blockedUntil.After(time.Now()) {
		return nil, &codex.RefreshPreSendError{
			Stage: "response-429",
			Cause: &refreshHTTPError{
				status:  http.StatusTooManyRequests,
				message: fmt.Sprintf("refresh temporarily blocked until %s", blockedUntil.Format(time.RFC3339)),
			},
		}
	}
	reqBody := map[string]interface{}{
		"client_id":     ClientID,
		"grant_type":    "refresh_token",
		"refresh_token": refreshToken,
		"scope":         ClaudeOAuthScope,
	}
	jsonBody, errMarshal := json.Marshal(reqBody)
	if errMarshal != nil {
		return nil, &codex.RefreshPreSendError{Stage: "request-create", Cause: errMarshal}
	}
	req, errRequest := http.NewRequestWithContext(ctx, http.MethodPost, RefreshTokenURL, strings.NewReader(string(jsonBody)))
	if errRequest != nil {
		return nil, &codex.RefreshPreSendError{Stage: "request-create", Cause: errRequest}
	}
	applyClaudeOAuthAxiosHeaders(req)
	// net/http may silently resend a request with a GetBody after a broken connection; a single-use grant must reach the endpoint at most once.
	req.GetBody = nil

	resp, errDo := codex.DoRefreshRequest(o.httpClient, req)
	if errDo != nil {
		var dialErr *claudeDialError
		if errors.As(errDo, &dialErr) && !codex.IsRefreshPreSendError(errDo) {
			return nil, &codex.RefreshPreSendError{Stage: "connect", Cause: dialErr}
		}
		return nil, errDo
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	body, errRead := readClaudeOAuthResponseBody(resp)
	if resp.StatusCode == http.StatusTooManyRequests {
		// A rate-limited exchange did not consume the grant; Claude Code itself sends the same token again after Retry-After.
		setClaudeRefreshBlockedUntil(refreshToken, time.Now().Add(parseClaudeRetryAfter(resp)))
		message := string(body)
		if errRead != nil {
			message = errRead.Error()
		}
		return nil, &codex.RefreshPreSendError{Stage: "response-429", Cause: &refreshHTTPError{status: resp.StatusCode, message: message}}
	}
	if errRead != nil {
		return nil, &codex.RefreshOutcomeUnknownError{Stage: "response-read", Cause: errRead}
	}
	switch {
	case resp.StatusCode >= http.StatusMultipleChoices && resp.StatusCode < http.StatusBadRequest:
		return nil, &codex.RefreshOutcomeUnknownError{Stage: "redirect"}
	case resp.StatusCode >= http.StatusInternalServerError:
		// The cause carries the status alone: the outcome is ambiguous, so no response body is kept.
		return nil, &codex.RefreshOutcomeUnknownError{Stage: fmt.Sprintf("response-%d", resp.StatusCode), Cause: &refreshHTTPError{status: resp.StatusCode}}
	case resp.StatusCode != http.StatusOK:
		return nil, &refreshHTTPError{status: resp.StatusCode, message: string(body)}
	}

	var tokenResp tokenResponse
	if errUnmarshal := json.Unmarshal(body, &tokenResp); errUnmarshal != nil {
		return nil, &codex.RefreshOutcomeUnknownError{Stage: "response-decode", Cause: errUnmarshal}
	}
	if strings.TrimSpace(tokenResp.AccessToken) == "" || tokenResp.ExpiresIn <= 0 {
		return nil, &codex.RefreshOutcomeUnknownError{Stage: "response-decode"}
	}
	if strings.TrimSpace(tokenResp.RefreshToken) == "" {
		tokenResp.RefreshToken = refreshToken
	}
	// The identity and plan fields of the token response travel in the receipt, so an instance adopting it starts from the same values when its own profile lookup fails.
	return &ClaudeTokenData{
		AccessToken:      tokenResp.AccessToken,
		RefreshToken:     tokenResp.RefreshToken,
		Email:            tokenResp.Account.EmailAddress,
		AccountUUID:      tokenResp.Account.UUID,
		OrganizationUUID: tokenResp.Organization.UUID,
		OrganizationName: tokenResp.Organization.Name,
		OrganizationType: strings.TrimSpace(tokenResp.Organization.OrganizationType),
		RateLimitTier:    strings.TrimSpace(tokenResp.Organization.RateLimitTier),
		Expire:           time.Now().Add(time.Duration(tokenResp.ExpiresIn) * time.Second).Format(time.RFC3339),
	}, nil
}
