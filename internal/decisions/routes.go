package decisions

import "github.com/gin-gonic/gin"

// RegisterRoutes mounts this domain's endpoints under the given route group.
// The group is expected to already be scoped (e.g. /api/v1/decisions).
func RegisterRoutes(rg *gin.RouterGroup, h *Handler) {
	rg.GET("", h.List)
	rg.GET("/:id", h.Get)
	rg.POST("", h.Register)
	rg.PATCH("/:id", h.Update)
}
