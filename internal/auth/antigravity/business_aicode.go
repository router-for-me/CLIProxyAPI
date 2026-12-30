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

// IsBusinessAICodeBaseURL reports whether rawURL is served with the Business
// AICode contract: a cloud-platform token and /v1beta resource paths. It is the
// one classification behind execution, the catalog probe and the persisted
// scope and route checks, so they cannot disagree about a host. An
// administrator endpoint may front Business AICode under another domain, so
// the host label is matched rather than a Google domain. Which endpoints a
// credential may reach at all is decided by the endpoint resolvers, not here.
func IsBusinessAICodeBaseURL(rawURL string) bool {
	return strings.Contains(extractNormalizedAntigravityHost(rawURL), "businessaicode")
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

// BusinessLicense is one licence of a Business AICode fetchLicenses response.
type BusinessLicense struct {
	// ProjectID is the project the licence names (see BusinessLicenseProjectID);
	// empty means the licence names none.
	ProjectID string
	// UserTier is the licence tier as the response gives it. Selection accepts
	// it only when UsableBusinessLicenseTier does.
	UserTier string
	// Location is the licence location bound in Business AICode paths.
	Location string
}

// BusinessLicenseProjectID normalizes the project a licence names. A value that
// is not a valid project is kept verbatim, so the licence still counts as naming
// a project and can never be mistaken for one that names none.
func BusinessLicenseProjectID(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if projectID := NormalizeQuotaProjectID(raw); projectID != "" {
		return projectID
	}
	return raw
}

// UsableBusinessLicenseTier returns the tier a Business licence entitles, or ""
// when raw is not one: an empty or malformed tier, and the free tier, which is
// not an enterprise licence. Login and the catalog refresh share this rule
// through SelectBusinessLicense.
func UsableBusinessLicenseTier(raw string) string {
	tier := strings.TrimSpace(raw)
	if tier == "" || strings.EqualFold(tier, "free-tier") || !loginMetadataIDPattern.MatchString(tier) {
		return ""
	}
	return tier
}

// SelectBusinessLicense returns the licence that proves projectID is entitled.
// A licence that names projectID is that proof. A licence that names another
// project never is: once any licence in the response names a project, only one
// naming projectID is accepted. The unbound format, a response in which no
// licence names a project, is account-wide: its first licence with a tier is
// accepted, then accountTier, the top-level tier of such a response.
//
// Only a tier UsableBusinessLicenseTier accepts counts, for a licence and for
// accountTier alike, and the returned licence carries that tier.
func SelectBusinessLicense(licenses []BusinessLicense, accountTier, projectID string) (BusinessLicense, bool) {
	projectID = NormalizeQuotaProjectID(projectID)
	if projectID == "" {
		return BusinessLicense{}, false
	}
	namesProject := false
	var unbound BusinessLicense
	for _, license := range licenses {
		license.UserTier = UsableBusinessLicenseTier(license.UserTier)
		if license.ProjectID != "" {
			namesProject = true
			if license.ProjectID == projectID && license.UserTier != "" {
				return license, true
			}
			continue
		}
		if unbound.UserTier == "" && license.UserTier != "" {
			unbound = license
		}
	}
	if namesProject {
		return BusinessLicense{}, false
	}
	if unbound.UserTier != "" {
		return unbound, true
	}
	if accountTier = UsableBusinessLicenseTier(accountTier); accountTier != "" {
		return BusinessLicense{UserTier: accountTier, Location: DefaultBusinessLicenseLocation}, true
	}
	return BusinessLicense{}, false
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

// BusinessAICodeParentResource returns the project and location named by a
// Business AICode parent of the form projects/<id> or
// projects/<id>/locations/<location>. Location is empty when the parent names
// none, and both are empty when the parent is not such a resource name.
func BusinessAICodeParentResource(parent string) (project, location string) {
	parts := strings.Split(strings.TrimSpace(parent), "/")
	if len(parts) != 2 && len(parts) != 4 {
		return "", ""
	}
	if !strings.EqualFold(parts[0], "projects") {
		return "", ""
	}
	project = NormalizeQuotaProjectID(parts[1])
	if project == "" || strings.ContainsAny(project, " \t") {
		return "", ""
	}
	if len(parts) == 2 {
		return project, ""
	}
	if !strings.EqualFold(parts[2], "locations") || !businessLicenseLocationPattern.MatchString(strings.ToLower(parts[3])) {
		return "", ""
	}
	return project, strings.ToLower(parts[3])
}

// AICodeTokenScopeMatches reports whether a cached token minted for cachedScope
// serves a route that requires wantScope. An empty scope means AICodeScope.
func AICodeTokenScopeMatches(cachedScope, wantScope string) bool {
	normalize := func(scope string) string {
		if scope = strings.TrimSpace(scope); scope != "" {
			return scope
		}
		return AICodeScope
	}
	return normalize(cachedScope) == normalize(wantScope)
}

// AICodeTokenFlightKey keys a token mint by credential and scope, so a mint for
// one route never answers a caller that needs the scope of another.
func AICodeTokenFlightKey(cacheKey, scope string) string {
	if AICodeTokenScopeMatches(scope, AICodeScope) {
		return cacheKey
	}
	return cacheKey + "|scope:" + strings.TrimSpace(scope)
}
