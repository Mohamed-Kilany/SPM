# Argo CD reconciliation and health runbook

SPM treats Argo CD as the only source of deployment state. The API never
creates, syncs, rolls back or edits an Application, and there is no HTTP route
that accepts a deployment result from a user. Polling and verified webhooks
write the same read-only projection.

## Application identity

An Argo CD Application belongs to exactly one SPM project. Resolution is
deliberate and never guesses across projects:

1. `metadata.name` equal to `projects.app_name`, or
2. the label `spm.io/project-id` (or `spm.project/id`) equal to the project UUID.

The environment is resolved from, in order:

1. the notification's `environment` field,
2. the `spm.io/environment` label,
3. the `environment` label,
4. the destination namespace matching an environment name or type,
5. the project's last environment as a compatibility fallback.

Set the explicit label for every Application:

```yaml
metadata:
  labels:
    spm.io/environment: "production"
```

## Evidence model

| Table | Grain | Source |
|---|---|---|
| `deployments` | project + environment + Argo app + live revision | Argo CD Application state |
| `deployment_syncs` | one observed sync/health transition | append-only provider evidence |
| `health_checks` | one health transition | Argo CD health and drift resources |

`deployments` carries the current projection:

- `sync_status`: `synced`, `out_of_sync` or `unknown`.
- `argo_revision`: the live revision Argo CD reports.
- `target_revision`: the desired `spec.source.targetRevision`.
- `source_repo_url`, `source_path`: the exact manifest source.
- `images`: the images Argo CD reports for the Application.
- `last_observed_at`, `observed_via`: freshness and the writer
  (`argocd-api` or `argocd-webhook`).
- `metadata.drift_resources`: bounded resource-level drift evidence with
  provider messages.

A new live revision creates a new deployment row, so the environment history
links every revision to its manifest source and, when the commit matches a
known build, to that build. `deployment_syncs` records state transitions for the
same revision; a stable application does not grow a row on every poll.

## Reconciliation

`DeliverySyncer` lists Argo CD Applications immediately at startup and then
every `SPM_DELIVERY_RECONCILE_SECONDS` seconds (default 30, range 5-3600).
Webhook delivery is the low-latency path; polling is the authoritative fallback.

A reconciliation write is idempotent:

- A PostgreSQL advisory lock serializes observations of the same
  project/environment/application/revision across API replicas.
- A webhook and a poll can arrive concurrently; both converge on one deployment
  row and one history entry per state transition.
- `last_observed_at` advances on every successful observation, but activity
  events and `deployment_syncs` rows are written only when the provider state
  actually changes.
- The same state arriving again through another delivery is a no-op for
  history and notifications. The delivery ledger still counts the webhook for
  audit and retry accounting.

## Drift and health

- `OutOfSync` is stored as `sync_status = out_of_sync` and surfaces as a drift
  warning in the delivery room. The live and target revisions are shown
  separately when they differ.
- `Degraded` and `Missing` health are stored as `degraded`; the provider's
  health, operation and resource messages are kept as evidence.
- Only drift/degraded resources are retained (up to 50 per observation) so an
  Application with hundreds of healthy resources does not bloat the workspace
  snapshot.
- Recovery is another provider observation. SPM updates the same deployment row
  and appends a new sync-history entry; no operator action is required.

## Failure behaviour

- Argo CD downtime leaves the last known deployment and evidence untouched.
  The reconcile run is counted as an error and the next interval retries.
- A failed webhook write returns an error so the delivery ledger can reclaim and
  retry. A duplicate delivery is a no-op for history and notifications, and a
  delivery for an older revision updates that revision's own row rather than
  rewriting the current manifest.
- A project with no environment is skipped with an explicit error in the API
  log; create the environment first.
- NATS publication failures do not roll back the database projection. The
  transactional outbox is tracked as `DEL-04`.

## Telemetry

The `argocd` source uses the shared delivery metrics:

- `spm_delivery_reconcile_runs_total{source="argocd",result=...}`
- `spm_delivery_reconcile_duration_seconds{source="argocd"}`
- `spm_delivery_reconcile_last_success_timestamp_seconds{source="argocd"}`

The last successful pass also exports:

- `spm_delivery_argocd_applications`
- `spm_delivery_argocd_applications_drifted`
- `spm_delivery_argocd_applications_degraded`

Alert when the last-success timestamp is older than three reconciliation
intervals. A rising drifted/degraded count is expected to correlate with the
drift warnings in the delivery room.

## Operator checks

```sql
-- Current drift and degraded applications
SELECT p.name, d.argo_app, d.sync_status, d.health_status, d.argo_revision,
       d.target_revision, d.last_observed_at
FROM deployments d JOIN projects p ON p.id = d.project_id
WHERE d.sync_status = 'out_of_sync' OR d.health_status IN ('degraded', 'unhealthy')
ORDER BY d.last_observed_at DESC;

-- State-transition history for one application
SELECT observed_at, sync_status, health_status, revision, target_revision,
       observed_via, details->'drift_resources' AS drift
FROM deployment_syncs
WHERE deployment_id = '<deployment-uuid>'
ORDER BY observed_at DESC;
```

The E2E gate uses `api/cmd/argo-stub`, a deterministic read-only Argo CD API
double. It exercises SPM's real client, reconciler and delivery console; it is
not evidence for a real Argo CD control plane.
