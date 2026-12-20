package tripwires

import (
	"testing"

	"tripwireserver/internal/decisions"
)

func TestSanitizeDeadline(t *testing.T) {
	cases := map[string]string{
		"2027-01-31":      "2027-01-31",
		" 2027-01-31  ":   "2027-01-31",
		"":                "",
		"2027-13-40":      "", // not a real calendar date
		"Jan 31, 2027":    "", // wrong format — prose dates aren't deadlines
		"> 5% failure":    "", // thresholds belong in conditionSummary
		"2027/01/31":      "",
		"next sprint end": "",
	}
	for in, want := range cases {
		if got := sanitizeDeadline(in); got != want {
			t.Errorf("sanitizeDeadline(%q) = %q, want %q", in, got, want)
		}
	}
}

func decisionWith(fields map[string]string) *decisions.Decision {
	d := &decisions.Decision{}
	for k, v := range fields {
		switch k {
		case "title":
			d.Title = v
		case "what":
			d.WhatDecided = v
		case "why":
			d.WhyDecided = v
		case "nextReview":
			d.NextReview = v
		}
	}
	d.Assumptions = []decisions.Assumption{{Statement: "Migration completes by 2026-12-18"}}
	d.Evidence = []decisions.EvidenceLink{{Label: "MOB-1", Detail: "launch planned for March 5, 2027"}}
	d.Rejected = []decisions.RejectedOption{{Option: "Big bang", Reason: "too risky"}}
	return d
}

func TestGroundedDeadline(t *testing.T) {
	d := decisionWith(nil)

	// Date attested in an assumption survives.
	if got := groundedDeadline("2026-12-18", d); got != "2026-12-18" {
		t.Errorf("attested ISO date dropped: got %q", got)
	}
	// Date attested in evidence as prose survives (normalised to ISO).
	if got := groundedDeadline("2027-03-05", d); got != "2027-03-05" {
		t.Errorf("attested prose date dropped: got %q", got)
	}
	// Hallucinated date is dropped.
	if got := groundedDeadline("2024-11-01", d); got != "" {
		t.Errorf("invented date survived grounding: got %q", got)
	}
	// Empty stays empty.
	if got := groundedDeadline("", d); got != "" {
		t.Errorf("empty deadline mutated: got %q", got)
	}
}

func TestAttestedDatesCoversAllFields(t *testing.T) {
	d := decisionWith(map[string]string{
		"title":      "Launch Q1",
		"what":       "Ship on 2027-01-15",
		"why":        "Board mandate",
		"nextReview": "2027-02-14",
	})
	d.Assumptions[0].Description = "Review on February 1, 2027"
	got := attestedDates(d)
	for _, want := range []string{"2027-01-15", "2027-02-14", "2027-02-01", "2026-12-18", "2027-03-05"} {
		if !got[want] {
			t.Errorf("attestedDates missing %s", want)
		}
	}
	if len(got) != 5 {
		t.Errorf("attestedDates found %d dates, want 5: %v", len(got), got)
	}
}

func TestScopeDowngradesUnconnectedSources(t *testing.T) {
	// Gemini claims "Connected" for GitHub — but we store no GitHub evidence,
	// so the scope must be downgraded to External.
	if got := scope(aiSuggestion{DataSource: "GitHub", EvaluationScope: "Connected"}); got != "External" {
		t.Errorf("GitHub/Connected should downgrade to External, got %q", got)
	}
	if got := scope(aiSuggestion{DataSource: "Manual", EvaluationScope: "Connected"}); got != "External" {
		t.Errorf("Manual/Connected should downgrade to External, got %q", got)
	}
	if got := scope(aiSuggestion{DataSource: "Jira", EvaluationScope: "Connected"}); got != "Connected" {
		t.Errorf("Jira/Connected should stay Connected, got %q", got)
	}
	if got := scope(aiSuggestion{DataSource: "GitHub"}); got != "External" {
		t.Errorf("GitHub with no scope claim should default External, got %q", got)
	}
	if got := scope(aiSuggestion{DataSource: "Jira"}); got != "Connected" {
		t.Errorf("Jira with no scope claim should default Connected, got %q", got)
	}
	// Explicit External is always respected.
	if got := scope(aiSuggestion{DataSource: "Jira", EvaluationScope: "External"}); got != "External" {
		t.Errorf("explicit External should be respected, got %q", got)
	}
}
