package decisions

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/bson/primitive"

	"tripwireserver/internal/util"
)

// Service holds the domain's business rules. Handlers talk only to this.
type Service struct {
	repo *Repository
}

// NewService constructs the service with its repository dependency.
func NewService(repo *Repository) *Service {
	return &Service{repo: repo}
}

// List returns all decisions.
func (s *Service) List(ctx context.Context) ([]Decision, error) {
	return s.repo.FindAll(ctx)
}

// Get returns a single decision by id or reference. Returns
// ErrNotFound when nothing matches.
func (s *Service) Get(ctx context.Context, idOrRef string) (*Decision, error) {
	d, err := s.repo.FindByIDOrReference(ctx, idOrRef)
	if err != nil {
		return nil, err
	}
	if d == nil {
		return nil, ErrNotFound
	}
	return d, nil
}

// ErrNotFound is returned by service methods when an entity doesn't exist.
// Handlers translate it to HTTP 404.
var ErrNotFound = errors.New("decision not found")

// Register creates a decision from the frontend payload, applying the same
// defaults the API contract documents (Healthy/100, today's dates, Unverified
// assumptions, generated reference and evidence links).
func (s *Service) Register(ctx context.Context, req CreateDecisionRequest) (*Decision, error) {
	today := nowDate()

	assumptions := make([]Assumption, 0, len(req.Assumptions))
	for i, a := range req.Assumptions {
		confidence := a.Confidence
		if confidence != "High" && confidence != "Medium" && confidence != "Low" {
			confidence = "Medium"
		}
		assumptions = append(assumptions, Assumption{
			ID:          fmt.Sprintf("a-new-%d", i),
			Statement:   a.Statement,
			Confidence:  confidence,
			Status:      "Unverified",
			Description: a.Description,
		})
	}

	// Reference is the first Jira ref when present, else a generated DEC- key.
	// Full ObjectID hex — the first 8 chars are a timestamp and collide for
	// anything created in the same second.
	id := "d-" + primitive.NewObjectID().Hex()
	reference := "DEC-" + id[2:]
	if len(req.JiraRefs) > 0 {
		reference = req.JiraRefs[0]
	}

	evidence := make([]EvidenceLink, 0, len(req.JiraRefs))
	for _, ref := range req.JiraRefs {
		evidence = append(evidence, EvidenceLink{
			Type:   "jira",
			Label:  ref,
			Detail: "Linked Jira issue",
		})
	}
	for _, ref := range req.ConfluenceRefs {
		evidence = append(evidence, EvidenceLink{
			Type:   "confluence",
			Label:  ref,
			Detail: "Linked Confluence page",
		})
	}

	lifecycle := req.Lifecycle
	if lifecycle == "" {
		lifecycle = "Active"
	}

	d := &Decision{
		ID:           id,
		Title:        req.Title,
		Reference:    reference,
		Owner:        req.Owner,
		OwnerRole:    "Engineering Lead",
		Lifecycle:    lifecycle,
		Health:       "Healthy",
		HealthScore:  100,
		CreatedAt:    today,
		LastReviewed: today,
		NextReview:   req.ReviewDate,
		Project:      resolveProject(req.Project, req.JiraRefs),
		WhatDecided:  req.WhatDecided,
		WhyDecided:   req.Rationale,
		Alternatives: []string{},
		Rejected:     []RejectedOption{},
		Assumptions:  assumptions,
		Tripwires:    []Tripwire{},
		Evidence:     evidence,
		Findings:     []Finding{},
		History: []HistoryEntry{{
			Date:   today,
			Type:   "discovery",
			Label:  "Decision registered",
			Detail: "Registered via TRIPWIRE",
		}},
	}

	if err := s.repo.Create(ctx, d); err != nil {
		return nil, err
	}
	util.Info("decision registered", "id", d.ID, "reference", d.Reference, "owner", d.Owner)
	return d, nil
}

// SetTripwires replaces a decision's embedded tripwire list (used by the
// tripwires domain after generation/validation).
func (s *Service) SetTripwires(ctx context.Context, idOrRef string, tw []Tripwire) error {
	d, err := s.repo.FindByIDOrReference(ctx, idOrRef)
	if err != nil {
		return err
	}
	if d == nil {
		return ErrNotFound
	}
	return s.repo.SetTripwires(ctx, d.ID, tw)
}

