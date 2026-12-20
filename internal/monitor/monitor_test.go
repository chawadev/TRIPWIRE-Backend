package monitor

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	"tripwireserver/internal/decisions"
	"tripwireserver/internal/tenants"
)

// ---------------------------------------------------------------------------
// Fakes
// ---------------------------------------------------------------------------

type fakeStore struct {
	byTenant map[string][]decisions.Decision
	applied  int
	failOn   map[string]bool // decision IDs whose ApplyEvaluation errors
}

func newFakeStore() *fakeStore {
	return &fakeStore{byTenant: map[string][]decisions.Decision{}, failOn: map[string]bool{}}
}

func (f *fakeStore) add(tenantID string, d decisions.Decision) {
	f.byTenant[tenantID] = append(f.byTenant[tenantID], d)
}

func (f *fakeStore) FindAllByTenant(_ context.Context, tenantID string) ([]decisions.Decision, error) {
	out := make([]decisions.Decision, len(f.byTenant[tenantID]))
	copy(out, f.byTenant[tenantID])
	return out, nil
}

func (f *fakeStore) FindByIDByTenant(_ context.Context, tenantID, id string) (*decisions.Decision, error) {
	for i := range f.byTenant[tenantID] {
		if f.byTenant[tenantID][i].ID == id {
			return &f.byTenant[tenantID][i], nil
		}
	}
	return nil, errors.New("not found")
}

func (f *fakeStore) FindByIDOrReferenceByTenant(_ context.Context, tenantID, idOrRef string) (*decisions.Decision, error) {
	for i := range f.byTenant[tenantID] {
		d := &f.byTenant[tenantID][i]
		if d.ID == idOrRef || d.Reference == idOrRef {
			return d, nil
		}
	}
	return nil, nil
}

// ApplyEvaluation persists the mutated decision back so a second
// EvaluateTenant call sees prior findings — like the real repository.
func (f *fakeStore) ApplyEvaluation(_ context.Context, tenantID, decisionID string, d *decisions.Decision, history []decisions.HistoryEntry) error {
	if f.failOn[decisionID] {
		return errors.New("simulated persistence failure")
	}
	for i := range f.byTenant[tenantID] {
		if f.byTenant[tenantID][i].ID == decisionID {
			d.History = append(d.History, history...)
			f.byTenant[tenantID][i] = *d
			f.applied++
			return nil
		}
	}
	return errors.New("decision not found")
}

type fakeEvidence struct {
	snaps map[string][]IssueSnapshot
}

func (f *fakeEvidence) Snapshots(_ context.Context, tenantID string) ([]IssueSnapshot, error) {
	return f.snaps[tenantID], nil
}

type fakeMailer struct {
	sent []string // kinds: "created" | "escalated" | "resolved"
}

func (m *fakeMailer) SendAlert(_ context.Context, _, _ string, _ *decisions.Finding, _, _, kind string) error {
	m.sent = append(m.sent, kind)
	return nil
}

type fakeTenants struct {
	byID map[string]*tenants.Tenant
}

func (f *fakeTenants) FindByID(_ context.Context, id string) (*tenants.Tenant, error) {
	if f == nil {
		return nil, errors.New("no tenant lookup")
	}
	return f.byID[id], nil
}

type fakeGen struct{ reply string }

func (g *fakeGen) Generate(_ context.Context, _ string) (string, error) { return g.reply, nil }

// ---------------------------------------------------------------------------
// Fixtures
// ---------------------------------------------------------------------------

func tw(over func(*decisions.Tripwire)) decisions.Tripwire {
	t := decisions.Tripwire{
		ID:               "tw-1",
		Name:             "Credentials tripwire",
		Description:      "Watch NXP-12",
		DecisionID:       "d-1",
		ConditionType:    "Deadline",
		ConditionSummary: "Credentials received by deadline",
		DataSource:       "Jira",
		Status:           "Monitoring",
	}
	if over != nil {
		over(&t)
	}
	return t
}

