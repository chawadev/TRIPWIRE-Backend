package discovery

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"tripwireserver/internal/decisions"
	"tripwireserver/internal/util"
)

// This file implements semantic decision deduplication. String matching
// alone can't tell that "migrate the payment provider from MTN MoMo to
// Airtel Money" and "use Airtel Money as the primary payment provider" are
// the same organisational choice — so matching runs in three tiers:
//
//  1. Deterministic: normalised statement equality/containment, then a
//     token+entity similarity score. High scores merge without asking
//     anyone — cheap, explainable, reproducible.
//  2. Adjudicated: mid-range similarity goes to Gemini as a SAME /
//     DIFFERENT / CONFLICT judge. Gemini never gets the final word alone —
//     it only sees pairs the deterministic pass already flagged as
//     plausible, and a "conflict" verdict keeps both candidates separate
//     for human review instead of merging incompatible claims.
//  3. Merging: the canonical record keeps the strongest statement, unions
//     evidence (deduped by source+comment+quote), unions assumptions,
//     merges distinct rationales, and takes the highest confidence — never
//     inflating it just because the same claim appeared twice.

// similarity thresholds for pairScore.
const (
	scoreDeterministic = 0.60 // merge without adjudication
	scoreAdjudicateMin = 0.28 // below this → definitely different
	maxAdjudications   = 10   // Gemini calls per sync, hard cap
)

// stopwords are excluded from decision fingerprints — they carry no
// signal about WHICH choice was made.
var stopwords = map[string]bool{
	"the": true, "a": true, "an": true, "and": true, "or": true, "of": true,
	"to": true, "from": true, "for": true, "in": true, "on": true, "at": true,
	"by": true, "with": true, "is": true, "are": true, "was": true, "were": true,
	"be": true, "been": true, "being": true, "has": true, "have": true, "had": true,
	"will": true, "would": true, "should": true, "could": true, "can": true,
	"its": true, "it": true, "this": true, "that": true, "these": true, "those": true,
	"we": true, "our": true, "us": true, "they": true, "their": true, "them": true,
	"not": true, "no": true, "as": true, "into": true, "than": true, "then": true,
	"but": true, "if": true, "so": true, "such": true, "over": true, "under": true,
	"up": true, "down": true, "out": true, "off": true, "about": true, "between": true,
}

// contentTokens returns the meaningful word set of a statement — the
// fingerprint used for Jaccard similarity.
func contentTokens(s string) map[string]bool {
	out := map[string]bool{}
	for _, w := range strings.Fields(strings.ToLower(s)) {
		w = strings.Trim(w, " \t\n\r.,;:!?()[]{}\"'`")
		if len(w) < 3 || stopwords[w] {
			continue
		}
		out[w] = true
	}
	return out
}

// entityRe extracts capitalised phrases ("Airtel Money", "MTN MoMo",
// "Nexora Technologies") from the ORIGINAL-case statement. Proper nouns are
// the strongest signal that two statements discuss the same subject.
var entityRe = regexp.MustCompile(`[A-Z][A-Za-z0-9]+(?:[ \t]+[A-Z][A-Za-z0-9]+)*`)

// capitalizedEntities returns lowercased proper-noun phrases found in s.
func capitalizedEntities(s string) map[string]bool {
	out := map[string]bool{}
	for _, m := range entityRe.FindAllString(s, -1) {
		// Sentence-initial single words ("The", "We") are noise — require
		// either a multi-word phrase or a longer single token.
		if !strings.ContainsAny(m, " \t") && len(m) < 4 {
			continue
		}
		out[strings.ToLower(m)] = true
	}
	return out
}

// pairScore rates how likely two statements describe the same decision.
// Combines token Jaccard similarity with proper-noun overlap; shared
// entities count for more because they identify the subject matter.
func pairScore(aStmt, bStmt string) (score float64, sharedEntity bool, sharedTokens int) {
	ta, tb := contentTokens(aStmt), contentTokens(bStmt)
	if len(ta) == 0 || len(tb) == 0 {
		return 0, false, 0
	}
	inter, uni := 0, 0
	for t := range ta {
		if tb[t] {
			inter++
		}
	}
	uni = len(ta) + len(tb) - inter
	jaccard := float64(inter) / float64(uni)
	sharedTokens = inter

	ea, eb := capitalizedEntities(aStmt), capitalizedEntities(bStmt)
	shared := 0
	for e := range ea {
		if eb[e] {
			shared++
		}
	}
	entityOverlap := 0.0
	if shared > 0 {
		min := len(ea)
		if len(eb) < min {
			min = len(eb)
		}
		if min > 0 {
			entityOverlap = float64(shared) / float64(min)
		}
	}
	sharedEntity = shared > 0
	return 0.65*jaccard + 0.35*entityOverlap, sharedEntity, sharedTokens
}

