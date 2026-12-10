package cache

import (
	"bytes"
	"context"
	"crypto/rand"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/ojson"
	homekv "github.com/router-for-me/CLIProxyAPI/v8/internal/home"
	internalsignature "github.com/router-for-me/CLIProxyAPI/v8/internal/signature"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	log "github.com/sirupsen/logrus"
)

const (
	// AntigravityReasoningReplayCacheTTL limits how long encrypted reasoning replay
	// items stay in process memory.
	AntigravityReasoningReplayCacheTTL = 1 * time.Hour

	// AntigravityReasoningReplayCacheMaxEntries bounds process memory for replay
	// continuity. Oldest entries are evicted first.
	AntigravityReasoningReplayCacheMaxEntries = 10240

	// AntigravityReasoningReplayCacheEvictBatchSize leaves headroom after the cache
	// reaches capacity so high write volume does not rescan the map every turn.
	AntigravityReasoningReplayCacheEvictBatchSize = 128

	minAntigravityThoughtSignatureReplayLen = 16

	// AntigravityReasoningReplayCacheMaxItemsPerEntry and MaxBytesPerEntry
	// bound one logical conversation. Oversized chains are not partially cached,
	// because dropping an arbitrary prefix would break native signature ordering.
	AntigravityReasoningReplayCacheMaxItemsPerEntry = 4096
	AntigravityReasoningReplayCacheMaxBytesPerEntry = 16 << 20

	// JSON encodes each normalized []byte item as base64. Leave enough room for
	// that expansion while rejecting oversized Home values before unmarshalling.
	antigravityReasoningReplayCacheMaxSerializedBytes = 24 << 20
)

type antigravityReasoningReplayEntry struct {
	Items     [][]byte
	Timestamp time.Time
	Revision  uint64
	Branch    string
	Deleted   bool
}

const antigravityReasoningReplayGenerationItemType = "cpa_antigravity_replay_generation"

// AntigravityReasoningReplaySnapshot identifies the exact replay state read for
// one request. Its fields are intentionally opaque outside this package.
type AntigravityReasoningReplaySnapshot struct {
	raw           []byte
	items         [][]byte
	loaded        bool
	found         bool
	revision      uint64
	branch        string
	evictionEpoch uint64
}

var (
	antigravityReasoningReplayMu            sync.Mutex
	antigravityReasoningReplayEntries       = make(map[string]antigravityReasoningReplayEntry)
	antigravityReasoningReplayNextRevision  uint64
	antigravityReasoningReplayEvictionEpoch uint64
)

type antigravityReasoningReplayKVClient interface {
	KVGet(ctx context.Context, key string) ([]byte, bool, error)
	KVSet(ctx context.Context, key string, value []byte, opts homekv.KVSetOptions) (bool, error)
	KVCompareAndSwap(ctx context.Context, key string, expected []byte, expectedExists bool, value []byte, ttl time.Duration) (bool, error)
	KVExpire(ctx context.Context, key string, ttl time.Duration) (bool, error)
}

var currentAntigravityReasoningReplayKVClient = func() (antigravityReasoningReplayKVClient, bool, error) {
	return homekv.CurrentKVClient()
}

// CacheAntigravityReasoningReplayItem stores a final GPT/Codex reasoning item for
// stateless replay. The stored item is normalized to the minimal shape accepted
// by Responses input replay.
func CacheAntigravityReasoningReplayItem(modelName, sessionKey string, item []byte) bool {
	return CacheAntigravityReasoningReplayItems(modelName, sessionKey, [][]byte{item})
}

// CacheAntigravityReasoningReplayItems stores the final GPT/Codex assistant output
// items needed to replay a stateless next turn.
func CacheAntigravityReasoningReplayItems(modelName, sessionKey string, items [][]byte) bool {
	return CacheAntigravityReasoningReplayItemsBestEffort(context.Background(), modelName, sessionKey, items)
}

