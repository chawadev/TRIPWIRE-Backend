package monitor

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"tripwireserver/internal/decisions"
	"tripwireserver/internal/util"
)

// issueKeyRe extracts Jira keys (NXP-12) from free text.
var issueKeyRe = regexp.MustCompile(`\b([A-Z][A-Z0-9]+-\d+)\b`)

// doneStatuses are Jira statuses that mean the work is finished.
func isDoneStatus(status string) bool {
	s := strings.ToLower(status)
	return strings.Contains(s, "done") || strings.Contains(s, "closed") ||
		strings.Contains(s, "resolved") || strings.Contains(s, "complete")
}

// isBlockedStatus reports whether a Jira status means blocked/impeded.
// "Unblocked" must not match — check the negation first.
func isBlockedStatus(status string) bool {
	s := strings.ToLower(status)
	if strings.Contains(s, "unblock") || strings.Contains(s, "not blocked") {
		return false
	}
	return strings.Contains(s, "block") || strings.Contains(s, "impediment") ||
		strings.Contains(s, "on hold") || strings.Contains(s, "waiting")
}

// looksLikeBug reports whether an issue is bug/defect work.
func looksLikeBug(snap IssueSnapshot) bool {
	t := strings.ToLower(snap.Type + " " + snap.Summary)
	return strings.Contains(t, "bug") || strings.Contains(t, "defect") ||
		strings.Contains(t, "error") || strings.Contains(t, "incident")
}

// relevantSnapshots returns the stored issue snapshots linked to this
// decision/tripwire — keys mentioned in the decision's evidence links or in
// the tripwire's own text. An empty result means "no evidence", which rules
// must treat as Unknown, never as violation.
func relevantSnapshots(d *decisions.Decision, tw decisions.Tripwire, all []IssueSnapshot) []IssueSnapshot {
	want := map[string]bool{}
	for _, e := range d.Evidence {
		for _, k := range issueKeyRe.FindAllString(e.Label, -1) {
			want[k] = true
		}
	}
	for _, text := range []string{tw.Name, tw.Description, tw.ConditionSummary, tw.Assumption} {
		for _, k := range issueKeyRe.FindAllString(text, -1) {
			want[k] = true
		}
	}
	if len(want) == 0 {
		return nil
	}
	out := make([]IssueSnapshot, 0, len(want))
	for _, s := range all {
		if want[s.Key] {
			out = append(out, s)
		}
	}
	return out
}

// ---------------------------------------------------------------------------
// Context tier — tenant-wide evidence for SEMANTIC rules only.
//
// Linked issues are the strict tier used by deterministic rules. Semantic
// rules (scope creep, dependency, contradiction) additionally see tenant
// issues that share entities/terms with the decision+tripwire — because a
// contradiction often lives on a DIFFERENT decision's issue (NEX-7 vs NEX-5).
// Selection is deterministic and capped; the AI still must produce verbatim
// quotes, so a weak context match can never fabricate a violation.
// ---------------------------------------------------------------------------

const (
	maxContextIssues   = 12  // bound prompt size on large tenants
	contextMinScore    = 2   // minimum relevance score for an unlinked issue
	entityScore        = 3   // weight of one shared entity phrase
	contextCommentChar = 400 // tighter cap for context issues (bundle size)
	linkedCommentChar  = 600 // linked issues keep the fuller comment budget
)

var contextStopwords = map[string]bool{
	"the": true, "and": true, "for": true, "with": true, "that": true,
	"this": true, "from": true, "are": true, "was": true, "were": true,
	"will": true, "would": true, "should": true, "could": true, "have": true,
	"has": true, "had": true, "not": true, "but": true, "all": true,
	"any": true, "can": true, "may": true, "must": true, "shall": true,
	"into": true, "over": true, "under": true, "before": true, "after": true,
	"while": true, "when": true, "where": true, "which": true, "who": true,
	"whom": true, "whose": true, "what": true, "how": true, "why": true,
	"each": true, "other": true, "some": true, "such": true, "than": true,
	"then": true, "them": true, "they": true, "their": true, "there": true,
	"these": true, "those": true, "been": true, "being": true, "does": true,
	"did": true, "done": true, "our": true, "your": true, "its": true,
	"it's": true, "per": true, "via": true, "etc": true, "vs": true,
}

