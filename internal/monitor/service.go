package monitor

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"go.mongodb.org/mongo-driver/bson/primitive"

	"tripwireserver/internal/decisions"
	"tripwireserver/internal/tenants"
	"tripwireserver/internal/util"
)

// DecisionStore is the slice of decisions.Repository the monitor needs.
// *decisions.Repository satisfies it; tests substitute a fake.
type DecisionStore interface {
	FindAllByTenant(ctx context.Context, tenantID string) ([]decisions.Decision, error)
	FindByIDByTenant(ctx context.Context, tenantID, id string) (*decisions.Decision, error)
	FindByIDOrReferenceByTenant(ctx context.Context, tenantID, idOrRef string) (*decisions.Decision, error)
	ApplyEvaluation(ctx context.Context, tenantID, decisionID string, d *decisions.Decision, history []decisions.HistoryEntry) error
}

// EvidenceSource supplies the stored Jira snapshots the evaluator reads.
// Implemented by an adapter over discovery.synced_issues in main.go.
type EvidenceSource interface {
	Snapshots(ctx context.Context, tenantID string) ([]IssueSnapshot, error)
}

// Mailer queues alert emails. Implemented by notify.QueueNotifier — jobs
// are persisted durably and delivered asynchronously by the notify worker,
// so evaluation never blocks on SMTP. tenantID is passed explicitly for the
// queue's tenant scoping + idempotency key.
type Mailer interface {
	SendAlert(ctx context.Context, tenantID, to string, finding *decisions.Finding, decisionTitle, tripwireName, kind string) error
}

// TenantLookup resolves a tenant's notification preferences.
type TenantLookup interface {
	FindByID(ctx context.Context, id string) (*tenants.Tenant, error)
}

// Service is the central monitoring engine: it evaluates tripwires against
// stored evidence, maintains findings, health and notifications.
type Service struct {
	decisions DecisionStore
	states    *StateRepository
	evidence  EvidenceSource
	ai        Generator
	mailer    Mailer
	tenants   TenantLookup
	now       func() time.Time // injectable for tests
	// evalLocks serializes EvaluateTenant per tenant — the scheduler, the
	// post-sync hook and the post-confirm hook can all fire at once, and
	// concurrent runs could double-create findings for the same violation.
	evalLocks sync.Map // tenantID → *sync.Mutex
}

// NewService wires the monitor. evidence/mailer/tenants may be nil — the
// engine degrades to Unknown verdicts / no email rather than failing.
func NewService(d DecisionStore, states *StateRepository, ev EvidenceSource, ai Generator, mailer Mailer, tl TenantLookup) *Service {
	return &Service{
		decisions: d, states: states, evidence: ev, ai: ai,
		mailer: mailer, tenants: tl, now: time.Now,
	}
}

// SetClock overrides the clock — tests only.
func (s *Service) SetClock(now func() time.Time) { s.now = now }

// severityRank orders severities for escalation detection.
func severityRank(sev string) int {
	switch sev {
	case "Critical":
		return 4
	case "High":
		return 3
	case "Medium":
		return 2
	case "Low":
		return 1
	}
	return 0
}

// activeFinding returns the non-Resolved finding produced by this tripwire,
// or nil. This is the dedup anchor — at most one exists per tripwire.
func activeFinding(d *decisions.Decision, twID string) *decisions.Finding {
	for i := range d.Findings {
		f := &d.Findings[i]
		if f.TripwireID == twID && f.Status != "Resolved" {
			return f
		}
	}
	return nil
}

// findingToEvidenceLink converts engine evidence refs to the decision
// domain's evidence-link shape (Jira issue + quote).
func findingToEvidenceLink(ev []EvidenceRef) []decisions.EvidenceLink {
	out := make([]decisions.EvidenceLink, 0, len(ev))
	for _, e := range ev {
		label := e.IssueKey
		if label == "" {
			label = "evidence"
		}
		out = append(out, decisions.EvidenceLink{
			Type:   "jira",
			Label:  label,
			Detail: e.Quote,
		})
	}
	return out
}

