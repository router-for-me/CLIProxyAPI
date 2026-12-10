// Package kiro reads, refreshes and lists models for Kiro (AWS Kiro IDE/CLI)
// subscription credentials.
package kiro

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/MoeForge/moego/json"
	log "github.com/sirupsen/logrus"
)

// AuthMethod identifies how a Kiro token was issued and therefore how it refreshes.
type AuthMethod string

const (
	// AuthMethodSocial covers Google/GitHub sign-in through the Kiro auth service.
	AuthMethodSocial AuthMethod = "social"
	// AuthMethodIdC covers AWS IAM Identity Center and Builder ID (SSO OIDC).
	AuthMethodIdC AuthMethod = "IdC"
)

const (
	// DefaultRegion is used when neither the profile ARN nor the token names a region.
	DefaultRegion = "us-east-1"
	// ClientVersion is the Kiro IDE version reported in the User-Agent.
	ClientVersion = "1.0.231"

	socialRefreshURL = "https://prod.us-east-1.auth.desktop.kiro.dev/refreshToken"
	tokenFileName    = "kiro-auth-token.json"
)

// Token is the credential record stored in a "kiro" auth file.
type Token struct {
	AccessToken  string
	RefreshToken string
	ExpiresAt    time.Time
	AuthMethod   AuthMethod
	// Provider is the Kiro identity provider label (e.g. Google, Github, BuilderId, Enterprise, Internal).
	Provider   string
	ProfileArn string
	// Region is the SSO OIDC region used for IdC refresh.
	Region       string
	ClientID     string
	ClientSecret string
}

// Metadata keys persisted in the auth file.
const (
	MetaType         = "type"
	MetaAccessToken  = "access_token"
	MetaRefreshToken = "refresh_token"
	MetaExpired      = "expired"
	MetaAuthMethod   = "auth_method"
	MetaProvider     = "identity_provider"
	MetaProfileArn   = "profile_arn"
	MetaRegion       = "region"
	MetaClientID     = "client_id"
	MetaClientSecret = "client_secret"
	MetaModels       = "models"
	MetaLastRefresh  = "last_refresh"
)

// ApplyTo writes the token fields into auth metadata, keeping unrelated keys.
func (t Token) ApplyTo(meta map[string]any) {
	meta[MetaType] = "kiro"
	meta[MetaAccessToken] = t.AccessToken
	meta[MetaRefreshToken] = t.RefreshToken
	meta[MetaExpired] = t.ExpiresAt.UTC().Format(time.RFC3339)
	meta[MetaAuthMethod] = string(t.AuthMethod)
	setOrDelete(meta, MetaProvider, t.Provider)
	setOrDelete(meta, MetaProfileArn, t.ProfileArn)
	setOrDelete(meta, MetaRegion, t.Region)
	setOrDelete(meta, MetaClientID, t.ClientID)
	setOrDelete(meta, MetaClientSecret, t.ClientSecret)
}

func setOrDelete(meta map[string]any, key, value string) {
	if value == "" {
		delete(meta, key)
		return
	}
	meta[key] = value
}

// TokenFromMetadata parses the token fields of a "kiro" auth file.
func TokenFromMetadata(meta map[string]any) (Token, error) {
	str := func(key string) string {
		v, _ := meta[key].(string)
		return strings.TrimSpace(v)
	}
	t := Token{
		AccessToken:  str(MetaAccessToken),
		RefreshToken: str(MetaRefreshToken),
		AuthMethod:   normalizeAuthMethod(str(MetaAuthMethod)),
		Provider:     str(MetaProvider),
		ProfileArn:   str(MetaProfileArn),
		Region:       str(MetaRegion),
		ClientID:     str(MetaClientID),
		ClientSecret: str(MetaClientSecret),
	}
	if raw := str(MetaExpired); raw != "" {
		ts, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			return Token{}, fmt.Errorf("kiro: invalid expired timestamp %q: %w", raw, err)
		}
		t.ExpiresAt = ts
	}
	if t.AccessToken == "" && t.RefreshToken == "" {
		return Token{}, fmt.Errorf("kiro: auth has neither access_token nor refresh_token")
	}
	return t, nil
}

func normalizeAuthMethod(raw string) AuthMethod {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "social":
		return AuthMethodSocial
	case "idc":
		return AuthMethodIdC
	default:
		return AuthMethod(strings.TrimSpace(raw))
	}
}

