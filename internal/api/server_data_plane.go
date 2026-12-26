package api

import (
	"context"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/pluginhost"
)

// dataPlaneRouteHost is the subset of the plugin host needed to dispatch public
// data-plane fallback requests. It is an interface so the fallback behaviour can
// be verified without a live plugin process.
type dataPlaneRouteHost interface {
	HasDataPlaneRoute(method, path string) bool
	ServeDataPlaneHTTP(w http.ResponseWriter, r *http.Request) bool
}

// serveDataPlaneNoRoute authenticates and serves a plugin-owned data-plane route
// from the Gin fallback handler.
//
// It returns false immediately when no plugin owns the request path so the
// caller can retain its existing fallback behaviour. When a plugin route
// matches, authentication always runs before plugin code: a rejected request
// aborts the context and the plugin is never invoked. A request whose route
// disappears between the match and dispatch - for example because the plugin
// was reloaded or disabled by the authentication provider - maps to 404.
func serveDataPlaneNoRoute(c *gin.Context, host dataPlaneRouteHost, auth gin.HandlerFunc, exampleKeySafeMode bool) bool {
	if c == nil || host == nil || c.Request == nil || c.Request.URL == nil {
		return false
	}
	if !host.HasDataPlaneRoute(c.Request.Method, c.Request.URL.Path) {
		return false
	}
	// The route table can gain a route after the middleware ran, so the gate is
	// repeated here, immediately before authentication and dispatch.
	if exampleKeySafeMode {
		closeUnconsumedRequestOnAbort(c)
		c.Header("X-CPA-SAFE-MODE", "example-api-key")
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{
			"error":   "unsafe_example_api_key",
			"message": "Proxy API endpoints are disabled because api-keys contains template values. Open /management.html?safe-mode=configure, update api-keys in Management, then retry.",
		})
		return true
	}
	// A frontend-auth provider may read the request body while it authenticates. Cap
	// the body now, before authentication: ServeDataPlaneHTTP only limits what reaches
	// the plugin, and the global max-request-body-bytes limit may be disabled.
	if c.Request.Body != nil {
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, pluginhost.DataPlaneMaxBodyBytes)
	}
	if auth != nil {
		auth(c)
	}
	if c.IsAborted() {
		return true
	}
	// The handlers derive the opaque caller scope for session affinity from the
	// gin context; without it every API key shares one unscoped binding.
	request := c.Request.WithContext(context.WithValue(c.Request.Context(), "gin", c))
	if host.ServeDataPlaneHTTP(c.Writer, request) {
		return true
	}
	// The route was removed, or its owning plugin was retired, after the
	// authentication middleware ran.
	c.AbortWithStatus(http.StatusNotFound)
	return true
}

// nativeRoutePatterns returns every native Gin route pattern so plugin
// data-plane routes cannot shadow routes the host serves itself. Gin wildcard
// patterns are preserved verbatim and resolved by the plugin host route
// matcher.
func (s *Server) nativeRoutePatterns() []pluginhost.RoutePattern {
	if s == nil || s.engine == nil {
		return nil
	}
	routes := s.engine.Routes()
	patterns := make([]pluginhost.RoutePattern, 0, len(routes))
	for _, route := range routes {
		patterns = append(patterns, pluginhost.RoutePattern{
			Method: route.Method,
			Path:   route.Path,
		})
	}
	return patterns
}
