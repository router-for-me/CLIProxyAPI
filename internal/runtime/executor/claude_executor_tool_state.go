package executor

import (
	"net/http"
	"strings"
	"sync"

	"github.com/MoeForge/moego/ojson"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

const claudeOAuthToolAliasStateLimit = 1024

// claudeOAuthToolAliasStoreInitMu guards lazy allocation for executors built
// without a constructor. It lives outside ClaudeExecutor because ForAPIKey
// copies the executor by value, and a mutex field would be copied with it.
var claudeOAuthToolAliasStoreInitMu sync.Mutex

type claudeOAuthToolAliasStore struct {
	mu      sync.Mutex
	entries map[string]map[string]string
	order   []string
}

func (s *claudeOAuthToolAliasStore) load(keys []string) (map[string]string, bool) {
	if s == nil {
		return nil, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, key := range keys {
		aliases, ok := s.entries[key]
		if !ok {
			continue
		}
		return cloneClaudeOAuthToolAliasMap(aliases), true
	}
	return nil, false
}

func (s *claudeOAuthToolAliasStore) save(keys []string, aliases map[string]string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.entries == nil {
		s.entries = make(map[string]map[string]string)
	}
	for _, key := range keys {
		if key == "" {
			continue
		}
		if _, exists := s.entries[key]; !exists {
			s.order = append(s.order, key)
		}
		s.entries[key] = cloneClaudeOAuthToolAliasMap(aliases)
	}
	for len(s.order) > claudeOAuthToolAliasStateLimit {
		oldest := s.order[0]
		s.order = s.order[1:]
		delete(s.entries, oldest)
	}
}

func cloneClaudeOAuthToolAliasMap(source map[string]string) map[string]string {
	if len(source) == 0 {
		return map[string]string{}
	}
	clone := make(map[string]string, len(source))
	for key, value := range source {
		clone[key] = value
	}
	return clone
}

func (e *ClaudeExecutor) claudeOAuthToolAliasStore() *claudeOAuthToolAliasStore {
	claudeOAuthToolAliasStoreInitMu.Lock()
	defer claudeOAuthToolAliasStoreInitMu.Unlock()
	if e.oauthToolAliases == nil {
		e.oauthToolAliases = &claudeOAuthToolAliasStore{}
	}
	return e.oauthToolAliases
}

func claudeOAuthToolAliasKeys(payload []byte, messageID string) []string {
	keys := make([]string, 0, 2)
	if previousMessageID := ojson.GetBytesNoCopy(payload, "thread.previous_message_id").String(); previousMessageID != "" {
		keys = append(keys, "message:"+strings.Clone(previousMessageID))
	}
	if messageID != "" {
		keys = append(keys, "message:"+messageID)
	}
	return keys
}

func claudeOAuthToolAliasKeysDoc(doc *ojson.Doc, messageID string) []string {
	keys := make([]string, 0, 2)
	if doc != nil {
		if previousMessageID := doc.Get("thread.previous_message_id").String(); previousMessageID != "" {
			keys = append(keys, "message:"+strings.Clone(previousMessageID))
		}
	}
	if messageID != "" {
		keys = append(keys, "message:"+messageID)
	}
	return keys
}

func claudeThreadContinuationNeedsAliasState(payload []byte) bool {
	if ojson.GetBytesNoCopy(payload, "thread.type").String() != "continue" {
		return false
	}
	previousMessageID := ojson.GetBytesNoCopy(payload, "thread.previous_message_id")
	if !previousMessageID.Exists() || previousMessageID.String() == "" {
		return false
	}
	tools := ojson.GetBytesNoCopy(payload, "tools")
	return !tools.Exists() || !tools.IsArray() || len(tools.Array()) == 0
}

func claudeThreadContinuationNeedsAliasStateDoc(doc *ojson.Doc) bool {
	if doc == nil || doc.Get("thread.type").String() != "continue" {
		return false
	}
	previousMessageID := doc.Get("thread.previous_message_id")
	if !previousMessageID.Exists() || previousMessageID.String() == "" {
		return false
	}
	tools := doc.Get("tools")
	return !tools.Exists() || !tools.IsArray() || len(tools.Array()) == 0
}

func (e *ClaudeExecutor) prepareClaudeOAuthToolNamesForRequest(payload []byte, options claudeMCPAliasOptions) ([]byte, map[string]string, error) {
	if claudeThreadContinuationNeedsAliasState(payload) {
		aliases, ok := e.claudeOAuthToolAliasStore().load(claudeOAuthToolAliasKeys(payload, ""))
		if !ok {
			if options.keepThreadAliasesOnly {
				return payload, nil, nil
			}
			return nil, nil, newClaudeThreadNotFoundError()
		}
		return payload, aliases, nil
	}
	if options.keepThreadAliasesOnly && !e.claudeThreadHasOAuthToolAliases(ojson.GetBytesNoCopy(payload, "thread.previous_message_id").String()) {
		options.noNewAliases = true
	}
	remapped, aliases := prepareClaudeOAuthToolNamesForUpstream(payload, options)
	return remapped, aliases, nil
}

func (e *ClaudeExecutor) prepareClaudeOAuthToolNamesForRequestDoc(doc *ojson.Doc, options claudeMCPAliasOptions) (map[string]string, error) {
	if claudeThreadContinuationNeedsAliasStateDoc(doc) {
		aliases, ok := e.claudeOAuthToolAliasStore().load(claudeOAuthToolAliasKeysDoc(doc, ""))
		if !ok {
			if options.keepThreadAliasesOnly {
				return nil, nil
			}
			return nil, newClaudeThreadNotFoundError()
		}
		return aliases, nil
	}
	if options.keepThreadAliasesOnly && !e.claudeThreadHasOAuthToolAliases(doc.Get("thread.previous_message_id").String()) {
		options.noNewAliases = true
	}
	aliases, _ := prepareClaudeOAuthToolNamesForUpstreamDoc(doc, options)
	return aliases, nil
}

// claudeThreadHasOAuthToolAliases reports whether the message a thread continues
// from was sent upstream with aliased tool names.
func (e *ClaudeExecutor) claudeThreadHasOAuthToolAliases(previousMessageID string) bool {
	if previousMessageID == "" {
		return false
	}
	aliases, ok := e.claudeOAuthToolAliasStore().load([]string{"message:" + previousMessageID})
	return ok && len(aliases) > 0
}

func (e *ClaudeExecutor) rememberClaudeOAuthToolAliases(payload []byte, aliases map[string]string, messageID string) {
	if ojson.GetBytesNoCopy(payload, "thread.type").String() == "" {
		return
	}
	keys := claudeOAuthToolAliasKeys(payload, messageID)
	if len(keys) == 0 {
		return
	}
	// A thread keeps every alias it has used. A turn that declares no custom
	// tools must not erase the thread's aliases for later turns.
	if previousMessageID := ojson.GetBytesNoCopy(payload, "thread.previous_message_id").String(); previousMessageID != "" {
		if previous, ok := e.claudeOAuthToolAliasStore().load([]string{"message:" + previousMessageID}); ok && len(previous) > 0 {
			for alias, original := range aliases {
				previous[alias] = original
			}
			aliases = previous
		}
	}
	e.claudeOAuthToolAliasStore().save(keys, aliases)
}

const claudeThreadNotFoundErrorMessage = "No thread state was found for the requested previous_message_id. Replay the full conversation with thread create to start a new Thread."

type claudeThreadNotFoundError struct {
	statusErr
}

func newClaudeThreadNotFoundError() claudeThreadNotFoundError {
	return claudeThreadNotFoundError{statusErr: statusErr{
		code: http.StatusNotFound,
		msg:  claudeThreadNotFoundErrorMessage,
	}}
}

func (claudeThreadNotFoundError) IsRequestScoped() bool { return true }

func (claudeThreadNotFoundError) ResponseBody() []byte {
	return []byte(`{"type":"error","error":{"type":"not_found_error","message":"` + claudeThreadNotFoundErrorMessage + `"}}`)
}

var _ cliproxyexecutor.RequestScopedError = claudeThreadNotFoundError{}
