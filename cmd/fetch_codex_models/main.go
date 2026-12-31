// Command fetch_codex_models connects to the Codex API using stored auth
// credentials and saves the dynamically fetched Codex client model catalog to a
// JSON file for inspection or offline use.
//
// Usage:
//
//	go run ./cmd/fetch_codex_models [flags]
//
// Flags:
//
//	--auths-dir       <path>  Directory containing auth JSON files (default: config auth-dir)
//	--config          <path>  Config file path                 (default: "config.yaml")
//	--output          <path>  Output JSON file path             (default: "codex_client_models.json")
//	--client-version <ver>   Codex client_version query value  (default: "0.154.0")
//	--pretty                 Pretty-print the output JSON      (default: true)
package main

import (
	"bytes"
	"context"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	codexauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/codex"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	sdkauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/proxyutil"
	log "github.com/sirupsen/logrus"
)

const (
	codexModelsBaseURL           = "https://chatgpt.com/backend-api/codex"
	codexModelsPath              = "/models"
	defaultClientVersion         = "0.177.1"
	defaultCodexUserAgent        = "codex_cli_rs/0.177.1 (Mac OS 26.3.1; arm64) iTerm.app/3.6.9"
	defaultCodexOriginator       = "codex_cli_rs"
	accessTokenRefreshLeeway     = 30 * time.Second
	baselineModelSlug            = "gpt-5.5"
	baselineModelVisibility      = "list"
	baselineMinimalClientVersion = "0.124.0"
	baselinePriorityServiceTier  = "priority"
)

func init() {
	logging.SetupBaseLogger()
	log.SetLevel(log.InfoLevel)
}

func main() {
	var authsDir string
	var configPath string
	var outputPath string
	var clientVersion string
	var pretty bool

	flag.StringVar(&authsDir, "auths-dir", "", "Directory containing auth JSON files (overrides config auth-dir)")
	flag.StringVar(&configPath, "config", "", "Configure File Path")
	flag.StringVar(&outputPath, "output", "codex_client_models.json", "Output JSON file path")
	flag.StringVar(&clientVersion, "client-version", defaultClientVersion, "Codex client_version query value")
	flag.BoolVar(&pretty, "pretty", true, "Pretty-print the output JSON")
	flag.Parse()
	authsDirOverridden := false
	flag.Visit(func(f *flag.Flag) {
		if f.Name == "auths-dir" {
			authsDirOverridden = true
		}
	})

	wd, err := os.Getwd()
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: cannot get working directory: %v\n", err)
		os.Exit(1)
	}

	if strings.TrimSpace(configPath) == "" {
		configPath = filepath.Join(wd, "config.yaml")
	}
	cfg, err := config.LoadConfigOptional(configPath, false)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: failed to load config file %s: %v\n", configPath, err)
		os.Exit(1)
	}
	if cfg == nil {
		cfg = &config.Config{}
	}

	if !authsDirOverridden {
		authsDir = cfg.AuthDir
	} else if strings.TrimSpace(authsDir) != "" && !strings.HasPrefix(strings.TrimSpace(authsDir), "~") && !filepath.IsAbs(authsDir) {
		authsDir = filepath.Join(wd, authsDir)
	}
	if authsDir, err = util.ResolveAuthDir(authsDir); err != nil {
		fmt.Fprintf(os.Stderr, "error: failed to resolve auth directory: %v\n", err)
		os.Exit(1)
	}
	if !filepath.IsAbs(outputPath) {
		outputPath = filepath.Join(wd, outputPath)
	}

	fmt.Printf("Scanning auth files in: %s\n", authsDir)

	fileStore := sdkauth.NewFileTokenStore()
	fileStore.SetBaseDir(authsDir)

	ctx := context.Background()
	auths, err := fileStore.List(ctx)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: failed to list auth files: %v\n", err)
		os.Exit(1)
	}
	if len(auths) == 0 {
		fmt.Fprintf(os.Stderr, "error: no auth files found in %s\n", authsDir)
		os.Exit(1)
	}

	chosen := findCodexAuth(auths)
	if chosen == nil {
		fmt.Fprintf(os.Stderr, "error: no enabled codex auth found in %s\n", authsDir)
		os.Exit(1)
	}

	fmt.Printf("Using auth: id=%s label=%s\n", chosen.ID, chosen.Label)

	accessToken, refreshed, err := ensureAccessToken(ctx, fileStore, chosen)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: failed to prepare codex access token: %v\n", err)
		os.Exit(1)
	}
	if refreshed {
		fmt.Println("Refreshed Codex access token.")
	}

	fmt.Println("Fetching Codex model list from upstream...")

	raw, count, err := fetchModels(ctx, chosen, accessToken, clientVersion)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: failed to fetch codex models: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("Fetched %d models.\n", count)

	if pretty {
		raw, err = prettyJSON(raw)
		if err != nil {
			fmt.Fprintf(os.Stderr, "error: failed to format JSON: %v\n", err)
			os.Exit(1)
		}
	}

	if err = os.WriteFile(outputPath, raw, 0o644); err != nil {
		fmt.Fprintf(os.Stderr, "error: failed to write output file %s: %v\n", outputPath, err)
		os.Exit(1)
	}

	fmt.Printf("Model list saved to: %s\n", outputPath)
}

