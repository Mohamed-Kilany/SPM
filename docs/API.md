# API contract and versioning

`docs/openapi.yaml` is the published HTTP contract. It is generated from the Go route
inventory, not hand-maintained.

## Source of truth

| Layer | Location |
|---|---|
| Gin registration | `api/internal/server/routes.go` |
| Route metadata (method, path, auth level) | `api/internal/server/metadata.go` |
| Generated contract | `docs/openapi.yaml` |
| Generator and drift check | `api/cmd/openapi` |

`TestRoutesMatchRegistration` proves the metadata table and the real Gin engine serve the same
192 method/path pairs. `TestOpenAPIContractMatchesRouter` proves the document and the metadata
describe the same operations in both directions. `TestUIClientPathsExist` proves every API path
used by `ui/src/api/client.ts` is documented.

## Regenerate and verify

From the repository root:

```powershell
# Rewrite docs/openapi.yaml after adding or changing a route
powershell -NoProfile -ExecutionPolicy Bypass -File scripts/openapi.ps1

# Fail if the committed document is stale
powershell -NoProfile -ExecutionPolicy Bypass -File scripts/openapi.ps1 -Check
```

Equivalent commands from `api/`:

```bash
go run ./cmd/openapi -write
go run ./cmd/openapi -check
```

The generator is deterministic: routes are sorted, operations are regenerated as a whole, and
unreachable components are removed. Hand-maintained schemas under `components` are preserved and
refreshed from `api/cmd/openapi/main.go`.

The pull-request gate runs `go run ./cmd/openapi -check` in the Go job and
`npx @redocly/cli lint docs/openapi.yaml` in the UI job. A contract change that is not committed,
or a document that fails OpenAPI validation, fails the gate.

## Versioning policy

- The major version lives in the URL: `/api/v1`. The OpenAPI `info.version` (`2.0.0`) versions the
  document itself, not the URL contract.
- Additive changes (new routes, new optional request fields, new response fields) are allowed
  within `/api/v1`.
- A breaking change (removing or renaming a route, field or enum value; changing a status code;
  tightening validation) requires a new URL major version. Both versions may run side by side
  during a migration window.
- An operation marked `deprecated: true` in the contract must remain functional for at least one
  documented release before removal in the next major version.
- Deprecation notices belong in the operation `description` and in the release notes.

## Authentication

- Bearer JWT: `Authorization: Bearer <token>` on all `/api/v1` routes except login, refresh,
  webhooks and the health probes.
- Access tokens are short-lived and carry a server-side session ID (`sid`). `POST
  /api/v1/auth/refresh` rotates the opaque refresh token; `POST /api/v1/auth/logout`,
  `GET /api/v1/auth/sessions`, `DELETE /api/v1/auth/sessions/{sessionId}` and `POST
  /api/v1/auth/sessions/revoke-others` manage the caller's devices. The model, error codes
  and replay detection are documented in [`SESSIONS.md`](SESSIONS.md).
- Server-sent events: `POST /api/v1/auth/stream-ticket` with `{"project_id": "<uuid>"}` issues a
  single-use ticket bound to that project; the stream accepts it through the `ticket` query
  parameter and rejects a ticket presented for any other project. Legacy `?token=` URLs are
  rejected.
- Webhooks: Gitea and Argo CD authenticate with their configured signature or token; generic
  delivery webhooks require the repository webhook token, and the token — not the payload —
  decides which project the delivery may mutate.

## Ownership transfer and offboarding

Project ownership moves through an explicit request stored in
`ownership_transfers`. An owner or global admin requests the transfer, the
target accepts or declines, and a global admin may confirm on the target's
behalf. Only one request may be pending per project. The full lifecycle,
permission matrix, error codes and audit events are documented in
[`OFFBOARDING.md`](OFFBOARDING.md).

Deactivating a user who still owns projects, open assignments, pending
approvals or planning artifacts is rejected by the generic
`PATCH /api/v1/admin/users/{userId}` with `409 REASSIGNMENT_REQUIRED`. The
offboarding preview (`GET /api/v1/admin/users/{userId}/offboarding`) lists the
impact, and `POST /api/v1/admin/users/{userId}/offboarding` reassigns the work,
deactivates the account and revokes every session in one transaction.

## Optimistic concurrency

Planning artifacts are revisioned: PRDs, epics, features, work items, test
plans, test suites, test cases, test runs, test shared steps, sprints, releases
and saved filters. `revision` is an internal integer that the database
increments on every update; it is not the human-facing `version` string on a PRD
or release. The model is described in [`DATA-MODEL.md`](DATA-MODEL.md).

A mutating request must send the revision it read:

- `If-Match: "7"` (also accepts `7`, `W/"7"` and `*`), or
- `?expected_version=7`, or
- `expected_version: 7` in the JSON body.

Precedence is header, then query, then body. `If-Match: *` requires the row to
exist but accepts any revision.

| Result | Status | Error code |
|---|---|---|
| No token supplied | `428` | `REVISION_REQUIRED` |
| Token is stale (someone else wrote first) | `409` | `REVISION_CONFLICT` |
| Token is malformed or not a positive integer | `400` | `INVALID_REVISION` |

