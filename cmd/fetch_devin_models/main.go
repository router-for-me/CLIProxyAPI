// Command fetch_devin_models connects to the Devin/Codeium Connect-RPC API using
// DEVIN_API_KEY or stored auth credentials and saves the model catalog.
// With DEVIN_API_KEY set, no config or auth files are required. An explicit
// --config can still provide proxy settings.
//
// Usage:
//
//	go run ./cmd/fetch_devin_models [flags]
//
// Flags:
//
//	--auths-dir <path>  Directory containing auth JSON files (default: config auth-dir)
//	--config    <path>  Config file path                 (default: "config.yaml")
//	--output    <path>  Output JSON file path             (default: "devin_models.json")
//	--raw               Dump all raw variants without aggregating thinking levels (default: false)
//	--pretty            Pretty-print the output JSON      (default: true)
package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/devin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	sdkauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
	"google.golang.org/protobuf/encoding/protowire"
)

const (
	devinGetCliModelConfigsURL = "https://server.codeium.com/exa.api_server_pb.ApiServerService/GetCliModelConfigs"
	devinDefaultUserAgent      = "connect-go/1.19.1 (go1.25.0)"
)

func init() {
	logging.SetupBaseLogger()
	log.SetLevel(log.InfoLevel)
}

type devinCatalogOutput struct {
	Devin []devinModelJSON `json:"devin"`
}

type devinModelJSON struct {
	ID                        string             `json:"id"`
	Object                    string             `json:"object"`
	Type                      string             `json:"type"`
	OwnedBy                   string             `json:"owned_by"`
	DisplayName               string             `json:"display_name"`
	ContextLength             int                `json:"context_length,omitempty"`
	MaxCompletionTokens       int                `json:"max_completion_tokens,omitempty"`
	SupportedInputModalities  []string           `json:"supportedInputModalities,omitempty"`
	SupportedOutputModalities []string           `json:"supportedOutputModalities,omitempty"`
	Thinking                  *devinThinkingJSON `json:"thinking,omitempty"`
}

type devinThinkingJSON struct {
	Levels []string `json:"levels,omitempty"`
}

type rawDevinModel struct {
	UID                 string
	Label               string
	ContextLength       int
	Multimodal          bool
	VendorID            uint64
	MaxCompletionTokens int
	Disabled            bool
	DisplayOption       int
	IsRouter            bool
	HasHarness          bool
	EffortTier          string
	OneMillionContext   bool
}

func main() {
	var authsDir string
	var configPath string
	var outputPath string
	var rawOutput bool
	var pretty bool

	flag.StringVar(&authsDir, "auths-dir", "", "Directory containing auth JSON files (overrides config auth-dir)")
	flag.StringVar(&configPath, "config", "", "Config file (defaults to config.yaml unless DEVIN_API_KEY is set)")
	flag.StringVar(&outputPath, "output", "devin_models.json", "Output JSON file path")
	flag.BoolVar(&rawOutput, "raw", false, "Dump all raw model configurations without aggregation")
	flag.BoolVar(&pretty, "pretty", true, "Pretty-print the output JSON")
	flag.Parse()

	ctx := context.Background()
	cfg, chosen, apiKey, err := resolveCredentials(ctx, configPath, authsDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}

	fmt.Println("Fetching Devin model catalog from upstream...")

	rawModels, err := fetchRawDevinModels(ctx, cfg, chosen, apiKey)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: fetch failed: %v\n", err)
		os.Exit(1)
	}

	fmt.Printf("Successfully fetched %d raw model configs from upstream.\n", len(rawModels))

	var outputJSON devinCatalogOutput
	if rawOutput {
		outputJSON.Devin = formatRawModels(rawModels)
	} else {
		outputJSON.Devin = aggregateModels(rawModels)
	}
	if len(outputJSON.Devin) == 0 {
		fmt.Fprintln(os.Stderr, "error: no Devin models returned")
		os.Exit(1)
	}

	var encoded []byte
	if pretty {
		encoded, err = json.MarshalIndent(outputJSON, "", "  ")
	} else {
		encoded, err = json.Marshal(outputJSON)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: failed to encode JSON: %v\n", err)
		os.Exit(1)
	}
	if !rawOutput {
		if _, errValidate := registry.ValidateDevinModelsJSON(encoded); errValidate != nil {
			fmt.Fprintf(os.Stderr, "error: invalid Devin catalog: %v\n", errValidate)
			os.Exit(1)
		}
	}

	if err := os.MkdirAll(filepath.Dir(outputPath), 0o755); err != nil {
		fmt.Fprintf(os.Stderr, "error: failed to create output directory: %v\n", err)
		os.Exit(1)
	}
	if err := os.WriteFile(outputPath, encoded, 0o644); err != nil {
		fmt.Fprintf(os.Stderr, "error: failed to write output file: %v\n", err)
		os.Exit(1)
	}

	fmt.Printf("Catalog written to: %s (%d models)\n", outputPath, len(outputJSON.Devin))
}