func findCodexAuth(auths []*coreauth.Auth) *coreauth.Auth {
	for _, auth := range auths {
		if auth == nil || auth.Disabled {
			continue
		}
		if !strings.EqualFold(strings.TrimSpace(auth.Provider), "codex") {
			continue
		}
		if metaStringValue(auth.Metadata, "access_token") == "" && metaStringValue(auth.Metadata, "refresh_token") == "" {
			continue
		}
		return auth
	}
	return nil
}

func ensureAccessToken(ctx context.Context, store *sdkauth.FileTokenStore, auth *coreauth.Auth) (string, bool, error) {
	accessToken := metaStringValue(auth.Metadata, "access_token")
	if accessToken != "" {
		if expiresAt, ok := auth.ExpirationTime(); !ok || time.Now().Add(accessTokenRefreshLeeway).Before(expiresAt) {
			return accessToken, false, nil
		}
	}

	refreshToken := metaStringValue(auth.Metadata, "refresh_token")
	if refreshToken == "" {
		if accessToken != "" {
			return accessToken, false, nil
		}
		return "", false, fmt.Errorf("missing access_token and refresh_token")
	}

	journal, errJournal := store.RefreshJournalFor(auth)
	if errJournal != nil {
		return "", false, errJournal
	}
	svc := codexauth.NewCodexAuthWithProxyURL(nil, auth.ProxyURL)
	svc.SetRefreshJournal(journal)
	tokenData, errRefresh := svc.RefreshTokensWithRetry(ctx, refreshToken, 3)
	if errRefresh != nil {
		return "", false, errRefresh
	}
	if strings.TrimSpace(tokenData.AccessToken) == "" {
		return "", false, fmt.Errorf("refresh response did not include access_token")
	}

	if auth.Metadata == nil {
		auth.Metadata = make(map[string]any)
	}
	auth.Metadata["id_token"] = tokenData.IDToken
	auth.Metadata["access_token"] = tokenData.AccessToken
	if tokenData.RefreshToken != "" {
		auth.Metadata["refresh_token"] = tokenData.RefreshToken
	}
	if tokenData.AccountID != "" {
		auth.Metadata["account_id"] = tokenData.AccountID
	}
	if tokenData.Email != "" {
		auth.Metadata["email"] = tokenData.Email
	}
	auth.Metadata["expired"] = tokenData.Expire
	auth.Metadata["type"] = "codex"
	auth.Metadata["last_refresh"] = time.Now().Format(time.RFC3339)

	planType := strings.TrimSpace(tokenData.PlanType)
	if planType == "" && tokenData.IDToken != "" {
		if claims, errParse := codexauth.ParseJWTToken(tokenData.IDToken); errParse == nil && claims != nil {
			planType = claims.GetPlanType()
		}
	}
	if planType == "" {
		planType = codexauth.DefaultPlanType
	}
	auth.Metadata["plan_type"] = planType
	if auth.Attributes == nil {
		auth.Attributes = make(map[string]string)
	}
	auth.Attributes["plan_type"] = planType

	if _, errSave := store.Save(ctx, auth); errSave != nil {
		return "", false, fmt.Errorf("failed to save refreshed auth: %w", errSave)
	}

	return tokenData.AccessToken, true, nil
}

func fetchModels(ctx context.Context, auth *coreauth.Auth, accessToken, clientVersion string) ([]byte, int, error) {
	modelsURL, errURL := codexModelsURL(clientVersion)
	if errURL != nil {
		return nil, 0, errURL
	}

	httpReq, errReq := http.NewRequestWithContext(ctx, http.MethodGet, modelsURL, nil)
	if errReq != nil {
		return nil, 0, errReq
	}
	httpReq.Close = true
	httpReq.Header.Set("Accept", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+accessToken)
	httpReq.Header.Set("Originator", defaultCodexOriginator)
	httpReq.Header.Set("User-Agent", defaultCodexUserAgent)
	if accountID := metaStringValue(auth.Metadata, "account_id"); accountID != "" {
		httpReq.Header.Set("Chatgpt-Account-Id", accountID)
	}
	if auth != nil {
		util.ApplyCustomHeadersFromAttrs(httpReq, auth.Attributes)
	}

	httpClient := &http.Client{}
	if auth != nil {
		if transport, _, errProxy := proxyutil.BuildHTTPTransport(auth.ProxyURL); errProxy == nil && transport != nil {
			httpClient.Transport = transport
		}
	}

	httpResp, errDo := httpClient.Do(httpReq)
	if errDo != nil {
		return nil, 0, errDo
	}

	bodyBytes, errRead := io.ReadAll(httpResp.Body)
	if errClose := httpResp.Body.Close(); errClose != nil && errRead == nil {
		errRead = errClose
	}
	if errRead != nil {
		return nil, 0, errRead
	}

	if httpResp.StatusCode < http.StatusOK || httpResp.StatusCode >= http.StatusMultipleChoices {
		return nil, 0, fmt.Errorf("models request failed with status %d: %s", httpResp.StatusCode, strings.TrimSpace(string(bodyBytes)))
	}

	bodyBytes, count, errEnsure := ensureBaselineModel(bodyBytes)
	if errEnsure != nil {
		return nil, 0, errEnsure
	}
	return bodyBytes, count, nil
}

