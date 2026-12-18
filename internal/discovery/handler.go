package discovery

import (
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"

	"tripwireserver/internal/util"
)

// Handler adapts the discovery service to HTTP.
type Handler struct {
	svc *Service
}

// NewHandler constructs the HTTP handler for this domain.
func NewHandler(svc *Service) *Handler {
	return &Handler{svc: svc}
}

// List handles GET /api/v1/discovery → Candidate[].
func (h *Handler) List(c *gin.Context) {
	candidates, err := h.svc.List(c.Request.Context())
	if err != nil {
		util.Error("failed to list discovery candidates", "error", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to list candidates"})
		return
	}
	c.JSON(http.StatusOK, candidates)
}

// Update handles PATCH /api/v1/discovery/:id — human edits to a Pending
// candidate's statement, rationale, owner, confidence or assumptions.
func (h *Handler) Update(c *gin.Context) {
	var req UpdateCandidateRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request body"})
		return
	}
	candidate, err := h.svc.Update(c.Request.Context(), c.Param("id"), req)
	if err != nil {
		h.writeError(c, err)
		return
	}
	c.JSON(http.StatusOK, candidate)
}

// UpdateStatus handles PATCH /api/v1/discovery/:id/status — confirm or
// dismiss a candidate. Confirming creates an official decision record.
func (h *Handler) UpdateStatus(c *gin.Context) {
	var req UpdateStatusRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "status is required"})
		return
	}
	candidate, err := h.svc.SetStatus(c.Request.Context(), c.Param("id"), req.Status)
	if err != nil {
		h.writeError(c, err)
		return
	}
	c.JSON(http.StatusOK, candidate)
}

// writeError maps service errors onto HTTP status codes.
func (h *Handler) writeError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, ErrNotFound):
		c.JSON(http.StatusNotFound, gin.H{"error": "candidate not found"})
	case errors.Is(err, ErrInvalidTransition):
		c.JSON(http.StatusConflict, gin.H{"error": "candidate has already been reviewed"})
	default:
		util.Error("discovery request failed", "error", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "request failed"})
	}
}

// Sync handles POST /api/v1/integrations/jira/sync. It is registered on the
// Jira integration group (see internal/routes/routes.go) because it triggers
// a Jira fetch, but the work belongs to this domain.
func (h *Handler) Sync(c *gin.Context) {
	var req SyncRequest
	// Body is optional — an empty POST is valid and uses defaults.
	_ = c.ShouldBindJSON(&req)

	result, err := h.svc.Sync(c.Request.Context(), req)
	if err != nil {
		if errors.Is(err, ErrGeminiNotConfigured) {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "gemini api key not configured"})
			return
		}
		util.Error("discovery sync failed", "error", err)
		c.JSON(http.StatusBadGateway, gin.H{"error": "discovery sync failed"})
		return
	}

	c.JSON(http.StatusOK, result)
}

// SyncEvidence handles POST /api/v1/discovery/sync-evidence — the production
// path where a Forge resolver submits the Jira evidence it collected via
// asApp(). Tenant identity comes from the authenticated request context,
// never from the payload.
func (h *Handler) SyncEvidence(c *gin.Context) {
	var req SyncEvidenceRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request body"})
		return
	}
	if len(req.Issues) == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "issues is required"})
		return
	}

	result, err := h.svc.SyncEvidence(c.Request.Context(), req)
	if err != nil {
		if errors.Is(err, ErrGeminiNotConfigured) {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "gemini api key not configured"})
			return
		}
		util.Error("discovery sync-evidence failed", "error", err)
		c.JSON(http.StatusBadGateway, gin.H{"error": "discovery sync failed"})
		return
	}

	c.JSON(http.StatusOK, result)
}
