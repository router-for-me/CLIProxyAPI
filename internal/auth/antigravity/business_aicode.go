package antigravity

import (
	"net/url"
	"strings"

	"github.com/MoeForge/moego/regexp"
)

const (
	// BusinessAICodeScope is the OAuth scope Business AICode methods require.
	// They reject a token downscoped to AICodeScope with
	// ACCESS_TOKEN_SCOPE_INSUFFICIENT.
	BusinessAICodeScope = "https://www.googleapis.com/auth/cloud-platform"
	// BusinessAICodeAPIVersion is the REST version of the Business AICode API.
	BusinessAICodeAPIVersion = "v1beta"
	// BusinessAICodeFetchLicensesPath lists the licences of the signed-in account.
	// Unlike the other Business AICode methods it has no resource parent.
	BusinessAICodeFetchLicensesPath = "/" + BusinessAICodeAPIVersion + ":fetchLicenses"
	// DefaultBusinessLicenseLocation is the location of a licence that reports none.
	DefaultBusinessLicenseLocation = "global"
)

var businessLicenseLocationPattern = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)

// IsBusinessAICodeBaseURL reports whether rawURL targets a Google Business AICode host.
func IsBusinessAICodeBaseURL(rawURL string) bool {
	return isBusinessAICodeGoogleHost(extractNormalizedAntigravityHost(rawURL))
}

// NormalizeBusinessLicenseLocation returns a licence location that is safe to
// place in a request path, falling back to the default location.
func NormalizeBusinessLicenseLocation(raw string) string {
	location := strings.ToLower(strings.TrimSpace(raw))
	if !businessLicenseLocationPattern.MatchString(location) {
		return DefaultBusinessLicenseLocation
	}
	return location
}

// AICodeTokenScope returns the single scope of the downscoped token an AICode
// route accepts: consumer hosts take AICodeScope, Business AICode hosts take
// BusinessAICodeScope.
func AICodeTokenScope(business bool) string {
	if business {
		return BusinessAICodeScope
	}
	return AICodeScope
}

// AICodeMethodPath returns the request path of an AICode method. Consumer hosts
// expose flat /v1alpha:<method> paths. Business AICode binds the licence project
// and location in the path: /v1beta/projects/<project>/locations/<location>:<method>.
func AICodeMethodPath(business bool, method, projectID, location string) string {
	if !business {
		return "/" + AICodeAPIVersion + ":" + method
	}
	project := NormalizeQuotaProjectID(projectID)
	if project == "" {
		return "/" + BusinessAICodeAPIVersion + ":" + method
	}
	return "/" + BusinessAICodeAPIVersion + "/projects/" + url.PathEscape(project) +
		"/locations/" + NormalizeBusinessLicenseLocation(location) + ":" + method
}
