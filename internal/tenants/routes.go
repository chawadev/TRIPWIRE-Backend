package tenants

import "github.com/gin-gonic/gin"

// RegisterRoutes mounts tenant lifecycle endpoints under /api/v1/tenants.
// Every handler operates on the tenant resolved by middleware.Resolve —
// there is deliberately no way to address another tenant's record.
func RegisterRoutes(rg *gin.RouterGroup, h *Handler) {
	rg.GET("/current", h.Current)
	rg.POST("/project", h.SelectProject)
	rg.PATCH("/notify", h.UpdateNotify)
	rg.POST("/uninstall", h.Uninstall)
}
