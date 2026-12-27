//go:build !linux

package codex

import "errors"

// syncRefreshFilesystem is unavailable, so a denied ancestor on the same filesystem fails the claim.
func syncRefreshFilesystem(string, string) error {
	return errors.ErrUnsupported
}