// AddTripwire appends a manually-created tripwire to a decision.
func (s *Service) AddTripwire(ctx context.Context, decisionID string, tw Tripwire) error {
	d, err := s.repo.FindByIDOrReference(ctx, decisionID)
	if err != nil {
		return err
	}
	if d == nil {
		return ErrNotFound
	}
	return s.repo.AppendTripwire(ctx, d.ID, tw)
}

// Update applies partial edits to an existing decision (found by id or
// reference) and records an audit-trail history entry.
func (s *Service) Update(ctx context.Context, idOrRef string, req UpdateDecisionRequest) (*Decision, error) {
	d, err := s.repo.FindByIDOrReference(ctx, idOrRef)
	if err != nil {
		return nil, err
	}
	if d == nil {
		return nil, ErrNotFound
	}

	if req.Title != nil {
		d.Title = strings.TrimSpace(*req.Title)
	}
	if req.WhatDecided != nil {
		d.WhatDecided = strings.TrimSpace(*req.WhatDecided)
	}
	if req.Rationale != nil {
		d.WhyDecided = strings.TrimSpace(*req.Rationale)
	}
	if req.Owner != nil {
		d.Owner = strings.TrimSpace(*req.Owner)
	}
	if req.OwnerRole != nil {
		d.OwnerRole = strings.TrimSpace(*req.OwnerRole)
	}
	if req.Lifecycle != nil {
		d.Lifecycle = *req.Lifecycle
	}
	if req.NextReview != nil {
		d.NextReview = strings.TrimSpace(*req.NextReview)
	}
	if req.Project != nil {
		d.Project = strings.TrimSpace(*req.Project)
	}
	if req.Alternatives != nil {
		d.Alternatives = *req.Alternatives
	}
	if req.Assumptions != nil {
		assumptions := make([]Assumption, 0, len(*req.Assumptions))
		for i, a := range *req.Assumptions {
			confidence := a.Confidence
			if confidence != "High" && confidence != "Medium" && confidence != "Low" {
				confidence = "Medium"
			}
			assumptions = append(assumptions, Assumption{
				// Preserve client-supplied ids when present so external
				// references to an assumption don't break on edit.
				ID:          a.ID,
				Statement:   a.Statement,
				Confidence:  confidence,
				Status:      "Unverified",
				Description: a.Description,
			})
			if assumptions[i].ID == "" {
				assumptions[i].ID = fmt.Sprintf("a-%s-%d", primitive.NewObjectID().Hex()[20:], i)
			}
		}
		d.Assumptions = assumptions
	}

	if strings.TrimSpace(d.Title) == "" || strings.TrimSpace(d.WhatDecided) == "" {
		return nil, fmt.Errorf("title and whatDecided cannot be empty")
	}

	today := nowDate()
	d.LastReviewed = today
	entry := HistoryEntry{
		Date:   today,
		Type:   "update",
		Label:  "Decision updated",
		Detail: "Edited via TRIPWIRE",
	}
	d.History = append(d.History, entry)

	if err := s.repo.Update(ctx, d, entry); err != nil {
		return nil, err
	}
	util.Info("decision updated", "id", d.ID, "reference", d.Reference)
	return d, nil
}

// resolveProject picks the Jira project key for a new decision: an explicit
// project wins, otherwise the prefix of the first Jira ref ("NXP-1" → "NXP"),
// otherwise "General" for decisions with no Jira linkage.
func resolveProject(project string, jiraRefs []string) string {
	if p := strings.TrimSpace(project); p != "" {
		return p
	}
	for _, ref := range jiraRefs {
		if i := strings.Index(ref, "-"); i > 0 {
			return ref[:i]
		}
	}
	return "General"
}

// ListFindings flattens the findings embedded across all of the tenant's
// decisions, newest detection first.
func (s *Service) ListFindings(ctx context.Context) ([]Finding, error) {
	decisions, err := s.repo.FindAll(ctx)
	if err != nil {
		return nil, err
	}
	out := []Finding{}
	for _, d := range decisions {
		out = append(out, d.Findings...)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].DetectedAt > out[j].DetectedAt })
	return out, nil
}

