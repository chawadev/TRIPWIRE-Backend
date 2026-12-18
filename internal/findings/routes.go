package findings

import "github.com/gin-gonic/gin"

// RegisterRoutes mounts this domain's endpoints under the given route group
// (expected scope: /api/v1/findings).
func RegisterRoutes(rg *gin.RouterGroup, h *Handler) {
	rg.GET("", h.List)
	rg.PATCH("/:id/status", h.UpdateStatus)
}