// CacheAntigravityReasoningReplayItemsBestEffort stores replay items for completed response paths.
func CacheAntigravityReasoningReplayItemsBestEffort(ctx context.Context, modelName, sessionKey string, items [][]byte) bool {
	key := antigravityReasoningReplayCacheKey(modelName, sessionKey)
	if key == "" {
		return false
	}
	normalized, ok := normalizeAntigravityReasoningReplayItems(items)
	if !ok {
		return false
	}
	if client, homeMode, errClient := currentAntigravityReasoningReplayKVClient(); homeMode {
		if errClient != nil {
			log.Errorf("home kv best-effort antigravity reasoning replay set failed prefix=cpa:antigravity:*: %v", errClient)
			return false
		}
		raw, errMarshal := marshalAntigravityReasoningReplayHomeValue(normalized, "")
		if errMarshal != nil {
			log.Errorf("home kv best-effort antigravity reasoning replay set failed prefix=cpa:antigravity:*: %v", errMarshal)
			return false
		}
		written, errSet := client.KVSet(ctx, antigravityReasoningReplayKVKey(modelName, sessionKey), raw, homekv.KVSetOptions{EX: AntigravityReasoningReplayCacheTTL})
		if errSet != nil {
			log.Errorf("home kv best-effort antigravity reasoning replay set failed prefix=cpa:antigravity:*: %v", errSet)
			return false
		}
		return written
	}

	cacheCleanupOnce.Do(startCacheCleanup)
	now := time.Now()
	antigravityReasoningReplayMu.Lock()
	defer antigravityReasoningReplayMu.Unlock()
	antigravityReasoningReplayNextRevision++
	antigravityReasoningReplayEntries[key] = antigravityReasoningReplayEntry{
		Items:     normalized,
		Timestamp: now,
		Revision:  antigravityReasoningReplayNextRevision,
		Branch:    newAntigravityReasoningReplayGeneration(),
	}
	if len(antigravityReasoningReplayEntries) > AntigravityReasoningReplayCacheMaxEntries {
		evictOldestAntigravityReasoningReplayEntries(AntigravityReasoningReplayCacheEvictBatchSize)
	}
	return true
}

// GetAntigravityReasoningReplayItem retrieves a normalized reasoning replay item.
func GetAntigravityReasoningReplayItem(modelName, sessionKey string) ([]byte, bool) {
	items, ok := GetAntigravityReasoningReplayItems(modelName, sessionKey)
	if !ok || len(items) == 0 {
		return nil, false
	}
	return items[0], true
}

// GetAntigravityReasoningReplayItems retrieves normalized assistant output items.
func GetAntigravityReasoningReplayItems(modelName, sessionKey string) ([][]byte, bool) {
	items, ok, err := GetAntigravityReasoningReplayItemsRequired(context.Background(), modelName, sessionKey)
	if err == nil {
		return items, ok
	}
	return nil, false
}

// GetAntigravityReasoningReplayItemsRequired retrieves replay items for request-time paths.
func GetAntigravityReasoningReplayItemsRequired(ctx context.Context, modelName, sessionKey string) ([][]byte, bool, error) {
	items, _, found, errGet := GetAntigravityReasoningReplayItemsWithSnapshotRequired(ctx, modelName, sessionKey)
	return items, found, errGet
}

// PeekAntigravityReasoningReplayItemsRequired retrieves existing replay items
// without creating an absence reservation tombstone on a cache miss. Use this
// for read-only paths such as CountTokens that never commit or delete a turn.
func PeekAntigravityReasoningReplayItemsRequired(ctx context.Context, modelName, sessionKey string) ([][]byte, bool, error) {
	items, _, found, errGet := getAntigravityReasoningReplayItemsWithSnapshot(ctx, modelName, sessionKey, false)
	return items, found, errGet
}

// PeekAntigravityReasoningReplayItemsWithSnapshotRequired retrieves existing
// replay items and their snapshot without creating an absence reservation
// tombstone on a cache miss.
func PeekAntigravityReasoningReplayItemsWithSnapshotRequired(ctx context.Context, modelName, sessionKey string) ([][]byte, AntigravityReasoningReplaySnapshot, bool, error) {
	return getAntigravityReasoningReplayItemsWithSnapshot(ctx, modelName, sessionKey, false)
}

// GetAntigravityReasoningReplayItemsWithSnapshotRequired retrieves replay items
// and the exact cache state that guarded this request.
func GetAntigravityReasoningReplayItemsWithSnapshotRequired(ctx context.Context, modelName, sessionKey string) ([][]byte, AntigravityReasoningReplaySnapshot, bool, error) {
	return getAntigravityReasoningReplayItemsWithSnapshot(ctx, modelName, sessionKey, true)
}

