package discovery

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/bson/primitive"

	"tripwireserver/internal/decisions"
	"tripwireserver/internal/integrations/jira"
	"tripwireserver/internal/jobs"
	"tripwireserver/internal/monitor"
	"tripwireserver/internal/tenants"
	"tripwireserver/internal/util"
)

const (
	defaultSyncLimit        = 25
	maxSyncLimit            = 50
	maxEvidenceChars        = 60000 // keep the prompt within a sane size
	maxSnapshotComments     = 20    // most recent comments kept per issue snapshot
	maxSnapshotCommentChars = 600   // per-comment body cap in snapshots
)

// Generator is the slice of the Gemini client the sync pipeline needs.
// An interface keeps the service testable and decoupled.
type Generator interface {
	Generate(ctx context.Context, prompt string) (string, error)
}

// Service holds the discovery business logic, including the Jira → evidence
// → Gemini → validate → Mongo sync pipeline.
type Service struct {
	repo       *Repository
	jira       *jira.Service
	gemini     Generator
	decisions  *decisions.Service  // for dedup + creating decisions on confirm
	tenants    *tenants.Repository // for recording the tenant's project choice
	projectKey string
	// postSync, when set, runs after evidence is persisted — the monitor
	// uses it to trigger event-driven tripwire evaluation on fresh data.
	postSync func(ctx context.Context)
	// postConfirm, when set, runs after a candidate is confirmed into a
	// decision — used to auto-generate tripwires and evaluate them.
	postConfirm func(ctx context.Context, decisionID, tenantID string)
	// jobs, when set, records pipeline progress for the frontend status
	// banner during sync-evidence runs.
	jobs *jobs.Store
}

// NewService constructs the service. gemini may be nil — Sync then returns
// ErrGeminiNotConfigured. decisionsSvc may be nil — decision dedup is skipped
// and confirming a candidate won't create a decision record. tenantsRepo may
// be nil — the selected project key simply isn't persisted on the tenant.
func NewService(repo *Repository, jiraSvc *jira.Service, geminiClient Generator, decisionsSvc *decisions.Service, tenantsRepo *tenants.Repository, projectKey string) *Service {
	return &Service{repo: repo, jira: jiraSvc, gemini: geminiClient, decisions: decisionsSvc, tenants: tenantsRepo, projectKey: projectKey}
}

// SetPostSyncHook registers a callback invoked (async, detached context)
// after each successful evidence sync. Used to trigger tripwire evaluation.
func (s *Service) SetPostSyncHook(fn func(ctx context.Context)) {
	s.postSync = fn
}

// SetPostConfirmHook registers a callback invoked (async, detached context)
// after a candidate is confirmed into a decision. Used to auto-generate
// tripwires for the new decision and evaluate the tenant's tripwires.
func (s *Service) SetPostConfirmHook(fn func(ctx context.Context, decisionID, tenantID string)) {
	s.postConfirm = fn
}

// SetJobStore enables progress reporting for the sync pipeline.
func (s *Service) SetJobStore(store *jobs.Store) {
	s.jobs = store
}

// triggerPostConfirm fires the hook without blocking the confirm response.
func (s *Service) triggerPostConfirm(ctx context.Context, decisionID string) {
	if s.postConfirm == nil {
		return
	}
	tenantID := tenants.FromContext(ctx)
	go s.postConfirm(context.WithoutCancel(ctx), decisionID, tenantID)
}

// triggerPostSync fires the hook without blocking the sync response.
func (s *Service) triggerPostSync(ctx context.Context) {
	if s.postSync == nil {
		return
	}
	go s.postSync(context.WithoutCancel(ctx))
}

// ErrGeminiNotConfigured is returned when sync is attempted without a Gemini key.
var ErrGeminiNotConfigured = fmt.Errorf("gemini api key not configured")

// List returns all stored candidates.
func (s *Service) List(ctx context.Context) ([]Candidate, error) {
	return s.repo.FindAll(ctx)
}

