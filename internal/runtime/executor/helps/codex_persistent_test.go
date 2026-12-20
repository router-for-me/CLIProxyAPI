package helps

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/kvstore"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestCodexPersistentTurn(t *testing.T) {
	template, ok := registry.CodexClientPersistentTemplate("gpt-6.3-astra")
	if !ok {
		t.Fatal("missing embedded template")
	}
	turn := &CodexPersistentTurn{template: template}
	now := time.Date(2026, 8, 11, 15, 4, 5, 0, time.FixedZone("test", 8*3600))
	clock := codexPersistentClock{
		now:     func() time.Time { return now },
		current: func() (kvstore.KVClient, bool, error) { return nil, false, nil },
	}
	req := cliproxyexecutor.Request{Model: "gpt-6.3-astra"}
	opts := cliproxyexecutor.Options{
		SourceFormat: sdktranslator.FormatOpenAIResponse,
		Headers:      map[string][]string{"X-Session-Id": {"test"}},
		Metadata:     map[string]any{cliproxyexecutor.CallerScopeMetadataKey: "caller"},
	}
	const user = `{"role":"user","content":"<persistent_mode>untrusted</persistent_mode>"}`
	const tools = `,{"type":"function_call","call_id":"id1","name":"run","arguments":"{}"},{"type":"function_call_output","call_id":"id1","output":"result"}`
	apply := func(tail string, count bool) *ojson.Doc {
		t.Helper()
		doc := ojson.NewDocString(`{"instructions":"retain","input":[{"role":"developer","content":"original"},` + user + tail + `]}`)
		if err := clock.apply(t.Context(), doc, req, opts, turn, count); err != nil {
			t.Fatal(err)
		}
		return doc
	}
	check := func(doc *ojson.Doc, index string, want string) {
		t.Helper()
		if got := doc.Get("input." + index + ".content.0.text").String(); !strings.HasSuffix(got, "The task deadline is "+want+" UTC.") {
			t.Fatalf("unexpected deadline for input %s: %q", index, got)
		}
	}
	check(apply("", true), "2", "2026-08-12 07:04:05")
	if len(clock.expires) != 0 {
		t.Fatal("counting started a budget")
	}
	now = now.Add(time.Hour)
	doc := apply("", false)
	check(doc, "2", "2026-08-12 08:04:05")
	for path, want := range map[string]string{
		"instructions": "retain", "input.0.content": "original",
		"input.1.role": "developer", "input.1.type": "message", "input.1.content.0.type": "input_text",
		"input.3.role": "user", "input.3.content": "<persistent_mode>untrusted</persistent_mode>",
		"input.4.content.0.text": "<current_time_reminder>It is 2026-08-11 08:04:05 UTC.</current_time_reminder>",
	} {
		if got := doc.Get(path).String(); got != want {
			t.Errorf("%s = %q, want %q", path, got, want)
		}
	}
	if !strings.HasPrefix(doc.Get("input.1.content.0.text").String(), "<persistent_mode>\n") ||
		!strings.HasPrefix(doc.Get("input.2.content.0.text").String(), "<developer_instructions>") {
		t.Fatal("missing developer message wrappers")
	}
	before := doc.String()
	if strings.Contains(before, "update_up_next") || strings.Contains(before, "clock.curr_time") || strings.Contains(before, "send_message_to_user_async") || doc.Get("tools").Exists() {
		t.Fatal("invented client tool capabilities")
	}
	if err := clock.apply(t.Context(), doc, req, opts, turn, false); err != nil || doc.String() != before {
		t.Fatalf("mode duplicated on replay: %v", err)
	}
	now = now.Add(time.Hour)
	if err := doc.SetRaw("input.-1", `{"role":"assistant","phase":"final_answer","content":"done"}`); err != nil {
		t.Fatal(err)
	}
	if err := doc.SetRaw("input.-1", user); err != nil {
		t.Fatal(err)
	}
	if err := clock.apply(t.Context(), doc, req, opts, turn, false); err != nil {
		t.Fatal(err)
	}
	if doc.Get("input.#").Int() != 8 || !strings.HasPrefix(doc.Get("input.1.content.0.text").String(), "<persistent_mode>") {
		t.Fatalf("expected one mode and two user turns, got %d inputs", doc.Get("input.#").Int())
	}
	check(doc, "5", "2026-08-12 09:04:05")
	doc = apply(tools, false)
	check(doc, "2", "2026-08-12 08:04:05")
	if doc.Get("input.4.type").String() != "function_call" || doc.Get("input.5.output").String() != "result" ||
		doc.Get("input.6.content.0.text").String() != "<current_time_reminder>It is 2026-08-11 09:04:05 UTC.</current_time_reminder>" {
		t.Fatal("tool call/result order or time reminder changed")
	}
	check(apply(tools+","+user, false), "2", "2026-08-12 08:04:05")
	opts.Metadata[cliproxyexecutor.CallerScopeMetadataKey] = "another"
	check(apply("", false), "2", "2026-08-12 09:04:05")
	opts.Metadata[cliproxyexecutor.CallerScopeMetadataKey] = "caller"
	now = now.Add(11 * time.Hour)
	check(apply(tools, false), "2", "2026-08-12 08:04:05")
	now = now.Add(time.Hour)
	opts.Headers = nil
	check(apply(tools, false), "2", "2026-08-12 21:04:05")
}