func getAntigravityReasoningReplayItemsWithSnapshot(ctx context.Context, modelName, sessionKey string, reserveOnMiss bool) ([][]byte, AntigravityReasoningReplaySnapshot, bool, error) {
	key := antigravityReasoningReplayCacheKey(modelName, sessionKey)
	if key == "" {
		return nil, AntigravityReasoningReplaySnapshot{}, false, nil
	}
	client, homeMode, errClient := currentAntigravityReasoningReplayKVClient()
	if homeMode {
		if errClient != nil {
			return nil, AntigravityReasoningReplaySnapshot{}, false, errClient
		}
		kvKey := antigravityReasoningReplayKVKey(modelName, sessionKey)
		var raw []byte
		found := false
		for attempt := 0; attempt < 4; attempt++ {
			currentRaw, currentFound, errGet := client.KVGet(ctx, kvKey)
			if errGet != nil {
				return nil, AntigravityReasoningReplaySnapshot{loaded: true}, false, errGet
			}
			if currentFound {
				raw = currentRaw
				found = true
				break
			}
			if !reserveOnMiss {
				return nil, AntigravityReasoningReplaySnapshot{loaded: true}, false, nil
			}
			reservation := newAntigravityReasoningReplayTombstone()
			swapped, errReserve := client.KVCompareAndSwap(ctx, kvKey, nil, false, reservation, AntigravityReasoningReplayCacheTTL)
			if errReserve != nil {
				return nil, AntigravityReasoningReplaySnapshot{loaded: true}, false, errReserve
			}
			if swapped {
				raw = reservation
				found = true
				break
			}
		}
		if !found {
			return nil, AntigravityReasoningReplaySnapshot{loaded: true}, false, fmt.Errorf("could not fence absent antigravity reasoning replay state")
		}
		if len(raw) > antigravityReasoningReplayCacheMaxSerializedBytes {
			return nil, AntigravityReasoningReplaySnapshot{loaded: true, found: true}, false, nil
		}
		snapshot := AntigravityReasoningReplaySnapshot{raw: append([]byte(nil), raw...), loaded: true, found: true}
		homeItems, deleted, _, branch, okDecode := decodeAntigravityReasoningReplayHomeValue(raw)
		snapshot.branch = branch
		if !okDecode || deleted || len(homeItems) == 0 {
			return nil, snapshot, false, nil
		}
		if len(homeItems) > AntigravityReasoningReplayCacheMaxItemsPerEntry {
			return nil, snapshot, false, nil
		}
		normalized, okNormalize := normalizeAntigravityReasoningReplayItems(homeItems)
		if !okNormalize || len(normalized) != len(homeItems) {
			return nil, snapshot, false, nil
		}
		snapshot.items = cloneAntigravityReasoningReplayItems(normalized)
		if _, errExpire := client.KVExpire(ctx, kvKey, AntigravityReasoningReplayCacheTTL); errExpire != nil {
			return nil, snapshot, false, errExpire
		}
		return normalized, snapshot, true, nil
	}

	cacheCleanupOnce.Do(startCacheCleanup)
	now := time.Now()
	antigravityReasoningReplayMu.Lock()
	defer antigravityReasoningReplayMu.Unlock()
	entry, ok := antigravityReasoningReplayEntries[key]
	if !ok {
		if !reserveOnMiss {
			return nil, AntigravityReasoningReplaySnapshot{loaded: true, evictionEpoch: antigravityReasoningReplayEvictionEpoch}, false, nil
		}
		return nil, reserveAntigravityReasoningReplayAbsentLocked(key, now), false, nil
	}
	if now.Sub(entry.Timestamp) > AntigravityReasoningReplayCacheTTL {
		antigravityReasoningReplayEvictionEpoch++
		delete(antigravityReasoningReplayEntries, key)
		if !reserveOnMiss {
			return nil, AntigravityReasoningReplaySnapshot{loaded: true, evictionEpoch: antigravityReasoningReplayEvictionEpoch}, false, nil
		}
		return nil, reserveAntigravityReasoningReplayAbsentLocked(key, now), false, nil
	}
	snapshot := AntigravityReasoningReplaySnapshot{loaded: true, found: true, revision: entry.Revision, branch: entry.Branch, evictionEpoch: antigravityReasoningReplayEvictionEpoch}
	if entry.Deleted || len(entry.Items) == 0 {
		return nil, snapshot, false, nil
	}
	entry.Timestamp = now
	antigravityReasoningReplayEntries[key] = entry
	snapshot.items = cloneAntigravityReasoningReplayItems(entry.Items)
	return cloneAntigravityReasoningReplayItems(entry.Items), snapshot, true, nil
}

// reserveAntigravityReasoningReplayAbsentLocked fences a local miss with a
// per-key tombstone so eviction of an unrelated key cannot invalidate it.
// antigravityReasoningReplayMu must be held by the caller.
func reserveAntigravityReasoningReplayAbsentLocked(key string, now time.Time) AntigravityReasoningReplaySnapshot {
	return writeAntigravityReasoningReplayTombstoneLocked(key, now)
}

func writeAntigravityReasoningReplayTombstoneLocked(key string, now time.Time) AntigravityReasoningReplaySnapshot {
	_, exists := antigravityReasoningReplayEntries[key]
	if (!exists && len(antigravityReasoningReplayEntries) >= AntigravityReasoningReplayCacheMaxEntries) ||
		len(antigravityReasoningReplayEntries) > AntigravityReasoningReplayCacheMaxEntries {
		evictOldestAntigravityReasoningReplayEntries(AntigravityReasoningReplayCacheEvictBatchSize)
	}
	antigravityReasoningReplayNextRevision++
	entry := antigravityReasoningReplayEntry{
		Timestamp: now,
		Revision:  antigravityReasoningReplayNextRevision,
		Branch:    newAntigravityReasoningReplayGeneration(),
		Deleted:   true,
	}
	antigravityReasoningReplayEntries[key] = entry
	return AntigravityReasoningReplaySnapshot{
		loaded:        true,
		found:         true,
		revision:      entry.Revision,
		branch:        entry.Branch,
		evictionEpoch: antigravityReasoningReplayEvictionEpoch,
	}
}

