package tripwires

import (
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"

	"tripwireserver/internal/decisions"
	"tripwireserver/internal/util"
)

// Handler adapts the tripwires service to HTTP.
type Handler struct {
	svc *Service
}

// NewHandler constructs the HTTP handler for this domain.
func NewHandler(svc *Service) *Handler {
	return &Handler{svc: svc}
}

// List handles GET /api/v1/tripwires → Tripwire[] (flattened across decisions).
func (h *Handler) List(c *gin.Context) {
	tw, err := h.svc.List(c.Request.Context())
	if err != nil {
		util.Error("failed to list tripwires", "error", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to list tripwires"})
		return
	}
	c.JSON(http.StatusOK, tw)
}

// Create handles POST /api/v1/tripwires — manual tripwire definition.
func (h *Handler) Create(c *gin.Context) {
	var req CreateTripwireRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "decisionId and name are required"})
		return
	}
	tw, err := h.svc.Create(c.Request.Context(), req)
	if err != nil {
		switch {
		case errors.Is(err, decisions.ErrNotFound):
			c.JSON(http.StatusNotFound, gin.H{"error": "decision not found"})
		default:
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		}
		return
	}
	c.JSON(http.StatusCreated, tw)
}

// UpdateDeadline handles PATCH /api/v1/tripwires/:id. Body:
// {"deadline": "2027-01-31"} to set, or {"deadline": ""} to clear.
func (h *Handler) UpdateDeadline(c *gin.Context) {
	var req struct {
		Deadline *string `json:"deadline"`
	}
	if err := c.ShouldBindJSON(&req); err != nil || req.Deadline == nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "deadline field is required (use \"\" to clear)"})
		return
	}
	tw, err := h.svc.UpdateDeadline(c.Request.Context(), c.Param("id"), *req.Deadline)
	if err != nil {
		switch {
		case errors.Is(err, decisions.ErrNotFound):
			c.JSON(http.StatusNotFound, gin.H{"error": "tripwire not found"})
		default:
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		}
		return
	}
	c.JSON(http.StatusOK, tw)
}

// Generate handles POST /api/v1/tripwires/generate. Body:
// {"decisionId": "d-..."} — the id or reference of the decision to monitor.
func (h *Handler) Generate(c *gin.Context) {
	var req struct {
		DecisionID string `json:"decisionId" binding:"required"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "decisionId is required"})
		return
	}

	tw, err := h.svc.Generate(c.Request.Context(), req.DecisionID)
	if err != nil {
		switch {
		case errors.Is(err, ErrGeminiNotConfigured):
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "gemini api key not configured"})
		case errors.Is(err, ErrNothingToMonitor):
			c.JSON(http.StatusUnprocessableEntity, gin.H{"error": err.Error()})
		case errors.Is(err, decisions.ErrNotFound):
			c.JSON(http.StatusNotFound, gin.H{"error": "decision not found"})
		default:
			util.Error("tripwire generation failed", "error", err)
			c.JSON(http.StatusBadGateway, gin.H{"error": "tripwire generation failed"})
		}
		return
	}
	c.JSON(http.StatusOK, gin.H{"tripwires": tw})
}
