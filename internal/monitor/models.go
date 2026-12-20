// Package monitor owns tripwire evaluation: the central engine that decides
// whether a monitored condition is Healthy, Violated or Unknown, the
// scheduler that runs it every few minutes across all tenants, and the
// finding lifecycle (dedup, severity escalation, resolution) that results
// from Violated/Healthy outcomes.
//
// Design rules enforced here:
//   - Missing evidence is NEVER a violation — it yields Unknown.
//   - One active finding per (decision, tripwire) — repeats update, never dup.
//   - Every query is tenant-scoped; the scheduler iterates tenants and runs
//     each evaluation inside that tenant's context.
package monitor

import (
	"time"

	"go.mongodb.org/mongo-driver/bson/primitive"
)

// Outcome is the tri-state evaluation result.
type Outcome string

const (
	OutcomeHealthy  Outcome = "Healthy"
	OutcomeViolated Outcome = "Violated"
	OutcomeUnknown  Outcome = "Unknown"
)

// EvidenceRef points at the Jira issue/comment that supports a verdict.
type EvidenceRef struct {
	IssueKey string `json:"issueKey"`
	Quote    string `json:"quote"`
}

// EvalResult is what the engine returns for one tripwire evaluation.
type EvalResult struct {
	Outcome  Outcome
	Reason   string
	Severity string // Critical | High | Medium | Low — only meaningful when Violated
	Evidence []EvidenceRef
}

// SnapshotComment is the stored comment evidence kept on synced_issues.
type SnapshotComment struct {
	ID      string `bson:"id" json:"id"`
	Author  string `bson:"author" json:"author"`
	Created string `bson:"created" json:"created"`
	Body    string `bson:"body" json:"body"`
}

// IssueSnapshot is the latest known Jira state for one issue, persisted by
// the discovery sync so the evaluator never needs live Jira access.
type IssueSnapshot struct {
	Key      string            `bson:"key" json:"key"`
	Status   string            `bson:"status" json:"status"`
	Type     string            `bson:"type" json:"type"`
	Summary  string            `bson:"summary" json:"summary"`
	Updated  string            `bson:"updated" json:"updated"`
	Comments []SnapshotComment `bson:"comments" json:"comments"`
}

// TripwireState is the per-(tenant, tripwire) evaluation bookkeeping kept in
// the tripwire_states collection. It exists separately from the decision doc
// because claims must be atomic across app instances — embedded arrays can't
// provide that.
type TripwireState struct {
	ID          primitive.ObjectID `bson:"_id,omitempty" json:"id,omitempty"`
	TenantID    string             `bson:"tenantId" json:"tenantId"`
	TripwireID  string             `bson:"tripwireId" json:"tripwireId"`
	DecisionID  string             `bson:"decisionId" json:"decisionId"`
	NextEvalAt  time.Time          `bson:"nextEvalAt" json:"nextEvalAt"`
	LastEvalAt  *time.Time         `bson:"lastEvalAt,omitempty" json:"lastEvalAt,omitempty"`
	LockUntil   *time.Time         `bson:"lockUntil,omitempty" json:"lockUntil,omitempty"`
	LastOutcome string             `bson:"lastOutcome,omitempty" json:"lastOutcome,omitempty"`
}

// TripwireResult reports the outcome of one evaluated tripwire — the
// per-item detail behind EvalSummary's aggregate counts.
type TripwireResult struct {
	Decision   string `json:"decision"`
	Tripwire   string `json:"tripwire"`
	TripwireID string `json:"tripwireId"`
	Outcome    string `json:"outcome"` // Healthy | Violated | Unknown
	Reason     string `json:"reason"`
}

// EvalSummary reports one manual/scheduled/decision-scoped evaluation pass
// for the API. DecisionID/FindingsCreated/FindingsUpdated are only populated
// by the decision-scoped path (EvaluateDecision) — tenant-wide passes leave
// them empty.
type EvalSummary struct {
	TenantID        string           `json:"tenantId"`
	DecisionID      string           `json:"decisionId,omitempty"`
	Evaluated       int              `json:"evaluated"`
	Violated        int              `json:"violated"`
	Resolved        int              `json:"resolved"`
	Unknown         int              `json:"unknown"`
	Healthy         int              `json:"healthy"`
	Failed          int              `json:"failed"`
	FindingsCreated int              `json:"findingsCreated,omitempty"`
	FindingsUpdated int              `json:"findingsUpdated,omitempty"`
	Results         []TripwireResult `json:"results,omitempty"`
}
