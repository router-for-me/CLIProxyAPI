package helps

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/cache"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

type antigravityAgentSession struct {
	cascade, trajectory    string
	mu                     sync.Mutex
	lastMillis             int64
	usedClaude             bool
	usedClaudeConservative bool
	usedNonGeminiModel     bool
}

type antigravityAgentSessionKey struct {
	authID, sessionID, homeScope, grantScope string
	epoch                                    uint64
}

var antigravityAgentSessions = cache.NewBoundedLRU[antigravityAgentSessionKey, *antigravityAgentSession](4096, nil)

func antigravityRawEnvelopeLabelValueDoc(doc *ojson.Doc, key string) string {
	if doc == nil {
		return ""
	}
	escaped := ojson.Escape(key)
	if val := doc.Get("request.labels." + escaped); val.Type == ojson.String {
		if trimmed := strings.TrimSpace(val.Str); trimmed != "" {
			return trimmed
		}
	}
	if val := doc.Get("labels." + escaped); val.Type == ojson.String {
		if trimmed := strings.TrimSpace(val.Str); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

// ShouldPromoteAntigravitySubagentRequestTypeDoc reports whether doc carries a
// subagent cascade hierarchy (non-empty root_cascade_id or parent_cascade_id
// differing from the raw cascade_id before colon sanitization), matching native
// Hub 2.35.2 promotion of agent -> custom_agent.
func ShouldPromoteAntigravitySubagentRequestTypeDoc(doc *ojson.Doc) bool {
	if doc == nil {
		return false
	}
	cascadeID := antigravityRawEnvelopeLabelValueDoc(doc, "cascade_id")
	rootCascadeID := antigravityRawEnvelopeLabelValueDoc(doc, "root_cascade_id")
	parentCascadeID := antigravityRawEnvelopeLabelValueDoc(doc, "parent_cascade_id")
	return (rootCascadeID != "" && rootCascadeID != cascadeID) ||
		(parentCascadeID != "" && parentCascadeID != cascadeID)
}

// IsAntigravityPromptCacheKeepaliveDoc reports whether doc represents a
// 270-second Antigravity prompt-cache keepalive ping.
func IsAntigravityPromptCacheKeepaliveDoc(doc *ojson.Doc) bool {
	if doc == nil {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(doc.Get("request.labels.prompt_cache_keep_alive").String()), "true") ||
		strings.EqualFold(strings.TrimSpace(doc.Get("labels.prompt_cache_keep_alive").String()), "true") {
		return true
	}
	if strings.Contains(doc.Get("request.labels.request_id").String(), "-keepalive-") ||
		strings.Contains(doc.Get("labels.request_id").String(), "-keepalive-") {
		return true
	}
	return false
}

// ApplyAntigravityAgentEnvelope correlates request and label IDs within the active credential-scoped session.
func ApplyAntigravityAgentEnvelope(doc *ojson.Doc, auth *cliproxyauth.Auth, sessionID, modelName, modelEnum string) {
	key := antigravityAgentSessionKey{sessionID: sessionID}
	if auth != nil {
		key.authID = auth.ID
		key.homeScope = strings.TrimSpace(auth.Attributes[cliproxyauth.AntigravityModelEnumHomeScopeAttribute])
		if key.homeScope == "" {
			key.epoch = auth.RegistrationEpoch
			if key.epoch == 0 {
				key.grantScope = antigravityAgentGrantScope(auth)
			}
		}
	}
	isKeepalive := IsAntigravityPromptCacheKeepaliveDoc(doc)
	model := strings.ToLower(modelName)
	incomingUsedClaude := strings.EqualFold(strings.TrimSpace(doc.Get("request.labels.used_claude").String()), "true")
	incomingUsedClaudeConservative := strings.EqualFold(strings.TrimSpace(doc.Get("request.labels.used_claude_conservative").String()), "true")
	incomingUsedNonGemini := strings.EqualFold(strings.TrimSpace(doc.Get("request.labels.used_non_gemini_model").String()), "true")

	var (
		cascade, trajectory    string
		stamp                  int64
		usedClaude             bool
		usedClaudeConservative bool
		usedNonGemini          bool
	)
	if isKeepalive {
		// Keepalive pings are read-only against session state: never mutate lastMillis,
		// sticky model provenance flags, promote LRU eviction order, or insert new entries.
		stamp = time.Now().UnixMilli()
		if session, ok := antigravityAgentSessions.Peek(key); ok && session != nil {
			session.mu.Lock()
			cascade = session.cascade
			trajectory = session.trajectory
			usedClaude = session.usedClaude || incomingUsedClaude || strings.Contains(model, "claude")
			usedClaudeConservative = session.usedClaudeConservative || incomingUsedClaudeConservative
			usedNonGemini = session.usedNonGeminiModel || incomingUsedNonGemini || !strings.Contains(model, "gemini")
			session.mu.Unlock()
		} else {
			cascade = uuid.NewString()
			trajectory = uuid.NewString()
			usedClaude = incomingUsedClaude || strings.Contains(model, "claude")
			usedClaudeConservative = incomingUsedClaudeConservative
			usedNonGemini = incomingUsedNonGemini || !strings.Contains(model, "gemini")
		}
	} else {
		session := antigravityAgentSessions.GetOrAdd(key, func() *antigravityAgentSession {
			return &antigravityAgentSession{cascade: uuid.NewString(), trajectory: uuid.NewString()}
		})
		// Distinguish parallel requests for the same history even within one millisecond,
		// and monotonically latch sticky model provenance labels across turns.
		session.mu.Lock()
		stamp = max(time.Now().UnixMilli(), session.lastMillis+1)
		session.lastMillis = stamp
		if incomingUsedClaude || strings.Contains(model, "claude") {
			session.usedClaude = true
		}
		if incomingUsedClaudeConservative {
			session.usedClaudeConservative = true
		}
		if incomingUsedNonGemini || !strings.Contains(model, "gemini") {
			session.usedNonGeminiModel = true
		}
		cascade = session.cascade
		trajectory = session.trajectory
		usedClaude = session.usedClaude
		usedClaudeConservative = session.usedClaudeConservative
		usedNonGemini = session.usedNonGeminiModel
		session.mu.Unlock()
	}

	// Resolve final cascade/trajectory IDs first (honoring non-empty incoming labels)
	// and write back trimmed/sanitized values so derived requestId segments match
	// request.labels identically.
	effectiveCascade := cascade
	rawIncomingCascade := doc.Get("request.labels.cascade_id").String()
	if incomingCascade := strings.TrimSpace(rawIncomingCascade); incomingCascade != "" {
		effectiveCascade = strings.ReplaceAll(incomingCascade, ":", "-")
		if rawIncomingCascade != effectiveCascade {
			_ = doc.Set("request.labels.cascade_id", effectiveCascade)
		}
	} else {
		sanitizedRoot := strings.ReplaceAll(strings.TrimSpace(doc.Get("request.labels.root_cascade_id").String()), ":", "-")
		sanitizedParent := strings.ReplaceAll(strings.TrimSpace(doc.Get("request.labels.parent_cascade_id").String()), ":", "-")
		if (sanitizedRoot != "" && effectiveCascade == sanitizedRoot) ||
			(sanitizedParent != "" && effectiveCascade == sanitizedParent) {
			for {
				candidate := uuid.NewString()
				if candidate != sanitizedRoot && candidate != sanitizedParent {
					effectiveCascade = candidate
					break
				}
			}
		}
	}
	effectiveTrajectory := trajectory
	rawIncomingTrajectory := doc.Get("request.labels.trajectory_id").String()
	if incomingTrajectory := strings.TrimSpace(rawIncomingTrajectory); incomingTrajectory != "" {
		effectiveTrajectory = strings.ReplaceAll(incomingTrajectory, ":", "-")
		if rawIncomingTrajectory != effectiveTrajectory {
			_ = doc.Set("request.labels.trajectory_id", effectiveTrajectory)
		}
	}

	turns, results := antigravityAgentProgress(doc.Get("request.contents"))
	lastStep := turns + results
	if strings.TrimSpace(doc.Get("requestId").String()) == "" {
		reqTypePrefix := strings.TrimSpace(doc.Get("requestType").String())
		if reqTypePrefix != "custom_agent" {
			reqTypePrefix = "agent"
		}
		_ = doc.Set("requestId", fmt.Sprintf("%s/%s/%d/%s/%d", reqTypePrefix, effectiveCascade, stamp, effectiveTrajectory, lastStep+1))
	}
	setIfEmptyString := func(path, value string) {
		if strings.TrimSpace(doc.Get(path).String()) == "" {
			_ = doc.Set(path, value)
		}
	}
	setIfEmptyString("request.labels.cascade_id", effectiveCascade)
	setIfEmptyString("request.labels.root_cascade_id", effectiveCascade)
	setIfEmptyString("request.labels.trajectory_id", effectiveTrajectory)
	setIfEmptyString("request.labels.request_id", effectiveTrajectory+"-"+strconv.Itoa(turns))
	setIfEmptyString("request.labels.last_step_index", strconv.Itoa(lastStep))
	if modelEnum != "" {
		_ = doc.Set("request.labels.model_enum", modelEnum)
	} else {
		_ = doc.Delete("request.labels.model_enum")
	}
	_ = doc.Set("request.labels.used_claude", strconv.FormatBool(usedClaude))
	_ = doc.Set("request.labels.used_claude_conservative", strconv.FormatBool(usedClaudeConservative))
	_ = doc.Set("request.labels.used_non_gemini_model", strconv.FormatBool(usedNonGemini))
	sanitizeAntigravityAgentLabelsDoc(doc)
}

func sanitizeAntigravityAgentLabelsDoc(doc *ojson.Doc) {
	if doc == nil {
		return
	}
	labels := doc.Get("request.labels")
	if !labels.IsObject() {
		return
	}
	var dropKeys []string
	type sanitizedValue struct {
		key, val string
	}
	var cleanVals []sanitizedValue
	labels.ForEach(func(key, value ojson.Result) bool {
		if strings.Contains(key.Str, ":") {
			dropKeys = append(dropKeys, key.Str)
			return true
		}
		if value.Type == ojson.String && strings.Contains(value.Str, ":") {
			cleanVals = append(cleanVals, sanitizedValue{
				key: key.Str,
				val: strings.ReplaceAll(value.Str, ":", "-"),
			})
		}
		return true
	})
	for _, key := range dropKeys {
		log.Debugf("antigravity agent envelope: dropping label with invalid colon key %q", key)
		_ = doc.Delete("request.labels." + ojson.Escape(key))
	}
	for _, item := range cleanVals {
		log.Debugf("antigravity agent envelope: sanitizing label %q value containing colon", item.key)
		_ = doc.Set("request.labels."+ojson.Escape(item.key), item.val)
	}
}

// antigravityAgentGrantScope derives a hashed, refresh-stable credential scope
// for Home-mode auths (RegistrationEpoch == 0) that lack antigravity_model_enum_scope.
func antigravityAgentGrantScope(auth *cliproxyauth.Auth) string {
	if auth == nil {
		return ""
	}
	refreshToken := antigravityAuthMetaString(auth, "refresh_token")
	if refreshToken == "" {
		refreshToken = antigravityAuthMetaString(auth, "refreshToken")
	}
	projectID := antigravityAuthMetaString(auth, "project_id")
	email := antigravityAuthMetaString(auth, "email")
	if email == "" {
		email = antigravityAuthAttrString(auth, "email")
	}
	email = strings.ToLower(email)
	accountID := antigravityAuthMetaString(auth, "account_id")
	if accountID == "" {
		accountID = antigravityAuthAttrString(auth, "account_id")
	}
	accountID = strings.ToLower(accountID)
	// Require an account-level identifier before omitting ephemeral tokens;
	// project_id alone can be shared across distinct Google accounts.
	if refreshToken != "" || email != "" || accountID != "" {
		sum := sha256.Sum256([]byte(fmt.Sprintf("stable:%q/%q/%q/%q", refreshToken, projectID, email, accountID)))
		return "stable:" + hex.EncodeToString(sum[:])
	}
	accessToken := antigravityAuthMetaString(auth, "access_token")
	if accessToken == "" {
		accessToken = antigravityAuthMetaString(auth, "accessToken")
	}
	apiKey := antigravityAuthAttrString(auth, cliproxyauth.AttributeAPIKey)
	if apiKey == "" {
		apiKey = antigravityAuthMetaString(auth, "api_key")
	}
	if accessToken != "" || apiKey != "" || projectID != "" {
		sum := sha256.Sum256([]byte(fmt.Sprintf("ephemeral:%q/%q/%q", projectID, accessToken, apiKey)))
		return "ephemeral:" + hex.EncodeToString(sum[:])
	}
	return ""
}

func antigravityAuthMetaString(auth *cliproxyauth.Auth, key string) string {
	if auth == nil || auth.Metadata == nil {
		return ""
	}
	value, _ := auth.Metadata[key].(string)
	return strings.TrimSpace(value)
}

func antigravityAuthAttrString(auth *cliproxyauth.Auth, key string) string {
	if auth == nil || auth.Attributes == nil {
		return ""
	}
	return strings.TrimSpace(auth.Attributes[key])
}

func antigravityAgentProgress(contents ojson.Result) (turns, results int) {
	contents.ForEach(func(_, content ojson.Result) bool {
		isModel := content.Get("role").Str == "model"
		generated := false
		content.Get("parts").ForEach(func(_, part ojson.Result) bool {
			// Native tool results can carry the model role; they are steps, not additional model calls.
			if part.Get("functionResponse").Exists() || part.Get("function_response").Exists() {
				results++
			} else if isModel {
				generated = true
			}
			return true
		})
		if generated {
			turns++
		}
		return true
	})
	return turns, results
}
