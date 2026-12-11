package session

import (
	"container/list"
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/kvstore"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// AntigravityContinuationAuthTTL bounds how long an Antigravity continuationToken
// stays pinned to its issuing credential.
const AntigravityContinuationAuthTTL = time.Hour

const antigravityContinuationAuthLimit = 4096

type antigravityContinuationAuthEntry struct {
	key       string
	authID    string
	expiresAt time.Time
}

var antigravityContinuationAuthCache = struct {
	sync.Mutex
	entries map[string]*list.Element
	order   *list.List
}{
	entries: make(map[string]*list.Element),
	order:   list.New(),
}

// AntigravityContinuationCallerScope computes the caller-isolated namespace for
// Antigravity continuationToken credential bindings.
func AntigravityContinuationCallerScope(apiKey string, metadataSets ...map[string]any) string {
	for _, metadata := range metadataSets {
		if scope := metadataString(metadata, cliproxyexecutor.CallerScopeMetadataKey); scope != "" {
			return scope
		}
	}
	if scope := CallerScope(apiKey); scope != "" {
		return scope
	}
	return "cpa-antigravity-continuation-default-caller"
}

// ExtractAntigravityContinuationTokenFromRequest extracts a continuationToken from
// either an Antigravity envelope (request.continuationToken) or a top-level Gemini
// request body (continuationToken).
func ExtractAntigravityContinuationTokenFromRequest(payload []byte) string {
	if len(payload) == 0 {
		return ""
	}
	root := util.ParseGJSONBytesNoCopy(payload)
	if !root.IsObject() {
		return ""
	}
	for _, path := range [][]string{
		{"request", "continuationToken"},
		{"request", "continuation_token"},
		{"continuationToken"},
		{"continuation_token"},
	} {
		if tok := getFirstWinsJSONPath(root, path...); tok.Exists() && tok.Type == ojson.String {
			if trimmed := strings.TrimSpace(tok.String()); trimmed != "" {
				return trimmed
			}
		}
	}
	return ""
}

func antigravityContinuationAuthKey(callerScope, continuationToken string) string {
	return "antigravity:cont-auth:v1:" + kvstore.HashKeyPart(callerScope) + ":" + kvstore.HashKeyPart(continuationToken)
}

func cacheAntigravityContinuationAuth(key, authID string) {
	now := time.Now()
	antigravityContinuationAuthCache.Lock()
	defer antigravityContinuationAuthCache.Unlock()
	if elem, exists := antigravityContinuationAuthCache.entries[key]; exists {
		entry := elem.Value.(antigravityContinuationAuthEntry)
		antigravityContinuationAuthCache.order.MoveToFront(elem)
		if now.Before(entry.expiresAt) && entry.authID == authID {
			return
		}
		elem.Value = antigravityContinuationAuthEntry{
			key:       key,
			authID:    strings.Clone(authID),
			expiresAt: now.Add(AntigravityContinuationAuthTTL),
		}
		return
	}
	elem := antigravityContinuationAuthCache.order.PushFront(antigravityContinuationAuthEntry{
		key:       key,
		authID:    strings.Clone(authID),
		expiresAt: now.Add(AntigravityContinuationAuthTTL),
	})
	antigravityContinuationAuthCache.entries[key] = elem
	for antigravityContinuationAuthCache.order.Len() > antigravityContinuationAuthLimit {
		oldest := antigravityContinuationAuthCache.order.Back()
		if oldest == nil {
			break
		}
		evict := oldest.Value.(antigravityContinuationAuthEntry)
		delete(antigravityContinuationAuthCache.entries, evict.key)
		antigravityContinuationAuthCache.order.Remove(oldest)
	}
}

// RememberAntigravityContinuationAuth pins a continuationToken emitted by upstream
// to the issuing Antigravity credential ID.
func RememberAntigravityContinuationAuth(callerScope, continuationToken, authID string) {
	callerScope = strings.TrimSpace(callerScope)
	continuationToken = strings.TrimSpace(continuationToken)
	authID = strings.TrimSpace(authID)
	if callerScope == "" || continuationToken == "" || authID == "" {
		return
	}
	key := antigravityContinuationAuthKey(callerScope, continuationToken)
	cacheAntigravityContinuationAuth(key, authID)
	kvstore.KVSetNXBestEffort(context.Background(), key, []byte(authID), AntigravityContinuationAuthTTL)
}

// AntigravityContinuationAuth looks up the credential ID that issued continuationToken
// for the given caller scope.
func AntigravityContinuationAuth(ctx context.Context, callerScope, continuationToken string) (string, bool, error) {
	callerScope = strings.TrimSpace(callerScope)
	continuationToken = strings.TrimSpace(continuationToken)
	if callerScope == "" || continuationToken == "" {
		return "", false, nil
	}
	key := antigravityContinuationAuthKey(callerScope, continuationToken)
	now := time.Now()
	antigravityContinuationAuthCache.Lock()
	if elem, found := antigravityContinuationAuthCache.entries[key]; found {
		entry := elem.Value.(antigravityContinuationAuthEntry)
		if now.Before(entry.expiresAt) {
			antigravityContinuationAuthCache.order.MoveToFront(elem)
			antigravityContinuationAuthCache.Unlock()
			return entry.authID, true, nil
		}
		delete(antigravityContinuationAuthCache.entries, key)
		antigravityContinuationAuthCache.order.Remove(elem)
	}
	antigravityContinuationAuthCache.Unlock()
	client, kvMode, errClient := kvstore.CurrentKVClient()
	if !kvMode || errClient != nil || client == nil {
		return "", false, errClient
	}
	if ctx == nil {
		ctx = context.Background()
	}
	raw, foundKV, errGet := client.KVGet(ctx, key)
	if errGet != nil || !foundKV {
		return "", false, errGet
	}
	authID := strings.TrimSpace(string(raw))
	if authID == "" {
		return "", false, errors.New("empty Antigravity continuation credential binding")
	}
	cacheAntigravityContinuationAuth(key, authID)
	return authID, true, nil
}
