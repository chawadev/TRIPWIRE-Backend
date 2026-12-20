package tenants

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"tripwireserver/internal/util"
)

// Handler exposes tenant lifecycle endpoints. All operate on the tenant
// resolved by middleware — callers can only ever see or change their own
// installation.
type Handler struct {
	repo *Repository
}

// NewHandler constructs the tenant HTTP handler.
func NewHandler(repo *Repository) *Handler {
	return &Handler{repo: repo}
}

// Current handles GET /api/v1/tenants/current → the caller's tenant record.
// Used by the frontend to display which Atlassian site it is connected to.
func (h *Handler) Current(c *gin.Context) {
	tid := c.GetString("tenantID")
	t, err := h.repo.FindByID(c.Request.Context(), tid)
	if err != nil {
		util.Error("tenant lookup failed", "tenant", tid, "error", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to load tenant"})
		return
	}
	if t == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "tenant not found"})
		return
	}
	c.JSON(http.StatusOK, t)
}

// SelectProject handles POST /api/v1/tenants/project {"projectKey": "NXP"} —
// records which Jira project this installation syncs.
func (h *Handler) SelectProject(c *gin.Context) {
	var req struct {
		ProjectKey string `json:"projectKey" binding:"required"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "projectKey is required"})
		return
	}
	tid := c.GetString("tenantID")
	if err := h.repo.SetProjectKey(c.Request.Context(), tid, req.ProjectKey); err != nil {
		util.Error("failed to set project key", "tenant", tid, "error", err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"projectKey": req.ProjectKey})
}

// UpdateNotify handles PATCH /api/v1/tenants/notify — body
// {"email": "...", "notifyResolved": true}. "" email disables alerts.
func (h *Handler) UpdateNotify(c *gin.Context) {
	var req struct {
		Email          string `json:"email"`
		NotifyResolved bool   `json:"notifyResolved"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request body"})
		return
	}
	tid := c.GetString("tenantID")
	if err := h.repo.SetNotifyPrefs(c.Request.Context(), tid, req.Email, req.NotifyResolved); err != nil {
		util.Error("failed to set notify prefs", "tenant", tid, "error", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to save notification preferences"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"email": req.Email, "notifyResolved": req.NotifyResolved})
}

// Uninstall handles POST /api/v1/tenants/uninstall — invoked by the Forge
// uninstall lifecycle trigger (or an admin) when the app is removed from a
// site. Marks the tenant uninstalled; subsequent requests are rejected by
// middleware. Data is retained.
func (h *Handler) Uninstall(c *gin.Context) {
	tid := c.GetString("tenantID")
	if err := h.repo.MarkUninstalled(c.Request.Context(), tid); err != nil {
		util.Error("failed to mark tenant uninstalled", "tenant", tid, "error", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "uninstall failed"})
		return
	}
	util.Info("tenant uninstalled", "tenant", tid)
	c.JSON(http.StatusOK, gin.H{"status": "uninstalled"})
}
