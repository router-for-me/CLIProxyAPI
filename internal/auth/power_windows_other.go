//go:build !windows

package auth

import "time"

// RecordWindowsUpstreamSuccess is a no-op on non-Windows platforms.
func RecordWindowsUpstreamSuccess(string, time.Time, time.Time) {}
