// Package copilot exposes Copilot authentication and model discovery to SDK consumers.
package copilot

import (
	"context"
	"net/http"
	"time"

	"github.com/MoeForge/moego/json"
	internalcopilot "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/copilot"
)

// Provider identifies GitHub Copilot credentials.
const Provider = internalcopilot.Provider

// ModelPrefix qualifies a Copilot model ID for public routing.
const ModelPrefix = internalcopilot.ModelPrefix

// CatalogMaxAge is the maximum lifetime of account discovery data.
const CatalogMaxAge = internalcopilot.CatalogMaxAge

// FusionModels lists the public model IDs, upstream tiers and display names.
var FusionModels = internalcopilot.FusionModels

// ModelTier returns the upstream Fusion tier for a canonical public model ID.
func ModelTier(model string) string {
	return internalcopilot.ModelTier(model)
}

// IsCredentialStatus reports whether a phase's status affects account availability.
func IsCredentialStatus(status int) bool {
	return internalcopilot.IsCredentialStatus(status)
}

// DeviceCode contains the data required to complete a device authorization.
type DeviceCode = internalcopilot.DeviceCode

// Token contains a short-lived Copilot credential and its API endpoint.
type Token = internalcopilot.Token

// HTTPError reports the status returned by an upstream request.
type HTTPError = internalcopilot.HTTPError

// Model preserves the execution and visibility fields from a directory entry.
type Model = internalcopilot.Model

// Catalog is an immutable account directory and its discovered entitlements.
type Catalog = internalcopilot.Catalog

// CatalogSnapshot is the Copilot execution data in a Home dispatch.
type CatalogSnapshot = internalcopilot.CatalogSnapshot

// FusionSnapshot records effective Fusion entitlements for the account.
type FusionSnapshot = internalcopilot.FusionSnapshot

// AutoMetadata contains the upstream account's Fusion availability.
type AutoMetadata = internalcopilot.AutoMetadata

// TrustedAPI reports whether the endpoint can receive a Copilot credential.
func TrustedAPI(base string) bool {
	return internalcopilot.TrustedAPI(base)
}

// StartDeviceFlow starts GitHub device authorization.
func StartDeviceFlow(ctx context.Context, client *http.Client) (DeviceCode, error) {
	return internalcopilot.StartDeviceFlow(ctx, client)
}

// Exchange obtains a short-lived Copilot token from a GitHub credential.
func Exchange(ctx context.Context, client *http.Client, githubToken string) (Token, error) {
	return internalcopilot.Exchange(ctx, client, githubToken)
}

// FetchModels reads the model catalog for the selected Copilot account.
func FetchModels(ctx context.Context, client *http.Client, base, token string) (json.RawMessage, error) {
	return internalcopilot.FetchModels(ctx, client, base, token)
}

// ParseCatalog decodes the ordered account model directory returned by FetchModels.
func ParseCatalog(raw []byte, fetchedAt time.Time) (*Catalog, error) {
	return internalcopilot.ParseCatalog(raw, fetchedAt)
}

// FetchAutoMetadata reads Fusion entitlements and, when available, the account plan.
func FetchAutoMetadata(ctx context.Context, client *http.Client, base, token, githubToken string) (AutoMetadata, error) {
	return internalcopilot.FetchAutoMetadata(ctx, client, base, token, githubToken)
}
