package pluginhost

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	log "github.com/sirupsen/logrus"
)

const (
	maxPendingSessionBindingRestoreReleases    = 1024
	maxPendingSessionBindingRestoreReleaseKeys = 8192
)

type pluginSessionBindingRestoreState struct {
	mu                     sync.Mutex
	running                bool
	queue                  []sessionBindingRestoreTask
	pendingReleases        int
	inFlightReleaseTasks   int
	inFlightReleaseKeys    int
	flushingUndelivered    bool
	flushRequested         bool
	releaseDrained         chan struct{}
	releaseSpace           chan struct{}
	undeliveredReleases    []pluginapi.SessionBindingRestoreReleaseEvent
	releaseBacklogOverflow bool
	finalDrainTriggered    bool
}

func releaseEventKeyCount(ev pluginapi.SessionBindingRestoreReleaseEvent) int {
	return len(ev.SessionKeys) + len(ev.BindingKeys)
}

func (s *pluginSessionBindingRestoreState) totalReleaseTaskCountLocked() int {
	return s.pendingReleases + s.inFlightReleaseTasks + len(s.undeliveredReleases)
}

func (s *pluginSessionBindingRestoreState) totalReleaseKeyCountLocked() int {
	total := s.inFlightReleaseKeys
	for i := range s.queue {
		if s.queue[i].release != nil {
			total += releaseEventKeyCount(*s.queue[i].release)
		}
	}
	for i := range s.undeliveredReleases {
		total += releaseEventKeyCount(s.undeliveredReleases[i])
	}
	return total
}

func (s *pluginSessionBindingRestoreState) hasInFlightOrQueuedReleasesLocked() bool {
	return s.pendingReleases > 0 || s.flushingUndelivered || s.flushRequested
}

func (s *pluginSessionBindingRestoreState) hasUnresolvedReleasesLocked() bool {
	return s.releaseBacklogOverflow || s.hasInFlightOrQueuedReleasesLocked() || len(s.undeliveredReleases) > 0
}

func (s *pluginSessionBindingRestoreState) signalReleaseProgressLocked() {
	if s.releaseSpace != nil {
		close(s.releaseSpace)
		s.releaseSpace = nil
	}
	if !s.hasInFlightOrQueuedReleasesLocked() && s.releaseDrained != nil {
		close(s.releaseDrained)
		s.releaseDrained = nil
	}
}

type sessionBindingRestoreTask struct {
	record     capabilityRecord
	observe    *pluginapi.SessionBindingRestoreEvent
	stillValid func() bool
	release    *pluginapi.SessionBindingRestoreReleaseEvent
	done       chan struct{}
}

// HasSessionBindingRestorer reports whether any active non-scheduler plugin opts into
// post-restart native explicit session binding restore and no full scheduler is active.
func (h *Host) HasSessionBindingRestorer() bool {
	if h == nil || h.HasScheduler() {
		return false
	}
	return len(h.sessionBindingRestorerRecords()) > 0
}

// LookupSessionBindingRestore queries active opted-in restorer plugins in priority order
// for a persisted pre-restart explicit session binding suggestion. The request carries only
// opaque binding/session keys, routing model, timing bounds, and minimal eligible candidate
// fields. A single-use confirm callback is returned only for the originating restorer instance.
func (h *Host) LookupSessionBindingRestore(
	ctx context.Context,
	req pluginapi.SessionBindingRestoreLookupRequest,
) (pluginapi.SessionBindingRestoreLookupResponse, bool, func(observedAt, expiresAt time.Time, crossAccount bool, stillValid func() bool), error) {
	if h == nil || h.HasScheduler() {
		return pluginapi.SessionBindingRestoreLookupResponse{}, false, nil, nil
	}
	if ctx != nil {
		if errCtx := ctx.Err(); errCtx != nil {
			return pluginapi.SessionBindingRestoreLookupResponse{}, false, nil, errCtx
		}
	}
	records := h.sessionBindingRestorerRecords()
	if len(records) == 0 {
		return pluginapi.SessionBindingRestoreLookupResponse{}, false, nil, nil
	}
	sanitizedReq := sanitizeSessionBindingRestoreLookupRequest(req)
	if sanitizedReq.BindingKey == "" || sanitizedReq.SessionKey == "" || len(sanitizedReq.Candidates) == 0 || sanitizedReq.AffinityTTL <= 0 {
		return pluginapi.SessionBindingRestoreLookupResponse{}, false, nil, nil
	}

	h.mu.Lock()
	if h.sessionBindingRestoreDraining {
		h.mu.Unlock()
		return pluginapi.SessionBindingRestoreLookupResponse{}, false, nil, nil
	}
	lookupTimeout := h.sessionBindingRestoreLookupTimeout
	h.mu.Unlock()
	if lookupTimeout <= 0 {
		lookupTimeout = defaultSessionBindingRestoreLookupTimeout
	}

	lookupParent := context.Background()
	if ctx != nil {
		lookupParent = ctx
	}
	lookupCtx, cancelLookup := context.WithTimeout(lookupParent, lookupTimeout)
	defer cancelLookup()

	for _, record := range records {
		if ctx != nil {
			if errCtx := ctx.Err(); errCtx != nil {
				return pluginapi.SessionBindingRestoreLookupResponse{}, false, nil, errCtx
			}
		}
		if lookupCtx.Err() != nil {
			break
		}
		if !h.ensureSessionBindingRestoreReleasesFlushed(lookupCtx, record.id) {
			if ctx != nil {
				if errCtx := ctx.Err(); errCtx != nil {
					return pluginapi.SessionBindingRestoreLookupResponse{}, false, nil, errCtx
				}
			}
			continue
		}
		resp, subReq, usedRecord, called, errLookup := h.lookupFromSessionBindingRestoreRecord(lookupCtx, ctx, record, sanitizedReq)
		if ctx != nil {
			if errCtx := ctx.Err(); errCtx != nil {
				return pluginapi.SessionBindingRestoreLookupResponse{}, false, nil, errCtx
			}
		}
		if errLookup != nil {
			continue
		}
		if !called || !resp.Handled {
			continue
		}
		if !h.sessionBindingRestorerRecordCurrent(usedRecord) {
			continue
		}
		normalized, valid, reason := normalizeSessionBindingRestoreLookupResponse(resp, subReq)
		if !valid {
			log.WithField("plugin_id", usedRecord.id).Warnf("pluginhost: session binding restorer returned invalid response: %s", reason)
			continue
		}
		confirm := h.newSessionBindingRestoreConfirmer(usedRecord, subReq, normalized.AuthID)
		return normalized, true, confirm, nil
	}
	return pluginapi.SessionBindingRestoreLookupResponse{}, false, nil, nil
}

