package monitor

import (
	"context"
	"time"

	"tripwireserver/internal/decisions"
)

// Generator is the slice of the AI client semantic rules need.
type Generator interface {
	Generate(ctx context.Context, prompt string) (string, error)
}

// Evaluate runs the central evaluation engine for ONE tripwire on ONE
// decision. It is the single implementation used by both the scheduler and
// the manual "Evaluate All" endpoint — there is no second code path.
//
// Dispatch order: deterministic rules first (deadline, blocked, stalled,
// bug surge), then the AI-assisted semantic path for rules that need
// language understanding (scope creep, dependency blocked, contradiction).
// Every path ends in a tri-state result; missing evidence can only produce
// Unknown.
func Evaluate(ctx context.Context, gen Generator, d *decisions.Decision, tw decisions.Tripwire, all []IssueSnapshot, now time.Time) (*EvalResult, error) {
	// Deterministic rules see ONLY linked evidence — an unrelated issue that
	// happens to share a vendor name must never fire a deadline/blocked rule.
	linked := relevantSnapshots(d, tw, all)

	if r := evalDeadline(d, tw, linked, now); r != nil {
		return r, nil
	}
	// Snapshot-dependent deterministic rules only apply to sources we actually
	// store evidence for — a GitHub/Manual tripwire must never be judged by
	// Jira issue status. evalDeadline stays universal: dates are
	// source-agnostic and degrade to Unknown without evidence.
	connected := tw.DataSource == "Jira" || tw.DataSource == "Confluence"
	if connected {
		if r := evalBlocked(tw, linked); r != nil {
			return r, nil
		}
		if r := evalStalled(tw, linked, now); r != nil {
			return r, nil
		}
		if r := evalBugSurge(tw, linked); r != nil {
			return r, nil
		}
	} else {
		return &EvalResult{Outcome: OutcomeUnknown, Reason: "external metrics required — no connected evidence source"}, nil
	}

	// Semantic evaluation is the general-purpose judge: ANY connected-source
	// tripwire no deterministic rule claimed goes to the AI with the full
	// context tier. Gemini's conditionType labels are unreliable (a
	// "StatusChange" tripwire can really be a contradiction watch), so we
	// don't gate on keyword matching — the AI reads the actual condition.
	snaps, linkedKeys := contextualSnapshots(d, tw, all, linked)
	return evalSemantic(ctx, gen, d, tw, snaps, linkedKeys)
}