// applyResult folds one EvalResult into the decision document: tripwire
// bookkeeping, finding create/update/resolve, health recompute, history.
// Returns (changed, notifyKind) — notifyKind is "created"|"escalated"|
// "resolved"|"" for the email step.
func (s *Service) applyResult(ctx context.Context, d *decisions.Decision, twIdx int, res *EvalResult, history *[]decisions.HistoryEntry) (bool, string, *decisions.Finding) {
	tw := &d.Tripwires[twIdx]
	now := s.now().UTC()
	tw.LastEvaluatedAt = now.Format(time.RFC3339)
	tw.NextEvaluationAt = now.Add(5 * time.Minute).Format(time.RFC3339)
	tw.LastChecked = humanAgo(now)

	switch res.Outcome {
	case OutcomeViolated:
		tw.Status = "Fired"
		tw.LastResult = "Violated — " + res.Reason
		if f := activeFinding(d, tw.ID); f != nil {
			// Dedup: update the existing finding. Escalate severity + email
			// only when the new severity is strictly worse.
			if severityRank(res.Severity) > severityRank(f.Severity) {
				old := f.Severity
				f.Severity = res.Severity
				*history = append(*history, decisions.HistoryEntry{
					Date:   now.Format("2006-01-02"),
					Type:   "finding",
					Label:  "Finding severity escalated",
					Detail: fmt.Sprintf("%s: %s → %s", f.Title, old, res.Severity),
				})
				return true, "escalated", f
			}
			// Same violation seen again — refresh evidence, no new finding,
			// no email.
			f.Evidence = findingToEvidenceLink(res.Evidence)
			f.WhatHappened = res.Reason
			return true, "", nil
		}
		// New violation → new finding.
		f := decisions.Finding{
			ID:              "f-" + primitive.NewObjectID().Hex(),
			Title:           tw.Name,
			Description:     tw.Description,
			DecisionID:      d.ID,
			DecisionTitle:   d.Title,
			Severity:        res.Severity,
			Status:          "New",
			DetectedAt:      now.Format(time.RFC3339),
			WhatHappened:    res.Reason,
			WhyItMatters:    tw.Assumption,
			Evidence:        findingToEvidenceLink(res.Evidence),
			DetectionMethod: "tripwire-" + strings.ToLower(string(res.Outcome)),
			Recommendation:  "Review the decision and the evidence behind this violation.",
			TripwireID:      tw.ID,
			TripwireName:    tw.Name,
		}
		d.Findings = append(d.Findings, f)
		*history = append(*history, decisions.HistoryEntry{
			Date:   now.Format("2006-01-02"),
			Type:   "finding",
			Label:  "Tripwire fired: " + tw.Name,
			Detail: res.Reason,
		})
		return true, "created", &d.Findings[len(d.Findings)-1]

	case OutcomeHealthy:
		tw.Status = "Monitoring"
		tw.LastResult = "Healthy — " + res.Reason
		if f := activeFinding(d, tw.ID); f != nil {
			f.Status = "Resolved"
			f.ResolvedAt = now.Format(time.RFC3339)
			*history = append(*history, decisions.HistoryEntry{
				Date:   now.Format("2006-01-02"),
				Type:   "finding",
				Label:  "Finding resolved: " + f.Title,
				Detail: res.Reason,
			})
			return true, "resolved", f
		}
		return true, "", nil

	default: // Unknown
		tw.Status = "Monitoring"
		tw.LastResult = "Unknown — " + res.Reason
		return true, "", nil
	}
}

// decisionNotify carries the alert-email request produced by one evaluation
// pass on a decision (at most one per pass — the last fired tripwire wins,
// matching the previous inline behaviour).
type decisionNotify struct {
	kind     string
	finding  *decisions.Finding
	decision string
	tw       string
}

// decisionEvalOutcome is the per-decision result of one evaluation pass —
// the unit both EvaluateTenant (all decisions) and EvaluateDecision (one
// decision, used by the MCP evaluate_decision tool) aggregate from.
type decisionEvalOutcome struct {
	evaluated  int
	violated   int
	healthy    int
	unknown    int
	failed     int
	resolved   int
	created    int // findings created by Violated outcomes
	updated    int // findings escalated by Violated outcomes
	results    []TripwireResult
	notification *decisionNotify
}

