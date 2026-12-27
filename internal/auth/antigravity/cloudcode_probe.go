package antigravity

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/misc"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/auth/antigravityhttp"
)

const (
	AvailableModelsPath = "/" + APIVersion + ":fetchAvailableModels"
	LoadCodeAssistPath  = "/" + APIVersion + ":loadCodeAssist"
	QuotaSummaryPath    = "/" + APIVersion + ":retrieveUserQuotaSummary"
)

// CloudCodeProbeRequest holds the identity shared by v1internal probes.
type CloudCodeProbeRequest struct {
	AccessToken  string
	UserAgent    string
	ProjectID    string
	AccountTrack string
	// AdminBaseURL must come from the administrator's Cloud Code resolver, not the request URL.
	AdminBaseURL string
}

// NewRequest builds a Cloud Code probe. An empty endpoint selects the daily
// endpoint. The project field and its validation depend on the operation.
func (probe CloudCodeProbeRequest) NewRequest(ctx context.Context, path, endpoint string) (*http.Request, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	token := strings.TrimSpace(probe.AccessToken)
	if token == "" {
		return nil, errors.New("antigravity: missing access token")
	}
	doc := ojson.NewDocString("{}")
	switch path {
	case AvailableModelsPath:
		if project := strings.TrimSpace(probe.ProjectID); project != "" && !IsLocalAntigravityProjectID(project) {
			doc.Set("project", project)
		}
	case LoadCodeAssistPath:
		doc.Set("metadata.ideType", "ANTIGRAVITY")
		doc.Set("mode", LoadCodeAssistModeFullEligibilityCheck)
		if project := NormalizeQuotaProjectID(probe.ProjectID); project != "" {
			doc.Set("cloudaicompanionProject", project)
		}
	case QuotaSummaryPath:
		project := strings.TrimSpace(probe.ProjectID)
		if project == "" {
			return nil, errors.New("antigravity: missing quota project")
		}
		doc.Set("project", project)
	default:
		return nil, errors.New("antigravity: unknown Cloud Code operation")
	}
	if endpoint == "" {
		endpoint = DailyAPIEndpoint + path
	}
	req, errReq := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(doc.Bytes()))
	if errReq != nil {
		return nil, errReq
	}
	ua := strings.TrimSpace(probe.UserAgent)
	if ua == "" {
		ua = misc.AntigravityUserAgent()
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("User-Agent", ua)
	antigravityhttp.ApplyAccountTrackForEndpoint(req, probe.AccountTrack, probe.AdminBaseURL)
	return req, nil
}