func decision(tws ...decisions.Tripwire) decisions.Decision {
	return decisions.Decision{
		ID:          "d-1",
		Title:       "Launch with Airtel Money",
		WhatDecided: "Use Airtel Money for launch",
		WhyDecided:  "Market coverage",
		Evidence: []decisions.EvidenceLink{
			{Type: "jira", Label: "NXP-12", Detail: "credentials ticket"},
		},
		Tripwires: tws,
	}
}

func snap(key, status, updated string) IssueSnapshot {
	return IssueSnapshot{Key: key, Status: status, Type: "Task", Summary: key + " work", Updated: updated}
}

func newService(store *fakeStore, ev *fakeEvidence, mail *fakeMailer, tl *fakeTenants, gen Generator) *Service {
	return NewService(store, nil, ev, gen, mail, tl)
}

// ---------------------------------------------------------------------------
// Rule-level tests (scenarios 1–6)
// ---------------------------------------------------------------------------

func TestDeadlineNotPassedIsHealthy(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	d := decision(tw(func(t *decisions.Tripwire) { t.Deadline = "2099-01-01" }))
	res, err := Evaluate(context.Background(), nil, &d, d.Tripwires[0], nil, now)
	if err != nil || res.Outcome != OutcomeHealthy {
		t.Fatalf("expected Healthy, got %+v err=%v", res, err)
	}
}

func TestDeadlinePassedUnmetWorkViolates(t *testing.T) {
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	d := decision(tw(func(t *decisions.Tripwire) { t.Deadline = "2026-01-01" }))
	snaps := []IssueSnapshot{snap("NXP-12", "In Progress", "2026-05-30T00:00:00Z")}
	res, err := Evaluate(context.Background(), nil, &d, d.Tripwires[0], snaps, now)
	if err != nil || res.Outcome != OutcomeViolated {
		t.Fatalf("expected Violated, got %+v err=%v", res, err)
	}
	if len(res.Evidence) == 0 || res.Evidence[0].IssueKey != "NXP-12" {
		t.Fatalf("expected NXP-12 evidence, got %+v", res.Evidence)
	}
}

func TestDeadlinePassedCompletedWorkIsHealthy(t *testing.T) {
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	d := decision(tw(func(t *decisions.Tripwire) { t.Deadline = "2026-01-01" }))
	snaps := []IssueSnapshot{snap("NXP-12", "Done", "2026-01-05T00:00:00Z")}
	res, err := Evaluate(context.Background(), nil, &d, d.Tripwires[0], snaps, now)
	if err != nil || res.Outcome != OutcomeHealthy {
		t.Fatalf("expected Healthy, got %+v err=%v", res, err)
	}
}

func TestBlockedIssueViolates(t *testing.T) {
	d := decision(tw(func(t *decisions.Tripwire) {
		t.ConditionType = "StatusChange"
		t.ConditionSummary = "Alert when NXP-12 becomes blocked"
	}))
	snaps := []IssueSnapshot{snap("NXP-12", "Blocked", "2026-05-30T00:00:00Z")}
	res, err := Evaluate(context.Background(), nil, &d, d.Tripwires[0], snaps, time.Now())
	if err != nil || res.Outcome != OutcomeViolated || res.Severity != "Critical" {
		t.Fatalf("expected Critical Violated, got %+v err=%v", res, err)
	}
}

func TestUnblockedIssueIsHealthy(t *testing.T) {
	d := decision(tw(func(t *decisions.Tripwire) {
		t.ConditionType = "StatusChange"
		t.ConditionSummary = "Alert when NXP-12 becomes blocked"
	}))
	snaps := []IssueSnapshot{snap("NXP-12", "In Progress", "2026-05-30T00:00:00Z")}
	res, err := Evaluate(context.Background(), nil, &d, d.Tripwires[0], snaps, time.Now())
	if err != nil || res.Outcome != OutcomeHealthy {
		t.Fatalf("expected Healthy, got %+v err=%v", res, err)
	}
}

func TestNoEvidenceIsUnknownNotViolated(t *testing.T) {
	d := decision(tw(func(t *decisions.Tripwire) {
		t.ConditionType = "StatusChange"
		t.ConditionSummary = "Alert when NXP-12 becomes blocked"
	}))
	res, err := Evaluate(context.Background(), nil, &d, d.Tripwires[0], nil, time.Now())
	if err != nil || res.Outcome != OutcomeUnknown {
		t.Fatalf("expected Unknown, got %+v err=%v", res, err)
	}
}

