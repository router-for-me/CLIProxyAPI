package antigravity

import (
	"net/url"
	"strings"
)

// NormalizeBusinessAICodeLocation returns the lowercase Gemini Enterprise
// license location (for example "global", "eu" or "us"), or "" when raw is not
// a single DNS label that can name a Business AICode endpoint.
func NormalizeBusinessAICodeLocation(raw string) string {
	location := strings.ToLower(strings.TrimSpace(raw))
	if location == "" || strings.Contains(location, ".") ||
		!isValidTrustedGoogleAPIsHost("businessaicode."+location+".rep.googleapis.com") {
		return ""
	}
	return location
}

// BusinessAICodeEndpointForLocation returns the Business AICode endpoint that
// serves licenses in location: the global endpoint for "global" and the
// regional endpoint businessaicode.<location>.rep.googleapis.com otherwise.
// It returns "" when location is invalid.
func BusinessAICodeEndpointForLocation(location string) string {
	switch normalized := NormalizeBusinessAICodeLocation(location); normalized {
	case "":
		return ""
	case "global":
		return BusinessAICodeAPIEndpoint
	default:
		return "https://businessaicode." + normalized + ".rep.googleapis.com"
	}
}

// IsBusinessAICodeEndpointForLocation reports whether rawURL is on the
// Business AICode endpoint that BusinessAICodeEndpointForLocation derives for
// location: HTTPS, no user info and the exact host, with any path.
func IsBusinessAICodeEndpointForLocation(location, rawURL string) bool {
	endpoint := BusinessAICodeEndpointForLocation(location)
	if endpoint == "" {
		return false
	}
	parsed, errParse := url.Parse(strings.TrimSpace(rawURL))
	return errParse == nil && parsed.Scheme == "https" && parsed.User == nil &&
		"https://"+strings.ToLower(parsed.Host) == endpoint
}

// BusinessAICodeResourcePath moves a collection-level v1alpha path such as
// "/v1alpha:generateContent" onto the license resource
// "/v1alpha/projects/{project}/locations/{location}:generateContent". It
// returns path unchanged when project or location is invalid or path is not a
// collection-level v1alpha method.
func BusinessAICodeResourcePath(project, location, path string) string {
	method, ok := strings.CutPrefix(path, "/"+AICodeAPIVersion+":")
	project = NormalizeQuotaProjectID(project)
	location = NormalizeBusinessAICodeLocation(location)
	if !ok || method == "" || project == "" || location == "" {
		return path
	}
	return "/" + AICodeAPIVersion + "/projects/" + url.PathEscape(project) + "/locations/" + location + ":" + method
}
