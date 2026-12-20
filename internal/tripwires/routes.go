package tripwires

import "github.com/gin-gonic/gin"

// RegisterRoutes mounts this domain's endpoints under the given route group
// (expected scope: /api/v1/tripwires).
func RegisterRoutes(rg *gin.RouterGroup, h *Handler) {
	rg.GET("", h.List)
	rg.POST("", h.Create)
	rg.POST("/generate", h.Generate)
	rg.PATCH("/:id", h.UpdateDeadline)
}
