# Repository inventory synchronization runbook

Gitea remains the source of truth for repositories, branches, tags, commits,
default branch and branch protection. SPM stores a bounded read-only cache plus
explicit last-sync state so the Code workspace stays useful during provider
outages and a deleted or renamed provider repository is surfaced instead of
silently going stale. There is no API for a human to write a branch, commit, tag
or repository result.

## Endpoints

| Route | Capability | Behaviour |
|---|---|---|
| `GET /api/v1/projects/{id}/repositories` | `code.read` | Paginated cached repository inventory with sync state (`page`, `limit`, `has_more`) |
| `GET /api/v1/projects/{id}/repositories/{repoId}/branches` | `code.read` | Paginated live Gitea branches; falls back to the synchronized cache with `source="cache"` when Gitea fails |
| `GET /api/v1/projects/{id}/repositories/{repoId}/commits` | `code.read` | Paginated live Gitea commits for `ref`; falls back to cached default-branch commits with `source="cache"` |
| `GET /api/v1/projects/{id}/repositories/{repoId}/tags` | `code.read` | Paginated tags from the synchronized inventory |
| `POST /api/v1/projects/{id}/repositories/{repoId}/sync` | `code.write` | Manual reconciliation. Audited as `repository.sync` and recorded in project activity |
| `GET /api/v1/projects/{id}/repositories/{repoId}/tree` | `code.read` | Paginated (`offset`/`limit`/`q`) live Gitea directory listing |
| `GET /api/v1/projects/{id}/repositories/{repoId}/blob` | `code.read` | Metadata-first live file read with >1 MB and binary guards |
| `GET /api/v1/projects/{id}/repositories/{repoId}/blame` | `code.read` | Provider-derived blame for text files up to 1 MB (see [`CODE-BROWSER.md`](CODE-BROWSER.md)) |
| `GET /api/v1/projects/{id}/repositories/{repoId}/raw` | `code.read` | Streamed raw/attachment download through SPM |
| `GET /api/v1/projects/{id}/repositories/{repoId}/commits?path=...` | `code.read` | Path-filtered live file history; cache fallback is skipped |

Manual sync returns HTTP 200 with the resulting synchronization state for
`ok`, `missing`, `renamed` and `error` outcomes so the caller can inspect
`sync_status`, `last_sync_error` and cached counts. Unsupported providers return
422, unknown repositories return 404, and an SPM-side failure before a provider
outcome returns 502 (`GIT_SYNC_FAILED`).

The workspace snapshot includes repository sync fields, tags, and bounded
per-repository branches (200), commits (100) and tags (100). Cached lists and
the snapshot use explicit limits; no workspace query is unbounded.

## Synchronization model

`reposync.Syncer` runs one pass at API startup and then every
`SPM_REPO_SYNC_SECONDS` seconds (default `300`, allowed range `30`-`3600`; an
invalid or out-of-range value falls back to the default). The production Compose
stack forwards this variable to `api_backend`; the E2E test stack pins it to
`3600` so manual-sync assertions are not disturbed by a background pass. Each
pass checks up to 500 Gitea repositories, and individual failures never stop the
remaining repositories.

For each repository the syncer:

1. Reads provider metadata from `GET /api/v1/repos/{org}/{repo}` and refreshes
   `provider_repo_id`, `provider_full_name`, `url`, `default_branch`,
   `default_branch_sha`, `default_branch_protected` and `provider_updated_at`.
2. Fetches bounded provider pages:
   - branches: up to 10 pages of 50 (500 branches);
   - tags: up to 5 pages of 50 (250 tags);
   - commits on the default branch: up to 2 pages of 50 (100 newest commits).
3. Applies the inventory in one transaction guarded by a per-repository
   advisory lock and idempotent upserts keyed by provider identity/name.
4. Updates `sync_status`, `last_sync_attempt_at`, `last_synced_at` and
   `last_sync_error`. Scheduled state changes publish `workspace.changed` and
   insert a `repository` activity event.

Branches present in SPM but absent from a complete provider branch page set are
marked `status='deleted'` rather than removed, preserving work-item and PR
traceability. Tags absent from a complete provider tag set are deleted. Cached
commits are refreshed as an upsert and the table is pruned to the newest 500
rows per repository. If any provider page cannot be fetched, no cached
branch/tag/commit rows are removed.

## Sync status semantics

| Status | Meaning | Cache | `last_synced_at` |
|---|---|---|---|
| `never` | No synchronization attempt yet | Empty or locally linked data | `NULL` |
| `ok` | Provider metadata and inventory refreshed | Updated | Advanced to attempt time |
| `missing` | Metadata returned 404 and the stable provider ID also resolved to 404 | Preserved | Preserved |
| `renamed` | Metadata 404 but the stable provider ID resolved to another name | Preserved; `provider_full_name` records the new name | Preserved |
| `error` | Provider transport error, non-404 status, malformed response or partial page failure | Preserved | Preserved |