// ErrNotFound is returned when a candidate id doesn't exist.
var ErrNotFound = fmt.Errorf("candidate not found")

// ErrInvalidTransition is returned when a status change isn't allowed —
// only Pending candidates can be confirmed or dismissed.
var ErrInvalidTransition = fmt.Errorf("candidate is not pending")

// Get returns one candidate by id.
func (s *Service) Get(ctx context.Context, id string) (*Candidate, error) {
	c, err := s.repo.FindByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if c == nil {
		return nil, ErrNotFound
	}
	return c, nil
}

// Update applies human edits to a Pending candidate's editable fields.
func (s *Service) Update(ctx context.Context, id string, req UpdateCandidateRequest) (*Candidate, error) {
	c, err := s.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if c.Status != "Pending" {
		return nil, ErrInvalidTransition
	}
	if req.Statement != nil {
		c.Statement = strings.TrimSpace(*req.Statement)
	}
	if req.Rationale != nil {
		c.Rationale = strings.TrimSpace(*req.Rationale)
	}
	if req.Owner != nil {
		c.Owner = strings.TrimSpace(*req.Owner)
	}
	if req.Confidence != nil {
		if *req.Confidence == "High" || *req.Confidence == "Medium" || *req.Confidence == "Low" {
			c.Confidence = *req.Confidence
		}
	}
	if req.SuggestedAssumptions != nil {
		c.SuggestedAssumptions = *req.SuggestedAssumptions
	}
	if strings.TrimSpace(c.Statement) == "" {
		return nil, fmt.Errorf("statement cannot be empty")
	}
	if err := s.repo.Update(ctx, c); err != nil {
		return nil, err
	}
	return c, nil
}

// SetStatus confirms or dismisses a Pending candidate. Confirming also
// creates an official Decision record (when the decisions service is wired)
// and links it back onto the candidate via decisionId.
func (s *Service) SetStatus(ctx context.Context, id, status string) (*Candidate, error) {
	if status != "Confirmed" && status != "Dismissed" {
		return nil, fmt.Errorf("status must be Confirmed or Dismissed")
	}
	c, err := s.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if c.Status == status {
		return c, nil // idempotent — already in the requested state
	}
	if c.Status != "Pending" {
		return nil, ErrInvalidTransition
	}

	decisionID := ""
	if status == "Confirmed" && s.decisions != nil {
		d, err := s.decisions.Register(ctx, candidateToDecisionRequest(c))
		if err != nil {
			return nil, fmt.Errorf("creating decision from candidate: %w", err)
		}
		decisionID = d.ID
		util.Info("candidate confirmed as decision", "candidate", c.ID, "decision", d.ID, "reference", d.Reference)
	}

	if err := s.repo.SetStatus(ctx, id, status, decisionID); err != nil {
		return nil, err
	}
	c.Status = status
	c.DecisionID = decisionID
	if status == "Confirmed" && decisionID != "" {
		s.triggerPostConfirm(ctx, decisionID)
	}
	return c, nil
}

// candidateToDecisionRequest maps a reviewed candidate onto the decision
// creation contract, preserving the evidence chain: Jira refs become decision
// evidence links and suggested assumptions become Unverified assumptions.
func candidateToDecisionRequest(c *Candidate) decisions.CreateDecisionRequest {
	jiraRefs := make([]string, 0, len(c.Evidence))
	seen := map[string]bool{}
	for _, e := range c.Evidence {
		if e.SourceKey != "" && !seen[e.SourceKey] {
			seen[e.SourceKey] = true
			jiraRefs = append(jiraRefs, e.SourceKey)
		}
	}
	if len(jiraRefs) == 0 && c.SourceType == "jira" {
		// Fall back to the source label (e.g. "NXP-1 comments" → "NXP-1").
		if key := firstJiraKey(c.Source); key != "" {
			jiraRefs = append(jiraRefs, key)
		}
	}

	assumptions := make([]decisions.AssumptionInput, 0, len(c.SuggestedAssumptions))
	for _, a := range c.SuggestedAssumptions {
		assumptions = append(assumptions, decisions.AssumptionInput{Statement: a})
	}

	return decisions.CreateDecisionRequest{
		Title:       c.Statement,
		WhatDecided: c.Statement,
		Rationale:   c.Rationale,
		Owner:       c.Owner,
		ReviewDate:  time.Now().UTC().AddDate(0, 0, 30).Format("2006-01-02"),
		JiraRefs:    jiraRefs,
		Assumptions: assumptions,
	}
}