// RuntimeRegion returns the region of the Kiro runtime service for this token.
// The profile ARN (arn:aws:codewhisperer:<region>:...) wins over the default.
// A region that fails ValidRegion falls back to the default, so a crafted
// credential file cannot point requests at a host outside AWS or Kiro.
func (t Token) RuntimeRegion() string {
	if parts := strings.Split(t.ProfileArn, ":"); len(parts) >= 4 && ValidRegion(parts[3]) {
		return parts[3]
	}
	return DefaultRegion
}

// ValidRegion reports whether s looks like an AWS region name such as
// "us-east-1" or "us-gov-west-1": lowercase letter groups, then a number.
// It gates every region that is interpolated into a hostname.
func ValidRegion(s string) bool {
	parts := strings.Split(s, "-")
	if len(parts) < 3 {
		return false
	}
	for i, part := range parts {
		if part == "" {
			return false
		}
		last := i == len(parts)-1
		for _, r := range part {
			if last && (r < '0' || r > '9') || !last && (r < 'a' || r > 'z') {
				return false
			}
		}
	}
	return true
}

// TokenType returns the TokenType header Kiro expects for this auth method, or "" for none.
func (t Token) TokenType() string {
	switch strings.ToLower(string(t.AuthMethod)) {
	case "idc":
		return "SSO_OIDC"
	case "external_idp":
		return "EXTERNAL_IDP"
	case "machine_token":
		return "KIRO_MACHINE_TOKEN"
	case "api_key":
		return "API_KEY"
	default:
		return ""
	}
}

// UserAgent returns the Kiro IDE User-Agent string for this token.
func (t Token) UserAgent() string {
	return fmt.Sprintf("kiro-ide/%s md/machineId-%s", ClientVersion, machineID(t))
}

// machineID derives a stable, non-identifying id so requests from one
// credential look like one installation.
func machineID(t Token) string {
	seed := t.ProfileArn
	if seed == "" {
		seed = t.RefreshToken
	}
	sum := sha256.Sum256([]byte("cliproxy-kiro:" + seed))
	return hex.EncodeToString(sum[:])
}

// ApplyRequestHeaders sets the identity headers shared by runtime and control-plane calls.
func (t Token) ApplyRequestHeaders(h http.Header) {
	h.Set("Authorization", "Bearer "+t.AccessToken)
	h.Set("User-Agent", t.UserAgent())
	h.Set("x-amzn-codewhisperer-optout", "true")
	if tokenType := t.TokenType(); tokenType != "" {
		h.Set("TokenType", tokenType)
	}
	if t.Provider == "Internal" {
		h.Set("redirect-for-internal", "true")
	}
}

// LocalPaths locates the files the Kiro IDE writes after sign-in.
type LocalPaths struct {
	// TokenFile is kiro-auth-token.json. Its directory also holds IdC client registrations.
	TokenFile string
	// ProfileFiles are candidate profile.json locations, checked in order.
	ProfileFiles []string
}

// DefaultLocalPaths returns the standard Kiro cache locations for the current user.
func DefaultLocalPaths() (LocalPaths, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return LocalPaths{}, fmt.Errorf("kiro: resolve home directory: %w", err)
	}
	profileSuffix := filepath.Join("Kiro", "User", "globalStorage", "kiro.kiroagent", "profile.json")
	return LocalPaths{
		TokenFile: filepath.Join(home, ".aws", "sso", "cache", tokenFileName),
		ProfileFiles: []string{
			filepath.Join(home, "Library", "Application Support", profileSuffix),
			filepath.Join(home, ".config", profileSuffix),
			filepath.Join(home, "AppData", "Roaming", profileSuffix),
		},
	}, nil
}

type localTokenFile struct {
	AccessToken  string `json:"accessToken"`
	RefreshToken string `json:"refreshToken"`
	ExpiresAt    string `json:"expiresAt"`
	AuthMethod   string `json:"authMethod"`
	Provider     string `json:"provider"`
	ProfileArn   string `json:"profileArn"`
	Region       string `json:"region"`
	ClientIDHash string `json:"clientIdHash"`
}

type localClientRegistration struct {
	ClientID     string `json:"clientId"`
	ClientSecret string `json:"clientSecret"`
}