// entityRe finds capitalized phrases ("MTN MoMo", "Airtel Money") — the
// strongest relevance signal because they name the subject of a decision.
var entityRe = regexp.MustCompile(`\b([A-Z][A-Za-z0-9&']*(?:\s+[A-Z][A-Za-z0-9&']*)*)\b`)

// contextTerms splits query text into entity phrases and significant words.
func contextTerms(text string) (entities, terms map[string]bool) {
	entities = map[string]bool{}
	terms = map[string]bool{}
	for _, m := range entityRe.FindAllString(text, -1) {
		// Skip the sentence-initial word when it's a lone common word —
		// entities are phrases or distinctive single tokens (len >= 3).
		e := strings.ToLower(strings.TrimSpace(m))
		if e == "" || len(e) < 3 || contextStopwords[e] {
			continue
		}
		entities[e] = true
		// Also index individual words of multi-word entities as terms.
		for _, w := range strings.Fields(e) {
			if len(w) >= 4 && !contextStopwords[w] {
				terms[w] = true
			}
		}
	}
	for _, w := range strings.Fields(strings.ToLower(text)) {
		w = strings.Trim(w, " \t\n.,;:!?()[]{}\"'")
		if len(w) >= 4 && !contextStopwords[w] {
			terms[w] = true
		}
	}
	return entities, terms
}

// snapshotContextText is the searchable body of an issue snapshot.
func snapshotContextText(s IssueSnapshot) string {
	var b strings.Builder
	b.WriteString(s.Summary)
	b.WriteString(" ")
	b.WriteString(s.Status)
	b.WriteString(" ")
	b.WriteString(s.Type)
	for _, c := range s.Comments {
		b.WriteString(" ")
		b.WriteString(c.Body)
	}
	return normalizeForQuoteMatch(b.String())
}

// scoreSnapshot counts shared entities (weight 3) and shared terms (weight 1)
// between the decision+tripwire query and one issue snapshot.
func scoreSnapshot(s IssueSnapshot, entities, terms map[string]bool) int {
	text := " " + snapshotContextText(s) + " "
	score := 0
	for e := range entities {
		if strings.Contains(text, " "+e+" ") {
			score += entityScore
		}
	}
	for t := range terms {
		if strings.Contains(text, " "+t+" ") {
			score++
		}
	}
	return score
}

// contextualSnapshots returns linked issues first (preserving their order),
// then up to maxContextIssues tenant issues scored by relevance to the
// decision+tripwire text. The returned key set identifies which snaps are
// linked — used for bundle labelling and evidence attribution.
func contextualSnapshots(d *decisions.Decision, tw decisions.Tripwire, all, linked []IssueSnapshot) ([]IssueSnapshot, map[string]bool) {
	linkedKeys := map[string]bool{}
	for _, s := range linked {
		linkedKeys[s.Key] = true
	}

	query := strings.Join([]string{
		d.Title, d.WhatDecided, d.WhyDecided,
		tw.Name, tw.Description, tw.ConditionSummary, tw.Assumption,
	}, " ")
	entities, terms := contextTerms(query)
	if len(entities) == 0 && len(terms) == 0 {
		return linked, linkedKeys
	}

	type scoredSnap struct {
		s     IssueSnapshot
		score int
	}
	var hits []scoredSnap
	for _, s := range all {
		if linkedKeys[s.Key] {
			continue
		}
		sc := scoreSnapshot(s, entities, terms)
		if sc >= contextMinScore {
			hits = append(hits, scoredSnap{s, sc})
		}
	}
	sort.SliceStable(hits, func(i, j int) bool {
		if hits[i].score != hits[j].score {
			return hits[i].score > hits[j].score
		}
		return hits[i].s.Updated > hits[j].s.Updated
	})
	if len(hits) > maxContextIssues {
		hits = hits[:maxContextIssues]
	}

	out := make([]IssueSnapshot, 0, len(linked)+len(hits))
	out = append(out, linked...)
	for _, h := range hits {
		out = append(out, h.s)
	}
	return out, linkedKeys
}