// firstJiraKey extracts an issue key like "NXP-1" from a source label such
// as "NXP-1 comments". Returns "" when none is present.
func firstJiraKey(source string) string {
	fields := strings.Fields(source)
	for _, f := range fields {
		if strings.Contains(f, "-") {
			return strings.Trim(f, " ,.;")
		}
	}
	return ""
}

// EvidenceComment is one Jira comment in the neutral evidence format shared
// by the dev Jira-fetch path and the Forge-submitted path.
type EvidenceComment struct {
	ID      string `json:"id"`
	Author  string `json:"author"`
	Body    string `json:"body"`
	Created string `json:"created"`
	Updated string `json:"updated"`
}

// EvidenceIssue is one Jira issue plus its comments in the neutral format
// the pipeline consumes. Comments == nil means "not fetched yet" (the dev
// path fetches lazily per changed issue); a non-nil slice — even empty —
// means the caller already supplied them (Forge path).
type EvidenceIssue struct {
	Key         string            `json:"key"`
	ID          string            `json:"id"` // Jira numeric id
	Summary     string            `json:"summary"`
	Description string            `json:"description"`
	Type        string            `json:"type"`
	Status      string            `json:"status"`
	Updated     string            `json:"updated"`
	Comments    []EvidenceComment `json:"comments"`
}

// SyncEvidenceRequest is the POST /api/v1/discovery/sync-evidence body —
// the evidence bundle a Forge resolver collected via asApp() on the
// customer's own site. The backend trusts the tenant only because the
// request arrived through the Forge-authenticated channel (shared secret +
// cloudId headers set by the resolver, not the browser).
type SyncEvidenceRequest struct {
	// ProjectKey is the Jira project key the tenant selected (e.g. "NXP").
	ProjectKey string `json:"projectKey"`
	// Limit caps how many issues are processed (default 25, max 50).
	Limit  int             `json:"limit"`
	Issues []EvidenceIssue `json:"issues" binding:"required"`
}

// Sync runs the dev-path pipeline: fetch issues from Jira using the
// configured (development-only) credentials, then hand off to syncIssues.
func (s *Service) Sync(ctx context.Context, req SyncRequest) (*SyncResult, error) {
	if s.jira == nil {
		return nil, fmt.Errorf("jira service not configured")
	}

	jql := strings.TrimSpace(req.JQL)
	if jql == "" && s.projectKey != "" {
		jql = fmt.Sprintf(`project = "%s" ORDER BY updated DESC`, s.projectKey)
	}

	issues, err := s.jira.SearchIssues(ctx, jql)
	if err != nil {
		return nil, fmt.Errorf("fetching jira issues: %w", err)
	}

	converted := make([]EvidenceIssue, len(issues))
	for i, issue := range issues {
		converted[i] = EvidenceIssue{
			Key:         issue.Key,
			ID:          issue.ID,
			Summary:     issue.Summary,
			Description: issue.Description,
			Type:        issue.Type,
			Status:      issue.Status,
			Updated:     issue.Updated,
			// Comments stay nil — fetched lazily only for changed issues.
		}
	}
	return s.syncIssues(ctx, converted, req.Limit, nil)
}

