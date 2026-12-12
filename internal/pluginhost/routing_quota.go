package pluginhost

import (
	"context"
	"fmt"
	"time"

	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// FetchRoutingQuotaSnapshot adapts any registered quota provider for routing.
// FetchQuota retains plugin selection, credential lookup, HTTP policy and fuse handling.
func (h *Host) FetchRoutingQuotaSnapshot(ctx context.Context, auth *coreauth.Auth) (*coreauth.RoutingQuotaSnapshot, error) {
	if auth == nil {
		return nil, fmt.Errorf("routing quota: missing credential")
	}
	auth.EnsureIndex()
	response, handled, err := h.FetchQuota(ctx, pluginapi.QuotaFetchRequest{
		AuthIndex: auth.Index, AuthID: auth.ID, Provider: auth.Provider,
		Metadata: auth.Metadata, Attributes: auth.Attributes, HTTPClient: h.newHTTPClient(auth, auth.Provider),
	})
	if err != nil {
		return nil, err
	}
	if !handled {
		return nil, nil
	}
	snapshot := coreauth.RoutingQuotaFromPlugin(response, time.Now())
	if len(snapshot.Windows) == 0 {
		return nil, nil
	}
	return snapshot, nil
}

var _ coreauth.RoutingQuotaProvider = (*Host)(nil)