// evidenceKey is the stable identity of one evidence item — the idempotency
// anchor that makes re-syncs and merges dedupe-safe.
func evidenceKey(e EvidenceItem) string {
	return strings.ToLower(e.SourceKey) + "|" + e.CommentID + "|" + normalizeForMatch(e.Quote)
}

// mergeEvidence appends src items not already present (by evidenceKey).
// Returns true when anything was added — "never discard useful evidence".
func mergeEvidence(dst *[]EvidenceItem, src []EvidenceItem) bool {
	seen := make(map[string]bool, len(*dst))
	for _, e := range *dst {
		seen[evidenceKey(e)] = true
	}
	added := false
	for _, e := range src {
		k := evidenceKey(e)
		if seen[k] {
			continue
		}
		seen[k] = true
		*dst = append(*dst, e)
		added = true
	}
	return added
}

// mergeAssumptions unions two assumption lists, deduped on normalised text,
// preserving order (canonical first).
func mergeAssumptions(dst, src []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(dst)+len(src))
	for _, a := range append(append([]string{}, dst...), src...) {
		k := normalizeForMatch(a)
		if k == "" || seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, a)
	}
	return out
}

var confidenceRank = map[string]int{"Low": 1, "Medium": 2, "High": 3}

// mergeCandidate folds src into dst — the canonical record absorbs the
// duplicate's evidence, assumptions and rationale. dst keeps its identity,
// statement and status; nothing is discarded.
func mergeCandidate(dst *Candidate, src Candidate) {
	mergeEvidence(&dst.Evidence, src.Evidence)
	dst.SuggestedAssumptions = mergeAssumptions(dst.SuggestedAssumptions, src.SuggestedAssumptions)

	// Rationales: keep the canonical's; append the other's when it adds
	// information (normalised containment check).
	sr, dr := normalizeForMatch(src.Rationale), normalizeForMatch(dst.Rationale)
	if sr != "" && dr != "" && !strings.Contains(dr, sr) && !strings.Contains(sr, dr) {
		dst.Rationale = strings.TrimSpace(dst.Rationale + " Additionally: " + src.Rationale)
	} else if dr == "" {
		dst.Rationale = src.Rationale
	}

	// Confidence takes the max of the two — two independent extractions
	// agreeing is stronger evidence, but repeated sightings of the SAME
	// statement can't inflate it (it's a max, not a count).
	if confidenceRank[src.Confidence] > confidenceRank[dst.Confidence] {
		dst.Confidence = src.Confidence
	}
	if dst.Owner == "" {
		dst.Owner = src.Owner
	}
	if dst.ConflictNote == "" {
		dst.ConflictNote = src.ConflictNote
	}
}

// ---------------------------------------------------------------------------
// Gemini adjudicator — the middle tier for borderline similarity pairs.
// ---------------------------------------------------------------------------

// adjudicator asks Gemini whether two candidates describe the same
// organisational decision. It is only consulted for pairs the deterministic
// scorer already flagged as plausible — never as the sole dedup mechanism.
type adjudicator struct {
	gen    Generator
	budget int // remaining adjudication calls this sync
}

func newAdjudicator(gen Generator) *adjudicator {
	if gen == nil {
		return nil
	}
	return &adjudicator{gen: gen, budget: maxAdjudications}
}

type adjudicationVerdict struct {
	Verdict string `json:"verdict"` // same | different | conflict
	Reason  string `json:"reason"`
}

