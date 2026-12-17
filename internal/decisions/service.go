package decisions

import (
	"context"
	"errors"
	"fmt"
	"strings"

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
		Project:      "General",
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