func resolveCredentials(ctx context.Context, configPath, authsDir string) (*config.Config, *coreauth.Auth, string, error) {
	key, fromEnv := os.LookupEnv("DEVIN_API_KEY")
	key = strings.TrimSpace(key)
	if fromEnv && key == "" {
		return nil, nil, "", errors.New("DEVIN_API_KEY is empty")
	}
	cfg := &config.Config{}
	if configPath != "" || !fromEnv {
		if configPath == "" {
			configPath = "config.yaml"
		}
		loaded, err := config.LoadConfig(configPath)
		if err != nil {
			return nil, nil, "", fmt.Errorf("load config: %w", err)
		}
		cfg = loaded
	}
	if fromEnv {
		return cfg, nil, devin.FormatSessionToken(key), nil
	}
	if authsDir == "" {
		authsDir = cfg.AuthDir
	}
	dir, err := util.ResolveAuthDir(authsDir)
	if err != nil {
		return nil, nil, "", fmt.Errorf("resolve auth directory: %w", err)
	}
	store := sdkauth.NewFileTokenStore()
	store.SetBaseDir(dir)
	auths, err := store.List(ctx)
	if err != nil {
		return nil, nil, "", fmt.Errorf("list auth files: %w", err)
	}
	for _, a := range auths {
		if a == nil || a.Disabled || !strings.EqualFold(strings.TrimSpace(a.Provider), "devin") {
			continue
		}
		if token := coreauth.DevinSessionToken(a); token != "" {
			return cfg, a, devin.FormatSessionToken(token), nil
		}
	}
	return nil, nil, "", errors.New("no enabled Devin credential with an API key found")
}

func fetchRawDevinModels(ctx context.Context, cfg *config.Config, auth *coreauth.Auth, apiKey string) ([]rawDevinModel, error) {
	fetchCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	f1Bytes := helps.BuildDevinClientMetadataBytes(apiKey, "", "")
	// Metadata.supported_model_displays is a packed list of CLI display options.
	f1Bytes = protowire.AppendTag(f1Bytes, 30, protowire.BytesType)
	f1Bytes = protowire.AppendBytes(f1Bytes, []byte{3, 4, 6, 7, 8})
	var reqBody []byte
	reqBody = protowire.AppendTag(reqBody, 1, protowire.BytesType)
	reqBody = protowire.AppendBytes(reqBody, f1Bytes)

	req, err := http.NewRequestWithContext(fetchCtx, http.MethodPost, devinGetCliModelConfigsURL, bytes.NewReader(reqBody))
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}

	req.Header.Set("Authorization", "Basic "+apiKey+"-"+apiKey)
	req.Header.Set("Content-Type", "application/proto")
	req.Header.Set("Connect-Protocol-Version", "1")
	req.Header.Set("User-Agent", devinDefaultUserAgent)

	httpClient := helps.NewProxyAwareHTTPClient(fetchCtx, cfg, auth, 30*time.Second)
	if httpClient == nil {
		httpClient = http.DefaultClient
	}

	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("do request: %w", err)
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.Errorf("failed to close response body: %v", errClose)
		}
	}()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("upstream returned status %d", resp.StatusCode)
	}

	respBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read response body: %w", err)
	}

	return parseRawDevinModelsProto(respBytes)
}

