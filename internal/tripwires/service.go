// Package tripwires owns AI-generated monitoring conditions derived from
// registered decisions and their assumptions. Tripwires are stored embedded
// on the decision document; this package adds the generation pipeline
// (decision → Gemini → validate → persist) and the flattened list endpoint.
package tripwires

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"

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

// ErrNothingToMonitor is returned when Gemini legitimately finds no
// monitorable conditions in the decision's assumptions — an empty result,
// not a failure.
var ErrNothingToMonitor = fmt.Errorf("no monitorable assumptions found for this decision")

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

	prompt := buildPrompt(d)
	var suggestions []aiSuggestion
	var lastRaw string
	for attempt := 1; attempt <= 2; attempt++ {
		raw, err := s.gemini.Generate(ctx, prompt)
		if err != nil {
			return nil, fmt.Errorf("gemini generation failed: %w", err)
		}
		lastRaw = raw
		suggestions, err = parseSuggestions(raw)
		if err == nil && len(suggestions) > 0 {
			break
		}
		if attempt == 1 {
			util.Warn("gemini returned no usable suggestions, retrying",
				"decision", d.Reference, "parse_err", err)
		}
	}
	if len(suggestions) == 0 {
		snippet := lastRaw
		if len(snippet) > 300 {
			snippet = snippet[:300]
		}
		util.Warn("gemini produced no suggestions", "decision", d.Reference, "raw", snippet)
		if strings.Contains(lastRaw, "[]") {
			return nil, ErrNothingToMonitor
		}
		return nil, fmt.Errorf("gemini produced no valid tripwires")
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
			Deadline:         groundedDeadline(sanitizeDeadline(sug.Deadline), d),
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
		return nil, ErrNothingToMonitor
	}

	if err := s.decisions.SetTripwires(ctx, d.ID, tripwires); err != nil {
		return nil, fmt.Errorf("saving tripwires: %w", err)
	}
	util.Info("tripwires generated", "decision", d.Reference, "count", len(tripwires))
	return tripwires, nil
}

// groundedDeadline enforces "never invent a date" deterministically: a
// deadline survives only when the SAME calendar date is attested somewhere
// in the decision's own data (title, rationale, assumptions, evidence,
// review dates). Gemini frequently emits plausible-looking hallucinated
// dates — format validation alone can't catch those, so we check the date
// actually appears in the source material. Unattested dates are dropped;
// the tripwire itself is kept.
func groundedDeadline(deadline string, d *decisions.Decision) string {
	if deadline == "" {
		return ""
	}
	if !deadlineAttested(deadline, d) {
		util.Warn("tripwire deadline dropped: date not present in decision data",
			"deadline", deadline, "decision", d.Reference)
		return ""
	}
	return deadline
}

// dateRe finds ISO dates in free text.
var dateRe = regexp.MustCompile(`\b(20\d{2})-(\d{2})-(\d{2})\b`)

// monthDateRe finds "November 1, 2024" / "1 November 2024" style dates.
var monthDateRe = regexp.MustCompile(`(?i)\b(?:(January|February|March|April|May|June|July|August|September|October|November|December)\s+(\d{1,2})(?:st|nd|rd|th)?,?\s+(20\d{2})|(\d{1,2})(?:st|nd|rd|th)?\s+(January|February|March|April|May|June|July|August|September|October|November|December)\s*,?\s*(20\d{2}))\b`)

var monthIndex = map[string]int{
	"january": 1, "february": 2, "march": 3, "april": 4, "may": 5, "june": 6,
	"july": 7, "august": 8, "september": 9, "october": 10, "november": 11, "december": 12,
}