// effectiveDeadline resolves the date this tripwire cares about: the
// tripwire's own deadline, or the parent decision's review date for
// review-triggered rules. Returns "" when none is configured.
func effectiveDeadline(d *decisions.Decision, tw decisions.Tripwire) string {
	if dl := strings.TrimSpace(tw.Deadline); dl != "" {
		return dl
	}
	ct := strings.ToLower(tw.ConditionType + " " + tw.ConditionSummary + " " + tw.Name)
	if strings.Contains(ct, "review") {
		return d.NextReview
	}
	return ""
}

// evalDeadline implements rule A (deadline missed). A passed deadline only
// violates when linked work is demonstrably still incomplete; completed
// linked work means Healthy, and absent evidence means Unknown.
func evalDeadline(d *decisions.Decision, tw decisions.Tripwire, snaps []IssueSnapshot, now time.Time) *EvalResult {
	raw := effectiveDeadline(d, tw)
	if raw == "" {
		// Deadline-typed rules without a date can't be evaluated.
		if strings.EqualFold(tw.ConditionType, "Deadline") {
			return &EvalResult{Outcome: OutcomeUnknown, Reason: "no deadline configured on this tripwire"}
		}
		return nil // not a deadline rule
	}
	deadline, err := time.Parse("2006-01-02", raw)
	if err != nil {
		// Threshold-style deadlines ("> 5%") aren't dates — not this rule.
		if strings.EqualFold(tw.ConditionType, "Deadline") {
			return &EvalResult{Outcome: OutcomeUnknown, Reason: fmt.Sprintf("deadline %q is not a valid date", raw)}
		}
		return nil
	}
	deadline = deadline.UTC()
	now = now.UTC()

	// Review-date rules fire on the date itself regardless of issue state —
	// the unmet condition IS the pending review.
	isReview := strings.Contains(strings.ToLower(tw.ConditionType+" "+tw.Name+" "+tw.ConditionSummary), "review")

	if now.Before(deadline) {
		return &EvalResult{Outcome: OutcomeHealthy, Reason: fmt.Sprintf("deadline %s has not passed yet", raw)}
	}

	if isReview {
		return &EvalResult{
			Outcome:  OutcomeViolated,
			Severity: "High",
			Reason:   fmt.Sprintf("review date %s has passed and the decision has not been reviewed", raw),
		}
	}

	if len(snaps) == 0 {
		return &EvalResult{Outcome: OutcomeUnknown, Reason: fmt.Sprintf("deadline %s passed but no linked issue evidence is stored", raw)}
	}
	var pending []IssueSnapshot
	for _, s := range snaps {
		if !isDoneStatus(s.Status) {
			pending = append(pending, s)
		}
	}
	if len(pending) == 0 {
		return &EvalResult{Outcome: OutcomeHealthy, Reason: fmt.Sprintf("deadline %s passed but all linked issues are complete", raw)}
	}
	ev := make([]EvidenceRef, 0, len(pending))
	for _, s := range pending {
		ev = append(ev, EvidenceRef{IssueKey: s.Key, Quote: fmt.Sprintf("%s — status: %s", s.Summary, s.Status)})
	}
	return &EvalResult{
		Outcome:  OutcomeViolated,
		Severity: "High",
		Reason:   fmt.Sprintf("deadline %s passed and %d linked issue(s) are still incomplete", raw, len(pending)),
		Evidence: ev,
	}
}

// evalBlocked implements rule B (Jira issue blocked) — event-driven in
// spirit, reconciled by the scheduler. It only claims tripwires whose
// CONDITION TEXT is actually about blocked/impeded work — the ConditionType
// label alone ("StatusChange") is not enough, because Gemini routinely
// labels contradiction/keyword watches as StatusChange and they must fall
// through to the semantic judge instead of being declared "not blocked".
func evalBlocked(tw decisions.Tripwire, snaps []IssueSnapshot) *EvalResult {
	hay := strings.ToLower(tw.ConditionSummary + " " + tw.Name + " " + tw.Description)
	blockedRule := strings.Contains(hay, "block") || strings.Contains(hay, "impediment") ||
		strings.Contains(hay, "on hold") || strings.Contains(hay, "waiting")
	if !blockedRule {
		return nil
	}
	if len(snaps) == 0 {
		return &EvalResult{Outcome: OutcomeUnknown, Reason: "no linked issue evidence stored"}
	}
	var blocked []IssueSnapshot
	for _, s := range snaps {
		if isBlockedStatus(s.Status) {
			blocked = append(blocked, s)
		}
	}
	if len(blocked) > 0 {
		ev := make([]EvidenceRef, 0, len(blocked))
		for _, s := range blocked {
			ev = append(ev, EvidenceRef{IssueKey: s.Key, Quote: fmt.Sprintf("status: %s", s.Status)})
		}
		return &EvalResult{
			Outcome:  OutcomeViolated,
			Severity: "Critical",
			Reason:   fmt.Sprintf("%d linked issue(s) are blocked", len(blocked)),
			Evidence: ev,
		}
	}
	return &EvalResult{Outcome: OutcomeHealthy, Reason: "no linked issues are blocked"}
}