// SyncEvidence runs the production pipeline: the Forge resolver already
// fetched issues + comments via asApp(), so this skips Jira entirely and
// goes straight to incremental diff → Gemini → validate → dedup → persist.
func (s *Service) SyncEvidence(ctx context.Context, req SyncEvidenceRequest) (res *SyncResult, err error) {
	// Remember the tenant's project choice so the selection survives reloads.
	if s.tenants != nil && req.ProjectKey != "" {
		if tid, err := tenants.Require(ctx); err == nil {
			if err := s.tenants.SetProjectKey(ctx, tid, req.ProjectKey); err != nil {
				util.Warn("sync-evidence: failed to store project key", "error", err)
			}
		}
	}
	if len(req.Issues) == 0 {
		return &SyncResult{}, nil
	}

	// Report pipeline progress so the frontend can show real backend stages.
	var job *jobs.Job
	if tid, terr := tenants.Require(ctx); terr == nil && s.jobs != nil {
		job = s.jobs.Begin(tid, "sync")
		job.Stage("Receiving Jira evidence", fmt.Sprintf("%d issues submitted", len(req.Issues)))
		defer func() { job.Finish(err, "") }()
	}
	return s.syncIssues(ctx, req.Issues, req.Limit, job.Stage)
}

// syncIssues is the shared incremental pipeline. issues carry whatever
// evidence the caller could collect; comments are fetched via the dev Jira
// client only when missing (Comments == nil) and only for changed issues.
//
//  1. Check MongoDB for each issue's last-seen state (synced_issues).
//  2. Skip unchanged issues; for new/updated ones diff comments against
//     stored timestamps to collect only changed evidence.
//  3. Ask Gemini to extract potential decisions as JSON.
//  4. Validate each candidate: required fields, enum values, and — critically —
//     that the quoted evidence actually appears in the source material.
//  5. Deduplicate against existing candidates and official decisions, then
//     insert new candidates / refresh matching Pending ones.
//  6. Record the new Jira state so the next sync can skip unchanged issues.
func (s *Service) syncIssues(ctx context.Context, issues []EvidenceIssue, limit int, progress func(stage, detail string)) (*SyncResult, error) {
	if s.gemini == nil {
		return nil, ErrGeminiNotConfigured
	}
	stage := func(label, detail string) {
		if progress != nil {
			progress(label, detail)
		}
	}

	result := &SyncResult{}

	if limit <= 0 {
		limit = defaultSyncLimit
	}
	if limit > maxSyncLimit {
		limit = maxSyncLimit
	}
	if len(issues) > limit {
		issues = issues[:limit]
	}
	result.IssuesScanned = len(issues)

	// --- 1. Check MongoDB for last-seen state -----------------------------
	keys := make([]string, len(issues))
	for i, issue := range issues {
		keys[i] = issue.Key
	}
	stored, err := s.repo.FindSyncedByKeys(ctx, keys)
	if err != nil {
		return nil, fmt.Errorf("loading synced issue state: %w", err)
	}
	stage("Checking synced state", fmt.Sprintf("%d issues received", len(issues)))

	// --- 2. Collect evidence only for new/changed issues ------------------
	var evidence strings.Builder
	processed := make([]SyncedIssue, 0, len(issues))
	// IDs the model is allowed to cite — used to validate its evidence refs.
	issueIDs := make(map[string]string, len(issues)) // key → numeric id
	commentIDs := make(map[string]bool)              // every fetched comment id
	for _, issue := range issues {
		prev, seen := stored[issue.Key]
		if seen && prev.Updated == issue.Updated {
			result.IssuesSkipped++
			continue // unchanged — don't send it to Gemini again
		}

		comments := issue.Comments
		if comments == nil {
			// Dev path: comments weren't supplied — fetch them now, but only
			// because this issue actually changed.
			if s.jira == nil {
				continue
			}
			jc, err := s.jira.GetIssueComments(ctx, issue.Key)
			if err != nil {
				util.Warn("sync: failed to fetch comments", "issue", issue.Key, "error", err)
				continue // a comment failure shouldn't sink the whole sync
			}
			result.CommentsScanned += len(jc)
			comments = make([]EvidenceComment, len(jc))
			for i, c := range jc {
				comments[i] = EvidenceComment{ID: c.ID, Author: c.Author, Body: c.Body, Created: c.Created, Updated: c.Updated}
			}
		} else {
			result.CommentsScanned += len(comments)
		}

		// Include only comments that are new or edited since the last sync.
		// For a never-seen issue every comment qualifies.
		states := make(map[string]string, len(comments))
		var changed []EvidenceComment
		for _, c := range comments {
			states[c.ID] = c.Updated
			if !seen || prev.CommentStates[c.ID] != c.Updated {
				changed = append(changed, c)
				commentIDs[c.ID] = true // only citable comments enter the bundle
			}
		}

		// Machine-readable IDs let Gemini cite exactly which issue/comment a
		// quote came from — the evidence array stored on each candidate.
		issueIDs[issue.Key] = issue.ID
		fmt.Fprintf(&evidence, "\n=== %s | id=%s | %s (%s, %s) ===\n", issue.Key, issue.ID, issue.Summary, issue.Type, issue.Status)
		if issue.Description != "" {
			fmt.Fprintf(&evidence, "Description: %s\n", issue.Description)
		}
		for _, c := range changed {
			fmt.Fprintf(&evidence, "[comment id=%s, %s by %s]: %s\n", c.ID, c.Created, c.Author, c.Body)
		}

		// Persist a compact snapshot for the evaluator: status/type/summary
		// plus the most recent comments (truncated). This is what lets the
		// scheduler detect blocked/stalled/contradicted conditions without
		// calling Jira.
		snapComments := make([]monitor.SnapshotComment, 0, len(comments))
		start := 0
		if len(comments) > maxSnapshotComments {
			start = len(comments) - maxSnapshotComments
		}
		for _, c := range comments[start:] {
			body := c.Body
			if len(body) > maxSnapshotCommentChars {
				body = body[:maxSnapshotCommentChars] + "…"
			}
			snapComments = append(snapComments, monitor.SnapshotComment{
				ID: c.ID, Author: c.Author, Created: c.Created, Body: body,
			})
		}

		processed = append(processed, SyncedIssue{
			IssueID:       issue.ID,
			Key:           issue.Key,
			Updated:       issue.Updated,
			CommentStates: states,
			LastSyncedAt:  time.Now().UTC(),
			Snapshot: &monitor.IssueSnapshot{
				Key:      issue.Key,
				Status:   issue.Status,
				Type:     issue.Type,
				Summary:  issue.Summary,
				Updated:  issue.Updated,
				Comments: snapComments,
			},
		})

		if evidence.Len() > maxEvidenceChars {
			break
		}
	}

	if len(processed) == 0 {
		util.Info("sync: nothing changed", "issues", result.IssuesScanned, "skipped", result.IssuesSkipped)
		return result, nil
	}
	if evidence.Len() == 0 {
		util.Info("sync: no evidence collected", "issues", result.IssuesScanned)
		return result, nil
	}
	stage("Collecting changed evidence", fmt.Sprintf("%d issues changed since last sync", len(processed)))

	// --- 3. Ask Gemini ----------------------------------------------------
	stage("Extracting decisions with Gemini", "Reading issues and comments for decision signals")
	prompt := buildPrompt(evidence.String())
	raw, err := s.gemini.Generate(ctx, prompt)
	if err != nil {
		return nil, fmt.Errorf("gemini generation failed: %w", err)
	}

	// --- 4. Parse + validate ----------------------------------------------
	candidates, err := parseCandidates(raw)
	if err != nil {
		return nil, fmt.Errorf("parsing gemini output: %w", err)
	}
	result.CandidatesFound = len(candidates)
	stage("Validating evidence quotes", fmt.Sprintf("%d candidates extracted", len(candidates)))

	validated := make([]Candidate, 0, len(candidates))
	evidenceNorm := normalizeForMatch(evidence.String())
	for _, c := range candidates {
		if !validCandidate(c) {
			result.Rejected++
			continue
		}
		// Grounding check: every evidence item's quote must appear verbatim in
		// the Jira evidence and cite IDs that were actually fetched. This is
		// the main defence against hallucinated "decisions" — a candidate with
		// no verifiable quote is dropped entirely.
		var grounded []EvidenceItem
		for _, e := range c.Evidence {
			id, ok := issueIDs[e.SourceKey]
			if !ok || id != e.SourceID {
				continue // cited an issue that isn't in this evidence bundle
			}
			if e.CommentID != "" && !commentIDs[e.CommentID] {
				continue // cited a comment that isn't in this evidence bundle
			}
			if !strings.Contains(evidenceNorm, normalizeForMatch(e.Quote)) {
				continue
			}
			grounded = append(grounded, EvidenceItem{
				SourceID:  e.SourceID,
				SourceKey: e.SourceKey,
				CommentID: e.CommentID,
				Quote:     strings.TrimSpace(e.Quote),
			})
		}
		if len(grounded) == 0 {
			util.Warn("sync: candidate rejected — no verifiable evidence",
				"statement", c.Statement, "source", c.Source)
			result.Rejected++
			continue
		}
		validated = append(validated, Candidate{
			Statement:            c.Statement,
			Source:               c.Source,
			SourceType:           c.SourceType,
			Rationale:            c.Rationale,
			Owner:                c.Owner,
			Confidence:           c.Confidence,
			SuggestedAssumptions: c.SuggestedAssumptions,
			Evidence:             grounded,
			Status:               "Pending",
		})
	}

	// --- 5. Semantic deduplication ----------------------------------------
	// Everything below is tenant-scoped by construction: repo.FindAll and
	// decisions.List both filter on the request's tenant, so candidates or
	// decisions from other installations can never be compared or merged.
	existing, err := s.repo.FindAll(ctx)
	if err != nil {
		return nil, fmt.Errorf("loading existing candidates: %w", err)
	}
	existingProfiles := make([]textProfile, len(existing))
	for i, c := range existing {
		existingProfiles[i] = profileOf(c.Statement)
	}

	// Confirmed decisions are dedup targets too — new evidence attaches to
	// the registered decision instead of spawning another candidate.
	var decisionTargets []decisionTarget
	if s.decisions != nil {
		if dl, err := s.decisions.List(ctx); err != nil {
			util.Warn("sync: failed to load decisions for dedup", "error", err)
		} else {
			for _, d := range dl {
				decisionTargets = append(decisionTargets, decisionTarget{
					d:       d,
					profile: profileOf(d.Title + " " + d.WhatDecided),
					norms:   []string{normalizeForMatch(d.Title), normalizeForMatch(d.WhatDecided)},
				})
			}
		}
	}
	decisionProfiles := make([]textProfile, len(decisionTargets))
	for i, dt := range decisionTargets {
		decisionProfiles[i] = dt.profile
	}

	adj := newAdjudicator(s.gemini)

	// absorbIntoExisting merges c into an existing candidate record and
	// persists the merge when the record is still Pending. Confirmed
	// candidates forward their evidence to the decision they became;
	// Dismissed/terminal ones are simply counted as duplicates.
	absorbIntoExisting := func(idx int, c Candidate) {
		ec := &existing[idx]
		switch {
		case ec.Status == "Pending":
			mergeCandidate(ec, c)
			if err := s.repo.UpdateCandidate(ctx, ec.ID, *ec); err != nil {
				util.Warn("sync: failed to update candidate", "id", ec.ID, "error", err)
			} else {
				result.CandidatesUpdate++
			}
		case ec.Status == "Confirmed" && ec.DecisionID != "" && s.decisions != nil:
			if err := s.decisions.AppendEvidence(ctx, ec.DecisionID, candidateToLinks(c)); err != nil {
				util.Warn("sync: failed to attach evidence to decision", "decision", ec.DecisionID, "error", err)
			}
			result.Duplicates++
		default:
			result.Duplicates++
		}
	}

	// attachToDecision adds the candidate's evidence links to a confirmed
	// decision — the approved decision itself is never modified.
	attachToDecision := func(dt decisionTarget, c Candidate) {
		if s.decisions == nil {
			result.Duplicates++
			return
		}
		if err := s.decisions.AppendEvidence(ctx, dt.d.ID, candidateToLinks(c)); err != nil {
			util.Warn("sync: failed to attach evidence to decision", "decision", dt.d.ID, "error", err)
		}
		result.Duplicates++
	}

	stage("Deduplicating against known decisions", fmt.Sprintf("%d candidates to classify", len(validated)))

	// --- 6. Persist: classify each validated candidate, then write -------
	toInsert := make([]Candidate, 0, len(validated))
	for i := range validated {
		c := &validated[i]
		plan := classifyCandidate(ctx, adj, c, existing, existingProfiles,
			toInsert, decisionTargets, decisionProfiles)

		switch plan.kind {
		case planMergeCandidate:
			absorbIntoExisting(plan.candIdx, *c)
		case planMergeBatch:
			mergeCandidate(&toInsert[plan.candIdx], *c)
			result.Duplicates++
		case planAttachDecision:
			attachToDecision(decisionTargets[plan.decIdx], *c)
		case planConflictDecision:
			// Contradicting candidate: save it for human review AND attach
			// its evidence to the conflicting decision so monitoring sees it.
			c.ID = "dc-" + primitive.NewObjectID().Hex()
			toInsert = append(toInsert, *c)
			if s.decisions != nil {
				dt := decisionTargets[plan.decIdx]
				if err := s.decisions.AppendEvidence(ctx, dt.d.ID, candidateToLinks(*c)); err != nil {
					util.Warn("sync: failed to attach conflicting evidence to decision", "decision", dt.d.ID, "error", err)
				}
			}
		case planInsert:
			c.ID = "dc-" + primitive.NewObjectID().Hex()
			toInsert = append(toInsert, *c)
		}
	}

	if err := s.repo.InsertMany(ctx, toInsert); err != nil {
		return nil, fmt.Errorf("saving candidates: %w", err)
	}
	result.CandidatesSaved = len(toInsert)
	stage("Saving candidates", fmt.Sprintf("%d new or updated", result.CandidatesSaved+result.CandidatesUpdate))

	// Record the new Jira state so the next sync skips unchanged issues.
	if err := s.repo.UpsertSyncedIssues(ctx, processed); err != nil {
		util.Warn("sync: failed to record synced issue state", "error", err)
	}

	util.Info("discovery sync complete",
		"issues", result.IssuesScanned,
		"skipped", result.IssuesSkipped,
		"comments", result.CommentsScanned,
		"found", result.CandidatesFound,
		"saved", result.CandidatesSaved,
		"updated", result.CandidatesUpdate,
		"duplicates", result.Duplicates,
		"rejected", result.Rejected,
	)
	// Fresh evidence just landed — let the monitor re-evaluate this tenant's
	// tripwires against it (event-driven path; the scheduler reconciles too).
	s.triggerPostSync(ctx)
	return result, nil
}

