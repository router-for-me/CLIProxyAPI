package antigravity

import (
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/MoeForge/moego/ojson"
)

const (
	AICodeTokenMaxResponseBytes = 64 << 10
	AICodeTokenMaxTTLSeconds    = 24 * 60 * 60
)

// ErrUnusableAICodeTokenGrant indicates that the exchange did not grant the exact AICode scope.
var ErrUnusableAICodeTokenGrant = errors.New("aicode token exchange did not return a usable single-scope grant")

// ErrInvalidAICodeToken indicates that the exchange did not return a valid token and lifetime.
var ErrInvalidAICodeToken = errors.New("aicode token exchange returned an invalid access token or lifetime")

// ParseAICodeTokenGrant validates a successful local OAuth response. Callers
// handle HTTP/RPC failures, credential binding, and cache policy separately.
func ParseAICodeTokenGrant(body []byte) (string, int64, error) {
	return ParseAICodeTokenGrantForScope(body, AICodeScope)
}

// ParseAICodeTokenGrantForScope validates a downscoped token response that must
// grant exactly wantScope (see AICodeTokenScope).
func ParseAICodeTokenGrantForScope(body []byte, wantScope string) (string, int64, error) {
	if !ojson.ValidBytes(body) {
		return "", 0, errors.New("aicode token exchange returned invalid JSON")
	}
	root := ojson.ParseBytes(body)
	if !root.IsObject() {
		return "", 0, errors.New("aicode token exchange returned a non-object response")
	}
	fields := make(map[string]ojson.Result, 4)
	duplicate := false
	root.ForEach(func(key, value ojson.Result) bool {
		name := key.String()
		switch name {
		case "scope", "access_token", "expires_in", "error":
			if _, duplicate = fields[name]; duplicate {
				return false
			}
			fields[name] = value
		}
		return true
	})
	if duplicate {
		return "", 0, errors.New("aicode token exchange returned duplicate grant fields")
	}
	if node, ok := fields["error"]; ok && node.Type != ojson.Null {
		return "", 0, errors.New("aicode token exchange returned an in-band error payload")
	}

	scope, token, lifetime := fields["scope"], fields["access_token"], fields["expires_in"]
	accessToken := strings.TrimSpace(token.Str)
	expiresIn, errParse := strconv.ParseInt(lifetime.Raw, 10, 64)
	if token.Type != ojson.String || accessToken == "" || lifetime.Type != ojson.Number || errParse != nil || expiresIn <= 0 {
		return "", 0, ErrInvalidAICodeToken
	}
	if scope.Type != ojson.Null && scope.Type != ojson.String {
		return "", 0, errors.New("aicode token exchange returned an invalid scope field type")
	}
	grantedScopes := strings.Fields(scope.Str)
	if len(grantedScopes) != 1 || grantedScopes[0] != wantScope {
		return "", 0, ErrUnusableAICodeTokenGrant
	}
	return strings.Clone(accessToken), expiresIn, nil
}

// AICodeTokenExpiresAt caps the validated lifetime from before the exchange.
// Use wall time so suspended hosts do not extend the token lifetime.
func AICodeTokenExpiresAt(requestedAt time.Time, expiresIn int64) time.Time {
	return requestedAt.Round(0).Add(time.Duration(min(expiresIn, AICodeTokenMaxTTLSeconds)) * time.Second)
}