// evaluateDecision runs every monitorable tripwire on ONE decision against
// the supplied evidence snapshots, applies results, persists the mutated
// decision once, and queues at most one alert email. This is the shared core
// of EvaluateTenant and EvaluateDecision — there is no second engine.
func (s *Service) evaluateDecision(ctx context.Context, tenantID string, d *decisions.Decision, snaps []IssueSnapshot) *decisionEvalOutcome {
	out := &decisionEvalOutcome{}
	changed := false
	var history []decisions.HistoryEntry

	for twIdx := range d.Tripwires {
		tw := d.Tripwires[twIdx]
		if tw.Status == "Paused" || tw.Status == "Resolved" {
			continue
		}
		res, err := Evaluate(ctx, s.ai, d, tw, snaps, s.now())
		if err != nil {
			util.Warn("tripwire evaluation failed", "tenant", tenantID, "tripwire", tw.ID, "error", err)
			out.failed++
			continue
		}
		out.evaluated++
		out.results = append(out.results, TripwireResult{
			Decision:   d.Title,
			Tripwire:   tw.Name,
			TripwireID: tw.ID,
			Outcome:    string(res.Outcome),
			Reason:     res.Reason,
		})
		switch res.Outcome {
		case OutcomeViolated:
			out.violated++
		case OutcomeHealthy:
			out.healthy++
		default:
			out.unknown++
		}
		ch, kind, f := s.applyResult(ctx, d, twIdx, res, &history)
		if !ch {
			continue
		}
		changed = true
		switch kind {
		case "created":
			out.created++
		case "escalated":
			out.updated++
		case "resolved":
			out.resolved++
		}
		if kind != "" && f != nil {
			out.notification = &decisionNotify{kind: kind, finding: f, decision: d.Title, tw: tw.Name}
		}
	}

	if !changed {
		return out
	}
	decisions.RecomputeHealth(d)
	// Health transitions are worth an audit entry.
	if len(history) > 0 {
		history = append(history, decisions.HistoryEntry{
			Date:   s.now().UTC().Format("2006-01-02"),
			Type:   "health",
			Label:  "Health recalculated",
			Detail: fmt.Sprintf("%s · score %d", d.Health, d.HealthScore),
		})
	}
	if err := s.decisions.ApplyEvaluation(ctx, tenantID, d.ID, d, history); err != nil {
		util.Error("failed to persist evaluation", "tenant", tenantID, "decision", d.ID, "error", err)
		out.failed++
		return out
	}
	// Ensure scheduler state exists for tripwires that predate it.
	if s.states != nil {
		for _, tw := range d.Tripwires {
			_ = s.states.EnsureState(ctx, TripwireState{
				TenantID: tenantID, TripwireID: tw.ID, DecisionID: d.ID,
			})
		}
	}
	// Email last — delivery failure must never lose the persisted result.
	if out.notification != nil {
		n := out.notification
		s.sendNotification(ctx, tenantID, n.kind, n.finding, n.decision, n.tw)
	}
	return out
}

// EvaluateTenant runs every monitorable tripwire for one tenant against the
// tenant's stored evidence, then persists each changed decision once.
// Per-decision failures are logged and skipped — one bad decision never
// stops the tenant's remaining evaluations.
func (s *Service) EvaluateTenant(ctx context.Context, tenantID string) (*EvalSummary, error) {
	lockAny, _ := s.evalLocks.LoadOrStore(tenantID, &sync.Mutex{})
	lock := lockAny.(*sync.Mutex)
	lock.Lock()
	defer lock.Unlock()

	sum := &EvalSummary{TenantID: tenantID}

	all, err := s.decisions.FindAllByTenant(ctx, tenantID)
	if err != nil {
		return nil, fmt.Errorf("loading decisions: %w", err)
	}
	snaps, err := s.loadSnapshots(ctx, tenantID)
	if err != nil {
		util.Warn("evidence load failed — evaluating without snapshots", "tenant", tenantID, "error", err)
	}

	for i := range all {
		out := s.evaluateDecision(ctx, tenantID, &all[i], snaps)
		sum.Evaluated += out.evaluated
		sum.Violated += out.violated
		sum.Healthy += out.healthy
		sum.Unknown += out.unknown
		sum.Failed += out.failed
		sum.Resolved += out.resolved
		sum.Results = append(sum.Results, out.results...)
	}
	return sum, nil
}

// ErrDecisionNotFound is returned by EvaluateDecision when the id/reference
// doesn't match a decision in the caller's tenant.
var ErrDecisionNotFound = errors.New("decision not found")

// EvaluateDecision runs the same engine as EvaluateTenant but scoped to a
// single decision — the backing implementation for the MCP
// evaluate_decision tool. The decision is resolved by internal id OR
// human-facing reference and must belong to tenantID; a miss is
// ErrDecisionNotFound, never cross-tenant data.
func (s *Service) EvaluateDecision(ctx context.Context, tenantID, idOrRef string) (*EvalSummary, error) {
	lockAny, _ := s.evalLocks.LoadOrStore(tenantID, &sync.Mutex{})
	lock := lockAny.(*sync.Mutex)
	lock.Lock()
	defer lock.Unlock()

	d, err := s.decisions.FindByIDOrReferenceByTenant(ctx, tenantID, idOrRef)
	if err != nil {
		return nil, fmt.Errorf("loading decision: %w", err)
	}
	if d == nil {
		return nil, ErrDecisionNotFound
	}
	snaps, err := s.loadSnapshots(ctx, tenantID)
	if err != nil {
		util.Warn("evidence load failed — evaluating without snapshots", "tenant", tenantID, "error", err)
	}
	out := s.evaluateDecision(ctx, tenantID, d, snaps)
	sum := &EvalSummary{
		TenantID:         tenantID,
		DecisionID:       d.ID,
		Evaluated:        out.evaluated,
		Violated:         out.violated,
		Healthy:          out.healthy,
		Unknown:          out.unknown,
		Failed:           out.failed,
		Resolved:         out.resolved,
		FindingsCreated:  out.created,
		FindingsUpdated:  out.updated,
		Results:          out.results,
	}
	return sum, nil
}

