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

// ErrUnusableAICodeTokenGrant indicates that a response does not contain a
// usable token explicitly issued for the single AICode scope.
var ErrUnusableAICodeTokenGrant = errors.New("aicode token exchange did not return a usable single-scope grant")

// ParseAICodeTokenGrant validates a successful local OAuth response. Callers
// handle HTTP/RPC failures, credential binding, and cache policy separately.
func ParseAICodeTokenGrant(body []byte) (string, int64, error) {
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
	if (scope.Type != ojson.Null && scope.Type != ojson.String) ||
		(token.Type != ojson.Null && token.Type != ojson.String) ||
		(lifetime.Type != ojson.Null && lifetime.Type != ojson.Number) {
		return "", 0, errors.New("aicode token exchange returned invalid grant field types")
	}
	var expiresIn int64
	if lifetime.Type == ojson.Number {
		var errParse error
		expiresIn, errParse = strconv.ParseInt(lifetime.Raw, 10, 64)
		if errParse != nil {
			return "", 0, errors.New("aicode token exchange returned invalid expires_in")
		}
	}
	grantedScopes := strings.Fields(scope.Str)
	accessToken := strings.TrimSpace(token.Str)
	if len(grantedScopes) != 1 || grantedScopes[0] != AICodeScope || accessToken == "" || expiresIn <= 0 {
		return "", 0, ErrUnusableAICodeTokenGrant
	}
	return strings.Clone(accessToken), expiresIn, nil
}

// AICodeTokenExpiresAt caps the validated lifetime and measures it from before
// the exchange, so time spent on the request cannot extend the token's use.
func AICodeTokenExpiresAt(requestedAt time.Time, expiresIn int64) time.Time {
	return requestedAt.Add(time.Duration(min(expiresIn, AICodeTokenMaxTTLSeconds)) * time.Second)
}
