# Tripwire — Jira Synchronisation Technical Documentation

This document describes the **incremental Jira → discovery sync pipeline**: how
Jira issues and comments are fetched, how MongoDB is used to skip unchanged
content, how evidence is sent to Gemini, and how results are deduplicated and
persisted.

Endpoints covered:

| Method | Endpoint | Purpose |
|---|---|---|
| `POST` | `/api/v1/integrations/jira/sync` | Run the sync pipeline |
| `GET`  | `/api/v1/integrations/jira/issues` | List/search issues (metadata only) |
| `GET`  | `/api/v1/integrations/jira/issues/:key` | Get one issue |
| `GET`  | `/api/v1/discovery` | List stored candidates (lives in `internal/discovery`) |

---

## 1. Jira synchronisation flow

```
Jira issues ──► Mongo check ──► changed? ──► comments ──► evidence ──► Gemini
                    │                            │                        │
                    │ unchanged → SKIP           │ diff vs stored         ▼
                    ▼                            ▼                   validate
             synced_issues (state)        changed comments only    + dedupe
                                                                      │
                                            discovery_candidates ◄───┘
                                            synced_issues (update)
```

### Step 1 — Fetch Jira issues

`jira.Service.SearchIssues` calls `GET /rest/api/{v}/search/jql` with the
request's `jql` (default: `project = "<JIRA_PROJECT_KEY>" ORDER BY updated DESC`)
and fields `summary,description,issuetype,status,priority,assignee,labels,duedate,created,updated`.
Results are capped by `limit` (default 25, max 50).

### Step 2 — Check MongoDB

Each issue key is looked up in the **`synced_issues`** collection:

```json
{
  "issueId": "10007",
  "key": "NXP-1",
  "updated": "2026-12-16T12:49:20.493+0200",
  "commentStates": { "10001": "2026-12-16T13:00:00.000+0200" },
  "lastSyncedAt": "2026-12-17T08:00:00Z"
}
```

`updated` is Jira's issue-level timestamp — it bumps on **any** change (fields,
comments, status). `commentStates` maps comment ID → comment `updated`
timestamp for finer-grained diffing.

### Step 3 — Compare timestamps

| State | Condition | Action |
|---|---|---|
| **New issue** | No `synced_issues` record | Process — collect all evidence |
| **Updated issue** | `issue.Updated` ≠ stored `updated` | Reprocess — collect changed evidence |
| **Unchanged issue** | `issue.Updated` == stored `updated` | Skip entirely — no comment fetch, no Gemini |

### Step 4 — Collect comments

For new/updated issues only, `GET /issue/{key}/comment` is called. Comments
are diffed against `commentStates`: only **new or edited** comments go into
the evidence bundle (for a new issue, all comments qualify). ADF bodies are
flattened to plain text via `ParseADF`.

### Step 5 — Prepare evidence package

Plain-text bundle, capped at ~60k chars. Issue headers and comments carry
**machine-readable IDs** so Gemini can cite exactly where each quote came
from:

```
=== NXP-1 | id=10007 | MTN Mobile Money Integration (Task, In Progress) ===
Description: ...
[comment id=10001, 2026-12-16T13:00 by Amara Osei]: We decided to use MTN ...
```

The set of valid `sourceKey → sourceId` pairs and comment IDs is tracked
during collection and used to validate the model's citations (step 7).

### Step 6 — Send evidence to Gemini

`POST /v1beta/models/{model}:generateContent` with `responseMimeType:
application/json`, temperature 0.2. The prompt demands that every candidate
include an `evidence` array — the **actual Jira sentence/passage** proving
the decision exists — the complete sentence(s), copied verbatim and ending
at a natural sentence boundary (never truncated mid-sentence) — plus the
`sourceId`/`sourceKey`/`commentId` it was taken from. Retries transient
failures (429/5xx, network) up to 3 attempts with 5s/10s backoff — the free
tier regularly returns 503 "high demand" spikes.

Expected candidate shape:

```json
{
  "statement": "Use MTN Mobile Money as the primary payment provider...",
  "source": "NXP-1 comments",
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
      "quote": "We decided to use MTN Mobile Money as the primary payment provider for the first public release"
    }
  ]
}
```

### Step 7 — Validate and deduplicate

Per candidate, in order:

1. **Field validation** — statement/source/rationale non-empty, `evidence`
   non-empty; `sourceType ∈ {jira, confluence}`;
   `confidence ∈ {High, Medium, Low}`.
2. **Evidence verification** — each evidence item must pass all of:
   - `quote` appears verbatim (whitespace-normalised, case-insensitive) in
     the evidence bundle
   - `sourceKey` exists in the bundle **and** `sourceId` matches its numeric id
   - non-empty `commentId` exists among the comments included in the bundle

   Only surviving items are stored. A candidate with **zero** verified items
   is rejected — traceability is mandatory, not optional.
