package claude

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/MoeForge/moego/json"
	log "github.com/sirupsen/logrus"
)

const (
	claudeAPIBaseURL = "https://api.anthropic.com"
	// claudeModelListSurface names the model picker that Claude Code renders.
	claudeModelListSurface = "cc"
	claudeModelListRoute   = "/model_selector/" + claudeModelListSurface
)

// CodeModel is one row of the model list Claude Code shows for a login.
type CodeModel struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
	// Disabled marks a row the login can see but not select.
	Disabled bool `json:"disabled"`
	// MinClaudeCodeVersion is the oldest Claude Code release allowed to use the model.
	MinClaudeCodeVersion string `json:"min_claude_code_version"`
	// OfferedOn names the inference providers serving the model. Empty means all.
	OfferedOn []string `json:"offered_on"`
	Runtime   struct {
		MaxInputTokens  int      `json:"max_input_tokens"`
		MaxOutputTokens int      `json:"max_output_tokens"`
		EffortLevels    []string `json:"effort_levels"`
		Capabilities    []string `json:"capabilities"`
	} `json:"runtime"`
}

// CodeModelList is the model list of one login with the ETag that revalidates it.
type CodeModelList struct {
	ETag   string
	Models []CodeModel
}

// CodeModelListStatusError is an HTTP status that carries no model list.
type CodeModelListStatusError int

func (e CodeModelListStatusError) Error() string {
	return fmt.Sprintf("request Claude Code model list: unexpected HTTP status %d", int(e))
}

// FetchCodeModels requests the model list Claude Code shows for a login, with the
// request and TLS profile Claude Code 2.1.358 uses on a direct connection. It asks
// by organization when that is known, and by the token alone otherwise. previous is
// revalidated and returned if it is unchanged.
func (o *ClaudeAuth) FetchCodeModels(ctx context.Context, accessToken, organizationUUID, userAgent string, previous *CodeModelList) (*CodeModelList, error) {
	req, errRequest := newCodeModelListRequest(ctx, accessToken, organizationUUID, userAgent)
	if errRequest != nil {
		return nil, fmt.Errorf("create Claude Code model list request: %w", errRequest)
	}
	if previous != nil && previous.ETag != "" {
		req.Header.Set("If-None-Match", previous.ETag)
	}
	// Like the native client, keep the connection open for the response only.
	defer o.httpClient.CloseIdleConnections()
	resp, errDo := o.httpClient.Do(req)
	if errDo != nil {
		return nil, fmt.Errorf("request Claude Code model list: %w", errDo)
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.Errorf("failed to close Claude Code model list response body: %v", errClose)
		}
	}()
	if resp.StatusCode == http.StatusNotModified && previous != nil {
		return previous, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, CodeModelListStatusError(resp.StatusCode)
	}
	body, errRead := readClaudeOAuthResponseBody(resp)
	if errRead != nil {
		return nil, fmt.Errorf("read Claude Code model list: %w", errRead)
	}
	models, errParse := parseCodeModelList(body)
	if errParse != nil {
		return nil, fmt.Errorf("parse Claude Code model list: %w", errParse)
	}
	return &CodeModelList{ETag: resp.Header.Get("ETag"), Models: models}, nil
}

func newCodeModelListRequest(ctx context.Context, accessToken, organizationUUID, userAgent string) (*http.Request, error) {
	path := "/api"
	if organizationUUID != "" {
		path += "/organizations/" + url.PathEscape(organizationUUID)
	}
	ctx = context.WithValue(ctx, claudeAPIRequestContextKey{}, true)
	req, errRequest := http.NewRequestWithContext(ctx, http.MethodGet, claudeAPIBaseURL+path+claudeModelListRoute, nil)
	if errRequest != nil {
		return nil, errRequest
	}
	platform := "claude_code_cli"
	if strings.Contains(userAgent, "sdk-cli") {
		platform = "claude_code_sdk"
	}
	req.Header.Set("Accept", "application/json, text/plain, */*")
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Anthropic-Client-Platform", platform)
	req.Header.Set("Accept-Encoding", "gzip, compress, deflate, br")
	req.Header.Set("Connection", "keep-alive")
	if organizationUUID != "" {
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Anthropic-Version", "2023-06-01")
		req.Header.Set("X-Organization-Uuid", organizationUUID)
	} else {
		req.Header.Set("Anthropic-Beta", "oauth-2025-04-20")
	}
	return req, nil
}

func parseCodeModelList(body []byte) ([]CodeModel, error) {
	var payload struct {
		Surfaces []struct {
			ID     string            `json:"id"`
			Models []json.RawMessage `json:"models"`
		} `json:"model_selector_config"`
	}
	if errUnmarshal := json.Unmarshal(body, &payload); errUnmarshal != nil {
		return nil, errUnmarshal
	}
	for _, surface := range payload.Surfaces {
		if surface.ID != claudeModelListSurface {
			continue
		}
		models := make([]CodeModel, 0, len(surface.Models))
		for _, raw := range surface.Models {
			// Like Claude Code, drop a row that cannot be read and keep the others.
			var model CodeModel
			if errRow := json.Unmarshal(raw, &model); errRow != nil || model.ID == "" {
				log.Debugf("ignoring unreadable Claude Code model row: %v", errRow)
				continue
			}
			models = append(models, model)
		}
		return models, nil
	}
	return nil, errors.New("response has no Claude Code surface")
}
