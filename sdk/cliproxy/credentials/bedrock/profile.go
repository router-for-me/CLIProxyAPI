// Package bedrock authenticates OpenAI Chat Completions requests with named AWS profiles.
package bedrock

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"github.com/aws/aws-sdk-go-v2/config"
)

// Profile binds one AWS shared profile to a regional Bedrock Chat Completions endpoint.
// It is safe for concurrent use. The SDK refreshes expiring credentials.
type Profile struct {
	name, endpoint, region, service string
	mu                              sync.Mutex
	provider                        aws.CredentialsProvider
}

// NewProfile validates the destination without reading credentials.
func NewProfile(name, baseURL string) (*Profile, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, errors.New("bedrock: specify a named AWS profile")
	}
	baseURL = strings.TrimSuffix(strings.TrimSpace(baseURL), "/")
	u, err := url.Parse(baseURL)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Host == "" || baseURL != "https://"+u.Host+u.Path {
		return nil, errors.New("bedrock: expected a regional HTTPS base URL")
	}
	parts := strings.SplitN(u.Host, ".", 3)
	if len(parts) != 3 || parts[1] == "" || strings.Trim(parts[1], "abcdefghijklmnopqrstuvwxyz0123456789-") != "" {
		return nil, errors.New("bedrock: invalid region")
	}
	p := &Profile{name: name, region: parts[1], endpoint: baseURL + "/chat/completions"}
	switch {
	case parts[0] == "bedrock-runtime" && parts[2] == "amazonaws.com" && u.Path == "/openai/v1":
		p.service = "bedrock"
	case parts[0] == "bedrock-mantle" && parts[2] == "api.aws" && (u.Path == "/v1" || u.Path == "/openai/v1"):
		p.service = "bedrock-mantle"
	default:
		return nil, errors.New("bedrock: expected a regional Runtime or Mantle Chat Completions base URL")
	}
	return p, nil
}

func (p *Profile) credentials(ctx context.Context) (aws.CredentialsProvider, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.provider == nil {
		cfg, err := config.LoadDefaultConfig(ctx, config.WithSharedConfigProfile(p.name), config.WithRegion(p.region))
		if err != nil {
			return nil, errors.New("bedrock: cannot load AWS profile")
		}
		p.provider = cfg.Credentials
	}
	return p.provider, nil
}

// Do signs the final serialized payload and sends it with the caller's transport.
// Credentials stay off the original request and are never forwarded through redirects.
func (p *Profile) Do(client *http.Client, req *http.Request, payload []byte) (*http.Response, error) {
	if req.Method != http.MethodPost || req.URL.String() != p.endpoint || (req.Host != "" && req.Host != req.URL.Host) {
		return nil, errors.New("bedrock: expected POST to the configured Chat Completions endpoint")
	}
	for key := range req.Header {
		switch strings.ToLower(key) {
		case "authorization", "x-api-key", "host", "x-amz-date", "x-amz-security-token", "x-amz-content-sha256":
			return nil, errors.New("bedrock: conflicting authentication or host header")
		}
	}
	ctx := req.Context()
	provider, err := p.credentials(ctx)
	if err != nil {
		return nil, err
	}
	creds, err := provider.Retrieve(ctx)
	if err != nil {
		// A credential process can include sensitive details in its error output.
		return nil, errors.New("bedrock: cannot retrieve AWS credentials for the selected profile")
	}
	signed := req.Clone(ctx)
	sum := sha256.Sum256(payload)
	hash := hex.EncodeToString(sum[:])
	signed.Header.Set("X-Amz-Content-Sha256", hash)
	if errSign := v4.NewSigner().SignHTTP(ctx, creds, signed, hash, p.service, p.region, time.Now()); errSign != nil {
		return nil, errors.New("bedrock: cannot sign Chat Completions request")
	}
	bound := *client
	bound.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return bound.Do(signed)
}
