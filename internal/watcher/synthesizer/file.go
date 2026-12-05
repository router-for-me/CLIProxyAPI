package synthesizer

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/codex"
	kimiauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/kimi"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	log "github.com/sirupsen/logrus"
)

// IsAuthFileEntry reports whether the watcher scans entry, read from the auth
// directory, as an auth file.
func IsAuthFileEntry(entry fs.DirEntry) bool {
	return entry != nil && !entry.IsDir() && strings.HasSuffix(strings.ToLower(entry.Name()), ".json")
}

// IsTopLevelAuthFile reports whether path names an auth file the watcher
// scans: a .json file directly in authDir. The watcher does not scan
// subdirectories.
func IsTopLevelAuthFile(authDir, path string) bool {
	if authDir == "" || path == "" {
		return false
	}
	absDir, errDir := filepath.Abs(authDir)
	absPath, errPath := filepath.Abs(path)
	if errDir != nil || errPath != nil || filepath.Dir(absPath) != absDir {
		return false
	}
	info, errStat := os.Lstat(absPath)
	return errStat == nil && IsAuthFileEntry(fs.FileInfoToDirEntry(info))
}

// FileSynthesizer generates Auth entries from OAuth JSON files.
// It handles file-based authentication.
type FileSynthesizer struct{}

// NewFileSynthesizer creates a new FileSynthesizer instance.
func NewFileSynthesizer() *FileSynthesizer {
	return &FileSynthesizer{}
}

// Synthesize generates Auth entries from auth files in the auth directory.
func (s *FileSynthesizer) Synthesize(ctx *SynthesisContext) ([]*coreauth.Auth, error) {
	out := make([]*coreauth.Auth, 0, 16)
	if ctx == nil || ctx.AuthDir == "" {
		return out, nil
	}

	entries, err := os.ReadDir(ctx.AuthDir)
	if err != nil {
		// A missing directory holds no auths; any other read failure keeps the loaded ones.
		if !errors.Is(err, fs.ErrNotExist) {
			ctx.RecordIncompleteFile(ctx.AuthDir)
		}
		return out, nil
	}

	for _, e := range entries {
		if !IsAuthFileEntry(e) {
			continue
		}
		full := filepath.Join(ctx.AuthDir, e.Name())
		data, errRead := os.ReadFile(full)
		if errRead != nil {
			if !errors.Is(errRead, fs.ErrNotExist) {
				ctx.RecordIncompleteFile(full)
			}
			continue
		}
		if !json.Valid(data) {
			ctx.RecordIncompleteFile(full)
			continue
		}
		auths, _, errSynthesize := synthesizeFileAuths(ctx, full, data)
		if errSynthesize != nil {
			log.WithError(errSynthesize).Warnf("skipping auth file %s", e.Name())
			continue
		}
		if len(auths) == 0 {
			continue
		}
		out = append(out, auths...)
	}
	return out, nil
}

// SynthesizeAuthFile generates Auth entries for one auth JSON file payload.
// It shares exactly the same mapping behavior as FileSynthesizer.Synthesize.
func SynthesizeAuthFile(ctx *SynthesisContext, fullPath string, data []byte) ([]*coreauth.Auth, error) {
	auths, _, errSynthesize := synthesizeFileAuths(ctx, fullPath, data)
	return auths, errSynthesize
}

// SynthesizeAuthFileDetailed generates Auth entries for one auth JSON file payload
// and reports whether a plugin auth parser claimed the file.
func SynthesizeAuthFileDetailed(ctx *SynthesisContext, fullPath string, data []byte) ([]*coreauth.Auth, bool, error) {
	return synthesizeFileAuths(ctx, fullPath, data)
}

