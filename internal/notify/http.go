package notify

import (
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"

	"tripwireserver/internal/tenants"
	"tripwireserver/internal/util"
)

// Handler exposes notification-queue administration. Every endpoint is
// tenant-scoped via the authenticated context — one tenant can never see
// or retry another tenant's jobs.
type Handler struct {
	store Store
}

// NewHandler constructs the admin handler. store may be nil (routes are
// then not registered).
func NewHandler(store Store) *Handler {
	return &Handler{store: store}
}

// adminJob is the API shape — deliberately omits Body (email content can
// carry decision details) and internal fields like LockedUntil/DedupeKey.
type adminJob struct {
	ID               string     `json:"id"`
	Recipient        string     `json:"recipient"`
	Subject          string     `json:"subject"`
	NotificationType string     `json:"notificationType"`
	FindingID        string     `json:"findingId,omitempty"`
	Status           JobStatus  `json:"status"`
	Attempts         int        `json:"attempts"`
	MaxAttempts      int        `json:"maxAttempts"`
	NextAttemptAt    time.Time  `json:"nextAttemptAt"`
	LastAttemptAt    *time.Time `json:"lastAttemptAt,omitempty"`
	LastError        string     `json:"lastError,omitempty"`
	CreatedAt        time.Time  `json:"createdAt"`
	SentAt           *time.Time `json:"sentAt,omitempty"`
}

func toAdminJob(j *Job) adminJob {
	// Truncate error text — SMTP responses can embed server banners that
	// aren't useful to the UI and shouldn't leak infrastructure detail.
	errMsg := j.LastError
	if len(errMsg) > 200 {
		errMsg = errMsg[:200] + "…"
	}
	return adminJob{
		ID: j.ID, Recipient: j.Recipient, Subject: j.Subject,
		NotificationType: j.NotificationType, FindingID: j.FindingID,
		Status: j.Status, Attempts: j.Attempts, MaxAttempts: j.MaxAttempts,
		NextAttemptAt: j.NextAttemptAt, LastAttemptAt: j.LastAttemptAt,
		LastError: errMsg, CreatedAt: j.CreatedAt, SentAt: j.SentAt,
	}
}

// List handles GET /api/v1/notifications?status=pending|sent|failed|dead_letter
func (h *Handler) List(c *gin.Context) {
	tid, err := tenants.Require(c.Request.Context())
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "tenant context required"})
		return
	}
	status := c.Query("status")
	switch JobStatus(status) {
	case "", JobPending, JobProcessing, JobSent, JobFailed, JobDeadLetter:
	default:
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid status filter"})
		return
	}
	limit, _ := strconv.Atoi(c.DefaultQuery("limit", "50"))
	jobs, err := h.store.List(c.Request.Context(), tid, status, limit)
	if err != nil {
		util.Error("notification list failed", "error", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to list notifications"})
		return
	}
	out := make([]adminJob, 0, len(jobs))
	for _, j := range jobs {
		out = append(out, toAdminJob(j))
	}
	c.JSON(http.StatusOK, gin.H{"notifications": out})
}

// Retry handles POST /api/v1/notifications/:id/retry — requeues a
// dead_letter or failed job for the caller's tenant only.
func (h *Handler) Retry(c *gin.Context) {
	tid, err := tenants.Require(c.Request.Context())
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "tenant context required"})
		return
	}
	ok, err := h.store.RetryDeadLetter(c.Request.Context(), tid, c.Param("id"), time.Now().UTC())
	if err != nil {
		util.Error("notification retry failed", "error", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "retry failed"})
		return
	}
	if !ok {
		c.JSON(http.StatusNotFound, gin.H{"error": "notification not found or not retryable"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"status": "pending"})
}