// inactivityRe parses thresholds like "14 days", "7d", "72 hours" out of
// free text. Returns 0 when nothing parseable is found.
var inactivityRe = regexp.MustCompile(`(?i)(\d+)\s*(day|days|d\b|hour|hours|h\b)`)

func parseInactivityDays(text string) int {
	m := inactivityRe.FindStringSubmatch(text)
	if m == nil {
		return 0
	}
	n, _ := strconv.Atoi(m[1])
	unit := strings.ToLower(m[2])
	if strings.HasPrefix(unit, "h") {
		return (n + 23) / 24 // hours → days, rounding up
	}
	return n
}

// evalStalled implements rule C (implementation stalled) — a linked issue
// untouched beyond the configured inactivity window.
func evalStalled(tw decisions.Tripwire, snaps []IssueSnapshot, now time.Time) *EvalResult {
	if !ruleMatches(tw, "stall", "stale", "inactiv", "no update", "untouched", "no progress") {
		return nil
	}
	days := parseInactivityDays(tw.Deadline + " " + tw.ConditionSummary + " " + tw.Description)
	if days <= 0 {
		return &EvalResult{Outcome: OutcomeUnknown, Reason: "no inactivity threshold configured"}
	}
	if len(snaps) == 0 {
		return &EvalResult{Outcome: OutcomeUnknown, Reason: "no linked issue evidence stored"}
	}
	cutoff := now.UTC().Add(-time.Duration(days) * 24 * time.Hour)
	var stale []IssueSnapshot
	for _, s := range snaps {
		if isDoneStatus(s.Status) {
			continue // finished work can't be "stalled"
		}
		upd, err := time.Parse(time.RFC3339, s.Updated)
		if err != nil {
			upd, err = time.Parse("2006-01-02", s.Updated)
		}
		if err != nil {
			continue // unparseable timestamp — can't claim staleness
		}
		if upd.Before(cutoff) {
			stale = append(stale, s)
		}
	}
	if len(stale) == 0 {
		return &EvalResult{Outcome: OutcomeHealthy, Reason: fmt.Sprintf("all linked issues updated within %d days", days)}
	}
	ev := make([]EvidenceRef, 0, len(stale))
	for _, s := range stale {
		ev = append(ev, EvidenceRef{IssueKey: s.Key, Quote: fmt.Sprintf("last updated %s", s.Updated)})
	}
	return &EvalResult{
		Outcome:  OutcomeViolated,
		Severity: "Medium",
		Reason:   fmt.Sprintf("%d linked issue(s) unchanged for over %d days", len(stale), days),
		Evidence: ev,
	}
}

// bugThresholdRe pulls the numeric limit out of summaries like
// "Unresolved bugs exceed 8" or "bug count > 5".
var bugThresholdRe = regexp.MustCompile(`(?i)(?:exceed|threshold|above|over|>)\D*(\d+)`)