func synthesizeFileAuths(ctx *SynthesisContext, fullPath string, data []byte) ([]*coreauth.Auth, bool, error) {
	if ctx == nil || len(data) == 0 {
		return nil, false, nil
	}
	now := ctx.Now
	var metadata map[string]any
	if errUnmarshal := json.Unmarshal(data, &metadata); errUnmarshal != nil {
		if ctx.StrictFileParsing {
			return nil, false, fmt.Errorf("parse auth file: %w", errUnmarshal)
		}
		return nil, false, nil
	}
	coreauth.NormalizeCredentialMetadata(metadata)
	if errWeight := coreauth.ValidateAuthWeight(&coreauth.Auth{Metadata: metadata}); errWeight != nil {
		return nil, false, fmt.Errorf("invalid weight in %s: %w", filepath.Base(fullPath), errWeight)
	}
	// Invalid per-account rules must not drop an existing credential: keep the valid
	// entries and warn. Write entry points (upload and PATCH) reject them before persisting.
	perAccountExcluded, errExcluded := ExtractExcludedModelsFromMetadata(metadata)
	if errExcluded != nil {
		log.WithError(errExcluded).Warnf("ignoring invalid excluded models in auth file %s", filepath.Base(fullPath))
	}
	t, _ := metadata["type"].(string)
	provider := strings.ToLower(strings.TrimSpace(t))
	if provider == "gemini" {
		provider = "gemini-cli"
	}
	defaultID := fileRelativeAuthID(ctx.AuthDir, fullPath)
	defaultFileName := filepath.Base(fullPath)
	if ctx.PluginAuthParser != nil {
		auths, handled, errParse := parsePluginFileAuths(ctx.PluginAuthParser, pluginapi.AuthParseRequest{
			Provider: provider,
			Path:     fullPath,
			FileName: defaultFileName,
			RawJSON:  data,
		}, ctx.AuthDir)
		if errParse != nil && ctx.StrictFileParsing {
			return nil, false, fmt.Errorf("parse plugin auth file: %w", errParse)
		}
		if errParse == nil && handled {
			if ctx.StrictFileParsing {
				for _, auth := range auths {
					if auth == nil {
						continue
					}
					if errWeight := coreauth.ValidateAuthWeight(auth); errWeight != nil {
						return nil, true, fmt.Errorf("invalid plugin auth weight in %s: %w", defaultFileName, errWeight)
					}
				}
			}
			auths = compactPluginAuths(auths)
			if len(auths) == 0 {
				return nil, true, nil
			}
			filePortalHint := ""
			for _, key := range []string{"oauth_provider", "portal"} {
				if raw, ok := metadata[key].(string); ok {
					if hint := strings.ToLower(strings.TrimSpace(raw)); hint != "" {
						filePortalHint = hint
						break
					}
				}
			}
			perAccountModelAliases := ExtractOAuthModelAliasesFromMetadata(metadata)
			disabled, _ := metadata["disabled"].(bool)
			for index, auth := range auths {
				if auth == nil {
					continue
				}
				auth.FileName = strings.TrimSpace(auth.FileName)
				if auth.FileName == "" {
					auth.FileName = defaultFileName
				}
				auth.ID = strings.TrimSpace(auth.ID)
				if auth.ID == "" {
					auth.ID = defaultID
				}
				coreauth.NormalizeCredentialMetadata(auth.Metadata)
				if filePortalHint != "" {
					hasPortalHint := false
					for _, key := range []string{"oauth_provider", "portal"} {
						raw, _ := auth.Metadata[key].(string)
						if strings.TrimSpace(auth.Attributes[key]) != "" || strings.TrimSpace(raw) != "" {
							hasPortalHint = true
							break
						}
					}
					if !hasPortalHint {
						if auth.Metadata == nil {
							auth.Metadata = make(map[string]any)
						}
						if auth.Attributes == nil {
							auth.Attributes = make(map[string]string)
						}
						auth.Metadata["oauth_provider"] = filePortalHint
						auth.Attributes["oauth_provider"] = filePortalHint
						if setter, ok := auth.Storage.(interface{ SetMetadata(map[string]any) }); ok {
							setter.SetMetadata(auth.Metadata)
						}
					}
				}
				if len(auths) > 1 {
					coreauth.MarkPluginVirtualAuth(auth, fullPath, index)
				}
				auth.CreatedAt = now
				auth.UpdatedAt = now
				if auth.Attributes == nil {
					auth.Attributes = make(map[string]string)
				}
				auth.Attributes[coreauth.AttributePath] = fullPath
				auth.Attributes[coreauth.AttributeSource] = fullPath
				auth.Attributes[coreauth.AttributeSourceBackend] = coreauth.AuthSourceFile
				if disabled {
					auth.Disabled = true
					auth.Status = coreauth.StatusDisabled
					if auth.Metadata == nil {
						auth.Metadata = make(map[string]any)
					}
					auth.Metadata["disabled"] = true
				}
				if p, ok := metadata["proxy_url"].(string); ok && auth.ProxyURL == "" {
					auth.ProxyURL = strings.TrimSpace(p)
				}
				if pref, ok := metadata["prefix"].(string); ok && auth.Prefix == "" {
					auth.Prefix = strings.Trim(strings.TrimSpace(pref), "/")
				}
				if errWeight := coreauth.ApplyAuthWeightMetadata(auth, metadata); errWeight != nil {
					return nil, true, fmt.Errorf("invalid plugin auth weight in %s: %w", defaultFileName, errWeight)
				}
				coreauth.ApplyAuthPriorityMetadata(auth, metadata)
				if _, inherited := auth.Attributes[coreauth.AttributeFilePriority]; inherited {
					if setter, ok := auth.Storage.(interface{ SetMetadata(map[string]any) }); ok {
						setter.SetMetadata(auth.Metadata)
					}
				}
				if pluginAliases := coreauth.OAuthModelAliasesFromAttributes(auth.Attributes); len(pluginAliases) > 0 {
					coreauth.SetPluginOAuthModelAliasesAttribute(auth, pluginAliases)
				}
				if len(perAccountModelAliases) > 0 {
					coreauth.SetOAuthModelAliasesAttribute(auth, perAccountModelAliases)
				}
				applyVertexOpenAPISettingsAttribute(auth, metadata)
				ApplyAuthExcludedModelsMeta(auth, perAccountExcluded, "oauth")
				coreauth.ApplyCustomHeadersFromMetadata(auth)
				applyFingerprintProfileAttribute(auth, metadata)
				auth.BindFileSnapshot(fullPath, data)
			}
			return auths, true, nil
		}
	}
	if provider == "" || provider == "gemini-cli" {
		return nil, false, nil
	}
	label := provider
	if email, _ := metadata["email"].(string); email != "" {
		label = email
	}
	// Use relative path under authDir as ID to stay consistent with the file-based token store.
	id := defaultID

	proxyURL := ""
	if p, ok := metadata["proxy_url"].(string); ok {
		proxyURL = p
	}

	prefix := ""
	if rawPrefix, ok := metadata["prefix"].(string); ok {
		trimmed := strings.TrimSpace(rawPrefix)
		trimmed = strings.Trim(trimmed, "/")
		if trimmed != "" && !strings.Contains(trimmed, "/") {
			prefix = trimmed
		}
	}

	disabled, _ := metadata["disabled"].(bool)
	status := coreauth.StatusActive
	if disabled {
		status = coreauth.StatusDisabled
	}

	perAccountModelAliases := ExtractOAuthModelAliasesFromMetadata(metadata)

	a := &coreauth.Auth{
		ID:       id,
		FileName: filepath.Base(fullPath),
		Provider: provider,
		Label:    label,
		Prefix:   prefix,
		Status:   status,
		Disabled: disabled,
		Attributes: map[string]string{
			coreauth.AttributeSource:        fullPath,
			coreauth.AttributePath:          fullPath,
			coreauth.AttributeSourceBackend: coreauth.AuthSourceFile,
		},
		ProxyURL:  proxyURL,
		Metadata:  metadata,
		CreatedAt: now,
		UpdatedAt: now,
	}
	// Read priority from auth file.
	coreauth.ApplyAuthPriorityMetadata(a, metadata)
	if errWeight := coreauth.ApplyAuthWeightMetadata(a, metadata); errWeight != nil {
		return nil, false, fmt.Errorf("invalid auth weight in %s: %w", filepath.Base(fullPath), errWeight)
	}
	// Read note from auth file.
	if rawNote, ok := metadata["note"]; ok {
		if note, isStr := rawNote.(string); isStr {
			if trimmed := strings.TrimSpace(note); trimmed != "" {
				a.Attributes["note"] = trimmed
			}
		}
	}
	coreauth.ApplyCustomHeadersFromMetadata(a)
	coreauth.SetOAuthModelAliasesAttribute(a, perAccountModelAliases)
	applyOpenAPIModelsAttribute(a, metadata)
	applyVertexOpenAPISettingsAttribute(a, metadata)
	ApplyAuthExcludedModelsMeta(a, perAccountExcluded, "oauth")
	applyFingerprintProfileAttribute(a, metadata)
	// For Kimi auth files, preserve domain and base_url attributes.
	if provider == "kimi" || provider == "kimi-ai" || provider == "kimi.ai" || provider == "kimi.com" {
		if bu, ok := metadata["base_url"].(string); ok && strings.TrimSpace(bu) != "" {
			a.Attributes["base_url"] = strings.TrimSpace(bu)
		}
		if dom, ok := metadata["domain"].(string); ok && strings.TrimSpace(dom) != "" {
			a.Attributes["domain"] = strings.TrimSpace(dom)
		}
		resolvedDomain := kimiauth.ResolveKimiDomainFromAuth(a)
		if a.Attributes["domain"] == "" {
			a.Attributes["domain"] = resolvedDomain
		} else {
			a.Attributes["domain"] = kimiauth.NormalizeKimiDomain(a.Attributes["domain"])
		}
		if a.Attributes["base_url"] == "" {
			a.Attributes["base_url"] = kimiauth.ResolveKimiAPIBaseURL(resolvedDomain)
		}
	}
	// For codex auth files, extract plan_type from metadata or JWT id_token.
	if provider == "codex" {
		if ptRaw, ok := metadata["plan_type"].(string); ok && strings.TrimSpace(ptRaw) != "" {
			a.Attributes["plan_type"] = strings.TrimSpace(ptRaw)
		} else if idTokenRaw, ok := metadata["id_token"].(string); ok && strings.TrimSpace(idTokenRaw) != "" {
			if claims, errParse := codex.ParseJWTToken(idTokenRaw); errParse == nil && claims != nil {
				a.Attributes["plan_type"] = claims.GetPlanType()
			} else {
				a.Attributes["plan_type"] = codex.DefaultPlanType
			}
		}
	}
	a.BindFileSnapshot(fullPath, data)
	return []*coreauth.Auth{a}, false, nil
}

