// dispatcher.go implements auth update dispatching and queue management.
// It batches, deduplicates, and delivers auth updates to registered consumers.
package watcher

import (
	"context"
	"fmt"
	"maps"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/watcher/synthesizer"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

var snapshotCoreAuthsFunc = snapshotCoreAuthsWithIncomplete

func (w *Watcher) setAuthUpdateQueue(queue chan<- AuthUpdate) {
	w.clientsMutex.Lock()
	defer w.clientsMutex.Unlock()
	w.authQueue = queue
	if w.dispatchCond == nil {
		w.dispatchCond = sync.NewCond(&w.dispatchMu)
	}
	if w.dispatchCancel != nil {
		w.dispatchCancel()
		if w.dispatchCond != nil {
			w.dispatchMu.Lock()
			w.dispatchCond.Broadcast()
			w.dispatchMu.Unlock()
		}
		w.dispatchCancel = nil
	}
	if queue != nil {
		ctx, cancel := context.WithCancel(context.Background())
		w.dispatchCancel = cancel
		go w.dispatchLoop(ctx)
	}
}

func (w *Watcher) dispatchRuntimeAuthUpdate(update AuthUpdate) bool {
	if w == nil {
		return false
	}
	w.clientsMutex.Lock()
	if w.runtimeAuths == nil {
		w.runtimeAuths = make(map[string]*coreauth.Auth)
	}
	switch update.Action {
	case AuthUpdateActionAdd, AuthUpdateActionModify:
		if update.Auth != nil && update.Auth.ID != "" {
			clone := update.Auth.Clone()
			w.runtimeAuths[clone.ID] = clone
			if w.currentAuths == nil {
				w.currentAuths = make(map[string]*coreauth.Auth)
			}
			w.currentAuths[clone.ID] = clone.Clone()
			delete(w.persistedAuthRevisions, clone.ID)
		}
	case AuthUpdateActionDelete:
		id := update.ID
		if id == "" && update.Auth != nil {
			id = update.Auth.ID
		}
		if id != "" {
			delete(w.runtimeAuths, id)
			delete(w.persistedAuthRevisions, id)
			if w.currentAuths != nil {
				delete(w.currentAuths, id)
			}
			if w.pendingProviderReloadAuths != nil {
				delete(w.pendingProviderReloadAuths, id)
			}
		}
	}
	updates := []AuthUpdate{update}
	w.stampAuthUpdatesLocked(updates)
	w.clientsMutex.Unlock()
	if w.getAuthQueue() == nil {
		return false
	}
	w.dispatchAuthUpdates(updates)
	return true
}

func (w *Watcher) dispatchPersistedAuthUpdate(update AuthUpdate) bool {
	ok, _ := w.dispatchPersistedAuthUpdateWithRevision(&update)
	return ok
}

func (w *Watcher) dispatchPersistedAuthUpdateWithRevision(update *AuthUpdate) (bool, uint64) {
	if w == nil || update == nil {
		return false, 0
	}
	if update.Auth == nil || update.Auth.ID == "" {
		return false, 0
	}
	path := ""
	if update.Auth.Attributes != nil {
		path = update.Auth.Attributes["path"]
		if path == "" {
			path = update.Auth.Attributes["source"]
		}
	}
	if strings.TrimSpace(path) == "" {
		return false, 0
	}
	clone := update.Auth.Clone()
	w.clientsMutex.Lock()
	normalized := w.authFileKeyLocked(path)
	// Supersede any in-flight read of this file before indexing the upload.
	if _, observed := w.fileObservations[normalized]; observed {
		w.fileObservations[normalized]++
	}
	w.indexAuthPathLocked(normalized, clone.ID)
	if w.currentAuths == nil {
		w.currentAuths = make(map[string]*coreauth.Auth)
	}
	w.currentAuths[clone.ID] = clone
	if update.ID == "" {
		update.ID = clone.ID
	}
	updateCopy := *update
	updateCopy.Auth = clone.Clone()
	updates := []AuthUpdate{updateCopy}
	w.stampAuthUpdatesLocked(updates)
	rev := updates[0].revision
	if w.persistedAuthRevisions == nil {
		w.persistedAuthRevisions = make(map[string]uint64)
	}
	w.persistedAuthRevisions[clone.ID] = rev
	update.revision = rev
	w.clientsMutex.Unlock()
	if w.getAuthQueue() == nil {
		return false, rev
	}
	w.dispatchAuthUpdates(updates)
	return true, rev
}

// SeedCodexAuths lets the first plugin scan reconcile logins already loaded
// by the store, just like a provider reload. The watcher only scans one level.
func (w *Watcher) SeedCodexAuths(loaded []*coreauth.Auth) {
	w.clientsMutex.Lock()
	defer w.clientsMutex.Unlock()
	dir := w.currentAuthDirLocked()
	for _, auth := range loaded {
		if auth == nil {
			continue
		}
		isCodex := coreauth.IsCodexAuthRecord(auth)
		if auth.PluginFileType != "" {
			isCodex = strings.EqualFold(auth.PluginFileType, "codex")
		}
		path := fileBackedAuthPath(auth)
		if !isCodex || !strings.EqualFold(filepath.Ext(path), ".json") || !w.isPathInAuthDir(path, dir) {
			continue
		}
		if w.pendingProviderReloadAuths == nil {
			w.pendingProviderReloadAuths = make(map[string]*coreauth.Auth)
		}
		w.pendingProviderReloadAuths[auth.ID] = auth
	}
}

func (w *Watcher) refreshAuthState(force bool) {
	var (
		cfg             *config.Config
		authDir         string
		parser          synthesizer.PluginAuthParser
		previous        map[string]uint64
		previousFiles   map[string]uint64
		auths           []*coreauth.Auth
		incompleteFiles map[string]struct{}
	)
	for {
		w.clientsMutex.Lock()
		w.activeAuthScans++
		cfg = w.config
		authDir = w.currentAuthDirLocked()
		parser = w.pluginAuthParser
		previous = maps.Clone(w.authRevisions)
		previousFiles = maps.Clone(w.fileObservations)
		w.clientsMutex.Unlock()

		auths, incompleteFiles = snapshotCoreAuthsFunc(cfg, authDir, parser)

		w.clientsMutex.Lock()
		w.activeAuthScans--
		currentAuthDir := w.currentAuthDirLocked()
		if authDir == currentAuthDir || w.sameNormalizedAuthPath(authDir, currentAuthDir) {
			break
		}
		w.clientsMutex.Unlock()
	}
	var incompletePaths map[string]struct{}
	if len(incompleteFiles) > 0 {
		incompletePaths = make(map[string]struct{}, len(incompleteFiles)*2)
		for path := range incompleteFiles {
			normalized := w.authFileKeyLocked(path)
			if normalized == "" {
				continue
			}
			incompletePaths[normalized] = struct{}{}
			var normalizedAbs string
			if abs, errAbs := filepath.Abs(normalized); errAbs == nil {
				normalizedAbs = w.normalizeAuthPath(abs)
				if normalizedAbs != "" {
					incompletePaths[normalizedAbs] = struct{}{}
				}
			}
			if previousFiles[normalized] == w.fileObservations[normalized] &&
				(normalizedAbs == "" || previousFiles[normalizedAbs] == w.fileObservations[normalizedAbs]) {
				if _, known := w.lastAuthHashes[normalized]; known {
					w.lastAuthHashes[normalized] = ""
				}
				if normalizedAbs != "" {
					if _, known := w.lastAuthHashes[normalizedAbs]; known {
						w.lastAuthHashes[normalizedAbs] = ""
					}
				}
			}
		}
	}
	incompletePathOrDir := func(rawPath string, checkDir bool) bool {
		if len(incompletePaths) == 0 {
			return false
		}
		target := rawPath
		if checkDir {
			if strings.TrimSpace(rawPath) == "" {
				return false
			}
			target = filepath.Dir(rawPath)
		}
		normalized := w.authFileKeyLocked(target)
		if normalized == "" {
			return false
		}
		if _, ok := incompletePaths[normalized]; ok {
			return true
		}
		if abs, errAbs := filepath.Abs(normalized); errAbs == nil {
			if _, ok := incompletePaths[w.normalizeAuthPath(abs)]; ok {
				return true
			}
		}
		return false
	}
	if len(incompletePaths) > 0 {
		for knownPath := range w.lastAuthHashes {
			if !incompletePathOrDir(knownPath, true) {
				continue
			}
			var knownAbs string
			if abs, errAbs := filepath.Abs(knownPath); errAbs == nil {
				knownAbs = w.normalizeAuthPath(abs)
			}
			if previousFiles[knownPath] == w.fileObservations[knownPath] &&
				(knownAbs == "" || previousFiles[knownAbs] == w.fileObservations[knownAbs]) {
				w.lastAuthHashes[knownPath] = ""
			}
		}
	}
	authPath := func(auth *coreauth.Auth) string {
		path := auth.Attributes[coreauth.AttributePath]
		if path == "" {
			path = auth.Attributes[coreauth.AttributeSource]
		}
		return w.authFileKeyLocked(path)
	}
	// A full scan may finish after a newer file or persisted-auth update. Keep
	// those concurrent changes, including deletions, instead of publishing stale data.
	changedDuringScan := func(auth *coreauth.Auth) bool {
		normalized := authPath(auth)
		return previous[auth.ID] != w.authRevisions[auth.ID] ||
			previousFiles[normalized] != w.fileObservations[normalized]
	}
	persistedDuringScan := func(auth *coreauth.Auth) bool {
		if previous[auth.ID] == w.authRevisions[auth.ID] {
			return false
		}
		if !auth.HasFileSnapshot() {
			return true
		}
		return w.persistedAuthRevisions[auth.ID] == w.authRevisions[auth.ID]
	}
	incompleteDuringScan := func(auth *coreauth.Auth) bool {
		if incompletePathOrDir(authPath(auth), false) {
			return true
		}
		// An unreadable auth directory is recorded as incomplete for every file in it.
		return incompletePathOrDir(auth.Attributes[coreauth.AttributePath], true)
	}
	isFileBackedAuth := func(auth *coreauth.Auth) bool {
		if auth == nil || len(auth.Attributes) == 0 {
			return false
		}
		if auth.Attributes[coreauth.AttributePath] != "" {
			return true
		}
		source := auth.Attributes[coreauth.AttributeSource]
		return source != "" && !strings.HasPrefix(source, "config:")
	}
	belongsToCurrentAuthDir := func(auth *coreauth.Auth) bool {
		if !isFileBackedAuth(auth) || authDir == "" {
			return true
		}
		rawPath := fileBackedAuthPath(auth)
		if rawPath == "" || filepath.Dir(w.normalizeAuthPath(rawPath)) == "." {
			return true
		}
		return w.isPathInAuthDir(rawPath, authDir)
	}
	for index, auth := range auths {
		if auth != nil && (changedDuringScan(auth) || incompleteDuringScan(auth)) {
			auths[index] = nil
		}
	}
	providerReloadAuths := w.pendingProviderReloadAuths
	w.pendingProviderReloadAuths = nil
	if len(providerReloadAuths) > 0 {
		scannedIDs := make(map[string]struct{}, len(auths))
		for _, auth := range auths {
			if auth != nil && auth.ID != "" {
				scannedIDs[auth.ID] = struct{}{}
			}
		}
		for id, auth := range providerReloadAuths {
			if auth == nil || previous[id] != w.authRevisions[id] || !belongsToCurrentAuthDir(auth) {
				continue
			}
			if _, exists := w.currentAuths[id]; exists {
				continue
			}
			if incompleteDuringScan(auth) {
				if isFileBackedAuth(auth) {
					w.indexFileBackedAuthLocked(auth)
				}
				auths = append(auths, auth.Clone())
				continue
			}
			if _, scanned := scannedIDs[id]; !scanned {
				if w.currentAuths == nil {
					w.currentAuths = make(map[string]*coreauth.Auth)
				}
				w.currentAuths[id] = auth
			}
		}
	}
	var rereadPaths []string
	rereadSeen := make(map[string]struct{})
	for _, auth := range w.currentAuths {
		if auth == nil || !belongsToCurrentAuthDir(auth) {
			continue
		}
		if !changedDuringScan(auth) && !incompleteDuringScan(auth) {
			continue
		}
		if isFileBackedAuth(auth) {
			w.indexFileBackedAuthLocked(auth)
			if persistedDuringScan(auth) && !incompleteDuringScan(auth) {
				delete(w.persistedAuthRevisions, auth.ID)
				rawPath := auth.Attributes[coreauth.AttributePath]
				if rawPath == "" {
					rawPath = auth.Attributes[coreauth.AttributeSource]
				}
				normalized := w.invalidateAuthFileHashLocked(rawPath)
				if normalized != "" {
					if _, exists := rereadSeen[normalized]; !exists {
						rereadSeen[normalized] = struct{}{}
						rereadPaths = append(rereadPaths, rawPath)
					}
				}
			}
		}
		auths = append(auths, auth.Clone())
	}
	if len(w.runtimeAuths) > 0 {
		for _, a := range w.runtimeAuths {
			if a != nil {
				auths = append(auths, a.Clone())
			}
		}
	}
	updates := w.prepareAuthUpdatesLocked(auths, force)
	w.clientsMutex.Unlock()
	w.dispatchAuthUpdates(updates)
	for _, path := range rereadPaths {
		w.addOrUpdateClient(path)
	}
}

func fileBackedAuthPath(auth *coreauth.Auth) string {
	if auth == nil || len(auth.Attributes) == 0 {
		return ""
	}
	path := auth.Attributes[coreauth.AttributePath]
	if path == "" {
		source := auth.Attributes[coreauth.AttributeSource]
		if !strings.HasPrefix(source, "config:") {
			path = source
		}
	}
	return path
}

func (w *Watcher) indexFileBackedAuthLocked(auth *coreauth.Auth) {
	if auth == nil || auth.ID == "" {
		return
	}
	w.indexAuthPathLocked(w.authFileKeyLocked(fileBackedAuthPath(auth)), auth.ID)
}

func (w *Watcher) indexAuthPathLocked(normalized, id string) {
	if normalized == "" {
		return
	}
	if w.fileAuthsByPath == nil {
		w.fileAuthsByPath = make(map[string]map[string]*coreauth.Auth)
	}
	pathAuths := w.fileAuthsByPath[normalized]
	if pathAuths == nil {
		pathAuths = make(map[string]*coreauth.Auth)
		w.fileAuthsByPath[normalized] = pathAuths
	}
	pathAuths[id] = nil
	if abs, errAbs := filepath.Abs(normalized); errAbs == nil {
		if normalizedAbs := w.normalizeAuthPath(abs); normalizedAbs != "" && normalizedAbs != normalized {
			if absAuths := w.fileAuthsByPath[normalizedAbs]; absAuths != nil {
				absAuths[id] = nil
			}
		}
	}
}

func (w *Watcher) prepareAuthUpdatesLocked(auths []*coreauth.Auth, force bool) []AuthUpdate {
	newState := make(map[string]*coreauth.Auth, len(auths))
	orderedIDs := make([]string, 0, len(auths))
	for _, auth := range auths {
		if auth == nil || auth.ID == "" {
			continue
		}
		if _, exists := newState[auth.ID]; !exists {
			orderedIDs = append(orderedIDs, auth.ID)
		}
		cloned := auth.Clone()
		newState[auth.ID] = cloned
		w.indexFileBackedAuthLocked(cloned)
	}
	updates := make([]AuthUpdate, 0, len(newState)+len(w.currentAuths))
	for _, id := range orderedIDs {
		auth := newState[id]
		if auth == nil {
			continue
		}
		if existing, ok := w.currentAuths[id]; !ok {
			updates = append(updates, AuthUpdate{Action: AuthUpdateActionAdd, ID: id, Auth: auth.Clone()})
		} else if force || !authEqual(existing, auth) {
			updates = append(updates, AuthUpdate{Action: AuthUpdateActionModify, ID: id, Auth: auth.Clone()})
		}
	}
	// A missing ID in a full scan does not imply its source file was removed.
	// Leave these deletes unmarked so content/config changes still remove auths.
	for id := range w.currentAuths {
		if _, ok := newState[id]; !ok {
			updates = append(updates, AuthUpdate{Action: AuthUpdateActionDelete, ID: id})
		}
	}
	for path, pathAuths := range w.fileAuthsByPath {
		for id := range pathAuths {
			auth, ok := newState[id]
			if !ok {
				delete(pathAuths, id)
				continue
			}
			if authPath := fileBackedAuthPath(auth); authPath != "" && !w.sameNormalizedAuthPath(path, authPath) {
				delete(pathAuths, id)
			}
		}
		if len(pathAuths) == 0 {
			delete(w.fileAuthsByPath, path)
		}
	}
	w.currentAuths = newState
	w.stampAuthUpdatesLocked(updates)
	if w.authQueue == nil {
		return nil
	}
	return updates
}

// stampAuthUpdatesLocked records observations even without a queue and retains
// deletion revisions so a scan cannot resurrect an auth that appeared then vanished.
func (w *Watcher) stampAuthUpdatesLocked(updates []AuthUpdate) {
	if len(updates) == 0 {
		return
	}
	if w.authRevisions == nil {
		w.authRevisions = make(map[string]uint64)
	}
	for index := range updates {
		update := &updates[index]
		if update.ID == "" && update.Auth != nil {
			update.ID = update.Auth.ID
		}
		if update.ID == "" {
			continue
		}
		w.authRevisions[update.ID]++
		update.revision = w.authRevisions[update.ID]
	}
}

func (w *Watcher) dispatchAuthUpdates(updates []AuthUpdate) {
	if len(updates) == 0 {
		return
	}
	// Keep revision validation and enqueue atomic with respect to state changes.
	w.clientsMutex.RLock()
	defer w.clientsMutex.RUnlock()
	if w.authQueue == nil {
		return
	}
	baseTS := time.Now().UnixNano()
	w.dispatchMu.Lock()
	if w.pendingUpdates == nil {
		w.pendingUpdates = make(map[string]AuthUpdate)
	}
	for idx, update := range updates {
		if update.revision != 0 && update.revision < w.authRevisions[update.ID] {
			continue
		}
		key := w.authUpdateKey(update, baseTS+int64(idx))
		if _, exists := w.pendingUpdates[key]; !exists {
			w.pendingOrder = append(w.pendingOrder, key)
		}
		w.pendingUpdates[key] = update
	}
	if w.dispatchCond != nil {
		w.dispatchCond.Signal()
	}
	w.dispatchMu.Unlock()
}

func (w *Watcher) authUpdateKey(update AuthUpdate, ts int64) string {
	if update.ID != "" {
		return update.ID
	}
	return fmt.Sprintf("%s:%d", update.Action, ts)
}

func (w *Watcher) dispatchLoop(ctx context.Context) {
	for {
		batch, ok := w.nextPendingBatch(ctx)
		if !ok {
			return
		}
		queue := w.getAuthQueue()
		if queue == nil {
			if ctx.Err() != nil {
				return
			}
			time.Sleep(10 * time.Millisecond)
			continue
		}
		for _, update := range batch {
			select {
			case queue <- update:
			case <-ctx.Done():
				return
			}
		}
	}
}

func (w *Watcher) nextPendingBatch(ctx context.Context) ([]AuthUpdate, bool) {
	w.dispatchMu.Lock()
	defer w.dispatchMu.Unlock()
	for len(w.pendingOrder) == 0 {
		if ctx.Err() != nil {
			return nil, false
		}
		w.dispatchCond.Wait()
		if ctx.Err() != nil {
			return nil, false
		}
	}
	batch := make([]AuthUpdate, 0, len(w.pendingOrder))
	for _, key := range w.pendingOrder {
		batch = append(batch, w.pendingUpdates[key])
		delete(w.pendingUpdates, key)
	}
	w.pendingOrder = w.pendingOrder[:0]
	return batch, true
}

func (w *Watcher) getAuthQueue() chan<- AuthUpdate {
	w.clientsMutex.RLock()
	defer w.clientsMutex.RUnlock()
	return w.authQueue
}

func (w *Watcher) stopDispatch() {
	if w.dispatchCancel != nil {
		w.dispatchCancel()
		w.dispatchCancel = nil
	}
	w.dispatchMu.Lock()
	w.pendingOrder = nil
	w.pendingUpdates = nil
	if w.dispatchCond != nil {
		w.dispatchCond.Broadcast()
	}
	w.dispatchMu.Unlock()
	w.clientsMutex.Lock()
	w.authQueue = nil
	w.clientsMutex.Unlock()
}

func authEqual(a, b *coreauth.Auth) bool {
	if a != nil && b != nil && a.HasFileSnapshot() && b.HasFileSnapshot() && !a.SameFileSnapshot(b) {
		return false
	}
	return reflect.DeepEqual(normalizeAuth(a), normalizeAuth(b))
}

func normalizeAuth(a *coreauth.Auth) *coreauth.Auth {
	if a == nil {
		return nil
	}
	clone := a.Clone()
	clone.ClearFileSnapshot()
	clone.CreatedAt = time.Time{}
	clone.UpdatedAt = time.Time{}
	clone.LastRefreshedAt = time.Time{}
	clone.NextRefreshAfter = time.Time{}
	clone.Runtime = nil
	clone.Quota.NextRecoverAt = time.Time{}
	if clone.Metadata != nil {
		delete(clone.Metadata, "antigravity_capability_hints")
	}
	return clone
}

func snapshotCoreAuths(cfg *config.Config, authDir string, parser synthesizer.PluginAuthParser) []*coreauth.Auth {
	auths, _ := snapshotCoreAuthsWithIncomplete(cfg, authDir, parser)
	return auths
}

func snapshotCoreAuthsWithIncomplete(cfg *config.Config, authDir string, parser synthesizer.PluginAuthParser) ([]*coreauth.Auth, map[string]struct{}) {
	ctx := &synthesizer.SynthesisContext{
		Config:           cfg,
		AuthDir:          authDir,
		Now:              time.Now(),
		IDGenerator:      synthesizer.NewStableIDGenerator(),
		PluginAuthParser: parser,
	}

	var out []*coreauth.Auth

	configSynth := synthesizer.NewConfigSynthesizer()
	if auths, err := configSynth.Synthesize(ctx); err == nil {
		out = append(out, auths...)
	}

	fileSynth := synthesizer.NewFileSynthesizer()
	if auths, err := fileSynth.Synthesize(ctx); err == nil {
		out = append(out, auths...)
	}

	return out, ctx.IncompleteFiles
}