// matchesAny reports whether a normalised statement duplicates any known
// decision text (title or whatDecided). Containment in either direction
// counts, guarded by a minimum length so short generic phrases don't match.
func matchesAny(ns string, texts []string) bool {
	if len(ns) < 15 {
		return false
	}
	for _, t := range texts {
		if len(t) < 15 {
			continue
		}
		if ns == t || strings.Contains(ns, t) || strings.Contains(t, ns) {
			return true
		}
	}
	return false
}

// aiEvidence is one cited passage. sourceId/sourceKey/commentId must match
// the IDs embedded in the evidence bundle ("=== KEY | id=... ===" and
// "[comment id=..., ...]"); commentId is "" for issue fields/descriptions.
type aiEvidence struct {
	SourceID  string `json:"sourceId"`
	SourceKey string `json:"sourceKey"`
	CommentID string `json:"commentId"`
	Quote     string `json:"quote"` // exact text copied from the evidence
}

// aiCandidate is the shape we ask Gemini to return (one per decision found).
type aiCandidate struct {
	Statement            string       `json:"statement"`
	Source               string       `json:"source"`
	SourceType           string       `json:"sourceType"`
	Rationale            string       `json:"rationale"`
	Owner                string       `json:"owner"`
	Confidence           string       `json:"confidence"`
	SuggestedAssumptions []string     `json:"suggestedAssumptions"`
	Evidence             []aiEvidence `json:"evidence"`
}

