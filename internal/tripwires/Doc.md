# Tripwires API

Tripwires are AI-generated monitoring conditions derived from a decision's
assumptions. They are stored **embedded on the decision document**
(`decisions.tripwires[]`) — there is no separate collection. This domain adds
the generation pipeline and a flattened list endpoint.

## Data model

```json
{
  "id": "tw-6b23dd2b414bed3396cc649a",
  "name": "MoMo Callback Reliability",
  "description": "Monitors payment confirmation callbacks ...",
  "decisionId": "d-6b23d90df2dfb230b55076d2",
  "decisionTitle": "Use MTN Mobile Money as the primary payment provider ...",
  "assumption": "MTN will provide reliable payment confirmation callbacks ...",
  "conditionType": "Threshold",
  "conditionSummary": "Callback failure or timeout rate exceeds 2% ...",
  "deadline": "> 2% failure rate",
  "evaluationMethod": "Scheduled",
  "dataSource": "Jira",
  "evaluationScope": "External",
  "externalMetrics": "Payment callback failure rate and p95 latency from the MTN MoMo API — needed to verify the <2% failure assumption",
  "lastChecked": "Never",
  "lastResult": "Awaiting first check",
  "status": "Monitoring"
}
```

| Field | Values |
|-------|--------|
| `conditionType` | `Deadline` · `Threshold` · `StatusChange` · `Keyword` · `Manual` |
| `evaluationMethod` | `Scheduled` · `Event-driven` (defaults to `Scheduled`) |
| `dataSource` | `Jira` · `Confluence` · `GitHub` · `Manual` |
| `status` | `Monitoring` (generation always creates `Monitoring`) |
| `deadline`, `assumption`, `evaluationMethod`, `externalMetrics` | optional (`omitempty`) |
| `evaluationScope` | `Connected` — Jira/Confluence/GitHub evidence can evaluate it · `External` — needs metrics TRIPWIRE cannot access |

**External tripwires** carry `externalMetrics`: a plain-language note naming
the metrics that must be monitored and why they matter to the decision.
TRIPWIRE *defines* the monitoring requirement only — it does not submit
metrics, perform manual evaluation, or run external monitoring integrations.
Tripwires stored before scope tracking existed return `"evaluationScope": ""`;
consumers should infer `External` when `dataSource` is `Manual`, else
`Connected` (the `GET /tripwires` endpoint applies this normalisation).

## `POST /api/v1/tripwires/generate`

Derives tripwires for a decision via Gemini and persists them.

**Request**

```json
{ "decisionId": "VP-1" }
```

`decisionId` accepts the internal `d-...` id **or** the decision `reference`
(e.g. `VP-1`, `NXP-1`).

**Response `200 OK`**

```json
{ "tripwires": [ { /* Tripwire objects, see above */ } ] }
```

**Behaviour**

- **Idempotent** — if the decision already has tripwires they are returned
  unchanged; Gemini is not called again. (Regeneration is not yet supported.)
- Returns `400` if `decisionId` is missing, `404` if the decision doesn't
  exist, `503` if `GEMINI_API_KEY` is not configured, `502` if Gemini fails
  or produces no valid tripwires, `400`-class error if the decision has no
  assumptions to monitor.

**Selection criteria (enforced via prompt + validation)**

Gemini only suggests a tripwire when all five hold: decision relevance,
assumption dependency, monitorability (observable evidence source),
measurability (a specific condition/threshold), and actionability. Max 5 per
decision; suggestions with missing name/condition or invalid enums are
dropped, and duplicates within a batch are collapsed.

For each suggestion Gemini must also classify `evaluationScope`:

- **`Connected`** — the evidence lives in Jira issues/comments, Confluence
  pages, or GitHub repos that TRIPWIRE already integrates with.
- **`External`** — the condition needs metrics or signals from systems
  TRIPWIRE cannot access (payment-provider APIs, APM latency, uptime, cost…).
  These must include `externalMetrics` describing what to monitor and why.

If `evaluationScope` is omitted, it is inferred from `dataSource`
(`Manual` → `External`, otherwise `Connected`). An unrecognised scope value
rejects the suggestion.

## `GET /api/v1/tripwires`

Returns every tripwire across all decisions (flattened), `[]` when none.

```json
[ { /* Tripwire objects */ } ]
```

## Errors

| Status | When |
|--------|------|
| `400` | Missing `decisionId`, or decision has no assumptions |
| `404` | `{"error":"decision not found"}` |
| `502` | `{"error":"tripwire generation failed"}` — Gemini error or zero valid suggestions |
| `503` | `{"error":"gemini api key not configured"}` |
| `500` | `{"error":"failed to list tripwires"}` (GET only) |
