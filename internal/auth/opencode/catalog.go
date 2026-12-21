package opencode

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

const (
	// ZenProviderKey is the Zen provider key in the OpenCode config response.
	ZenProviderKey = "opencode"
	// GoProviderKey is the OpenCode Go provider key in the config response.
	GoProviderKey = "opencode-go"
	// ZenNamespace is the published model namespace for Zen routes.
	ZenNamespace = "opencode/"
	// GoNamespace is the published model namespace for Go routes.
	GoNamespace = "opencode-go/"
	// CatalogMaxAge is the maximum age of a discovered OpenCode catalog.
	CatalogMaxAge = 5 * time.Minute
)

var catalogFetchTimeout = 30 * time.Second

// Model describes one configured model under an OpenCode provider.
type Model struct {
	ID              string
	Name            string
	Format          translator.Format
	BaseURL         string
	Headers         map[string]string
	ContextLength   int
	MaxOutputTokens int
	InputModalities []string
	Reasoning       bool
	ThinkingLevels  []string
	ThinkingMin     int
	ThinkingMax     int
}

// Route is a resolved published model route.
type Route struct {
	ProviderKey string
	ModelID     string
	QualifiedID string
	Format      translator.Format
	BaseURL     string
	Headers     map[string]string
	Model       Model
}

// ModelInfo returns an independent registry definition for this route.
func (r Route) ModelInfo() *registry.ModelInfo {
	info := &registry.ModelInfo{
		ID:                        r.QualifiedID,
		SourceModelID:             r.QualifiedID,
		MetadataModelID:           r.QualifiedID,
		Object:                    "model",
		Created:                   1700000000,
		OwnedBy:                   ProviderID,
		Type:                      ProviderID,
		DisplayName:               r.Model.Name,
		ContextLength:             r.Model.ContextLength,
		InputTokenLimit:           r.Model.ContextLength,
		OutputTokenLimit:          r.Model.MaxOutputTokens,
		MaxCompletionTokens:       r.Model.MaxOutputTokens,
		SupportedInputModalities:  slices.Clone(r.Model.InputModalities),
		SupportedOutputModalities: []string{"TEXT"},
	}
	if strings.TrimSpace(info.DisplayName) == "" {
		info.DisplayName = r.ModelID
	}
	if len(info.SupportedInputModalities) == 0 {
		info.SupportedInputModalities = []string{"TEXT"}
	}
	if r.Model.Reasoning || len(r.Model.ThinkingLevels) > 0 || r.Model.ThinkingMax > 0 {
		thinking := &registry.ThinkingSupport{
			Levels: slices.Clone(r.Model.ThinkingLevels),
			Min:    r.Model.ThinkingMin,
			Max:    r.Model.ThinkingMax,
		}
		if len(thinking.Levels) == 0 && thinking.Max > 0 {
			thinking.Levels = []string{"low", "medium", "high"}
		}
		info.Thinking = thinking
	}
	return info
}

// Provider is one discovered OpenCode provider configuration.
type Provider struct {
	Key     string
	Package string
	BaseURL string
	Headers map[string]string
	Format  translator.Format
	Models  []Model
}

// Catalog is an immutable snapshot of OpenCode published routes.
type Catalog struct {
	fetchedAt time.Time
	static    bool
	providers []Provider
	routes    map[string]Route
	ordered   []Route
}

// UnavailableCatalog marks an account whose directory was authoritatively denied.
var UnavailableCatalog = &Catalog{}

var fallbackCatalog = buildFallbackCatalog()

// Active returns the catalog when it is still fresh.
func (c *Catalog) Active(now time.Time) *Catalog {
	if c == nil || c == UnavailableCatalog {
		return nil
	}
	if c.static {
		return c
	}
	if c.fetchedAt.IsZero() || now.Before(c.fetchedAt) || !now.Before(c.ExpiresAt()) {
		return nil
	}
	return c
}

// FetchedAt returns when the catalog was discovered.
func (c *Catalog) FetchedAt() time.Time {
	if c == nil {
		return time.Time{}
	}
	return c.fetchedAt
}

// ExpiresAt returns the hard catalog expiry.
func (c *Catalog) ExpiresAt() time.Time {
	if c == nil || c.fetchedAt.IsZero() {
		return time.Time{}
	}
	return c.fetchedAt.Add(CatalogMaxAge)
}

