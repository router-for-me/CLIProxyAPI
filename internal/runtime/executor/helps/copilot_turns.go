package helps

import (
	"slices"
	"strings"
	"sync/atomic"

	"github.com/MoeForge/moego/ojson"
	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/cache"
	translatorcommon "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/common"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

// CopilotTurnInput distinguishes real user turns from user envelopes carrying
// only tool results. Its digest is from the inbound transcript, before protocol
// translation, cache breakpoints, or payload rules can change the history.
type CopilotTurnInput struct {
	Initiator       string
	history         uuid.UUID
	chatIssuedIDs   map[string]string // Rewritten Chat ID -> the ID actually issued by the model.
	chatWireIDs     []string
	chatRelays      []uuid.UUID // Exact messages generated from the last batch, before user payload rules.
	toolResultIDs   []string    // Call IDs referenced by the current tool results, before translation reorders them.
	systemReminders []string    // Source system messages that Chat may relay after those results.
	users           []copilotAutoUser
	transcript      uuid.UUID
	previous        string
}

// Auto infers Gemini roles during both selection and inference. Only selection
// needs to collect the full user history and look up the originating tool turn.
type CopilotTurnMode uint8

const (
	CopilotFixedModel CopilotTurnMode = iota
	CopilotAutoInference
	copilotAutoSelection
)

func ParseCopilotTurnInput(source []byte, format translator.Format, mode CopilotTurnMode) CopilotTurnInput {
	root := ojson.ParseBytes(source)
	path := "messages"
	responses := format == translator.FormatOpenAIResponse || format == translator.FormatCodex
	switch format {
	case translator.FormatGemini:
		path = "contents"
	case translator.FormatOpenAIResponse, translator.FormatCodex, translator.FormatInteractions:
		path = "input"
	}
	seq := root.Get(path)
	turn := CopilotTurnInput{Initiator: "user"}
	collectHistory := mode == copilotAutoSelection
	if collectHistory {
		turn.previous = root.Get("previous_response_id").String()
		turn.transcript = uuid.NewSHA1(uuid.Nil, []byte(seq.Raw))
	}
	if seq.Type == ojson.String {
		turn.history = uuid.NewSHA1(uuid.Nil, []byte(seq.String()))
		if collectHistory {
			turn.users = []copilotAutoUser{{text: strings.Clone(seq.String()), key: turn.history, digest: uuid.NewSHA1(uuid.Nil, turn.history[:])}}
		}
		return turn
	}
	var userDigest uuid.UUID
	var previousGeminiRole string
	for i, msg := range seq.Array() {
		role := msg.Get("role").String()
		content := msg.Get("content")
		if role == "system" || role == "developer" {
			if format == translator.FormatClaude && role == "system" {
				if reminder, ok := translatorcommon.ClaudeMessageSystemReminderText(content); ok {
					turn.systemReminders = append(turn.systemReminders, reminder)
				}
			}
			continue
		}
		switch format {
		case translator.FormatGemini:
			content = msg.Get("parts")
			if mode != CopilotFixedModel {
				role = translatorcommon.NormalizeGeminiTurnRole(role, content, previousGeminiRole)
				previousGeminiRole = role
			} else if role == "" {
				role = "user"
			}
		case translator.FormatInteractions:
			switch msg.Get("type").String() {
			case "function_result":
				turn.Initiator = "agent"
				turn.toolResultIDs = append(turn.toolResultIDs, msg.Get("call_id").String())
				continue
			case "function_call", "model_output":
				role = "assistant"
			default:
				if role == "" {
					role = "user"
				}
			}
		}
		turn.Initiator = "agent"
		if format == translator.FormatOpenAI && role == "tool" {
			turn.toolResultIDs = append(turn.toolResultIDs, msg.Get("tool_call_id").String())
			continue
		}
		if responses && isCopilotCallOutput(msg) {
			turn.toolResultIDs = append(turn.toolResultIDs, translatorcommon.ExtractResponsesCallID(msg))
			continue
		}
		if role != "user" {
			turn.toolResultIDs, turn.systemReminders = nil, nil
			continue
		}
		var result, user bool
		var onlyText ojson.Result
		var text strings.Builder
		var image bool
		parts := content.Array()
		for _, part := range parts {
			switch {
			case part.Get("type").String() == "tool_result":
				result = true
				if format == translator.FormatClaude {
					turn.toolResultIDs = append(turn.toolResultIDs, part.Get("tool_use_id").String())
				}
			case translatorcommon.GeminiPartFunctionResponse(part).Exists():
				result = true
				if collectHistory && format == translator.FormatGemini {
					response := translatorcommon.GeminiPartFunctionResponse(part)
					id, _ := copilotGeminiToolID(response)
					turn.toolResultIDs = append(turn.toolResultIDs, id)
				}
			case part.Get("text").Exists():
				partText := part.Get("text")
				user = user || partText.String() != ""
				if len(parts) == 1 {
					onlyText = partText
				}
				if collectHistory && !part.Get("thought").Bool() {
					text.WriteString(partText.String())
				}
			default:
				user = true
				if collectHistory {
					switch part.Get("type").String() {
					case "image", "image_url", "input_image":
						image = true
					default:
						for _, field := range []string{"inlineData", "inline_data", "fileData", "file_data"} {
							media := part.Get(field)
							mimeType := media.Get("mimeType").String()
							if mimeType == "" {
								mimeType = media.Get("mime_type").String()
							}
							if kind, _, ok := strings.Cut(mimeType, "/"); ok && strings.EqualFold(kind, "image") {
								image = true
								break
							}
						}
					}
				}
			}
		}
		if result && !user {
			continue
		}
		turn.toolResultIDs, turn.systemReminders = nil, nil
		turn.Initiator = "user"
		// Hash user inputs in order. A call ID alone is not unique, and a
		// session-wide "latest turn" would misattribute interleaved branches.
		value := content.Raw
		switch {
		case content.Type == ojson.String:
			value = content.String()
		case onlyText.Type == ojson.String:
			value = onlyText.String()
		case !content.Exists():
			value = msg.Raw
		}
		turn.history = uuid.NewSHA1(turn.history, []byte(value))
		if collectHistory {
			if content.Type == ojson.String {
				text.WriteString(content.String())
			}
			key := uuid.NewSHA1(uuid.Nil, []byte(value))
			userDigest = uuid.NewSHA1(userDigest, key[:])
			turn.users = append(turn.users, copilotAutoUser{text: text.String(), image: image, key: key, digest: userDigest, index: i})
		}
	}
	return turn
}

func isCopilotCallOutput(msg ojson.Result) bool {
	switch msg.Get("type").String() {
	case "function_call_output", "custom_tool_call_output":
		return true
	case util.ResponsesToolSearchOutputType:
		return util.IsResponsesClientToolSearchItem(msg)
	}
	return false
}

// Inspect only the trailing batch on the final wire. Never walk across a new
// user turn looking for a convenient tool ID. Compare both sides because a
// translator or payload rule may have dropped, inserted, or reordered results.
func (input CopilotTurnInput) wireCalls(format translator.Format, seq ojson.Result) ([]string, bool) {
	items := seq.Array()
	reminders, relays := input.systemReminders, input.chatRelays
	var ids []string
scan:
	for i := len(items) - 1; i >= 0; i-- {
		msg := items[i]
		content := msg.Get("content")
		switch format {
		case translator.FormatOpenAI:
			if msg.Get("role").String() == "user" && len(ids) == 0 {
				if n := len(reminders); n > 0 && ((content.Type == ojson.String && content.String() == reminders[n-1]) || (content.Get("#").Int() == 1 && content.Get("0.type").String() == "text" && content.Get("0.text").String() == reminders[n-1])) {
					reminders = reminders[:n-1]
					continue
				}
				if n := len(relays); n > 0 && uuid.NewSHA1(uuid.Nil, []byte(msg.Raw)) == relays[n-1] {
					relays = relays[:n-1]
					continue
				}
			}
			if msg.Get("role").String() != "tool" {
				break scan
			}
			ids = append(ids, msg.Get("tool_call_id").String())
		case translator.FormatClaude:
			if msg.Get("role").String() != "user" || !content.IsArray() {
				break scan
			}
			var batch []string
			for _, p := range content.Array() {
				if p.Get("type").String() != "tool_result" {
					break scan
				}
				batch = append(batch, p.Get("tool_use_id").String())
			}
			if len(batch) == 0 {
				break scan
			}
			ids = append(ids, batch...)
		case translator.FormatOpenAIResponse:
			if !isCopilotCallOutput(msg) {
				break scan
			}
			ids = append(ids, translatorcommon.ExtractResponsesCallID(msg))
		default:
			break scan
		}
	}
	slices.Sort(ids)
	if format == translator.FormatOpenAI && len(input.chatIssuedIDs) > 0 {
		if !slices.Equal(ids, input.chatWireIDs) {
			return nil, false
		}
		for i, id := range ids {
			if orig := input.chatIssuedIDs[id]; orig != "" {
				ids[i] = orig
			}
		}
		slices.Sort(ids)
	}
	for i, id := range ids {
		if id == "" || (i > 0 && ids[i-1] == id) {
			return nil, false
		}
	}
	if len(input.toolResultIDs) > 0 {
		want := slices.Clone(input.toolResultIDs)
		slices.Sort(want)
		if !slices.Equal(ids, want) {
			return nil, false
		}
	}
	return ids, true
}

// CopilotTurnLinks binds upstream-issued tool calls and response IDs to their
// originating turn. A session can have several pending tool calls or branches;
// its most recent request is not necessarily the parent of a continuation.
type CopilotTurnLinks struct {
	journal *copilotReplayJournal
	links   *cache.BoundedLRU[uuid.UUID, *copilotTurnLink]
	replay  map[string]*cache.BoundedLRU[uuid.UUID, *copilotLocalReplay]
}

type copilotTurnLink struct {
	turn      CopilotTurn
	ambiguous atomic.Bool
}

func NewCopilotTurnLinks() *CopilotTurnLinks {
	replay := make(map[string]*cache.BoundedLRU[uuid.UUID, *copilotLocalReplay], 3)
	for _, kind := range []string{chatReplay, responsesReplay, messagesReplay} {
		replay[kind] = cache.NewBoundedLRU[uuid.UUID, *copilotLocalReplay](512, nil)
	}
	return &CopilotTurnLinks{links: cache.NewBoundedLRU[uuid.UUID, *copilotTurnLink](4096, nil), replay: replay}
}

type CopilotTurn struct {
	scope, session, interaction, task, history uuid.UUID
}

// Both parent links and private replay data use the same account/caller/session namespace.
func copilotSessionScope(authID string, opts cliproxyexecutor.Options) (uuid.UUID, bool) {
	caller := metadataString(opts.Metadata, cliproxyexecutor.CallerScopeMetadataKey)
	sessionID := metadataString(opts.Metadata, cliproxyexecutor.CanonicalSessionIDMetadataKey)
	if sessionID == "" {
		sessionID = metadataString(opts.Metadata, cliproxyexecutor.ExecutionSessionMetadataKey)
	}
	scope := uuid.NewSHA1(uuid.NameSpaceURL, []byte(authID+"\x00"+caller+"\x00"+sessionID))
	if sessionID != "" {
		return scope, true
	}
	if derived := DerivedSessionID(opts.Metadata); derived != "" {
		return uuid.NewSHA1(scope, []byte(derived)), true
	}
	return scope, false
}

func (c *CopilotTurnLinks) Resolve(authID string, input CopilotTurnInput, opts cliproxyexecutor.Options, format translator.Format, body ojson.Result) CopilotTurn {
	scope, stable := copilotSessionScope(authID, opts)
	if input.Initiator == "agent" {
		path := "messages"
		if format == translator.FormatOpenAIResponse {
			path = "input"
		}
		if ids, valid := input.wireCalls(format, body.Get(path)); valid {
			previous := ""
			if format == translator.FormatOpenAIResponse {
				previous = body.Get("previous_response_id").String()
			}
			if turn, ok := c.turnForCalls(scope, input.history, ids, previous); ok {
				return turn
			}
		}
	}
	session := scope
	if !stable {
		session = uuid.New()
	}
	return CopilotTurn{scope: scope, session: session, history: input.history, interaction: uuid.New(), task: uuid.New()}
}

// A known previous response can cover a cache miss, but cannot override a
// conflicting or ambiguous call. Without that anchor every ID must resolve.
func (c *CopilotTurnLinks) turnForCalls(scope, history uuid.UUID, ids []string, previous string) (CopilotTurn, bool) {
	turn, err := resolveCopilotParent(history, ids, previous, func(kind, id string, history uuid.UUID) (CopilotTurn, bool, error) {
		link, ok := c.links.Get(copilotTurnLinkKey(scope, kind, id, history))
		if !ok {
			return CopilotTurn{}, false, nil
		}
		if link.ambiguous.Load() {
			return CopilotTurn{}, false, errCopilotTurnAmbiguous
		}
		return link.turn, true, nil
	})
	return turn, err == nil && turn.interaction != uuid.Nil
}

func copilotTurnLinkKey(scope uuid.UUID, kind, id string, history uuid.UUID) uuid.UUID {
	key := uuid.NewSHA1(scope, []byte(kind+id))
	if history != uuid.Nil {
		key = uuid.NewSHA1(key, history[:])
	}
	return key
}

// Publish and resolve a call under its branch first, then under the unqualified ID.
func copilotLinkHistories(kind string, history uuid.UUID) []uuid.UUID {
	if kind == "call:" && history != uuid.Nil {
		return []uuid.UUID{history, uuid.Nil}
	}
	return []uuid.UUID{uuid.Nil}
}

func resolveCopilotParent[T comparable](history uuid.UUID, ids []string, previous string, lookup func(string, string, uuid.UUID) (T, bool, error)) (T, error) {
	var parent, zero T
	explicit := false
	if previous != "" {
		var err error
		if parent, explicit, err = lookup("response:", previous, uuid.Nil); err != nil {
			return zero, err
		}
	}
	for _, id := range ids {
		if id == "" {
			return zero, nil
		}
		var link T
		var found bool
		var err error
		for _, branch := range copilotLinkHistories("call:", history) {
			link, found, err = lookup("call:", id, branch)
			if err != nil {
				return zero, err
			}
			if found {
				break
			}
		}
		if !found && explicit {
			continue
		}
		if !found {
			return zero, nil
		}
		if parent != zero && parent != link {
			return zero, errCopilotTurnAmbiguous
		}
		parent = link
	}
	return parent, nil
}

// Observe uses the same wire protocol as Resolve, before translating IDs back
// to the caller. Only opaque, scoped identifiers are retained, never payloads.
func (c *CopilotTurnLinks) Observe(turn CopilotTurn, format translator.Format, root ojson.Result) bool {
	var observed bool
	copilotOutputIDs(format, root, func(kind, id string) {
		if id == "" {
			return
		}
		observed = true
		for _, history := range copilotLinkHistories(kind, turn.history) {
			key := copilotTurnLinkKey(turn.scope, kind, id, history)
			link := c.links.GetOrAdd(key, func() *copilotTurnLink { return &copilotTurnLink{turn: turn} })
			if link.turn != turn {
				link.ambiguous.Store(true)
			}
		}
	})
	return observed
}

func copilotOutputIDs(format translator.Format, root ojson.Result, bind func(string, string)) {
	switch format {
	case translator.FormatOpenAI:
		for _, choice := range root.Get("choices").Array() {
			message := choice.Get("delta")
			if !message.Exists() {
				message = choice.Get("message")
			}
			for _, call := range message.Get("tool_calls").Array() {
				bind("call:", call.Get("id").String())
			}
		}
	case translator.FormatClaude:
		if block := root.Get("content_block"); block.Get("type").String() == "tool_use" {
			bind("call:", block.Get("id").String())
		}
		for _, block := range root.Get("content").Array() {
			if block.Get("type").String() == "tool_use" {
				bind("call:", block.Get("id").String())
			}
		}
	case translator.FormatOpenAIResponse, translator.FormatCodex:
		switch root.Get("type").String() {
		case "response.output_item.added", "response.output_item.done":
			bind("call:", root.Get("item.call_id").String())
			bind("item:", root.Get("item.id").String())
			return
		case "response.completed", "response.incomplete":
			root = root.Get("response")
		case "": // Non-streaming response object.
		default:
			return
		}
		bind("response:", root.Get("id").String())
		for _, item := range root.Get("output").Array() {
			bind("call:", item.Get("call_id").String())
			bind("item:", item.Get("id").String())
		}
	case translator.FormatGemini:
		for _, candidate := range root.Get("candidates").Array() {
			for _, part := range candidate.Get("content.parts").Array() {
				id, _ := copilotGeminiToolID(translatorcommon.GeminiPartFunctionCall(part))
				bind("call:", id)
			}
		}
	}
}