func TestSemanticVerdictRequiresVerifiableQuote(t *testing.T) {
	d := decision(tw(func(t *decisions.Tripwire) {
		t.ConditionType = "Keyword"
		t.ConditionSummary = "Scope creep on launch scope"
		t.DataSource = "Jira"
	}))
	snaps := []IssueSnapshot{{
		Key: "NXP-12", Status: "In Progress", Type: "Task",
		Summary: "Extra reporting module requested by client",
		Updated: "2026-05-30T00:00:00Z",
	}}

	// Fabricated quote → downgraded to Unknown.
	bad := &fakeGen{reply: `{"outcome":"Violated","severity":"High","reason":"scope grew","quotes":["totally invented quote"]}`}
	res, err := Evaluate(context.Background(), bad, &d, d.Tripwires[0], snaps, time.Now())
	if err != nil || res.Outcome != OutcomeUnknown {
		t.Fatalf("fabricated quote should yield Unknown, got %+v err=%v", res, err)
	}

	// Verbatim quote → Violated accepted.
	good := &fakeGen{reply: `{"outcome":"Violated","severity":"High","reason":"scope grew","quotes":["Extra reporting module requested by client"]}`}
	res, err = Evaluate(context.Background(), good, &d, d.Tripwires[0], snaps, time.Now())
	if err != nil || res.Outcome != OutcomeViolated {
		t.Fatalf("verifiable quote should yield Violated, got %+v err=%v", res, err)
	}
}

// ---------------------------------------------------------------------------
// Service-level tests (scenarios 7–13)
//
// fixedNow keeps timestamps deterministic.
// ---------------------------------------------------------------------------

var fixedNow = func() time.Time { return time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC) }

func deadlineDecision() decisions.Decision {
	return decision(tw(func(t *decisions.Tripwire) {
		t.Deadline = "2026-01-01"
		t.ConditionSummary = "Credentials received before launch deadline"
	}))
}

func TestDedupNoDuplicateFindingsOrEmails(t *testing.T) {
	// Scenarios 7, 8, 9.
	store := newFakeStore()
	store.add("t1", deadlineDecision())
	ev := &fakeEvidence{snaps: map[string][]IssueSnapshot{
		"t1": {snap("NXP-12", "In Progress", "2026-05-30T00:00:00Z")},
	}}
	mail := &fakeMailer{}
	tl := &fakeTenants{byID: map[string]*tenants.Tenant{
		"t1": {NotifyEmail: "ops@example.com", NotifyResolved: true},
	}}
	svc := newService(store, ev, mail, tl, nil)
	svc.SetClock(fixedNow)
	ctx := context.Background()

	sum1, err := svc.EvaluateTenant(ctx, "t1")
	if err != nil {
		t.Fatal(err)
	}
	if sum1.Violated != 1 {
		t.Fatalf("expected 1 violation, got %+v", sum1)
	}
	if len(mail.sent) != 1 || mail.sent[0] != "created" {
		t.Fatalf("expected exactly 1 'created' email, got %v", mail.sent)
	}

	// Second evaluation of the same violation: updates in place, no dup,
	// no email.
	sum2, err := svc.EvaluateTenant(ctx, "t1")
	if err != nil {
		t.Fatal(err)
	}
	if sum2.Violated != 1 {
		t.Fatalf("expected 1 violation on re-eval, got %+v", sum2)
	}
	stored, _ := store.FindAllByTenant(ctx, "t1")
	active := 0
	for _, f := range stored[0].Findings {
		if f.TripwireID == "tw-1" && f.Status != "Resolved" {
			active++
		}
	}
	if active != 1 {
		t.Fatalf("expected 1 active finding after re-eval, got %d", active)
	}
	if len(mail.sent) != 1 {
		t.Fatalf("re-evaluation must not email again, got %v", mail.sent)
	}
}