func parseRawDevinModelsProto(b []byte) ([]rawDevinModel, error) {
	var results []rawDevinModel
	err := visitFields(b, func(num protowire.Number, _ uint64, data []byte) error {
		if num != 1 || data == nil {
			return nil
		}
		model, err := parseSingleModelConfig(data)
		if err != nil {
			return fmt.Errorf("decode Devin model config: %w", err)
		}
		if model.UID != "" {
			results = append(results, model)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return results, nil
}

// visitFields decodes the two wire types used by the catalog and skips
// unknown fixed-width fields and groups.
func visitFields(b []byte, visit func(protowire.Number, uint64, []byte) error) error {
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return protowire.ParseError(n)
		}
		b = b[n:]
		var v uint64
		var data []byte
		switch typ {
		case protowire.VarintType:
			v, n = protowire.ConsumeVarint(b)
		case protowire.BytesType:
			data, n = protowire.ConsumeBytes(b)
		default:
			n = protowire.ConsumeFieldValue(num, typ, b)
		}
		if n < 0 {
			return protowire.ParseError(n)
		}
		if typ == protowire.VarintType || typ == protowire.BytesType {
			if err := visit(num, v, data); err != nil {
				return err
			}
		}
		b = b[n:]
	}
	return nil
}

func parseSingleModelConfig(b []byte) (rawDevinModel, error) {
	var m rawDevinModel
	var info []byte
	err := visitFields(b, func(num protowire.Number, v uint64, data []byte) error {
		switch num {
		case 1:
			m.Label = strings.TrimSpace(string(data))
		case 4:
			m.Disabled = v != 0
		case 5:
			m.Multimodal = v != 0
		case 10:
			m.VendorID = v
		case 18:
			m.ContextLength = int(int32(v))
		case 22:
			m.UID = strings.TrimSpace(string(data))
		case 23:
			info = data
		case 30:
			return m.parseFamily(data)
		}
		return nil
	})
	if err != nil {
		return m, err
	}
	// Read nested capabilities last, independent of protobuf field order.
	err = visitFields(info, func(num protowire.Number, v uint64, data []byte) error {
		switch num {
		case 4: // ModelInfo.max_tokens
			if m.ContextLength <= 0 {
				m.ContextLength = int(int32(v))
			}
		case 6: // Omitted supports_images inside a present ModelFeatures means false.
			m.Multimodal = false
			return visitFields(data, func(feature protowire.Number, enabled uint64, _ []byte) error {
				if feature == 11 {
					m.Multimodal = enabled != 0
				}
				return nil
			})
		case 13: // ModelInfo.max_output_tokens
			m.MaxCompletionTokens = int(int32(v))
		case 20: // ModelInfo.harness_uids
			m.HasHarness = m.HasHarness || len(data) > 0
		case 22:
			m.DisplayOption = int(v)
		case 25:
			m.IsRouter = v != 0
		}
		return nil
	})
	return m, err
}

// Some families use the bare UID for an effort tier, e.g. SWE-1.7 Max.
// Keep the wire-derived CPA ID even when the family label differs.
func (m *rawDevinModel) parseFamily(family []byte) error {
	var thinkingOff bool
	err := visitFields(family, func(num protowire.Number, _ uint64, data []byte) error {
		if num != 2 {
			return nil
		}
		key, name, order, err := parseFamilyEntry(data)
		if err != nil {
			return err
		}
		switch key {
		case "thinking":
			thinkingOff = order == 0
		case "1m context":
			m.OneMillionContext = order == 1
		case "effort", "reasoning effort":
			switch name {
			case "none", "nothinking":
				m.EffortTier = "none"
			case "minimal", "low", "medium", "high", "xhigh", "max":
				m.EffortTier = name
			}
		}
		return nil
	})
	if thinkingOff {
		m.EffortTier = "none"
	}
	return err
}

func parseFamilyEntry(entry []byte) (key, name string, order int, err error) {
	err = visitFields(entry, func(num protowire.Number, _ uint64, data []byte) error {
		switch num {
		case 1:
			key = strings.ToLower(strings.TrimSpace(string(data)))
		case 2:
			return visitFields(data, func(field protowire.Number, v uint64, text []byte) error {
				switch field {
				case 1:
					order = int(v)
				case 2:
					name = strings.ReplaceAll(strings.ToLower(string(text)), " ", "")
				}
				return nil
			})
		}
		return nil
	})
	return
}

func withDefault(value, fallback int) int {
	if value > 0 {
		return value
	}
	return fallback
}

func vendorName(id uint64, uid string) string {
	switch id {
	case 1:
		return "cognition"
	case 2:
		return "openai"
	case 3:
		return "anthropic"
	case 4:
		return "google"
	case 6:
		return "deepseek"
	case 7:
		return "moonshot"
	case 9:
		return "zhipu"
	case 11:
		return "nvidia"
	default:
		if strings.Contains(strings.ToLower(uid), "grok") {
			return "xai"
		}
		return "devin"
	}
}

func formatRawModels(raw []rawDevinModel) []devinModelJSON {
	res := make([]devinModelJSON, 0, len(raw))
	for _, r := range raw {
		res = append(res, r.catalogModel())
	}
	return res
}

// Apply defaults after aggregation so a missing limit cannot mask a smaller
// upstream value on another variant.
func (r rawDevinModel) catalogModel() devinModelJSON {
	modalities := []string{"text"}
	if r.Multimodal {
		modalities = append(modalities, "image")
	}
	return devinModelJSON{
		ID:                        r.UID,
		Object:                    "model",
		Type:                      "devin",
		OwnedBy:                   vendorName(r.VendorID, r.UID),
		DisplayName:               r.Label,
		ContextLength:             withDefault(r.ContextLength, 200_000),
		MaxCompletionTokens:       withDefault(r.MaxCompletionTokens, 64_000),
		SupportedInputModalities:  modalities,
		SupportedOutputModalities: []string{"text"},
	}
}

var devinCompoundSuffixes = []struct {
	suffix string
	effort string
	readd  string
}{
	{suffix: "-low-fast", effort: "low"},
	{suffix: "-medium-fast", effort: "medium"},
	{suffix: "-high-fast", effort: "high"},
	{suffix: "-xhigh-fast", effort: "xhigh"},
	{suffix: "-max-fast", effort: "max"},
	{suffix: "-none-fast", effort: "none"},
	{suffix: "-low-priority", effort: "low"},
	{suffix: "-medium-priority", effort: "medium"},
	{suffix: "-high-priority", effort: "high"},
	{suffix: "-xhigh-priority", effort: "xhigh"},
	{suffix: "-max-priority", effort: "max"},
	{suffix: "-none-priority", effort: "none"},
	{suffix: "-thinking-1m", effort: "", readd: "-1m"},
	{suffix: "-thinking", effort: ""},
	{suffix: "-max-1m", effort: "max", readd: "-1m"},
	{suffix: "-none-1m", effort: "none", readd: "-1m"},
	// Lightning tier keeps the effort before the -lightning suffix upstream
	// (e.g. swe-2-high-lightning), so it aggregates as <base>-lightning.
	{suffix: "-minimal-lightning", effort: "minimal", readd: "-lightning"},
	{suffix: "-low-lightning", effort: "low", readd: "-lightning"},
	{suffix: "-medium-lightning", effort: "medium", readd: "-lightning"},
	{suffix: "-high-lightning", effort: "high", readd: "-lightning"},
	{suffix: "-xhigh-lightning", effort: "xhigh", readd: "-lightning"},
	{suffix: "-max-lightning", effort: "max", readd: "-lightning"},
	{suffix: "-none-lightning", effort: "none", readd: "-lightning"},
}

var devinSimpleEffortSuffixes = []struct {
	suffix string
	effort string
}{
	{suffix: "-none", effort: "none"},
	{suffix: "-minimal", effort: "minimal"},
	{suffix: "-low", effort: "low"},
	{suffix: "-medium", effort: "medium"},
	{suffix: "-high", effort: "high"},
	{suffix: "-xhigh", effort: "xhigh"},
	{suffix: "-max", effort: "max"},
}

func splitDevinUID(uid string) (string, string) {
	if uid == "swe-1-6-slow" {
		return uid, ""
	}
	if uid == "swe-1-6-fast" {
		return "swe-1-6", ""
	}

	upper := strings.ToUpper(uid)
	for _, s := range []struct {
		suffix string
		effort string
	}{
		{"_NONE", "none"},
		{"_MINIMAL", "minimal"},
		{"_LOW", "low"},
		{"_MEDIUM", "medium"},
		{"_HIGH", "high"},
		{"_XHIGH", "xhigh"},
		{"_MAX", "max"},
		{"_THINKING", "high"},
	} {
		if strings.HasSuffix(upper, s.suffix) {
			base := uid[:len(uid)-len(s.suffix)]
			return base, s.effort
		}
	}

	for _, s := range devinCompoundSuffixes {
		if strings.HasSuffix(uid, s.suffix) {
			base := uid[:len(uid)-len(s.suffix)]
			if s.readd != "" {
				base += s.readd
			}
			return base, s.effort
		}
	}

	for _, s := range devinSimpleEffortSuffixes {
		if strings.HasSuffix(uid, s.suffix) {
			base := uid[:len(uid)-len(s.suffix)]
			return base, s.effort
		}
	}

	return uid, ""
}

func (m rawDevinModel) selectable() bool {
	// Quick review and internal defaults are not selectable chat models.
	if m.Disabled || m.DisplayOption == 4 || m.DisplayOption == 6 {
		return false
	}
	// Routers without a harness (e.g. adaptive) require AssignModel before chat.
	if (m.IsRouter || m.DisplayOption == 3) && !m.HasHarness {
		return false
	}
	// A Fusion pairing names two models, not a single chat UID.
	return !strings.HasPrefix(m.UID, "fusion-") || strings.Index(m.UID, "-sidekick-") <= len("fusion-")
}

func aggregateModels(raw []rawDevinModel) []devinModelJSON {
	type aggEntry struct {
		rawDevinModel
		levels map[string]struct{}
	}

	grouped := make(map[string]*aggEntry)
	var order []string

	seen := make(map[string]bool)
	for _, r := range raw {
		if seen[r.UID] || !r.selectable() {
			continue
		}
		seen[r.UID] = true
		base, level := splitDevinUID(r.UID)
		// A standalone priority UID is already complete, with no effort suffix.
		if level == "" && !strings.HasSuffix(base, "-priority") {
			level = r.EffortTier
		}
		if base == "" {
			base = r.UID
		}
		isBase := (base == r.UID)

		entry, exists := grouped[base]
		if !exists {
			initialLevels := make(map[string]struct{})
			if mInfo := registry.LookupDevinModel(base); mInfo != nil && mInfo.Thinking != nil {
				for _, l := range mInfo.Thinking.Levels {
					if l != "" && l != "priority" {
						initialLevels[l] = struct{}{}
					}
				}
			}
			entry = &aggEntry{
				rawDevinModel: rawDevinModel{UID: base, Label: r.Label, VendorID: r.VendorID},
				levels:        initialLevels,
			}
			grouped[base] = entry
			order = append(order, base)
		}

		if isBase {
			entry.Label = r.Label
			if r.VendorID != 0 {
				entry.VendorID = r.VendorID
			}
		}
		entry.Multimodal = entry.Multimodal || r.Multimodal
		entry.OneMillionContext = entry.OneMillionContext || r.OneMillionContext
		entry.ContextLength = max(entry.ContextLength, r.ContextLength)
		entry.MaxCompletionTokens = max(entry.MaxCompletionTokens, r.MaxCompletionTokens)
		if level != "" && level != "priority" {
			entry.levels[level] = struct{}{}
		}
	}

	res := make([]devinModelJSON, 0, len(order))
	for _, id := range order {
		entry := grouped[id]
		// SWE-1.6 advertises images but discards them in chat.
		if id == "swe-1-6" {
			entry.Multimodal = false
		}
		model := entry.catalogModel()
		model.DisplayName = cleanDisplayName(entry.Label)
		if entry.OneMillionContext && !strings.HasSuffix(model.DisplayName, " 1M") {
			model.DisplayName += " 1M"
		}
		if strings.HasSuffix(id, "-lightning") && !strings.HasSuffix(strings.ToLower(model.DisplayName), "lightning") {
			model.DisplayName = strings.TrimSpace(model.DisplayName + " Lightning")
		}
		if len(entry.levels) > 0 {
			levelsList := make([]string, 0, len(entry.levels))
			for l := range entry.levels {
				levelsList = append(levelsList, l)
			}
			sortLevels(levelsList)
			model.Thinking = &devinThinkingJSON{Levels: levelsList}
		}
		res = append(res, model)
	}

	return res
}

var devinDisplayNameSuffixes = []string{
	" Low Fast", " Medium Fast", " High Fast", " XHigh Fast", " Max Fast",
	" Low Thinking Fast", " Medium Thinking Fast", " High Thinking Fast",
	" XHigh Thinking Fast", " Max Thinking Fast", " No Thinking Fast",
	" Low Thinking", " Medium Thinking", " High Thinking", " XHigh Thinking",
	" Max Thinking", " No Thinking",
	" Low", " Medium", " High", " XHigh", " Max", " None", " Minimal",
	" Thinking", " Fast", " Lightning", " Ultrafast",
}

func cleanDisplayName(label string) string {
	trimmed, oneMillion := strings.CutSuffix(strings.TrimSpace(label), " 1M")
	for {
		changed := false
		for _, s := range devinDisplayNameSuffixes {
			if strings.HasSuffix(strings.ToLower(trimmed), strings.ToLower(s)) {
				trimmed = strings.TrimSpace(trimmed[:len(trimmed)-len(s)])
				changed = true
				break
			}
		}
		if !changed {
			break
		}
	}
	if oneMillion {
		return trimmed + " 1M"
	}
	return trimmed
}

func sortLevels(levels []string) {
	rank := map[string]int{
		"none":     0,
		"minimal":  1,
		"low":      2,
		"medium":   3,
		"high":     4,
		"xhigh":    5,
		"max":      6,
		"fast":     7,
		"priority": 8,
	}
	sort.Slice(levels, func(i, j int) bool {
		rI, okI := rank[levels[i]]
		if !okI {
			rI = 99
		}
		rJ, okJ := rank[levels[j]]
		if !okJ {
			rJ = 99
		}
		if rI != rJ {
			return rI < rJ
		}
		return levels[i] < levels[j]
	})
}