func fileRelativeAuthID(authDir, fullPath string) string {
	id := fullPath
	if trimmedDir := strings.TrimSpace(authDir); trimmedDir != "" {
		if rel, errRel := filepath.Rel(trimmedDir, fullPath); errRel == nil && rel != "" && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			id = rel
		} else {
			cleanDir := filepath.Clean(trimmedDir)
			cleanPath := filepath.Clean(fullPath)
			if !filepath.IsAbs(cleanDir) {
				if absDir, errAbs := filepath.Abs(cleanDir); errAbs == nil {
					cleanDir = absDir
				}
			}
			if !filepath.IsAbs(cleanPath) {
				if absPath, errAbs := filepath.Abs(cleanPath); errAbs == nil {
					cleanPath = absPath
				}
			}
			if relAbs, errRelAbs := filepath.Rel(cleanDir, cleanPath); errRelAbs == nil && relAbs != "" && relAbs != "." && relAbs != ".." && !strings.HasPrefix(relAbs, ".."+string(filepath.Separator)) {
				id = relAbs
			} else if evalDir, evalPath := evalSynthesizerPathSymlinks(cleanDir), evalSynthesizerPathSymlinks(cleanPath); evalDir != "" && evalPath != "" {
				if relEval, errRelEval := filepath.Rel(evalDir, evalPath); errRelEval == nil && relEval != "" && relEval != "." && relEval != ".." && !strings.HasPrefix(relEval, ".."+string(filepath.Separator)) {
					id = relEval
				}
			}
		}
	}
	if runtime.GOOS == "windows" {
		id = strings.ToLower(id)
	}
	return id
}