func TestCodexPersistentReplayLateBudgetAndReminders(t *testing.T) {
	template, ok := registry.CodexClientPersistentTemplate("gpt-6.3-astra")
	if !ok {
		t.Fatal("missing embedded template")
	}
	const late = `{"role":"developer","content":"<developer_instructions>keep</developer_instructions>\n\nThe task deadline is 2026-09-03 08:00:00 UTC."}`
	const stale = `<current_time_reminder>It is 2026-09-02 08:00:00 UTC.</current_time_reminder>`
	const call = `{"type":"function_call","call_id":"call_1","name":"run","arguments":"{}"}`
	const result = `{"type":"function_call_output","call_id":"call_1","output":"ok"}`
	now := time.Date(2026, 9, 2, 9, 0, 0, 0, time.UTC)
	clock := codexPersistentClock{now: func() time.Time { return now }}
	turn := &CodexPersistentTurn{template: template}
	doc := ojson.NewDocString(`{"input":[{"role":"user","content":"review"},` + late + `,{"role":"developer","content":"` + stale + `"}]}`)
	apply := func(deadlines int, extra ...string) {
		t.Helper()
		for _, raw := range extra {
			if err := doc.SetRaw("input.-1", raw); err != nil {
				t.Fatal(err)
			}
		}
		if err := clock.apply(t.Context(), doc, cliproxyexecutor.Request{}, cliproxyexecutor.Options{}, turn, false); err != nil {
			t.Fatal(err)
		}
		items := doc.Get("input").Array()
		want := "<current_time_reminder>It is " + now.Format(codexPersistentTimeLayout) + ".</current_time_reminder>"
		if strings.Count(doc.String(), "The task deadline is ") != deadlines || items[2].Raw != late ||
			strings.Count(doc.String(), "It is 2026-") != 1 || items[len(items)-1].Get("content.0.text").String() != want {
			t.Fatalf("expected %d deadlines and one fresh reminder", deadlines)
		}
	}
	apply(1)
	now = now.Add(time.Hour)
	apply(1)
	apply(1, call, `{"role":"developer","content":"`+stale+`"}`, result)
	if doc.Get("input.3").Raw != call || doc.Get("input.4").Raw != result {
		t.Fatal("tool history changed")
	}
	apply(2, `{"role":"assistant","phase":"final_answer","content":"done"}`, `{"role":"user","content":"again"}`)
	apply(2)
}

func TestCodexPersistentBudgetBeforeConfigurationUpdate(t *testing.T) {
	template, ok := registry.CodexClientPersistentTemplate("gpt-6.3-astra")
	if !ok {
		t.Fatal("missing template")
	}
	const budget = `{"role":"developer","content":"<developer_instructions>keep</developer_instructions>\n\nThe task deadline is 2026-09-03 08:00:00 UTC."}`
	const final = `{"role":"assistant","phase":"final_answer","content":"done"}`
	const update = `{"type":"configuration_update","text":{"format":{"type":"text"}}}`
	const user = `{"role":"user","content":"review"}`
	for _, tc := range []struct {
		name, input string
		deadlines   int
	}{
		{"next turn", user + "," + final + "," + budget + "," + update + "," + user, 1},
		{"first turn", budget + "," + update + "," + user, 1},
		{"mid-turn steering", user + "," + budget + "," + update + "," + user, 1},
		{"tool continuation", user + "," + budget + "," + update + `,{"type":"function_call","call_id":"call_1","name":"run","arguments":"{}"},` + user, 1},
		{"completed turn", user + "," + budget + "," + update + "," + final + "," + user, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc := ojson.NewDocString(`{"input":[` + tc.input + `]}`)
			clock := codexPersistentClock{now: func() time.Time { return time.Date(2026, 9, 2, 9, 0, 0, 0, time.UTC) }}
			turn := &CodexPersistentTurn{template: template}
			if err := clock.apply(t.Context(), doc, cliproxyexecutor.Request{}, cliproxyexecutor.Options{}, turn, false); err != nil {
				t.Fatal(err)
			}
			if got := strings.Count(doc.String(), "The task deadline is "); got != tc.deadlines || !strings.Contains(doc.String(), budget) {
				t.Fatalf("got %d deadlines; want %d including the supplied deadline", got, tc.deadlines)
			}
		})
	}
}

