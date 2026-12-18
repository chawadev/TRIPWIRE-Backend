package discovery

import "github.com/gin-gonic/gin"

// RegisterRoutes mounts this domain's endpoints under the given group.
// The group is expected to be scoped to /api/v1/discovery.
// Note: the sync endpoint lives under /integrations/jira and is registered
// separately in internal/routes/routes.go via Handler.Sync.
func RegisterRoutes(rg *gin.RouterGroup, h *Handler) {
	rg.GET("", h.List)
	rg.PATCH("/:id", h.Update)
	rg.PATCH("/:id/status", h.UpdateStatus)
	// Production sync path: Forge resolver submits pre-collected evidence.
	rg.POST("/sync-evidence", h.SyncEvidence)
}