func evalSynthesizerPathSymlinks(path string) string {
	path = strings.TrimSpace(path)
	if path == "" {
		return ""
	}
	if real, errEval := filepath.EvalSymlinks(path); errEval == nil && strings.TrimSpace(real) != "" {
		return filepath.Clean(real)
	}
	if parent, errParent := filepath.EvalSymlinks(filepath.Dir(path)); errParent == nil && strings.TrimSpace(parent) != "" {
		return filepath.Clean(filepath.Join(parent, filepath.Base(path)))
	}
	return filepath.Clean(path)
}

type defaultAuthDirMultiParser interface {
	ParseAuthsWithDefaultAuthDir(context.Context, pluginapi.AuthParseRequest, string) ([]*coreauth.Auth, bool, error)
}

func parsePluginFileAuths(parser PluginAuthParser, req pluginapi.AuthParseRequest, defaultAuthDir string) ([]*coreauth.Auth, bool, error) {
	if parser == nil {
		return nil, false, nil
	}
	if dirParser, ok := parser.(defaultAuthDirMultiParser); ok {
		return dirParser.ParseAuthsWithDefaultAuthDir(context.Background(), req, defaultAuthDir)
	}
	if multiParser, ok := parser.(PluginMultiAuthParser); ok {
		return multiParser.ParseAuths(context.Background(), req)
	}
	auth, handled, errParse := parser.ParseAuth(context.Background(), req)
	if errParse != nil || !handled || auth == nil {
		return nil, handled, errParse
	}
	return []*coreauth.Auth{auth}, true, nil
}

