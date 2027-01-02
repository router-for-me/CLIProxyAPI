package tui

import (
	"bytes"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	log "github.com/sirupsen/logrus"
)

// Client talks to the v8 management API.
type Client struct {
	baseURL   string
	secretKey string
	http      *http.Client
}

// NewClient creates a new management API client targeting localhost on the given port.
func NewClient(port int, secretKey string) *Client {
	return NewClientWithBaseURL(fmt.Sprintf("http://127.0.0.1:%d", port), secretKey)
}

// NewClientWithBaseURL creates a new management API client targeting the specified base URL.
func NewClientWithBaseURL(baseURL string, secretKey string) *Client {
	baseURL = strings.TrimSpace(baseURL)
	if baseURL == "" {
		baseURL = "http://127.0.0.1:8317"
	} else {
		lower := strings.ToLower(baseURL)
		if !strings.HasPrefix(lower, "http://") && !strings.HasPrefix(lower, "https://") {
			baseURL = "http://" + baseURL
		}
		baseURL = strings.TrimRight(baseURL, "/")
	}
	return &Client{
		baseURL:   baseURL,
		secretKey: strings.TrimSpace(secretKey),
		http: &http.Client{
			Timeout: 10 * time.Second,
		},
	}
}

// BaseURL returns the client's configured management API base URL.
func (c *Client) BaseURL() string {
	return c.baseURL
}

// SetSecretKey updates management API bearer token used by this client.
func (c *Client) SetSecretKey(secretKey string) {
	c.secretKey = strings.TrimSpace(secretKey)
}

func (c *Client) doRequest(method, path string, body io.Reader, headers http.Header) ([]byte, int, http.Header, error) {
	req, err := http.NewRequest(method, c.baseURL+"/v8/management"+path, body)
	if err != nil {
		return nil, 0, nil, err
	}
	if c.secretKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.secretKey)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, vs := range headers {
		// Set so a caller-supplied Content-Type replaces the JSON default.
		req.Header.Del(k)
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, 0, nil, err
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.Debugf("failed to close management response: %v", errClose)
		}
	}()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, resp.StatusCode, resp.Header, err
	}
	if resp.StatusCode >= 400 {
		return data, resp.StatusCode, resp.Header, fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(data)))
	}
	return data, resp.StatusCode, resp.Header, nil
}

func (c *Client) getJSON(path string) (map[string]any, error) {
	data, _, _, err := c.doRequest(http.MethodGet, path, nil, nil)
	if err != nil {
		return nil, err
	}
	var result map[string]any
	if errDecode := json.Unmarshal(data, &result); errDecode != nil {
		return nil, errDecode
	}
	return result, nil
}

func (c *Client) writeJSON(method, path string, value any, headers http.Header) error {
	body, err := json.Marshal(value)
	if err != nil {
		return err
	}
	_, _, _, err = c.doRequest(method, path, bytes.NewReader(body), headers)
	return err
}

// ----- Config layout mapping -----

// flatToV8ConfigPath maps a flat config field name used by the TUI to its
// path inside the v8 configuration tree. Fields not present here keep their
// own (already nested) path, so e.g. "quota-exceeded/switch-project" and
// "routing/strategy" resolve to the same v8 location.
var flatToV8ConfigPath = map[string]string{
	"debug":                               "observability/logs/debug",
	"logging-to-file":                     "observability/logs/logging-to-file",
	"logs-max-total-size-mb":              "observability/logs/logs-max-total-size-mb",
	"error-logs-max-files":                "observability/logs/error-logs-max-files",
	"request-log":                         "observability/logs/request-log",
	"usage-statistics-enabled":            "observability/usage/usage-statistics-enabled",
	"proxy-url":                           "requests/proxy-url",
	"request-retry":                       "routing/retry/request-retry",
	"max-retry-interval":                  "routing/retry/max-retry-interval",
	"max-retry-credentials":               "routing/retry/max-retry-credentials",
	"force-model-prefix":                  "routing/force-model-prefix",
	"ws-auth":                             "oauth/providers/aistudio/ws-auth",
	"routing/strategy":                    "routing/strategy",
	"quota-exceeded/switch-project":       "quota-exceeded/switch-project",
	"quota-exceeded/switch-preview-model": "quota-exceeded/switch-preview-model",
}