// ReplaceAntigravityReasoningReplayItemsIfUnchanged publishes a completed chain
// only when no newer request has changed the state read by this request.
func ReplaceAntigravityReasoningReplayItemsIfUnchanged(ctx context.Context, modelName, sessionKey string, snapshot AntigravityReasoningReplaySnapshot, items [][]byte) (bool, error) {
	key := antigravityReasoningReplayCacheKey(modelName, sessionKey)
	if key == "" {
		return false, nil
	}
	normalized, okNormalize := normalizeAntigravityReasoningReplayItems(items)
	if !okNormalize {
		return false, fmt.Errorf("invalid antigravity reasoning replay items")
	}
	if !snapshot.loaded {
		return CacheAntigravityReasoningReplayItemsBestEffort(ctx, modelName, sessionKey, normalized), nil
	}
	client, homeMode, errClient := currentAntigravityReasoningReplayKVClient()
	if homeMode {
		if errClient != nil {
			return false, errClient
		}
		kvKey := antigravityReasoningReplayKVKey(modelName, sessionKey)
		expectedRaw := snapshot.raw
		expectedFound := snapshot.found
		branch := snapshot.branch
		if branch == "" || !antigravityReasoningReplayItemsPrefix(snapshot.items, normalized) {
			branch = newAntigravityReasoningReplayGeneration()
		}
		for attempt := 0; attempt < 4; attempt++ {
			raw, errMarshal := marshalAntigravityReasoningReplayHomeValue(normalized, branch)
			if errMarshal != nil {
				return false, errMarshal
			}
			swapped, errCAS := client.KVCompareAndSwap(ctx, kvKey, expectedRaw, expectedFound, raw, AntigravityReasoningReplayCacheTTL)
			if errCAS != nil || swapped {
				return swapped, errCAS
			}
			currentRaw, currentFound, errGet := client.KVGet(ctx, kvKey)
			if errGet != nil || !currentFound {
				return false, errGet
			}
			if len(currentRaw) > antigravityReasoningReplayCacheMaxSerializedBytes {
				return false, nil
			}
			currentItems, deleted, _, currentBranch, okDecode := decodeAntigravityReasoningReplayHomeValue(currentRaw)
			if !okDecode || deleted || snapshot.branch == "" || currentBranch != snapshot.branch {
				return false, nil
			}
			normalizedCurrent, okNormalizeCurrent := normalizeAntigravityReasoningReplayItems(currentItems)
			if !okNormalizeCurrent || len(normalizedCurrent) != len(currentItems) || !antigravityReasoningReplayItemsPrefix(normalizedCurrent, normalized) {
				return false, nil
			}
			expectedRaw = currentRaw
			expectedFound = true
		}
		return false, nil
	}

	cacheCleanupOnce.Do(startCacheCleanup)
	now := time.Now()
	antigravityReasoningReplayMu.Lock()
	defer antigravityReasoningReplayMu.Unlock()
	entry, found := antigravityReasoningReplayEntries[key]
	matchesSnapshot := found == snapshot.found && ((found && entry.Revision == snapshot.revision) || (!found && snapshot.evictionEpoch == antigravityReasoningReplayEvictionEpoch))
	isDescendant := found && !entry.Deleted && snapshot.branch != "" && entry.Branch == snapshot.branch && antigravityReasoningReplayItemsPrefix(entry.Items, normalized)
	if !matchesSnapshot && !isDescendant {
		return false, nil
	}
	branch := snapshot.branch
	if branch == "" || (matchesSnapshot && !antigravityReasoningReplayItemsPrefix(snapshot.items, normalized)) {
		branch = newAntigravityReasoningReplayGeneration()
	}
	antigravityReasoningReplayNextRevision++
	antigravityReasoningReplayEntries[key] = antigravityReasoningReplayEntry{Items: normalized, Timestamp: now, Revision: antigravityReasoningReplayNextRevision, Branch: branch}
	if len(antigravityReasoningReplayEntries) > AntigravityReasoningReplayCacheMaxEntries {
		evictOldestAntigravityReasoningReplayEntries(AntigravityReasoningReplayCacheEvictBatchSize)
	}
	return true, nil
}