func compactPluginAuths(auths []*coreauth.Auth) []*coreauth.Auth {
	if len(auths) == 0 {
		return nil
	}
	out := auths[:0]
	for _, auth := range auths {
		if auth == nil {
			continue
		}
		if errWeight := coreauth.ValidateAuthWeight(auth); errWeight != nil {
			continue
		}
		out = append(out, auth)
	}
	return out
}

// ExtractOAuthModelAliasesFromMetadata reads per-account model aliases from OAuth JSON metadata.
// "model_aliases" is canonical; "model-aliases" remains a legacy alias.
// Entries under "models" that specify both "name" and "alias" are also accepted.
func ExtractOAuthModelAliasesFromMetadata(metadata map[string]any) []config.OAuthModelAlias {
	if metadata == nil {
		return nil
	}
	var combined []config.OAuthModelAlias
	for _, key := range []string{"model_aliases", "model-aliases", "models"} {
		raw, ok := metadata[key]
		if !ok || raw == nil {
			continue
		}
		data, errMarshal := json.Marshal(raw)
		if errMarshal != nil {
			continue
		}
		var items []json.RawMessage
		if errUnmarshal := json.Unmarshal(data, &items); errUnmarshal != nil {
			continue
		}
		for _, item := range items {
			var alias config.OAuthModelAlias
			if errUnmarshal := json.Unmarshal(item, &alias); errUnmarshal != nil {
				continue
			}
			combined = append(combined, alias)
		}
	}
	if len(combined) == 0 {
		return nil
	}
	cfg := config.Config{
		OAuthModelAlias: map[string][]config.OAuthModelAlias{
			"auth": combined,
		},
	}
	cfg.SanitizeOAuthModelAlias()
	return cfg.OAuthModelAlias["auth"]
}

