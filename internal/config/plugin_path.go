package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const defaultPluginsDir = "plugins"

// ResolveAuthDir normalizes the credential directory for consistent use throughout the app.
// It expands a leading tilde (~) to the user's home directory and defaults empty values to DefaultAuthDir.
func ResolveAuthDir(authDir string) (string, error) {
	if authDir == "" {
		authDir = DefaultAuthDir
	}
	resolved, err := expandHomeDir(authDir)
	if err != nil {
		return "", fmt.Errorf("resolve auth dir: %w", err)
	}
	return resolved, nil
}

// ResolvePluginsDir normalizes the plugin directory for consistent use throughout the app.
// It expands a leading tilde (~) to the user's home directory and defaults empty values to plugins.
func ResolvePluginsDir(pluginsDir string) (string, error) {
	pluginsDir = strings.TrimSpace(pluginsDir)
	if pluginsDir == "" {
		pluginsDir = defaultPluginsDir
	}
	resolved, err := expandHomeDir(pluginsDir)
	if err != nil {
		return "", fmt.Errorf("resolve plugins directory: %w", err)
	}
	return resolved, nil
}

func expandHomeDir(dir string) (string, error) {
	remainder, inHome := strings.CutPrefix(dir, "~")
	if !inHome {
		return filepath.Clean(dir), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	remainder = strings.ReplaceAll(strings.TrimLeft(remainder, "/\\"), "\\", "/")
	return filepath.Join(home, filepath.FromSlash(remainder)), nil
}

// ResolvePluginsDir resolves and stores the effective plugin directory.
func (cfg *Config) ResolvePluginsDir() error {
	if cfg == nil {
		return nil
	}
	pluginsDir, errResolvePluginsDir := ResolvePluginsDir(cfg.Plugins.Dir)
	if errResolvePluginsDir != nil {
		return errResolvePluginsDir
	}
	cfg.Plugins.Dir = pluginsDir
	return nil
}