// DeleteAntigravityReasoningReplayItemsIfUnchanged clears replay state only when
// it still matches the state read for this request.
func DeleteAntigravityReasoningReplayItemsIfUnchanged(ctx context.Context, modelName, sessionKey string, snapshot AntigravityReasoningReplaySnapshot) (bool, error) {
	_, deleted, errDelete := DeleteAntigravityReasoningReplayItemsIfUnchangedWithSnapshot(ctx, modelName, sessionKey, snapshot)
	return deleted, errDelete
}

// DeleteAntigravityReasoningReplayItemsIfUnchangedWithSnapshot clears replay
// state only when it still matches snapshot and returns the snapshot of the
// newly written tombstone when the conditional delete succeeds.
func DeleteAntigravityReasoningReplayItemsIfUnchangedWithSnapshot(ctx context.Context, modelName, sessionKey string, snapshot AntigravityReasoningReplaySnapshot) (AntigravityReasoningReplaySnapshot, bool, error) {
	key := antigravityReasoningReplayCacheKey(modelName, sessionKey)
	if key == "" {
		return AntigravityReasoningReplaySnapshot{}, false, nil
	}
	if !snapshot.loaded {
		return deleteAntigravityReasoningReplayItemWithSnapshot(ctx, modelName, sessionKey)
	}
	client, homeMode, errClient := currentAntigravityReasoningReplayKVClient()
	if homeMode {
		if errClient != nil {
			return AntigravityReasoningReplaySnapshot{}, false, errClient
		}
		tombstone, branch := newAntigravityReasoningReplayTombstoneWithBranch()
		deleted, errCAS := client.KVCompareAndSwap(ctx, antigravityReasoningReplayKVKey(modelName, sessionKey), snapshot.raw, snapshot.found, tombstone, AntigravityReasoningReplayCacheTTL)
		if errCAS != nil || !deleted {
			return AntigravityReasoningReplaySnapshot{}, deleted, errCAS
		}
		return AntigravityReasoningReplaySnapshot{
			raw:    append([]byte(nil), tombstone...),
			loaded: true,
			found:  true,
			branch: branch,
		}, true, nil
	}
	cacheCleanupOnce.Do(startCacheCleanup)
	now := time.Now()
	antigravityReasoningReplayMu.Lock()
	defer antigravityReasoningReplayMu.Unlock()
	entry, found := antigravityReasoningReplayEntries[key]
	if found != snapshot.found || (found && entry.Revision != snapshot.revision) || (!found && snapshot.evictionEpoch != antigravityReasoningReplayEvictionEpoch) {
		return AntigravityReasoningReplaySnapshot{}, false, nil
	}
	return writeAntigravityReasoningReplayTombstoneLocked(key, now), true, nil
}

// DeleteAntigravityReasoningReplayItem removes one replay item after upstream rejects
// it or the caller otherwise knows it is stale.
func DeleteAntigravityReasoningReplayItem(modelName, sessionKey string) {
	if errDelete := DeleteAntigravityReasoningReplayItemRequired(context.Background(), modelName, sessionKey); errDelete != nil {
		return
	}
}

// DeleteAntigravityReasoningReplayItemRequired removes one replay item for request-time paths.
func DeleteAntigravityReasoningReplayItemRequired(ctx context.Context, modelName, sessionKey string) error {
	_, _, errDelete := deleteAntigravityReasoningReplayItemWithSnapshot(ctx, modelName, sessionKey)
	return errDelete
}

func deleteAntigravityReasoningReplayItemWithSnapshot(ctx context.Context, modelName, sessionKey string) (AntigravityReasoningReplaySnapshot, bool, error) {
	key := antigravityReasoningReplayCacheKey(modelName, sessionKey)
	if key == "" {
		return AntigravityReasoningReplaySnapshot{}, false, nil
	}
	client, homeMode, errClient := currentAntigravityReasoningReplayKVClient()
	if homeMode {
		if errClient != nil {
			return AntigravityReasoningReplaySnapshot{}, false, errClient
		}
		tombstone, branch := newAntigravityReasoningReplayTombstoneWithBranch()
		written, errSet := client.KVSet(ctx, antigravityReasoningReplayKVKey(modelName, sessionKey), tombstone, homekv.KVSetOptions{EX: AntigravityReasoningReplayCacheTTL})
		if errSet != nil || !written {
			return AntigravityReasoningReplaySnapshot{}, written, errSet
		}
		return AntigravityReasoningReplaySnapshot{
			raw:    append([]byte(nil), tombstone...),
			loaded: true,
			found:  true,
			branch: branch,
		}, true, nil
	}
	cacheCleanupOnce.Do(startCacheCleanup)
	now := time.Now()
	antigravityReasoningReplayMu.Lock()
	defer antigravityReasoningReplayMu.Unlock()
	return writeAntigravityReasoningReplayTombstoneLocked(key, now), true, nil
}

