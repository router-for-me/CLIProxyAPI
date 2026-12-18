// Package agentconfig builds shared AgentConfig Bundle deep links and .acfg
// envelopes (Draft v1.x, https://github.com/vibeunion/agentconfig).
//
// The exported bundle is intentionally credential-free (`trust: "shared"`):
// it carries the gateway endpoint and concrete model IDs, while the caller's
// API key stays out of the URL and must be supplied by the importer.
package agentconfig

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/json"
	"net/url"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	Schema             = "agentconfig-bundle"
	Version            = 1
	LinkPrefix         = "agentconfig://import?v=1&bundle="
	MaxBundleBytes     = 1_000_000
	MaxLinkBundleChars = 20_000
	MaxModelIDChars    = 256
	MaxLabelChars      = 80
	PBKDF2Iterations   = 100000
)

var (
	ErrMissingBaseURL  = errors.New("agentconfig: gateway base URL is missing")
	ErrMissingPassword = errors.New("agentconfig: a password is required to export credentials")
	ErrTooLarge        = errors.New("agentconfig: bundle is too large for an agentconfig deep link")
)

// Options describes one exported gateway configuration.
type Options struct {
	// Provider is the provider identifier used by pub.models, endpoints and providerHints.
	Provider string
	// Source is written to the envelope src field (defaults to Provider).
	Source string
	// Label is the human-readable bundle name.
	Label string
	// BaseURL is the gateway root, management URL or OpenAI-compatible /v1 URL.
	BaseURL string
	// Models are model IDs offered to the importer. Patterns are dropped.
	Models []string
	// APIKey is exported as an encrypted self bundle when non-empty; Password is required.
	APIKey string
	// Password encrypts the secret section when APIKey is present.
	Password string
	// Now overrides the envelope creation timestamp; zero uses the current time.
	Now time.Time
}

// Result is a built AgentConfig bundle and its deep link.
type Result struct {
	Link     string
	Bundle   []byte
	Endpoint string
	Label    string
	Models   []string
}

type modelEntry struct {
	Provider string `json:"provider"`
	ID       string `json:"id"`
}

type providerHint struct {
	Provider string `json:"provider"`
	BaseURL  string `json:"baseUrl"`
}

type secretSection struct {
	Endpoints     map[string]string `json:"endpoints"`
	CustomPrompts map[string]string `json:"customPrompts"`
	ProviderHints []providerHint    `json:"providerHints"`
	Secrets       map[string]any    `json:"secrets"`
}

type payload struct {
	Alg        string `json:"alg"`
	Iterations int    `json:"iterations,omitempty"`
	Salt       string `json:"salt,omitempty"`
	IV         string `json:"iv,omitempty"`
	CT         string `json:"ct"`
}

type publicSection struct {
	Models []modelEntry `json:"models,omitempty"`
}

type envelope struct {
	Schema       string        `json:"schema"`
	V            int           `json:"v"`
	Created      int64         `json:"created"`
	Label        string        `json:"label,omitempty"`
	Src          string        `json:"src,omitempty"`
	Trust        string        `json:"trust"`
	Capabilities []string      `json:"capabilities"`
	Payload      payload       `json:"payload"`
	Pub          publicSection `json:"pub"`
}