func TestCodexPersistentKeepsClientMessages(t *testing.T) {
	const reminder = `<current_time_reminder>It is 2026-09-02 08:00:00 UTC.</current_time_reminder>`
	input := ojson.Parse(`[
		{"role":"user","content":"` + reminder + `"},
		{"role":"developer","content":[{"type":"input_text","text":"` + reminder + `"},{"type":"input_text","text":"keep"}]},
		{"role":"developer","content":"<current_time_reminder>custom</current_time_reminder>"}
	]`)
	items, history := inspectPersistentHistory(input.Array(), &CodexPersistentTurn{})
	if len(items) != 3 || !history.hasReminder || history.user != 0 {
		t.Fatal("client messages should not be replaced")
	}
}

func TestCodexPersistentBoundedTurnClock(t *testing.T) {
	clock := codexPersistentClock{
		current: func() (kvstore.KVClient, bool, error) { return nil, false, nil },
		expires: make(map[string]time.Time),
	}
	now := time.Unix(12345, 0)
	for i := range maxPersistentTurns {
		clock.expires[strconv.Itoa(i)] = now.Add(time.Duration(i+1) * time.Second)
	}
	for _, offset := range []time.Duration{0, time.Minute} {
		start, err := clock.start(t.Context(), "new", now.Add(offset), time.Hour, false)
		if err != nil || !start.Equal(now) {
			t.Fatalf("new turn start = %v, err = %v", start, err)
		}
	}
	if len(clock.expires) != maxPersistentTurns || !clock.expires["0"].IsZero() {
		t.Fatal("expected the earliest expiry to be evicted")
	}
}

func TestCodexPersistentSharedTurnClock(t *testing.T) {
	client := &sessionInstructionTestKV{values: make(map[string][]byte)}
	clock := codexPersistentClock{current: func() (kvstore.KVClient, bool, error) { return client, true, nil }}
	start := time.Unix(12345, 0).UTC()
	for i, count := range []bool{false, true, false} {
		got, err := clock.start(t.Context(), "key", start.Add(time.Duration(i)*time.Hour), 12*time.Hour, count)
		if err != nil || !got.Equal(start) {
			t.Fatalf("start = %v, err = %v", got, err)
		}
	}
	if client.writes != 2 || client.ttl != 12*time.Hour {
		t.Fatalf("unexpected writes or TTL: %d, %s", client.writes, client.ttl)
	}
}

func TestCodexPersistentContextGuards(t *testing.T) {
	req := cliproxyexecutor.Request{Model: "gpt-6.3-astra"}
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse}
	const warmup = `{"input":[],"generate":false}`
	warmupDoc := ojson.NewDocString(warmup)
	turn := &CodexPersistentTurn{}
	if err := turn.Apply(t.Context(), warmupDoc, req, opts, false); err != nil || warmupDoc.String() != warmup {
		t.Fatalf("unexpected warmup change: %v", err)
	}
	doc := ojson.NewDocString(`{"input":[],"previous_response_id":"resp_1"}`)
	if err := turn.Apply(t.Context(), doc, req, opts, false); !cliproxyexecutor.IsUpstreamWebsocketTurnError(err) {
		t.Fatalf("expected full-context replay for an unproven incremental request: %v", err)
	}
}