type localProfile struct {
	Arn string `json:"arn"`
}

// LoadLocal reads the Kiro IDE token cache and resolves the IdC client
// registration and profile ARN so the result refreshes without the cache.
func LoadLocal(paths LocalPaths) (Token, error) {
	raw, err := os.ReadFile(paths.TokenFile)
	if err != nil {
		return Token{}, fmt.Errorf("kiro: read token file (sign in to Kiro first): %w", err)
	}
	var file localTokenFile
	if err = json.Unmarshal(raw, &file); err != nil {
		return Token{}, fmt.Errorf("kiro: parse token file %s: %w", paths.TokenFile, err)
	}
	if strings.TrimSpace(file.AccessToken) == "" && strings.TrimSpace(file.RefreshToken) == "" {
		return Token{}, fmt.Errorf("kiro: token file %s has no accessToken or refreshToken", paths.TokenFile)
	}
	t := Token{
		AccessToken:  strings.TrimSpace(file.AccessToken),
		RefreshToken: strings.TrimSpace(file.RefreshToken),
		AuthMethod:   normalizeAuthMethod(file.AuthMethod),
		Provider:     strings.TrimSpace(file.Provider),
		ProfileArn:   strings.TrimSpace(file.ProfileArn),
		Region:       strings.TrimSpace(file.Region),
	}
	if file.ExpiresAt != "" {
		if t.ExpiresAt, err = time.Parse(time.RFC3339, file.ExpiresAt); err != nil {
			return Token{}, fmt.Errorf("kiro: parse expiresAt %q: %w", file.ExpiresAt, err)
		}
	}
	if t.AuthMethod == AuthMethodIdC {
		hash := filepath.Base(strings.TrimSpace(file.ClientIDHash))
		if hash == "" || hash == "." {
			return Token{}, fmt.Errorf("kiro: IdC token file has no clientIdHash")
		}
		regPath := filepath.Join(filepath.Dir(paths.TokenFile), hash+".json")
		regRaw, errReg := os.ReadFile(regPath)
		if errReg != nil {
			return Token{}, fmt.Errorf("kiro: read IdC client registration: %w", errReg)
		}
		var reg localClientRegistration
		if errReg = json.Unmarshal(regRaw, &reg); errReg != nil {
			return Token{}, fmt.Errorf("kiro: parse IdC client registration %s: %w", regPath, errReg)
		}
		if reg.ClientID == "" || reg.ClientSecret == "" {
			return Token{}, fmt.Errorf("kiro: IdC client registration %s lacks clientId/clientSecret", regPath)
		}
		t.ClientID, t.ClientSecret = reg.ClientID, reg.ClientSecret
	}
	if t.ProfileArn == "" {
		t.ProfileArn = readProfileArn(paths.ProfileFiles)
	}
	return t, nil
}

func readProfileArn(candidates []string) string {
	for _, path := range candidates {
		raw, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var profile localProfile
		if err = json.Unmarshal(raw, &profile); err != nil {
			log.Debugf("kiro: skip unreadable profile %s: %v", path, err)
			continue
		}
		if arn := strings.TrimSpace(profile.Arn); arn != "" {
			return arn
		}
	}
	return ""
}

type refreshResponse struct {
	AccessToken  string `json:"accessToken"`
	RefreshToken string `json:"refreshToken"`
	ExpiresIn    int64  `json:"expiresIn"`
	ProfileArn   string `json:"profileArn"`
}

// RefreshError is a refresh rejection from the Kiro or SSO OIDC endpoint.
type RefreshError struct {
	StatusCode int
	Body       string
}

func (e *RefreshError) Error() string {
	return fmt.Sprintf("kiro: token refresh failed (%d): %s", e.StatusCode, e.Body)
}

