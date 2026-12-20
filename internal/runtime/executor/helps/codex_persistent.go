package helps

import (
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

const (
	codexPersistentTimeLayout = "2006-01-02 15:04:05 UTC"
	codexReminderLayout       = "<current_time_reminder>It is " + codexPersistentTimeLayout + ".</current_time_reminder>"
)

// Apply adds the chosen mode after history replay, before payload rules.
func (turn *CodexPersistentTurn) Apply(ctx context.Context, doc *ojson.Doc, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, countOnly bool) error {
	if turn == nil || doc == nil || doc.Get("generate").Type == ojson.False {
		return nil
	}
	if strings.TrimSpace(doc.Get("previous_response_id").String()) != "" {
		// A bare response ID cannot prove that the parent received our developer context.
		return &cliproxyexecutor.UpstreamWebsocketTurnError{FullContextRequired: true}
	}
	if strings.TrimSpace(ojson.GetBytesNoCopy(req.Payload, "previous_response_id").String()) != "" {
		// Codex HTTP drops the ID and runs with store=false. Never forward a
		// tool result whose parent exists only in the caller's API session.
		return thinking.NewThinkingError(thinking.ErrThinkingNotSupported, "Codex OAuth persistent reasoning requires full input without previous_response_id")
	}
	return persistentClock.apply(ctx, doc, req, opts, turn, countOnly)
}

func (c *codexPersistentClock) apply(ctx context.Context, doc *ojson.Doc, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, turn *CodexPersistentTurn, countOnly bool) error {
	template := turn.template
	input := doc.Get("input")
	if input.Type == ojson.String {
		if err := doc.SetRaw("input", `[{"type":"message","role":"user","content":[{"type":"input_text","text":`+input.Raw+`}]}]`); err != nil {
			return err
		}
		input = doc.Get("input")
	}
	if !input.IsArray() {
		return thinking.NewThinkingErrorWithModel(thinking.ErrThinkingNotSupported, "persistent mode requires full conversation input", req.Model)
	}

	items, history := inspectPersistentHistory(input.Array(), turn)

	now := c.now().UTC()
	var instructions, budget string
	if !history.hasMode || !history.hasBudget {
		instructions, budget = codexPersistentInstructions(turn, doc.Get("tools"))
	}
	if !history.hasBudget {
		cutoff := turn.deadline
		if cutoff.IsZero() {
			key := turn.key(req, opts, items, history.user)
			start, err := c.start(ctx, key, now, codexPersistentCacheTTL, countOnly)
			if err != nil {
				return err
			}
			if !countOnly && turn.callScope != "" {
				turn.started = start
			}
			cutoff = start.Add(codexPersistentBudget)
		}
		deadline := strings.ReplaceAll(template.DeadlineTemplate, "{{ deadline }}", cutoff.Format(codexPersistentTimeLayout))
		budget = "<developer_instructions>" + budget + "</developer_instructions>\n\n" + deadline
	}

	// Keep opaque reasoning, tool items and retained messages byte-for-byte.
	out := make([]string, 0, len(items)+3)
	messages := make(map[int]string, 3)
	add := func(text string) {
		messages[len(out)] = text
		out = append(out, `{"type":"message","role":"developer","content":[{"type":"input_text","text":""}]}`)
	}
	for i := 0; i <= len(items); i++ {
		if !history.hasMode && i == history.prefix {
			add("<persistent_mode>\n" + instructions + "\n</persistent_mode>")
		}
		if !history.hasBudget && i == history.user {
			add(budget)
		}
		if i < len(items) {
			out = append(out, items[i].Raw)
		}
	}
	if !history.hasReminder {
		add(now.Format(codexReminderLayout))
	}
	if err := doc.SetRaw("input", "["+strings.Join(out, ",")+"]"); err != nil {
		return err
	}
	for i, text := range messages {
		if err := doc.Set("input."+strconv.Itoa(i)+".content.0.text", text); err != nil {
			return err
		}
	}
	return nil
}

type persistentHistory struct {
	prefix, user                    int
	hasMode, hasBudget, hasReminder bool
}

func isPersistentFinalAnswer(item ojson.Result) bool {
	return item.Get("role").String() == "assistant" && item.Get("phase").String() != "commentary"
}

func forEachDeveloperText(item ojson.Result, visit func(string)) {
	content := item.Get("content")
	if content.Type == ojson.String {
		visit(strings.TrimSpace(content.String()))
	} else if content.IsArray() {
		content.ForEach(func(_, part ojson.Result) bool {
			visit(strings.TrimSpace(part.Get("text").String()))
			return true
		})
	}
}

func isPersistentModeText(text string) bool {
	return strings.HasPrefix(text, "<persistent_mode>") && strings.HasSuffix(text, "</persistent_mode>")
}

// Only standalone reminders in CPA's timestamp format are safe to replace.
func isGeneratedTimeReminder(item ojson.Result) bool {
	content := item.Get("content")
	if content.IsArray() {
		if content.Get("#").Int() != 1 || content.Get("0.type").String() != "input_text" {
			return false
		}
		content = content.Get("0.text")
	}
	if content.Type != ojson.String || !strings.HasPrefix(content.String(), "<current_time_reminder>It is ") {
		return false
	}
	_, err := time.Parse(codexReminderLayout, content.String())
	return err == nil
}

func inspectPersistentHistory(items []ojson.Result, turn *CodexPersistentTurn) ([]ojson.Result, persistentHistory) {
	template := turn.template
	history := persistentHistory{user: -1}
	before, after, _ := strings.Cut(template.DeadlineTemplate, "{{ deadline }}")
	pendingBudget, newTurn := false, true
	kept := items[:0]
	for _, item := range items {
		role := item.Get("role").String()
		if role == "developer" && isGeneratedTimeReminder(item) {
			continue
		}
		i := len(kept)
		kept = append(kept, item)
		history.hasReminder = false
		if i == history.prefix && (role == "developer" || role == "system") {
			history.prefix++
		}
		if isPersistentFinalAnswer(item) {
			newTurn = true
		}
		// SDK mid-turn instructions share the first user's deadline until a final answer.
		if role == "user" && newTurn {
			history.user = i
			history.hasBudget, pendingBudget, newTurn = pendingBudget, false, false
		}
		if role != "developer" {
			continue
		}
		forEachDeveloperText(item, func(part string) {
			if isPersistentModeText(part) {
				history.hasMode = true
			}
			if strings.HasPrefix(part, "<developer_instructions>") && strings.Contains(part, "</developer_instructions>\n\n"+before) && strings.HasSuffix(part, after) {
				// Before the first user it belongs to the next turn; otherwise it is a late budget for the open turn.
				if newTurn {
					pendingBudget = true
				} else {
					history.hasBudget = true
				}
			}
			if strings.HasPrefix(part, "<current_time_reminder>") && strings.HasSuffix(part, "</current_time_reminder>") {
				history.hasReminder = true
			}
		})
	}
	if history.user < 0 {
		history.user = history.prefix
	}
	history.hasBudget = history.hasBudget || pendingBudget
	return kept, history
}

// Adapt the Codex client's UI-specific instructions to the tools actually supplied by the caller.
func codexPersistentInstructions(turn *CodexPersistentTurn, tools ojson.Result) (string, string) {
	template := turn.template
	names := make(map[string]bool)
	tools.ForEach(func(_, tool ojson.Result) bool {
		names[tool.Get("name").String()] = true
		return true
	})
	asyncTool := "the client's progress channel"
	if names["send_message_to_user_async"] {
		asyncTool = "`send_message_to_user_async`"
	}
	instructions := strings.NewReplacer(
		"{{ approval_request_channel }}", "",
		"{{ async_message_tool }}", asyncTool,
		"`functions.send_message_to_user_async`", asyncTool,
	).Replace(template.Instructions)
	var paragraphs []string
	for paragraph := range strings.SplitSeq(instructions, "\n\n") {
		if !names["update_up_next"] && strings.Contains(paragraph, "update_up_next") {
			continue
		}
		if strings.HasPrefix(paragraph, "The system-provided deadline refreshes") {
			paragraph = "The current turn has a fixed 24-hour deadline, including time spent waiting for tools. Mid-turn instructions keep the same deadline."
		}
		paragraphs = append(paragraphs, paragraph)
	}
	instructions = strings.Join(paragraphs, "\n\n")
	budget := template.BudgetInstructions
	if !names["clock.curr_time"] {
		budget = strings.ReplaceAll(budget, "clock.curr_time", "the latest UTC time reminder")
	}
	return instructions, budget
}