// evalBugSurge implements rule F (bug surge).
func evalBugSurge(tw decisions.Tripwire, snaps []IssueSnapshot) *EvalResult {
	if !ruleMatches(tw, "bug", "defect") {
		return nil
	}
	m := bugThresholdRe.FindStringSubmatch(tw.ConditionSummary + " " + tw.Deadline + " " + tw.Description)
	if m == nil {
		return &EvalResult{Outcome: OutcomeUnknown, Reason: "no bug threshold configured"}
	}
	threshold, _ := strconv.Atoi(m[1])
	if len(snaps) == 0 {
		return &EvalResult{Outcome: OutcomeUnknown, Reason: "no linked issue evidence stored"}
	}
	count := 0
	var ev []EvidenceRef
	for _, s := range snaps {
		if looksLikeBug(s) && !isDoneStatus(s.Status) {
			count++
			ev = append(ev, EvidenceRef{IssueKey: s.Key, Quote: s.Summary})
		}
	}
	if count > threshold {
		return &EvalResult{
			Outcome:  OutcomeViolated,
			Severity: "High",
			Reason:   fmt.Sprintf("%d unresolved bugs exceed threshold of %d", count, threshold),
			Evidence: ev,
		}
	}
	return &EvalResult{Outcome: OutcomeHealthy, Reason: fmt.Sprintf("%d unresolved bugs within threshold of %d", count, threshold)}
}

// ruleMatches reports whether the tripwire's type/summary/name mentions any
// of the keywords — the dispatch heuristic for rule selection.
func ruleMatches(tw decisions.Tripwire, keywords ...string) bool {
	hay := strings.ToLower(tw.ConditionType + " " + tw.ConditionSummary + " " + tw.Name + " " + tw.Description)
	for _, k := range keywords {
		if strings.Contains(hay, k) {
			return true
		}
	}
	return false
}

// evidenceBundle renders the snapshots + decision context into the text the
// semantic evaluator (and quote validator) works against. Issues not in
// linkedKeys are labelled CONTEXT — relevant tenant evidence that isn't
// formally attached to the decision, which is where cross-decision
// contradictions usually surface.
func evidenceBundle(d *decisions.Decision, tw decisions.Tripwire, snaps []IssueSnapshot, linkedKeys map[string]bool) string {
	var b strings.Builder
	fmt.Fprintf(&b, "DECISION: %s\nDecided: %s\nRationale: %s\n\n", d.Title, d.WhatDecided, d.WhyDecided)
	if tw.Assumption != "" {
		fmt.Fprintf(&b, "MONITORED ASSUMPTION: %s\n\n", tw.Assumption)
	}
	fmt.Fprintf(&b, "TRIPWIRE: %s\nCondition: %s\n\n", tw.Name, tw.ConditionSummary)
	if len(snaps) == 0 {
		b.WriteString("NO ISSUE EVIDENCE AVAILABLE.\n")
		return b.String()
	}
	for _, s := range snaps {
		tier := "CONTEXT"
		if linkedKeys[s.Key] {
			tier = "LINKED"
		}
		limit := linkedCommentChar
		if tier == "CONTEXT" {
			limit = contextCommentChar
		}
		fmt.Fprintf(&b, "=== %s | %s | type=%s | tier=%s | updated=%s ===\n%s\n", s.Key, s.Status, s.Type, tier, s.Updated, s.Summary)
		for _, c := range s.Comments {
			body := c.Body
			if len(body) > limit {
				body = body[:limit] + "…"
			}
			fmt.Fprintf(&b, "[comment %s by %s]: %s\n", c.ID, c.Author, body)
		}
	}
	return b.String()
}

// aiVerdict is the strict JSON shape the semantic evaluator must return.
type aiVerdict struct {
	Outcome  string   `json:"outcome"`  // Healthy | Violated | Unknown
	Severity string   `json:"severity"` // Critical | High | Medium | Low
	Reason   string   `json:"reason"`
	Quotes   []string `json:"quotes"` // verbatim evidence snippets
}

// snapshotText concatenates everything stored about an issue so quotes can
// be attributed back to their source issue.
func snapshotText(s IssueSnapshot) string {
	var b strings.Builder
	b.WriteString(s.Summary)
	b.WriteString(" ")
	b.WriteString(s.Status)
	for _, c := range s.Comments {
		b.WriteString(" ")
		b.WriteString(c.Body)
	}
	return b.String()
}

// normalizeForQuoteMatch lowercases and collapses whitespace so quote
// validation tolerates formatting differences but not fabrication.
func normalizeForQuoteMatch(s string) string {
	return strings.Join(strings.Fields(strings.ToLower(s)), " ")
}

