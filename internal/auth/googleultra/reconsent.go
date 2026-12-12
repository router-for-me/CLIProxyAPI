package googleultra

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	log "github.com/sirupsen/logrus"
)

const reconsentFlagFileName = ".google-ultra-reconsent"

// ShouldForceReconsent reports whether the previous Google AI Ultra sign-in returned a partial grant.
func ShouldForceReconsent(authDir string) bool {
	authDir = strings.TrimSpace(authDir)
	if authDir == "" {
		return false
	}
	_, errStat := os.Stat(filepath.Join(authDir, reconsentFlagFileName))
	return errStat == nil
}

// MarkReconsentRequired records that the next Google AI Ultra sign-in should include prompt=consent.
func MarkReconsentRequired(authDir string) {
	authDir = strings.TrimSpace(authDir)
	if authDir == "" {
		return
	}
	if errMkdir := os.MkdirAll(authDir, 0o700); errMkdir != nil {
		log.Warnf("google-ultra: could not save re-consent flag: %v", errMkdir)
		return
	}
	if errWrite := os.WriteFile(filepath.Join(authDir, reconsentFlagFileName), []byte("1\n"), 0o600); errWrite != nil {
		log.Warnf("google-ultra: could not save re-consent flag: %v", errWrite)
	}
}

// ClearReconsentRequired removes any pending re-consent marker after a complete sign-in.
func ClearReconsentRequired(authDir string) {
	authDir = strings.TrimSpace(authDir)
	if authDir == "" {
		return
	}
	if errRemove := os.Remove(filepath.Join(authDir, reconsentFlagFileName)); errRemove != nil && !errors.Is(errRemove, os.ErrNotExist) {
		log.Warnf("google-ultra: could not clear re-consent flag: %v", errRemove)
	}
}
