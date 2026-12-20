package discovery

import (
	"context"
	"strings"
	"testing"

	"tripwireserver/internal/decisions"
)

// fakeGen returns a canned adjudication verdict.
type fakeGen struct{ reply string }

func (g *fakeGen) Generate(_ context.Context, _ string) (string, error) { return g.reply, nil }

func cand(statement string, ev ...EvidenceItem) Candidate {
	return Candidate{
		Statement:  statement,
		Source:     "NXP-1",
		SourceType: "jira",
		Rationale:  "because reasons",
		Confidence: "Medium",
		Status:     "Pending",
		Evidence:   ev,
	}
}

func ev(key, comment, quote string) EvidenceItem {
	return EvidenceItem{SourceID: "1", SourceKey: key, CommentID: comment, Quote: quote}
}

func decisionTargetsOf(ds ...decisions.Decision) ([]decisionTarget, []textProfile) {
	targets := make([]decisionTarget, len(ds))
	profs := make([]textProfile, len(ds))
	for i, d := range ds {
		targets[i] = decisionTarget{
			d:       d,
			profile: profileOf(d.Title + " " + d.WhatDecided),
			norms:   []string{normalizeForMatch(d.Title), normalizeForMatch(d.WhatDecided)},
		}
		profs[i] = targets[i].profile
	}
	return targets, profs
}

func classify(c *Candidate, existing []Candidate, batch []Candidate, dts []decisionTarget, dprofs []textProfile, gen Generator) dedupPlan {
	return classifyCandidate(context.Background(), newAdjudicator(gen), c,
		existing, profilesOf(existing), batch, dts, dprofs)
}

// Scenario 1+2: the same decision worded differently — description vs
// comment phrasing — must collapse to one candidate.
func TestSameDecisionDifferentWordingMerges(t *testing.T) {
	existing := []Candidate{cand(
		"Nexora Technologies has decided to migrate its primary payment provider from MTN MoMo to Airtel Money for better transaction fees",
		ev("NXP-1", "", "Nexora Technologies has decided to migrate its primary payment provider from MTN MoMo to Airtel Money"),
	)}
	incoming := cand(
		"The team agreed to use Airtel Money as the primary payment provider for the product launch",
		ev("NXP-1", "10001", "The team has agreed to use Airtel Money as the primary payment provider"),
	)

	score, sharedEnt, _ := pairScore(incoming.Statement, existing[0].Statement)
	t.Logf("pair score=%.2f sharedEntity=%v", score, sharedEnt)

	// Mid-range similarity → Gemini adjudicates "same".
	gen := &fakeGen{reply: `{"verdict":"same","reason":"same provider migration"}`}
	plan := classify(&incoming, existing, nil, nil, nil, gen)
	if plan.kind != planMergeCandidate || plan.candIdx != 0 {
		t.Fatalf("expected merge into existing candidate, got %+v", plan)
	}
}

// Scenario 3: identical decision found in two different Jira issues —
// evidence from BOTH sources must survive the merge.
func TestMergePreservesBothIssueSources(t *testing.T) {
	dst := cand(
		"Migrate the payment provider from MTN MoMo to Airtel Money",
		ev("NXP-1", "", "decided to migrate its primary payment provider from MTN MoMo to Airtel Money"),
	)
	src := cand(
		"Switch primary payments to Airtel Money",
		ev("NXP-7", "55", "we will switch primary payments to Airtel Money"),
	)
	mergeCandidate(&dst, src)

	keys := map[string]bool{}
	for _, e := range dst.Evidence {
		keys[e.SourceKey] = true
	}
	if !keys["NXP-1"] || !keys["NXP-7"] {
		t.Fatalf("evidence from both issues must be preserved, got %+v", dst.Evidence)
	}
}

// Scenario 4: related but genuinely distinct decisions stay separate.
func TestDistinctDecisionsStaySeparate(t *testing.T) {
	existing := []Candidate{cand("Use Airtel Money as the primary payment provider for launch")}
	incoming := cand("Keep MTN MoMo operational until the Airtel Money migration completes")

	plan := classify(&incoming, existing, nil, nil, nil, nil)
	if plan.kind != planInsert {
		t.Fatalf("distinct decisions must not merge, got %+v", plan)
	}
}