// ObserveSessionBindingCommitted notifies active opted-in restorer plugins about a
// confirmed, committed explicit session binding (never one-off fallbacks). Delivery is
// asynchronous, bounded, and strictly ordered per plugin with explicit release events.
func (h *Host) ObserveSessionBindingCommitted(event pluginapi.SessionBindingRestoreEvent, stillValid func() bool) {
	if h == nil || h.HasScheduler() {
		return
	}
	if stillValid != nil && !stillValid() {
		return
	}
	records := h.sessionBindingRestorerRecords()
	if len(records) == 0 {
		return
	}
	normalized, okNorm := normalizeSessionBindingRestoreEvent(event, pluginapi.SessionBindingRestoreEventCommitted)
	if !okNorm {
		return
	}
	for _, record := range records {
		ev := normalized
		ev.Plugin = clonePluginMetadata(record.meta)
		ev.AliasSessionKeys = cloneStringSlice(normalized.AliasSessionKeys)
		h.enqueueSessionBindingRestoreObserve(record, ev, stillValid)
	}
}

// ReleaseSessionBindingRestore notifies active opted-in restorer plugins (including any
// restorer plugin currently reloading) that an explicit session or credential release
// occurred so persisted hints are invalidated even when the in-memory cache is empty.
// Delivery is ordered behind earlier queued writes for each plugin; the caller waits up
// to a bounded duration while the queued release executes with its own fresh timeout
// under the host lifecycle context so queued backlog cannot silently cancel the release.
func (h *Host) ReleaseSessionBindingRestore(ctx context.Context, event pluginapi.SessionBindingRestoreReleaseEvent) {
	if h == nil {
		return
	}
	normalized, okNorm := normalizeSessionBindingRestoreReleaseEvent(event)
	if !okNorm {
		return
	}
	if h.HasScheduler() {
		return
	}

	targetIDs := h.sessionBindingRestorerReleaseTargetIDs()
	if len(targetIDs) == 0 {
		return
	}

	h.mu.Lock()
	baseCtx := h.sessionBindingRestoreCtx
	notifyTimeout := h.sessionBindingRestoreNotifyTimeout
	h.mu.Unlock()
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	if notifyTimeout <= 0 {
		notifyTimeout = defaultSessionBindingRestoreNotifyTimeout
	}

	waitParent := context.Background()
	if ctx != nil {
		waitParent = ctx
	}
	waitCtx, cancelWait := context.WithTimeout(waitParent, notifyTimeout)
	defer cancelWait()
	stopBaseWatch := context.AfterFunc(baseCtx, cancelWait)
	defer stopBaseWatch()

	doneChans := make([]chan struct{}, 0, len(targetIDs))
	needWait := waitCtx.Err() == nil
	for _, pluginID := range targetIDs {
		evCopy := cloneSessionBindingRestoreReleaseEvent(normalized)
		if done, ok := h.enqueueSessionBindingRestoreRelease(waitCtx, pluginID, evCopy, needWait); ok && done != nil {
			doneChans = append(doneChans, done)
		}
	}

	for _, done := range doneChans {
		select {
		case <-done:
		case <-waitCtx.Done():
			return
		}
	}
}

// drainSessionBindingRestoreReleasesAndLock blocks new observe writes, triggers a
// final best-effort flush for any previously failed releases, drains all accepted
// release tasks while respecting ctx, and returns with h.mu held so shutdown
// teardown runs atomically with no admission gap.
func (h *Host) drainSessionBindingRestoreReleasesAndLock(ctx context.Context) {
	drainParent := context.Background()
	if ctx != nil {
		drainParent = ctx
	}
	h.mu.Lock()
	h.sessionBindingRestoreDraining = true
	for {
		var drainedCh chan struct{}
		for pluginID, st := range h.sessionBindingRestoreStates {
			if st == nil {
				continue
			}
			st.mu.Lock()
			if !st.finalDrainTriggered && len(st.undeliveredReleases) > 0 {
				st.finalDrainTriggered = true
				st.flushRequested = true
				if !st.running {
					st.running = true
					go h.runSessionBindingRestoreQueue(pluginID, st)
				}
			}
			if st.hasInFlightOrQueuedReleasesLocked() {
				if st.releaseDrained == nil {
					st.releaseDrained = make(chan struct{})
				}
				drainedCh = st.releaseDrained
				st.mu.Unlock()
				break
			}
			st.mu.Unlock()
		}
		if drainedCh == nil || drainParent.Err() != nil {
			return
		}
		h.mu.Unlock()
		select {
		case <-drainedCh:
		case <-drainParent.Done():
		}
		h.mu.Lock()
	}
}

func (h *Host) sessionBindingRestorerRecords() []capabilityRecord {
	if h == nil || h.HasScheduler() {
		return nil
	}
	active := h.activeRecords()
	if len(active) == 0 {
		return nil
	}
	var out []capabilityRecord
	for _, record := range active {
		if record.plugin.Capabilities.SessionBindingRestorer == nil {
			continue
		}
		// Full scheduler plugins are excluded from the native restorer path.
		if record.plugin.Capabilities.Scheduler != nil {
			continue
		}
		if h.isPluginFused(record.id) {
			continue
		}
		out = append(out, record)
	}
	return out
}

func (h *Host) sessionBindingRestorerRecordByID(pluginID string) (capabilityRecord, bool) {
	if h == nil || pluginID == "" || h.HasScheduler() {
		return capabilityRecord{}, false
	}
	for _, record := range h.sessionBindingRestorerRecords() {
		if record.id == pluginID {
			return record, true
		}
	}
	return capabilityRecord{}, false
}