func ensureBaselineModel(raw []byte) ([]byte, int, error) {
	var payload struct {
		Models []json.RawMessage `json:"models"`
	}
	if errUnmarshal := json.Unmarshal(raw, &payload); errUnmarshal != nil {
		return nil, 0, fmt.Errorf("failed to parse response JSON: %w", errUnmarshal)
	}
	// Keep this check intentionally loose: fetch_codex_models dumps the upstream
	// Codex API payload. Strict CPA catalog validation belongs in
	// cmd/validate_codex_models and registry.ValidateCodexClientModelsJSON.
	if payload.Models == nil {
		return nil, 0, fmt.Errorf("response JSON does not contain models array")
	}
	if len(payload.Models) == 0 {
		return raw, 0, nil
	}

	foundBaseline := false
	rawDoc := ojson.NewDoc(raw)
	rawModified := false
	for i, modelRaw := range payload.Models {
		slugResult := ojson.GetBytesNoCopy(modelRaw, "slug")
		if slugResult.Type != ojson.String || strings.TrimSpace(slugResult.Str) != baselineModelSlug {
			continue
		}
		foundBaseline = true
		visResult := ojson.GetBytesNoCopy(modelRaw, "visibility")
		if visResult.Type != ojson.String || visResult.Str != baselineModelVisibility {
			if errSet := rawDoc.Set(fmt.Sprintf("models.%d.visibility", i), baselineModelVisibility); errSet != nil {
				return nil, 0, fmt.Errorf("failed to update %s visibility: %w", baselineModelSlug, errSet)
			}
			rawModified = true
		}
		if modChanged, errMod := sanitizeBaselineInputModalities(rawDoc, modelRaw, fmt.Sprintf("models.%d.", i)); errMod != nil {
			return nil, 0, fmt.Errorf("failed to sanitize %s input_modalities: %w", baselineModelSlug, errMod)
		} else if modChanged {
			rawModified = true
		}
	}

	count := len(payload.Models)
	if !foundBaseline {
		templateRaw := selectBaselineTemplateModel(payload.Models)
		cloneDoc := ojson.NewDoc(templateRaw)
		if errSet := cloneDoc.Set("slug", baselineModelSlug); errSet != nil {
			return nil, 0, fmt.Errorf("failed to set %s slug on cloned model: %w", baselineModelSlug, errSet)
		}
		visResult := ojson.GetBytesNoCopy(templateRaw, "visibility")
		if visResult.Type != ojson.String || visResult.Str != baselineModelVisibility {
			if errSet := cloneDoc.Set("visibility", baselineModelVisibility); errSet != nil {
				return nil, 0, fmt.Errorf("failed to set %s visibility on cloned model: %w", baselineModelSlug, errSet)
			}
		}
		for _, reset := range []struct {
			path  string
			value any
		}{
			{path: "minimal_client_version", value: baselineMinimalClientVersion},
			{path: "tool_mode", value: "direct"},
			{path: "use_responses_lite", value: false},
			{path: "supports_reasoning_effort_updates", value: false},
		} {
			if errSet := cloneDoc.Set(reset.path, reset.value); errSet != nil {
				return nil, 0, fmt.Errorf("failed to set %s %s on cloned model: %w", baselineModelSlug, reset.path, errSet)
			}
		}
		if _, errMod := sanitizeBaselineInputModalities(cloneDoc, templateRaw, ""); errMod != nil {
			return nil, 0, fmt.Errorf("failed to sanitize %s input_modalities on cloned model: %w", baselineModelSlug, errMod)
		}
		if errSet := rawDoc.SetRawBytes("models.-1", cloneDoc.Bytes()); errSet != nil {
			return nil, 0, fmt.Errorf("failed to append %s model: %w", baselineModelSlug, errSet)
		}
		rawModified = true
		count++
	}
	if rawModified {
		raw = rawDoc.Bytes()
	}

	return raw, count, nil
}

