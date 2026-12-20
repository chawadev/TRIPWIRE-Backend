// Package jobs tracks short-lived background pipeline runs (evidence sync,
// post-confirm tripwire generation, tripwire evaluation) so the frontend can
// poll real backend progress instead of guessing with timers.
//
// State is held in memory: the backend runs as a single replica, and job
// status is advisory UI state — losing it on restart only means the banner
// disappears, never lost work (all pipelines are idempotent).
package jobs

import (
	"sync"
	"time"

	"github.com/gin-gonic/gin"

	"tripwireserver/internal/tenants"
)

// Status is the JSON shape returned to the frontend.
type Status struct {
	ID        string    `json:"id"`
	Kind      string    `json:"kind"` // "sync" | "decision-setup" | "evaluation"
	Stage     string    `json:"stage"`
	Detail    string    `json:"detail,omitempty"`
	StartedAt time.Time `json:"startedAt"`
	UpdatedAt time.Time `json:"updatedAt"`
	Done      bool      `json:"done"`
	Error     string    `json:"error,omitempty"`
	Note      string    `json:"note,omitempty"` // non-error terminal note, e.g. "nothing to monitor"
}

// Store keeps the latest job per tenant. A new Begin replaces the previous
// record — the UI only ever needs "what is the backend doing right now".
type Store struct {
	mu   sync.Mutex
	jobs map[string]*Status
}

func NewStore() *Store {
	return &Store{jobs: map[string]*Status{}}
}

// Job is a handle for updating a running job's stage and finishing it.
// It holds its own Status pointer — a newer job for the same tenant does
// not affect this one's lifecycle.
type Job struct {
	st *Status
}

// Begin registers a new running job for the tenant and returns its handle.
func (s *Store) Begin(tenantID, kind string) *Job {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC()
	st := &Status{
		ID:        kind + "-" + now.Format("150405.000"),
		Kind:      kind,
		Stage:     "Starting…",
		StartedAt: now,
		UpdatedAt: now,
	}
	s.jobs[tenantID] = st
	return &Job{st: st}
}

// Stage updates the human-readable stage label shown in the UI.
func (j *Job) Stage(stage, detail string) {
	if j == nil {
		return
	}
	j.st.Stage = stage
	j.st.Detail = detail
	j.st.UpdatedAt = time.Now().UTC()
}

// Finish marks the job complete. err != nil records a failure; note records
// a non-error terminal explanation (e.g. "no monitorable assumptions").
func (j *Job) Finish(err error, note string) {
	if j == nil {
		return
	}
	j.st.Done = true
	j.st.UpdatedAt = time.Now().UTC()
	if err != nil {
		j.st.Error = err.Error()
	} else {
		j.st.Note = note
	}
}

// Latest returns a copy of the tenant's most recent job, or nil.
func (s *Store) Latest(tenantID string) *Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.jobs[tenantID]
	if st == nil {
		return nil
	}
	cp := *st
	return &cp
}

// Handler serves GET /api/v1/jobs/status.
type Handler struct {
	store *Store
}

func NewHandler(store *Store) *Handler { return &Handler{store: store} }

func (h *Handler) Status(c *gin.Context) {
	tenantID := tenants.FromContext(c.Request.Context())
	if tenantID == "" {
		c.JSON(200, gin.H{"job": nil})
		return
	}
	c.JSON(200, gin.H{"job": h.store.Latest(tenantID)})
}