// Refresh exchanges the refresh token for a new access token.
// Social tokens refresh at the Kiro auth service, IdC tokens at SSO OIDC.
func Refresh(ctx context.Context, client *http.Client, t Token) (Token, error) {
	if t.RefreshToken == "" {
		return Token{}, fmt.Errorf("kiro: token has no refresh_token; run --kiro-login again")
	}
	var endpoint string
	var body map[string]string
	switch t.AuthMethod {
	case AuthMethodSocial:
		endpoint = socialRefreshURL
		body = map[string]string{"refreshToken": t.RefreshToken}
	case AuthMethodIdC:
		if t.ClientID == "" || t.ClientSecret == "" {
			return Token{}, fmt.Errorf("kiro: IdC token lacks client_id/client_secret; run --kiro-login again")
		}
		region := t.Region
		if region == "" {
			region = DefaultRegion
		}
		if !ValidRegion(region) {
			return Token{}, fmt.Errorf("kiro: invalid SSO region %q", region)
		}
		endpoint = "https://oidc." + region + ".amazonaws.com/token"
		body = map[string]string{
			"clientId":     t.ClientID,
			"clientSecret": t.ClientSecret,
			"grantType":    "refresh_token",
			"refreshToken": t.RefreshToken,
		}
	default:
		return Token{}, fmt.Errorf("kiro: unknown auth method %q, cannot refresh", t.AuthMethod)
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return Token{}, fmt.Errorf("kiro: encode refresh request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return Token{}, fmt.Errorf("kiro: build refresh request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return Token{}, fmt.Errorf("kiro: refresh request: %w", err)
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.Errorf("kiro: close refresh response body: %v", errClose)
		}
	}()
	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return Token{}, fmt.Errorf("kiro: read refresh response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return Token{}, &RefreshError{StatusCode: resp.StatusCode, Body: strings.TrimSpace(string(respBody))}
	}
	var parsed refreshResponse
	if err = json.Unmarshal(respBody, &parsed); err != nil {
		return Token{}, fmt.Errorf("kiro: parse refresh response: %w", err)
	}
	if parsed.AccessToken == "" {
		return Token{}, fmt.Errorf("kiro: refresh response has no accessToken")
	}
	expiresIn := parsed.ExpiresIn
	if expiresIn <= 0 {
		expiresIn = 3600
	}
	out := t
	out.AccessToken = parsed.AccessToken
	out.ExpiresAt = time.Now().Add(time.Duration(expiresIn) * time.Second).UTC().Truncate(time.Second)
	if parsed.RefreshToken != "" {
		out.RefreshToken = parsed.RefreshToken
	}
	if parsed.ProfileArn != "" {
		out.ProfileArn = parsed.ProfileArn
	}
	return out, nil
}

// Model is one entry of the Kiro ListAvailableModels catalog.
type Model struct {
	ID          string `json:"modelId"`
	Name        string `json:"modelName,omitempty"`
	Description string `json:"description,omitempty"`
}

type listModelsResponse struct {
	Models    []Model `json:"models"`
	NextToken string  `json:"nextToken"`
}

// ListModels fetches the models this credential may use from the Kiro control plane.
func ListModels(ctx context.Context, client *http.Client, t Token) ([]Model, error) {
	base := "https://management." + t.RuntimeRegion() + ".kiro.dev/List-Available-Models/"
	params := url.Values{"origin": {"AI_EDITOR"}}
	if t.ProfileArn != "" {
		params.Set("profileArn", t.ProfileArn)
	}
	var models []Model
	for page := 0; page < 10; page++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"?"+params.Encode(), nil)
		if err != nil {
			return nil, fmt.Errorf("kiro: build list models request: %w", err)
		}
		t.ApplyRequestHeaders(req.Header)
		req.Header.Set("Content-Type", "application/x-amz-json-1.0")
		req.Header.Set("x-amz-target", "KiroControlPlaneBearerService.ListAvailableModels")
		resp, err := client.Do(req)
		if err != nil {
			return nil, fmt.Errorf("kiro: list models request: %w", err)
		}
		body, errRead := io.ReadAll(resp.Body)
		if errClose := resp.Body.Close(); errClose != nil {
			log.Errorf("kiro: close list models response body: %v", errClose)
		}
		if errRead != nil {
			return nil, fmt.Errorf("kiro: read list models response: %w", errRead)
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, fmt.Errorf("kiro: list models failed (%d): %s", resp.StatusCode, strings.TrimSpace(string(body)))
		}
		var parsed listModelsResponse
		if err = json.Unmarshal(body, &parsed); err != nil {
			return nil, fmt.Errorf("kiro: parse list models response: %w", err)
		}
		for _, m := range parsed.Models {
			if strings.TrimSpace(m.ID) != "" {
				models = append(models, m)
			}
		}
		if parsed.NextToken == "" {
			break
		}
		params.Set("nextToken", parsed.NextToken)
	}
	return models, nil
}
