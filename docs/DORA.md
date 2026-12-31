# DORA metrics

`GET /api/v1/projects/{id}/dora?days=30` computes the four DORA metrics from
observed builds and production deployments. The route requires the
`delivery.read` project capability and is read-only: there is no endpoint that
accepts a deployment result, failure or metric override. The same data drives
the **DORA metrics** panel in the delivery room.

## Data window and timezone

All timestamps are converted to and evaluated in **UTC**. The route accepts
`days` from `1` to `365` (default `30`). The window is a rolling half-open
interval:

```text
to   = request time (UTC)
from = to - days * 24h
include deployment when from <= completion < to
```

`completion` is `COALESCE(deployments.completed_at, deployments.updated_at,
deployments.created_at)`. Deployments are included only when:

- `environments.type = 'production'` and the environment belongs to the project;
- `deployments.status` is terminal: `healthy`, `degraded`, `failed` or
  `rolled_back`. `queued`, `deploying`, `verifying` and `cancelled` are excluded
  from every metric and from the evidence list.

The response returns the exact `window` (`from`, `to`, `days`, `timezone:
"UTC"`) and `generated_at` so a dashboard or report can show the boundary it
evaluated. Deployments that completed before the window do not affect any
metric, including MTTR; a failure before `from` followed by a healthy recovery
inside the window is not paired into an incident.

## Formula definitions

Let the included rows be the terminal production deployments in the window.

### Deployment frequency

- `successful_deployments` = count of included deployments with status
  `healthy`.
- `per_day` = `successful_deployments / days`.
- `per_week` = `successful_deployments / days * 7`.

### Lead time for changes

For each healthy deployment:

1. **Change start** is the earliest `git_commits.committed_at` matching the
   deployment's build repository and `commit_sha` in the same project.
2. If no commit is matched, fall back to `builds.started_at`, then
   `builds.created_at`.
3. If the deployment has no build or no usable change start, or the change
   start is later than completion (clock skew), the deployment is counted in
   `excluded` and omitted from the samples.
4. Otherwise the sample is `completion - change_start` in seconds.

`lead_time.median_seconds` is the median of the samples (for an even count, the
mean of the two middle values); `median_hours` is the same value divided by
3600. With no samples both are `null`. Failed deployments never contribute lead
time.

### Change failure rate

Failed deployments are status `degraded`, `failed` or `rolled_back`. A
`rolled_back` deployment, or any deployment with `rollback_of_id` set, is also
marked `rollback: true` in the evidence.

```text
total_deployments  = len(included)
failed_deployments = count(status in degraded, failed, rolled_back)
rate               = failed_deployments / total_deployments   (null when total = 0)
```

`unresolved_failures` counts failed deployments at the end of the window that
have no later healthy deployment in the same environment. They are included in
`failed_deployments` and `total_deployments`, and are reported separately so an
in-flight incident is not hidden.

### Mean time to recovery (MTTR)

Per environment, deployments are ordered by completion time (id breaks ties):

- Consecutive failure deployments (`degraded`, `failed`, `rolled_back`) form one
  incident. The incident starts at the completion of its first failure.
- The next healthy deployment in that environment closes the incident. The
  recovery sample is `healthy completion - first failure completion` seconds.
- A trailing group of failures without a healthy deployment stays unresolved:
  it contributes one to `unresolved_incidents` and nothing to the median.

`mttr.incidents = resolved_incidents + unresolved_incidents`.
`mttr.median_seconds` and `median_hours` use the same median rule as lead time
and are `null` when no incident has resolved yet.

## Evidence and reconciliation

The response includes `deployments`, ordered oldest to newest, with one
`DoraDeploymentEvidence` row per included deployment: id, environment id/name,
build id, commit SHA, terminal status, completion time, `failed`, `rollback`,
`change_start` and `lead_time_seconds`. Every aggregate is derived solely from
these rows, so a caller can reconcile:

- `len(deployments) == change_failure_rate.total_deployments`;
- count of `failed: true` evidence rows equals
  `change_failure_rate.failed_deployments`;
- count of `failed: false` rows equals
  `deployment_frequency.successful_deployments`;
- non-null `lead_time_seconds` rows equal `lead_time.samples` and their median
  equals `lead_time.median_seconds`.

The dashboard's collapsible **Deployment evidence** table shows the latest
eight rows in the selected window. The integration test
`TestDeliveryDora_MetricsReconcileWithProductionDeployments` inserts real
builds, commits and deployments and asserts these equalities through the API.

## Dashboard and API example

```http
GET /api/v1/projects/{id}/dora?days=30
Authorization: Bearer <token>
```

```json
{
  "generated_at": "2026-12-31T00:00:00Z",
  "window": {
    "from": "2026-12-01T00:00:00Z",
    "to": "2026-12-31T00:00:00Z",
    "days": 30,
    "timezone": "UTC"
  },
  "deployment_frequency": {
    "successful_deployments": 3,
    "per_day": 0.1,
    "per_week": 0.7
  },
  "lead_time": {
    "samples": 2,
    "excluded": 1,
    "median_seconds": 5400,
    "median_hours": 1.5
  },
  "change_failure_rate": {
    "total_deployments": 5,
    "failed_deployments": 2,
    "rate": 0.4,
    "unresolved_failures": 1
  },
  "mttr": {
    "incidents": 2,
    "resolved_incidents": 1,
    "unresolved_incidents": 1,
    "median_seconds": 7200,
    "median_hours": 2
  },
  "deployments": [
    {
      "id": "0192f3a4-2222-7000-8000-000000000101",
      "environment_id": "0192f3a4-2222-7000-8000-000000000201",
      "environment_name": "Production",
      "build_id": "0192f3a4-2222-7000-8000-000000000301",
      "commit_sha": "1111111111111111111111111111111111111111",
      "status": "healthy",
      "completed_at": "2026-12-30T12:00:00Z",
      "failed": false,
      "rollback": false,
      "change_start": "2026-12-30T10:00:00Z",
      "lead_time_seconds": 7200
    }
  ]
}
```

The example shows one of the five evidence rows; every returned row follows the
same shape and reconciles with the aggregate counts above.

The delivery room panel defaults to 30 days and offers 7, 30 and 90 day
windows. It shows the window boundary in UTC, the four metrics with their
sample/resolution counts, and refreshes when the workspace revision changes.
`days` outside 1-365 returns `400 VALIDATION_ERROR`; a caller without
`delivery.read` receives `403`.
