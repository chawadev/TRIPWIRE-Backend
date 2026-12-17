// Package decisions implements the decision domain: models, persistence,
// business logic, HTTP handlers, and route registration.
//
// The shapes here mirror frontend/API.md exactly — keep them in sync.
package decisions

// Assumption is a belief a decision depends on; the product tracks whether
// evidence has validated or invalidated it.
type Assumption struct {
	ID          string `json:"id" bson:"id"`
	Statement   string `json:"statement" bson:"statement"`
	Confidence  string `json:"confidence" bson:"confidence"` // High | Medium | Low
	Status      string `json:"status" bson:"status"`         // Valid | Invalidated | Unverified
	Description string `json:"description,omitempty" bson:"description,omitempty"`
}

// RejectedOption records an alternative that was considered and turned down.
type RejectedOption struct {
	Option string `json:"option" bson:"option"`
	Reason string `json:"reason" bson:"reason"`
}

// EvidenceLink points at the Jira/Confluence/commit/finding that supports
// or relates to a decision.
type EvidenceLink struct {
	Type   string `json:"type" bson:"type"` // jira | confluence | commit | finding
	Label  string `json:"label" bson:"label"`
	Detail string `json:"detail" bson:"detail"`
}

// HistoryEntry is a single audit-trail event on a decision.
type HistoryEntry struct {
	Date   string `json:"date" bson:"date"` // YYYY-MM-DD
	Type   string `json:"type" bson:"type"` // health | review | update | finding | discovery
	Label  string `json:"label" bson:"label"`
	Detail string `json:"detail" bson:"detail"`
}

// Tripwire is a monitoring rule attached to a decision. It is embedded in
// Decision docs for reads; its own collection/handlers live in the tripwires
// domain once that is implemented.
type Tripwire struct {
	ID               string `json:"id" bson:"id"`
	Name             string `json:"name" bson:"name"`
	Description      string `json:"description" bson:"description"`
	DecisionID       string `json:"decisionId" bson:"decisionId"`
	DecisionTitle    string `json:"decisionTitle" bson:"decisionTitle"`
	ConditionType    string `json:"conditionType" bson:"conditionType"`
	ConditionSummary string `json:"conditionSummary" bson:"conditionSummary"`
	DataSource       string `json:"dataSource" bson:"dataSource"` // Jira | Confluence | GitHub | Manual
	LastChecked      string `json:"lastChecked" bson:"lastChecked"`
	LastResult       string `json:"lastResult" bson:"lastResult"`
	Status           string `json:"status" bson:"status"` // Monitoring | Fired | Paused | Resolved
}

// Finding is a detected risk/issue affecting a decision. Findings are owned
// by the findings domain; embedded here so decision reads are self-contained.
type Finding struct {
	ID              string         `json:"id" bson:"id"`
	Title           string         `json:"title" bson:"title"`
	Description     string         `json:"description" bson:"description"`
	DecisionID      string         `json:"decisionId" bson:"decisionId"`
	DecisionTitle   string         `json:"decisionTitle" bson:"decisionTitle"`
	Severity        string         `json:"severity" bson:"severity"` // Critical | High | Medium | Low
	Status          string         `json:"status" bson:"status"`     // New | Acknowledged | Snoozed | Resolved
	DetectedAt      string         `json:"detectedAt" bson:"detectedAt"`
	WhatHappened    string         `json:"whatHappened" bson:"whatHappened"`
	WhyItMatters    string         `json:"whyItMatters" bson:"whyItMatters"`
	Evidence        []EvidenceLink `json:"evidence" bson:"evidence"`
	DetectionMethod string         `json:"detectionMethod" bson:"detectionMethod"`
	Recommendation  string         `json:"recommendation" bson:"recommendation"`
	AIExplanation   string         `json:"aiExplanation,omitempty" bson:"aiExplanation,omitempty"`
}

// Decision is the aggregate root of this domain.
type Decision struct {
	ID           string           `json:"id" bson:"id"`
	Title        string           `json:"title" bson:"title"`
	Reference    string           `json:"reference" bson:"reference"`
	Owner        string           `json:"owner" bson:"owner"`
	OwnerRole    string           `json:"ownerRole" bson:"ownerRole"`
	Lifecycle    string           `json:"lifecycle" bson:"lifecycle"` // Active | Proposed | Under Review | Superseded | Reversed
	Health       string           `json:"health" bson:"health"`       // Healthy | Watch | At Risk | Broken | Critical
	HealthScore  int              `json:"healthScore" bson:"healthScore"`
	CreatedAt    string           `json:"createdAt" bson:"createdAt"`       // YYYY-MM-DD
	LastReviewed string           `json:"lastReviewed" bson:"lastReviewed"` // YYYY-MM-DD
	NextReview   string           `json:"nextReview" bson:"nextReview"`     // YYYY-MM-DD
	Project      string           `json:"project" bson:"project"`
	WhatDecided  string           `json:"whatDecided" bson:"whatDecided"`
	WhyDecided   string           `json:"whyDecided" bson:"whyDecided"`
	Alternatives []string         `json:"alternatives" bson:"alternatives"`
	Rejected     []RejectedOption `json:"rejected" bson:"rejected"`
	Assumptions  []Assumption     `json:"assumptions" bson:"assumptions"`
	Tripwires    []Tripwire       `json:"tripwires" bson:"tripwires"`
	Evidence     []EvidenceLink   `json:"evidence" bson:"evidence"`
	Findings     []Finding        `json:"findings" bson:"findings"`
	History      []HistoryEntry   `json:"history" bson:"history"`
}

// CreateDecisionRequest is the POST /api/v1/decisions body, matching
// frontend/API.md. Title, WhatDecided, Owner and ReviewDate are required.
type CreateDecisionRequest struct {
	Title          string            `json:"title" binding:"required"`
	WhatDecided    string            `json:"whatDecided" binding:"required"`
	Rationale      string            `json:"rationale"`
	Owner          string            `json:"owner" binding:"required"`
	Lifecycle      string            `json:"lifecycle"`
	ReviewDate     string            `json:"reviewDate" binding:"required"`
	JiraRefs       []string          `json:"jiraRefs"`
	ConfluenceRefs []string          `json:"confluenceRefs"`
	Assumptions    []AssumptionInput `json:"assumptions"`
}

// AssumptionInput is the assumption shape accepted on creation (no id/status
// yet — the service assigns those).
type AssumptionInput struct {
	Statement   string `json:"statement" binding:"required"`
	Confidence  string `json:"confidence"`
	Description string `json:"description"`
}
