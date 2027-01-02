# Observability

This document defines the SPM metrics contract: where metrics are exposed, how
they are named, which labels are allowed and what is deliberately not measured
yet. It is the source of truth for dashboards and alerts built on `OBS-01` and
its follow-ups (`OBS-02`..`OBS-05`).

## 1. Endpoint and exposure

The API serves `/metrics` on a **separate internal listener**, never on the
public API port:

| Setting | Default | Meaning |
|---|---|---|
| `METRICS_ADDR` | empty (disabled) | Listen address for the metrics server, for example `0.0.0.0:9090` |
| `METRICS_TOKEN` | empty (no token) | When set, requests must send `Authorization: Bearer <token>` |

`docker-compose.yaml` sets `METRICS_ADDR=0.0.0.0:9090` for the API container but
does **not** publish port 9090. The endpoint is reachable only from the compose
network. Production must keep the port off the public edge or set
`METRICS_TOKEN`; both controls are supported.

The public API router does not register `/metrics`, so it is absent from
`docs/openapi.yaml` and from the public ingress contract. Scraping is a
cluster-internal operation.

Example Prometheus scrape configuration:

```yaml
scrape_configs:
  - job_name: spm-api
    metrics_path: /metrics
    static_configs:
      - targets: ["api_backend:9090"]
    # Only when METRICS_TOKEN is set:
    authorization:
      type: Bearer
      credentials_file: /etc/prometheus/spm-metrics-token
```

The backup job publishes its last-known state through a JSON status file
instead of a second metrics endpoint. Set `BACKUP_STATUS_FILE` to the file path
inside the API container; Compose mounts `./backups` read-only at `/backups`, and
the documented `.env.example` value is `/backups/backup-status.json`. The
collector reads the file on every scrape. A missing file reports
`spm_backup_status_present 0` without failing the scrape; an unreadable or
invalid file also increments `spm_backup_status_read_errors_total`. See
[`docs/BACKUP-RESTORE.md`](BACKUP-RESTORE.md).

## 2. Naming conventions

- Every metric starts with `spm_`.
- Counters end in `_total`. They are monotonic for the life of the process.
- Durations are seconds, use `_seconds`, and are histograms.
- Timestamps use `_timestamp_seconds` and are Unix seconds.
- Labels are low-cardinality and bounded by code, never by user input.
- A route label is Gin's registered template (`/api/v1/projects/:id`), never a
  raw path. Unknown paths use the label `unmatched` instead of echoing the URL.
- Dependency names are fixed: `gitea`, `argocd`, `ai`.

## 3. Metric catalog

### HTTP (RED)

| Metric | Type | Labels | Meaning |
|---|---|---|---|
| `spm_http_requests_total` | counter | `method`, `route`, `status` | Requests by route template and status |
| `spm_http_request_duration_seconds` | histogram | `method`, `route` | Request latency |
| `spm_http_requests_in_flight` | gauge | - | Requests currently executing |

### Build

| Metric | Type | Labels | Meaning |
|---|---|---|---|
| `spm_build_info` | gauge (always 1) | `component`, `version`, `commit`, `built_at` | Release identity injected at build time |

`spm_build_info` is the metric form of the `/health` `build` object. It is the
join key between a metric anomaly and a released tag.

### PostgreSQL

| Metric | Type | Labels | Meaning |
|---|---|---|---|
| `spm_db_pool_connections` | gauge | `state` (`acquired`, `idle`, `total`, `max`) | Pool occupancy |
| `spm_db_pool_acquires_total` | counter | - | Pool acquisitions |
| `spm_db_pool_empty_acquires_total` | counter | - | Acquisitions that had to wait |
| `spm_db_pool_canceled_acquires_total` | counter | - | Canceled acquisitions |
| `spm_db_pool_new_connections_total` | counter | - | Connections opened |
| `spm_db_pool_acquire_duration_seconds_total` | counter | - | Cumulative acquisition time |

### NATS

