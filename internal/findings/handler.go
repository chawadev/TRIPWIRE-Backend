// Package findings exposes the findings that are embedded inside decision
// documents. There is no separate collection — a finding belongs to its
// decision's audit trail, so reads flatten across the tenant's decisions
// and status changes write back to the owning decision.
package findings

import (
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"

	"tripwireserver/internal/decisions"
	"tripwireserver/internal/util"
)

// Handler adapts the decisions service to the findings HTTP surface.
type Handler struct {
	svc *decisions.Service
}

// NewHandler constructs the HTTP handler for this domain.
func NewHandler(svc *decisions.Service) *Handler {
	return &Handler{svc: svc}
}

// List handles GET /api/v1/findings → Finding[] (flattened, newest first).
func (h *Handler) List(c *gin.Context) {
	items, err := h.svc.ListFindings(c.Request.Context())
	if err != nil {
		util.Error("failed to list findings", "error", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to list findings"})
		return
	}
	c.JSON(http.StatusOK, items)
}

// UpdateStatus handles PATCH /api/v1/findings/:id/status with body
// {"status": "New"|"Acknowledged"|"Snoozed"|"Resolved"}.
func (h *Handler) UpdateStatus(c *gin.Context) {
	var req struct {
		Status string `json:"status" binding:"required"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request body"})
		return
	}
	f, err := h.svc.SetFindingStatus(c.Request.Context(), c.Param("id"), req.Status)
	if err != nil {
		if errors.Is(err, decisions.ErrFindingNotFound) {
			c.JSON(http.StatusNotFound, gin.H{"error": "finding not found"})
			return
		}
		util.Error("failed to update finding", "id", c.Param("id"), "error", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to update finding"})
		return
	}
	c.JSON(http.StatusOK, f)
}
