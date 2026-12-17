package jira

import "github.com/gin-gonic/gin"

// RegisterRoutes mounts the Jira integration endpoints under the given group.
// The group is expected to be scoped to /api/v1/integrations/jira.
func RegisterRoutes(rg *gin.RouterGroup, h *Handler) {
	rg.GET("/issues", h.ListIssues)
	rg.GET("/issues/:key", h.GetIssue)
}