func applyVertexOpenAPISettingsAttribute(auth *coreauth.Auth, metadata map[string]any) {
	if auth == nil || auth.Provider != "vertex" {
		return
	}
	if auth.Attributes == nil {
		auth.Attributes = make(map[string]string)
	}
	switch value := metadata["openapi"].(type) {
	case bool:
		auth.Attributes["openapi"] = strconv.FormatBool(value)
	case string:
		if parsed, errParse := strconv.ParseBool(strings.TrimSpace(strings.ToLower(value))); errParse == nil {
			auth.Attributes["openapi"] = strconv.FormatBool(parsed)
		}
	}
	for _, key := range []string{"openapi_location", "openapi-location"} {
		if location, ok := metadata[key].(string); ok && strings.TrimSpace(location) != "" {
			auth.Attributes["openapi_location"] = strings.TrimSpace(location)
			break
		}
	}
	var rules []config.OAuthModelAlias
	seenAlias := make(map[string]struct{})
	seenNameOnly := make(map[string]struct{})
	for _, key := range []string{"model_aliases", "model-aliases", "models"} {
		data, errMarshal := json.Marshal(metadata[key])
		if errMarshal != nil {
			continue
		}
		var items []json.RawMessage
		if errUnmarshal := json.Unmarshal(data, &items); errUnmarshal != nil {
			continue
		}
		for _, item := range items {
			var rule config.OAuthModelAlias
			if errUnmarshal := json.Unmarshal(item, &rule); errUnmarshal != nil {
				continue
			}
			rule.Name = strings.TrimSpace(rule.Name)
			rule.Alias = strings.TrimSpace(rule.Alias)
			if rule.Name == "" {
				continue
			}
			if rule.Alias != "" && !strings.EqualFold(rule.Name, rule.Alias) {
				aliasKey := strings.ToLower(rule.Alias)
				if _, exists := seenAlias[aliasKey]; exists {
					continue
				}
				seenAlias[aliasKey] = struct{}{}
			} else if rule.OpenAPI != nil {
				nameKey := strings.ToLower(rule.Name)
				if _, exists := seenNameOnly[nameKey]; exists {
					continue
				}
				seenNameOnly[nameKey] = struct{}{}
			} else {
				continue
			}
			if rule.OpenAPI != nil {
				rules = append(rules, rule)
			}
		}
	}
	if len(rules) > 0 {
		if data, errMarshal := json.Marshal(rules); errMarshal == nil {
			auth.Attributes["vertex_model_openapi"] = string(data)
		}
	}
}

func applyOpenAPIModelsAttribute(auth *coreauth.Auth, metadata map[string]any) {
	if auth == nil || metadata == nil {
		return
	}
	var names []string
	seen := make(map[string]struct{})
	add := func(raw string) {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			return
		}
		key := strings.ToLower(trimmed)
		if _, exists := seen[key]; exists {
			return
		}
		seen[key] = struct{}{}
		names = append(names, trimmed)
	}
	for _, key := range []string{"openapi_models", "openapi-models", "models"} {
		raw, ok := metadata[key]
		if !ok || raw == nil {
			continue
		}
		switch v := raw.(type) {
		case string:
			for _, part := range strings.Split(v, ",") {
				add(part)
			}
		case []string:
			for _, item := range v {
				add(item)
			}
		case []any:
			for _, item := range v {
				switch elem := item.(type) {
				case string:
					add(elem)
				case map[string]any:
					if name, okName := elem["name"].(string); okName {
						add(name)
					}
				}
			}
		}
	}
	if len(names) == 0 {
		return
	}
	if auth.Attributes == nil {
		auth.Attributes = make(map[string]string)
	}
	auth.Attributes["openapi_models"] = strings.Join(names, ",")
}

// ExtractExcludedModelsFromMetadata reads per-account excluded models from the OAuth JSON metadata.
// "excluded_models" is canonical; "excluded-models" remains a legacy alias. The value must be a
// string array; a single string is also accepted for older hand-written files and is split on
// commas, because model IDs never contain commas. Any other type, or a non-string array element,
// is an error. For non-string elements the valid string entries are still returned with the
// error, so lenient readers can keep the usable rules while strict writers reject the value.
func ExtractExcludedModelsFromMetadata(metadata map[string]any) ([]string, error) {
	if metadata == nil {
		return nil, nil
	}
	key := "excluded_models"
	raw, ok := metadata[key]
	if !ok {
		key = "excluded-models"
		raw, ok = metadata[key]
	}
	if !ok || raw == nil {
		return nil, nil
	}
	var stringSlice []string
	var errInvalid error
	switch v := raw.(type) {
	case string:
		stringSlice = strings.Split(v, ",")
	case []string:
		stringSlice = v
	case []interface{}:
		stringSlice = make([]string, 0, len(v))
		for index, item := range v {
			s, okString := item.(string)
			if !okString {
				if errInvalid == nil {
					errInvalid = fmt.Errorf("metadata %s[%d] must be a string, got %T", key, index, item)
				}
				continue
			}
			stringSlice = append(stringSlice, s)
		}
	default:
		return nil, fmt.Errorf("metadata %s must be a string array, got %T", key, raw)
	}
	result := make([]string, 0, len(stringSlice))
	for _, s := range stringSlice {
		if trimmed := strings.TrimSpace(s); trimmed != "" {
			result = append(result, trimmed)
		}
	}
	return result, errInvalid
}
