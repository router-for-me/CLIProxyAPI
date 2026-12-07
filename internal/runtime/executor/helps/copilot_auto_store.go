package helps

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/copilot"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/kvstore"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

const (
	copilotAutoKVPrefix = "copilot:fusion:v1:"
	// Keep opaque bindings briefly after the private plan expires so a cold
	// node can distinguish an expired turn from an unrecognized call.
	copilotExpiredLinkTTL = 5 * time.Minute
)

var (
	errCopilotTurnMissing   = copilot.AutoSelectionError{Status: http.StatusBadRequest, Detail: "cannot identify the originating tool turn; resend its call IDs and conversation history"}
	errCopilotTurnAmbiguous = copilot.AutoSelectionError{Status: http.StatusBadRequest, Detail: "found conflicting originating turns; resend the complete history for one branch"}
	errCopilotTurnExpired   = copilot.AutoSelectionError{Status: http.StatusBadRequest, Detail: "tool turn token expired; resend the full conversation history in a new turn"}
	errCopilotKVUnavailable = copilot.AutoSelectionError{Status: http.StatusServiceUnavailable, Detail: "continuation state is temporarily unavailable"}
)

type copilotAutoStore struct {
	now func() time.Time
}

func copilotKVError(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return errCopilotKVUnavailable
}

func copilotKVClient(ctx context.Context) (kvstore.KVClient, error) {
	client, active, err := kvstore.CurrentHomeKVClient()
	if !active || client == nil || err != nil {
		return nil, copilotKVError(ctx)
	}
	return client, nil
}

func getCopilotKV[T any](ctx context.Context, key string) (T, bool, error) {
	var value T
	client, err := copilotKVClient(ctx)
	if err != nil {
		return value, false, err
	}
	raw, found, errGet := client.KVGet(ctx, key)
	if errGet != nil || found && json.Unmarshal(raw, &value) != nil {
		return value, false, copilotKVError(ctx)
	}
	return value, found, nil
}

// Every update uses the original expiry. A CAS loss retries against the new
// value so parallel writers cannot drop a binding or clear an ambiguity.
func updateCopilotKV[T any](ctx context.Context, key string, now func() time.Time, update func(T, bool) (T, time.Time, bool)) error {
	client, err := copilotKVClient(ctx)
	if err != nil {
		return err
	}
	for range 16 {
		raw, found, errGet := client.KVGet(ctx, key)
		var old T
		if errGet != nil || found && json.Unmarshal(raw, &old) != nil {
			return copilotKVError(ctx)
		}
		next, expiry, changed := update(old, found)
		if !changed {
			return nil
		}
		ttl := expiry.Sub(now())
		if ttl <= 0 {
			return errCopilotTurnExpired
		}
		value, errMarshal := json.Marshal(next)
		if errMarshal != nil {
			return copilotKVError(ctx)
		}
		if swapped, errCAS := client.KVCompareAndSwap(ctx, key, raw, found, value, ttl); errCAS != nil {
			return copilotKVError(ctx)
		} else if swapped {
			return nil
		}
	}
	return copilotKVError(ctx)
}

type copilotPlanSnapshot struct {
	Selection                  *copilot.AutoSelection
	Phase                      int
	Handoff                    string
	OriginalTrailing           int
	DraftMessages              int
	Owner                      string
	OwnerScope                 uuid.UUID
	OwnerAliases               []uuid.UUID
	Session, Interaction, Task uuid.UUID
	History, Replay, ToolGroup uuid.UUID
	FirstUser, LastUser        uuid.UUID
	Anchor                     *copilot.AutoScores
	Policy                     copilot.AutoPolicy
	TurnsSinceAnchor, Window   int
	Remaining                  int
}

func copilotPrivateKey(kind string, scope, id uuid.UUID) string {
	return copilotAutoKVPrefix + kind + ":" + uuid.NewSHA1(scope, id[:]).String()
}