// v8ConfigPath resolves a TUI field path to its v8 config path.
func v8ConfigPath(flat string) string {
	if p, ok := flatToV8ConfigPath[flat]; ok {
		return p
	}
	return flat
}

// Only a structured "not_found" response identifies an unset config field.
// A missing management route or an error from a reverse proxy must surface.
func (c *Client) configNode(method, path string) (any, error) {
	data, code, _, err := c.doRequest(method, "/config/"+path, nil, nil)
	if code == http.StatusNotFound && ojson.GetBytes(data, "error").String() == "not_found" {
		return nil, nil
	}
	if err != nil || method == http.MethodDelete {
		return nil, err
	}
	var value any
	if errDecode := json.Unmarshal(data, &value); errDecode != nil {
		return nil, errDecode
	}
	return value, nil
}

// flattenV8Config converts the v8 tree-shaped configuration document into the
// flat key set the TUI tabs read. Fields the TUI displays are projected to
// their v8 location with server-aligned defaults; provider groups are kept
// under api-keys-providers for reference. Fields with no flat equivalent are
// not surfaced on the flat view.
func flattenV8Config(v8 map[string]any) map[string]any {
	flat := make(map[string]any, len(v8)+16)
	get := func(path ...string) any {
		cur := any(v8)
		for _, p := range path {
			m, ok := cur.(map[string]any)
			if !ok {
				return nil
			}
			cur = m[p]
		}
		return cur
	}
	// setDef records the v8 value, or the supplied default when the field is
	// absent from the persisted document. Defaults mirror internal/config
	// runtime defaults so the TUI shows the effective value, not a zero value.
	setDef := func(key string, v any, def any) {
		if v == nil {
			flat[key] = def
			return
		}
		flat[key] = v
	}

	// Numeric defaults use float64 because the TUI reads them via getFloat,
	// which accepts only float64/json.Number.
	setDef("port", get("server", "port"), float64(0))
	setDef("host", get("server", "host"), "")
	setDef("debug", get("observability", "logs", "debug"), false)
	setDef("proxy-url", get("requests", "proxy-url"), "")
	setDef("request-retry", get("routing", "retry", "request-retry"), float64(0))
	setDef("max-retry-interval", get("routing", "retry", "max-retry-interval"), float64(0))
	setDef("force-model-prefix", get("routing", "force-model-prefix"), false)
	setDef("logging-to-file", get("observability", "logs", "logging-to-file"), false)
	setDef("logs-max-total-size-mb", get("observability", "logs", "logs-max-total-size-mb"), float64(0))
	setDef("error-logs-max-files", get("observability", "logs", "error-logs-max-files"), float64(10))
	setDef("usage-statistics-enabled", get("observability", "usage", "usage-statistics-enabled"), false)
	setDef("request-log", get("observability", "logs", "request-log"), false)
	if v := get("quota-exceeded"); v != nil {
		flat["quota-exceeded"] = v
	}
	if v := get("routing"); v != nil {
		flat["routing"] = v
	}
	setDef("ws-auth", get("oauth", "providers", "aistudio", "ws-auth"), true)
	if v := get("access", "api-keys"); v != nil {
		flat["api-keys"] = v
	}
	if v := get("api-keys"); v != nil {
		flat["api-keys-providers"] = v
	}
	return flat
}

// ErrManagementUnsupported indicates that the target lacks the v8 management API.
var ErrManagementUnsupported = fmt.Errorf("v8 management API not supported by target server")