// Scenario 5: evidence matching a confirmed decision attaches to it —
// no new candidate is produced.
func TestConfirmedDecisionGetsEvidenceNotCandidate(t *testing.T) {
	d := decisions.Decision{
		ID: "d-1", Title: "Migrate payments to Airtel Money",
		WhatDecided: "Switch the primary payment provider to Airtel Money",
		WhyDecided:  "Lower fees", Evidence: []decisions.EvidenceLink{},
	}
	dts, dprofs := decisionTargetsOf(d)
	incoming := cand(
		"Primary payment provider will be Airtel Money going forward",
		ev("NXP-3", "9", "primary payment provider will be Airtel Money"),
	)

	gen := &fakeGen{reply: `{"verdict":"same","reason":"same provider choice"}`}
	plan := classify(&incoming, nil, nil, dts, dprofs, gen)
	if plan.kind != planAttachDecision || plan.decIdx != 0 {
		t.Fatalf("expected attach-to-decision, got %+v", plan)
	}
	links := candidateToLinks(incoming)
	if len(links) != 1 || links[0].Type != "jira" || links[0].Label != "NXP-3 comment 9" {
		t.Fatalf("evidence links malformed: %+v", links)
	}
}

// Scenario 6: re-ingesting identical evidence is a no-op — merging the
// same items twice must not grow the evidence list.
func TestRepeatedSyncIsIdempotent(t *testing.T) {
	e1 := ev("NXP-1", "", "decided to migrate to Airtel Money")
	e2 := ev("NXP-1", "10001", "team agreed to use Airtel Money")
	dst := cand("Migrate payments to Airtel Money", e1)

	mergeCandidate(&dst, cand("Migrate payments to Airtel Money", e1, e2))
	first := len(dst.Evidence)
	mergeCandidate(&dst, cand("Migrate payments to Airtel Money", e1, e2))
	if len(dst.Evidence) != first {
		t.Fatalf("re-merge duplicated evidence: %d → %d", first, len(dst.Evidence))
	}
	if len(dst.Evidence) != 2 {
		t.Fatalf("expected 2 unique evidence items, got %d", len(dst.Evidence))
	}
}

// Scenario 7: tenant isolation is structural — classifyCandidate only ever
// sees the caller's tenant-scoped slices (repo.FindAll / decisions.List
// filter by tenant). Verify a candidate identical to another TENANT's
// record still inserts when that record isn't in this tenant's set.
func TestCrossTenantNeverMerges(t *testing.T) {
	// Tenant B's candidate exists but is NOT in tenant A's `existing` slice.
	otherTenant := []Candidate{cand("Use Airtel Money as the primary payment provider")}
	_ = otherTenant // belongs to tenant B — never passed to tenant A's classify

	incoming := cand("Use Airtel Money as the primary payment provider")
	plan := classify(&incoming, nil, nil, nil, nil, nil)
	if plan.kind != planInsert {
		t.Fatal("candidate must insert when no same-tenant match exists")
	}
}

// Scenario 8: distinct assumptions from merged candidates are all kept.
func TestMergePreservesDistinctAssumptions(t *testing.T) {
	dst := cand("Migrate payments to Airtel Money")
	dst.SuggestedAssumptions = []string{"Airtel fees stay lower", "API supports our stack"}
	src := cand("Switch primary payments to Airtel Money")
	src.SuggestedAssumptions = []string{"Airtel fees stay lower", "Settlement is same-day"}

	mergeCandidate(&dst, src)
	got := map[string]bool{}
	for _, a := range dst.SuggestedAssumptions {
		got[a] = true
	}
	for _, want := range []string{"Airtel fees stay lower", "API supports our stack", "Settlement is same-day"} {
		if !got[want] {
			t.Fatalf("assumption %q lost in merge: %+v", want, dst.SuggestedAssumptions)
		}
	}
}

// Scenario 9: adjudicator "conflict" keeps candidates separate and flags
// the newcomer for human review.
func TestConflictFlaggedNotMerged(t *testing.T) {
	// Near-identical wording with OPPOSITE polarity — the dangerous case:
	// similarity alone would merge these, so the polarity guard routes the
	// pair to adjudication, which returns "conflict".
	existing := []Candidate{cand("Use Airtel Money as the primary payment provider")}
	incoming := cand("Do not use Airtel Money as the primary payment provider")
	gen := &fakeGen{reply: `{"verdict":"conflict","reason":"opposite provider choices"}`}

	plan := classify(&incoming, existing, nil, nil, nil, gen)
	if plan.kind != planInsert {
		t.Fatalf("conflicting candidate must stay separate, got %+v", plan)
	}
	if !strings.Contains(incoming.ConflictNote, "conflict") {
		t.Fatalf("expected ConflictNote set, got %q", incoming.ConflictNote)
	}
}

// Adjudicated "same" merges a borderline pair the deterministic scorer
// alone wouldn't catch.
func TestAdjudicatedSameMerges(t *testing.T) {
	existing := []Candidate{cand("Provider selection for payments is Airtel Money across the platform")}
	incoming := cand("Payments will run on Airtel Money for all transactions")
	gen := &fakeGen{reply: `{"verdict":"same","reason":"same provider choice"}`}

	// Verify the pair actually lands in the adjudication zone.
	score, se, st := pairScore(incoming.Statement, existing[0].Statement)
	t.Logf("score=%.2f sharedEnt=%v sharedTok=%d", score, se, st)

	plan := classify(&incoming, existing, nil, nil, nil, gen)
	if plan.kind != planMergeCandidate {
		t.Fatalf("adjudicated same should merge, got %+v", plan)
	}
}