// attestedDates extracts every calendar date mentioned in the decision's
// text fields, normalised to YYYY-MM-DD.
func attestedDates(d *decisions.Decision) map[string]bool {
	out := map[string]bool{}
	add := func(text string) {
		for _, m := range dateRe.FindAllStringSubmatch(text, -1) {
			out[m[1]+"-"+m[2]+"-"+m[3]] = true
		}
		for _, m := range monthDateRe.FindAllStringSubmatch(text, -1) {
			var monthName, day, year string
			if m[1] != "" {
				monthName, day, year = m[1], m[2], m[3]
			} else {
				day, monthName, year = m[4], m[5], m[6]
			}
			mi := monthIndex[strings.ToLower(monthName)]
			if mi == 0 {
				continue
			}
			out[fmt.Sprintf("%s-%02d-%02d", year, mi, atoi(day))] = true
		}
	}

	add(d.Title)
	add(d.WhatDecided)
	add(d.WhyDecided)
	add(d.NextReview)
	add(d.LastReviewed)
	for _, a := range d.Assumptions {
		add(a.Statement)
		add(a.Description)
	}
	for _, e := range d.Evidence {
		add(e.Label)
		add(e.Detail)
	}
	for _, r := range d.Rejected {
		add(r.Option)
		add(r.Reason)
	}
	return out
}

func atoi(s string) int {
	n := 0
	for _, r := range s {
		if r < '0' || r > '9' {
			return 0
		}
		n = n*10 + int(r-'0')
	}
	return n
}

func deadlineAttested(deadline string, d *decisions.Decision) bool {
	return attestedDates(d)[deadline]
}

// sanitizeDeadline guarantees a deadline is never silently invented: only a
// strict YYYY-MM-DD calendar date survives. Anything else — hallucinated
// dates in other formats, threshold prose like "> 5%", empty strings — is
// dropped. Threshold-style conditions belong in ConditionSummary.
func sanitizeDeadline(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if _, err := time.Parse("2006-01-02", raw); err != nil {
		util.Warn("tripwire deadline rejected: not a YYYY-MM-DD date", "value", raw)
		return ""
	}
	return raw
}

// CreateTripwireRequest is the POST /api/v1/tripwires body for manually
// defined rules (the AI path uses /generate instead).
type CreateTripwireRequest struct {
	DecisionID       string `json:"decisionId" binding:"required"`
	Name             string `json:"name" binding:"required"`
	Description      string `json:"description"`
	ConditionType    string `json:"conditionType"`
	ConditionSummary string `json:"conditionSummary"`
	Deadline         string `json:"deadline"`
	DataSource       string `json:"dataSource"`
	Assumption       string `json:"assumption"`
}

// Create persists a manually-defined tripwire on its parent decision.
// Deadline-typed rules MUST carry a valid date — a deadline rule without a
// deadline can never fire meaningfully, so we reject rather than store a
// bogus one. Other types may omit it.
func (s *Service) Create(ctx context.Context, req CreateTripwireRequest) (*decisions.Tripwire, error) {
	d, err := s.decisions.Get(ctx, req.DecisionID)
	if err != nil {
		return nil, err
	}
	deadline := sanitizeDeadline(req.Deadline)
	if req.Deadline != "" && deadline == "" {
		return nil, fmt.Errorf("deadline must be a valid YYYY-MM-DD date")
	}
	if strings.EqualFold(req.ConditionType, "Deadline") && deadline == "" {
		return nil, fmt.Errorf("deadline-type tripwires require a deadline (YYYY-MM-DD)")
	}

	tw := decisions.Tripwire{
		ID:               "tw-" + primitive.NewObjectID().Hex(),
		Name:             strings.TrimSpace(req.Name),
		Description:      strings.TrimSpace(req.Description),
		DecisionID:       d.ID,
		DecisionTitle:    d.Title,
		Assumption:       strings.TrimSpace(req.Assumption),
		ConditionType:    req.ConditionType,
		ConditionSummary: strings.TrimSpace(req.ConditionSummary),
		Deadline:         deadline,
		DataSource:       req.DataSource,
		EvaluationScope:  evalScopeRequest(req.DataSource),
		EvaluationMethod: "Scheduled",
		LastChecked:      "Never",
		LastResult:       "Awaiting first check",
		Status:           "Monitoring",
	}
	if err := s.decisions.AddTripwire(ctx, d.ID, tw); err != nil {
		return nil, fmt.Errorf("saving tripwire: %w", err)
	}
	util.Info("tripwire created", "decision", d.Reference, "tripwire", tw.Name)
	return &tw, nil
}

// UpdateDeadlineRequest is the PATCH /api/v1/tripwires/:id body. Deadline is
// a pointer so "" explicitly clears the date while an absent field is a no-op.
type UpdateDeadlineRequest struct {
	Deadline *string `json:"deadline"`
}

