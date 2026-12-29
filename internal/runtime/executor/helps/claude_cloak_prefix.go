package helps

import (
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/ojson"
	log "github.com/sirupsen/logrus"
)

const (
	maxClaudeCloakSystemPromptPrefixFileBytes = 1 << 20 // 1 MiB safety cap
	claudeCloakPrefixCacheCapacity            = 64
)

type claudeCloakPrefixFileCacheEntry struct {
	modTime time.Time
	size    int64
	blocks  []string
}

var (
	claudeCloakPrefixCacheMu    sync.RWMutex
	claudeCloakPrefixCache      = make(map[string]claudeCloakPrefixFileCacheEntry)
	claudeCloakPrefixCacheOrder []string
)

// ParseClaudeCloakSystemPromptPrefixBlocks parses an operator-supplied cloak
// system-prompt-prefix string into one or more text blocks.
//
// Plain text becomes a single text block. When the trimmed input is a valid
// JSON array whose elements are all strings or Anthropic {"type":"text","text":"..."}
// objects, each non-blank text element becomes its own top-level system block.
func ParseClaudeCloakSystemPromptPrefixBlocks(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	trimmed := strings.TrimSpace(raw)
	if strings.HasPrefix(trimmed, "[") && ojson.Valid(trimmed) {
		parsed := ojson.Parse(trimmed)
		if parsed.IsArray() {
			var blocks []string
			validArray := true
			parsed.ForEach(func(_, item ojson.Result) bool {
				switch {
				case item.Type == ojson.String:
					text := item.String()
					if strings.TrimSpace(text) != "" {
						blocks = append(blocks, text)
					}
					return true
				case item.IsObject() && item.Get("type").String() == "text" && item.Get("text").Type == ojson.String:
					text := item.Get("text").String()
					if strings.TrimSpace(text) != "" {
						blocks = append(blocks, text)
					}
					return true
				default:
					validArray = false
					return false
				}
			})
			if validArray {
				if len(blocks) == 0 {
					return nil
				}
				return blocks
			}
		}
	}
	return []string{raw}
}

// ResolveClaudeCloakSystemPromptPrefix resolves configured cloak system-prompt
// prefix blocks from inline text or a trusted local file path. When both are
// provided at the same precedence level, inline text takes precedence.
func ResolveClaudeCloakSystemPromptPrefix(inline, filePath string) ([]string, error) {
	if strings.TrimSpace(inline) != "" {
		return ParseClaudeCloakSystemPromptPrefixBlocks(inline), nil
	}
	path := strings.TrimSpace(filePath)
	if path == "" {
		return nil, nil
	}

	// Pre-open stat prevents opening non-regular files such as FIFOs that could block.
	preInfo, errStat := os.Stat(path)
	if errStat != nil {
		return nil, fmt.Errorf("stat cloak system-prompt-prefix-file %q: %w", path, errStat)
	}
	if !preInfo.Mode().IsRegular() {
		return nil, fmt.Errorf("cloak system-prompt-prefix-file %q is not a regular file", path)
	}
	if preInfo.Size() > maxClaudeCloakSystemPromptPrefixFileBytes {
		return nil, fmt.Errorf("cloak system-prompt-prefix-file %q exceeds %d bytes", path, maxClaudeCloakSystemPromptPrefixFileBytes)
	}

	preModTime := preInfo.ModTime()
	preSize := preInfo.Size()
	claudeCloakPrefixCacheMu.RLock()
	if cached, ok := claudeCloakPrefixCache[path]; ok && cached.size == preSize && cached.modTime.Equal(preModTime) {
		blocks := append([]string(nil), cached.blocks...)
		claudeCloakPrefixCacheMu.RUnlock()
		return blocks, nil
	}
	claudeCloakPrefixCacheMu.RUnlock()

	file, errOpen := os.Open(path)
	if errOpen != nil {
		return nil, fmt.Errorf("open cloak system-prompt-prefix-file %q: %w", path, errOpen)
	}
	defer func() {
		if errClose := file.Close(); errClose != nil {
			log.Errorf("close cloak system-prompt-prefix-file %q error: %v", path, errClose)
		}
	}()

	// Re-verify the opened descriptor to prevent TOCTOU swaps to non-regular files.
	info, errFStat := file.Stat()
	if errFStat != nil {
		return nil, fmt.Errorf("stat open cloak system-prompt-prefix-file %q: %w", path, errFStat)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("cloak system-prompt-prefix-file %q is not a regular file", path)
	}
	if info.Size() > maxClaudeCloakSystemPromptPrefixFileBytes {
		return nil, fmt.Errorf("cloak system-prompt-prefix-file %q exceeds %d bytes", path, maxClaudeCloakSystemPromptPrefixFileBytes)
	}

	// Bound the actual read so a concurrently growing file cannot exhaust memory.
	data, errRead := io.ReadAll(io.LimitReader(file, maxClaudeCloakSystemPromptPrefixFileBytes+1))
	if errRead != nil {
		return nil, fmt.Errorf("read cloak system-prompt-prefix-file %q: %w", path, errRead)
	}
	if len(data) > maxClaudeCloakSystemPromptPrefixFileBytes {
		return nil, fmt.Errorf("cloak system-prompt-prefix-file %q exceeds %d bytes", path, maxClaudeCloakSystemPromptPrefixFileBytes)
	}
	blocks := ParseClaudeCloakSystemPromptPrefixBlocks(string(data))

	claudeCloakPrefixCacheMu.Lock()
	if _, exists := claudeCloakPrefixCache[path]; !exists {
		if len(claudeCloakPrefixCacheOrder) >= claudeCloakPrefixCacheCapacity {
			oldest := claudeCloakPrefixCacheOrder[0]
			claudeCloakPrefixCacheOrder = claudeCloakPrefixCacheOrder[1:]
			delete(claudeCloakPrefixCache, oldest)
		}
		claudeCloakPrefixCacheOrder = append(claudeCloakPrefixCacheOrder, path)
	}
	claudeCloakPrefixCache[path] = claudeCloakPrefixFileCacheEntry{
		modTime: info.ModTime(),
		size:    int64(len(data)),
		blocks:  append([]string(nil), blocks...),
	}
	claudeCloakPrefixCacheMu.Unlock()

	return blocks, nil
}