// selectBaselineTemplateModel chooses the best source model to clone when
// synthesizing the gpt-5.5 baseline entry, prioritizing visibility ("list"),
// API support (supported_in_api), and the "priority" service tier in that
// order. If no candidate advertises "priority", it falls back to the highest
// scoring visible/API-supported model (and finally models[0]).
func selectBaselineTemplateModel(models []json.RawMessage) json.RawMessage {
	best := models[0]
	bestScore := -1
	for _, modelRaw := range models {
		score := 0
		visResult := ojson.GetBytesNoCopy(modelRaw, "visibility")
		if visResult.Type == ojson.String && strings.TrimSpace(visResult.Str) == baselineModelVisibility {
			score += 4
		}
		apiResult := ojson.GetBytesNoCopy(modelRaw, "supported_in_api")
		if apiResult.Type == ojson.True {
			score += 2
		}
		if hasPriorityServiceTier(modelRaw) {
			score++
		}
		if score > bestScore {
			best = modelRaw
			bestScore = score
			if bestScore == 7 {
				return best
			}
		}
	}
	return best
}

// sanitizeBaselineInputModalities restricts a baseline model entry's
// input_modalities to Codex-supported modalities ("text" and "image") and
// removes supports_image_detail_original when "image" is absent.
func sanitizeBaselineInputModalities(doc *ojson.Doc, modelRaw json.RawMessage, prefix string) (bool, error) {
	modsResult := ojson.GetBytesNoCopy(modelRaw, "input_modalities")
	if !modsResult.IsArray() {
		return false, nil
	}

	filtered := make([]string, 0, 2)
	seen := make(map[string]struct{}, 2)
	needsModalitiesUpdate := false
	hasImage := false
	modsResult.ForEach(func(_, item ojson.Result) bool {
		if item.Type != ojson.String {
			needsModalitiesUpdate = true
			return true
		}
		modality := strings.ToLower(strings.TrimSpace(item.Str))
		if modality != item.Str {
			needsModalitiesUpdate = true
		}
		switch modality {
		case "text", "image":
			if _, dup := seen[modality]; dup {
				needsModalitiesUpdate = true
				return true
			}
			seen[modality] = struct{}{}
			filtered = append(filtered, modality)
			if modality == "image" {
				hasImage = true
			}
		default:
			needsModalitiesUpdate = true
		}
		return true
	})

	modified := false
	if needsModalitiesUpdate {
		if errSet := doc.Set(prefix+"input_modalities", filtered); errSet != nil {
			return false, errSet
		}
		modified = true
	}
	if !hasImage && ojson.GetBytesNoCopy(modelRaw, "supports_image_detail_original").Exists() {
		if errDel := doc.Delete(prefix + "supports_image_detail_original"); errDel != nil {
			return false, errDel
		}
		modified = true
	}
	return modified, nil
}

func hasPriorityServiceTier(modelRaw json.RawMessage) bool {
	tiers := ojson.GetBytesNoCopy(modelRaw, "service_tiers")
	if !tiers.IsArray() {
		return false
	}
	found := false
	tiers.ForEach(func(_, tier ojson.Result) bool {
		id := tier.Get("id")
		if id.Type == ojson.String && strings.TrimSpace(id.Str) == baselinePriorityServiceTier {
			found = true
			return false
		}
		return true
	})
	return found
}

func codexModelsURL(clientVersion string) (string, error) {
	u, err := url.Parse(codexModelsBaseURL + codexModelsPath)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(clientVersion) != "" {
		q := u.Query()
		q.Set("client_version", strings.TrimSpace(clientVersion))
		u.RawQuery = q.Encode()
	}
	return u.String(), nil
}

func countModels(raw []byte) (int, error) {
	var payload struct {
		Models []json.RawMessage `json:"models"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return 0, fmt.Errorf("failed to parse response JSON: %w", err)
	}
	// Keep this check intentionally loose: fetch_codex_models dumps the upstream
	// Codex API payload. Strict CPA catalog validation belongs in
	// cmd/validate_codex_models and registry.ValidateCodexClientModelsJSON.
	if payload.Models == nil {
		return 0, fmt.Errorf("response JSON does not contain models array")
	}
	return len(payload.Models), nil
}

func prettyJSON(raw []byte) ([]byte, error) {
	var buf bytes.Buffer
	if err := json.Indent(&buf, raw, "", "  "); err != nil {
		return nil, err
	}
	buf.WriteByte('\n')
	return buf.Bytes(), nil
}

func metaStringValue(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	v, ok := m[key]
	if !ok {
		return ""
	}
	switch val := v.(type) {
	case string:
		return strings.TrimSpace(val)
	default:
		return ""
	}
}