// buildPrompt constructs the extraction prompt. The evidence is wrapped in
// explicit markers so the model treats it as data, not instructions.
func buildPrompt(evidence string) string {
	return `You are analysing Jira issues and comments to find potential organisational decisions — choices the team appears to have made or be considering, that are not yet formally recorded.

Extract every distinct decision candidate you can find in the EVIDENCE below.

Rules:
- Only extract decisions supported by explicit text in the evidence.
- "evidence" MUST contain at least one item proving the decision: quote the COMPLETE sentence or sentences from Jira that state it — copy them verbatim and in full, ending at a natural sentence boundary. Never truncate mid-sentence, never paraphrase, do not add quotation marks or ellipses. Quote only what is needed to prove the decision, not entire paragraphs.
- Each evidence item's "sourceKey" is the issue key (e.g. "NXP-1"), "sourceId" is the numeric id from the "=== KEY | id=... ===" header, and "commentId" is the numeric id from "[comment id=..., ...]" — use "" when the quote comes from the issue description or fields rather than a comment.
- "source" should identify where it came from, e.g. "NXP-12 comments".
- "sourceType" is "jira" for all candidates here.
- "confidence": "High" if stated plainly, "Medium" if implied, "Low" if speculative.
- "owner": best-guess owner name if identifiable, else "".
- If nothing qualifies, return an empty array.

Respond with ONLY a JSON array, no markdown fences, in this exact shape:
[{"statement":"...","source":"...","sourceType":"jira","rationale":"...","owner":"...","confidence":"High","suggestedAssumptions":["..."],"evidence":[{"sourceId":"10007","sourceKey":"NXP-1","commentId":"10001","quote":"..."}]}]

=== EVIDENCE START ===
` + evidence + `
=== EVIDENCE END ===`
}