func newAntigravityReasoningReplayGeneration() string {
	var nonce [16]byte
	if _, errRead := rand.Read(nonce[:]); errRead != nil {
		return fmt.Sprintf("fallback-%d", time.Now().UnixNano())
	}
	return fmt.Sprintf("%x", nonce[:])
}

func marshalReasoningReplayRawJSONArray(items [][]byte) ([]byte, error) {
	doc := ojson.NewDocString("[]")
	for i, item := range items {
		trimmed := bytes.TrimSpace(item)
		if len(trimmed) == 0 || !ojson.ValidBytes(trimmed) {
			return nil, fmt.Errorf("invalid replay item json at index %d", i)
		}
		if errSet := doc.SetRawBytes("-1", trimmed); errSet != nil {
			return nil, errSet
		}
	}
	return doc.Bytes(), nil
}

func unmarshalReasoningReplayRawJSONArray(raw []byte) ([][]byte, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || !ojson.ValidBytes(trimmed) {
		return nil, fmt.Errorf("invalid reasoning replay KV payload (please upgrade CLIProxyAPI to a matching version)")
	}
	root := util.ParseGJSONBytesNoCopy(trimmed)
	if !root.IsArray() {
		return nil, fmt.Errorf("unsupported reasoning replay KV format (please upgrade CLIProxyAPI to a matching version)")
	}
	elems := root.Array()
	items := make([][]byte, 0, len(elems))
	for _, elem := range elems {
		switch {
		case elem.IsObject():
			items = append(items, []byte(elem.Raw))
		case elem.Type == ojson.String:
			decoded, errDecode := base64.StdEncoding.DecodeString(elem.String())
			if errDecode != nil {
				return nil, fmt.Errorf("invalid legacy base64 reasoning replay item (please upgrade CLIProxyAPI): %w", errDecode)
			}
			items = append(items, decoded)
		default:
			return nil, fmt.Errorf("unsupported reasoning replay KV element type (please upgrade CLIProxyAPI to a matching version)")
		}
	}
	return items, nil
}

func marshalAntigravityReasoningReplayHomeValue(items [][]byte, branch string) ([]byte, error) {
	if branch == "" {
		branch = newAntigravityReasoningReplayGeneration()
	}
	doc := ojson.NewDocString(`{"type":"","generation":"","branch":""}`)
	_ = doc.Set("type", antigravityReasoningReplayGenerationItemType)
	_ = doc.Set("generation", newAntigravityReasoningReplayGeneration())
	_ = doc.Set("branch", branch)
	stored := make([][]byte, 0, len(items)+1)
	stored = append(stored, doc.Bytes())
	stored = append(stored, items...)
	return marshalReasoningReplayRawJSONArray(stored)
}

func decodeAntigravityReasoningReplayHomeValue(raw []byte) (items [][]byte, deleted bool, generation, branch string, ok bool) {
	var errUnmarshal error
	items, errUnmarshal = unmarshalReasoningReplayRawJSONArray(raw)
	if errUnmarshal != nil {
		log.Warnf("antigravity reasoning replay KV decode failed: %v", errUnmarshal)
		return nil, false, "", "", false
	}
	if len(items) == 0 || strings.TrimSpace(ojson.GetBytesNoCopy(items[0], "type").String()) != antigravityReasoningReplayGenerationItemType {
		return items, false, "", "", true
	}
	marker := util.ParseGJSONBytesNoCopy(items[0])
	deleted = marker.Get("deleted").Bool()
	generation = strings.TrimSpace(marker.Get("generation").String())
	branch = strings.TrimSpace(marker.Get("branch").String())
	return items[1:], deleted, generation, branch, true
}

func antigravityReasoningReplayItemsPrefix(prefix, items [][]byte) bool {
	if len(prefix) > len(items) {
		return false
	}
	for index := range prefix {
		if !bytes.Equal(prefix[index], items[index]) {
			return false
		}
	}
	return true
}

func newAntigravityReasoningReplayTombstoneWithBranch() ([]byte, string) {
	branch := newAntigravityReasoningReplayGeneration()
	doc := ojson.NewDocString(`{"type":"","generation":"","branch":"","deleted":true}`)
	_ = doc.Set("type", antigravityReasoningReplayGenerationItemType)
	_ = doc.Set("generation", newAntigravityReasoningReplayGeneration())
	_ = doc.Set("branch", branch)
	raw, _ := marshalReasoningReplayRawJSONArray([][]byte{doc.Bytes()})
	return raw, branch
}

func newAntigravityReasoningReplayTombstone() []byte {
	raw, _ := newAntigravityReasoningReplayTombstoneWithBranch()
	return raw
}