// sameDecision returns ("same"|"different"|"conflict", reason). On any
// failure — no generator, budget exhausted, unparseable reply — it returns
// "different" so ambiguous pairs stay separate for human review rather than
// being silently merged.
func (a *adjudicator) sameDecision(ctx context.Context, x, y Candidate) (string, string) {
	if a == nil || a.budget <= 0 {
		return "different", "adjudication unavailable"
	}
	a.budget--

	prompt := `You are deciding whether two text snippets describe the SAME underlying organisational decision — the same choice, made once, possibly worded differently.

Answer "same" only when both describe the same choice about the same subject (e.g. "migrate the payment provider from MTN MoMo to Airtel Money" and "use Airtel Money as the primary payment provider" are the SAME decision).
Answer "different" when they are related but genuinely separate choices (e.g. "use Airtel as the primary provider" vs "keep MTN operational until migration completes" are DIFFERENT decisions/constraints).
Answer "conflict" when they address the same choice but assert incompatible outcomes (e.g. "switch to Airtel" vs "stay on MTN permanently").

Respond with ONLY JSON: {"verdict":"same|different|conflict","reason":"one sentence"}

=== CANDIDATE A ===
Statement: ` + x.Statement + `
Rationale: ` + x.Rationale + `
Evidence: ` + evidenceDigest(x) + `

=== CANDIDATE B ===
Statement: ` + y.Statement + `
Rationale: ` + y.Rationale + `
Evidence: ` + evidenceDigest(y)

	raw, err := a.gen.Generate(ctx, prompt)
	if err != nil {
		util.Warn("dedup adjudication failed", "error", err)
		return "different", "adjudicator error"
	}
	text := strings.TrimSpace(raw)
	text = strings.TrimPrefix(text, "```json")
	text = strings.TrimPrefix(text, "```")
	text = strings.TrimSuffix(text, "```")
	var v adjudicationVerdict
	if err := json.Unmarshal([]byte(strings.TrimSpace(text)), &v); err != nil {
		util.Warn("dedup adjudication unparseable", "raw", raw)
		return "different", "unparseable verdict"
	}
	switch v.Verdict {
	case "same", "different", "conflict":
		return v.Verdict, v.Reason
	default:
		return "different", "unknown verdict"
	}
}

// evidenceDigest renders a candidate's evidence as short quotes for the
// adjudication prompt.
func evidenceDigest(c Candidate) string {
	parts := make([]string, 0, len(c.Evidence))
	for _, e := range c.Evidence {
		q := e.Quote
		if len(q) > 200 {
			q = q[:200] + "…"
		}
		parts = append(parts, q)
	}
	return strings.Join(parts, " || ")
}

// ---------------------------------------------------------------------------
// Matching orchestration
// ---------------------------------------------------------------------------

// textProfile is a precomputed similarity profile for one statement —
// computed once per sync rather than per comparison.
type textProfile struct {
	norm     string
	tokens   map[string]bool
	entities map[string]bool
}

func profileOf(s string) textProfile {
	return textProfile{
		norm:     normalizeForMatch(s),
		tokens:   contentTokens(s),
		entities: capitalizedEntities(s),
	}
}

// profilesOf precomputes similarity profiles for a candidate slice — used
// for same-batch comparisons inside classifyCandidate.
func profilesOf(cands []Candidate) []textProfile {
	out := make([]textProfile, len(cands))
	for i, c := range cands {
		out[i] = profileOf(c.Statement)
	}
	return out
}

// scoreAgainst computes pairScore between a profile and a raw statement.
func (p textProfile) scoreAgainst(stmt string) (float64, bool, int) {
	return pairScoreProfile(p, profileOf(stmt))
}

func pairScoreProfile(a, b textProfile) (score float64, sharedEntity bool, sharedTokens int) {
	if len(a.tokens) == 0 || len(b.tokens) == 0 {
		return 0, false, 0
	}
	inter := 0
	for t := range a.tokens {
		if b.tokens[t] {
			inter++
		}
	}
	jaccard := float64(inter) / float64(len(a.tokens)+len(b.tokens)-inter)
	shared := 0
	for e := range a.entities {
		if b.entities[e] {
			shared++
		}
	}
	entityOverlap := 0.0
	if shared > 0 {
		min := len(a.entities)
		if len(b.entities) < min {
			min = len(b.entities)
		}
		if min > 0 {
			entityOverlap = float64(shared) / float64(min)
		}
	}
	return 0.65*jaccard + 0.35*entityOverlap, shared > 0, inter
}

// negRe spots negation cues. Stopword removal strips "not"/"no" from the
// similarity fingerprint, so polarity is checked separately: "use Airtel"
// and "do NOT use Airtel" are near-identical text but OPPOSITE decisions —
// they must never merge deterministically.
var negRe = regexp.MustCompile(`(?i)\b(?:not|no|never|don't|do not|doesn't|won't|cannot|can't|without|avoid|instead of)\b`)

func negationCount(s string) int { return len(negRe.FindAllString(s, -1)) }

// samePolarity reports whether two statements carry the same negation
// profile — required before any deterministic merge.
func samePolarity(a, b string) bool { return negationCount(a) == negationCount(b) }

