# Argo CD reconciliation and health runbook

SPM treats Argo CD as the only source of deployment state. The API never
creates, syncs, rolls back or edits an Application, and there is no HTTP route
that accepts a deployment result from a user. Polling and verified webhooks
write the same read-only projection. Governed promotion and rollback requests
(DEL-03) are control records: they record policy decisions, approval evidence
and intended revision, and SPM settles their outcome from the next Argo CD
observation. A rollback request never calls an Argo CD mutating endpoint and
never creates a synthetic deployment row.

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

## Governed promotions and rollbacks (DEL-03)

Migration `033_delivery_promotion_rollback` adds four control-record tables and
the environment approval policy columns. None of them is a deployment writer:

| Table / column | Purpose |
|---|---|
| `environments.required_approvals`, `approver_roles`, `allow_self_approval` | Environment approval policy; `required_approvals` is 0-20, roles are a subset of `owner`, `maintainer`, `developer`, `admin` (default `["owner","maintainer"]`), self-approval defaults to false. Existing `requires_approval = TRUE` environments are backfilled to one required approval. |
| `delivery_promotions` | One promotion request with candidate build/revision, current target deployment, version diff, policy-check snapshot, policy snapshot, freeze-window snapshot, status, executor/observer and outcome. |
| `delivery_promotion_approvals` | One real-identity decision (`approved`/`rejected`) per approver and promotion; the unique partial index rejects duplicate decisions. |
| `delivery_promotion_freeze_exceptions` | Audited waiver tied to one promotion and the exact active freeze-window IDs it covered. |
| `deployment_freeze_windows` | Project-wide (`environment_id IS NULL`) or environment-scoped `[starts_at, ends_at)` freeze window with reason and creator. |

### Promotion lifecycle

1. **Request.** `POST /projects/:id/promotions` selects a target environment
   and either a source environment or a candidate build (plus an optional
   release). The API snapshots `version_diff` (`from_version`/`to_version`,
   `from_revision`/`to_revision`, `changed`, `release_changed`, images added and
   removed, and a summary) and a policy-check array. The checks are
   `build_ready` (candidate build status is `success`), `version_change`
   (candidate differs from the latest target deployment), `release_context`
   (required for production targets), `freeze_window` and `approval_quorum`.
   Requests with a failed blocking build/version/release check are rejected
   with `422` (`BUILD_NOT_READY`, `NO_VERSION_CHANGE` or `RELEASE_REQUIRED`),
   audited as denied and never stored.
2. **Status.** A stored promotion starts `blocked` when an active freeze window
   covers the target environment, otherwise `pending_approval`, or `approved`
   immediately when no approvals are required and no blocking check failed.
3. **Approvals.** `POST /projects/:id/promotions/:promotionId/approvals` records
   the caller's real user identity and resolved project role. The role must be
   listed in the promotion's `approver_roles` (`403 APPROVER_ROLE_NOT_ALLOWED`),
   the requester cannot approve their own promotion while self-approval is
   disabled (`403 SELF_APPROVAL_FORBIDDEN`), and a second decision by the same
   user is rejected (`409 DUPLICATE_APPROVAL`). A `rejected` decision moves the
   promotion to `rejected` immediately; approvals count distinct real approver
   IDs until `required_approvals` is met. Identity, role and self-approval
   denials are evaluated before state conflicts, so a forbidden approver always
   receives `403`. An otherwise allowed approval attempt while blocked by a
   freeze window returns `409 FREEZE_WINDOW_ACTIVE`.
4. **Freeze exceptions.** `POST
   /projects/:id/promotions/:promotionId/freeze-exception` requires a
   moderator (owner, maintainer or global admin) and a reason. It records the
   window IDs active at that moment; the exception covers only those windows.
   A newly active freeze window blocks execution again. An exception is
   rejected with `409 FREEZE_WINDOW_NOT_ACTIVE` when no active window covers
   the target environment or `409 INVALID_PROMOTION_STATE` once the promotion
   is executing or terminal.
5. **Execute.** `POST /projects/:id/promotions/:promotionId/execute` re-evaluates
   the freeze windows, approval quorum and policy checks at execution time, so
   an approval or exception cannot be reused after policy drift. It returns
   `409 FREEZE_WINDOW_ACTIVE` or `409 APPROVALS_REQUIRED` (with the promotion
   and current `environment_state`), `422 PROMOTION_POLICY_FAILED` after marking
   the promotion `failed` on any other blocking failure, or `409
   PROMOTION_IN_PROGRESS` when another promotion is already executing for the
   target environment. Otherwise it moves the promotion to `executing` with
   `202`, records `executed_by`/`executed_at`, and does not touch deployments.
6. **Settlement.** `syncArgo` calls `settleDeliveryOperations` inside the same
   transaction as the provider observation. An executing promotion is matched
   to the observed deployment by build ID, candidate revision or observed
   commit. A non-terminal observation stores `observed_deployment_id` and
   progress text while keeping `executing`; an observation mapped to
   `healthy/healthy` completes the promotion, and `failed`/`degraded`/
   `rolled_back`/`cancelled` marks it `failed`. Settlement writes the outcome,
   `completed_at`, an activity/SSE notification, a system audit event and the
   promotion counter.

### Rollback lifecycle