// ClearAntigravityReasoningReplayCache clears all Antigravity reasoning replay state.
func ClearAntigravityReasoningReplayCache() {
	antigravityReasoningReplayMu.Lock()
	antigravityReasoningReplayEntries = make(map[string]antigravityReasoningReplayEntry)
	antigravityReasoningReplayEvictionEpoch++
	antigravityReasoningReplayMu.Unlock()
}

func antigravityReasoningReplayCacheKey(modelName, sessionKey string) string {
	modelName = strings.TrimSpace(modelName)
	sessionKey = strings.TrimSpace(sessionKey)
	if modelName == "" || sessionKey == "" {
		return ""
	}
	// The session key is the continuity boundary. Keep this independent from
	// the selected upstream Codex credential so auth failover can preserve replay.
	return strings.Join([]string{"antigravity-reasoning-replay", modelName, sessionKey}, "\x00")
}

func antigravityReasoningReplayKVKey(modelName, sessionKey string) string {
	return "cpa:antigravity:reasoning-replay:" + homekv.HashKeyPart(strings.TrimSpace(modelName)) + ":" + homekv.HashKeyPart(strings.TrimSpace(sessionKey))
}

func normalizeAntigravityReasoningReplayItems(items [][]byte) ([][]byte, bool) {
	if len(items) == 0 || len(items) > AntigravityReasoningReplayCacheMaxItemsPerEntry {
		return nil, false
	}
	normalized := make([][]byte, 0, len(items))
	totalBytes := 0
	for _, item := range items {
		normalizedItem, ok := normalizeAntigravityReasoningReplayItem(item)
		if !ok {
			return nil, false
		}
		totalBytes += len(normalizedItem)
		if totalBytes > AntigravityReasoningReplayCacheMaxBytesPerEntry {
			return nil, false
		}
		normalized = append(normalized, normalizedItem)
	}
	return normalized, true
}

// AntigravityAGYAggregateCallItem marks raw calls that require strict local
// projection-aware matching and must not enter ordinary replay fallbacks.
const AntigravityAGYAggregateCallItem = "agy_aggregate_function_call"

func normalizeAntigravityReasoningReplayItem(item []byte) ([]byte, bool) {
	itemResult := util.ParseGJSONBytesNoCopy(item)
	switch strings.TrimSpace(itemResult.Get("type").String()) {
	case "thought_signature":
		return normalizeAntigravityThoughtSignatureReplayItem(itemResult)
	case "function_call_part":
		return normalizeAntigravityFunctionCallPartReplayItem(itemResult)
	case AntigravityAGYAggregateCallItem:
		normalized, ok := normalizeAntigravityFunctionCallPartReplayItem(itemResult)
		if !ok {
			return nil, false
		}
		doc := ojson.NewDoc(normalized)
		args := doc.Get("args")
		anchor := itemResult.Get("agyLayoutAnchor")
		if doc.Get("name").String() != "call_mcp_tool" || doc.Get("call_id").String() == "" || !args.IsObject() ||
			(args.Get("Arguments").Exists() && !args.Get("Arguments").IsObject()) ||
			anchor.Type != ojson.String || len(anchor.String()) != 64 ||
			doc.Get("contentIndex").Type != ojson.Number || doc.Get("partIndex").Type != ojson.Number || doc.Get("contextHash").String() == "" {
			return nil, false
		}
		_ = doc.Set("type", AntigravityAGYAggregateCallItem)
		_ = doc.Set("agyLayoutAnchor", anchor.String())
		return doc.Bytes(), true
	default:
		return nil, false
	}
}

func normalizeAntigravityThoughtSignatureReplayItem(itemResult ojson.Result) ([]byte, bool) {
	sig := strings.TrimSpace(itemResult.Get("thoughtSignature").String())
	if sig == "" {
		sig = strings.TrimSpace(itemResult.Get("thought_signature").String())
	}
	if sig == "" || internalsignature.IsGeminiThoughtSignatureBypass(internalsignature.SignaturePayloadWithoutProviderPrefix(sig)) || len(sig) < minAntigravityThoughtSignatureReplayLen {
		return nil, false
	}
	doc := ojson.NewDocString(`{"type":"thought_signature"}`)
	_ = doc.Set("thoughtSignature", sig)
	if contentIndex := itemResult.Get("contentIndex"); contentIndex.Type == ojson.Number {
		_ = doc.Set("contentIndex", contentIndex.Int())
	}
	if partIndex := itemResult.Get("partIndex"); partIndex.Type == ojson.Number {
		_ = doc.Set("partIndex", partIndex.Int())
	}
	if targetKind := strings.TrimSpace(itemResult.Get("targetKind").String()); targetKind == "text" || targetKind == "thought" {
		_ = doc.Set("targetKind", targetKind)
	}
	if targetHash := strings.TrimSpace(itemResult.Get("targetHash").String()); targetHash != "" {
		_ = doc.Set("targetHash", targetHash)
	}
	if targetOccurrence := itemResult.Get("targetOccurrence"); targetOccurrence.Type == ojson.Number && targetOccurrence.Int() >= 0 {
		_ = doc.Set("targetOccurrence", targetOccurrence.Int())
	}
	if contextHash := strings.TrimSpace(itemResult.Get("contextHash").String()); contextHash != "" {
		_ = doc.Set("contextHash", contextHash)
	}
	if compactionContextHash := strings.TrimSpace(itemResult.Get("compactionContextHash").String()); compactionContextHash != "" {
		_ = doc.Set("compactionContextHash", compactionContextHash)
	}
	return doc.Bytes(), true
}

