// Package codemodepolicy verifies policy and feature availability with Anthropic
// for a server-owned Claude OAuth credential. It does not authorize inference.
package codemodepolicy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"github.com/MoeForge/moego/json"
	"io"
	"mime"
	"net"
	"net/http"
	"strings"
	"time"
)

const (
	origin         = "https://api.anthropic.com"
	profilePath    = "/api/oauth/profile"
	policyPath     = "/api/claude_code/policy_limits"
	requestTimeout = 8 * time.Second
	proofTTL       = time.Minute
	expirySkew     = 30 * time.Second
	maxPolicyBody  = 256 << 10
	maxEvalBody    = 4 << 20
)

// Credential is the same server-owned OAuth credential used for the upstream.
type Credential struct {
	AccessToken  string
	Account      string
	Organization string
	ExpiresAt    time.Time
}

// Proof contains the validated native policy and the lifetime of this observation.
// A successful Verify implies that Anthropic's eval response explicitly enabled Code Mode.
type Proof struct {
	Policy    json.RawMessage
	ExpiresAt time.Time
}

// Verifier queries Anthropic directly by default. It is safe for concurrent use.
type Verifier struct {
	transport http.RoundTripper
}

// NewVerifier accepts a trusted transport. Nil uses direct HTTPS without an
// environment proxy. The verifier never follows redirects or uses a cookie jar.
func NewVerifier(transport http.RoundTripper) *Verifier {
	return &Verifier{transport: transport}
}

var directTransport = &http.Transport{
	DialContext:            (&net.Dialer{Timeout: requestTimeout, KeepAlive: 30 * time.Second}).DialContext,
	TLSHandshakeTimeout:    requestTimeout,
	ForceAttemptHTTP2:      true,
	MaxResponseHeaderBytes: 64 << 10,
	IdleConnTimeout:        90 * time.Second,
}

// Verify obtains fresh control-plane answers. It does not refresh, cache, or
// persist the credential, or trust any caller-provided feature verdict.
func (v *Verifier) Verify(ctx context.Context, cred Credential) (Proof, error) {
	if err := ctx.Err(); err != nil {
		return Proof{}, err
	}
	started := time.Now()
	expires := cred.ExpiresAt.Add(-expirySkew)
	if !started.Before(expires) || strings.TrimSpace(cred.AccessToken) == "" ||
		strings.TrimSpace(cred.Account) == "" || strings.TrimSpace(cred.Organization) == "" {
		return Proof{}, errors.New("Code Mode requires a current, identified Claude OAuth credential")
	}
	if ttl := started.Add(proofTTL); ttl.Before(expires) {
		expires = ttl
	}
	ctx, cancel := context.WithDeadline(ctx, expires)
	defer cancel()

	transport := v.transport
	if transport == nil {
		transport = directTransport
	}
	client := &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	profile, err := fetch(ctx, client, cred.AccessToken, "OAuth profile", profilePath, nil, maxPolicyBody)
	if err != nil {
		return Proof{}, err
	}
	if !matchesProfile(profile, cred) {
		return Proof{}, errors.New("Code Mode OAuth profile did not match the upstream identity")
	}
	policyBody, err := fetch(ctx, client, cred.AccessToken, "organization policy", policyPath, nil, maxPolicyBody)
	if err != nil {
		return Proof{}, err
	}
	policy, err := validatePolicy(policyBody)
	if err != nil {
		return Proof{}, err
	}

	payload, err := evalPayload(cred)
	if err != nil {
		return Proof{}, err
	}
	features, err := fetch(ctx, client, cred.AccessToken, "feature evaluation", evalPath, payload, maxEvalBody)
	if err != nil {
		return Proof{}, err
	}
	if !explicitlyEnabled(features) {
		return Proof{}, errors.New("Code Mode was not explicitly enabled by the upstream feature evaluation")
	}
	if err := ctx.Err(); err != nil {
		return Proof{}, err
	}
	if !time.Now().Before(expires) {
		return Proof{}, context.DeadlineExceeded
	}
	return Proof{Policy: policy, ExpiresAt: expires}, nil
}

func fetch(ctx context.Context, client *http.Client, token, step, path string, payload []byte, limit int64) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	method := http.MethodGet
	var body io.Reader
	if payload != nil {
		method, body = http.MethodPost, bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, origin+path, body)
	if err != nil {
		return nil, fmt.Errorf("Code Mode %s: request could not be built", step)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("anthropic-beta", "oauth-2025-04-20")
	if method == http.MethodGet {
		req.Header.Set("Cache-Control", "no-cache")
	} else {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := client.Do(req)
	if err != nil {
		// Transport errors can include request or response data. Do not wrap them.
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("Code Mode %s: request failed", step)
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 || (method == http.MethodGet && res.StatusCode != 200) {
		return nil, fmt.Errorf("Code Mode %s: unexpected HTTP status", step)
	}
	mediaType, _, err := mime.ParseMediaType(res.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		return nil, fmt.Errorf("Code Mode %s: expected a JSON response", step)
	}
	if method == http.MethodGet && strings.TrimSpace(res.Header.Get("request-id")) == "" &&
		strings.TrimSpace(res.Header.Get("x-request-id")) == "" {
		return nil, fmt.Errorf("Code Mode %s: missing upstream request ID", step)
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err != nil || int64(len(data)) > limit {
		return nil, fmt.Errorf("Code Mode %s: response unreadable or too large", step)
	}
	if !strictJSON(data) {
		return nil, fmt.Errorf("Code Mode %s: invalid or ambiguous JSON", step)
	}
	return data, nil
}