// containmentMatch is the cheap first tier: normalised equality or
// substring containment (min length guard so short phrases don't match).
func containmentMatch(ns string, norm string) bool {
	if len(ns) < 15 || len(norm) < 15 {
		return ns == norm && ns != ""
	}
	return ns == norm || strings.Contains(ns, norm) || strings.Contains(norm, ns)
}

// decisionEvidenceItems converts a decision's evidence links back into
// discovery evidence items so the adjudicator can see what the confirmed
// decision already rests on.
func decisionEvidenceItems(d decisions.Decision) []EvidenceItem {
	out := make([]EvidenceItem, 0, len(d.Evidence))
	for _, e := range d.Evidence {
		out = append(out, EvidenceItem{
			SourceKey: e.Label,
			Quote:     e.Detail,
		})
	}
	return out
}

// ---------------------------------------------------------------------------
// Classification — pure decision logic, unit-testable without MongoDB.
// ---------------------------------------------------------------------------

// planKind is what the persist step should do with a validated candidate.
type planKind int

const (
	planInsert           planKind = iota // brand-new candidate
	planMergeCandidate                   // merge into existing[idx]
	planMergeBatch                       // merge into toInsert[idx] (same sync)
	planAttachDecision                   // evidence → decisionTargets[idx]
	planConflictDecision                 // insert candidate AND attach its
	// evidence to decisionTargets[idx] — the candidate contradicts a
	// confirmed decision: keep it for human review (ConflictNote) while
	// making the contradicting evidence visible to that decision's
	// monitoring.
)

type dedupPlan struct {
	kind    planKind
	candIdx int // index for planMergeCandidate / planMergeBatch
	decIdx  int // index for planAttachDecision
}

// decisionTarget is a confirmed decision participating in dedup — its
// similarity profile is precomputed once per sync.
type decisionTarget struct {
	d       decisions.Decision
	profile textProfile
	norms   []string // title + whatDecided, normalised
}