// UpdateDeadline corrects a stored tripwire deadline — e.g. clearing a date
// Gemini invented before grounding checks existed. Pass "" to remove it.
// Tripwires are embedded on decision docs, so we locate the parent decision,
// mutate its embedded slice, and persist via SetTripwires.
func (s *Service) UpdateDeadline(ctx context.Context, tripwireID string, deadline string) (*decisions.Tripwire, error) {
	deadline = strings.TrimSpace(deadline)
	if deadline != "" {
		if _, err := time.Parse("2006-01-02", deadline); err != nil {
			return nil, fmt.Errorf("deadline must be a valid YYYY-MM-DD date")
		}
	}

	all, err := s.decisions.List(ctx)
	if err != nil {
		return nil, err
	}
	for i := range all {
		for j := range all[i].Tripwires {
			if all[i].Tripwires[j].ID != tripwireID {
				continue
			}
			all[i].Tripwires[j].Deadline = deadline
			if err := s.decisions.SetTripwires(ctx, all[i].ID, all[i].Tripwires); err != nil {
				return nil, fmt.Errorf("saving tripwire: %w", err)
			}
			util.Info("tripwire deadline updated", "tripwire", tripwireID, "deadline", deadline)
			return &all[i].Tripwires[j], nil
		}
	}
	return nil, decisions.ErrNotFound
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
- "deadline": a specific calendar date (YYYY-MM-DD) ONLY when a real date for this condition appears in the decision data above and is relevant to what is monitored — otherwise "". NEVER invent, estimate or assume a date. Threshold conditions (e.g. "> 5% failure rate") belong in conditionSummary, not deadline.
- "evaluationMethod": Scheduled | Event-driven
- "dataSource": Jira | Confluence | GitHub | Manual — pick the most plausible evidence source
- "evaluationScope": "Connected" if TRIPWIRE's connected sources (Jira issues/comments, Confluence pages, GitHub repos) contain evidence that can evaluate this tripwire; "External" if it requires metrics or signals from systems TRIPWIRE cannot access (e.g. payment failure rates, API latency, uptime, cost).
- "externalMetrics": ONLY when evaluationScope is "External" — name the specific metrics that must be monitored and explain why they matter to this decision (e.g. "Payment callback failure rate and p95 latency from the MTN MoMo API — needed to verify the <2% failure assumption"). Use "" for Connected tripwires.

TRIPWIRE defines monitoring requirements; it does not collect external metrics itself. Be honest about scope — do not label a tripwire "Connected" if the evidence genuinely lives outside Jira/Confluence/GitHub.

Respond with ONLY a JSON array, no markdown fences:
[{"name":"...","description":"...","assumption":"...","conditionType":"Threshold","conditionSummary":"...","deadline":"...","evaluationMethod":"Scheduled","dataSource":"Jira","evaluationScope":"Connected","externalMetrics":""}]

If no assumption qualifies, return []. Only return [] when truly nothing can be monitored — a vague or early-stage assumption can still deserve a Keyword or Manual watch tripwire that flags when evidence appears or a human should review it. It's better to return one honest watch tripwire than none.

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

// connectedSource reports whether TRIPWIRE actually stores evidence for a
// data source today. Only Jira (and Confluence, forward-looking) have
// snapshots the evaluator can read — anything else can only ever be
// External, no matter what the model claims.
func connectedSource(dataSource string) bool {
	return dataSource == "Jira" || dataSource == "Confluence"
}

// scope resolves the evaluation scope, defaulting sensibly when Gemini omits
// it: Manual data sources imply external metrics; product sources imply
// connected evidence. A "Connected" claim for a source we can't read is
// downgraded to External — honest scope over optimistic labeling.
func scope(s aiSuggestion) string {
	if s.EvaluationScope == "Connected" || s.EvaluationScope == "External" {
		if s.EvaluationScope == "Connected" && !connectedSource(s.DataSource) {
			return "External"
		}
		return s.EvaluationScope
	}
	return evalScopeRequest(s.DataSource)
}

// evalScopeRequest resolves scope for manually-created tripwires.
func evalScopeRequest(dataSource string) string {
	if connectedSource(dataSource) {
		return "Connected"
	}
	return "External"
}

func inferScope(dataSource string) string { return evalScopeRequest(dataSource) }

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