func (h *Host) sessionBindingRestorerReleaseTargetIDs() []string {
	if h == nil || h.HasScheduler() {
		return nil
	}
	seen := make(map[string]struct{})
	ids := make([]string, 0, 4)
	for _, record := range h.sessionBindingRestorerRecords() {
		if _, ok := seen[record.id]; !ok {
			seen[record.id] = struct{}{}
			ids = append(ids, record.id)
		}
	}
	h.mu.Lock()
	for id, reloadState := range h.schedulerReloads {
		if reloadState == nil || !reloadState.reloading {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		if h.sessionBindingRestoreStates[id] != nil {
			seen[id] = struct{}{}
			ids = append(ids, id)
		}
	}
	h.mu.Unlock()
	return ids
}

func (h *Host) sessionBindingRestorerRecordCurrent(record capabilityRecord) bool {
	if h == nil || record.id == "" || h.HasScheduler() || h.isPluginFused(record.id) {
		return false
	}
	active, ok := h.sessionBindingRestorerRecordByID(record.id)
	if !ok {
		return false
	}
	if record.loaded != nil || active.loaded != nil {
		if active.loaded != record.loaded {
			return false
		}
		if active.configGeneration != record.configGeneration {
			return false
		}
		return true
	}
	return active.configGeneration == record.configGeneration &&
		active.plugin.Capabilities.SessionBindingRestorer == record.plugin.Capabilities.SessionBindingRestorer
}

func (h *Host) sessionBindingRestoreStateLocked(pluginID string) *pluginSessionBindingRestoreState {
	if h.sessionBindingRestoreStates == nil {
		h.sessionBindingRestoreStates = make(map[string]*pluginSessionBindingRestoreState)
	}
	state := h.sessionBindingRestoreStates[pluginID]
	if state == nil {
		state = &pluginSessionBindingRestoreState{}
		h.sessionBindingRestoreStates[pluginID] = state
	}
	return state
}

func (h *Host) hasActiveOrReloadingRestorerLocked(pluginID string) bool {
	if h.loaded[pluginID] != nil {
		return true
	}
	if reloadState := h.schedulerReloads[pluginID]; reloadState != nil && reloadState.reloading {
		return true
	}
	return false
}

func (h *Host) ensureSessionBindingRestoreReleasesFlushed(ctx context.Context, pluginID string) bool {
	attemptedFlush := false
	for {
		h.mu.Lock()
		if h.sessionBindingRestoreDraining {
			h.mu.Unlock()
			return false
		}
		state := h.sessionBindingRestoreStates[pluginID]
		if state == nil {
			h.mu.Unlock()
			return true
		}
		state.mu.Lock()
		if state.releaseBacklogOverflow {
			state.mu.Unlock()
			h.mu.Unlock()
			return false
		}
		if !state.hasUnresolvedReleasesLocked() {
			state.mu.Unlock()
			h.mu.Unlock()
			return true
		}
		if !state.hasInFlightOrQueuedReleasesLocked() && len(state.undeliveredReleases) > 0 {
			if attemptedFlush {
				// We already triggered a head-of-queue flush and delivery still failed; fail closed.
				state.mu.Unlock()
				h.mu.Unlock()
				return false
			}
			attemptedFlush = true
			state.flushRequested = true
			if !state.running {
				state.running = true
				go h.runSessionBindingRestoreQueue(pluginID, state)
			}
		}
		if state.releaseDrained == nil {
			state.releaseDrained = make(chan struct{})
		}
		waitCh := state.releaseDrained
		state.mu.Unlock()
		h.mu.Unlock()

		if ctx == nil {
			<-waitCh
		} else {
			select {
			case <-waitCh:
			case <-ctx.Done():
				return false
			}
		}
	}
}

func (h *Host) newSessionBindingRestoreConfirmer(
	record capabilityRecord,
	req pluginapi.SessionBindingRestoreLookupRequest,
	authID string,
) func(observedAt, expiresAt time.Time, crossAccount bool, stillValid func() bool) {
	var once sync.Once
	return func(observedAt, expiresAt time.Time, crossAccount bool, stillValid func() bool) {
		once.Do(func() {
			if stillValid != nil && !stillValid() {
				return
			}
			if !h.sessionBindingRestorerRecordCurrent(record) {
				return
			}
			event := pluginapi.SessionBindingRestoreEvent{
				Plugin:           clonePluginMetadata(record.meta),
				Kind:             pluginapi.SessionBindingRestoreEventRestored,
				BindingKey:       req.BindingKey,
				SessionKey:       req.SessionKey,
				AliasSessionKeys: cloneStringSlice(req.AliasSessionKeys),
				Provider:         req.Provider,
				Model:            req.Model,
				AuthID:           strings.TrimSpace(authID),
				AffinityTTL:      req.AffinityTTL,
				ObservedAt:       observedAt,
				ExpiresAt:        expiresAt,
				HostStartedAt:    req.HostStartedAt,
				CrossAccount:     crossAccount,
				Committed:        true,
			}
			h.enqueueSessionBindingRestoreObserve(record, event, stillValid)
		})
	}
}

func (h *Host) enqueueSessionBindingRestoreObserve(
	record capabilityRecord,
	event pluginapi.SessionBindingRestoreEvent,
	stillValid func() bool,
) {
	if h == nil || record.plugin.Capabilities.SessionBindingRestorer == nil {
		return
	}
	if stillValid != nil && !stillValid() {
		return
	}
	if !h.sessionBindingRestorerRecordCurrent(record) {
		return
	}
	h.mu.Lock()
	if h.sessionBindingRestoreDraining || !h.hasActiveOrReloadingRestorerLocked(record.id) {
		h.mu.Unlock()
		return
	}
	state := h.sessionBindingRestoreStateLocked(record.id)
	state.mu.Lock()
	if state.releaseBacklogOverflow {
		state.mu.Unlock()
		h.mu.Unlock()
		return
	}
	pendingObserves := 0
	for i := range state.queue {
		if state.queue[i].observe != nil {
			pendingObserves++
		}
	}
	if pendingObserves >= maxPendingSessionBindingRestoreEvents {
		state.mu.Unlock()
		h.mu.Unlock()
		log.WithField("plugin_id", record.id).Debug("pluginhost: dropping session binding restore event due to queue limit")
		return
	}
	evCopy := event
	state.queue = append(state.queue, sessionBindingRestoreTask{
		record:     record,
		observe:    &evCopy,
		stillValid: stillValid,
	})
	if !state.running {
		state.running = true
		go h.runSessionBindingRestoreQueue(record.id, state)
	}
	state.mu.Unlock()
	h.mu.Unlock()
}

func coalesceIntoTrailingReleaseSuffix(
	state *pluginSessionBindingRestoreState,
	event pluginapi.SessionBindingRestoreReleaseEvent,
	needWait bool,
) (chan struct{}, bool) {
	totalKeys := state.totalReleaseKeyCountLocked()
	for i := len(state.queue) - 1; i >= 0; i-- {
		if state.queue[i].release == nil {
			// Stop at the latest observe task to preserve causal order with writes.
			break
		}
		prevKeys := releaseEventKeyCount(*state.queue[i].release)
		merged, okMerge := mergeSessionBindingRestoreRelease(*state.queue[i].release, event)
		if !okMerge {
			continue
		}
		deltaKeys := releaseEventKeyCount(merged) - prevKeys
		if deltaKeys > 0 && totalKeys+deltaKeys > maxPendingSessionBindingRestoreReleaseKeys {
			return nil, false
		}
		state.queue[i].release = &merged
		if needWait {
			if state.queue[i].done == nil {
				state.queue[i].done = make(chan struct{})
			}
			return state.queue[i].done, true
		}
		return nil, true
	}
	return nil, false
}

func shedQueuedObservesLocked(state *pluginSessionBindingRestoreState) {
	if len(state.queue) == 0 {
		return
	}
	kept := state.queue[:0]
	for i := range state.queue {
		if state.queue[i].release != nil {
			kept = append(kept, state.queue[i])
		}
	}
	for i := len(kept); i < len(state.queue); i++ {
		state.queue[i] = sessionBindingRestoreTask{}
	}
	state.queue = kept
}

func (h *Host) enqueueSessionBindingRestoreRelease(
	waitCtx context.Context,
	pluginID string,
	event pluginapi.SessionBindingRestoreReleaseEvent,
	needWait bool,
) (chan struct{}, bool) {
	eventKeys := releaseEventKeyCount(event)
	for {
		h.mu.Lock()
		if !h.hasActiveOrReloadingRestorerLocked(pluginID) {
			h.mu.Unlock()
			return nil, false
		}
		state := h.sessionBindingRestoreStateLocked(pluginID)
		state.mu.Lock()

		// Coalesce across the trailing release suffix (stopping at any observe task
		// so causal ordering with writes is strictly preserved) within the key budget.
		if doneCh, ok := coalesceIntoTrailingReleaseSuffix(state, event, needWait); ok {
			state.mu.Unlock()
			h.mu.Unlock()
			return doneCh, true
		}

		// Check both distinct task count and aggregate key count bounds across
		// in-flight, queued, and undelivered releases.
		overTaskLimit := state.totalReleaseTaskCountLocked() >= maxPendingSessionBindingRestoreReleases
		overKeyLimit := eventKeys > 0 && state.totalReleaseKeyCountLocked()+eventKeys > maxPendingSessionBindingRestoreReleaseKeys
		if overTaskLimit || overKeyLimit {
			shedQueuedObservesLocked(state)
			if doneCh, ok := coalesceIntoTrailingReleaseSuffix(state, event, needWait); ok {
				state.mu.Unlock()
				h.mu.Unlock()
				return doneCh, true
			}
			// Bounded backpressure when a live caller can wait for queued releases to drain.
			if waitCtx != nil && waitCtx.Err() == nil && state.hasInFlightOrQueuedReleasesLocked() {
				if state.releaseSpace == nil {
					state.releaseSpace = make(chan struct{})
				}
				spaceCh := state.releaseSpace
				state.mu.Unlock()
				h.mu.Unlock()
				select {
				case <-spaceCh:
					continue
				case <-waitCtx.Done():
					// Re-enter once with waitCtx canceled so overflow is latched atomically.
					continue
				}
			}
			// Backlog remains saturated after backpressure: keep memory strictly bounded
			// and latch fail-closed so lookups never trust this plugin.
			state.releaseBacklogOverflow = true
			state.mu.Unlock()
			h.mu.Unlock()
			log.WithField("plugin_id", pluginID).Warn("pluginhost: session binding restore release backlog overflow; failing closed for plugin")
			return nil, false
		}

		evCopy := event
		var doneCh chan struct{}
		if needWait {
			doneCh = make(chan struct{})
		}
		state.queue = append(state.queue, sessionBindingRestoreTask{
			release: &evCopy,
			done:    doneCh,
		})
		state.pendingReleases++
		if !state.running {
			state.running = true
			go h.runSessionBindingRestoreQueue(pluginID, state)
		}
		state.mu.Unlock()
		h.mu.Unlock()
		return doneCh, true
	}
}

func mergeSessionBindingRestoreRelease(
	prev pluginapi.SessionBindingRestoreReleaseEvent,
	next pluginapi.SessionBindingRestoreReleaseEvent,
) (pluginapi.SessionBindingRestoreReleaseEvent, bool) {
	merged := prev
	switch {
	case prev.AuthID == "" && next.AuthID == "":
		merged.SessionKeys = mergeUniqueStrings(prev.SessionKeys, next.SessionKeys)
		merged.BindingKeys = mergeUniqueStrings(prev.BindingKeys, next.BindingKeys)
	case prev.AuthID != "" && prev.AuthID == next.AuthID:
		merged.SessionKeys = mergeUniqueStrings(prev.SessionKeys, next.SessionKeys)
		merged.BindingKeys = mergeUniqueStrings(prev.BindingKeys, next.BindingKeys)
		merged.ExcludeModels = intersectExcludeModels(prev.ExcludeModels, next.ExcludeModels)
	default:
		return pluginapi.SessionBindingRestoreReleaseEvent{}, false
	}
	if next.ReleasedAt.After(merged.ReleasedAt) {
		merged.ReleasedAt = next.ReleasedAt
	}
	return merged, true
}

func intersectExcludeModels(a, b []string) []string {
	if len(a) == 0 || len(b) == 0 {
		return nil
	}
	setB := make(map[string]struct{}, len(b))
	for _, m := range b {
		if m != "" {
			setB[m] = struct{}{}
		}
	}
	out := make([]string, 0, min(len(a), len(b)))
	for _, m := range a {
		if _, ok := setB[m]; ok {
			out = append(out, m)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func appendUndeliveredReleaseBounded(
	state *pluginSessionBindingRestoreState,
	next pluginapi.SessionBindingRestoreReleaseEvent,
) {
	totalKeys := state.totalReleaseKeyCountLocked()
	for i := len(state.undeliveredReleases) - 1; i >= 0; i-- {
		prevKeys := releaseEventKeyCount(state.undeliveredReleases[i])
		if merged, ok := mergeSessionBindingRestoreRelease(state.undeliveredReleases[i], next); ok {
			deltaKeys := releaseEventKeyCount(merged) - prevKeys
			if deltaKeys > 0 && totalKeys+deltaKeys > maxPendingSessionBindingRestoreReleaseKeys {
				state.releaseBacklogOverflow = true
				return
			}
			state.undeliveredReleases[i] = merged
			return
		}
	}
	if len(state.undeliveredReleases) >= maxPendingSessionBindingRestoreReleases ||
		(releaseEventKeyCount(next) > 0 && totalKeys+releaseEventKeyCount(next) > maxPendingSessionBindingRestoreReleaseKeys) {
		state.releaseBacklogOverflow = true
		return
	}
	state.undeliveredReleases = append(state.undeliveredReleases, cloneSessionBindingRestoreReleaseEvent(next))
}

func mergeUniqueStrings(a, b []string) []string {
	if len(a) == 0 && len(b) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(a)+len(b))
	out := make([]string, 0, len(a)+len(b))
	for _, s := range a {
		if s == "" {
			continue
		}
		if _, exists := seen[s]; !exists {
			seen[s] = struct{}{}
			out = append(out, s)
		}
	}
	for _, s := range b {
		if s == "" {
			continue
		}
		if _, exists := seen[s]; !exists {
			seen[s] = struct{}{}
			out = append(out, s)
		}
	}
	return out
}

func (h *Host) runSessionBindingRestoreQueue(pluginID string, state *pluginSessionBindingRestoreState) {
	for {
		state.mu.Lock()
		// Head-of-queue barrier: ALWAYS flush previously failed releases BEFORE ANY
		// queued task so failed releases never reorder behind newer observes and
		// flushingUndelivered keeps lookup/shutdown barriers closed throughout the RPC.
		if len(state.undeliveredReleases) > 0 && (state.flushRequested || len(state.queue) > 0) {
			state.flushRequested = false
			pending := state.undeliveredReleases
			state.undeliveredReleases = nil
			batchKeys := 0
			for i := range pending {
				batchKeys += releaseEventKeyCount(pending[i])
			}
			state.inFlightReleaseTasks = len(pending)
			state.inFlightReleaseKeys = batchKeys
			state.flushingUndelivered = true
			state.mu.Unlock()

			flushedAll := h.deliverUndeliveredBatch(pluginID, state, pending)

			state.mu.Lock()
			state.inFlightReleaseTasks = 0
			state.inFlightReleaseKeys = 0
			state.flushingUndelivered = false
			if !flushedAll {
				// Failed release remains at head: shed queued observes so they cannot
				// overtake it, and fold any queued releases into undeliveredReleases in
				// causal order so they also do not overtake the failed head release.
				shedQueuedObservesLocked(state)
				var doneChansToClose []chan struct{}
				for i := range state.queue {
					t := state.queue[i]
					state.queue[i] = sessionBindingRestoreTask{}
					if t.release != nil {
						appendUndeliveredReleaseBounded(state, *t.release)
						if state.pendingReleases > 0 {
							state.pendingReleases--
						}
						if t.done != nil {
							doneChansToClose = append(doneChansToClose, t.done)
						}
					}
				}
				state.queue = state.queue[:0]
				state.signalReleaseProgressLocked()
				state.mu.Unlock()
				for _, ch := range doneChansToClose {
					close(ch)
				}
				continue
			}
			state.signalReleaseProgressLocked()
			state.mu.Unlock()
			continue
		}
		state.flushRequested = false

		if len(state.queue) == 0 {
			state.signalReleaseProgressLocked()
			state.running = false
			state.mu.Unlock()
			return
		}
		task := state.queue[0]
		state.queue[0] = sessionBindingRestoreTask{}
		state.queue = state.queue[1:]
		if task.release != nil {
			state.inFlightReleaseKeys = releaseEventKeyCount(*task.release)
		}
		state.mu.Unlock()

		if task.observe != nil {
			h.executeSessionBindingRestoreObserve(state, task)
			continue
		}
		if task.release != nil {
			h.finishSessionBindingRestoreRelease(pluginID, state, task)
		}
	}
}

func (h *Host) deliverUndeliveredBatch(
	pluginID string,
	state *pluginSessionBindingRestoreState,
	pending []pluginapi.SessionBindingRestoreReleaseEvent,
) bool {
	for i, ev := range pending {
		if !h.deliverSessionBindingRestoreRelease(pluginID, ev) {
			h.mu.Lock()
			baseCtx := h.sessionBindingRestoreCtx
			stillActive := h.hasActiveOrReloadingRestorerLocked(pluginID)
			h.mu.Unlock()
			if !stillActive || (baseCtx != nil && baseCtx.Err() != nil) {
				return false
			}
			// Preserve failed and remaining undelivered releases even while draining so
			// failure state stays latched until shutdown teardown finishes.
			state.mu.Lock()
			state.inFlightReleaseTasks = 0
			state.inFlightReleaseKeys = 0
			remaining := make([]pluginapi.SessionBindingRestoreReleaseEvent, 0, len(pending)-i+len(state.undeliveredReleases))
			remaining = append(remaining, pending[i:]...)
			remaining = append(remaining, state.undeliveredReleases...)
			state.undeliveredReleases = remaining
			state.mu.Unlock()
			return false
		}
	}
	return true
}

func (h *Host) executeSessionBindingRestoreObserve(state *pluginSessionBindingRestoreState, task sessionBindingRestoreTask) {
	h.mu.Lock()
	draining := h.sessionBindingRestoreDraining
	baseCtx := h.sessionBindingRestoreCtx
	notifyTimeout := h.sessionBindingRestoreNotifyTimeout
	h.mu.Unlock()
	if draining {
		return
	}
	state.mu.Lock()
	blocked := state.releaseBacklogOverflow || len(state.undeliveredReleases) > 0
	state.mu.Unlock()
	if blocked {
		return
	}
	if task.stillValid != nil && !task.stillValid() {
		return
	}
	if !h.sessionBindingRestorerRecordCurrent(task.record) {
		return
	}
	restorer := task.record.plugin.Capabilities.SessionBindingRestorer
	if restorer == nil {
		return
	}
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	if notifyTimeout <= 0 {
		notifyTimeout = defaultSessionBindingRestoreNotifyTimeout
	}
	notifyCtx, cancel := context.WithTimeout(baseCtx, notifyTimeout)
	defer cancel()

	// Assign Sequence at actual dispatch time on the single per-plugin worker so
	// Sequence is strictly monotonic across observes, releases, and retried releases.
	evCopy := *task.observe
	evCopy.Sequence = h.sessionBindingRestoreSeq.Add(1)

	// Wait for the underlying plugin call to physically complete before advancing the
	// per-plugin queue so a timed-out write can never overtake a subsequent release.
	finished := make(chan struct{})
	callCtx, markFinished := withPluginCallFinish(notifyCtx, func() {
		close(finished)
	})

	var generation uint64
	if task.record.loaded != nil {
		generation = task.record.loaded.runtimeGeneration
	}
	func() {
		defer markFinished()
		defer func() {
			if recovered := recover(); recovered != nil {
				h.fusePluginForGeneration(task.record.id, generation, "SessionBindingRestorer.ObserveSessionBindingRestore", recovered)
			}
		}()
		if errObserve := restorer.ObserveSessionBindingRestore(callCtx, evCopy); errObserve != nil && !errors.Is(errObserve, errPluginClientClosed) {
			log.WithField("plugin_id", task.record.id).WithError(errObserve).Debug("pluginhost: session binding restore event notification failed")
		}
	}()
	<-finished
}

func (h *Host) finishSessionBindingRestoreRelease(pluginID string, state *pluginSessionBindingRestoreState, task sessionBindingRestoreTask) {
	defer func() {
		if task.done != nil {
			close(task.done)
		}
	}()

	delivered := h.deliverSessionBindingRestoreRelease(pluginID, *task.release)
	retain := false
	if !delivered {
		h.mu.Lock()
		baseCtx := h.sessionBindingRestoreCtx
		stillActive := h.hasActiveOrReloadingRestorerLocked(pluginID)
		h.mu.Unlock()
		retain = stillActive && (baseCtx == nil || baseCtx.Err() == nil)
	}

	// Atomically release in-flight task/key budgets and (when failed while active)
	// transfer the release into undeliveredReleases under a single state.mu critical
	// section so totalReleaseTaskCountLocked and totalReleaseKeyCountLocked never
	// temporarily double-count the same release.
	state.mu.Lock()
	state.inFlightReleaseKeys = 0
	if state.pendingReleases > 0 {
		state.pendingReleases--
	}
	if retain {
		appendUndeliveredReleaseBounded(state, *task.release)
	}
	state.signalReleaseProgressLocked()
	state.mu.Unlock()
}

func (h *Host) deliverSessionBindingRestoreRelease(pluginID string, releaseEvent pluginapi.SessionBindingRestoreReleaseEvent) bool {
	h.mu.Lock()
	baseCtx := h.sessionBindingRestoreCtx
	notifyTimeout := h.sessionBindingRestoreNotifyTimeout
	h.mu.Unlock()
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	if notifyTimeout <= 0 {
		notifyTimeout = defaultSessionBindingRestoreNotifyTimeout
	}

	const (
		maxErrorAttempts  = 3
		maxReloadAttempts = 16
	)
	errorAttempts := 0
	reloadAttempts := 0

	for {
		if baseCtx.Err() != nil {
			return false
		}
		// Wait for any active hot reload using the host lifecycle context so a reload
		// longer than notifyTimeout never prematurely drops an explicit release.
		if reloading, _, _ := h.schedulerReloadSnapshot(pluginID); reloading {
			if !h.waitForSchedulerReload(baseCtx, pluginID) {
				return false
			}
			continue
		}
		record, okRecord := h.sessionBindingRestorerRecordByID(pluginID)
		if !okRecord || record.plugin.Capabilities.SessionBindingRestorer == nil {
			if reloadingNow, _, _ := h.schedulerReloadSnapshot(pluginID); reloadingNow && reloadAttempts < maxReloadAttempts {
				reloadAttempts++
				continue
			}
			// Plugin was removed or fused; nothing left to deliver to.
			return true
		}

		_, genBefore, _ := h.schedulerReloadSnapshot(pluginID)
		attemptCtx, cancelAttempt := context.WithTimeout(baseCtx, notifyTimeout)
		event := cloneSessionBindingRestoreReleaseEvent(releaseEvent)
		event.Plugin = clonePluginMetadata(record.meta)
		event.Sequence = h.sessionBindingRestoreSeq.Add(1)

		finished := make(chan struct{})
		callCtx, markFinished := withPluginCallFinish(attemptCtx, func() {
			close(finished)
		})

		var generation uint64
		if record.loaded != nil {
			generation = record.loaded.runtimeGeneration
		}
		var errRelease error
		var panicked bool
		func() {
			defer markFinished()
			defer func() {
				if recovered := recover(); recovered != nil {
					panicked = true
					h.fusePluginForGeneration(record.id, generation, "SessionBindingRestorer.ReleaseSessionBindingRestore", recovered)
				}
			}()
			errRelease = record.plugin.Capabilities.SessionBindingRestorer.ReleaseSessionBindingRestore(callCtx, event)
		}()
		<-finished
		cancelAttempt()

		if errRelease == nil {
			return true
		}
		if panicked {
			// Fused plugin is deactivated from active records.
			return true
		}
		reloadingNow, genAfter, _ := h.schedulerReloadSnapshot(pluginID)
		if baseCtx.Err() == nil && (reloadingNow || genAfter != genBefore || errors.Is(errRelease, errPluginClientClosed)) {
			reloadAttempts++
			if reloadAttempts <= maxReloadAttempts {
				continue
			}
		}
		errorAttempts++
		if errorAttempts < maxErrorAttempts && baseCtx.Err() == nil {
			continue
		}
		if !errors.Is(errRelease, errPluginClientClosed) {
			log.WithField("plugin_id", record.id).WithError(errRelease).Warn("pluginhost: session binding restore release notification failed; retaining for fail-closed retry")
		}
		return false
	}
}

func (h *Host) lookupFromSessionBindingRestoreRecord(
	lookupCtx context.Context,
	parentCtx context.Context,
	record capabilityRecord,
	sanitizedReq pluginapi.SessionBindingRestoreLookupRequest,
) (pluginapi.SessionBindingRestoreLookupResponse, pluginapi.SessionBindingRestoreLookupRequest, capabilityRecord, bool, error) {
	currentRecord := record
	if reloading, _, _ := h.schedulerReloadSnapshot(currentRecord.id); reloading {
		if !h.waitForSchedulerReload(lookupCtx, currentRecord.id) {
			if parentCtx != nil && parentCtx.Err() != nil {
				return pluginapi.SessionBindingRestoreLookupResponse{}, pluginapi.SessionBindingRestoreLookupRequest{}, currentRecord, false, parentCtx.Err()
			}
			return pluginapi.SessionBindingRestoreLookupResponse{}, pluginapi.SessionBindingRestoreLookupRequest{}, currentRecord, false, lookupCtx.Err()
		}
		refreshed, okRefreshed := h.sessionBindingRestorerRecordByID(currentRecord.id)
		if !okRefreshed {
			return pluginapi.SessionBindingRestoreLookupResponse{}, pluginapi.SessionBindingRestoreLookupRequest{}, currentRecord, false, nil
		}
		currentRecord = refreshed
	}

	_, genBefore, _ := h.schedulerReloadSnapshot(currentRecord.id)
	subReq := cloneSessionBindingRestoreLookupRequest(sanitizedReq)
	resp, called, errLookup := h.callSessionBindingRestorerLookup(lookupCtx, parentCtx, currentRecord, subReq)
	if !h.shouldRetrySessionBindingRestoreAfterReload(lookupCtx, parentCtx, currentRecord, genBefore) {
		if !h.sessionBindingRestorerRecordCurrent(currentRecord) {
			return pluginapi.SessionBindingRestoreLookupResponse{}, subReq, currentRecord, false, nil
		}
		return resp, subReq, currentRecord, called, errLookup
	}
	if !h.waitForSchedulerReload(lookupCtx, currentRecord.id) {
		if parentCtx != nil && parentCtx.Err() != nil {
			return pluginapi.SessionBindingRestoreLookupResponse{}, subReq, currentRecord, false, parentCtx.Err()
		}
		return pluginapi.SessionBindingRestoreLookupResponse{}, subReq, currentRecord, false, lookupCtx.Err()
	}
	refreshed, okRefreshed := h.sessionBindingRestorerRecordByID(currentRecord.id)
	if !okRefreshed {
		return pluginapi.SessionBindingRestoreLookupResponse{}, subReq, currentRecord, false, nil
	}
	retrySubReq := cloneSessionBindingRestoreLookupRequest(sanitizedReq)
	retryResp, retryCalled, errRetry := h.callSessionBindingRestorerLookup(lookupCtx, parentCtx, refreshed, retrySubReq)
	if !h.sessionBindingRestorerRecordCurrent(refreshed) {
		return pluginapi.SessionBindingRestoreLookupResponse{}, retrySubReq, refreshed, false, nil
	}
	return retryResp, retrySubReq, refreshed, retryCalled, errRetry
}

func (h *Host) shouldRetrySessionBindingRestoreAfterReload(
	lookupCtx context.Context,
	parentCtx context.Context,
	record capabilityRecord,
	genBefore uint64,
) bool {
	if h == nil || (parentCtx != nil && parentCtx.Err() != nil) || (lookupCtx != nil && lookupCtx.Err() != nil) {
		return false
	}
	reloading, genAfter, _ := h.schedulerReloadSnapshot(record.id)
	if reloading || genAfter != genBefore || !h.sessionBindingRestorerRecordCurrent(record) {
		return true
	}
	return false
}

func (h *Host) callSessionBindingRestorerLookup(
	lookupCtx context.Context,
	parentCtx context.Context,
	record capabilityRecord,
	req pluginapi.SessionBindingRestoreLookupRequest,
) (resp pluginapi.SessionBindingRestoreLookupResponse, handled bool, err error) {
	restorer := record.plugin.Capabilities.SessionBindingRestorer
	if h == nil || restorer == nil || !h.sessionBindingRestorerRecordCurrent(record) {
		return pluginapi.SessionBindingRestoreLookupResponse{}, false, nil
	}
	var generation uint64
	if record.loaded != nil {
		generation = record.loaded.runtimeGeneration
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			h.fusePluginForGeneration(record.id, generation, "SessionBindingRestorer.LookupSessionBindingRestore", recovered)
			resp = pluginapi.SessionBindingRestoreLookupResponse{}
			handled = false
			err = nil
		}
	}()

	req.Plugin = clonePluginMetadata(record.meta)
	resp, errLookup := restorer.LookupSessionBindingRestore(lookupCtx, req)
	if parentCtx != nil {
		if errCtx := parentCtx.Err(); errCtx != nil {
			log.WithField("plugin_id", record.id).WithError(errCtx).Debug("pluginhost: session binding restore lookup canceled by request")
			return pluginapi.SessionBindingRestoreLookupResponse{}, false, errCtx
		}
	}
	if errLookup != nil {
		if errors.Is(errLookup, context.DeadlineExceeded) || (lookupCtx != nil && errors.Is(lookupCtx.Err(), context.DeadlineExceeded)) {
			log.WithField("plugin_id", record.id).WithError(errLookup).Debug("pluginhost: session binding restore lookup timed out, falling back to normal selection")
		} else {
			log.WithField("plugin_id", record.id).WithError(errLookup).Warn("pluginhost: session binding restore lookup failed, falling back to normal selection")
		}
		return pluginapi.SessionBindingRestoreLookupResponse{}, false, errLookup
	}
	return resp, true, nil
}

func sanitizeSessionBindingRestoreLookupRequest(req pluginapi.SessionBindingRestoreLookupRequest) pluginapi.SessionBindingRestoreLookupRequest {
	candidates := make([]pluginapi.SchedulerAuthCandidate, 0, len(req.Candidates))
	for _, candidate := range req.Candidates {
		id := strings.TrimSpace(candidate.ID)
		if id == "" {
			continue
		}
		candidates = append(candidates, pluginapi.SchedulerAuthCandidate{
			ID:       id,
			Provider: strings.ToLower(strings.TrimSpace(candidate.Provider)),
			Priority: candidate.Priority,
		})
	}
	now := req.Now
	if now.IsZero() {
		now = time.Now()
	}
	return pluginapi.SessionBindingRestoreLookupRequest{
		BindingKey:       strings.TrimSpace(req.BindingKey),
		SessionKey:       strings.TrimSpace(req.SessionKey),
		AliasSessionKeys: normalizeOpaqueKeySlice(req.AliasSessionKeys),
		Provider:         strings.ToLower(strings.TrimSpace(req.Provider)),
		Model:            strings.ToLower(strings.TrimSpace(req.Model)),
		AffinityTTL:      req.AffinityTTL,
		HostStartedAt:    req.HostStartedAt,
		Now:              now,
		Candidates:       candidates,
	}
}

func cloneSessionBindingRestoreLookupRequest(req pluginapi.SessionBindingRestoreLookupRequest) pluginapi.SessionBindingRestoreLookupRequest {
	if len(req.Candidates) > 0 {
		candidates := make([]pluginapi.SchedulerAuthCandidate, len(req.Candidates))
		copy(candidates, req.Candidates)
		req.Candidates = candidates
	} else {
		req.Candidates = nil
	}
	req.AliasSessionKeys = cloneStringSlice(req.AliasSessionKeys)
	return req
}

func normalizeSessionBindingRestoreLookupResponse(
	resp pluginapi.SessionBindingRestoreLookupResponse,
	req pluginapi.SessionBindingRestoreLookupRequest,
) (pluginapi.SessionBindingRestoreLookupResponse, bool, string) {
	if !resp.Handled {
		return pluginapi.SessionBindingRestoreLookupResponse{}, false, "abstained"
	}
	authID := strings.TrimSpace(resp.AuthID)
	if authID == "" {
		return pluginapi.SessionBindingRestoreLookupResponse{}, false, "missing auth id"
	}
	if !schedulerCandidateExists(req.Candidates, authID) {
		return pluginapi.SessionBindingRestoreLookupResponse{}, false, "unknown auth id"
	}
	if resp.LastActiveAt.IsZero() {
		return pluginapi.SessionBindingRestoreLookupResponse{}, false, "missing last_active_at"
	}
	checkNow := req.Now
	if checkNow.IsZero() {
		checkNow = time.Now()
	}
	if !req.HostStartedAt.IsZero() && resp.LastActiveAt.After(req.HostStartedAt) {
		return pluginapi.SessionBindingRestoreLookupResponse{}, false, "binding postdates host start"
	}
	if resp.LastActiveAt.After(checkNow) {
		return pluginapi.SessionBindingRestoreLookupResponse{}, false, "last_active_at in future"
	}
	if req.AffinityTTL <= 0 || checkNow.Sub(resp.LastActiveAt) >= req.AffinityTTL {
		return pluginapi.SessionBindingRestoreLookupResponse{}, false, "binding expired by host ttl"
	}
	if !resp.ExpiresAt.IsZero() && !checkNow.Before(resp.ExpiresAt) {
		return pluginapi.SessionBindingRestoreLookupResponse{}, false, "binding expired by expires_at"
	}
	return pluginapi.SessionBindingRestoreLookupResponse{
		AuthID:       authID,
		Handled:      true,
		LastActiveAt: resp.LastActiveAt,
		ExpiresAt:    resp.ExpiresAt,
		CrossAccount: resp.CrossAccount,
	}, true, ""
}

func normalizeSessionBindingRestoreEvent(event pluginapi.SessionBindingRestoreEvent, defaultKind string) (pluginapi.SessionBindingRestoreEvent, bool) {
	kind := strings.ToLower(strings.TrimSpace(event.Kind))
	if kind == "" {
		kind = defaultKind
	}
	switch kind {
	case pluginapi.SessionBindingRestoreEventCommitted, pluginapi.SessionBindingRestoreEventRestored:
	default:
		return pluginapi.SessionBindingRestoreEvent{}, false
	}
	bindingKey := strings.TrimSpace(event.BindingKey)
	sessionKey := strings.TrimSpace(event.SessionKey)
	authID := strings.TrimSpace(event.AuthID)
	if bindingKey == "" || sessionKey == "" || authID == "" {
		return pluginapi.SessionBindingRestoreEvent{}, false
	}
	event.Kind = kind
	event.BindingKey = bindingKey
	event.SessionKey = sessionKey
	event.AliasSessionKeys = normalizeOpaqueKeySlice(event.AliasSessionKeys)
	event.Provider = strings.ToLower(strings.TrimSpace(event.Provider))
	event.Model = strings.ToLower(strings.TrimSpace(event.Model))
	event.AuthID = authID
	event.Committed = true
	return event, true
}

func normalizeSessionBindingRestoreReleaseEvent(event pluginapi.SessionBindingRestoreReleaseEvent) (pluginapi.SessionBindingRestoreReleaseEvent, bool) {
	authID := strings.TrimSpace(event.AuthID)
	sessionKeys := normalizeOpaqueKeySlice(event.SessionKeys)
	bindingKeys := normalizeOpaqueKeySlice(event.BindingKeys)
	excludeModels := normalizeLowerStringSlice(event.ExcludeModels)
	if authID == "" && len(sessionKeys) == 0 && len(bindingKeys) == 0 {
		return pluginapi.SessionBindingRestoreReleaseEvent{}, false
	}
	if event.ReleasedAt.IsZero() {
		event.ReleasedAt = time.Now()
	}
	return pluginapi.SessionBindingRestoreReleaseEvent{
		SessionKeys:   sessionKeys,
		BindingKeys:   bindingKeys,
		AuthID:        authID,
		ExcludeModels: excludeModels,
		ReleasedAt:    event.ReleasedAt,
	}, true
}

func cloneSessionBindingRestoreReleaseEvent(event pluginapi.SessionBindingRestoreReleaseEvent) pluginapi.SessionBindingRestoreReleaseEvent {
	event.SessionKeys = cloneStringSlice(event.SessionKeys)
	event.BindingKeys = cloneStringSlice(event.BindingKeys)
	event.ExcludeModels = cloneStringSlice(event.ExcludeModels)
	return event
}

func normalizeOpaqueKeySlice(keys []string) []string {
	if len(keys) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(keys))
	out := make([]string, 0, len(keys))
	for _, rawKey := range keys {
		key := strings.TrimSpace(rawKey)
		if key == "" {
			continue
		}
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, key)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func normalizeLowerStringSlice(items []string) []string {
	if len(items) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(items))
	out := make([]string, 0, len(items))
	for _, raw := range items {
		val := strings.ToLower(strings.TrimSpace(raw))
		if val == "" {
			continue
		}
		if _, exists := seen[val]; exists {
			continue
		}
		seen[val] = struct{}{}
		out = append(out, val)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