func normalizeAntigravityFunctionCallPartReplayItem(itemResult ojson.Result) ([]byte, bool) {
	callID := strings.TrimSpace(itemResult.Get("call_id").String())
	if callID == "" {
		callID = strings.TrimSpace(itemResult.Get("id").String())
	}
	name := strings.TrimSpace(itemResult.Get("name").String())
	args := itemResult.Get("args")
	if name == "" || !args.Exists() {
		fc := itemResult.Get("functionCall")
		if fc.Exists() {
			if callID == "" {
				callID = strings.TrimSpace(fc.Get("id").String())
			}
			if name == "" {
				name = strings.TrimSpace(fc.Get("name").String())
			}
			if !args.Exists() {
				args = fc.Get("args")
			}
		}
	}
	if name == "" || !args.Exists() {
		return nil, false
	}
	doc := ojson.NewDocString(`{"type":"function_call_part"}`)
	if callID != "" {
		_ = doc.Set("call_id", callID)
	}
	_ = doc.Set("name", name)
	if args.Type == ojson.String {
		_ = doc.Set("args", args.String())
	} else {
		_ = doc.SetRaw("args", args.Raw)
	}
	sig := strings.TrimSpace(itemResult.Get("thoughtSignature").String())
	if sig != "" && !internalsignature.IsGeminiThoughtSignatureBypass(internalsignature.SignaturePayloadWithoutProviderPrefix(sig)) {
		_ = doc.Set("thoughtSignature", sig)
	}
	if contentIndex := itemResult.Get("contentIndex"); contentIndex.Type == ojson.Number {
		_ = doc.Set("contentIndex", contentIndex.Int())
	}
	if partIndex := itemResult.Get("partIndex"); partIndex.Type == ojson.Number {
		_ = doc.Set("partIndex", partIndex.Int())
	}
	if targetOccurrence := itemResult.Get("targetOccurrence"); targetOccurrence.Type == ojson.Number && targetOccurrence.Int() >= 0 {
		_ = doc.Set("targetOccurrence", targetOccurrence.Int())
	}
	if contextHash := strings.TrimSpace(itemResult.Get("contextHash").String()); contextHash != "" {
		_ = doc.Set("contextHash", contextHash)
	}
	if compactionContextHash := strings.TrimSpace(itemResult.Get("compactionContextHash").String()); compactionContextHash != "" {
		_ = doc.Set("compactionContextHash", compactionContextHash)
	}
	return doc.Bytes(), true
}

func cloneAntigravityReasoningReplayItems(items [][]byte) [][]byte {
	cloned := make([][]byte, 0, len(items))
	for _, item := range items {
		cloned = append(cloned, append([]byte(nil), item...))
	}
	return cloned
}

func evictOldestAntigravityReasoningReplayEntries(count int) {
	if count <= 0 || len(antigravityReasoningReplayEntries) == 0 {
		return
	}
	type candidate struct {
		key       string
		timestamp time.Time
	}
	candidates := make([]candidate, 0, len(antigravityReasoningReplayEntries))
	for key, entry := range antigravityReasoningReplayEntries {
		candidates = append(candidates, candidate{key: key, timestamp: entry.Timestamp})
	}
	sort.Slice(candidates, func(i, j int) bool {
		return candidates[i].timestamp.Before(candidates[j].timestamp)
	})
	if count > len(candidates) {
		count = len(candidates)
	}
	for i := 0; i < count; i++ {
		antigravityReasoningReplayEvictionEpoch++
		delete(antigravityReasoningReplayEntries, candidates[i].key)
	}
}

func purgeExpiredAntigravityReasoningReplayCache(now time.Time) {
	antigravityReasoningReplayMu.Lock()
	for key, entry := range antigravityReasoningReplayEntries {
		if now.Sub(entry.Timestamp) > AntigravityReasoningReplayCacheTTL {
			antigravityReasoningReplayEvictionEpoch++
			delete(antigravityReasoningReplayEntries, key)
		}
	}
	antigravityReasoningReplayMu.Unlock()
}