3. **Candidate dedup** — normalised statement matched against all existing
   `discovery_candidates`:
   - match + status `Pending` → **update** rationale/source/owner/confidence/assumptions
   - match + `Confirmed`/`Dismissed` → skip (human decision, don't touch)
   - no match → **insert** as `Pending`
4. **Decision dedup** — normalised statement matched against official
   `decisions` (title + whatDecided, containment either direction, min length
   15 chars) → skip as duplicate.

### Step 8 — Save results

- New candidates → inserted into `discovery_candidates` (`dc-<objectId hex>`)
- Updated candidates → `UpdateOne` on the existing doc
- `synced_issues` records upserted with the new `updated` timestamp and full
  comment-state map — **only after** a successful Gemini pass, so a failed
  sync doesn't mark issues as processed.

---

## 2. API reference

### `POST /api/v1/integrations/jira/sync`

Request body (all optional):

```json
{ "jql": "project = \"NXP\" AND issuetype = Task", "limit": 25 }
```

Response `200`:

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

| Field | Meaning |
|---|---|
| `issuesScanned` | Issues returned by Jira (after limit) |
| `issuesSkipped` | Unchanged since last sync — never sent to Gemini |
| `commentsScanned` | Comments fetched for changed issues |
| `candidatesFound` | Candidates Gemini returned |
| `candidatesSaved` | Newly inserted |
| `candidatesUpdated` | Refreshed existing `Pending` duplicates |
| `duplicates` | Matched an existing non-Pending candidate or an official decision |
| `rejected` | Failed validation or quote grounding |

Errors: `502` upstream failure · `503` `GEMINI_API_KEY` not set.

### `GET /api/v1/discovery`

Returns all candidates, newest first (`[]` when empty). Each candidate
includes its verified `evidence` array — the traceability chain back to the
exact Jira issue and comment:

```json
[
  {
    "id": "dc-a1b2c3d4",
    "statement": "Use MTN Mobile Money as the primary payment provider...",
    "source": "NXP-1 comments",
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
        "quote": "We decided to use MTN Mobile Money as the primary payment provider for the first public release"
      }
    ],
    "status": "Pending"
  }
]
```

`commentId` is `""` when the quote comes from the issue description or other
fields rather than a comment. Candidates stored before evidence tracking
existed return `"evidence": []`.

---

## 3. MongoDB collections

| Collection | Contents |
|---|---|
| `discovery_candidates` | Validated candidates awaiting human review |
| `synced_issues` | Per-issue Jira state for incremental sync (unique index on `key`) |
| `decisions` | Official decisions — used for dedup only |

---

## 4. Human review: edit / confirm / dismiss

Candidates are `Pending` until a human acts. Two endpoints in
`internal/discovery` drive the review flow (documented fully in
`internal/discovery/Doc.md`):

### `PATCH /api/v1/discovery/:id` — edit

Updates `statement`, `rationale`, `owner`, `confidence`,
`suggestedAssumptions` on a **Pending** candidate only. `evidence` is never
editable — the quote chain back to Jira is immutable once stored.
Reviewed candidates return `409`.

### `PATCH /api/v1/discovery/:id/status` — confirm / dismiss

```json
{ "status": "Confirmed" }   // or "Dismissed"
```

- **`Dismissed`** → status flip only; the candidate stays in the collection
  for audit but leaves the review queue.
- **`Confirmed`** → creates an official `Decision` in the `decisions`
  collection, then stamps the candidate `status=Confirmed` +
  `decisionId=<new decision id>`:

| Candidate field | → Decision field |
|---|---|
| `statement` | `title`, `whatDecided` |
| `rationale` | `whyDecided` |
| `owner` | `owner` |
| `evidence[].sourceKey` (unique) | `reference` (first) + `evidence[]` jira links |
| `suggestedAssumptions[]` | `assumptions[]` (`Unverified`) |
| — | lifecycle `Active`, health `Healthy`, review = today + 30d |

This closes the loop: **Jira comment → Gemini candidate → human confirm →
official decision with full evidence traceability.** The frontend refreshes
after each action so the new decision shows on the Decisions page
immediately.

Status transitions are only allowed from `Pending`; repeating the current
status is idempotent.

---

## 5. Operational notes

- **Second sync is cheap**: unchanged issues skip the comment fetch *and* the
  Gemini call entirely — a no-change sync returns in milliseconds.
- **Comment edits propagate**: editing a Jira comment bumps its `updated`
  timestamp → included as changed evidence on next sync.
- **Issue delete/move**: issues that leave the JQL scope simply aren't in the
  fetched list; their `synced_issues` record remains but is harmless.
- **Force reprocess**: delete the issue's doc from `synced_issues` (or the
  whole collection) and re-run sync.
- **Gemini 503s**: retried automatically (3 attempts, linear backoff); if all
  fail the sync returns `502` and `synced_issues` is *not* updated, so the
  next run retries the same issues.