A `409` body carries `current_version` with the revision to retry from, and the
response `ETag` is that revision. Successful create and update responses return
`{"id": "...", "revision": N}` with the new `ETag`; a revisioned delete returns
`200 {"id": "...", "revision": N, "deleted": true}`. Rejected stale writes
increment `spm_planning_conflicts_total{resource}`.

Test runs are the one exception: they are revisioned and return the token on
create, but have no update endpoint. Their status refresh bumps the revision
internally, and test result/step patches do not require a token.

Work item fields and the collaboration endpoints (comments, mentions, watchers,
links and attachments) are described in [`WORK-ITEMS.md`](WORK-ITEMS.md).
Sprint start/close, carry-over, velocity, release freeze, scope exceptions and
sign-off are described in [`PLANNING-LIFECYCLE.md`](PLANNING-LIFECYCLE.md).
Test plans, ordered suites, filter/CSV membership and run snapshots are
described in [`TEST-MANAGEMENT.md`](TEST-MANAGEMENT.md). The same document covers
case version history (`GET /test-cases/{caseId}/versions`), shared step
templates (`/test-shared-steps`) and the `spm.test-cases.v1` JSON
export/import endpoints.
Project labels, typed custom fields and saved filters are described in
[`PLANNING-CUSTOMIZATION.md`](PLANNING-CUSTOMIZATION.md). That document lists the
fourteen endpoints, the value and option validation rules, and the visibility
rules for private and shared views. Saved board views, swimlanes, quick filters
and the WIP policy (including the `409 WIP_LIMIT` contract) are described in
[`BOARD-VIEWS.md`](BOARD-VIEWS.md).

The UI sends `If-Match` from the freshest workspace snapshot. On `409` it
refreshes the project, keeps the edit dialog open and asks the user to review
and retry; it never silently overwrites.

Pull request list filters, detail timeline, checks/status mapping, job-log
proxying and changed-file diff endpoints are described in
[`PR-CHECKS.md`](PR-CHECKS.md). Reviewer identity, commit-bound approvals,
review threads, reviewer teams/assignments and the review queue, suggestions,
stale anchors, dismissal, CODEOWNERS-gated merge-box policy evaluation and the
review audit/telemetry contract are described in [`CODE-REVIEW.md`](CODE-REVIEW.md).

Code search endpoints (`GET /api/v1/projects/{id}/code-search`,
`GET /api/v1/projects/{id}/repositories/{repoId}/code-search` and the audited
`POST .../code-search/index` index build) are described in
[`CODE-SEARCH.md`](CODE-SEARCH.md). Read searches require `code.read`, indexing
requires `code.write`, and both read routes apply the search rate limit.

Delivery governance endpoints added by `DEL-03` (environment approval policy,
freeze windows, promotions, approvals, freeze exceptions, promotion execution
and deployment rollback requests) are described in
[`DELIVERY-ARGOCD.md`](DELIVERY-ARGOCD.md). They record governed control
decisions and settle from Argo CD observations; they never write deployment or
health state directly.

Automated result ingestion (`POST /api/v1/projects/{id}/test-runs/import`),
coverage matrix (`GET /api/v1/projects/{id}/test-coverage`) and coverage
exceptions (`PUT`/`DELETE /api/v1/projects/{id}/features/{featureId}/test-coverage-exception`)
are described in [`TEST-MANAGEMENT.md`](TEST-MANAGEMENT.md). Import accepts JUnit XML or SPM
JSON, is idempotent by run ID or commit, and reports unmatched results; coverage requires
`project.read` while exception writes require `test.write` and are audited.

`GET /api/v1/projects/{id}/dora?days=30` returns the four DORA metrics
(deployment frequency, lead time, change failure rate, MTTR) with the rolling
UTC data window and the production deployment evidence used to compute them;
formulas, timezone and window rules are in [`DORA.md`](DORA.md). The endpoint
requires `delivery.read`, defaults to 30 days (range 1-365) and is read-only.

Administrators inspect the durable event outbox and retry dead letters through
`GET /api/v1/admin/event-outbox` (filters `status`, `kind`, `project_id`,
`cursor`, `limit`) and `POST /api/v1/admin/event-outbox/{outboxId}/retry`. Only
`dead` rows are retryable (`409 NOT_RETRYABLE` otherwise); the retry is audited
as `event_outbox.retry`. Payload bytes are never returned by the list endpoint.
The SSE stream `GET /api/v1/projects/{id}/stream` accepts `Last-Event-ID` and
replays ordered durable patches from `sse_updates` after that cursor, emitting
`event: resync` when the cursor is out of range.

## Not yet covered

- `schemathesis` or another property-based smoke run against an ephemeral stack is not part of the
  gate. It depends on the integration environment and is tracked as `QAT-04` in
  [`TASKS.md`](../TASKS.md).
- The UI client is hand-written and checked for path parity; generated client types are tracked as
  future work, not claimed here.