// SameRoutes reports whether two catalogs publish the same provider routes and settings.
func (c *Catalog) SameRoutes(other *Catalog) bool {
	if c == other {
		return true
	}
	if c == nil || other == nil || c == UnavailableCatalog || other == UnavailableCatalog {
		return false
	}
	if len(c.ordered) != len(other.ordered) || len(c.providers) != len(other.providers) {
		return false
	}
	for i := range c.providers {
		left, right := c.providers[i], other.providers[i]
		if left.Key != right.Key || left.Package != right.Package || left.BaseURL != right.BaseURL ||
			left.Format != right.Format || !sameHeaders(left.Headers, right.Headers) {
			return false
		}
	}
	for i := range c.ordered {
		if !sameRoute(c.ordered[i], other.ordered[i]) {
			return false
		}
	}
	return true
}

func sameRoute(left, right Route) bool {
	if left.ProviderKey != right.ProviderKey || left.ModelID != right.ModelID || left.QualifiedID != right.QualifiedID ||
		left.Format != right.Format || left.BaseURL != right.BaseURL || !sameHeaders(left.Headers, right.Headers) {
		return false
	}
	leftModel, rightModel := left.Model, right.Model
	return leftModel.ID == rightModel.ID &&
		leftModel.Name == rightModel.Name &&
		leftModel.Format == rightModel.Format &&
		leftModel.BaseURL == rightModel.BaseURL &&
		leftModel.ContextLength == rightModel.ContextLength &&
		leftModel.MaxOutputTokens == rightModel.MaxOutputTokens &&
		leftModel.Reasoning == rightModel.Reasoning &&
		leftModel.ThinkingMin == rightModel.ThinkingMin &&
		leftModel.ThinkingMax == rightModel.ThinkingMax &&
		slices.Equal(leftModel.InputModalities, rightModel.InputModalities) &&
		slices.Equal(leftModel.ThinkingLevels, rightModel.ThinkingLevels) &&
		sameHeaders(leftModel.Headers, rightModel.Headers)
}

func sameHeaders(left, right map[string]string) bool {
	if len(left) != len(right) {
		return false
	}
	for key, value := range left {
		if right[key] != value {
			return false
		}
	}
	return true
}

// Routes returns all published routes in deterministic order.
func (c *Catalog) Routes() []Route {
	if c == nil {
		return nil
	}
	out := make([]Route, len(c.ordered))
	for i, route := range c.ordered {
		route.Headers = cloneHeaders(route.Headers)
		out[i] = route
	}
	return out
}

// Route resolves a qualified model ID such as "opencode-go/kimi-k2.5".
func (c *Catalog) Route(qualified string) (Route, bool) {
	if c == nil {
		return Route{}, false
	}
	qualified = strings.TrimSpace(qualified)
	if qualified == "" {
		return Route{}, false
	}
	if route, ok := c.routes[qualified]; ok {
		route.Headers = cloneHeaders(route.Headers)
		return route, true
	}
	for id, route := range c.routes {
		if strings.EqualFold(id, qualified) {
			route.Headers = cloneHeaders(route.Headers)
			return route, true
		}
	}
	return Route{}, false
}

// FallbackCatalog returns the static catalog used before first discovery.
func FallbackCatalog() *Catalog {
	return fallbackCatalog
}

// SplitQualifiedModel splits a published namespace from its native model ID.
func SplitQualifiedModel(model string) (providerKey, modelID string, ok bool) {
	trimmed := strings.TrimSpace(model)
	if native, found := strings.CutPrefix(trimmed, GoNamespace); found {
		if native == "" {
			return "", "", false
		}
		return GoProviderKey, native, true
	}
	if native, found := strings.CutPrefix(trimmed, ZenNamespace); found {
		if native == "" {
			return "", "", false
		}
		return ZenProviderKey, native, true
	}
	return "", "", false
}