func (d *CopilotDelivery) savePlan(ctx context.Context, p *CopilotAutoPlan) error {
	if d.saved {
		return nil
	}
	client, err := copilotKVClient(ctx)
	if err != nil {
		return err
	}
	ttl := p.selection.ExpiresAt.Sub(p.store.now())
	if ttl <= 0 {
		return errCopilotTurnExpired
	}
	record := copilotPlanSnapshot{
		Selection: p.selection, Phase: p.phase, Handoff: p.handoff,
		OriginalTrailing: p.originalTrailing, DraftMessages: p.draftMessages,
		Owner: p.owner, OwnerScope: p.ownerScope, OwnerAliases: p.ownerAliasScopes,
		Session: p.turn.session, Interaction: p.turn.interaction, Task: p.turn.task, History: p.turn.history,
		Replay: p.replay, ToolGroup: p.tools.group, FirstUser: p.firstUser, LastUser: p.lastUser,
		Anchor: p.anchor, Policy: p.policy, TurnsSinceAnchor: p.turnsSinceAnchor, Window: p.window, Remaining: p.remaining,
	}
	raw, errMarshal := json.Marshal(record)
	if errMarshal != nil {
		return copilotKVError(ctx)
	}
	// The interaction ID names the immutable phase. A repeated delivery keeps
	// the original record and publishes only new IDs.
	if _, errSet := client.KVSet(ctx, copilotPrivateKey("plan", p.turn.scope, p.turn.interaction), raw, kvstore.KVSetOptions{NX: true, PX: ttl}); errSet != nil {
		return copilotKVError(ctx)
	}
	d.saved = true
	return nil
}

func (s *copilotAutoStore) plan(ctx context.Context, scope, id uuid.UUID) (*CopilotAutoPlan, error) {
	saved, found, err := getCopilotKV[copilotPlanSnapshot](ctx, copilotPrivateKey("plan", scope, id))
	if err != nil || !found {
		return nil, err
	}
	if saved.Selection == nil || saved.Interaction != id || saved.ToolGroup == uuid.Nil ||
		saved.Phase < 0 || saved.Selection.Plan == nil && saved.Phase != 0 ||
		saved.Selection.Plan != nil && saved.Phase >= len(saved.Selection.Plan.Steps) {
		return nil, copilotKVError(ctx)
	}
	p := &CopilotAutoPlan{
		selection: saved.Selection, phase: saved.Phase, handoff: saved.Handoff,
		originalTrailing: saved.OriginalTrailing, draftMessages: saved.DraftMessages,
		owner: saved.Owner, ownerScope: saved.OwnerScope, ownerAliasScopes: saved.OwnerAliases,
		turn:   CopilotTurn{scope: scope, session: saved.Session, interaction: id, task: saved.Task, history: saved.History},
		replay: saved.Replay, firstUser: saved.FirstUser, tools: &copilotToolHistory{group: saved.ToolGroup},
		store: s, replayExisting: true,
		copilotAutoState: copilotAutoState{anchor: saved.Anchor, policy: saved.Policy, turnsSinceAnchor: saved.TurnsSinceAnchor, window: saved.Window, remaining: saved.Remaining, lastUser: saved.LastUser},
	}
	if !p.ValidAt(s.now()) {
		return nil, errCopilotTurnExpired
	}
	if p.Route().Info == nil || p.Route().Format == "" {
		return nil, copilotKVError(ctx)
	}
	return p, nil
}

type copilotTurnBinding struct {
	Interaction uuid.UUID
	Owner       string `json:",omitempty"`
}

type copilotBindingState struct {
	ExpiresAt time.Time
	Ambiguous bool `json:",omitempty"`
}

func (s copilotBindingState) check(now time.Time) error {
	if !s.ExpiresAt.After(now) {
		return errCopilotTurnExpired
	}
	if s.Ambiguous {
		return errCopilotTurnAmbiguous
	}
	return nil
}

// Keep a conflict until every turn that claimed the ID has expired.
func (s *copilotBindingState) merge(expires time.Time, conflict bool) bool {
	previous := *s
	if expires.After(s.ExpiresAt) {
		s.ExpiresAt = expires
	}
	s.Ambiguous = s.Ambiguous || conflict
	return *s != previous
}

type copilotSharedLink struct {
	copilotTurnBinding
	copilotBindingState
}

func (s *copilotAutoStore) link(ctx context.Context, scope uuid.UUID, kind, id string, history uuid.UUID) (copilotTurnBinding, bool, error) {
	key := copilotAutoKVPrefix + "link:" + copilotTurnLinkKey(scope, kind, id, history).String()
	row, found, err := getCopilotKV[copilotSharedLink](ctx, key)
	if err != nil || !found {
		return copilotTurnBinding{}, false, err
	}
	if errState := row.check(s.now()); errState != nil {
		return copilotTurnBinding{}, false, errState
	}
	if row.Interaction == uuid.Nil {
		return copilotTurnBinding{}, false, copilotKVError(ctx)
	}
	return row.copilotTurnBinding, true, nil
}

func (s *copilotAutoStore) parent(ctx context.Context, scope, history uuid.UUID, calls []string, previous string) (copilotTurnBinding, error) {
	return resolveCopilotParent(history, calls, previous, func(kind, id string, history uuid.UUID) (copilotTurnBinding, bool, error) {
		return s.link(ctx, scope, kind, id, history)
	})
}