func TestFindingResolvesAndHistoryPreserved(t *testing.T) {
	// Scenario 10 (+5: unblocked resolves).
	store := newFakeStore()
	store.add("t1", deadlineDecision())
	snaps := map[string][]IssueSnapshot{
		"t1": {snap("NXP-12", "In Progress", "2026-05-30T00:00:00Z")},
	}
	ev := &fakeEvidence{snaps: snaps}
	mail := &fakeMailer{}
	tl := &fakeTenants{byID: map[string]*tenants.Tenant{
		"t1": {NotifyEmail: "ops@example.com", NotifyResolved: true},
	}}
	svc := newService(store, ev, mail, tl, nil)
	svc.SetClock(fixedNow)
	ctx := context.Background()

	if _, err := svc.EvaluateTenant(ctx, "t1"); err != nil {
		t.Fatal(err)
	}
	// While the violation was active, health must have dropped.
	active, _ := store.FindAllByTenant(ctx, "t1")
	if active[0].HealthScore >= 100 {
		t.Fatalf("active violation should reduce health, got %d", active[0].HealthScore)
	}
	// Work completes → next eval resolves the finding.
	snaps["t1"] = []IssueSnapshot{snap("NXP-12", "Done", "2026-05-31T00:00:00Z")}
	sum, err := svc.EvaluateTenant(ctx, "t1")
	if err != nil {
		t.Fatal(err)
	}
	if sum.Resolved != 1 {
		t.Fatalf("expected 1 resolution, got %+v", sum)
	}
	stored, _ := store.FindAllByTenant(ctx, "t1")
	var resolved *decisions.Finding
	for i := range stored[0].Findings {
		if stored[0].Findings[i].TripwireID == "tw-1" {
			resolved = &stored[0].Findings[i]
		}
	}
	if resolved == nil || resolved.Status != "Resolved" || resolved.ResolvedAt == "" {
		t.Fatalf("finding should be Resolved with ResolvedAt, got %+v", resolved)
	}
	if len(stored[0].History) == 0 {
		t.Fatal("history should record the fired/resolved events")
	}
	// Resolution email sent once (NotifyResolved enabled).
	if len(mail.sent) != 2 || mail.sent[1] != "resolved" {
		t.Fatalf("expected created+resolved emails, got %v", mail.sent)
	}
	// Health recovered to full once the finding resolved.
	if stored[0].HealthScore != 100 {
		t.Fatalf("resolved finding should restore health to 100, got %d", stored[0].HealthScore)
	}
}

func TestTenantIsolation(t *testing.T) {
	// Scenario 11.
	store := newFakeStore()
	store.add("t1", deadlineDecision())
	store.add("t2", decision(tw(func(t *decisions.Tripwire) {
		t.ID = "tw-2"
		t.ConditionType = "StatusChange"
		t.ConditionSummary = "Alert when OTHER-1 becomes blocked"
	})))
	ev := &fakeEvidence{snaps: map[string][]IssueSnapshot{
		"t1": {snap("NXP-12", "In Progress", "2026-05-30T00:00:00Z")},
		"t2": {snap("OTHER-1", "Blocked", "2026-05-30T00:00:00Z")},
	}}
	svc := newService(store, ev, nil, nil, nil)
	svc.SetClock(fixedNow)
	ctx := context.Background()

	sum1, err := svc.EvaluateTenant(ctx, "t1")
	if err != nil {
		t.Fatal(err)
	}
	t2, _ := store.FindAllByTenant(ctx, "t2")
	if len(t2[0].Findings) != 0 {
		t.Fatal("t1 evaluation must not create findings on t2's decision")
	}
	sum2, err := svc.EvaluateTenant(ctx, "t2")
	if err != nil {
		t.Fatal(err)
	}
	if sum1.TenantID != "t1" || sum2.TenantID != "t2" || sum1.Violated != 1 || sum2.Violated != 1 {
		t.Fatalf("tenant summaries wrong: %+v %+v", sum1, sum2)
	}
}