// FetchCatalog retrieves the OpenCode provider config with the account's bearer credential.
func FetchCatalog(ctx context.Context, client *http.Client, server, orgID, token string, fetchedAt time.Time) (*Catalog, error) {
	normalized, errServer := NormalizeServer(server)
	if errServer != nil {
		return nil, errServer
	}
	if client == nil {
		client = &http.Client{}
	}
	fetchCtx, cancel := context.WithTimeout(contextOrBackground(ctx), catalogFetchTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(fetchCtx, http.MethodGet, ServerEndpoint(normalized, "/api/v2/config"), nil)
	if err != nil {
		return nil, fmt.Errorf("opencode: create catalog request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", UserAgent)
	if strings.TrimSpace(token) != "" {
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(token))
	}
	if strings.TrimSpace(orgID) != "" {
		req.Header.Set("x-org-id", strings.TrimSpace(orgID))
	}
	body, status, headers, errDo := doJSONRequest(fetchCtx, client, req, nil)
	if errDo != nil {
		if status == http.StatusTooManyRequests && IsFreeLimitGoActiveError(status, body) {
			retryAfter, ok := ParseRetryAfter(headers, time.Now())
			if !ok || retryAfter <= 0 {
				retryAfter = CatalogMaxAge
			}
			return nil, &ThrottleError{Status: status, RetryAfter: retryAfter, Code: "FreeLimitGoActiveError"}
		}
		return nil, errDo
	}
	if fetchedAt.IsZero() {
		fetchedAt = time.Now()
	}
	return ParseCatalog(body, fetchedAt)
}

func contextOrBackground(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

// ParseCatalog decodes the provider config payload into a route catalog.
func ParseCatalog(raw []byte, fetchedAt time.Time) (*Catalog, error) {
	if len(raw) == 0 || !ojson.ValidBytes(raw) {
		return nil, fmt.Errorf("opencode: invalid catalog JSON")
	}
	root := ojson.ParseBytes(raw)
	if !root.IsObject() {
		return nil, fmt.Errorf("opencode: catalog payload must be an object")
	}
	providersNode := root.Get("providers")
	if !providersNode.Exists() || !providersNode.IsObject() {
		providersNode = root.Get("config.providers")
	}
	if !providersNode.Exists() || !providersNode.IsObject() {
		return nil, fmt.Errorf("opencode: catalog payload missing providers")
	}
	providersMap := providersNode.Map()
	var providers []Provider
	for _, key := range []string{ZenProviderKey, GoProviderKey} {
		node, found := providersMap[key]
		if !found || !node.Exists() || !node.IsObject() {
			continue
		}
		provider, errParse := parseProvider(key, node)
		if errParse != nil {
			return nil, errParse
		}
		providers = append(providers, provider)
	}
	if len(providers) == 0 {
		return nil, fmt.Errorf("opencode: catalog payload has no opencode providers")
	}
	return newCatalog(providers, fetchedAt, false), nil
}

func newCatalog(providers []Provider, fetchedAt time.Time, static bool) *Catalog {
	catalog := &Catalog{
		fetchedAt: fetchedAt,
		static:    static,
		providers: providers,
		routes:    make(map[string]Route),
	}
	for _, provider := range providers {
		namespace := providerNamespace(provider.Key)
		models := append([]Model(nil), provider.Models...)
		sort.SliceStable(models, func(i, j int) bool { return models[i].ID < models[j].ID })
		for _, model := range models {
			qualified := namespace + model.ID
			route := Route{
				ProviderKey: provider.Key,
				ModelID:     model.ID,
				QualifiedID: qualified,
				Format:      model.Format,
				BaseURL:     model.BaseURL,
				Headers:     cloneHeaders(model.Headers),
				Model:       model,
			}
			catalog.routes[qualified] = route
			catalog.ordered = append(catalog.ordered, route)
		}
	}
	return catalog
}

func providerNamespace(providerKey string) string {
	if providerKey == GoProviderKey {
		return GoNamespace
	}
	return ZenNamespace
}

func defaultBaseURL(providerKey string) string {
	if providerKey == GoProviderKey {
		return DefaultGoBaseURL
	}
	return DefaultZenBaseURL
}

func parseProvider(key string, node ojson.Result) (Provider, error) {
	provider := Provider{
		Key:     key,
		Package: firstString(node, "package", "npm", "settings.package"),
	}
	rawBase := firstString(node, "settings.baseURL", "settings.baseUrl", "settings.base_url", "baseURL", "baseUrl", "base_url")
	if strings.TrimSpace(rawBase) == "" {
		rawBase = defaultBaseURL(key)
	}
	baseURL, errBase := ValidateEndpointURL(rawBase)
	if errBase != nil {
		return Provider{}, fmt.Errorf("opencode: provider %s: %w", key, errBase)
	}
	provider.BaseURL = baseURL
	providerHeaders, errHeaders := parseHeadersNode(node.Get("headers"))
	if errHeaders != nil {
		return Provider{}, fmt.Errorf("opencode: provider %s: %w", key, errHeaders)
	}
	if settingsHeaders, err := parseHeadersNode(node.Get("settings.headers")); err != nil {
		return Provider{}, fmt.Errorf("opencode: provider %s: %w", key, err)
	} else {
		merged, errMerge := ValidateHeaders(mergeHeaders(providerHeaders, settingsHeaders))
		if errMerge != nil {
			return Provider{}, fmt.Errorf("opencode: provider %s: %w", key, errMerge)
		}
		providerHeaders = merged
	}
	provider.Headers = providerHeaders
	provider.Format = resolveFormat(node, provider.Package, "")
	if provider.Format == "" {
		provider.Format = translator.FormatOpenAI
	}
	overridesNode := node.Get("overrides")
	if !overridesNode.Exists() || !overridesNode.IsObject() {
		overridesNode = node.Get("modelOverrides")
	}
	if !overridesNode.Exists() || !overridesNode.IsObject() {
		overridesNode = node.Get("model_overrides")
	}
	overrides := map[string]ojson.Result{}
	if overridesNode.Exists() && overridesNode.IsObject() {
		overrides = overridesNode.Map()
	}

	modelsNode := node.Get("models")
	var models []Model
	switch {
	case modelsNode.Exists() && modelsNode.IsObject():
		entries := modelsNode.Map()
		keys := make([]string, 0, len(entries))
		for id := range entries {
			keys = append(keys, id)
		}
		sort.Strings(keys)
		for _, id := range keys {
			raw := entries[id]
			override, hasOverride := overrides[id]
			hasOverride = hasOverride && override.Exists() && override.IsObject()
			model, ok, errModel := parseModel(provider, id, raw, override, hasOverride)
			if errModel != nil {
				return Provider{}, fmt.Errorf("opencode: provider %s model %s: %w", key, id, errModel)
			}
			if ok {
				models = append(models, model)
			}
		}
	case modelsNode.Exists() && modelsNode.IsArray():
		items := modelsNode.Array()
		for _, raw := range items {
			id := firstString(raw, "id", "model", "name")
			override, hasOverride := overrides[id]
			hasOverride = hasOverride && override.Exists() && override.IsObject()
			model, ok, errModel := parseModel(provider, id, raw, override, hasOverride)
			if errModel != nil {
				return Provider{}, fmt.Errorf("opencode: provider %s model %s: %w", key, id, errModel)
			}
			if ok {
				models = append(models, model)
			}
		}
	}
	provider.Models = models
	return provider, nil
}

func parseModel(provider Provider, id string, raw, override ojson.Result, hasOverride bool) (Model, bool, error) {
	if hasOverride && override.Exists() && override.IsObject() {
		raw = mergeObjectResults(raw, override)
	}
	nativeID := strings.TrimSpace(id)
	if nativeID == "" {
		nativeID = firstString(raw, "id", "model")
	}
	nativeID = strings.TrimSpace(nativeID)
	if nativeID == "" {
		return Model{}, false, fmt.Errorf("missing model id")
	}
	if strings.ContainsAny(nativeID, "/\\?#\r\n\t\x00") || strings.HasPrefix(nativeID, ".") {
		return Model{}, false, fmt.Errorf("invalid model id")
	}
	modelName := firstString(raw, "name", "displayName", "display_name")
	if hasOverride {
		if overrideName := firstString(override, "name", "displayName", "display_name"); overrideName != "" {
			modelName = overrideName
		}
	}
	if modelName == "" {
		modelName = nativeID
	}
	modelPackage := provider.Package
	if rawPackage := firstString(raw, "package"); rawPackage != "" {
		modelPackage = rawPackage
	}
	modelFormat := resolveFormat(raw, modelPackage, provider.Format.String())
	if hasOverride {
		if overrideFormat := resolveFormat(override, "", ""); overrideFormat != "" && formatFromString(firstString(override, "wire_api", "wireApi", "wire", "protocol", "format", "api", "api_protocol", "apiProtocol", "type", "options.api", "options.protocol", "options.format")) != "" {
			modelFormat = overrideFormat
		}
	}
	model := Model{
		ID:      nativeID,
		Name:    modelName,
		Format:  modelFormat,
		BaseURL: provider.BaseURL,
		Headers: cloneHeaders(provider.Headers),
	}
	rawBase := firstString(raw, "baseURL", "baseUrl", "base_url", "settings.baseURL", "settings.baseUrl", "options.baseURL", "options.baseUrl")
	if strings.TrimSpace(rawBase) != "" {
		validated, errBase := ValidateEndpointURL(rawBase)
		if errBase != nil {
			return Model{}, false, errBase
		}
		model.BaseURL = validated
	}
	modelHeaders, errModelHeaders := parseHeadersNode(raw.Get("headers"))
	if errModelHeaders != nil {
		return Model{}, false, errModelHeaders
	}
	optionHeaders, errOptionHeaders := parseHeadersNode(raw.Get("options.headers"))
	if errOptionHeaders != nil {
		return Model{}, false, errOptionHeaders
	}
	mergedHeaders, errHeaders := ValidateHeaders(mergeHeaders(model.Headers, modelHeaders, optionHeaders))
	if errHeaders != nil {
		return Model{}, false, errHeaders
	}
	model.Headers = mergedHeaders
	model.ContextLength = firstInt(raw, "context_length", "contextLength", "context", "limits.context", "limit.context", "limits.input", "options.contextLength")
	model.MaxOutputTokens = firstInt(raw, "max_output_tokens", "maxOutputTokens", "output", "limits.output", "limit.output", "options.maxOutputTokens")
	if modalities, ok := parseModalities(raw); ok && len(modalities) > 0 {
		model.InputModalities = modalities
	}
	model.Reasoning = firstBool(raw, "reasoning", "capabilities.reasoning", "options.reasoning") || raw.Get("thinking").Exists()
	if levels := parseStringSlice(raw, "reasoning_levels", "reasoningLevels", "thinking.levels", "capabilities.reasoning_levels"); len(levels) > 0 {
		model.ThinkingLevels = levels
	}
	model.ThinkingMin = firstInt(raw, "thinking.min", "capabilities.thinking_min", "capabilities.min_thinking_budget")
	model.ThinkingMax = firstInt(raw, "thinking.max", "capabilities.thinking_max", "capabilities.max_thinking_budget")
	return model, true, nil
}

func mergeObjectResults(base, override ojson.Result) ojson.Result {
	if !base.Exists() || !base.IsObject() {
		return override
	}
	if !override.Exists() || !override.IsObject() {
		return base
	}
	doc := ojson.NewDocString(base.Raw)
	if errMerge := mergeObjectIntoDoc(doc, "", base, override); errMerge != nil {
		return base
	}
	return ojson.ParseBytes(doc.Bytes())
}

func mergeObjectIntoDoc(doc *ojson.Doc, prefix string, base, override ojson.Result) error {
	overrideMap := override.Map()
	keys := make([]string, 0, len(overrideMap))
	for key := range overrideMap {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		value := overrideMap[key]
		escapedKey := ojson.Escape(key)
		path := escapedKey
		if prefix != "" {
			path = prefix + "." + escapedKey
		}
		if value.IsObject() {
			if existing := base.Get(escapedKey); existing.Exists() && existing.IsObject() {
				if errMerge := mergeObjectIntoDoc(doc, path, existing, value); errMerge != nil {
					return errMerge
				}
				continue
			}
		}
		if errSet := doc.SetRaw(path, value.Raw); errSet != nil {
			return errSet
		}
	}
	return nil
}

func parseHeadersNode(node ojson.Result) (map[string]string, error) {
	if !node.Exists() || !node.IsObject() {
		return nil, nil
	}
	headers := make(map[string]string, len(node.Map()))
	for key, value := range node.Map() {
		if value.Type != ojson.String {
			return nil, fmt.Errorf("header %q must be a string", key)
		}
		headers[key] = value.String()
	}
	return ValidateHeaders(headers)
}

func mergeHeaders(groups ...map[string]string) map[string]string {
	var merged map[string]string
	for _, group := range groups {
		for key, value := range group {
			if merged == nil {
				merged = make(map[string]string)
			}
			merged[http.CanonicalHeaderKey(key)] = value
		}
	}
	return merged
}

func cloneHeaders(headers map[string]string) map[string]string {
	if len(headers) == 0 {
		return nil
	}
	out := make(map[string]string, len(headers))
	for key, value := range headers {
		out[key] = value
	}
	return out
}

func resolveFormat(node ojson.Result, packageName, fallback string) translator.Format {
	for _, key := range []string{"wire_api", "wireApi", "wire", "protocol", "format", "api", "api_protocol", "apiProtocol", "type", "options.api", "options.protocol", "options.format"} {
		if value := strings.TrimSpace(node.Get(key).String()); value != "" {
			if format := formatFromString(value); format != "" {
				return format
			}
		}
	}
	if format := formatFromPackage(packageName); format != "" {
		return format
	}
	if format := formatFromString(fallback); format != "" {
		return format
	}
	return translator.FormatOpenAI
}

func formatFromPackage(packageName string) translator.Format {
	lower := strings.ToLower(strings.TrimSpace(packageName))
	switch {
	case strings.Contains(lower, "anthropic"), strings.Contains(lower, "claude"):
		return translator.FormatClaude
	case strings.Contains(lower, "google"), strings.Contains(lower, "gemini"):
		return translator.FormatGemini
	case strings.Contains(lower, "openai-responses"), strings.Contains(lower, "openai/responses"):
		return translator.FormatOpenAIResponse
	case strings.Contains(lower, "openai"):
		return translator.FormatOpenAI
	}
	return ""
}

func formatFromString(value string) translator.Format {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "openai", "chat", "chat-completions", "chat_completions", "openai-compatible", "openai-compatibility":
		return translator.FormatOpenAI
	case "openai-response", "openai_response", "openai-responses", "responses", "responses-api", "response":
		return translator.FormatOpenAIResponse
	case "claude", "anthropic", "messages":
		return translator.FormatClaude
	case "gemini", "google", "generate-content", "generate_content":
		return translator.FormatGemini
	}
	return ""
}

func parseModalities(node ojson.Result) ([]string, bool) {
	for _, key := range []string{"input_modalities", "inputModalities", "modalities.input", "capabilities.input_modalities", "capabilities.modalities", "modalities"} {
		value := node.Get(key)
		if !value.Exists() {
			continue
		}
		var out []string
		seen := make(map[string]struct{})
		add := func(raw string) {
			trimmed := strings.ToUpper(strings.TrimSpace(raw))
			switch trimmed {
			case "TEXT", "TEXT_ONLY", "INPUT_TEXT":
				trimmed = "TEXT"
			case "IMAGE", "VISION", "INPUT_IMAGE":
				trimmed = "IMAGE"
			case "AUDIO", "INPUT_AUDIO":
				trimmed = "AUDIO"
			case "VIDEO", "INPUT_VIDEO":
				trimmed = "VIDEO"
			case "PDF", "FILE", "INPUT_FILE":
				trimmed = "PDF"
			default:
				if trimmed == "" {
					return
				}
			}
			if _, exists := seen[trimmed]; exists {
				return
			}
			seen[trimmed] = struct{}{}
			out = append(out, trimmed)
		}
		if value.IsArray() {
			for _, item := range value.Array() {
				if item.Type == ojson.String {
					add(item.String())
				}
			}
			if len(out) > 0 {
				return out, true
			}
		} else if value.IsObject() {
			for key, item := range value.Map() {
				if item.Type == ojson.True || (item.Type == ojson.String && item.String() != "") {
					add(key)
				}
			}
			if len(out) > 0 {
				return out, true
			}
		} else if value.Type == ojson.String {
			for _, part := range strings.Split(value.String(), ",") {
				add(part)
			}
			if len(out) > 0 {
				return out, true
			}
		}
	}
	return nil, false
}

func parseStringSlice(node ojson.Result, keys ...string) []string {
	for _, key := range keys {
		value := node.Get(key)
		if !value.Exists() || !value.IsArray() {
			continue
		}
		var out []string
		for _, item := range value.Array() {
			if item.Type == ojson.String {
				if trimmed := strings.TrimSpace(item.String()); trimmed != "" {
					out = append(out, trimmed)
				}
			}
		}
		if len(out) > 0 {
			return out
		}
	}
	return nil
}

func firstString(node ojson.Result, keys ...string) string {
	for _, key := range keys {
		value := node.Get(key)
		if value.Exists() && value.Type == ojson.String {
			if trimmed := strings.TrimSpace(value.String()); trimmed != "" {
				return trimmed
			}
		}
	}
	return ""
}

func firstBool(node ojson.Result, keys ...string) bool {
	for _, key := range keys {
		value := node.Get(key)
		if !value.Exists() {
			continue
		}
		switch value.Type {
		case ojson.True:
			return true
		case ojson.String:
			switch strings.ToLower(strings.TrimSpace(value.String())) {
			case "true", "enabled", "yes", "1":
				return true
			}
		}
	}
	return false
}

func firstInt(node ojson.Result, keys ...string) int {
	for _, key := range keys {
		value := node.Get(key)
		if !value.Exists() {
			continue
		}
		switch value.Type {
		case ojson.Number:
			return int(value.Int())
		case ojson.String:
			var parsed int
			if _, err := fmt.Sscanf(strings.TrimSpace(value.String()), "%d", &parsed); err == nil && parsed > 0 {
				return parsed
			}
		}
	}
	return 0
}

func buildFallbackCatalog() *Catalog {
	zen := Provider{
		Key:     ZenProviderKey,
		Package: "@ai-sdk/openai-compatible",
		BaseURL: DefaultZenBaseURL,
		Format:  translator.FormatOpenAI,
		Models: []Model{
			{ID: "claude-sonnet-4-5", Name: "Claude Sonnet 4.5", Format: translator.FormatClaude, BaseURL: DefaultZenBaseURL, ContextLength: 200000, MaxOutputTokens: 64000, InputModalities: []string{"TEXT", "IMAGE"}, Reasoning: true},
			{ID: "gemini-3-pro", Name: "Gemini 3 Pro", Format: translator.FormatGemini, BaseURL: DefaultZenBaseURL, ContextLength: 1000000, MaxOutputTokens: 65536, InputModalities: []string{"TEXT", "IMAGE"}, Reasoning: true},
			{ID: "gpt-5-codex", Name: "GPT-5 Codex", Format: translator.FormatOpenAIResponse, BaseURL: DefaultZenBaseURL, ContextLength: 400000, MaxOutputTokens: 128000, InputModalities: []string{"TEXT", "IMAGE"}, Reasoning: true},
			{ID: "kimi-k2.5", Name: "Kimi K2.5", Format: translator.FormatOpenAI, BaseURL: DefaultZenBaseURL, ContextLength: 262144, MaxOutputTokens: 65536, InputModalities: []string{"TEXT"}, Reasoning: true},
			{ID: "minimax-m2.1", Name: "MiniMax M2.1", Format: translator.FormatOpenAI, BaseURL: DefaultZenBaseURL, ContextLength: 204800, MaxOutputTokens: 65536, InputModalities: []string{"TEXT"}},
			{ID: "qwen3-coder", Name: "Qwen3 Coder", Format: translator.FormatOpenAI, BaseURL: DefaultZenBaseURL, ContextLength: 262144, MaxOutputTokens: 65536, InputModalities: []string{"TEXT"}},
		},
	}
	goProvider := Provider{
		Key:     GoProviderKey,
		Package: "@ai-sdk/openai-compatible",
		BaseURL: DefaultGoBaseURL,
		Format:  translator.FormatOpenAI,
		Models: []Model{
			{ID: "glm-5", Name: "GLM-5", Format: translator.FormatOpenAI, BaseURL: DefaultGoBaseURL, ContextLength: 200000, MaxOutputTokens: 65536, InputModalities: []string{"TEXT"}},
			{ID: "kimi-k2.5", Name: "Kimi K2.5", Format: translator.FormatOpenAI, BaseURL: DefaultGoBaseURL, ContextLength: 262144, MaxOutputTokens: 65536, InputModalities: []string{"TEXT"}, Reasoning: true},
			{ID: "minimax-m3.1-flash", Name: "MiniMax M3.1 Flash", Format: translator.FormatOpenAI, BaseURL: DefaultGoBaseURL, ContextLength: 204800, MaxOutputTokens: 32768, InputModalities: []string{"TEXT"}},
			{ID: "qwen3.5-plus", Name: "Qwen3.5 Plus", Format: translator.FormatOpenAI, BaseURL: DefaultGoBaseURL, ContextLength: 262144, MaxOutputTokens: 65536, InputModalities: []string{"TEXT"}},
		},
	}
	return newCatalog([]Provider{zen, goProvider}, time.Time{}, true)
}
