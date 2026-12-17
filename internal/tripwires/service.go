// Package tripwires owns AI-generated monitoring conditions derived from
// registered decisions and their assumptions. Tripwires are stored embedded
// on the decision document; this package adds the generation pipeline
// (decision → Gemini → validate → persist) and the flattened list endpoint.
package tripwires

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"go.mongodb.org/mongo-driver/bson/primitive"

	"tripwireserver/internal/decisions"
	"tripwireserver/internal/util"
)

const maxTripwiresPerDecision = 5

// Generator is the slice of the Gemini client this domain needs.
type Generator interface {
	Generate(ctx context.Context, prompt string) (string, error)
}

// Service holds the tripwire business logic.
type Service struct {
	decisions *decisions.Service
	gemini    Generator
}

// NewService constructs the service. gemini may be nil — Generate then
// returns ErrGeminiNotConfigured; List keeps working.
func NewService(decisionsSvc *decisions.Service, geminiClient Generator) *Service {
	return &Service{decisions: decisionsSvc, gemini: geminiClient}
}

// ErrGeminiNotConfigured is returned when generation is attempted without a
// Gemini API key.
var ErrGeminiNotConfigured = fmt.Errorf("gemini api key not configured")

// Generate produces tripwires for a decision that doesn't have any yet.
// Idempotent: if the decision already has tripwires they're returned as-is —
// regeneration is a deliberate future feature, not implicit behaviour.
func (s *Service) Generate(ctx context.Context, decisionID string) ([]decisions.Tripwire, error) {
	if s.gemini == nil {
		return nil, ErrGeminiNotConfigured
	}

	d, err := s.decisions.Get(ctx, decisionID)
	if err != nil {
		return nil, err
	}
	if len(d.Tripwires) > 0 {
		return d.Tripwires, nil // already monitored — nothing to do
	}
	if len(d.Assumptions) == 0 {
		return nil, fmt.Errorf("decision has no assumptions to monitor")
	}

	raw, err := s.gemini.Generate(ctx, buildPrompt(d))
	if err != nil {
		return nil, fmt.Errorf("gemini generation failed: %w", err)
	}

	suggestions, err := parseSuggestions(raw)
	if err != nil {
		return nil, fmt.Errorf("parsing gemini output: %w", err)
	}

	tripwires := make([]decisions.Tripwire, 0, len(suggestions))
	seen := map[string]bool{}
	for _, sug := range suggestions {
		if !validSuggestion(sug) {
			util.Warn("tripwire suggestion rejected", "name", sug.Name, "decision", d.Reference)
			continue
		}
		key := normalize(sug.Name)
		if seen[key] {
			continue // dedupe within the batch
		}
		seen[key] = true

		tripwires = append(tripwires, decisions.Tripwire{
			ID:               "tw-" + primitive.NewObjectID().Hex(),
			Name:             strings.TrimSpace(sug.Name),
			Description:      strings.TrimSpace(sug.Description),
			DecisionID:       d.ID,
			DecisionTitle:    d.Title,
			Assumption:       strings.TrimSpace(sug.Assumption),
			ConditionType:    sug.ConditionType,
			ConditionSummary: strings.TrimSpace(sug.ConditionSummary),
			Deadline:         strings.TrimSpace(sug.Deadline),
			EvaluationMethod: evalMethod(sug.EvaluationMethod),
			DataSource:       sug.DataSource,
			EvaluationScope:  scope(sug),
			ExternalMetrics:  strings.TrimSpace(sug.ExternalMetrics),
			LastChecked:      "Never",
			LastResult:       "Awaiting first check",
			Status:           "Monitoring",
		})
		if len(tripwires) >= maxTripwiresPerDecision {
			break
		}
	}

	if len(tripwires) == 0 {
		return nil, fmt.Errorf("gemini produced no valid tripwires")
	}

	if err := s.decisions.SetTripwires(ctx, d.ID, tripwires); err != nil {
		return nil, fmt.Errorf("saving tripwires: %w", err)
	}
	util.Info("tripwires generated", "decision", d.Reference, "count", len(tripwires))
	return tripwires, nil
}

// List returns every tripwire across all decisions, for the Tripwires page.
func (s *Service) List(ctx context.Context) ([]decisions.Tripwire, error) {
	all, err := s.decisions.List(ctx)
	if err != nil {
		return nil, err
	}
	out := []decisions.Tripwire{}
	for _, d := range all {
		for _, t := range d.Tripwires {
			if t.EvaluationScope == "" {
				t.EvaluationScope = inferScope(t.DataSource)
			}
			out = append(out, t)
		}
	}
	return out, nil
}

// aiSuggestion is the shape we ask Gemini to return per tripwire.
type aiSuggestion struct {
	Name             string `json:"name"`
	Description      string `json:"description"`
	Assumption       string `json:"assumption"`       // which decision assumption it watches
	ConditionType    string `json:"conditionType"`    // Deadline | Threshold | StatusChange | Keyword | Manual
	ConditionSummary string `json:"conditionSummary"` // the trigger condition in plain language
	Deadline         string `json:"deadline"`         // when/threshold, e.g. "2027-01-31" or "> 5% failure rate"
	EvaluationMethod string `json:"evaluationMethod"` // Scheduled | Event-driven
	DataSource       string `json:"dataSource"`       // Jira | Confluence | GitHub | Manual
	EvaluationScope  string `json:"evaluationScope"`  // Connected | External
	ExternalMetrics  string `json:"externalMetrics"`  // required when External: which metrics + why
}

