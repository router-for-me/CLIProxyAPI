package management

import (
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/modelusage"
)

// GetModelUsage returns usage merged per user-defined model group, plus every
// provider model id seen so far.
func (h *Handler) GetModelUsage(c *gin.Context) {
	c.JSON(http.StatusOK, modelusage.Default().Snapshot())
}

// ResetModelUsage clears the per-model usage counters but keeps the groups.
func (h *Handler) ResetModelUsage(c *gin.Context) {
	if errReset := modelusage.Default().Reset(); errReset != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to reset model usage: " + errReset.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"status": "ok"})
}

// GetModelUsageGroups returns the configured model groups.
func (h *Handler) GetModelUsageGroups(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{"groups": modelusage.Default().Groups()})
}

// PutModelUsageGroups replaces all model groups.
func (h *Handler) PutModelUsageGroups(c *gin.Context) {
	var req struct {
		Groups []modelusage.Group `json:"groups"`
	}
	if errBind := c.ShouldBindJSON(&req); errBind != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request body"})
		return
	}
	if errSet := modelusage.Default().SetGroups(req.Groups); errSet != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to save model groups: " + errSet.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"groups": modelusage.Default().Groups()})
}

// PostModelUsageGroup adds a model group, or replaces the one with the same name.
func (h *Handler) PostModelUsageGroup(c *gin.Context) {
	var group modelusage.Group
	if errBind := c.ShouldBindJSON(&group); errBind != nil || strings.TrimSpace(group.Name) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "name is required"})
		return
	}
	if errAdd := modelusage.Default().AddGroup(group); errAdd != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to save model group: " + errAdd.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"groups": modelusage.Default().Groups()})
}

// DeleteModelUsageGroup removes the model group named by the "name" query parameter.
func (h *Handler) DeleteModelUsageGroup(c *gin.Context) {
	name := strings.TrimSpace(c.Query("name"))
	if name == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "name is required"})
		return
	}
	if errRemove := modelusage.Default().RemoveGroup(name); errRemove != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to save model groups: " + errRemove.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"groups": modelusage.Default().Groups()})
}
