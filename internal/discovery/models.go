// Package discovery owns potential-decision candidates mined from Jira (and
// later Confluence) content. Candidates are stored in MongoDB for human
// review before they become registered decisions.
package discovery

import (
	"time"

	"tripwireserver/internal/monitor"
)

// EvidenceItem pinpoints the exact Jira text that proves a candidate is a
// real decision — the traceability chain back to the source of truth.
type EvidenceItem struct {
	SourceID  string `json:"sourceId" bson:"sourceId"`   // Jira numeric issue id, e.g. "10007"
	SourceKey string `json:"sourceKey" bson:"sourceKey"` // Jira issue key, e.g. "NXP-1"
	CommentID string `json:"commentId" bson:"commentId"` // Jira comment id, "" when from description/fields
	Quote     string `json:"quote" bson:"quote"`         // verbatim passage from the source
}

// Candidate is a potential organisational decision extracted from source
// content. The shape matches frontend/API.md — keep them in sync.
type Candidate struct {
	// TenantID scopes the candidate to one Forge installation (cloudId).
	// Never exposed in API responses — set by the repository from context.
	TenantID             string         `json:"-" bson:"tenantId"`
	ID                   string         `json:"id" bson:"id"`
	Statement            string         `json:"statement" bson:"statement"`
	Source               string         `json:"source" bson:"source"`
	SourceType           string         `json:"sourceType" bson:"sourceType"` // jira | confluence
	Rationale            string         `json:"rationale" bson:"rationale"`
	Owner                string         `json:"owner" bson:"owner"`
	Confidence           string         `json:"confidence" bson:"confidence"` // High | Medium | Low
	SuggestedAssumptions []string       `json:"suggestedAssumptions" bson:"suggestedAssumptions"`
	Evidence             []EvidenceItem `json:"evidence" bson:"evidence"`
	Status               string         `json:"status" bson:"status"` // Pending | Confirmed | Dismissed
	// DecisionID links to the official decision created when a candidate is
	// confirmed — the traceability chain candidate → decision.
	DecisionID string `json:"decisionId,omitempty" bson:"decisionId,omitempty"`
	// ConflictNote flags a candidate the dedup adjudicator believes may
	// contradict another record — kept separate for human review instead of
	// being silently merged. Empty in the normal case.
	ConflictNote string `json:"conflictNote,omitempty" bson:"conflictNote,omitempty"`
}

// UpdateCandidateRequest is the PATCH /api/v1/discovery/:id body. Every field
// is optional — only supplied fields are changed. Used for human editing of a
// Pending candidate before confirmation.
type UpdateCandidateRequest struct {
	Statement            *string   `json:"statement"`
	Rationale            *string   `json:"rationale"`
	Owner                *string   `json:"owner"`
	Confidence           *string   `json:"confidence"`
	SuggestedAssumptions *[]string `json:"suggestedAssumptions"`
}

// UpdateStatusRequest is the PATCH /api/v1/discovery/:id/status body.
type UpdateStatusRequest struct {
	Status string `json:"status" binding:"required"` // Confirmed | Dismissed
}

// SyncRequest is the POST /api/v1/integrations/jira/sync body. Every field is
// optional — sensible defaults come from config.
type SyncRequest struct {
	// JQL overrides the default project-scoped query.
	JQL string `json:"jql"`
	// Limit caps how many issues are scanned (default 25, max 50).
	Limit int `json:"limit"`
}

// SyncResult summarises one sync run for the API response and logs.
type SyncResult struct {
	IssuesScanned    int `json:"issuesScanned"`
	IssuesSkipped    int `json:"issuesSkipped"` // unchanged since last sync
	CommentsScanned  int `json:"commentsScanned"`
	CandidatesFound  int `json:"candidatesFound"`
	CandidatesSaved  int `json:"candidatesSaved"`   // newly inserted
	CandidatesUpdate int `json:"candidatesUpdated"` // refreshed existing Pending dupes
	Duplicates       int `json:"duplicates"`        // matched existing candidate/decision
	Rejected         int `json:"rejected"`          // failed validation
}

// SyncedIssue records the last-seen Jira state for one issue so the next
// sync can skip unchanged issues and only send changed evidence to Gemini.
type SyncedIssue struct {
	TenantID string `bson:"tenantId" json:"-"`      // scopes sync state per installation
	IssueID  string `bson:"issueId" json:"issueId"` // Jira's numeric issue id
	Key      string `bson:"key" json:"key"`         // e.g. "NXP-12"
	// Updated is Jira's issue-level "updated" timestamp. Any field or comment
	// change bumps it, so equality means nothing changed.
	Updated string `bson:"updated" json:"updated"`
	// CommentStates maps comment ID → its "updated" timestamp, so re-syncs can
	// include only new or edited comments in the evidence bundle.
	CommentStates map[string]string `bson:"commentStates" json:"commentStates"`
	LastSyncedAt  time.Time         `bson:"lastSyncedAt" json:"lastSyncedAt"`
	// Snapshot is the latest known issue state (status, type, comments) kept
	// for the tripwire evaluator — the scheduler never calls Jira itself.
	Snapshot *monitor.IssueSnapshot `bson:"snapshot,omitempty" json:"snapshot,omitempty"`
}
