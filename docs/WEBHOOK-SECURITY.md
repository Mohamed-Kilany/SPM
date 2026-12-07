# Webhook security and delivery runbook

Inbound webhooks are the only unauthenticated write surface in SPM. Every
delivery is authenticated, replayed against a durable ledger, bounded by a
timestamp window and recorded for administrator inspection. This document is
the operational runbook for `COD-08`.

## Endpoints

| Endpoint | Provider | Authentication |
|---|---|---|
| `POST /api/v1/webhooks/gitea` | Gitea / GitHub-compatible | `X-Hub-Signature-256` HMAC over the raw body |
| `POST /api/v1/webhooks/argocd` | Argo CD Notifications | `Authorization: Bearer <token>` |
| `POST /api/v1/webhooks/git/:provider` | Git providers | `X-SPM-Webhook-Token` (or Bearer) repository token |
| `POST /api/v1/webhooks/ci/:provider` | CI providers | repository token |
| `POST /api/v1/webhooks/cd/:provider` | CD providers | repository token |

All five routes share one per-IP fixed-window limiter (300 requests/minute by
default). The limiter is in-process, so a multi-replica deployment must also
enforce an equivalent limit at the edge.

## Signature and token verification

- Comparisons use constant time. An empty expected secret or empty presented
  value never authenticates a caller.
- Gitea verifies, in order: the repository's current token, the repository's
  unexpired previous token, `GITEA_WEBHOOK_SECRET`, then
  `GITEA_WEBHOOK_SECRET_PREVIOUS`.
- Argo CD accepts `ARGOCD_WEBHOOK_TOKEN` or `ARGOCD_WEBHOOK_TOKEN_PREVIOUS`.
- Generic providers resolve the repository by its current or unexpired previous
  token. A payload that names another project or application is rejected with
  `403 PROJECT_MISMATCH`; the token, not the payload, chooses the project.
- Provider path parameters must match `^[a-z0-9][a-z0-9_-]{0,31}$`. A delivery
  id longer than 255 characters is SHA-256 hashed before it is used as a ledger
  key.

## Replay and idempotency

`webhook_deliveries` is the exactly-once ledger. Its key is
`(source, delivery_id)` where `delivery_id` is the provider delivery header
(`X-Gitea-Delivery`, `X-GitHub-Delivery`, `X-ArgoCD-Delivery`, `X-SPM-Delivery`,
`Idempotency-Key`, and provider equivalents). When a provider sends no header,
the SHA-256 hash of the body is used, so an exact replay is still a duplicate.

- The first authenticated delivery is claimed as `processing`.
- A completed replay returns `200 {"status":"duplicate"}` without touching
  builds, deployments or pull requests.
- A crashed `processing` claim older than five minutes may be reclaimed.
- Failed deliveries are retried; the provider's next redelivery increments
  `attempts`.
- `event_id` is stored for audit only. Builds and deployments additionally
  deduplicate on their normalized database identity (`external_id`,
  `commit_sha`, `argo_app` + `argo_revision`).

### Timestamp window

Clients may send `X-SPM-Timestamp` as Unix seconds or RFC3339. The delivery is
rejected with `401 STALE_WEBHOOK` when the absolute clock skew exceeds
`SPM_WEBHOOK_TIMESTAMP_TOLERANCE_SECONDS` (default `300`).

The header is optional by default so providers that cannot send it keep
working. Set `SPM_WEBHOOK_REQUIRE_TIMESTAMP=true` to require it on every
webhook. Enable this only after every provider is configured to send the
header, otherwise all deliveries are rejected.

## Secret rotation

### Repository tokens

```http
POST /api/v1/projects/{id}/repositories/{repoId}/webhook-token/rotate
Authorization: Bearer <token with code.write>
Content-Type: application/json

{"overlap_seconds": 86400}
```

- `overlap_seconds` defaults to `86400` and must be between `0` and `604800`.
- The response contains the new `webhook_token` exactly once and, when the
  overlap is open, `previous_token_expires_at`.
- The previous token authenticates only until that timestamp. `0` closes the
  overlap immediately.
- Update the provider, verify a successful delivery, then let the window
  expire. The endpoint records `repository.webhook_token.rotate` in the audit
  log; tokens are never written to the audit payload.

### Shared Gitea and Argo CD secrets

1. Move the current value to `GITEA_WEBHOOK_SECRET_PREVIOUS` or
   `ARGOCD_WEBHOOK_TOKEN_PREVIOUS`.
2. Set the new value in `GITEA_WEBHOOK_SECRET` or `ARGOCD_WEBHOOK_TOKEN`.
3. Roll the API deployment and update the provider.
4. After the overlap window, clear the previous variable and roll again.

Both values are compared in constant time, so the order of the checks does not
leak which secret matched.

## Failed deliveries and dead letters

`SPM_WEBHOOK_MAX_ATTEMPTS` (default `8`) bounds retries. When a failed delivery
reaches the budget, `Release` marks it `dead`; a dead delivery is never
reclaimed automatically.

Administrators can inspect the ledger:

```http
GET /api/v1/admin/webhook-deliveries?source=gitea&status=dead&limit=50
```

The response is keyset-paginated: pass `next_cursor` back as `cursor`. Valid
sources are `gitea`, `argocd` and `generic`; valid statuses are `processing`,
`completed`, `failed` and `dead`. Each row exposes `attempts`, `event_id`,
`error`, `retryable`, `received_at` and `last_attempt_at`.

Requeue a failed or dead delivery after fixing the cause:

```http
POST /api/v1/admin/webhook-deliveries/gitea/<delivery-id>/requeue
```

Requeue resets `attempts` to `0` and status to `failed`, so the provider's next
redelivery can claim it. Completed or processing deliveries return
`409 NOT_RETRYABLE`. Every requeue writes `webhook.delivery.requeue` to the
audit log with the previous status, attempts and error.

## Telemetry

| Metric | Labels | Use |
|---|---|---|
| `spm_webhook_deliveries_total` | `source`, `result` | Outcome mix and rejection/failure rate |
| `spm_webhook_delivery_duration_seconds` | `source` | Processing latency |

`result` is bounded to `accepted`, `duplicate`, `rejected`, `stale`, `ignored`,
`failed` and `requeued`. Alert on a sustained `failed` rate, any `stale` spike
(clock drift or replay attempt) and any `dead` row older than the provider's
retry horizon. See [`OBSERVABILITY.md`](OBSERVABILITY.md#webhook-delivery).

## Troubleshooting

| Symptom | Likely cause | Action |
|---|---|---|
| `401 UNAUTHORIZED` | Wrong secret/token, or the previous value was cleared too early | Check the provider secret and the previous-variable overlap |
| `401 STALE_WEBHOOK` | Clock skew beyond the tolerance, or timestamp required and missing | Sync the sender clock; send `X-SPM-Timestamp`; adjust the tolerance |
| `403 PROJECT_MISMATCH` | Payload names another project or application | Fix the provider payload; the token is authoritative |
| `200 {"status":"duplicate"}` | Delivery id was already completed | Expected; no action |
| Delivery never appears | Authentication failed before the ledger claim | Check the API log and the rejected metric |
| `dead` delivery | Attempt budget exhausted | Fix the cause, then requeue through the admin endpoint |
| Provider retries exhaust quickly | The provider treats non-2xx as retryable | Confirm the handler returns 5xx only for retryable processing errors |
