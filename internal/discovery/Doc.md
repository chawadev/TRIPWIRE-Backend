# Discovery — API Docs

Package: `internal/discovery`

Discovery candidates are **potential organisational decisions** mined from
Jira issues and comments by an AI pipeline. Humans review them in the
frontend (`/discovery` page) and confirm or dismiss them — nothing becomes a
real decision automatically.

## Data model

`Candidate` (`models.go`) — stored in the `discovery_candidates` MongoDB
collection:

```json
{
  "id": "dc-1",
  "statement": "We will use MTN as the primary payment provider for the first release.",
  "source": "NXP-12 description and comments",
  "sourceType": "jira",
  "rationale": "Extracted from epic description: \"MTN first because of market coverage\"",
  "owner": "Amara Osei",
  "confidence": "High",
  "suggestedAssumptions": ["MTN certification completes before launch"],
  "evidence": [
    {
      "sourceId": "10007",
      "sourceKey": "NXP-1",
      "commentId": "10001",
      "quote": "We decided to use MTN Mobile Money as the primary payment provider for the first public release"
    }
  ],
  "status": "Pending",
  "decisionId": "d-6b2393ba91a916147c9050d9"
}
```

`decisionId` is present only on `Confirmed` candidates — it links back to the
official decision created at confirmation time.

| Field | Values |
|-------|--------|
| `sourceType` | `jira` (confluence reserved for later) |
| `confidence` | `High` \| `Medium` \| `Low` |
| `status` | `Pending` → `Confirmed` \| `Dismissed` via the status endpoint below |
| `evidence[]` | Verbatim Jira passages proving the decision — `sourceId`/`sourceKey`/`commentId` pinpoint the exact issue and comment (`commentId` is `""` for issue fields/descriptions) |
| `decisionId` | Set on `Confirmed` candidates — id of the `decisions` document created from it |

## `PATCH /api/v1/discovery/:id`

Human editing of a **Pending** candidate. Every field is optional — only
supplied fields change. `evidence` and `status` are not editable here.

### Request body

```json
{
  "statement": "Use MTN Mobile Money as the primary payment provider...",
  "rationale": "Updated rationale after team review",
  "owner": "Amara Osei",
  "confidence": "High",
  "suggestedAssumptions": ["MTN certification completes before launch"]
}
```

`confidence` must be `High`/`Medium`/`Low` (invalid values are ignored);
`statement` cannot be emptied.

### Response `200 OK`

The updated `DiscoveryCandidate` object.

### Errors

| Status | When |
|--------|------|
| `200`  | Updated |
| `400`  | Malformed JSON body |
| `404`  | `{"error": "candidate not found"}` |
| `409`  | `{"error": "candidate has already been reviewed"}` — only `Pending` candidates are editable |
| `500`  | `{"error": "request failed"}` |

## `PATCH /api/v1/discovery/:id/status`

Confirms or dismisses a candidate. This is the human-review gate.

### Request body

```json
{ "status": "Confirmed" }
```

`status` ∈ `Confirmed | Dismissed`. Repeating the current status is
idempotent (`200`, no side effects).

### `Confirmed` — what happens

1. A full `Decision` document is created in the `decisions` collection via
   the decisions service:
   - `title`/`whatDecided` ← candidate `statement`
   - `whyDecided` ← candidate `rationale`, `owner` ← candidate `owner`
   - `reference` ← first Jira `sourceKey` from evidence (e.g. `NXP-1`)
   - `evidence` ← one `jira` link per unique source key
   - `assumptions` ← `suggestedAssumptions` as `Unverified` assumptions
   - lifecycle `Active`, health `Healthy`, review date = today + 30 days
   - `history` ← `{type:"discovery", label:"Decision registered"}`
2. The candidate's `status` → `Confirmed` and `decisionId` ← the new
   decision's id.

The new decision appears immediately in `GET /api/v1/decisions` and on the
frontend Decisions page.

### Response `200 OK`

The updated `DiscoveryCandidate` (including `decisionId` when confirmed).

### Errors

| Status | When |
|--------|------|
| `200`  | Transition applied (or already in that state) |
| `400`  | Missing/invalid `status` field |
| `404`  | `{"error": "candidate not found"}` |
| `409`  | `{"error": "candidate has already been reviewed"}` — e.g. confirming a `Dismissed` candidate |
| `500`  | `{"error": "request failed"}` |

## `GET /api/v1/discovery`

Returns all stored candidates, newest first.

### Response `200 OK`

```json
[
  {
    "id": "dc-a1b2c3d4",
    "statement": "...",
    "source": "NXP-12 comments",
    "sourceType": "jira",
    "rationale": "...",
    "owner": "Amara Osei",
    "confidence": "High",
    "suggestedAssumptions": ["..."],
    "evidence": [
      {
        "sourceId": "10007",
        "sourceKey": "NXP-1",
        "commentId": "10001",
        "quote": "We decided to use MTN Mobile Money as the primary payment provider..."
      }
    ],
    "status": "Pending"
  }
]
```

Empty collection → `[]` (never `null`).

### Errors

| Status | When |
|--------|------|
| `200`  | Always on success |
| `500`  | Mongo failure — `{"error": "failed to list candidates"}` |