`POST /projects/:id/deployments/:deploymentId/rollback` requires the
`delivery.rollback` capability and a non-empty reason. The target is
`previous_deployment_id` when it is an earlier deployment in the same
environment with a different revision/build; otherwise the latest earlier
deployment with a different revision is used. An explicit
`target_deployment_id` is accepted only when it is an earlier deployment in the
same environment with a different revision. Invalid targets return `422
INVALID_ROLLBACK_TARGET` or `NO_ROLLBACK_TARGET`; a second concurrent rollback
for the environment returns `409 ROLLBACK_IN_PROGRESS`. The stored `impact`
records the environment, current and target deployment/version/revision,
`version_change`, release change and release IDs, image additions/removals and
a human-readable summary. The request records `executing` with `202` and waits
for Argo CD to observe the target revision; it never creates a deployment row.
Settlement matches the target deployment ID/build/revision and records
`completed` or `failed` with the observed deployment and outcome.

### Failure and provider state

- A failed promotion policy gate at execution marks the promotion `failed` and
  returns the current `environment_state`; a freeze denial leaves the promotion
  `blocked` with `environment_state` and never mutates deployments.
- A failed/settled rollback or promotion reports the observed Argo CD state and
  keeps the deployment projection exactly as observed (for example `degraded`
  health); the outcome explains what Argo CD observed and whether the
  environment projection records the provider state.
- Argo CD downtime leaves the control record `executing` and the last known
  deployment projection unchanged. The next successful reconciliation settles
  it; a stuck `executing` record is visible in the snapshot and operator query
  below.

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
- NATS publication failures do not roll back the database projection. Domain
  events and SSE patches are enqueued in the transactional `event_outbox`; the
  relay retries while NATS is unavailable, preserves order, dead-letters
  permanent/exhausted rows, and exposes the audited admin list/retry routes.
  SSE updates are also written to `sse_updates` in the worker transaction and
  replayed after reconnect from `Last-Event-ID`; the full contract is in
  [`DATA-MODEL.md`](DATA-MODEL.md), [`OBSERVABILITY.md`](OBSERVABILITY.md) and
  [`DORA.md`](DORA.md).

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

Governance operations add two bounded counters:

- `spm_delivery_promotions_total{event}` with `requested`, `approved`,
  `rejected`, `freeze_exception`, `executed`, `completed`, `failed` and
  `denied` (`other` for unknown).
- `spm_delivery_rollbacks_total{event}` with `requested`, `completed`, `failed`
  and `denied` (`other` for unknown).

Settlement events are counted after the Argo transaction commits; denied events
are counted for rejected requests and policy/freeze/approval denials.

## Approval and rollback runbook

1. **Prepare policy.** Confirm the target environment's required approval
   count, approver roles and self-approval setting in the delivery room. Owners
   and maintainers (or a global admin) may change policy; developers hold
   `delivery.deploy` for non-production targets only and cannot promote or
   execute to production, change policy, manage freeze windows or grant freeze
   exceptions.
2. **Request and review a promotion.** Request the promotion from a verified
   successful build or source environment. Review the displayed version diff
   and all policy checks (`Candidate build`, `Version change`, `Release
   context`, `Freeze windows`, `Approval quorum`) before asking for approvals.
3. **Collect real approvals.** Each approver signs in as themselves; the API
   rejects role-mismatched, self and duplicate decisions. Rejecting ends the
   request. Approvals are recorded with the user's name and project role for
   audit.
4. **Handle a freeze window.** If a freeze window blocks the promotion, confirm
   the window is intentional. A project owner/maintainer/global admin may grant
   an explicit, reasoned exception for the promotion; it covers only the
   windows active at grant time. New active windows block again, and removing a
   window is also audited.
5. **Execute and observe.** Execute from the delivery room once the promotion
   is approved. The promotion moves to `executing`; wait for Argo CD to sync
   the candidate revision and for the reconciler to settle it to `completed` or
   `failed`. A failed operation leaves the environment state reported in the
   response and delivery room; inspect provider health/drift evidence before
   retrying or rolling back.
6. **Roll back.** From the affected deployment row, an owner/maintainer/global
   admin with `delivery.rollback` requests a rollback with a reason. Review the
   stated impact (versions, revisions, release and image changes). A rollback
   request is only a governed request: Argo CD must reconcile the target
   revision, and the request settles from that observation. If it fails, the
   delivery room reports the observed provider state; fix forward or investigate
   the target revision's health.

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

-- Promotions waiting for approval or Argo CD, with policy/freeze context
SELECT p.id, e.name AS target_environment, p.status, p.candidate_version,
       p.required_approvals, p.freeze_blocked, p.outcome, p.created_at
FROM delivery_promotions p JOIN environments e ON e.id = p.target_environment_id
WHERE p.status IN ('blocked', 'pending_approval', 'approved', 'executing')
ORDER BY p.created_at;

-- Rollbacks still waiting for an Argo CD observation
SELECT r.id, e.name AS environment, r.status, r.impact->>'version_change' AS change,
       r.outcome, r.created_at
FROM deployment_rollbacks r JOIN environments e ON e.id = r.environment_id
WHERE r.status = 'executing'
ORDER BY r.created_at;
```

The E2E gate uses `api/cmd/argo-stub`, a deterministic read-only Argo CD API
double. It exercises SPM's real client, reconciler and delivery console; it is
not evidence for a real Argo CD control plane.