| Metric | Type | Labels | Meaning |
|---|---|---|---|
| `spm_nats_connected` | gauge | - | 1 when connected, 0 otherwise |
| `spm_nats_reconnecting` | gauge | - | 1 while reconnecting |
| `spm_nats_subscriptions` | gauge | - | Active subscriptions |
| `spm_nats_reconnects_total` | counter | - | Reconnect attempts |
| `spm_nats_messages_in_total` | counter | - | Messages received |
| `spm_nats_messages_out_total` | counter | - | Messages published |
| `spm_nats_bytes_in_total` | counter | - | Bytes received |
| `spm_nats_bytes_out_total` | counter | - | Bytes published |

### SSE

| Metric | Type | Labels | Meaning |
|---|---|---|---|
| `spm_sse_connections_active` | gauge | - | Live project update streams |
| `spm_authz_invalidations_total` | counter | `scope`, `reason` | Published token/project/session invalidations (`user`/`project`/`session`, fixed reasons) |

### Sessions

| Metric | Type | Labels | Meaning |
|---|---|---|---|
| `spm_auth_sessions_active` | gauge | - | Sessions that can currently authenticate |
| `spm_auth_session_events_total` | counter | `event` | Session lifecycle events |

`event` is one of `created`, `refreshed`, `revoked`, `revoke_all`, `expired`,
`session_limit` or `reuse_detected`. `revoke_all` counts a bulk revocation pass
(password change, account deactivation, admin update), not the number of
sessions it revoked. `session_limit` means the per-user cap evicted older
sessions; a sustained rate points at a client that signs in on every launch or a
cap that is too low. `reuse_detected` means an already rotated refresh token was
presented again and the whole family was revoked. Treat any sustained reuse rate
as a security incident and correlate it with `auth.refresh` audit events.

```promql
sum(rate(spm_auth_session_events_total{event="reuse_detected"}[15m])) > 0
```

The session model and client refresh flow are documented in
[`SESSIONS.md`](SESSIONS.md).

### Planning

| Metric | Type | Labels | Meaning |
|---|---|---|---|
| `spm_planning_conflicts_total` | counter | `resource` | Rejected stale writes on revisioned planning resources |
| `spm_board_move_failures_total` | counter | `reason` | Rejected or failed board moves by bounded reason |

`resource` is a fixed lowercase name (`prd`, `epic`, `feature`, `work item`, `test case`,
`sprint`, `release`), never an ID. A sustained conflict rate means clients hold
stale revisions; investigate the UI/API snapshot path before raising it. Revision and ETag
semantics are in [`docs/DATA-MODEL.md`](DATA-MODEL.md).

`reason` for board moves is one of `conflict`, `wip`, `invalid_transition`,
`invalid_request`, `not_found` or `error`. The counter increments once for each
rejected `PATCH /projects/{id}/work-items/{itemId}/status`; successful moves are
covered by the HTTP request metric and the `work_item.move` audit event. A move
that fails after the client applied it optimistically is retried by the board,
so a short burst of `conflict` or `error` is expected during a stale-snapshot
recovery. Alert on a sustained failure share or on `wip` rejections rising after
a policy change:

```promql
sum(rate(spm_board_move_failures_total[5m]))
/
clamp_min(
  sum(rate(spm_http_requests_total{
    method="PATCH",
    route="/api/v1/projects/:id/work-items/:itemId/status"
  }[5m])),
  1
) > 0.25
```

