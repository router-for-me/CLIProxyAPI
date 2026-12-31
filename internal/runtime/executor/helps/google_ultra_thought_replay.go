package helps

import (
	"bytes"
	"context"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/cache"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/signature"
	interactionsresponses "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/openai/interactions/responses"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/session"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

const (
	googleUltraThoughtReplayTTL       = 30 * time.Minute
	googleUltraThoughtReplayCapacity  = 512
	googleUltraThoughtReplayMaxItems  = 256
	googleUltraThoughtReplayMaxGroup  = 64 << 10
	googleUltraThoughtReplayMaxInsert = 256 << 10
)

type googleUltraThoughtReplayEntry struct {
	calls     []string
	reasoning []string
	bytes     int
	expiresAt time.Time
}

// GoogleUltraThoughtReplayCache holds provider-issued reasoning associated with
// completed tool calls. Both the number of entries and their size are bounded.
type GoogleUltraThoughtReplayCache struct {
	mu      sync.Mutex
	entries *cache.BoundedLRU[string, googleUltraThoughtReplayEntry]
	ttl     time.Duration
	now     func() time.Time
}

func NewGoogleUltraThoughtReplayCache() *GoogleUltraThoughtReplayCache {
	return newGoogleUltraThoughtReplayCache(googleUltraThoughtReplayCapacity, googleUltraThoughtReplayTTL, time.Now)
}

func newGoogleUltraThoughtReplayCache(capacity int, ttl time.Duration, now func() time.Time) *GoogleUltraThoughtReplayCache {
	return &GoogleUltraThoughtReplayCache{
		entries: cache.NewBoundedLRU[string, googleUltraThoughtReplayEntry](capacity, nil),
		ttl:     ttl,
		now:     now,
	}
}

// GoogleUltraThoughtReplay is request-local. Only a successfully completed
// upstream interaction can publish its translated reasoning to the shared cache.
type GoogleUltraThoughtReplay struct {
	cache       *GoogleUltraThoughtReplayCache
	scope       string
	nativeCalls map[string]struct{}
	overflow    bool
	success     bool
}

// Prepare enables replay only for authenticated Responses clients with an
// explicit conversation identity, never an inferred prompt or connection ID.
func (c *GoogleUltraThoughtReplayCache) Prepare(ctx context.Context, cfg *config.Config, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, authID, credential, endpoint, model string) *GoogleUltraThoughtReplay {
	if c == nil || opts.SourceFormat != sdktranslator.FormatOpenAIResponse || cliproxyexecutor.ResponseFormatOrSource(opts) != sdktranslator.FormatOpenAIResponse {
		return nil
	}
	caller := session.CallerScope(APIKeyFromContext(ctx))
	for _, metadata := range []map[string]any{opts.Metadata, req.Metadata} {
		if scope := metadataString(metadata, cliproxyexecutor.CallerScopeMetadataKey); scope != "" {
			if caller != "" && caller != scope {
				return nil
			}
			caller = scope
		}
	}
	if caller == "" || strings.TrimSpace(authID) == "" || strings.TrimSpace(credential) == "" || strings.TrimSpace(endpoint) == "" || strings.TrimSpace(model) == "" {
		return nil
	}
	// A model-changing payload rule can change the effective signature namespace.
	// Do not predict its eventual value or evaluate the payload rules twice.
	if rules := PayloadFor(cfg, opts.PayloadSnapshot).rules; rules != nil {
		protocol, from := sdktranslator.FormatInteractions.String(), opts.SourceFormat.String()
		candidates := payloadModelCandidates(model, PayloadRequestedModel(opts, req.Model))
		if payloadRulesMayWriteModel(*rules, protocol, from, opts.Headers, candidates, "", "model") {
			return nil
		}
		for _, rule := range rules.Filter {
			for _, path := range rule.Params {
				if !payloadRuleTargetsPath(strings.TrimSpace(path), "model") {
					continue
				}
				for _, selector := range rule.Models {
					for _, candidate := range candidates {
						if payloadModelSelectorMatches(selector, candidate, protocol, from, opts.Headers) {
							return nil
						}
					}
				}
			}
		}
	}
	original := opts.OriginalRequest
	if len(original) == 0 {
		original = req.Payload
	}
	// No execution metadata: a reconnect creates a new execution session, and
	// derived identities are not sufficient evidence of conversation ownership.
	info, ok := session.ExtractSessionInfo(opts.Headers, original, nil)
	if ok && strings.HasPrefix(info.SessionID, "clientreq:") {
		info, ok = session.ExtractSessionInfo(nil, original, nil)
	}
	if !ok || info.SessionID == "" || strings.HasPrefix(info.SessionID, "user:") || strings.HasPrefix(info.SessionID, "geminicache:") {
		return nil
	}
	scope := interactionsDigest([]string{caller, info.SessionID, authID, credential, endpoint, model})
	if scope == "" {
		return nil
	}
	return &GoogleUltraThoughtReplay{cache: c, scope: scope}
}

func (c *GoogleUltraThoughtReplayCache) put(key string, entry googleUltraThoughtReplayEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	if prior, ok := c.entries.Get(key); ok && now.Before(prior.expiresAt) {
		if slices.Equal(prior.calls, entry.calls) && slices.Equal(prior.reasoning, entry.reasoning) {
			return
		}
		// Conflicting completions for the same call identity are ambiguous.
		// Keep a bounded tombstone until expiry instead of guessing which won.
		entry = googleUltraThoughtReplayEntry{}
	}
	entry.expiresAt = now.Add(c.ttl)
	c.entries.Delete(key)
	c.entries.GetOrAdd(key, func() googleUltraThoughtReplayEntry { return entry })
}

func (c *GoogleUltraThoughtReplayCache) get(key string) (googleUltraThoughtReplayEntry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries.Get(key)
	if ok && !c.now().Before(entry.expiresAt) {
		c.entries.Delete(key)
		return googleUltraThoughtReplayEntry{}, false
	}
	return entry, ok && len(entry.calls) != 0
}

func (r *GoogleUltraThoughtReplay) rememberNativeCall(step ojson.Result) {
	if r.overflow || step.Get("type").String() != "function_call" {
		return
	}
	for _, field := range []string{"id", "call_id"} {
		id := googleUltraReplayCallID(step.Get(field))
		if id == "" {
			continue
		}
		if _, exists := r.nativeCalls[id]; exists {
			continue
		}
		if len(r.nativeCalls) >= googleUltraThoughtReplayMaxItems {
			r.overflow = true
			r.nativeCalls = nil
			return
		}
		if r.nativeCalls == nil {
			r.nativeCalls = make(map[string]struct{})
		}
		r.nativeCalls[strings.Clone(id)] = struct{}{}
	}
}

// Disable prevents a request with an unexpected effective model from caching.
func (r *GoogleUltraThoughtReplay) Disable() {
	if r != nil {
		r.scope = ""
	}
}

// ObserveInteractions collects evidence of real upstream call IDs without
// buffering the response stream. Synthetic Responses item IDs are not anchors.
func (r *GoogleUltraThoughtReplay) ObserveInteractions(payload []byte) {
	if r == nil || r.scope == "" || r.overflow {
		return
	}
	payload = bytes.TrimSpace(payload)
	if len(payload) == 0 || payload[0] != '{' {
		return
	}
	root := ojson.ParseBytes(payload)
	event := root.Get("event_type").String()
	if event == "" {
		event = root.Get("type").String()
	}
	switch event {
	case "step.start", "step.delta", "step.stop":
		r.rememberNativeCall(root.Get("step"))
		return
	case "interaction.completed", "interaction.complete", "", "interaction":
	default:
		return
	}
	interaction := root.Get("interaction")
	if !interaction.IsObject() {
		interaction = root
	}
	status := interaction.Get("status").String()
	r.success = status == "completed" || status == "requires_action"
	if !r.success || root.Get("error").IsObject() || interaction.Get("error").IsObject() {
		r.success = false
		return
	}
	interaction.Get("steps").ForEach(func(_, step ojson.Result) bool {
		r.rememberNativeCall(step)
		return !r.overflow
	})
}

// RecordCompleted associates each ordered run of signed reasoning with the
// following real function-call group. No partial or failed turn is cached.
func (r *GoogleUltraThoughtReplay) RecordCompleted(response ojson.Result) {
	if r == nil || r.scope == "" || !r.success || r.overflow || response.Get("status").String() != "completed" {
		return
	}
	r.success = false
	output := response.Get("output").Array()
	if len(output) > googleUltraThoughtReplayMaxItems {
		return
	}
	counts := make(map[string]int)
	for _, item := range output {
		if item.Get("type").String() == "function_call" {
			counts[googleUltraReplayCallID(item.Get("call_id"))]++
		}
	}
	for i := 0; i < len(output); {
		if output[i].Get("type").String() != "reasoning" {
			i++
			continue
		}
		entry := googleUltraThoughtReplayEntry{}
		valid := true
		for i < len(output) && output[i].Get("type").String() == "reasoning" {
			item := output[i]
			i++
			sig := item.Get("encrypted_content").String()
			if sig == "" {
				continue
			}
			if len(item.Raw) > googleUltraThoughtReplayMaxGroup-entry.bytes || !googleUltraReplayValidSignature(sig) {
				valid = false
				continue
			}
			entry.reasoning = append(entry.reasoning, strings.Clone(item.Raw))
			entry.bytes += len(item.Raw)
		}
		for i < len(output) && output[i].Get("type").String() == "function_call" {
			item := output[i]
			i++
			id := googleUltraReplayCallID(item.Get("call_id"))
			_, native := r.nativeCalls[id]
			fingerprint := googleUltraReplayCallFingerprint(item)
			if !native || counts[id] != 1 || fingerprint == "" {
				valid = false
				continue
			}
			entry.calls = append(entry.calls, fingerprint)
		}
		if valid && len(entry.reasoning) != 0 && len(entry.calls) != 0 {
			r.cache.put(r.scope+":"+entry.calls[0], entry)
		}
	}
}

func googleUltraReplayValidSignature(sig string) bool {
	info, err := signature.InspectGeminiThoughtSignature(sig, signature.GeminiThoughtSignatureValidationOptions{RequireKnownEnvelope: true})
	return err == nil && info != nil && !info.IsBypassSentinel && info.Envelope == signature.GeminiThoughtSignatureEnvelopeProtobufField2
}

func googleUltraReplayCallID(value ojson.Result) string {
	if value.Type != ojson.String {
		return ""
	}
	id := value.String()
	if id == "" || len(id) > 512 || strings.TrimSpace(id) != id {
		return ""
	}
	return id
}

func googleUltraReplayResultID(item ojson.Result) string {
	id := googleUltraReplayCallID(item.Get("call_id"))
	if id == "" {
		return ""
	}
	idCount, typeCount := 0, 0
	item.ForEach(func(key, _ ojson.Result) bool {
		switch key.String() {
		case "call_id":
			idCount++
		case "type":
			typeCount++
		}
		return idCount <= 1 && typeCount <= 1
	})
	if idCount != 1 || typeCount != 1 {
		return ""
	}
	return id
}

func googleUltraReplayCallFingerprint(item ojson.Result) string {
	if item.Get("type").String() != "function_call" || len(item.Raw) > googleUltraThoughtReplayMaxGroup || !googleUltraReplayUniqueKeys(item, 0) {
		return ""
	}
	id := googleUltraReplayCallID(item.Get("call_id"))
	name, namespace := item.Get("name"), item.Get("namespace")
	if id == "" || name.Type != ojson.String || strings.TrimSpace(name.String()) == "" || (namespace.Exists() && namespace.Type != ojson.String) {
		return ""
	}
	args := item.Get("arguments")
	raw := args.Raw
	if args.Type == ojson.String {
		raw = args.String()
	}
	if len(raw) > googleUltraThoughtReplayMaxGroup || !ojson.Valid(raw) {
		return ""
	}
	object := ojson.Parse(raw)
	if !object.IsObject() || !googleUltraReplayUniqueKeys(object, 0) {
		return ""
	}
	decoder := json.NewDecoder(bytes.NewReader([]byte(raw)))
	decoder.UseNumber()
	var canonical map[string]any
	if errDecode := decoder.Decode(&canonical); errDecode != nil {
		return ""
	}
	return interactionsDigest([]any{id, name.String(), namespace.String(), canonical})
}

// Reject ambiguous argument objects instead of equating duplicate JSON keys.
func googleUltraReplayUniqueKeys(item ojson.Result, depth int) bool {
	if depth > 64 {
		return false
	}
	if !item.IsArray() && !item.IsObject() {
		return true
	}
	valid := true
	keys := make(map[string]struct{})
	item.ForEach(func(key, value ojson.Result) bool {
		if item.IsObject() {
			if _, exists := keys[key.String()]; exists {
				valid = false
				return false
			}
			keys[key.String()] = struct{}{}
		}
		valid = googleUltraReplayUniqueKeys(value, depth+1)
		return valid
	})
	return valid
}

// Restore inserts only missing signed reasoning before an exact, ordered group
// of tool calls answered in the same transcript segment. Explicit reasoning
// always wins, even when the supplied signature is empty or unsupported.
func hasContinuablePreviousID(payload []byte) bool {
	for _, key := range []string{"previous_response_id", "previous_interaction_id"} {
		val := ojson.GetBytesNoCopy(payload, key)
		if !val.Exists() {
			continue
		}
		id := strings.TrimSpace(val.String())
		if id == "" {
			return true
		}
		if _, ok := interactionsresponses.ResolvePreviousResponseID(id); ok {
			return true
		}
	}
	return false
}

func (r *GoogleUltraThoughtReplay) Restore(payload []byte) []byte {
	if r == nil || r.scope == "" || len(payload) == 0 || hasContinuablePreviousID(payload) {
		return payload
	}
	items := ojson.GetBytesNoCopy(payload, "input").Array()
	if len(items) == 0 {
		return payload
	}
	types := make([]string, len(items))
	segments := make([]int, len(items))
	calls := make(map[string]int)
	results := make(map[string]int)
	segment := 0
	for i, item := range items {
		types[i] = item.Get("type").String()
		switch types[i] {
		case "function_call":
			calls[googleUltraReplayCallID(item.Get("call_id"))]++
		case "function_call_output":
			id := googleUltraReplayCallID(item.Get("call_id"))
			if id == "" {
				break
			}
			if googleUltraReplayResultID(item) == "" {
				results[id] = -1
				break
			}
			if _, duplicate := results[id]; duplicate {
				results[id] = -1
			} else {
				results[id] = i
			}
		case "reasoning", "thought":
		default:
			segment++
		}
		segments[i] = segment
	}
	var updated []string
	insertedBytes := 0
	copied := 0
	for i := 0; i < len(items); i++ {
		item := items[i]
		if types[i] != "function_call" || (i > 0 && (types[i-1] == "reasoning" || types[i-1] == "thought")) {
			continue
		}
		fingerprint := googleUltraReplayCallFingerprint(item)
		if fingerprint == "" {
			continue
		}
		entry, ok := r.cache.get(r.scope + ":" + fingerprint)
		if !ok || i+len(entry.calls) > len(items) {
			continue
		}
		match := true
		for j, expected := range entry.calls {
			index := i + j
			call := items[index]
			id := googleUltraReplayCallID(call.Get("call_id"))
			resultIndex, exists := results[id]
			if googleUltraReplayCallFingerprint(call) != expected || calls[id] != 1 || !exists || resultIndex <= index || segments[resultIndex] != segments[index] {
				match = false
				break
			}
		}
		if !match {
			continue
		}
		if entry.bytes > googleUltraThoughtReplayMaxInsert-insertedBytes {
			return payload
		}
		for _, prior := range items[copied:i] {
			updated = append(updated, prior.Raw)
		}
		updated = append(updated, entry.reasoning...)
		insertedBytes += entry.bytes
		copied = i
		i += len(entry.calls) - 1
	}
	if len(updated) == 0 {
		return payload
	}
	for _, rest := range items[copied:] {
		updated = append(updated, rest.Raw)
	}
	doc := ojson.NewDoc(payload)
	if errSet := doc.SetRawBytes("input", JoinRawJSONStrings(updated)); errSet != nil {
		return payload
	}
	return doc.Bytes()
}
