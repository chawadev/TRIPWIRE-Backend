package decisions

import (
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"

	"tripwireserver/internal/util"
)

// Handler adapts the service layer to HTTP. It contains no business logic —
// just binding, status codes, and error translation.
type Handler struct {
	svc *Service
}

// NewHandler constructs the HTTP handler for this domain.
func NewHandler(svc *Service) *Handler {
	return &Handler{svc: svc}
}

// List handles GET /api/v1/decisions → Decision[]
func (h *Handler) List(c *gin.Context) {
	decisions, err := h.svc.List(c.Request.Context())
	if err != nil {
		util.Error("failed to list decisions", "error", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to list decisions"})
		return
	}
	c.JSON(http.StatusOK, decisions)
}

// Get handles GET /api/v1/decisions/:id → Decision (id may be internal id or
// the human-facing reference like "NXP-12").
func (h *Handler) Get(c *gin.Context) {
	d, err := h.svc.Get(c.Request.Context(), c.Param("id"))
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			c.JSON(http.StatusNotFound, gin.H{"error": "decision not found"})
			return
		}
		util.Error("failed to get decision", "id", c.Param("id"), "error", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to get decision"})
		return
	}
	c.JSON(http.StatusOK, d)
}

// Update handles PATCH /api/v1/decisions/:id — partial edits to an existing
// decision. The id may be the internal id or the human reference.
func (h *Handler) Update(c *gin.Context) {
	var req UpdateDecisionRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request body"})
		return
	}
	d, err := h.svc.Update(c.Request.Context(), c.Param("id"), req)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			c.JSON(http.StatusNotFound, gin.H{"error": "decision not found"})
			return
		}
		util.Error("failed to update decision", "error", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to update decision"})
		return
	}
	c.JSON(http.StatusOK, d)
}

// Register handles POST /api/v1/decisions → created Decision.
func (h *Handler) Register(c *gin.Context) {
	var req CreateDecisionRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	d, err := h.svc.Register(c.Request.Context(), req)
	if err != nil {
		util.Error("failed to register decision", "error", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to register decision"})
		return
	}
	c.JSON(http.StatusCreated, d)
}