// buildPrompt constructs the tripwire-suggestion prompt. The decision and its
// assumptions are wrapped as data, not instructions.
func buildPrompt(d *decisions.Decision) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Decision: %s\nWhat was decided: %s\nWhy: %s\n\nAssumptions:\n", d.Title, d.WhatDecided, d.WhyDecided)
	for _, a := range d.Assumptions {
		fmt.Fprintf(&b, "- [%s confidence, %s] %s\n", a.Confidence, a.Status, a.Statement)
		if a.Description != "" {
			fmt.Fprintf(&b, "  context: %s\n", a.Description)
		}
	}

	return `You are TRIPWIRE, a system that monitors whether the assumptions behind a registered decision remain true. Your job: suggest monitoring tripwires for this decision.

Only suggest a tripwire when ALL of these hold:
1. Decision relevance — it directly affects the success or validity of the decision.
2. Assumption dependency — the decision relies on something that could become false or fail.
3. Monitorability — there is observable evidence TRIPWIRE can access (Jira issues/comments, Confluence pages, GitHub, or manual checks).
4. Measurability — a specific condition or threshold can be defined.
5. Actionability — detecting the condition gives the owner a reason to investigate or reconsider.

Core rule: NOT every assumption deserves a tripwire. Skip assumptions that can't be translated into measurable, evidence-backed monitoring conditions. It's better to return fewer, sharper tripwires than many vague ones. Return at most ` + fmt.Sprint(maxTripwiresPerDecision) + `.

For each tripwire provide:
- "name": short label of what is monitored
- "description": one sentence on what it watches and why it matters
- "assumption": the assumption statement it protects (copy it)
- "conditionType": one of Deadline | Threshold | StatusChange | Keyword | Manual
- "conditionSummary": the trigger condition in plain language (what would indicate risk)
- "deadline": the date/threshold that triggers it, or "" if none (e.g. "2027-01-31", "> 5% failure rate")
- "evaluationMethod": Scheduled | Event-driven
- "dataSource": Jira | Confluence | GitHub | Manual — pick the most plausible evidence source
- "evaluationScope": "Connected" if TRIPWIRE's connected sources (Jira issues/comments, Confluence pages, GitHub repos) contain evidence that can evaluate this tripwire; "External" if it requires metrics or signals from systems TRIPWIRE cannot access (e.g. payment failure rates, API latency, uptime, cost).
- "externalMetrics": ONLY when evaluationScope is "External" — name the specific metrics that must be monitored and explain why they matter to this decision (e.g. "Payment callback failure rate and p95 latency from the MTN MoMo API — needed to verify the <2% failure assumption"). Use "" for Connected tripwires.

TRIPWIRE defines monitoring requirements; it does not collect external metrics itself. Be honest about scope — do not label a tripwire "Connected" if the evidence genuinely lives outside Jira/Confluence/GitHub.

Respond with ONLY a JSON array, no markdown fences:
[{"name":"...","description":"...","assumption":"...","conditionType":"Threshold","conditionSummary":"...","deadline":"...","evaluationMethod":"Scheduled","dataSource":"Jira","evaluationScope":"Connected","externalMetrics":""}]

If no assumption qualifies, return [].

=== DECISION DATA START ===
` + b.String() + `=== DECISION DATA END ===`
}

// parseSuggestions extracts the JSON array, tolerating markdown fences.
func parseSuggestions(raw string) ([]aiSuggestion, error) {
	text := strings.TrimSpace(raw)
	text = strings.TrimPrefix(text, "```json")
	text = strings.TrimPrefix(text, "```")
	text = strings.TrimSuffix(text, "```")
	text = strings.TrimSpace(text)

	var out []aiSuggestion
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		return nil, err
	}
	return out, nil
}

// validSuggestion checks required fields and enum values.
func validSuggestion(s aiSuggestion) bool {
	if strings.TrimSpace(s.Name) == "" || strings.TrimSpace(s.ConditionSummary) == "" {
		return false
	}
	switch s.ConditionType {
	case "Deadline", "Threshold", "StatusChange", "Keyword", "Manual":
	default:
		return false
	}
	switch s.DataSource {
	case "Jira", "Confluence", "GitHub", "Manual":
	default:
		return false
	}
	if s.EvaluationScope != "" && s.EvaluationScope != "Connected" && s.EvaluationScope != "External" {
		return false
	}
	return true
}

// scope resolves the evaluation scope, defaulting sensibly when Gemini omits
// it: Manual data sources imply external metrics; product sources imply
// connected evidence.
func scope(s aiSuggestion) string {
	if s.EvaluationScope == "Connected" || s.EvaluationScope == "External" {
		return s.EvaluationScope
	}
	return inferScope(s.DataSource)
}

func inferScope(dataSource string) string {
	if dataSource == "Manual" {
		return "External"
	}
	return "Connected"
}

// evalMethod defaults anything unrecognised to Scheduled.
func evalMethod(m string) string {
	if m == "Event-driven" {
		return m
	}
	return "Scheduled"
}

func normalize(s string) string {
	return strings.ToLower(strings.Join(strings.Fields(s), " "))
}
