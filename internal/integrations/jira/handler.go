package jira

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	"tripwireserver/internal/util"
)

// Handler adapts the Jira service to HTTP. No Jira API knowledge lives here —
// only binding, query handling, and status codes.
type Handler struct {
	svc *Service
}

// NewHandler constructs the HTTP handler for the Jira integration.
func NewHandler(svc *Service) *Handler {
	return &Handler{svc: svc}
}

// ListIssues handles GET /api/v1/integrations/jira/issues.
//
// Query params:
//   - jql     optional JQL filter, e.g. `project = NXP AND status != Done`.
//     Empty defaults to recent issues ordered by created date.
//   - project optional project key; combined with jql as `project = X AND (...)`.
func (h *Handler) ListIssues(c *gin.Context) {
	jql := strings.TrimSpace(c.Query("jql"))
	project := strings.TrimSpace(c.Query("project"))

	if project != "" {
		clause := fmt.Sprintf(`project = "%s"`, project)
		if jql != "" {
			jql = clause + " AND (" + jql + ")"
		} else {
			jql = clause
		}
	}

	issues, err := h.svc.SearchIssues(c.Request.Context(), jql)
	if err != nil {
		util.Error("jira issue search failed", "jql", jql, "error", err)
		c.JSON(http.StatusBadGateway, gin.H{"error": "failed to retrieve Jira issues"})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"issues": issues,
		"count":  len(issues),
	})
}

// GetIssue handles GET /api/v1/integrations/jira/issues/:key.
func (h *Handler) GetIssue(c *gin.Context) {
	key := strings.TrimSpace(c.Param("key"))
	if key == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "issue key is required"})
		return
	}

	issue, err := h.svc.GetIssue(c.Request.Context(), key)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			c.JSON(http.StatusNotFound, gin.H{"error": "jira issue not found"})
			return
		}
		util.Error("jira issue fetch failed", "key", key, "error", err)
		c.JSON(http.StatusBadGateway, gin.H{"error": "failed to retrieve Jira issue"})
		return
	}

	c.JSON(http.StatusOK, issue)
}