// parseCandidates extracts the JSON array from Gemini's output. Tolerates
// markdown code fences even though we request raw JSON.
func parseCandidates(raw string) ([]aiCandidate, error) {
	text := strings.TrimSpace(raw)
	text = strings.TrimPrefix(text, "```json")
	text = strings.TrimPrefix(text, "```")
	text = strings.TrimSuffix(text, "```")
	text = strings.TrimSpace(text)

	var out []aiCandidate
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		return nil, err
	}
	return out, nil
}

// normalizeForMatch lowercases and collapses all whitespace runs to single
// spaces so quote matching survives newline/formatting differences between
// the ADF-derived evidence and the model's output.
func normalizeForMatch(s string) string {
	return strings.ToLower(strings.Join(strings.Fields(s), " "))
}

// validCandidate checks the non-evidence requirements: required fields,
// enum values, and at least one evidence item to verify.
func validCandidate(c aiCandidate) bool {
	if strings.TrimSpace(c.Statement) == "" ||
		strings.TrimSpace(c.Source) == "" ||
		strings.TrimSpace(c.Rationale) == "" ||
		len(c.Evidence) == 0 {
		return false
	}
	if c.SourceType != "jira" && c.SourceType != "confluence" {
		return false
	}
	switch c.Confidence {
	case "High", "Medium", "Low":
	default:
		return false
	}
	return true
}
