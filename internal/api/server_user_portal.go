package api

import (
	"net/http"

	"github.com/gin-gonic/gin"
)

// registerUserPortalRoutes exposes the self-service page where access users
// (config access.users) connect and manage their own upstream accounts.
func (s *Server) registerUserPortalRoutes() {
	if s == nil || s.engine == nil || s.mgmt == nil {
		return
	}
	s.engine.GET("/user", func(c *gin.Context) { c.Redirect(http.StatusMovedPermanently, "/user/") })
	s.engine.GET("/user/", s.mgmt.GetUserPortalPage)

	portal := s.engine.Group("/user/api")
	portal.Use(AuthMiddleware(s.accessManager), s.mgmt.UserPortalMiddleware())
	{
		portal.GET("/me", s.mgmt.GetUserPortalMe)
		portal.GET("/credentials", s.mgmt.ListUserPortalCredentials)
		portal.DELETE("/credentials", s.mgmt.DeleteUserPortalCredential)
		portal.POST("/oauth/start", s.mgmt.StartUserPortalOAuth)
		portal.GET("/oauth/status", s.mgmt.GetUserPortalOAuthStatus)
		portal.POST("/oauth/callback", s.mgmt.PostUserPortalOAuthCallback)
		portal.DELETE("/oauth/session", s.mgmt.CancelUserPortalOAuth)
	}
}