// ErrFindingNotFound is returned when no embedded finding matches the id.
var ErrFindingNotFound = errors.New("finding not found")

// severityWeight is the health-score cost of one active finding, by severity.
var severityWeight = map[string]int{
	"Critical": 30,
	"High":     20,
	"Medium":   10,
	"Low":      5,
}

// RecomputeHealth derives Health/HealthScore from the decision's current
// findings and assumptions — the single health model used everywhere.
// Active (non-Resolved) findings cost points by severity; invalidated
// assumptions cost a flat penalty. Resolved findings cost nothing, so
// resolving improves health without erasing history.
func RecomputeHealth(d *Decision) {
	score := 100
	for _, f := range d.Findings {
		if f.Status == "Resolved" {
			continue
		}
		score -= severityWeight[f.Severity]
	}
	for _, a := range d.Assumptions {
		if a.Status == "Invalidated" {
			score -= 10
		}
	}
	if score < 0 {
		score = 0
	}
	switch {
	case score >= 80:
		d.Health = "Healthy"
	case score >= 60:
		d.Health = "Watch"
	case score >= 40:
		d.Health = "At Risk"
	case score >= 20:
		d.Health = "Broken"
	default:
		d.Health = "Critical"
	}
	d.HealthScore = score
}

// AppendEvidence attaches newly discovered evidence links to an existing
// decision — used when discovery re-finds proof for a registered decision.
// It never modifies the approved decision content; only evidence and the
// audit trail grow. Links already present (same type+label+detail) are
// skipped so re-syncs stay idempotent.
func (s *Service) AppendEvidence(ctx context.Context, idOrRef string, links []EvidenceLink) error {
	if len(links) == 0 {
		return nil
	}
	d, err := s.Get(ctx, idOrRef)
	if err != nil {
		return err
	}
	seen := make(map[string]bool, len(d.Evidence))
	for _, e := range d.Evidence {
		seen[strings.ToLower(e.Type+"|"+e.Label+"|"+e.Detail)] = true
	}
	var fresh []EvidenceLink
	for _, l := range links {
		k := strings.ToLower(l.Type + "|" + l.Label + "|" + l.Detail)
		if !seen[k] {
			seen[k] = true
			fresh = append(fresh, l)
		}
	}
	if len(fresh) == 0 {
		return nil
	}
	entry := HistoryEntry{
		Date:   nowDate(),
		Type:   "discovery",
		Label:  "New evidence discovered",
		Detail: fmt.Sprintf("%d supporting reference(s) added from Jira sync", len(fresh)),
	}
	return s.repo.AppendEvidence(ctx, d.ID, fresh, entry)
}

// SetFindingStatus updates the status of a finding embedded in a decision
// and appends a history entry to that decision's audit trail.
func (s *Service) SetFindingStatus(ctx context.Context, findingID, status string) (*Finding, error) {
	switch status {
	case "New", "Acknowledged", "Snoozed", "Resolved":
	default:
		return nil, fmt.Errorf("invalid finding status %q", status)
	}
	all, err := s.repo.FindAll(ctx)
	if err != nil {
		return nil, err
	}
	for i := range all {
		d := &all[i]
		for j := range d.Findings {
			if d.Findings[j].ID != findingID {
				continue
			}
			d.Findings[j].Status = status
			if status == "Resolved" && d.Findings[j].ResolvedAt == "" {
				d.Findings[j].ResolvedAt = time.Now().UTC().Format(time.RFC3339)
			}
			RecomputeHealth(d)
			entry := HistoryEntry{
				Date:   nowDate(),
				Type:   "finding",
				Label:  "Finding " + strings.ToLower(status),
				Detail: d.Findings[j].Title,
			}
			d.History = append(d.History, entry)
			if err := s.repo.SetFindingsHealth(ctx, d.ID, d.Findings, d.Health, d.HealthScore); err != nil {
				return nil, err
			}
			if err := s.repo.AppendHistory(ctx, d.ID, entry); err != nil {
				return nil, err
			}
			util.Info("finding status updated", "finding", findingID, "status", status, "decision", d.ID)
			return &d.Findings[j], nil
		}
	}
	return nil, ErrFindingNotFound
}