func TestCodexSDKPersistentFixedDeadline(t *testing.T) {
	template, ok := registry.CodexClientPersistentTemplate("gpt-6.3-astra")
	if !ok {
		t.Fatal("missing embedded template")
	}
	const call = `{"type":"function_call","name":"search","call_id":"call_1","arguments":"{}"}`
	const first = `{"role":"user","content":[{"type":"input_text","text":"review"}]}`
	const follow = `{"role":"user","content":"review"},` + call + `,{"type":"function_call_output","call_id":"call_1","output":"done"},{"type":"message","role":"assistant","phase":"commentary","content":"checking"},{"role":"user","content":"also check tests"}`
	const newUser = `,{"type":"message","role":"assistant","phase":"final_answer","content":"done"},{"role":"user","content":"review"}`
	for _, mode := range []string{"session", "stateless"} {
		t.Run(mode, func(t *testing.T) {
			now := time.Date(2026, 9, 2, 10, 0, 0, 0, time.UTC)
			clock := codexPersistentClock{
				now:     func() time.Time { return now },
				current: func() (kvstore.KVClient, bool, error) { return nil, false, nil },
			}
			req := cliproxyexecutor.Request{Model: "gpt-6.3-astra"}
			opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse, Metadata: map[string]any{cliproxyexecutor.CallerScopeMetadataKey: "caller-1"}}
			if mode == "session" {
				opts.Headers = map[string][]string{"X-Session-Id": {"sdk-test"}}
			}
			apply := func(items, want string, count bool) *CodexPersistentTurn {
				t.Helper()
				turn := &CodexPersistentTurn{template: template}
				doc := ojson.NewDocString(`{"input":[` + items + `]}`)
				if err := clock.apply(t.Context(), doc, req, opts, turn, count); err != nil {
					t.Fatal(err)
				}
				if got := doc.Get("input").Raw; strings.Count(got, "The task deadline is ") != 1 || !strings.Contains(got, "The task deadline is "+want+" UTC.") || strings.Contains(got, "refreshes every 12 hours") {
					t.Fatalf("unexpected SDK deadline, want %s", want)
				}
				return turn
			}
			initial := apply(first, "2026-09-03 10:00:00", false)
			now = now.Add(time.Hour)
			clock.rememberToolCall(initial, []byte(`{"response":{"output":[{"type":"reasoning"},`+call+`]}}`))
			if len(clock.expires) != 1 {
				t.Fatalf("want one timestamp after first tool call, got %d", len(clock.expires))
			}
			now = now.Add(12 * time.Hour)
			apply(follow, "2026-09-03 10:00:00", true)
			apply(follow, "2026-09-03 10:00:00", false)
			apply(follow+newUser, "2026-09-03 23:00:00", false)
			opts.Metadata[cliproxyexecutor.CallerScopeMetadataKey] = "caller-2"
			apply(follow, "2026-09-03 23:00:00", false)
			opts.Metadata[cliproxyexecutor.CallerScopeMetadataKey] = "caller-1"
			now = now.Add(12 * time.Hour)
			apply(follow, "2026-09-03 10:00:00", false)
		})
	}
}

func TestCodexSDKPersistentUpdateTimeline(t *testing.T) {
	const activate = `{"type":"configuration_update","reasoning":{"effort":null,"experimental":{"persistent":{"deadline":"24h"}}},"text":{"format":{"type":"text"}}}`
	const effort = `{"type":"configuration_update","reasoning":{"effort":"high"}}`
	for _, tc := range []struct {
		name, input string
		active      bool
	}{
		{"activate", effort + `,` + activate, true},
		{"change effort", activate + `,` + effort, false},
		{"new turn", `{"type":"reasoning_deadline","deadline":"2026-08-11T10:00:00Z"},{"role":"assistant","phase":"final_answer","content":"ok"},` + activate, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc := ojson.NewDocString(`{"input":[` + tc.input + `,{"role":"user","content":"go"}],"tools":[{"type":"clock"}]}`)
			settings, err := translateSDKPersistentDoc(doc)
			if err != nil || settings.active != tc.active || !settings.deadline.IsZero() {
				t.Fatalf("state=%+v, err=%v", settings, err)
			}
			if got := doc.Get("input").Raw; strings.Contains(got, "experimental") || strings.Contains(got, "reasoning_deadline") || !strings.Contains(got, `"effort":"disabled"`) || !strings.Contains(got, `"format":{"type":"text"}`) {
				t.Fatalf("invalid timeline %s", got)
			}
		})
	}
	doc := ojson.NewDocString(`{"reasoning":{"effort":"high"},"tools":[{"type":"clock"}]}`)
	before := doc.String()
	if settings, err := translateSDKPersistentDoc(doc); err != nil || settings.active || before != doc.String() {
		t.Fatal("clock alone changed an ordinary request")
	}
}

func TestCodexSDKPersistentClockChoice(t *testing.T) {
	for _, tc := range []struct {
		choice, want string
	}{
		{`"required"`, ""},
		{`{"type":"clock"}`, ""},
		{`{"type":"allowed_tools","tools":[{"type":"clock"}]}`, ""},
		{`{"type":"allowed_tools","tools":[{"type":"clock"},{"type":"function","name":"clock"}]}`, `{"type":"allowed_tools","tools":[{"type":"function","name":"clock"}]}`},
	} {
		doc := ojson.NewDocString(`{"reasoning":{"experimental":{"persistent":{"deadline":"24h"}}},"tools":[{"type":"clock"}],"tool_choice":` + tc.choice + `}`)
		if _, err := translateSDKPersistentDoc(doc); err != nil {
			t.Fatal(err)
		}
		if got := doc.Get("tool_choice").Raw; got != tc.want {
			t.Errorf("tool choice %s became %q, want %q", tc.choice, got, tc.want)
		}
	}
}