// configSnapshot reads the config and its ETag from the same response, even
// when a field such as access.api-keys has not been created yet.
func (c *Client) configSnapshot() (map[string]any, string, int, error) {
	data, code, hdr, err := c.doRequest(http.MethodGet, "/config", nil, nil)
	switch code {
	case http.StatusNotFound, http.StatusMethodNotAllowed, http.StatusNotImplemented:
		return nil, "", code, ErrManagementUnsupported
	}
	if err != nil {
		return nil, "", code, err
	}
	var cfg map[string]any
	if errDecode := json.Unmarshal(data, &cfg); errDecode != nil {
		return nil, "", code, errDecode
	}
	return cfg, hdr.Get("ETag"), code, nil
}

// CheckManagementSupport lets an unauthenticated client proceed to the password prompt.
func (c *Client) CheckManagementSupport() error {
	_, _, code, err := c.configSnapshot()
	if code == http.StatusUnauthorized || code == http.StatusForbidden {
		return nil
	}
	return err
}

// GetConfig projects the v8 config tree onto the fields displayed by the TUI.
func (c *Client) GetConfig() (map[string]any, error) {
	cfg, _, _, err := c.configSnapshot()
	if err != nil {
		return nil, err
	}
	return flattenV8Config(cfg), nil
}

// GetConfigYAML fetches the configuration in the v8 YAML layout.
func (c *Client) GetConfigYAML() (string, error) {
	data, _, _, err := c.doRequest(http.MethodGet, "/config.yaml", nil, nil)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// PutConfigYAML uploads new config.yaml content.
func (c *Client) PutConfigYAML(yamlContent string) error {
	_, _, _, err := c.doRequest(http.MethodPut, "/config.yaml", strings.NewReader(yamlContent), http.Header{"Content-Type": {"application/yaml"}})
	return err
}

// ----- Credentials (auth files) -----

// GetAuthFiles lists auth credential files.
func (c *Client) GetAuthFiles() ([]map[string]any, error) {
	wrapper, err := c.getJSON("/credentials")
	if err != nil {
		return nil, err
	}
	return extractList(wrapper, "files")
}

// DeleteAuthFile deletes a single auth file by name.
func (c *Client) DeleteAuthFile(name string) error {
	_, _, _, err := c.doRequest(http.MethodDelete, "/credentials?name="+url.QueryEscape(name), nil, nil)
	return err
}

// ToggleAuthFile enables or disables an auth file.
func (c *Client) ToggleAuthFile(name string, disabled bool) error {
	return c.writeJSON(http.MethodPatch, "/credentials/status", map[string]any{"name": name, "disabled": disabled}, nil)
}

// PatchAuthFileFields updates editable fields on an auth file.
func (c *Client) PatchAuthFileFields(name string, fields map[string]any) error {
	body := make(map[string]any, len(fields)+1)
	maps.Copy(body, fields)
	body["name"] = name
	return c.writeJSON(http.MethodPatch, "/credentials/fields", body, nil)
}

// RefreshAuthFile triggers a forced refresh of a single auth credential.
func (c *Client) RefreshAuthFile(name string) error {
	return c.writeJSON(http.MethodPost, "/credentials/refresh", map[string]string{"name": name}, nil)
}

// RefreshAllAuthFiles triggers a forced refresh of all auth credentials.
func (c *Client) RefreshAllAuthFiles() error {
	return c.writeJSON(http.MethodPost, "/credentials/refresh", map[string]bool{"all": true}, nil)
}

// ----- Logs -----

// GetLogs fetches log lines from the server.
func (c *Client) GetLogs(after int64, limit int) ([]string, int64, error) {
	query := url.Values{}
	if limit > 0 {
		query.Set("limit", strconv.Itoa(limit))
	}
	if after > 0 {
		query.Set("after", strconv.FormatInt(after, 10))
	}

	path := "/observability/logs"
	if encoded := query.Encode(); encoded != "" {
		path += "?" + encoded
	}
	wrapper, err := c.getJSON(path)
	if err != nil {
		return nil, after, err
	}

	lines := []string{}
	if rawLines, ok := wrapper["lines"]; ok && rawLines != nil {
		rawJSON, errMarshal := json.Marshal(rawLines)
		if errMarshal != nil {
			return nil, after, errMarshal
		}
		if errUnmarshal := json.Unmarshal(rawJSON, &lines); errUnmarshal != nil {
			return nil, after, errUnmarshal
		}
	}

	latest := after
	if rawLatest, ok := wrapper["latest-timestamp"]; ok {
		switch value := rawLatest.(type) {
		case float64:
			latest = int64(value)
		case json.Number:
			if parsed, errParse := value.Int64(); errParse == nil {
				latest = parsed
			}
		case int64:
			latest = value
		case int:
			latest = int64(value)
		}
	}
	if latest < after {
		latest = after
	}

	return lines, latest, nil
}

// ----- Client API keys (access.api-keys) -----

// GetAPIKeys fetches the list of client API keys.
func (c *Client) GetAPIKeys() ([]string, error) {
	value, err := c.configNode(http.MethodGet, "access/api-keys")
	if err != nil {
		return nil, err
	}
	return stringSlice(value)
}

// mutateAPIKeys writes the entire key list only if the read snapshot is still current.
func (c *Client) mutateAPIKeys(mutator func(keys []string) ([]string, error)) error {
	cfg, etag, _, err := c.configSnapshot()
	if err != nil {
		return err
	}
	if etag == "" {
		return fmt.Errorf("cannot modify api-keys: server returned no config version (ETag)")
	}
	access, _ := cfg["access"].(map[string]any)
	keys, err := stringSlice(access["api-keys"])
	if err != nil {
		return err
	}
	next, errMut := mutator(keys)
	if errMut != nil {
		return errMut
	}
	return c.writeJSON(http.MethodPut, "/config/access/api-keys", next, http.Header{"If-Match": {etag}})
}

// AddAPIKey appends a client API key.
func (c *Client) AddAPIKey(key string) error {
	return c.mutateAPIKeys(func(keys []string) ([]string, error) {
		return append(keys, key), nil
	})
}

// EditAPIKey replaces an API key at the given index. expected is the key value
// the caller displayed when the user chose this index; if the server list no
// longer has that value at this position the write is refused instead of
// silently editing a shifted entry.
func (c *Client) EditAPIKey(index int, newValue string, expected ...string) error {
	return c.mutateAPIKeys(func(keys []string) ([]string, error) {
		if index < 0 || index >= len(keys) {
			return nil, fmt.Errorf("index %d out of range", index)
		}
		if len(expected) > 0 && keys[index] != expected[0] {
			return nil, fmt.Errorf("api-keys changed since selection (entry at index %d no longer matches); please refresh", index)
		}
		keys[index] = newValue
		return keys, nil
	})
}

// DeleteAPIKey deletes an API key by index. expected optionally binds the key
// value shown to the user, so a concurrent reorder/delete is refused rather
// than removing the wrong entry.
func (c *Client) DeleteAPIKey(index int, expected ...string) error {
	return c.mutateAPIKeys(func(keys []string) ([]string, error) {
		if index < 0 || index >= len(keys) {
			return nil, fmt.Errorf("index %d out of range", index)
		}
		if len(expected) > 0 && keys[index] != expected[0] {
			return nil, fmt.Errorf("api-keys changed since selection (entry at index %d no longer matches); please refresh", index)
		}
		return append(keys[:index], keys[index+1:]...), nil
	})
}

func stringSlice(v any) ([]string, error) {
	if v == nil {
		return nil, nil
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var out []string
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// ----- Provider upstream key lists (read-only display) -----

// GetGeminiKeys fetches Gemini API keys.
func (c *Client) GetGeminiKeys() ([]map[string]any, error) {
	return c.getProviderKeyList("gemini")
}

// GetInteractionsKeys fetches native Interactions API keys.
func (c *Client) GetInteractionsKeys() ([]map[string]any, error) {
	return c.getProviderKeyList("interactions")
}

// GetClaudeKeys fetches Claude API keys.
func (c *Client) GetClaudeKeys() ([]map[string]any, error) {
	return c.getProviderKeyList("claude")
}

// GetCodexKeys fetches Codex API keys.
func (c *Client) GetCodexKeys() ([]map[string]any, error) {
	return c.getProviderKeyList("codex")
}

// GetXAIKeys fetches xAI API keys.
func (c *Client) GetXAIKeys() ([]map[string]any, error) {
	return c.getProviderKeyList("xai")
}

// GetVertexKeys fetches Vertex API keys.
func (c *Client) GetVertexKeys() ([]map[string]any, error) {
	return c.getProviderKeyList("vertex")
}

// GetOpenAICompat fetches OpenAI compatibility entries.
func (c *Client) GetOpenAICompat() ([]map[string]any, error) {
	return c.getProviderKeyList("openai-compatibility")
}

func (c *Client) getProviderKeyList(provider string) ([]map[string]any, error) {
	value, err := c.configNode(http.MethodGet, "api-keys/"+provider)
	if err != nil {
		return nil, err
	}
	return flattenProviderKeyList(provider, value), nil
}

// flattenProviderKeyList expands grouped keys for display, inheriting each
// group's defaults. The TUI displays OpenAI-compatible upstreams as groups.
func flattenProviderKeyList(provider string, value any) []map[string]any {
	groups, ok := value.([]any)
	if !ok || len(groups) == 0 {
		return nil
	}
	if provider == "openai-compatibility" {
		out := make([]map[string]any, 0, len(groups))
		for _, g := range groups {
			if group, ok := g.(map[string]any); ok {
				out = append(out, group)
			}
		}
		return out
	}
	out := make([]map[string]any, 0, len(groups))
	for _, g := range groups {
		group, ok := g.(map[string]any)
		if !ok {
			continue
		}
		groupPrefix := group["prefix"]
		groupBase := group["base-url"]
		groupProxy := group["proxy-url"]
		keys, hasKeys := group["keys"].([]any)
		if hasKeys && len(keys) == 0 {
			// A group with an explicit empty keys list yields no credentials.
			continue
		}
		if len(keys) == 0 {
			// Legacy flat entry without a keys array: only counts when it
			// carries a real api-key, not just a group name.
			if apiKey, ok := group["api-key"].(string); ok && apiKey != "" {
				out = append(out, map[string]any{"api-key": apiKey})
			}
			continue
		}
		for _, k := range keys {
			keyMap, ok := k.(map[string]any)
			if !ok {
				continue
			}
			entry := make(map[string]any, len(keyMap)+3)
			for k2, v2 := range keyMap {
				entry[k2] = v2
			}
			// v8 treats an explicit per-key null the same as an absent field:
			// both inherit the group value.
			inherit := func(field string, groupVal any) {
				if v, exists := entry[field]; !exists || v == nil {
					if groupVal != nil {
						entry[field] = groupVal
					}
				}
			}
			inherit("prefix", groupPrefix)
			inherit("base-url", groupBase)
			inherit("proxy-url", groupProxy)
			out = append(out, entry)
		}
	}
	return out
}

// extractList pulls an array of maps from a wrapper object by key.
func extractList(wrapper map[string]any, key string) ([]map[string]any, error) {
	arr, ok := wrapper[key]
	if !ok || arr == nil {
		return nil, nil
	}
	raw, err := json.Marshal(arr)
	if err != nil {
		return nil, err
	}
	var result []map[string]any
	if err := json.Unmarshal(raw, &result); err != nil {
		return nil, err
	}
	return result, nil
}

// GetDebug fetches the current debug setting.
func (c *Client) GetDebug() (bool, error) {
	value, err := c.configNode(http.MethodGet, "observability/logs/debug")
	debug, _ := value.(bool)
	return debug, err
}

// ----- OAuth session -----

// StartOAuthFlow begins login for a provider by its v8 identifier.
func (c *Client) StartOAuthFlow(provider string) (map[string]any, error) {
	query := url.Values{"provider": {provider}, "is_webui": {"true"}}
	return c.getJSON("/oauth/auth-url?" + query.Encode())
}

// antigravityEnterpriseAuthMode is the auth_mode of a Google enterprise AI
// subscription, as the login endpoint expects it.
const antigravityEnterpriseAuthMode = "business_licensed_enterprise"

// StartAntigravityEnterpriseOAuthFlow begins an Antigravity login for a Google
// enterprise subscription licensed on projectID. The options travel in the
// POST body so the project stays out of the URL.
//
// A server that predates enterprise login accepts the request and ignores the
// options, which would sign in a consumer account. The server must echo the
// enterprise auth_mode; without that acknowledgment the session it started is
// cancelled and the login is refused.
func (c *Client) StartAntigravityEnterpriseOAuthFlow(projectID string) (map[string]any, error) {
	body, errMarshal := json.Marshal(map[string]any{
		"provider":   "antigravity",
		"is_webui":   true,
		"auth_mode":  antigravityEnterpriseAuthMode,
		"project_id": strings.TrimSpace(projectID),
	})
	if errMarshal != nil {
		return nil, errMarshal
	}
	data, code, _, errRequest := c.doRequest(http.MethodPost, "/oauth/auth-url", bytes.NewReader(body), nil)
	if code == http.StatusNotFound || code == http.StatusMethodNotAllowed {
		return nil, fmt.Errorf("the server does not support enterprise login (HTTP %d)", code)
	}
	if errRequest != nil {
		return nil, errRequest
	}
	var result map[string]any
	if errDecode := json.Unmarshal(data, &result); errDecode != nil {
		return nil, errDecode
	}
	if !strings.EqualFold(strings.TrimSpace(getString(result, "auth_mode")), antigravityEnterpriseAuthMode) {
		// Best effort: the refusal stands whether or not the cancel succeeds.
		_ = c.CancelAuthSession(getString(result, "state"))
		return nil, fmt.Errorf("the server does not support enterprise login: it did not acknowledge the enterprise mode and would sign in a consumer account")
	}
	return result, nil
}

// SubmitOAuthCallback posts a callback URL to the management server.
func (c *Client) SubmitOAuthCallback(providerKey, redirectURL, state string) error {
	return c.writeJSON(http.MethodPost, "/oauth/callback", map[string]string{
		"provider":     providerKey,
		"redirect_url": redirectURL,
		"state":        state,
	}, nil)
}

// GetAuthStatus polls the OAuth session status.
func (c *Client) GetAuthStatus(state string) (string, string, error) {
	wrapper, err := c.getJSON("/oauth/status?state=" + url.QueryEscape(state))
	if err != nil {
		return "", "", err
	}
	return getString(wrapper, "status"), getString(wrapper, "error"), nil
}

// CancelAuthSession cancels a pending OAuth session on the management server.
func (c *Client) CancelAuthSession(state string) error {
	state = strings.TrimSpace(state)
	if state == "" {
		return nil
	}
	_, _, _, err := c.doRequest(http.MethodDelete, "/oauth/session?state="+url.QueryEscape(state), nil, nil)
	return err
}

// ----- Config field update methods -----

func (c *Client) putConfigField(flatPath string, value any) error {
	return c.writeJSON(http.MethodPut, "/config/"+v8ConfigPath(flatPath), value, nil)
}

// PutBoolField updates a boolean config field.
func (c *Client) PutBoolField(path string, value bool) error {
	return c.putConfigField(path, value)
}

// PutIntField updates an integer config field.
func (c *Client) PutIntField(path string, value int) error {
	return c.putConfigField(path, value)
}

// PutStringField updates a string config field.
func (c *Client) PutStringField(path string, value string) error {
	return c.putConfigField(path, value)
}

// DeleteField removes a config field if present.
func (c *Client) DeleteField(path string) error {
	_, err := c.configNode(http.MethodDelete, v8ConfigPath(path))
	return err
}