## `POST /api/v1/integrations/jira/sync`

Runs the whole pipeline. Route is registered under the Jira integration
group (see `internal/integrations/jira/Doc.md`) but the handler lives here.

```
Jira issues + comments          (jira.Service.SearchIssues / GetIssueComments)
        │  plain-text evidence bundle (capped at ~60k chars)
        ▼
Gemini generateContent          (gemini.Client.Generate, temp 0.2, JSON mode)
        │  raw JSON array of candidates
        ▼
Validation                      required fields, enum checks,
        │                       ≥1 evidence item whose quote appears
        │                       verbatim in evidence AND cites real IDs
        ▼
MongoDB insert                  status = "Pending"
```

### Request body (optional)

```json
{ "jql": "project = \"NXP\"", "limit": 25 }
```

### Response `200 OK`

```json
{
  "issuesScanned": 25,
  "issuesSkipped": 23,
  "commentsScanned": 4,
  "candidatesFound": 2,
  "candidatesSaved": 1,
  "candidatesUpdated": 1,
  "duplicates": 0,
  "rejected": 0
}
```

The sync is **incremental**: issues are tracked in the `synced_issues`
collection and skipped when their Jira `updated` timestamp hasn't changed.
For changed issues, only new/edited comments enter the evidence bundle.
Candidates are deduplicated against existing candidates (Pending ones get
refreshed, Confirmed/Dismissed are left alone) and official decisions. See
`internal/integrations/jira/TechnicalDoc.md` for the full flow.

### Errors

| Status | When |
|--------|------|
| `200`  | Pipeline ran (zero candidates is a valid result) |
| `502`  | Jira or Gemini call failed |
| `503`  | `GEMINI_API_KEY` missing |

## `POST /api/v1/discovery/sync-evidence`

**Production sync path.** A Forge resolver collects issues + comments from
the customer's Jira via `asApp()` and submits them here; the backend runs
the *same* incremental diff → Gemini → validate → dedup → persist pipeline
under the request's tenant. Tenant identity comes from the authenticated
request context (see `internal/tenants/Doc.md`), never from the payload.

### Request body

```json
{
  "projectKey": "NXP",
  "limit": 25,
  "issues": [
    {
      "key": "NXP-1",
      "id": "10007",
      "summary": "Checkout rebuild",
      "description": "...plain text (ADF already flattened by the resolver)...",
      "type": "Task",
      "status": "In Progress",
      "updated": "2026-12-17T10:00:00.000+0000",
      "comments": [
        { "id": "10001", "author": "Amara Osei", "body": "We decided to ...",
          "created": "...", "updated": "..." }
      ]
    }
  ]
}
```

`issues` is required and must be non-empty. `limit` defaults to 25, max 50.
`projectKey` is recorded on the tenant record as its sync selection.

### Response `200 OK`

Identical `SyncResult` shape to `/integrations/jira/sync`.

### Errors

| Status | When |
|--------|------|
| `400` | Missing/empty `issues`, malformed body |
| `401/403` | Tenant auth failed / installation uninstalled |
| `502` | `{"error":"discovery sync failed"}` — Gemini failure |
| `503` | `{"error":"gemini api key not configured"}` |

## Tenant scoping

All candidate reads/writes and `synced_issues` state are filtered by the
tenant resolved from request context. Two installations can hold the same
Jira issue keys (`NXP-1`) without collision — the `synced_issues` unique
index is compound `{tenantId, key}`.

## Validation rules (what gets rejected)

A candidate is dropped (`rejected++`) when:

- `statement`, `source`, or `rationale` is empty, or `evidence` is empty
- `sourceType` isn't `jira`/`confluence`
- `confidence` isn't `High`/`Medium`/`Low`
- **No evidence item survives verification** — each item's `quote` must be a
  verbatim substring of the evidence (case-insensitive, whitespace-normalised),
  its `sourceKey`/`sourceId` must match an issue in the bundle, and a non-empty
  `commentId` must match a comment actually included. This is the
  anti-hallucination gate: the model must prove its claim by quoting the
  actual Jira text and citing where it came from.

## Configuration

| Env var | Required for | Notes |
|---------|--------------|-------|
| `ATLASSIAN_*` | sync | Jira credentials (see jira/Doc.md) |
| `GEMINI_API_KEY` | sync | Without it, `GET /discovery` works but sync → `503` |
| `GEMINI_MODEL` | sync | Optional, defaults to `gemini-3.5-flash-lite` (verified working on the free tier) |
| `JIRA_PROJECT_KEY` | sync | Default JQL scope when request has no `jql` |
| `MONGODB_*` | both | Candidate storage |

## Notes / limitations

- Sync is **synchronous** — a run with 25 issues + comments can take 30–60s
  (Jira calls + one Gemini call). Fine for a manual "Scan now" button; a
  background job/scheduled trigger would be better for production.
- Only the first ~60k chars of evidence are sent to Gemini; issues beyond
  that are truncated.
- Deduplication is normalised-statement matching (whitespace/case-insensitive,
  containment either direction for decisions). Near-duplicates that differ
  in wording can still slip through — a vector-similarity pass would be the
  next step.
- Comment fetch failures for a single issue are logged and skipped rather
  than failing the whole sync.
