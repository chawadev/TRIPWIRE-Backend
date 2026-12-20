package notify

import "github.com/gin-gonic/gin"

// RegisterRoutes mounts notification-queue admin endpoints under /notifications.
func RegisterRoutes(rg *gin.RouterGroup, h *Handler) {
	rg.GET("", h.List)
	rg.POST("/:id/retry", h.Retry)
}
