# Delivery ingestion runbook

SPM projects CI results from Gitea Actions. There is no API that accepts a
manually entered build result: the delivery room is a read-only projection of
provider evidence.

## Build identity

- One SPM build row represents one Gitea Actions run for one repository. The
  identity is `(repository_id, external_id)`, where `external_id` is the
  provider run ID.
- A re-run of the same run updates that row and replaces its `attempt`,
  `trigger_event`, `trigger_actor`, timing and job/step/artifact evidence.
  SPM does not create a second build for a new attempt.
- A webhook and the reconciler write the same row. Out-of-order observations
  cannot move a terminal attempt backwards: a late `queued`/`running` event for
  an attempt that already finished is ignored. A higher attempt starts a fresh
  lifecycle and clears the previous timing and evidence.

## Evidence model

| Table | Grain | Source |
|---|---|---|
| `builds` | repository + provider run | `/repos/{owner}/{repo}/actions/tasks` and `/actions/runs/{id}` |
| `build_jobs` | build + provider job ID | `/actions/runs/{id}/jobs` |
| `build_steps` | job + step number | inline `steps` on each job |
| `build_artifacts` | build + provider artifact ID | `/actions/runs/{id}/artifacts` |

`builds.pull_request_id` and `builds.work_item_id` link the run to the PR and
work item. The PR number comes from the run's `pull_requests` list; when the PR
is already known in SPM the work item follows the PR link, otherwise it is
inferred from the branch and run title using the same conventions as push and
PR sync. Deployments link back through `deployments.build_id`, and the commit
is `builds.commit_sha`.

`evidence_synced_at` is set only after jobs, steps and artifacts were stored.
`evidence_status` records which build status that evidence belongs to: running
runs refresh on every reconciliation pass, and a terminal transition forces one
final fetch even if evidence was already captured mid-run.

## Reconciliation

`DeliverySyncer` runs immediately at startup and then every
`SPM_DELIVERY_RECONCILE_SECONDS` seconds (default 30, range 5-3600). For each
Gitea repository it:

1. Lists the 50 newest runs from the Actions task API.
2. Reads run detail for attempt, trigger identity, timing and PR links.
3. Upserts the build, then ingests jobs, steps and artifacts.
4. Marks in-flight builds `timed_out` when their `last_seen_at` is older than
   `SPM_BUILD_STALE_MINUTES` (default 60, range 5-10080).

The stale sweep is restart-safe: a build that was left `running` before a
restart is refreshed if the provider still lists it, and is otherwise closed
after the configured window. A stale closure records
`metadata.stale_reason = "not observed in Gitea Actions runs"`.

## Failure behaviour

- Provider downtime does not delete evidence. Jobs and artifacts are only
  replaced after a successful fetch.
- A run detail request that returns 404 on older Gitea versions falls back to
  task-list evidence; the build still updates, but job/step/artifact evidence
  requires Gitea 1.25+. The bundled compose stack pins 1.27.3 so the delivery
  room always has jobs and steps.
- A failed evidence sync leaves `evidence_synced_at` null and retries on the
  next pass.
- Reconciliation runs are single-flight per process. Multiple API replicas may
  overlap safely because every write is an idempotent upsert keyed by provider
  IDs.

## Deployment state

Build evidence stops at CI. Deployment sync, health, drift and revision history
come from Argo CD and are documented in
[`DELIVERY-ARGOCD.md`](DELIVERY-ARGOCD.md). A deployment links back to its build
through `deployments.build_id`; a new live revision creates a separate history
row with the exact manifest source.

## Telemetry

- `spm_delivery_reconcile_runs_total{source="gitea-actions",result=...}`
- `spm_delivery_reconcile_duration_seconds{source="gitea-actions"}`
- `spm_delivery_reconcile_last_success_timestamp_seconds{source="gitea-actions"}`

A `result="error"` sample means at least one repository failed to reconcile in
that pass; the API log names the repository and the failing provider call.
Alert when the last-success timestamp is older than three reconciliation
intervals. The Argo CD source exports the same reconcile metrics plus bounded
application/drift/degraded counts; see
[`DELIVERY-ARGOCD.md`](DELIVERY-ARGOCD.md#telemetry).