// Confidence is the max of merged candidates — never inflated by repeats.
func TestMergeConfidenceIsMaxNotAccumulated(t *testing.T) {
	dst := cand("Migrate payments to Airtel Money")
	dst.Confidence = "Medium"
	for i := 0; i < 3; i++ {
		src := cand("Switch payments to Airtel Money")
		src.Confidence = "High"
		mergeCandidate(&dst, src)
	}
	if dst.Confidence != "High" {
		t.Fatalf("confidence should be High (max), got %s", dst.Confidence)
	}
	// Merging three Mediums must NOT produce High.
	dst2 := cand("Migrate payments to Airtel Money")
	dst2.Confidence = "Medium"
	for i := 0; i < 3; i++ {
		src := cand("Switch payments to Airtel Money")
		src.Confidence = "Medium"
		mergeCandidate(&dst2, src)
	}
	if dst2.Confidence != "Medium" {
		t.Fatalf("repeated same-confidence merges must not inflate, got %s", dst2.Confidence)
	}
}

// Rationales merge without duplication.
func TestMergeRationaleDedup(t *testing.T) {
	dst := cand("Migrate payments to Airtel Money")
	dst.Rationale = "lower transaction fees"
	src := cand("Switch payments to Airtel Money")
	src.Rationale = "lower transaction fees"
	mergeCandidate(&dst, src)
	if strings.Count(strings.ToLower(dst.Rationale), "lower transaction fees") != 1 {
		t.Fatalf("duplicate rationale not deduped: %q", dst.Rationale)
	}
}

// Batch-internal dedup: two candidates from the SAME sync collapse.
func TestSameBatchDuplicatesMerge(t *testing.T) {
	first := cand("Migrate the payment provider from MTN MoMo to Airtel Money")
	second := cand("Use Airtel Money as the primary payment provider")
	batch := []Candidate{first}

	gen := &fakeGen{reply: `{"verdict":"same","reason":"same migration"}`}
	plan := classify(&second, nil, batch, nil, nil, gen)
	if plan.kind != planMergeBatch || plan.candIdx != 0 {
		t.Fatalf("same-batch duplicate should merge into batch canonical, got %+v", plan)
	}
}

// A candidate that CONTRADICTS a confirmed decision must: stay a separate
// candidate (ConflictNote for human review) AND carry planConflictDecision
// so the persist step attaches its evidence to that decision.
func TestConflictWithDecisionKeepsCandidateAndFlags(t *testing.T) {
	d := decisions.Decision{
		ID:          "d-1",
		Title:       "Maintain MTN MoMo during Airtel Money migration",
		WhatDecided: "MTN MoMo will remain operational while the Airtel Money integration is being developed, tested, and approved.",
		WhyDecided:  "Avoid payment disruption",
	}
	dts, dprofs := decisionTargetsOf(d)

	incoming := cand("The engineering team has started removing the existing MTN MoMo payment integration in preparation for its replacement with Airtel Money")
	gen := &fakeGen{reply: `{"verdict":"conflict","reason":"one keeps MTN, the other removes it"}`}

	plan := classify(&incoming, nil, nil, dts, dprofs, gen)
	if plan.kind != planConflictDecision {
		t.Fatalf("expected planConflictDecision, got %+v", plan)
	}
	if plan.decIdx != 0 {
		t.Fatalf("expected conflict target decision 0, got %d", plan.decIdx)
	}
	if !strings.Contains(incoming.ConflictNote, "conflict") {
		t.Fatalf("expected ConflictNote set, got %q", incoming.ConflictNote)
	}
}

// A candidate matching a confirmed decision still attaches cleanly (no
// conflict) — regression guard for the new plan kind.
func TestSameWithDecisionStillAttaches(t *testing.T) {
	d := decisions.Decision{
		ID:          "d-1",
		Title:       "Use Airtel Money for payments",
		WhatDecided: "Airtel Money is the primary payment provider",
	}
	dts, dprofs := decisionTargetsOf(d)

	incoming := cand("Confirm Airtel Money as the primary payment provider for all transactions")
	gen := &fakeGen{reply: `{"verdict":"same","reason":"same provider choice"}`}

	plan := classify(&incoming, nil, nil, dts, dprofs, gen)
	if plan.kind != planAttachDecision {
		t.Fatalf("expected planAttachDecision, got %+v", plan)
	}
}