func (s *copilotAutoStore) owner(ctx context.Context, scope uuid.UUID, input CopilotTurnInput, references []string) (string, error) {
	binding, err := s.parent(ctx, scope, input.history, input.toolResultIDs, input.previous)
	if err != nil && (len(references) == 0 || err != errCopilotTurnAmbiguous || input.previous != "") {
		return "", err
	}
	// An item reference may supply the history needed to disambiguate a call
	// ID. Only the selected credential can expand and verify that history.
	owner := binding.Owner
	for _, id := range references {
		if id == "" {
			return "", nil
		}
		item, found, errItem := s.link(ctx, scope, "item:", id, uuid.Nil)
		if errItem != nil || !found {
			return "", errItem
		}
		if owner != "" && owner != item.Owner {
			return "", errCopilotTurnAmbiguous
		}
		owner = item.Owner
	}
	return owner, nil
}

func (s *copilotAutoStore) saveLink(ctx context.Context, key uuid.UUID, binding copilotTurnBinding, expires time.Time) error {
	return updateCopilotKV(ctx, copilotAutoKVPrefix+"link:"+key.String(), s.now, func(old copilotSharedLink, found bool) (copilotSharedLink, time.Time, bool) {
		if !found || !old.ExpiresAt.After(s.now()) {
			next := copilotSharedLink{binding, copilotBindingState{ExpiresAt: expires}}
			return next, expires.Add(copilotExpiredLinkTTL), !found || next != old
		}
		changed := old.merge(expires, old.copilotTurnBinding != binding)
		return old, old.ExpiresAt.Add(copilotExpiredLinkTTL), changed
	})
}

type copilotSharedTools struct {
	Delivered map[string]bool `json:",omitempty"`
	Continued bool            `json:",omitempty"`
}

func (p *CopilotAutoPlan) updateSharedTools(ctx context.Context, calls []string, continued bool) error {
	return updateCopilotKV(ctx, copilotPrivateKey("tools", p.turn.scope, p.tools.group), p.store.now, func(row copilotSharedTools, _ bool) (copilotSharedTools, time.Time, bool) {
		changed := continued && !row.Continued
		row.Continued = row.Continued || continued
		if len(calls) != 0 && row.Delivered == nil {
			row.Delivered = make(map[string]bool, len(calls))
		}
		for _, id := range calls {
			key := kvstore.HashKeyPart(id)
			changed = changed || !row.Delivered[key]
			row.Delivered[key] = true
		}
		return row, p.selection.ExpiresAt, changed
	})
}

type copilotDeliveredID struct{ kind, id string }

// CopilotDelivery tracks which IDs have been committed for one wire response.
type CopilotDelivery struct {
	HoldBindings bool
	ToolCalls    bool
	saved        bool
	seen         map[copilotDeliveredID]struct{}
	pending      []copilotDeliveredID
}

func (d *CopilotDelivery) collect(format translator.Format, root ojson.Result) {
	copilotOutputIDs(format, root, func(kind, id string) {
		entry := copilotDeliveredID{kind, id}
		if _, seen := d.seen[entry]; id == "" || seen {
			return
		}
		if d.seen == nil {
			d.seen = make(map[copilotDeliveredID]struct{})
		}
		entry.id = strings.Clone(id)
		d.seen[entry] = struct{}{}
		d.pending = append(d.pending, entry)
		d.ToolCalls = d.ToolCalls || kind == "call:"
	})
}

// Publish writes private state before making the newly observed IDs routable.
func (d *CopilotDelivery) Publish(ctx context.Context, p *CopilotAutoPlan) error {
	if len(d.pending) == 0 {
		return nil
	}
	if err := d.savePlan(ctx, p); err != nil {
		return err
	}
	var calls []string
	for _, entry := range d.pending {
		if entry.kind == "call:" {
			calls = append(calls, entry.id)
		}
	}
	if len(calls) > 0 {
		if err := p.updateSharedTools(ctx, calls, false); err != nil {
			return err
		}
	}
	publish := func(scope uuid.UUID, owner string) error {
		binding := copilotTurnBinding{Interaction: p.turn.interaction, Owner: owner}
		for _, entry := range d.pending {
			for _, history := range copilotLinkHistories(entry.kind, p.turn.history) {
				key := copilotTurnLinkKey(scope, entry.kind, entry.id, history)
				if err := p.store.saveLink(ctx, key, binding, p.selection.ExpiresAt); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if err := publish(p.turn.scope, ""); err != nil {
		return err
	}
	for _, scope := range append([]uuid.UUID{p.ownerScope}, p.ownerAliasScopes...) {
		if err := publish(scope, p.owner); err != nil {
			return err
		}
	}
	clear(d.pending)
	d.pending = d.pending[:0]
	return nil
}