// classifyCandidate decides what happens to one validated candidate by
// comparing it against existing candidates, same-batch canonicals and
// confirmed decisions. Order matters: cheap deterministic tiers run first,
// Gemini adjudication only sees plausible mid-range pairs, and a conflict
// verdict keeps the candidate separate (flagged via ConflictNote) rather
// than merging incompatible claims.
//
// The function is pure — all persistence happens in the caller, which is
// what makes the matching rules unit-testable.
func classifyCandidate(
	ctx context.Context,
	adj *adjudicator,
	c *Candidate,
	existing []Candidate,
	existingProfiles []textProfile,
	batch []Candidate,
	decisionTargets []decisionTarget,
	decisionProfiles []textProfile,
) dedupPlan {
	ns := normalizeForMatch(c.Statement)
	p := profileOf(c.Statement)

	// Tier 1a — containment vs existing candidates (polarity-checked: "use X"
	// contains "do not use X" as a substring but is the OPPOSITE decision).
	for i := range existing {
		if containmentMatch(ns, existingProfiles[i].norm) && samePolarity(existing[i].Statement, c.Statement) {
			return dedupPlan{kind: planMergeCandidate, candIdx: i}
		}
	}
	// Tier 1b — containment vs this batch's canonicals.
	for i := range batch {
		if containmentMatch(ns, normalizeForMatch(batch[i].Statement)) && samePolarity(batch[i].Statement, c.Statement) {
			return dedupPlan{kind: planMergeBatch, candIdx: i}
		}
	}

	// Tier 1c — similarity vs this batch's canonicals: two candidates from
	// the SAME sync describing one decision collapse before insert.
	if len(batch) > 0 {
		batchProfiles := profilesOf(batch)
		for _, idx := range sortedMatches(p, batchProfiles) {
			score, sharedEnt, sharedTok := pairScoreProfile(p, batchProfiles[idx])
			polarityOK := samePolarity(batch[idx].Statement, c.Statement)
			if score >= scoreDeterministic && polarityOK {
				return dedupPlan{kind: planMergeBatch, candIdx: idx}
			}
			if sharedEnt || sharedTok >= 2 {
				verdict, reason := adj.sameDecision(ctx, *c, batch[idx])
				switch verdict {
				case "same":
					return dedupPlan{kind: planMergeBatch, candIdx: idx}
				case "conflict":
					c.ConflictNote = fmt.Sprintf("may conflict with same-sync candidate: %s", reason)
					return dedupPlan{kind: planInsert}
				}
			}
		}
	}

	// Tier 2 — similarity vs existing candidates. Pending candidates merge;
	// confirmed ones route through absorbIntoExisting which forwards
	// evidence to their decision; terminal ones are plain duplicates.
	for _, idx := range sortedMatches(p, existingProfiles) {
		score, sharedEnt, sharedTok := pairScoreProfile(p, existingProfiles[idx])
		polarityOK := samePolarity(existing[idx].Statement, c.Statement)
		if score >= scoreDeterministic && polarityOK {
			return dedupPlan{kind: planMergeCandidate, candIdx: idx}
		}
		if sharedEnt || sharedTok >= 2 {
			verdict, reason := adj.sameDecision(ctx, *c, existing[idx])
			switch verdict {
			case "same":
				util.Info("dedup: adjudicated merge", "candidate", c.Statement, "into", existing[idx].ID, "reason", reason)
				return dedupPlan{kind: planMergeCandidate, candIdx: idx}
			case "conflict":
				c.ConflictNote = fmt.Sprintf("may conflict with %s (%s): %s", existing[idx].ID, existing[idx].Statement, reason)
				util.Warn("dedup: conflicting candidates kept separate", "note", c.ConflictNote)
				return dedupPlan{kind: planInsert}
			}
		}
	}

	// Tier 3 — confirmed decisions. Containment first, then the same
	// deterministic/adjudicated similarity split; matches attach evidence
	// and never produce a candidate.
	for i, dt := range decisionTargets {
		decisionText := dt.d.Title + " " + dt.d.WhatDecided
		for _, dn := range dt.norms {
			if containmentMatch(ns, dn) && samePolarity(decisionText, c.Statement) {
				return dedupPlan{kind: planAttachDecision, decIdx: i}
			}
		}
	}
	for _, didx := range sortedMatches(p, decisionProfiles) {
		dt := decisionTargets[didx]
		s, se, st := pairScoreProfile(p, decisionProfiles[didx])
		if s >= scoreDeterministic && samePolarity(dt.d.Title+" "+dt.d.WhatDecided, c.Statement) {
			return dedupPlan{kind: planAttachDecision, decIdx: didx}
		}
		if se || st >= 2 {
			pseudo := Candidate{
				Statement:  dt.d.Title + " " + dt.d.WhatDecided,
				Rationale:  dt.d.WhyDecided,
				Evidence:   decisionEvidenceItems(dt.d),
				Confidence: "High",
			}
			verdict, reason := adj.sameDecision(ctx, *c, pseudo)
			switch verdict {
			case "same":
				util.Info("dedup: evidence attached to decision", "candidate", c.Statement, "decision", dt.d.ID, "reason", reason)
				return dedupPlan{kind: planAttachDecision, decIdx: didx}
			case "conflict":
				c.ConflictNote = fmt.Sprintf("may conflict with decision %s (%s): %s", dt.d.ID, dt.d.Title, reason)
				util.Warn("dedup: candidate conflicts with decision — kept for review + evidence attached", "note", c.ConflictNote)
				return dedupPlan{kind: planConflictDecision, decIdx: didx}
			}
		}
	}

	return dedupPlan{kind: planInsert}
}

// sortedMatches returns candidate indexes ordered by descending score —
// adjudication tries the most plausible counterpart first.
func sortedMatches(p textProfile, profiles []textProfile) []int {
	type scored struct {
		idx   int
		score float64
	}
	var hits []scored
	for i, q := range profiles {
		s, _, _ := pairScoreProfile(p, q)
		if s >= scoreAdjudicateMin {
			hits = append(hits, scored{i, s})
		}
	}
	sort.Slice(hits, func(i, j int) bool { return hits[i].score > hits[j].score })
	out := make([]int, len(hits))
	for i, h := range hits {
		out[i] = h.idx
	}
	return out
}

// candidateToLinks converts discovery evidence into decision evidence links
// for attaching to a confirmed decision — preserving source key + quote.
func candidateToLinks(c Candidate) []decisions.EvidenceLink {
	out := make([]decisions.EvidenceLink, 0, len(c.Evidence))
	seen := map[string]bool{}
	for _, e := range c.Evidence {
		k := strings.ToLower(e.SourceKey) + "|" + normalizeForMatch(e.Quote)
		if seen[k] {
			continue
		}
		seen[k] = true
		label := e.SourceKey
		if e.CommentID != "" {
			label = fmt.Sprintf("%s comment %s", e.SourceKey, e.CommentID)
		}
		out = append(out, decisions.EvidenceLink{
			Type:   "jira",
			Label:  label,
			Detail: e.Quote,
		})
	}
	return out
}
