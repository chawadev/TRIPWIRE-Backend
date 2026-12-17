# Jira Integration — API Docs

Package: `cmd/server/internal/intergrations/jira`
(yes, "intergrations" is misspelled — it's the folder name on disk, kept as-is)

This package proxies the Atlassian Jira Cloud REST API so the frontend never
talks to Jira directly. All calls are authenticated server-side with HTTP
Basic auth (`ATLASSIAN_EMAIL` + `ATLASSIAN_API_TOKEN`).

## Setup

Add to `.env` (see `.env.example`):

```env
ATLASSIAN_BASE_URL=https://your-site.atlassian.net
ATLASSIAN_EMAIL=you@example.com
ATLASSIAN_API_TOKEN=your-api-token
JIRA_API_VERSION=3
```

Get an API token at <https://id.atlassian.com/manage-profile/security/api-tokens>.

If any of `ATLASSIAN_BASE_URL`, `ATLASSIAN_EMAIL`, `ATLASSIAN_API_TOKEN` is
missing, the Jira routes are **not registered at all** — the rest of the API
keeps working. A warning is logged at startup.

## Exposed endpoints

Both are mounted under `/api/v1/integrations/jira` (see
`internal/routes/routes.go`).

### `GET /api/v1/integrations/jira/issues`

Search Jira issues. Wraps Jira's enhanced search endpoint
(`GET /rest/api/3/search/jql`) and follows pagination automatically, so the
response always contains **all** matching issues.

#### Query parameters

| Param    | Required | Description |
|----------|----------|-------------|
| `jql`    | no       | JQL filter. Empty → defaults to `order by created DESC` (recent issues). |
| `project`| no       | Project key (e.g. `NXP`). Combined as `project = "NXP" AND (<jql>)`. |

JQL examples:

```
GET /api/v1/integrations/jira/issues
GET /api/v1/integrations/jira/issues?project=NXP
GET /api/v1/integrations/jira/issues?jql=status%20!%3D%20Done%20AND%20priority%20%3D%20High
GET /api/v1/integrations/jira/issues?project=NXP&jql=issuetype%20%3D%20Epic
```

#### Response `200 OK`

```json
{
  "issues": [
    {
      "id": "10001",
      "key": "NXP-12",
      "summary": "MTN Mobile Money integration",
      "description": "Plain-text description parsed from Atlassian Document Format.",
      "type": "Epic",
      "status": "In Progress",
      "priority": "High",
      "assignee": "Amara Osei",
      "labels": ["payments", "launch"],
      "dueDate": "2025-12-20",
      "created": "2025-11-02T09:14:00.000+0000",
      "updated": "2025-12-14T16:40:00.000+0000"
    }
  ],
  "count": 1
}
```

`IssueResponse` field reference (`models.go`):

| Field         | Type     | Notes |
|---------------|----------|-------|
| `id`          | string   | Jira internal numeric id |
| `key`         | string   | Human key, e.g. `NXP-12` |
| `summary`     | string   | Issue summary |
| `description` | string   | ADF description flattened to plain text; omitted when empty |
| `type`        | string   | e.g. `Epic`, `Story`, `Bug` |
| `status`      | string   | Workflow status name |
| `priority`    | string   | Omitted when the issue has no priority |
| `assignee`    | string   | Display name; omitted when unassigned |
| `labels`      | string[] | Always an array (never null) |
| `dueDate`     | string   | `YYYY-MM-DD`; omitted when unset |
| `created`/`updated` | string | Jira timestamps |

#### Errors

| Status | When |
|--------|------|
| `200`  | Success (possibly empty `issues` array) |
| `502`  | Jira unreachable, auth failure, or bad JQL — body `{"error": "failed to retrieve Jira issues"}` |

### `GET /api/v1/integrations/jira/issues/:key`

Fetch a single issue by key.

```
GET /api/v1/integrations/jira/issues/NXP-12
```

#### Response `200 OK`

A single `IssueResponse` object (same shape as one element of `issues`
above), returned directly — **not** wrapped in an envelope.

#### Errors

| Status | When |
|--------|------|
| `200`  | Success |
| `400`  | Missing key (can't happen via router, defensive) |
| `404`  | Issue doesn't exist — body `{"error": "jira issue not found"}` |
| `502`  | Jira unreachable or auth failure — body `{"error": "failed to retrieve Jira issue"}` |

## How to call it

```bash
# List recent issues
curl http://localhost:8080/api/v1/integrations/jira/issues

# Issues in one project
curl "http://localhost:8080/api/v1/integrations/jira/issues?project=NXP"

# JQL search (URL-encode the query)
curl "http://localhost:8080/api/v1/integrations/jira/issues?jql=project%20%3D%20NXP%20AND%20status%20!%3D%20Done"

# Single issue
curl http://localhost:8080/api/v1/integrations/jira/issues/NXP-12
```

From the React frontend, call it through the same `/api/v1` base the other
endpoints use — see `frontend/src/services/api.ts`.

## Internal flow

```
handler.go   binds query/path params, maps errors → status codes
service.go   builds JQL, calls Jira, paginates, maps Issue → IssueResponse
client.go    HTTP client: base URL + basic auth + timeout + status checks
parser.go    ADF → plain text (recursive node walk)
models.go    Jira response structs + IssueResponse output shape
```

## `POST /api/v1/integrations/jira/sync`

Triggers the **discovery sync pipeline**: fetch Jira issues + comments →
build an evidence bundle → send it to Gemini → validate the AI output →
save validated decision candidates to MongoDB (`discovery_candidates`
collection, status `Pending`).

The handler lives in the `discovery` domain
(`internal/discovery/handler.go`) because it produces discovery candidates,
but the route is mounted here since it triggers a Jira fetch. See
`internal/discovery/Doc.md` for the full pipeline documentation.

### Request body (all fields optional)

```json
{
  "jql": "project = \"NXP\" AND issuetype = Epic",
  "limit": 25
}
```

| Field   | Default                                  | Notes |
|---------|------------------------------------------|-------|
| `jql`   | `project = "<JIRA_PROJECT_KEY>" ORDER BY updated DESC` | Any valid JQL |
| `limit` | `25` (max `50`)                          | Issues scanned per run |

An empty body (`POST` with no JSON) is valid and uses the defaults.

### Response `200 OK`

```json
{
  "issuesScanned": 25,
  "commentsScanned": 132,
  "candidatesFound": 6,
  "candidatesSaved": 4,
  "rejected": 2
}
```

`rejected` counts candidates dropped by validation (missing fields, bad
enums, or a `quote` that doesn't appear verbatim in the Jira evidence —
the anti-hallucination check).

### Errors

| Status | When |
|--------|------|
| `200`  | Success (possibly zero candidates) |
| `502`  | Jira fetch or Gemini call failed — `{"error": "discovery sync failed"}` |
| `503`  | `GEMINI_API_KEY` not set — `{"error": "gemini api key not configured"}` |

### How to call it

```bash
curl -X POST http://localhost:8080/api/v1/integrations/jira/sync \
  -H 'Content-Type: application/json' \
  -d '{"limit": 10}'
```

After a sync, retrieve the saved candidates via
`GET /api/v1/discovery` (see `internal/discovery/Doc.md`).

## Notes / limitations

- **Read-only for now.** Only GET endpoints exist. Writes (create issue,
  comment, transition) would need new client methods + scopes.
- Pagination is handled internally — `nextPageToken` from Jira's enhanced
  search API is followed until `isLast` is true.
- `description` is lossy by design: ADF formatting (bold, lists, tables)
  collapses to plain text. If the frontend ever needs rich text, expose the
  raw ADF document as an additional field instead.
- Rate limits: Atlassian throttles aggressively; the client uses a single
  15s-timeout `http.Client` with no retry/backoff yet.
