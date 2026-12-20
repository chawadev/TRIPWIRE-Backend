package monitor

import (
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"

	"tripwireserver/internal/tenants"
	"tripwireserver/internal/util"
)

// Handler exposes monitor endpoints. Evaluation always runs in the caller's
// tenant context — there is no way to evaluate another tenant's tripwires.
type Handler struct {
	svc *Service
}

// NewHandler constructs the HTTP handler.
func NewHandler(svc *Service) *Handler {
	return &Handler{svc: svc}
}

// Evaluate handles POST /api/v1/tripwires/evaluate — the manual
// "Evaluate All Tripwires" action. Runs the exact same engine the
// scheduler uses, scoped to the caller's tenant.
func (h *Handler) Evaluate(c *gin.Context) {
	sum, err := h.svc.EvaluateManual(c.Request.Context())
	if err != nil {
		util.Error("manual evaluation failed", "error", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "evaluation failed"})
		return
	}
	c.JSON(http.StatusOK, sum)
}

// EvaluateDecision handles POST /api/v1/decisions/:id/evaluate — the
// decision-scoped evaluation used by the MCP evaluate_decision tool. The id
// may be the internal id or the human-facing reference; the decision must
// belong to the caller's tenant (a miss is a 404, never cross-tenant data).
func (h *Handler) EvaluateDecision(c *gin.Context) {
	tenantID := tenants.FromContext(c.Request.Context())
	if tenantID == "" {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "missing tenant context"})
		return
	}
	sum, err := h.svc.EvaluateDecision(c.Request.Context(), tenantID, c.Param("id"))
	if err != nil {
		if errors.Is(err, ErrDecisionNotFound) {
			c.JSON(http.StatusNotFound, gin.H{"error": "decision not found"})
			return
		}
		util.Error("decision evaluation failed", "id", c.Param("id"), "error", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "evaluation failed"})
		return
	}
	c.JSON(http.StatusOK, sum)
}