// loadSnapshots fetches the tenant's stored Jira evidence, degrading to nil
// (Unknown-leaning evaluation) when the evidence source is unavailable.
func (s *Service) loadSnapshots(ctx context.Context, tenantID string) ([]IssueSnapshot, error) {
	if s.evidence == nil {
		return nil, nil
	}
	return s.evidence.Snapshots(ctx, tenantID)
}

// sendNotification delivers the alert email when the tenant has a notify
// address configured. All failures are logged, never propagated.
func (s *Service) sendNotification(ctx context.Context, tenantID, kind string, f *decisions.Finding, decisionTitle, twName string) {
	if s.mailer == nil || s.tenants == nil || f == nil {
		return
	}
	t, err := s.tenants.FindByID(ctx, tenantID)
	if err != nil || t == nil || t.NotifyEmail == "" {
		return
	}
	if kind == "resolved" && !t.NotifyResolved {
		return
	}
	if err := s.mailer.SendAlert(ctx, tenantID, t.NotifyEmail, f, decisionTitle, twName, kind); err != nil {
		util.Warn("alert email failed", "tenant", tenantID, "finding", f.ID, "error", err)
	}
}

// EvaluateManual is the manual "Evaluate All Tripwires" path — same engine,
// same tenant scoping (ctx carries the caller's tenant).
func (s *Service) EvaluateManual(ctx context.Context) (*EvalSummary, error) {
	tid, err := tenants.Require(ctx)
	if err != nil {
		return nil, err
	}
	return s.EvaluateTenant(ctx, tid)
}

// RunScheduler is the central background loop: every interval it claims due
// tripwire states across ALL tenants and evaluates each inside its own
// tenant context. One ticker for the whole deployment — never per-tenant.
// ClaimDue's atomic lock makes this safe across restarts and replicas;
// per-item failures are isolated.
func (s *Service) RunScheduler(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = 5 * time.Minute
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	util.Info("monitor scheduler started", "interval", interval.String())
	for {
		select {
		case <-ctx.Done():
			util.Info("monitor scheduler stopped")
			return
		case <-ticker.C:
			s.tick(ctx)
		}
	}
}

// tick performs one scheduling pass: claim due states, group by tenant,
// evaluate each tenant once (all its claimed tripwires inside one pass).
func (s *Service) tick(ctx context.Context) {
	if s.states == nil {
		return
	}
	now := s.now()
	claimed, err := s.states.ClaimDue(ctx, now, 2*time.Minute, 200)
	if err != nil {
		util.Error("scheduler claim failed", "error", err)
		return
	}
	// Group claimed tripwires by tenant — EvaluateTenant covers all of a
	// tenant's tripwires anyway, so dedupe tenants.
	tenantsSeen := map[string]bool{}
	for _, st := range claimed {
		if tenantsSeen[st.TenantID] {
			continue
		}
		tenantsSeen[st.TenantID] = true
		tctx := tenants.WithTenant(ctx, st.TenantID)
		sum, err := s.EvaluateTenant(tctx, st.TenantID)
		if err != nil {
			util.Error("scheduled evaluation failed", "tenant", st.TenantID, "error", err)
			for _, c := range claimed {
				if c.TenantID == st.TenantID {
					s.states.ReleaseLock(ctx, c.ID)
				}
			}
			continue
		}
		util.Info("scheduled evaluation complete", "tenant", st.TenantID,
			"evaluated", sum.Evaluated, "violated", sum.Violated,
			"resolved", sum.Resolved, "unknown", sum.Unknown, "failed", sum.Failed)
		// Record results for every claimed state of this tenant.
		next := now.Add(5 * time.Minute)
		for _, c := range claimed {
			if c.TenantID == st.TenantID {
				outcome := ""
				if c.LastOutcome != "" {
					outcome = c.LastOutcome
				}
				_ = s.states.RecordResult(ctx, c.ID, now, next, outcome)
			}
		}
	}
}

// humanAgo renders a compact relative timestamp for LastChecked display.
func humanAgo(t time.Time) string {
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%d min ago", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%d hr ago", int(d.Hours()))
	default:
		return fmt.Sprintf("%d days ago", int(d.Hours()/24))
	}
}
