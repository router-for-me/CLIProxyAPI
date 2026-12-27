package responses

import "sync/atomic"

type prevResponseResolverFunc func(id string) (string, bool)

var externalPrevResponseResolver atomic.Pointer[prevResponseResolverFunc]

// SetExternalPreviousResponseResolver injects an external durable affinity resolver
// (e.g. GemMux's memory-LRU + SQLite WAL store) checked before CPA's local LRU.
func SetExternalPreviousResponseResolver(fn func(id string) (string, bool)) {
	if fn == nil {
		externalPrevResponseResolver.Store(nil)
		return
	}
	var f prevResponseResolverFunc = fn
	externalPrevResponseResolver.Store(&f)
}

func resolveExternalPreviousResponseID(id string) (string, bool) {
	if p := externalPrevResponseResolver.Load(); p != nil && *p != nil {
		return (*p)(id)
	}
	return "", false
}
