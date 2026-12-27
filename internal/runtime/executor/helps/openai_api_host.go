package helps

import (
	neturl "net/url"
	"strings"
)

// IsOpenAIAPIBaseURL reports whether baseURL targets the public OpenAI API,
// including its regional hosts such as eu.api.openai.com.
func IsOpenAIAPIBaseURL(baseURL string) bool {
	parsed, errParse := neturl.Parse(strings.TrimSpace(baseURL))
	if errParse != nil {
		return false
	}
	host := strings.ToLower(strings.TrimRight(parsed.Hostname(), "."))
	return host == "api.openai.com" || strings.HasSuffix(host, ".api.openai.com")
}
