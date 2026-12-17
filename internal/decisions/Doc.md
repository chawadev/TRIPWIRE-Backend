# Decisions — API Docs

Package: `internal/decisions`

A **Decision** is an official, human-approved record of an important technical
or product choice — the thing TRIPWIRE monitors. Decisions are created two
ways:

1. **Manually** — `POST /api/v1/decisions` (this doc, "Register a decision")
2. **From discovery** — confirming a `Pending` candidate via
   `PATCH /api/v1/discovery/:id/status` creates one automatically (see
   `internal/discovery/Doc.md`)

## Data model

`Decision` (`models.go`) — stored in the `decisions` MongoDB collection:

```json
{
  "id": "d-6b23c299ee38067762d0f698",
  "title": "Use MongoDB for the decision registry",
  "reference": "NXP-1",
  "owner": "Chawanangwa Chipeta",
  "ownerRole": "Engineering Lead",
  "lifecycle": "Active",
  "health": "Healthy",
  "healthScore": 100,
  "createdAt": "2026-12-17",
  "lastReviewed": "2026-12-17",
  "nextReview": "2027-01-17",
  "project": "General",
  "whatDecided": "Store all decisions, candidates and sync state in MongoDB Atlas",
  "whyDecided": "Document model fits nested evidence and assumptions",
  "alternatives": [],
  "rejected": [{ "option": "Postgres", "reason": "Overkill for document-shaped data" }],
  "assumptions": [
    {
      "id": "a-new-0",
      "statement": "Atlas uptime meets 99.9%",
      "confidence": "Medium",
      "status": "Unverified",
      "description": "Verified on free tier SLA"
    }
  ],
  "tripwires": [],
  "evidence": [
    { "type": "jira", "label": "NXP-1", "detail": "Linked Jira issue" }
  ],
  "findings": [],
  "history": [
    { "date": "2026-12-17", "type": "discovery", "label": "Decision registered", "detail": "Registered via TRIPWIRE" }
  ]
}
```

### Field enums

| Field | Values |
|-------|--------|
| `lifecycle` | `Active` \| `Proposed` \| `Under Review` \| `Superseded` \| `Reversed` |
| `health` | `Healthy` \| `Watch` \| `At Risk` \| `Broken` \| `Critical` |
| `assumptions[].confidence` | `High` \| `Medium` \| `Low` (invalid → `Medium`) |
| `assumptions[].status` | `Valid` \| `Invalidated` \| `Unverified` (new ones start `Unverified`) |
| `evidence[].type` | `jira` \| `confluence` \| `commit` \| `finding` |
| `history[].type` | `health` \| `review` \| `update` \| `finding` \| `discovery` |

## `GET /api/v1/decisions`

Returns every decision, newest first (`createdAt` desc). Empty → `[]`.

## `GET /api/v1/decisions/:id`

Accepts the internal `id` (`d-...`) **or** the human `reference` (`NXP-12`,
`DEC-...`).

**Errors:** `404 {"error":"decision not found"}` · `500 {"error":"failed to get decision"}`

## `POST /api/v1/decisions` — register manually

Creates a decision. The frontend "Register Decision" modal on the Decisions
page posts this exact shape.

### Request body

| Field | Required | Notes |
|-------|----------|-------|
| `title` | ✅ | Short name of the choice |
| `whatDecided` | ✅ | The concrete decision |
| `owner` | ✅ | Person accountable |
| `reviewDate` | ✅ | `YYYY-MM-DD` → stored as `nextReview` |
| `rationale` | — | Why this over alternatives → `whyDecided` |
| `lifecycle` | — | Default `Active` |
| `jiraRefs` | — | Each becomes an `evidence` link; **first one becomes `reference`** |
| `confluenceRefs` | — | Same, `type:"confluence"` |
| `assumptions[]` | — | `{statement, confidence?, description?}` → `Unverified` |

```json
{
  "title": "Use MongoDB for the decision registry",
  "whatDecided": "Store all decisions, candidates and sync state in MongoDB Atlas",
  "rationale": "Document model fits nested evidence and assumptions",
  "owner": "Chawanangwa Chipeta",
  "lifecycle": "Active",
  "reviewDate": "2027-01-17",
  "jiraRefs": ["NXP-1"],
  "confluenceRefs": [],
  "assumptions": [
    { "statement": "Atlas uptime meets 99.9%", "confidence": "Medium", "description": "Free tier SLA" }
  ]
}
```

### Response `201 Created`

The created `Decision` object (shape above). Generated fields:

- `id` → `d-<objectId hex>`
- `reference` → first `jiraRefs` entry, else `DEC-<id suffix>`
- `health`/`healthScore` → `Healthy`/`100`
- `createdAt`/`lastReviewed` → today, `ownerRole` → `Engineering Lead`,
  `project` → `General`
- `history` → one `discovery` entry "Decision registered"

### Errors

| Status | When |
|--------|------|
| `400` | Missing `title`/`whatDecided`/`owner`/`reviewDate` — gin binding error listing each missing field |
| `500` | `{"error":"failed to register decision"}` |

## `PATCH /api/v1/decisions/:id` — update an existing decision

Partial update — only supplied fields change. `:id` may be the internal
`id` (`d-...`) or the `reference` (`NXP-12`). Used by the edit modal on the
frontend Decisions page.

### Request body (all fields optional)

```json
{
  "title": "Use MongoDB for transaction records",
  "whatDecided": "Store all transaction records in MongoDB Atlas",
  "rationale": "Updated reason after vendor evaluation",
  "owner": "Sara Lindqvist",
  "ownerRole": "Staff Engineer",
  "lifecycle": "Under Review",
  "nextReview": "2026-04-01",
  "project": "Payments",
  "alternatives": ["DynamoDB", "Postgres"],
  "assumptions": [
    { "id": "a-keep-1", "statement": "Replica lag stays under 5s", "confidence": "High" }
  ]
}
```

| Field | Notes |
|-------|-------|
| `rationale` | Maps to `whyDecided` |
| `nextReview` | `YYYY-MM-DD` |
| `assumptions` | **Replaces** the whole list. Send back existing `id`s to preserve them; missing ids get regenerated. Status resets to `Unverified` |
| `health`, `healthScore`, `evidence`, `tripwires`, `findings`, `history` | Not editable — managed by their own domains |

Every update appends a `history` entry: `{type:"update", label:"Decision
updated", detail:"Edited via TRIPWIRE"}` and bumps `lastReviewed` to today.

### Response `200 OK`

The updated `Decision` object.

### Errors

| Status | When |
|--------|------|
| `200`  | Updated |
| `400`  | Malformed JSON — `{"error":"invalid request body"}` |
| `404`  | `{"error":"decision not found"}` |
| `500`  | `{"error":"failed to update decision"}` — also returned when `title`/`whatDecided` would be emptied |

## Notes

- `tripwires`, `findings`, `alternatives`, `rejected` are stored embedded on
  the decision but start empty — their own domains populate them later.
- Confirmed discovery candidates reuse this same creation path
  (`decisions.Service.Register`), so manual and discovered decisions have
  identical structure.
