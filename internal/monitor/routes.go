package monitor

import "github.com/gin-gonic/gin"

// RegisterRoutes mounts monitor endpoints under the given group
// (expected scope: /api/v1/tripwires — shares the path with the tripwires
// domain's GET/generate; only POST /evaluate is added here).
func RegisterRoutes(rg *gin.RouterGroup, h *Handler) {
	rg.POST("/evaluate", h.Evaluate)
}