// evalSemantic implements rules D/E/G via the AI, but a Violated verdict is
// only accepted when at least one quoted snippet verifiably appears in the
// stored evidence — AI never gets to invent findings.
func evalSemantic(ctx context.Context, gen Generator, d *decisions.Decision, tw decisions.Tripwire, snaps []IssueSnapshot, linkedKeys map[string]bool) (*EvalResult, error) {
	if gen == nil {
		return &EvalResult{Outcome: OutcomeUnknown, Reason: "no AI evaluator configured"}, nil
	}
	if len(snaps) == 0 {
		return &EvalResult{Outcome: OutcomeUnknown, Reason: "no issue evidence stored"}, nil
	}
	bundle := evidenceBundle(d, tw, snaps, linkedKeys)

	prompt := `You are TRIPWIRE's evaluation engine. Decide whether the monitored condition behind a business decision is currently violated by the evidence below.

Tripwire: ` + tw.Name + `
Condition being monitored: ` + tw.ConditionSummary + `

Evidence tiers: issues marked LINKED are formally attached to the decision. Issues marked CONTEXT are other tenant issues selected because they share subjects/entities with this decision — they are legitimate evidence: a contradiction often lives on a DIFFERENT issue or decision (e.g. one issue says "keep X operational" while another says "decommission X").

Rules:
- Answer "Violated" ONLY when the evidence clearly shows the condition is breached (scope expanded beyond agreement, a required dependency is blocked, or evidence — LINKED or CONTEXT — contradicts the assumption or decision).
- Answer "Healthy" when evidence shows the condition is currently satisfied.
- Answer "Unknown" when evidence is insufficient to tell. Missing evidence is NOT a violation. An issue merely mentioning the same product/vendor is NOT by itself a contradiction — the evidence must actually assert the opposite of the monitored condition.
- "quotes" must be VERBATIM snippets copied from the evidence that prove your verdict. For Violated, at least one quote is required.

Respond with ONLY JSON: {"outcome":"Healthy|Violated|Unknown","severity":"Critical|High|Medium|Low","reason":"one sentence","quotes":["..."]}

=== EVIDENCE START ===
` + bundle + `=== EVIDENCE END ===`

	raw, err := gen.Generate(ctx, prompt)
	if err != nil {
		return nil, fmt.Errorf("semantic evaluation failed: %w", err)
	}
	text := strings.TrimSpace(raw)
	text = strings.TrimPrefix(text, "```json")
	text = strings.TrimPrefix(text, "```")
	text = strings.TrimSuffix(text, "```")
	var v aiVerdict
	if err := json.Unmarshal([]byte(strings.TrimSpace(text)), &v); err != nil {
		return nil, fmt.Errorf("parsing verdict: %w", err)
	}

	switch v.Outcome {
	case "Violated":
		// Quote validation: at least one quote must appear verbatim (modulo
		// whitespace/case) in the evidence bundle, else downgrade to Unknown.
		normBundle := normalizeForQuoteMatch(bundle)
		var valid []EvidenceRef
		for _, q := range v.Quotes {
			nq := normalizeForQuoteMatch(q)
			if nq == "" || !strings.Contains(normBundle, nq) {
				continue // unverifiable quote — discard
			}
			// Attribute the quote to the issue whose text contains it.
			key := ""
			for _, s := range snaps {
				if strings.Contains(normalizeForQuoteMatch(snapshotText(s)), nq) {
					key = s.Key
					break
				}
			}
			valid = append(valid, EvidenceRef{IssueKey: key, Quote: q})
		}
		if len(valid) == 0 {
			util.Warn("semantic verdict rejected: no verifiable quotes", "tripwire", tw.Name)
			return &EvalResult{Outcome: OutcomeUnknown, Reason: "AI verdict lacked verifiable evidence quotes"}, nil
		}
		sev := v.Severity
		if sev != "Critical" && sev != "High" && sev != "Medium" && sev != "Low" {
			sev = "Medium"
		}
		return &EvalResult{Outcome: OutcomeViolated, Severity: sev, Reason: v.Reason, Evidence: valid}, nil
	case "Healthy":
		return &EvalResult{Outcome: OutcomeHealthy, Reason: v.Reason}, nil
	default:
		return &EvalResult{Outcome: OutcomeUnknown, Reason: v.Reason}, nil
	}
}
