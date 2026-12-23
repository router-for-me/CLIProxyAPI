package auth

import "sync"

// MetadataMu coordinates credential classification with Claude metadata updates
// and file auth-kind inheritance (which also updates attributes). Auth values
// are copied, so the lock must not be embedded in them. Do not call locking
// classification or metadata helpers while holding it, even for reads.
var MetadataMu sync.RWMutex
