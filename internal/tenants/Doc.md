# Tenants API

One `Tenant` per Atlassian Forge installation, keyed by **`cloudId`** — the
stable Atlassian-assigned identifier Forge puts in every resolver's request
context. `cloudId` is only ever accepted through the Forge-authenticated
channel (shared secret + header set by the resolver), never from raw
frontend input.

## Tenant model

```json
{
  "id": "<cloudId>",
  "installationId": "<forge installation id>",
  "siteUrl": "https://acme.atlassian.net",
  "siteName": "ACME Jira",
  "status": "active",
  "projectKey": "NXP",
  "createdAt": "...", "updatedAt": "...", "lastSeenAt": "..."
}
```

`status`: `active` | `uninstalled` (set by the Forge uninstall trigger;
uninstalled tenants get `403` on every request, data is retained).

## Authentication & resolution (`tenants.Resolve` middleware)

Every `/api/v1/*` request passes through tenant middleware **before** domain
handlers. Two modes, selected by configuration:

| Mode | When | Behaviour |
|------|------|-----------|
| **Forge** | Request carries `X-Tripwire-Secret` + `X-Forge-Cloud-Id` | Constant-time secret compare → auto-register tenant, refresh `lastSeenAt`, reject `uninstalled` with `403`. Wrong secret → `401` in **any** environment. |
| **Dev** | `APP_ENV=development` and no secret header sent | Tenant = `X-Dev-Tenant-Id` header or `"local"`. Lets `go run` + Vite keep working *alongside* Forge auth on the same backend. |
| **Unauthenticated** | Secret configured, no header, `APP_ENV!=development` | `401` |
| **Misconfigured** | No secret AND `APP_ENV!=development` | `503` — production can never run unauthenticated. |

Headers sent by the Forge resolver (`forge-app/src/api.js`):
`X-Tripwire-Secret`, `X-Forge-Cloud-Id`, `X-Forge-Installation-Id`,
`X-Forge-Site-Url`, `X-Forge-Site-Name`.

## Data scoping

The resolved tenant id is stored on the request context
(`tenants.WithTenant`). Every repository calls `tenants.Filter/Scope/Require`
and **fails with an error rather than running an unscoped query**. All
tenant-owned collections carry `tenantId`:

- `decisions` — indexes `{tenantId,reference}`, `{tenantId,health}`, `{tenantId,createdAt}`
- `discovery_candidates` — indexes `{tenantId,status}`, `{tenantId,sourceType}`
- `synced_issues` — **unique** `{tenantId,key}` (issue keys are only unique per site)
- `tenants` — `_id` = cloudId

Embedded tripwires/findings inherit isolation through their parent decision.

## Endpoints

All operate on the **caller's own** tenant only — there is no way to address
another installation's record.

### `GET /api/v1/tenants/current`

Returns the caller's tenant record (`404` if somehow absent).

### `POST /api/v1/tenants/project`

```json
{ "projectKey": "NXP" }
```

Records the Jira project this installation syncs. `400` without `projectKey`.

### `POST /api/v1/tenants/uninstall`

Marks the tenant `uninstalled`. Called by the Forge `avi:forge:uninstalled:app`
trigger (`forge-app/src/lifecycle.js`); can also be invoked manually with
valid credentials. Idempotent.

## Errors

| Status | When |
|--------|------|
| `400` | Missing `X-Forge-Cloud-Id` (Forge mode) or `projectKey` |
| `401` | Missing/wrong `X-Tripwire-Secret` |
| `403` | Tenant is `uninstalled` |
| `503` | No auth configured in a non-development environment |