// Build validates the options and returns the compact envelope and deep link.
func Build(opts Options) (Result, error) {
	provider := strings.TrimSpace(opts.Provider)
	if provider == "" {
		provider = "relay"
	}
	source := strings.TrimSpace(opts.Source)
	if source == "" {
		source = provider
	}
	source = truncateRunes(source, 32)

	endpoint, err := GatewayEndpoint(opts.BaseURL)
	if err != nil {
		return Result{}, err
	}

	models := CollectModelIDs(opts.Models)
	label := truncateRunes(strings.TrimSpace(opts.Label), MaxLabelChars)

	secret := secretSection{
		Endpoints:     map[string]string{provider: endpoint},
		CustomPrompts: map[string]string{},
		ProviderHints: []providerHint{{Provider: provider, BaseURL: endpoint}},
		Secrets:       map[string]any{},
	}
	trust := "shared"
	apiKey := strings.TrimSpace(opts.APIKey)
	payloadEnvelope := payload{Alg: "none"}
	if apiKey != "" {
		if opts.Password == "" {
			return Result{}, ErrMissingPassword
		}
		secret.Secrets[provider] = map[string]string{"apiKey": apiKey}
		trust = "self"
	}
	secretJSON, err := json.Marshal(secret)
	if err != nil {
		return Result{}, err
	}
	if apiKey != "" {
		salt := make([]byte, 16)
		iv := make([]byte, 12)
		if _, err := rand.Read(salt); err != nil {
			return Result{}, err
		}
		if _, err := rand.Read(iv); err != nil {
			return Result{}, err
		}
		derived, err := pbkdf2.Key(sha256.New, opts.Password, salt, PBKDF2Iterations, 32)
		if err != nil {
			return Result{}, err
		}
		block, err := aes.NewCipher(derived)
		if err != nil {
			return Result{}, err
		}
		gcm, err := cipher.NewGCM(block)
		if err != nil {
			return Result{}, err
		}
		ciphertext := gcm.Seal(nil, iv, secretJSON, nil)
		payloadEnvelope = payload{
			Alg:        "PBKDF2-SHA256-AES-256-GCM",
			Iterations: PBKDF2Iterations,
			Salt:       base64.StdEncoding.EncodeToString(salt),
			IV:         base64.StdEncoding.EncodeToString(iv),
			CT:         base64.StdEncoding.EncodeToString(ciphertext),
		}
	} else {
		payloadEnvelope.CT = base64.StdEncoding.EncodeToString(secretJSON)
	}

	now := opts.Now
	if now.IsZero() {
		now = time.Now()
	}
	bundle := envelope{
		Schema:       Schema,
		V:            Version,
		Created:      now.UnixMilli(),
		Label:        label,
		Src:          source,
		Trust:        trust,
		Capabilities: []string{},
		Payload:      payloadEnvelope,
		Pub:          publicSection{},
	}
	if len(models) > 0 {
		bundle.Capabilities = []string{"models"}
		bundle.Pub.Models = make([]modelEntry, 0, len(models))
		for _, id := range models {
			bundle.Pub.Models = append(bundle.Pub.Models, modelEntry{Provider: provider, ID: id})
		}
	}

	raw, err := json.Marshal(bundle)
	if err != nil {
		return Result{}, err
	}
	if len(raw) > MaxBundleBytes {
		return Result{}, ErrTooLarge
	}
	encoded := base64.RawURLEncoding.EncodeToString(raw)
	if len(encoded) > MaxLinkBundleChars {
		return Result{}, ErrTooLarge
	}
	return Result{
		Link:     LinkPrefix + encoded,
		Bundle:   raw,
		Endpoint: endpoint,
		Label:    label,
		Models:   models,
	}, nil
}

// GatewayEndpoint normalizes a gateway address to its OpenAI-compatible `{base}/v1` root.
func GatewayEndpoint(baseURL string) (string, error) {
	trimmed := strings.TrimSpace(baseURL)
	if trimmed == "" {
		return "", ErrMissingBaseURL
	}
	if !strings.Contains(trimmed, "://") {
		trimmed = withScheme(trimmed)
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return "", ErrMissingBaseURL
	}
	path := strings.TrimRight(parsed.Path, "/")
	for _, suffix := range []string{"/v0/management", "/manage", "/v1"} {
		if strings.HasSuffix(strings.ToLower(path), suffix) {
			path = strings.TrimRight(path[:len(path)-len(suffix)], "/")
		}
	}
	parsed.Path = path + "/v1"
	parsed.RawPath = ""
	parsed.RawQuery = ""
	parsed.Fragment = ""
	return strings.TrimRight(parsed.String(), "/"), nil
}

// CollectModelIDs keeps concrete model IDs only, in first-seen order.
func CollectModelIDs(models []string) []string {
	seen := make(map[string]struct{}, len(models))
	ids := make([]string, 0, len(models))
	for _, raw := range models {
		id := strings.TrimSpace(raw)
		if id == "" || utf8.RuneCountInString(id) > MaxModelIDChars {
			continue
		}
		if strings.ContainsAny(id, "*?") || strings.IndexFunc(id, unicode.IsSpace) >= 0 {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	return ids
}

func withScheme(input string) string {
	authority := input
	if idx := strings.IndexAny(authority, "/?#"); idx >= 0 {
		authority = authority[:idx]
	}
	host := authority
	if strings.HasPrefix(host, "[") {
		if end := strings.Index(host, "]"); end > 0 {
			host = host[1:end]
		}
	} else if idx := strings.LastIndex(host, ":"); idx >= 0 && strings.Count(host, ":") == 1 {
		host = host[:idx]
	}
	scheme := "https"
	switch strings.ToLower(strings.TrimSpace(host)) {
	case "localhost", "127.0.0.1", "::1", "0:0:0:0:0:0:0:1":
		scheme = "http"
	}
	return scheme + "://" + input
}

func truncateRunes(value string, max int) string {
	if max <= 0 || utf8.RuneCountInString(value) <= max {
		return value
	}
	runes := []rune(value)
	return string(runes[:max])
}