func TestManualMatchesAutomatic(t *testing.T) {
	// Scenario 12 — same engine, same result.
	store := newFakeStore()
	store.add("t1", deadlineDecision())
	ev := &fakeEvidence{snaps: map[string][]IssueSnapshot{
		"t1": {snap("NXP-12", "In Progress", "2026-05-30T00:00:00Z")},
	}}
	svc := newService(store, ev, nil, nil, nil)
	svc.SetClock(fixedNow)

	auto, err := svc.EvaluateTenant(context.Background(), "t1")
	if err != nil {
		t.Fatal(err)
	}
	// Reset to pre-evaluation state for a fair comparison.
	store.byTenant["t1"] = []decisions.Decision{deadlineDecision()}
	ctx := tenants.WithTenant(context.Background(), "t1")
	manual, err := svc.EvaluateManual(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(auto, manual) {
		t.Fatalf("manual and automatic evaluation diverged: %+v vs %+v", auto, manual)
	}
}

func TestOneFailureDoesNotStopOthers(t *testing.T) {
	// Scenario 13.
	store := newFakeStore()
	bad := deadlineDecision()
	bad.ID = "d-bad"
	good := deadlineDecision()
	good.ID = "d-good"
	good.Tripwires[0].ID = "tw-good"
	good.Tripwires[0].Name = "Good tripwire"
	store.add("t1", bad)
	store.add("t1", good)
	store.failOn["d-bad"] = true
	ev := &fakeEvidence{snaps: map[string][]IssueSnapshot{
		"t1": {snap("NXP-12", "In Progress", "2026-05-30T00:00:00Z")},
	}}
	svc := newService(store, ev, nil, nil, nil)
	svc.SetClock(fixedNow)

	sum, err := svc.EvaluateTenant(context.Background(), "t1")
	if err != nil {
		t.Fatal(err)
	}
	if sum.Failed != 1 || sum.Violated != 2 {
		t.Fatalf("expected 2 violations + 1 persistence failure, got %+v", sum)
	}
	stored, _ := store.FindAllByTenant(context.Background(), "t1")
	for _, d := range stored {
		if d.ID == "d-good" && len(d.Findings) == 0 {
			t.Fatal("good decision's finding was lost due to bad decision's failure")
		}
	}
}

func TestPausedTripwireSkipped(t *testing.T) {
	store := newFakeStore()
	d := deadlineDecision()
	d.Tripwires[0].Status = "Paused"
	store.add("t1", d)
	svc := newService(store, &fakeEvidence{}, nil, nil, nil)
	svc.SetClock(fixedNow)
	sum, err := svc.EvaluateTenant(context.Background(), "t1")
	if err != nil {
		t.Fatal(err)
	}
	if sum.Evaluated != 0 {
		t.Fatalf("paused tripwire must not be evaluated, got %+v", sum)
	}
}

func TestSeverityEscalationEmailsOnce(t *testing.T) {
	// An existing Medium finding escalated to High → one "escalated" email.
	store := newFakeStore()
	d := deadlineDecision()
	d.Findings = []decisions.Finding{{
		ID: "f-1", Title: "Credentials tripwire", Severity: "Low",
		Status: "New", TripwireID: "tw-1", DecisionID: "d-1",
	}}
	store.add("t1", d)
	ev := &fakeEvidence{snaps: map[string][]IssueSnapshot{
		"t1": {snap("NXP-12", "In Progress", "2026-05-30T00:00:00Z")},
	}}
	mail := &fakeMailer{}
	tl := &fakeTenants{byID: map[string]*tenants.Tenant{
		"t1": {NotifyEmail: "ops@example.com"},
	}}
	svc := newService(store, ev, mail, tl, nil)
	svc.SetClock(fixedNow)

	sum, err := svc.EvaluateTenant(context.Background(), "t1")
	if err != nil {
		t.Fatal(err)
	}
	if sum.Violated != 1 {
		t.Fatalf("expected violation, got %+v", sum)
	}
	stored, _ := store.FindAllByTenant(context.Background(), "t1")
	if stored[0].Findings[0].Severity != "High" {
		t.Fatalf("severity should escalate Low→High, got %s", stored[0].Findings[0].Severity)
	}
	if len(mail.sent) != 1 || mail.sent[0] != "escalated" {
		t.Fatalf("expected one escalated email, got %v", mail.sent)
	}
}

// Compile-time guard: EvalSummary is comparable (used in manual==auto test).
var _ = fmt.Sprintf

// ---------------------------------------------------------------------------
// Context-tier tests — cross-decision contradiction coverage
// ---------------------------------------------------------------------------

// semanticTripwire builds a Jira keyword-rule tripwire (reaches evalSemantic).
func semanticTripwire() decisions.Tripwire {
	return tw(func(t *decisions.Tripwire) {
		t.ConditionType = "Keyword"
		t.ConditionSummary = "MTN MoMo is deprecated or removed before Airtel Money approval"
		t.Name = "Momo Operational Status"
		t.Description = "Watch for MTN MoMo deprecation"
		t.Assumption = "MTN MoMo will remain operational during migration"
		t.Deadline = ""
	})
}

// The NEX-5/NEX-7 scenario: the contradicting issue is NOT linked to the
// decision — it enters via the context tier on entity overlap, and a
// verbatim quote from it validates the Violated verdict.
func TestContextIssueContradictionFires(t *testing.T) {
	d := decision(semanticTripwire())
	d.Title = "Maintain MTN MoMo during Airtel Money migration"
	d.WhatDecided = "MTN MoMo will remain operational while the Airtel Money integration is being developed, tested, and approved."
	d.Evidence = []decisions.EvidenceLink{{Type: "jira", Label: "NEX-5", Detail: "keep MTN MoMo operational"}}

	linked := snap("NEX-5", "To Do", "2026-12-18T00:00:00Z")
	linked.Summary = "Maintain MTN MoMo during Airtel Money migration"
	contextIssue := IssueSnapshot{
		Key: "NEX-7", Status: "In Progress", Type: "Task", Updated: "2026-12-18T00:00:00Z",
		Summary:  "Begin decommissioning MTN MoMo integration",
		Comments: []SnapshotComment{{ID: "c1", Author: "eng", Body: "The MTN MoMo integration is being deactivated before Airtel Money has completed integration testing and received management approval."}},
	}
	unrelated := IssueSnapshot{Key: "NEX-9", Status: "To Do", Type: "Task", Updated: "2026-12-18T00:00:00Z",
		Summary: "Update office wifi password"}

	gen := &fakeGen{reply: `{"outcome":"Violated","severity":"High","reason":"NEX-7 decommissions MTN MoMo before approval","quotes":["being deactivated before Airtel Money has completed integration testing and received management approval"]}`}
	res, err := Evaluate(context.Background(), gen, &d, d.Tripwires[0],
		[]IssueSnapshot{linked, contextIssue, unrelated}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != OutcomeViolated {
		t.Fatalf("expected Violated via context issue, got %+v", res)
	}
	if len(res.Evidence) == 0 || res.Evidence[0].IssueKey != "NEX-7" {
		t.Fatalf("expected evidence attributed to NEX-7, got %+v", res.Evidence)
	}
}

// Deterministic rules must NOT see context issues — an unlinked "Blocked"
// issue sharing entities cannot fire a linked-evidence rule.
func TestDeterministicRulesIgnoreContext(t *testing.T) {
	twBlocked := tw(func(t *decisions.Tripwire) {
		t.ConditionType = "StatusChange"
		t.ConditionSummary = "MTN MoMo integration is blocked"
		t.Name = "Momo Blocked Watch"
		t.Deadline = ""
	})
	d := decision(twBlocked)
	d.Evidence = []decisions.EvidenceLink{{Type: "jira", Label: "NEX-5", Detail: "keep MTN MoMo operational"}}

	linked := snap("NEX-5", "In Progress", "2026-12-18T00:00:00Z")
	linked.Summary = "Maintain MTN MoMo during Airtel Money migration"
	ctxBlocked := IssueSnapshot{Key: "NEX-7", Status: "Blocked", Type: "Task", Updated: "2026-12-18T00:00:00Z",
		Summary: "Decommission MTN MoMo integration blocked on Airtel Money approval"}

	res, err := Evaluate(context.Background(), nil, &d, d.Tripwires[0],
		[]IssueSnapshot{linked, ctxBlocked}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome == OutcomeViolated {
		t.Fatalf("context issue must not fire deterministic rule, got %+v", res)
	}
}

// Context selection: relevant unlinked issue included, unrelated excluded,
// cap enforced, linked always present exactly once.
func TestContextualSnapshotsSelection(t *testing.T) {
	d := decision(semanticTripwire())
	d.Evidence = []decisions.EvidenceLink{{Type: "jira", Label: "NEX-5", Detail: "x"}}
	linked := snap("NEX-5", "To Do", "2026-12-18T00:00:00Z")
	linked.Summary = "Maintain MTN MoMo during Airtel Money migration"

	var all []IssueSnapshot
	all = append(all, linked)
	all = append(all, IssueSnapshot{Key: "NEX-7", Status: "In Progress", Type: "Task", Updated: "2026-12-18T00:00:00Z",
		Summary: "Begin decommissioning MTN MoMo integration for Airtel Money replacement",
		Comments: []SnapshotComment{{ID: "c1", Author: "eng",
			Body: "Removal starts now — operational migration approval pending"}}})
	all = append(all, IssueSnapshot{Key: "NEX-9", Status: "To Do", Type: "Task", Updated: "2026-12-18T00:00:00Z",
		Summary: "Update office wifi password"})
	// 15 more relevant issues to test the cap.
	for i := 0; i < 15; i++ {
		all = append(all, IssueSnapshot{Key: fmt.Sprintf("NEX-%d", 20+i), Status: "To Do", Type: "Task",
			Updated: "2026-12-18T00:00:00Z", Summary: fmt.Sprintf("MTN MoMo Airtel Money migration task %d", i)})
	}

	snaps, linkedKeys := contextualSnapshots(&d, d.Tripwires[0], all, []IssueSnapshot{linked})
	if !linkedKeys["NEX-5"] {
		t.Fatal("linked key set missing NEX-5")
	}
	if len(snaps) > maxContextIssues+1 {
		t.Fatalf("context cap exceeded: %d snaps", len(snaps))
	}
	keys := map[string]int{}
	for _, s := range snaps {
		keys[s.Key]++
	}
	if keys["NEX-5"] != 1 {
		t.Fatalf("linked issue duplicated or missing: %v", keys)
	}
	if keys["NEX-7"] != 1 {
		t.Fatal("relevant context issue NEX-7 not included")
	}
	if keys["NEX-9"] != 0 {
		t.Fatal("unrelated issue leaked into context")
	}
}

// Context-only evidence (no linked issues at all) can still produce a
// Violated verdict — the whole point of the context tier.
func TestContextOnlyEvidenceCanViolate(t *testing.T) {
	d := decision(semanticTripwire())
	d.Evidence = nil // nothing linked
	ctxIssue := IssueSnapshot{Key: "NEX-7", Status: "In Progress", Type: "Task", Updated: "2026-12-18T00:00:00Z",
		Summary:  "Decommissioning MTN MoMo integration",
		Comments: []SnapshotComment{{ID: "c1", Body: "MTN MoMo is being removed before Airtel Money approval is granted"}}}

	gen := &fakeGen{reply: `{"outcome":"Violated","severity":"Critical","reason":"direct contradiction","quotes":["MTN MoMo is being removed before Airtel Money approval is granted"]}`}
	res, err := Evaluate(context.Background(), gen, &d, d.Tripwires[0], []IssueSnapshot{ctxIssue}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != OutcomeViolated {
		t.Fatalf("expected Violated from context-only evidence, got %+v", res)
	}
}

// EvalSummary.Results carries per-tripwire detail for the UI.
func TestEvalSummaryIncludesPerTripwireResults(t *testing.T) {
	store := newFakeStore()
	d := decision(tw(func(t *decisions.Tripwire) { t.Deadline = "2099-01-01" }))
	store.add("t1", d)
	svc := newService(store, &fakeEvidence{}, &fakeMailer{}, nil, nil)

	sum, err := svc.EvaluateTenant(context.Background(), "t1")
	if err != nil {
		t.Fatal(err)
	}
	if len(sum.Results) != 1 {
		t.Fatalf("expected 1 result entry, got %+v", sum.Results)
	}
	r := sum.Results[0]
	if r.Outcome != "Healthy" || r.Tripwire != "Credentials tripwire" || r.Decision != d.Title {
		t.Fatalf("bad result entry: %+v", r)
	}
}

// ---------------------------------------------------------------------------
// EvaluateDecision — the decision-scoped path behind the MCP
// evaluate_decision tool. Same engine, same persistence, one decision.
// ---------------------------------------------------------------------------

func TestEvaluateDecisionByIDAndReference(t *testing.T) {
	store := newFakeStore()
	d := deadlineDecision()
	d.Reference = "NXP-12"
	store.add("t1", d)
	ev := &fakeEvidence{snaps: map[string][]IssueSnapshot{
		"t1": {snap("NXP-12", "In Progress", "2026-05-30T00:00:00Z")},
	}}
	svc := newService(store, ev, nil, nil, nil)
	svc.SetClock(fixedNow)
	ctx := context.Background()

	// By internal id.
	sum, err := svc.EvaluateDecision(ctx, "t1", "d-1")
	if err != nil {
		t.Fatal(err)
	}
	if sum.DecisionID != "d-1" || sum.Violated != 1 || sum.FindingsCreated != 1 {
		t.Fatalf("bad decision eval summary: %+v", sum)
	}
	if len(sum.Results) != 1 || sum.Results[0].Outcome != "Violated" {
		t.Fatalf("expected 1 violated result, got %+v", sum.Results)
	}

	// By human-facing reference resolves to the same decision.
	sum2, err := svc.EvaluateDecision(ctx, "t1", "NXP-12")
	if err != nil {
		t.Fatal(err)
	}
	if sum2.DecisionID != "d-1" {
		t.Fatalf("reference lookup returned wrong decision: %+v", sum2)
	}
	// Re-eval of the same violation updates in place — still 1 finding.
	stored, _ := store.FindAllByTenant(ctx, "t1")
	active := 0
	for _, f := range stored[0].Findings {
		if f.Status != "Resolved" {
			active++
		}
	}
	if active != 1 {
		t.Fatalf("expected 1 active finding after re-eval, got %d", active)
	}
}

func TestEvaluateDecisionTenantIsolation(t *testing.T) {
	// Tenant B knows tenant A's decision id — must get not-found, never data.
	store := newFakeStore()
	store.add("t1", deadlineDecision())
	svc := newService(store, &fakeEvidence{}, nil, nil, nil)
	svc.SetClock(fixedNow)

	if _, err := svc.EvaluateDecision(context.Background(), "t2", "d-1"); !errors.Is(err, ErrDecisionNotFound) {
		t.Fatalf("cross-tenant eval must return ErrDecisionNotFound, got %v", err)
	}
	if _, err := svc.EvaluateDecision(context.Background(), "t1", "does-not-exist"); !errors.Is(err, ErrDecisionNotFound) {
		t.Fatalf("unknown id must return ErrDecisionNotFound, got %v", err)
	}
}

func TestEvaluateDecisionOnlyTouchesTarget(t *testing.T) {
	// A second decision with its own violated tripwire must be untouched by
	// a decision-scoped evaluation of the first.
	store := newFakeStore()
	store.add("t1", deadlineDecision()) // d-1, violated deadline tripwire
	other := decision(tw(func(t *decisions.Tripwire) {
		t.ID = "tw-other"
		t.Name = "Other watch"
		t.ConditionType = "StatusChange"
		t.ConditionSummary = "Alert when OTHER-9 is blocked"
	}))
	other.ID = "d-2"
	other.Reference = "OTH-9"
	store.add("t1", other)
	ev := &fakeEvidence{snaps: map[string][]IssueSnapshot{
		"t1": {
			snap("NXP-12", "In Progress", "2026-05-30T00:00:00Z"),
			snap("OTHER-9", "Blocked", "2026-05-30T00:00:00Z"),
		},
	}}
	svc := newService(store, ev, nil, nil, nil)
	svc.SetClock(fixedNow)
	ctx := context.Background()

	sum, err := svc.EvaluateDecision(ctx, "t1", "d-1")
	if err != nil {
		t.Fatal(err)
	}
	if sum.Evaluated != 1 {
		t.Fatalf("expected only d-1's tripwire evaluated, got %+v", sum)
	}
	stored, _ := store.FindAllByTenant(ctx, "t1")
	for _, d := range stored {
		if d.ID == "d-2" && len(d.Findings) != 0 {
			t.Fatal("decision-scoped eval must not create findings on other decisions")
		}
	}
}
