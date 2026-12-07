package helps

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"
)

type copilotChatReplayData struct {
	DraftText  string
	Reasoning  [3]string
	Signatures []string
	Arguments  []string
}

const (
	chatReplay      = "chat:"
	responsesReplay = "responses:"
	messagesReplay  = "messages:"
)

type copilotReplayEntry struct {
	Chat               *copilotChatReplayData `json:",omitempty"`
	Output             string                 `json:",omitempty"`
	WireKey            uuid.UUID              `json:",omitzero"`
	Ambiguous          bool                   `json:",omitempty"`
	ArgumentsAmbiguous bool                   `json:",omitempty"`
}

func (entry copilotReplayEntry) size() int {
	n := len(entry.Output) + 128
	if chat := entry.Chat; chat != nil {
		n += len(chat.DraftText)
		for _, s := range chat.Reasoning {
			n += len(s)
		}
		for _, s := range chat.Signatures {
			n += len(s) + 8
		}
		for _, s := range chat.Arguments {
			n += len(s) + 8
		}
	}
	return n
}

func (old copilotReplayEntry) merge(next copilotReplayEntry) copilotReplayEntry {
	old.Ambiguous = old.Ambiguous || next.Ambiguous || old.Output != next.Output || old.WireKey != next.WireKey ||
		(old.Chat == nil) != (next.Chat == nil)
	old.ArgumentsAmbiguous = old.ArgumentsAmbiguous || next.ArgumentsAmbiguous
	if a, b := old.Chat, next.Chat; a != nil && b != nil {
		old.Ambiguous = old.Ambiguous || a.DraftText != b.DraftText || a.Reasoning != b.Reasoning || !slices.Equal(a.Signatures, b.Signatures)
		old.ArgumentsAmbiguous = old.ArgumentsAmbiguous || !slices.Equal(a.Arguments, b.Arguments)
	}
	return old
}

type copilotLocalReplay struct {
	mu    sync.Mutex
	entry copilotReplayEntry
}

type copilotReplayEntries map[string]copilotReplayEntry

func (entries copilotReplayEntries) put(key string, entry copilotReplayEntry) (added bool) {
	old, found := entries[key]
	if found {
		entry = old.merge(entry)
	}
	entries[key] = entry
	return !found
}

type copilotSharedReplay struct {
	Entries   copilotReplayEntries
	Order     []string
	ExpiresAt time.Time
}

type copilotReplayJournal struct {
	key     string
	plan    *CopilotAutoPlan
	saved   copilotReplayEntries
	pending copilotReplayEntries
}

// ReplayForPlan loads the private pieces the client protocol could not carry.
// The keys are the same transcript fingerprints used for in-process replay.
func (c *CopilotTurnLinks) ReplayForPlan(ctx context.Context, p *CopilotAutoPlan, replay string) (*CopilotTurnLinks, error) {
	if p == nil || p.store == nil {
		return c, nil
	}
	key := copilotPrivateKey("replay", p.turn.scope, uuid.NewSHA1(uuid.Nil, []byte(replay)))
	journal := &copilotReplayJournal{key: key, plan: p}
	if p.replayExisting {
		row, _, err := getCopilotKV[copilotSharedReplay](ctx, key)
		if err != nil {
			return nil, err
		}
		journal.saved = row.Entries
	}
	return &CopilotTurnLinks{journal: journal}, nil
}

func (c *CopilotTurnLinks) HasSharedReplay() bool {
	return c != nil && c.journal != nil
}

func (c *CopilotTurnLinks) lookupReplay(kind string, key uuid.UUID) copilotReplayEntry {
	var entry copilotReplayEntry
	if j := c.journal; j != nil {
		entry = j.saved[kind+key.String()]
	} else if local, ok := c.replay[kind].Get(key); ok {
		local.mu.Lock()
		entry = local.entry
		local.mu.Unlock()
	}
	if entry.Ambiguous {
		return copilotReplayEntry{}
	}
	return entry
}

func (c *CopilotTurnLinks) rememberReplay(kind string, entry copilotReplayEntry, keys ...uuid.UUID) {
	// Grok's early and terminal aliases share a local entry, including any
	// subsequent conflict. The Home journal merges by published key.
	var local *copilotLocalReplay
	for _, key := range keys {
		if key == uuid.Nil {
			continue
		}
		if j := c.journal; j != nil {
			if j.pending == nil {
				j.pending = make(copilotReplayEntries)
			}
			j.pending.put(kind+key.String(), entry)
			continue
		}
		if local == nil {
			local = &copilotLocalReplay{entry: entry}
		}
		old := c.replay[kind].GetOrAdd(key, func() *copilotLocalReplay { return local })
		if old != local {
			old.mu.Lock()
			old.entry = old.entry.merge(entry)
			old.mu.Unlock()
		}
	}
}

// FlushReplay commits only captured deltas, and runs before forwarding the
// corresponding public frames. The store never holds a copy of the request.
func (c *CopilotTurnLinks) FlushReplay(ctx context.Context) error {
	if !c.HasSharedReplay() || len(c.journal.pending) == 0 {
		return nil
	}
	j := c.journal
	err := updateCopilotKV(ctx, j.key, j.plan.store.now, func(row copilotSharedReplay, _ bool) (copilotSharedReplay, time.Time, bool) {
		if row.Entries == nil {
			row.Entries = make(copilotReplayEntries)
		}
		for key, entry := range j.pending {
			if row.Entries.put(key, entry) {
				row.Order = append(row.Order, key)
			}
		}
		var size int
		for _, entry := range row.Entries {
			size += entry.size()
		}
		const maxBytes = 4 << 20
		for len(row.Order) > 512 || size > maxBytes && len(row.Order) != 0 {
			key := row.Order[0]
			size -= row.Entries[key].size()
			delete(row.Entries, key)
			row.Order = row.Order[1:]
		}
		if expiry := j.plan.selection.ExpiresAt; expiry.After(row.ExpiresAt) {
			row.ExpiresAt = expiry
		}
		return row, row.ExpiresAt, true
	})
	if err == nil {
		clear(j.pending)
	}
	return err
}
