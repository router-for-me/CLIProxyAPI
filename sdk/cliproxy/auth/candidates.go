package auth

import (
	"sort"
	"strconv"
	"strings"
)

// PickReadyIndex selects from a view sorted by credential ID. An empty lastID
// starts at its head. Membership may change between requests. The caller owns
// the cursor and admission filter. A negative index means no candidate matched.
func PickReadyIndex(count int, lastID string, idAt func(int) string, eligible func(int) bool) int {
	if count <= 0 {
		return -1
	}
	start := 0
	if lastID != "" {
		start = sort.Search(count, func(i int) bool { return idAt(i) > lastID })
		if start == count {
			start = 0
		}
	}
	if eligible == nil {
		return start
	}
	for offset := range count {
		i := (start + offset) % count
		if eligible(i) {
			return i
		}
	}
	return -1
}

// PickProviderSlot rotates across providers in proportion to the number of
// authorized ready credentials in each pool. A rejected pool consumes no slot.
func PickProviderSlot(weights []int, cursor int, pick func(int) bool) (provider, nextCursor int) {
	total := 0
	for _, weight := range weights {
		total += weight
	}
	if total == 0 {
		return -1, cursor
	}
	slot := cursor % total
	start := 0
	end := weights[0]
	for slot >= end {
		start++
		end += weights[start]
	}
	current := start
	for range weights {
		if weights[current] > 0 && pick(current) {
			return current, slot + 1
		}
		slot = end % total
		current = (current + 1) % len(weights)
		end = slot + weights[current]
	}
	return -1, cursor
}

// CandidatePriority returns the scheduling priority of a credential.
func CandidatePriority(attributes map[string]string) int {
	priority, err := strconv.Atoi(strings.TrimSpace(attributes["priority"]))
	if err != nil {
		return 0
	}
	return priority
}