Move audit events and the UI retry contract are described in
[`docs/BOARD-VIEWS.md`](BOARD-VIEWS.md#8-moving-work-items).

### Test execution

| Metric | Type | Labels | Meaning |
|---|---|---|---|
| `spm_test_runs_completed_total` | counter | `outcome` (`passed`, `failed`, `incomplete`) | Runs that transitioned to `completed` |

The counter increments exactly once per run, whether completion came from the
last case result or from `POST .../test-runs/{runId}/finish`. Repeating finish
returns `already_completed: true` without a second increment. `incomplete`
means the run was force-finished with `not_run` cases remaining.

The pass rate is computed per run from cases: `passed / (passed + failed)`,
excluding blocked, skipped and `not_run`. The run-level outcome counter supports
a coarse trend of how often completed runs are fully green:

```promql
sum(rate(spm_test_runs_completed_total{outcome="passed"}[7d]))
/
clamp_min(sum(rate(spm_test_runs_completed_total[7d])), 1)
```

Alert on a sustained drop in the `passed` share, or on any increase in
`outcome="incomplete"` when the project expects full coverage. Finishing rules
and the outcome mapping are in
[`docs/TEST-MANAGEMENT.md`](TEST-MANAGEMENT.md#finishing-and-pass-rate).

### Automated ingestion and flaky metric

The workspace snapshot and report export expose `metrics.flaky_test_count`, the
number of test cases that have both `passed` and `failed` results among their
most recent `settings.flaky_window_runs` pass/fail executions (default 10,
2-100). `blocked`, `skipped` and `not_run` results are ignored. The same
windowed detector drives `flaky_tests[]` in `GET /api/v1/projects/{id}/test-coverage`
(overridable for one read with `flaky_window_runs`); each entry carries the
exact run/result evidence history used to classify the case. Automated imports
record `test.import.completed` audit actions with duplicate/run/commit summary
fields, and coverage exception changes record `test.coverage_exception.set` and
`test.coverage_exception.remove`. Ingestion idempotency and the coverage formula
are defined in
[`docs/TEST-MANAGEMENT.md`](TEST-MANAGEMENT.md#automated-result-ingestion).

### Code review

| Metric | Type | Labels | Meaning |
|---|---|---|---|
| `spm_pr_reviews_total` | counter | `state` (`approved`, `changes_requested`, `commented`, `other`), `result` (`submitted`, `dismissed`, `rejected`, `other`) | Review actions and server-side rejections |
| `spm_pr_review_latency_seconds` | histogram | `state` (`approved`, `changes_requested`, `commented`, `other`) | Time from pull request creation to a submitted review |
| `spm_pr_merges_total` | counter | `method` (`merge`, `squash`, `rebase`, `other`), `result` (`merged`, `blocked`, `conflict`, `failed`, `already_merged`, `other`) | Merge requests by resolved method and outcome |
| `spm_pr_merge_duration_seconds` | histogram | `method` (`merge`, `squash`, `rebase`, `other`) | Merge request latency by resolved method |

`result="rejected"` covers self-approval denials, duplicate approvals and
unauthorized dismissals; the API still records the audit event. Latency buckets
span one minute to seven days. Review labels are bounded enumerations; reviewer,
project and PR identifiers are never used as labels. Reviewer assignment,
review-team CRUD, the review queue and CODEOWNERS gate reasons are observable
through audit/activity events and merge-box responses and add no new metric
labels. `result="blocked"` covers merge-policy, conflict and freshness blocks
before a provider call, `conflict` covers provider-side merge conflicts,
`failed` covers provider/transport failures, and `already_merged` records the
idempotent retry path without counting a second merge. Merge labels use only the
bounded method and result enumerations; commits, branches, reviewers and project
identifiers are never labels. See [`CODE-REVIEW.md`](CODE-REVIEW.md).

```promql
# Review rejection rate
sum(rate(spm_pr_reviews_total{result="rejected"}[1h]))
/ clamp_min(sum(rate(spm_pr_reviews_total[1h])), 1)

# p90 time from PR creation to approval
histogram_quantile(0.90,
  sum by (le) (rate(spm_pr_review_latency_seconds{state="approved"}[7d])))

# Merge block rate and p95 merge latency
sum(rate(spm_pr_merges_total{result="blocked"}[1h]))
/ clamp_min(sum(rate(spm_pr_merges_total[1h])), 1)
histogram_quantile(0.95,
  sum by (le) (rate(spm_pr_merge_duration_seconds[5m])))
```

### Code search

| Metric | Type | Labels | Meaning |
|---|---|---|---|
| `spm_code_search_queries_total` | counter | `result` (`ok`, `empty`, `validation`, `timeout`, `forbidden`, `not_found`, `error`) | Code search requests by outcome |
| `spm_code_search_query_duration_seconds` | histogram | `result` | Search latency including snippet extraction |
| `spm_code_search_index_runs_total` | counter | `trigger` (`manual`, `scheduled`), `result` (`success`, `skipped`, `error`) | Local index runs by trigger and outcome |
| `spm_code_search_index_duration_seconds` | histogram | `trigger` | Local index run latency |

Query latency buckets span 5 ms to 2 s to match the 500 ms p95 search target
and the 2-second request timeout. Labels are bounded enumerations; queries,
branches, paths and repository names are never labels. See
[`CODE-SEARCH.md`](CODE-SEARCH.md).

```promql
# Code search p95 latency (target < 500 ms on the reference index)
histogram_quantile(0.95,
  sum by (le) (rate(spm_code_search_query_duration_seconds[5m])))

# Timeouts or failed index runs
sum(rate(spm_code_search_queries_total{result="timeout"}[5m])) > 0
sum(rate(spm_code_search_index_runs_total{result="error"}[15m])) > 0
```

### Webhook delivery

| Metric | Type | Labels | Meaning |
|---|---|---|---|
| `spm_webhook_deliveries_total` | counter | `source` (`gitea`, `argocd`, `generic`, `other`), `result` (`accepted`, `duplicate`, `rejected`, `stale`, `ignored`, `failed`, `requeued`) | Inbound delivery outcomes |
| `spm_webhook_delivery_duration_seconds` | histogram | `source` | End-to-end handler latency |

A rising `result="rejected"` or `result="stale"` rate indicates a signature or
clock problem, not normal traffic. `result="failed"` counts deliveries whose
processing raised an error and remain retryable; the ledger moves them to
`dead` after `SPM_WEBHOOK_MAX_ATTEMPTS` attempts. Administrators inspect and
requeue failed or dead rows through `/api/v1/admin/webhook-deliveries`. Alert on
any sustained `failed` rate and page when a `dead` delivery is older than the
provider's retry horizon. The rotation, replay-window and dead-letter runbook is
in [`docs/WEBHOOK-SECURITY.md`](WEBHOOK-SECURITY.md).

```promql
sum by (source, result) (rate(spm_webhook_deliveries_total[5m]))
```

### Audit

| Metric | Type | Labels | Meaning |
|---|---|---|---|
| `spm_audit_writes_total` | counter | `outcome` (`success`, `failure`) | Audit persistence attempts |
| `spm_audit_write_duration_seconds` | histogram | - | Audit insert latency |
| `spm_audit_chain_valid` | gauge | - | `1` when the last chain verification passed |
| `spm_audit_chain_rows_checked` | gauge | - | Rows examined by the last verification |
| `spm_audit_chain_last_verified_timestamp_seconds` | gauge | - | Time of the last verification |
| `spm_audit_partitions_pruned_total` | counter | - | Expired audit partitions dropped |

A failed audit write is a security signal. Alert on any
`spm_audit_writes_total{outcome="failure"}` increment and on
`spm_audit_chain_valid == 0`. The audit schema, retention and incident runbook
are in [`docs/AUDIT.md`](AUDIT.md).

Ownership transfers emit `project.ownership.request`, `accept`, `decline`,
`confirm`, `cancel` and `transfer` entries. Offboarding emits
`admin.user.offboard` with the reason, reassigned counts and revoked session
count, plus one `project.ownership.transfer` entry per moved project. The
sessions revoked by offboarding increment
`spm_auth_session_events_total{event="revoke_all"}` and
`spm_authz_invalidations_total{scope="session",reason="offboarding"}`.

### Backup

| Metric | Type | Labels | Meaning |
|---|---|---|---|
| `spm_backup_status_present` | gauge | - | `1` when the status file was readable at scrape time |
| `spm_backup_last_attempt_timestamp_seconds` | gauge | - | Last backup attempt (`0` when never run) |
| `spm_backup_last_success_timestamp_seconds` | gauge | - | Last successful, verified bundle (`0` when never run) |
| `spm_backup_last_failure_timestamp_seconds` | gauge | - | Last failed attempt (`0` when never failed) |
| `spm_backup_last_verified_timestamp_seconds` | gauge | - | Last successful verification or drill check |
| `spm_backup_last_drill_timestamp_seconds` | gauge | - | Last restore drill (`0` when never run) |
| `spm_backup_last_drill_ok` | gauge | - | `1` when the last drill passed, `0` when it failed or never ran |
| `spm_backup_last_duration_seconds` | gauge | - | Duration of the last attempt |
| `spm_backup_last_size_bytes` | gauge | - | Size of the last successful bundle |
| `spm_backup_age_seconds` | gauge | - | Seconds since the last successful backup, `0` when none |
| `spm_backup_encrypted` | gauge | - | `1` when the last successful bundle is encrypted |
| `spm_backup_successes_total` | counter | - | Successful attempts recorded in the status file |
| `spm_backup_failures_total` | counter | - | Failed attempts recorded in the status file |
| `spm_backup_consecutive_failures` | gauge | - | Consecutive failed attempts |
| `spm_backup_status_read_errors_total` | counter | - | Status reads that failed for a reason other than a missing file |

The `_total` values are replayed from the status file rather than counted in the
API process, so they reset when the file is replaced. Alert on
`spm_backup_consecutive_failures`, `spm_backup_age_seconds` and the timestamps;
do not infer a failure from a counter reset alone.

### Outbound dependencies

| Metric | Type | Labels | Meaning |
|---|---|---|---|
| `spm_dependency_requests_total` | counter | `dependency`, `method`, `status` | Gitea and Argo CD calls |
| `spm_dependency_request_duration_seconds` | histogram | `dependency`, `method` | Dependency latency |
| `spm_ai_requests_total` | counter | `operation`, `outcome` | AI calls by fixed endpoint |
| `spm_ai_request_duration_seconds` | histogram | `operation` | AI latency |

The AI `operation` label is the fixed path (`/semantic-search`, `/ask`,
`/insights`). Gitea and Argo CD calls do not label the path or repository name,
because those values are unbounded.

### Delivery reconciliation

| Metric | Type | Labels | Meaning |
|---|---|---|---|
| `spm_delivery_reconcile_runs_total` | counter | `source`, `result` | Reconciliation runs (`gitea-actions`, `gitea-repos`, `argocd`) |
| `spm_delivery_reconcile_duration_seconds` | histogram | `source` | Reconciliation latency |
| `spm_delivery_reconcile_last_success_timestamp_seconds` | gauge | `source` | Last successful run |
| `spm_delivery_argocd_applications` | gauge | none | Applications observed in the last successful Argo CD pass |
| `spm_delivery_argocd_applications_drifted` | gauge | none | Observed Applications with `OutOfSync` |
| `spm_delivery_argocd_applications_degraded` | gauge | none | Observed Applications whose health is `Degraded` or `Missing` |

The Argo gauges keep the last successful observation when the provider is
unavailable; the reconcile last-success timestamp exposes staleness. Build
identity, evidence tables, stale-build policy and failure behaviour are
documented in [`DELIVERY-INGESTION.md`](DELIVERY-INGESTION.md); deployment
identity, drift evidence and the operator queries are in
[`DELIVERY-ARGOCD.md`](DELIVERY-ARGOCD.md).

Repository inventory synchronization uses the `gitea-repos` reconcile source.
Provider call latency is exported by the shared Gitea dependency histogram
`spm_dependency_request_duration_seconds{dependency="gitea",method="GET"}` (and
the matching `spm_dependency_requests_total` counter). The runbook, sync-state
semantics and queries are in [`REPOSITORY-SYNC.md`](REPOSITORY-SYNC.md).

### Delivery governance

| Metric | Type | Labels | Meaning |
|---|---|---|---|
| `spm_delivery_promotions_total` | counter | `event` (`requested`, `approved`, `rejected`, `freeze_exception`, `executed`, `completed`, `failed`, `denied`, `other`) | Promotion lifecycle events and denials |
| `spm_delivery_rollbacks_total` | counter | `event` (`requested`, `completed`, `failed`, `denied`, `other`) | Rollback requests, settlements and denials |

Labels are bounded enumerations; project, environment, user, revision and error
values are never labels. `completed`/`failed` settlement events are counted
after the Argo CD observation transaction commits; `denied` covers rejected
requests, role/capability denials, freeze blocks, missing approvals and invalid
rollback targets. Promotion approval and freeze-exception outcomes are also
recorded in the audit log and activity feed. See
[`DELIVERY-ARGOCD.md`](DELIVERY-ARGOCD.md).

```promql
# Delivery governance denials
sum by (event) (rate(spm_delivery_promotions_total{event=~"denied|failed"}[15m]))

# Promotion completion versus failure
sum(rate(spm_delivery_promotions_total{event="completed"}[1h]))
/
clamp_min(sum(rate(spm_delivery_promotions_total{event=~"completed|failed"}[1h])), 1)

# Rollback failures
sum(rate(spm_delivery_rollbacks_total{event="failed"}[15m])) > 0
```

### Event outbox and SSE durability

| Metric | Type | Labels | Meaning |
|---|---|---|---|
| `spm_event_outbox_events_total` | counter | `kind` (`event`, `sse_update`, `other`), `result` (`enqueued`, `published`, `retry`, `dead`, `unavailable`, `retried`, `other`) | Transactional outbox lifecycle outcomes |
| `spm_event_outbox_pending` | gauge | - | Pending outbox rows waiting for delivery or retry backoff |
| `spm_event_outbox_dead` | gauge | - | Dead-lettered outbox rows requiring an operator retry |

`result="unavailable"` means the relay observed NATS disconnected and left the
row pending without consuming an attempt; a sustained value or a rising
`spm_event_outbox_pending` indicates a NATS outage, not data loss. `retry`
counts transient publish failures; `dead` counts permanent failures (including
optimistic-concurrency sequence conflicts) or a row that reached
`max_attempts` (default 10, exponential backoff capped at 5 minutes).
`result="retried"` is recorded by the audited operator retry endpoint.

```promql
# Dead letters needing an operator action
spm_event_outbox_dead > 0

# Backlog growing while NATS is unavailable
spm_event_outbox_pending > 25
sum(rate(spm_event_outbox_events_total{result="unavailable"}[5m])) > 0

# Outbox failures
sum by (kind) (rate(spm_event_outbox_events_total{result=~"retry|dead"}[15m])) > 0
```

Operators inspect and retry dead letters with a global `admin` token:

```bash
GET  /api/v1/admin/event-outbox?status=dead&kind=event&limit=50
POST /api/v1/admin/event-outbox/{outboxId}/retry
```

The list omits `payload` bytes and exposes `payload_size` plus safe metadata
(`kind`, `event_type`, `subject`, `status`, `attempts`, `max_attempts`,
`last_error`, timestamps, `result_sequence`). Only `dead` rows can be retried;
other states return `409 NOT_RETRYABLE`. A successful retry resets the row to
`pending` with a fresh attempt budget, wakes the relay immediately and records
an `event_outbox.retry` audit entry (see [`AUDIT.md`](AUDIT.md)). Investigate
the provider/DB cause before retrying; a permanent conflict will dead-letter
again because the row's headers are unchanged.

SSE updates also live in `sse_updates` (written in the worker transaction) and
record only the bounded metrics above. `spm_sse_connections_active` remains the
live stream gauge; a reconnect replays ordered patches from `sse_updates` after
`Last-Event-ID`, deduplicates by sequence and emits `event: resync` when the
cursor is ahead of the durable event log or older than the stored coverage.

### Runtime

The registry also exports the standard Go collector (`go_*`) and process
collector (`process_*`) families. They are not renamed.

## 4. Cardinality rules

1. Never use a request path, query string, project ID, repository name, user
   ID or error message as a label.
2. Route labels come from `gin.Context.FullPath()`; unknown routes collapse to
   `unmatched`.
3. Dependency labels are constants declared in code.
4. AI operations are fixed endpoint paths.
5. New labels require a review of the maximum series count in the pull
   request. A label whose values grow with customer data is rejected.

## 5. Example queries

```promql
# Request rate by route
sum by (route) (rate(spm_http_requests_total[5m]))

# 5xx ratio
sum(rate(spm_http_requests_total{status=~"5.."}[5m]))
  / sum(rate(spm_http_requests_total[5m]))

# p95 latency for the project workspace API
histogram_quantile(0.95,
  sum by (le) (rate(spm_http_request_duration_seconds{route=~"/api/v1/projects/:id.*"}[5m])))

# Pool saturation
spm_db_pool_connections{state="acquired"} / spm_db_pool_connections{state="max"}

# Dependency error rate
sum by (dependency) (rate(spm_dependency_requests_total{status=~"error|5.."}[5m]))
  / sum by (dependency) (rate(spm_dependency_requests_total[5m]))

# Stale reconciliation
time() - spm_delivery_reconcile_last_success_timestamp_seconds{source="gitea-actions"} > 300
time() - spm_delivery_reconcile_last_success_timestamp_seconds{source="gitea-repos"} > 900

# Gitea provider latency (includes repository inventory sync and Code reads)
histogram_quantile(0.95,
  sum by (le) (rate(spm_dependency_request_duration_seconds{dependency="gitea",method="GET"}[5m]))) > 2.5

# Argo CD drift or degraded health observed in the last pass
spm_delivery_argocd_applications_drifted > 0
spm_delivery_argocd_applications_degraded > 0

# Code review rejections (self-approval, duplicate approval, author dismissal)
sum(rate(spm_pr_reviews_total{result="rejected"}[5m])) > 0

# Audit writes failing, or a broken audit chain
sum(rate(spm_audit_writes_total{outcome="failure"}[5m])) > 0
spm_audit_chain_valid == 0

# No successful backup in 26 hours
time() - spm_backup_last_success_timestamp_seconds > 26 * 3600

# Repeated backup failures, or a missing status file
spm_backup_consecutive_failures > 0
spm_backup_status_present == 0

# Stale or failed restore drill
spm_backup_last_drill_ok == 0
time() - spm_backup_last_drill_timestamp_seconds > 90 * 24 * 3600
```

## 6. Deliberately deferred

- **Tracing and exemplars.** `OBS-02` adds OpenTelemetry traces; the histograms
  here are ready for exemplars when tracing lands.
- **Dashboards and alert rules.** `OBS-03`..`OBS-05` own the packaged
  dashboards, SLOs and alert routing. This document defines the contract they
  consume.

## 7. Verification

The required gate proves:

- `/metrics` returns Prometheus text and the Go/process/build families.
- The route label is the registered template, not a raw identifier.
- 404 requests use `unmatched`.
- A configured token returns 401 without credentials and 200 with them.
- SSE, AI, dependency, code-review, code-search, delivery-governance and
  reconciliation collectors record bounded labels; `TestPullRequestReviewMetrics`
  covers the review counter and latency histogram, `TestCodeSearchMetrics`
  covers code-search query/index counters, latencies and unknown-label
  collapsing, `TestDeliveryGovernanceMetrics` covers promotion/rollback event
  bounds and unknown-label collapsing, and `TestEventOutboxMetrics` covers the
  outbox counter labels plus pending/dead gauges.
- The backup collector reports a missing status file as
  `spm_backup_status_present 0` and a valid file as `1` with the expected
  timestamps and counters.