When metadata returns 404 the syncer resolves the stored `provider_repo_id`
through `GET /api/v1/repositories/{id}`. Matching name/full name confirms a
transient rename race; a different name is reported as `renamed`, and an
unresolved 404 is reported as `missing`. SPM does not auto-rename the linked
repository because that would change project-scoped traceability silently.

`last_sync_error` is a single-line, bounded (1000 character) description of the
last failed attempt. It is cleared on the next successful sync.

## Operator runbook

1. Inspect inventory or the Code workspace:

   ```bash
   curl -H "Authorization: Bearer $SPM_TOKEN" \
     "http://localhost:8080/api/v1/projects/$PROJECT_ID/repositories?page=1&limit=50"
   ```

   The response includes `sync_status`, `last_sync_attempt_at`, `last_synced_at`,
   `last_sync_error`, `default_branch_protected` and provider identity fields.
2. Trigger a manual reconciliation from the Code header **Sync** button or:

   ```bash
   curl -X POST -H "Authorization: Bearer $SPM_TOKEN" \
     "http://localhost:8080/api/v1/projects/$PROJECT_ID/repositories/$REPO_ID/sync"
   ```

   The action requires `code.write`, records project activity and writes an audit
   entry with action `repository.sync`, result `success` or `failure`, and the
   provider outcome. Audit failures do not hide the synchronization outcome.
3. For `missing`: confirm whether the repository was deleted or moved in Gitea.
   Restore it in Gitea, or use `POST .../repositories/{repoId}/provision` when a
   local Gitea volume reset removed an SPM-managed repository, then sync again.
4. For `renamed`: read `provider_full_name`/`last_sync_error`, link the new
   repository name in SPM (the old linked row stays in `renamed` state with its
   cached history), and sync the new link.
5. For `error`: check Gitea availability and `GITEA_API_TOKEN` first. Cached
   branches, tags and commits remain served; `last_synced_at` shows how fresh
   the cache is. A later successful pass clears the error.
6. For a large history, use the paginated commits/branches/tags endpoints
   (`has_more`, next `page`). The snapshot and cache caps above are intentional;
   the live provider endpoints page beyond the cache window.

## Telemetry

Repository synchronization uses the shared dependency and reconciliation
collectors with bounded labels:

- Provider latency: `spm_dependency_request_duration_seconds{dependency="gitea",method="GET"}` histogram, alongside `spm_dependency_requests_total{dependency="gitea",method,status}`. This includes the metadata, paginated branch/tag/commit and repository-id lookup calls made by the syncer as well as live Code reads.
- Reconciliation outcome: `spm_delivery_reconcile_runs_total{source="gitea-repos",result="success|error"}`.
- Reconciliation duration: `spm_delivery_reconcile_duration_seconds{source="gitea-repos"}`.
- Last completed pass: `spm_delivery_reconcile_last_success_timestamp_seconds{source="gitea-repos"}`.

Example alerts:

```promql
# No successful repository synchronization pass in 3 intervals
time() - spm_delivery_reconcile_last_success_timestamp_seconds{source="gitea-repos"} > 900

# Gitea provider latency p95 above 2.5s during inventory reads
histogram_quantile(0.95,
  sum by (le) (rate(spm_dependency_request_duration_seconds{dependency="gitea",method="GET"}[5m]))) > 2.5
```

Per-repository status is intentionally a database/UI signal, not a metric
label, because repository names and IDs are unbounded.

## Schema

Migration `028_repository_sync` is expand-only. It adds repository sync columns,
branch `commit_message`/`protected` and `git_tags` with a leading repository
index; its rollback companion is
`api/internal/migrate/rollback/028_repository_sync.sql`.

## Verification

- Unit tests: `api/internal/gitengine/inventory_test.go` covers metadata,
  404 classification, `X-Total-Count`/full-page pagination and tag parsing.
- Integration: `api/tests/integration/repository_sync_test.go` uses a paginated
  mock Gitea server and PostgreSQL to prove multi-page synchronization,
  idempotent re-sync, provider error preservation, renamed/missing detection,
  branch/tag removal on recovery and manual-trigger behavior.
- E2E: `ui/e2e/linked-sdlc.spec.ts` creates a provider tag, triggers manual Sync
  from the Code UI and asserts Synced state, branch, commit, tag and PR views.
  The E2E Argo CD surface remains an API double; repository sync itself runs
  against the real Gitea service in the E2E stack.
