// Command fetch_antigravity_models exports the catalog granted to a single
// existing Antigravity credential. It only calls fixed upstream discovery APIs.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/misc"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/watcher/synthesizer"
	sdkauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

const maxAuthFileBytes = 1 << 20

type modelOutput struct {
	Models []modelEntry `json:"models"`
}

type modelEntry struct {
	ID                  string `json:"id"`
	Object              string `json:"object"`
	OwnedBy             string `json:"owned_by"`
	Type                string `json:"type"`
	DisplayName         string `json:"display_name"`
	Name                string `json:"name"`
	Description         string `json:"description"`
	ContextLength       int    `json:"context_length,omitempty"`
	MaxCompletionTokens int    `json:"max_completion_tokens,omitempty"`
}

func main() {
	authDir := flag.String("auths-dir", "", "Directory containing auth JSON files (overrides configured auth-dir)")
	authID := flag.String("auth-id", "", "Required Antigravity credential filename within the auth directory")
	configPath := flag.String("config", "config.yaml", "Configuration file path")
	output := flag.String("output", "antigravity_models.json", "Output JSON file path")
	pretty := flag.Bool("pretty", true, "Pretty-print output JSON")
	mode := flag.String("mode", config.AntigravityAICodeEndpointModeV1Internal, "Discovery mode: v1internal or v1alpha")
	flag.Parse()
	if err := run(*configPath, *authDir, *authID, *mode, *output, *pretty); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run(configPath, authDir, authID, mode, output string, pretty bool) error {
	if !validAuthID(authID) {
		return fmt.Errorf("--auth-id must be a JSON filename within the auth directory")
	}
	if mode != config.AntigravityAICodeEndpointModeV1Internal && mode != config.AntigravityAICodeEndpointModeV1Alpha {
		return fmt.Errorf("--mode must be v1internal or v1alpha")
	}
	cfg, errLoad := config.LoadConfigOptional(configPath, false)
	if errLoad != nil {
		return fmt.Errorf("load configuration: %w", errLoad)
	}
	if cfg != nil {
		misc.SetAntigravityDefaultPlatform(cfg.Antigravity.UserAgentPlatform)
	}
	if authDir == "" {
		authDir = cfg.AuthDir
	}
	authDir, errResolve := util.ResolveAuthDir(authDir)
	if errResolve != nil {
		return fmt.Errorf("resolve auth directory: %w", errResolve)
	}
	auth, errAuth := loadCredential(authDir, authID)
	if errAuth != nil {
		return errAuth
	}
	outputDir, errDir := filepath.EvalSymlinks(filepath.Dir(output))
	authRoot, errRoot := filepath.EvalSymlinks(authDir)
	if errDir != nil || errRoot != nil {
		return fmt.Errorf("resolve output or auth directory")
	}
	outputDir, errDir = filepath.Abs(outputDir)
	authRoot, errRoot = filepath.Abs(authRoot)
	if errDir != nil || errRoot != nil {
		return fmt.Errorf("resolve absolute output or auth path")
	}
	if strings.EqualFold(outputDir, authRoot) && strings.EqualFold(filepath.Base(output), authID) {
		return fmt.Errorf("output must not replace the selected credential")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	entries, errFetch := fetchModels(ctx, auth, cfg, mode)
	if errFetch != nil {
		return errFetch
	}
	var raw []byte
	var errJSON error
	out := modelOutput{Models: entries}
	if pretty {
		raw, errJSON = json.MarshalIndent(out, "", "  ")
	} else {
		raw, errJSON = json.Marshal(out)
	}
	if errJSON != nil {
		return fmt.Errorf("encode catalog: %w", errJSON)
	}
	// Rename rather than following an existing output symlink or hard link.
	f, errFile := os.CreateTemp(outputDir, ".antigravity-models-*")
	if errFile != nil {
		return fmt.Errorf("create catalog file: %w", errFile)
	}
	defer func() { _ = os.Remove(f.Name()) }()
	_, errWrite := f.Write(raw)
	errClose := f.Close()
	if errWrite != nil {
		return fmt.Errorf("write catalog: %w", errWrite)
	}
	if errClose != nil {
		return fmt.Errorf("close catalog: %w", errClose)
	}
	if errRename := os.Rename(f.Name(), filepath.Join(outputDir, filepath.Base(output))); errRename != nil {
		return fmt.Errorf("save catalog: %w", errRename)
	}
	fmt.Printf("Saved %d models to %s\n", len(entries), output)
	return nil
}

func validAuthID(id string) bool {
	return id != "" && !strings.ContainsAny(id, "/\\:\r\n\t") && strings.EqualFold(filepath.Ext(id), ".json")
}

func loadCredential(dir, id string) (*coreauth.Auth, error) {
	if !validAuthID(id) {
		return nil, fmt.Errorf("invalid credential filename")
	}
	root, errRoot := os.OpenRoot(dir)
	if errRoot != nil {
		return nil, fmt.Errorf("open auth directory: %w", errRoot)
	}
	defer func() { _ = root.Close() }()
	info, errInfo := root.Lstat(id)
	if errInfo != nil || !info.Mode().IsRegular() || info.Size() > maxAuthFileBytes {
		return nil, fmt.Errorf("credential must be a regular JSON file no larger than %d bytes", maxAuthFileBytes)
	}
	file, errOpen := root.Open(id)
	if errOpen != nil {
		return nil, fmt.Errorf("open credential file: %w", errOpen)
	}
	defer func() { _ = file.Close() }()
	data, errRead := io.ReadAll(io.LimitReader(file, maxAuthFileBytes+1))
	if errRead != nil || len(data) > maxAuthFileBytes {
		return nil, fmt.Errorf("cannot read credential file within limit")
	}
	var metadata map[string]any
	if errJSON := json.Unmarshal(data, &metadata); errJSON != nil {
		return nil, fmt.Errorf("invalid credential JSON")
	}
	provider, _ := metadata["type"].(string)
	disabled, hasDisabled := metadata["disabled"]
	if !strings.EqualFold(strings.TrimSpace(provider), "antigravity") || (hasDisabled && disabled != false) {
		return nil, fmt.Errorf("selected file is not an active Antigravity credential")
	}
	excluded, errExcluded := synthesizer.ExtractExcludedModelsFromMetadata(metadata)
	if errExcluded != nil {
		return nil, fmt.Errorf("invalid credential model exclusions: %w", errExcluded)
	}
	return &coreauth.Auth{ID: id, Provider: "antigravity", Status: coreauth.StatusActive, Metadata: metadata,
		Attributes: map[string]string{"excluded_models": strings.Join(excluded, ",")}}, nil
}

func fetchModels(ctx context.Context, auth *coreauth.Auth, cfg *config.Config, mode string) ([]modelEntry, error) {
	if mode == config.AntigravityAICodeEndpointModeV1Alpha {
		// Credential files contain the ordinary OAuth bearer, not an independently
		// acquired and validated single-scope AICode token. Never send it to AICode.
		return nil, fmt.Errorf("v1alpha export requires a separately verified single-scope AICode bearer; use --mode v1internal")
	}
	if auth.Disabled || auth.RequiresSignIn || coreauth.HasAntigravityTOSViolation(auth) || coreauth.HasUnauthorizedAuthFailure(auth) || !auth.HasValidAccessToken(time.Now()) {
		return nil, fmt.Errorf("selected credential needs a valid access token; sign in again through the normal OAuth flow")
	}
	if mode != config.AntigravityAICodeEndpointModeV1Internal {
		return nil, fmt.Errorf("unsupported catalog mode")
	}
	project, _ := auth.Metadata["project_id"].(string)
	hints, status := sdkauth.FetchAntigravityAvailableModels(ctx, sdkauth.AntigravityModelProbeRequest{
		BaseURLs: []string{sdkauth.AntigravityModelBaseURLDaily}, ProxyURL: cfg.ProxyURL,
		AccessToken: coreauth.AntigravityAccessToken(auth), ProjectID: project,
	})
	if status != sdkauth.AntigravityProbeStatusSuccess {
		return nil, fmt.Errorf("v1internal catalog request failed (status %v)", status)
	}
	if hints.ModelIDs == nil {
		return nil, fmt.Errorf("upstream did not return a model catalog")
	}
	return modelEntries(auth, cfg, hints), nil
}

func modelEntries(auth *coreauth.Auth, cfg *config.Config, hints sdkauth.AntigravityModelCapabilityHints) []modelEntry {
	excluded := coreauth.AntigravityExcludedModels(auth, cfg)
	models := make([]modelEntry, 0, len(hints.CatalogModels))
	for id, descriptor := range hints.CatalogModels {
		if _, allowed := hints.ModelIDs[id]; !allowed {
			continue
		}
		if _, denied := hints.UnavailableModelIDs[id]; denied {
			continue
		}
		if coreauth.AntigravityModelExcluded(id, excluded) {
			continue
		}
		displayName := descriptor.DisplayName
		if displayName == "" {
			displayName = id
		}
		models = append(models, modelEntry{ID: id, Object: "model", OwnedBy: "antigravity", Type: "antigravity", Name: id, DisplayName: displayName,
			Description: descriptor.Description, ContextLength: descriptor.InputTokenLimit, MaxCompletionTokens: descriptor.OutputTokenLimit})
	}
	slices.SortFunc(models, func(a, b modelEntry) int { return strings.Compare(a.ID, b.ID) })
	return models
}
