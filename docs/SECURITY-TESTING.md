# Security testing

This document maps each security control in SPM to the automated test that proves it and the
required CI context that blocks a merge when the test fails. It is the evidence index for
`QAT-07`; it is not a claim that the controls were exercised against a production deployment.

The pull request gate is the authority. A test that only runs on a developer machine does not
satisfy this document. Every entry below runs in one of the required contexts:

| Required context | Runs |
|---|---|
| `Go: fmt, vet, test, build` | `go test ./... -race`, `go vet`, build |
| `UI: typecheck, test, build` | `vue-tsc`, `vitest run`, production build, bundle budget |
| `Integration: real dependencies` | PostgreSQL, NATS, Gitea, the AI service and the API |
| `E2E: Playwright and axe` | Browser flows against the composed stack |

## Control-to-test map

| Threat | Control | Automated test | Context |
|---|---|---|---|
| Anonymous access to a protected route | JWT middleware on every non-public route | `TestEveryNonPublicRouteRejectsAnonymous` | Go |
| Route accidentally made public | Explicit public allowlist | `TestPublicRoutesAreExplicitAllowlist` | Go |
| Member reaches global administration | `RequireRole(admin)` on every `/admin` route | `TestAdminRoutesRejectMembers` | Go |
| Read-only role creates a project | `RequireRole(admin, member)` on `POST /projects` | `TestProjectCreationRejectsReadOnlyRoles` | Go |
| Project role gains a capability it should not have | Capability matrix enforced by `RequireProjectCapability` | `TestProjectRoutesEnforceMatrix`, `TestProjectRoutesEnforceGlobalViewer`, `TestProjectRoutesAllowGlobalAdmin` | Go |
| IDOR through a project or artifact ID | Membership resolved from PostgreSQL on every project route; cross-project relations rejected | `api/tests/integration/isolation_test.go` (work items, features, test cases, comments, labels, custom fields, saved filters, links, exports) | Integration |
| Cross-project search, AI, export or SSE leakage | Project-scoped queries and project-bound single-use tickets | `api/tests/integration/isolation_test.go`, `api/tests/integration/sse_test.go` | Integration |
| CSRF through ambient cookies | Bearer-only authentication; no cookies; no CORS credential reflection | `TestAuthIsHeaderOnly`, `TestOriginHeaderCannotBypassAuthorization`, `TestSecurity_AuthResponsesSetNoCookies` | Go, Integration |
| XSS through comments, descriptions, filenames or AI output | Vue text interpolation; raw HTML limited to the static icon registry | `ui/src/security/xss.test.ts` | UI |
| Credential stuffing or login flooding | Per-IP login limiter, 30/minute | `TestLoginRateLimitBlocks` | Go |
| Search flooding | Per-IP search limiter, 120/minute | `TestSearchRateLimitBlocks` | Go |
| Webhook flooding or provider rotation | Shared per-IP webhook limiter, 300/minute | `TestWebhookRateLimitBlocks` | Go |
| Webhook replay | `webhook_deliveries` claim/complete ledger keyed by the provider delivery id; duplicate deliveries return `duplicate` | `TestSecurity_WebhookReplayIsIdempotent`, `TestConcurrentWebhooks_NoDuplicateEvents`, `TestWebhookHardening_DuplicateDeliveriesDoNotDuplicateBuilds`, `TestWebhookHardening_DuplicateDeliveriesDoNotDuplicateDeployments` | Integration |
| Stale or replayed timestamp | Optional `X-SPM-Timestamp` replay window, 300 seconds by default; `SPM_WEBHOOK_REQUIRE_TIMESTAMP` makes it mandatory | `TestValidateWebhookTimestamp`, `TestWebhookHardening_StaleTimestampIsRejected` | Go, Integration |
| Webhook signature or token bypass | HMAC/token verification with constant-time comparison before any write; repository and shared secrets support a rotation overlap | `api/tests/integration/webhook_test.go`, `TestTokenMatchesRejectsEmptySecrets`, `TestWebhookHardening_RepositoryTokenRotationOverlap`, `TestProjectIsolation_WebhookBinding` | Go, Integration |
| Webhook delivery loss after repeated failure | Attempt accounting, `dead` state, admin visibility and explicit audited requeue | `TestWebhookHardening_FailedDeliveryIsVisibleAndRequeueable`, `TestDeliveryCursorRoundTrip`, `TestEventIdentityHelpers` | Integration, Go |
| Secret leakage in errors or logs | Recursive audit redaction; generic authentication errors; no Authorization logging | `api/internal/audit/audit_test.go`, `TestSecurity_WebhookErrorsDoNotLeakSecrets` | Go, Integration |
| Upload abuse | Size, MIME, magic-byte, filename-traversal and active-content checks | `api/internal/attachments/attachments_test.go` | Go |
| Revoked session keeps working | Persistent session validation on every JWT request | `api/internal/auth/session_test.go`, `session_middleware_test.go`, `api/tests/integration/session_test.go` | Go, Integration |
| SSRF through a repository or provider URL | No user-controlled outbound URL; Git calls use the configured Gitea base | `TestOutboundPathsStayOnConfiguredHost`, `TestValidRepositoryName` | Go |

## Route authorization

`api/internal/server/security_test.go` binds the **real** router with empty handlers. Every
non-public route must be rejected by authentication middleware before a handler could run, so a
nil handler is never reached. The same file proves the public surface is exactly health,
login/refresh and the five webhook endpoints.

Project routes are covered twice: the anonymous gate above proves authentication, and the
capability-matrix tests in `routes_test.go` walk every project route for every project role and
for a global viewer. Together they satisfy "every route has a negative authorization test".

## CSRF and browser credentials

The API accepts credentials only from `Authorization: Bearer`. It does not read cookies, query
parameters or alternate headers. `TestAuthIsHeaderOnly` pins each rejected carrier, including a
token signed with the wrong secret. `TestOriginHeaderCannotBypassAuthorization` proves an
attacker `Origin` is not reflected and no CORS credential headers are emitted. The integration
test asserts that login and refresh responses never set a cookie.

There is deliberately no CORS middleware. The UI is served same-origin and proxies `/api` in
development; a cross-origin browser client is not a supported deployment.

## XSS

`ui/src/security/xss.test.ts` mounts the components that render attacker-controlled text and
asserts that an `<img onerror>` payload stays text: no `img`, `script` or `iframe` element is
created, and the payload does not execute. Coverage:

- work item descriptions in `WorkItemDrawer`
- comment bodies in `WorkItemDrawer`
- attachment filenames in `WorkItemDrawer`
- AI answers and citation titles in `AiCopilot`
- the only `v-html` sink, `AppIcon`, which renders a fixed icon registry and returns empty markup
  for an unknown name

A source guard reads every `.vue` file and fails if `v-html`, `innerHTML`, `outerHTML`,
`insertAdjacentHTML` or `document.write` appears anywhere except `AppIcon.vue`.

## Rate limits

`api/internal/server/routes.go` defines one budget per surface:

| Surface | Budget | Key |
|---|---|---|
| `POST /api/v1/auth/login` | 30/minute (default; `SPM_LOGIN_RATE_LIMIT`) | client IP |
| `POST /api/v1/auth/refresh` | 60/minute | client IP |
| `GET /api/v1/search` | 120/minute | client IP |
| All five webhook routes | 300/minute, shared | client IP |

The limiter is in-process and fixed-window. A multi-replica deployment must enforce the same
budgets at the ingress; the API limiter remains a backstop. The integration stack sets
`SPM_LOGIN_RATE_LIMIT=300` because the whole suite logs in from one container address; the
production default remains 30. Tests exhaust the real registered
route and assert `429` with `Retry-After`; the webhook test rotates providers after exhaustion to
prove the budget is shared. The OpenAPI contract documents `429` on every rate-limited route and
`TestOpenAPIContractMatchesRouter` fails if that documentation drifts.

## Webhook replay

`webhook.Store.Claim` inserts `(source, delivery_id)` into `webhook_deliveries` with
`ON CONFLICT DO NOTHING`. A completed delivery is never reclaimed; a failed delivery or a
processing claim older than five minutes may be retried. The integration replay test sends the
same signed delivery twice and asserts the second response is `duplicate`. The concurrent test
fires identical deliveries in parallel and asserts every response is `200`; the ledger's unique
`(source, delivery_id)` key is what prevents duplicate processing.

## Not covered here

- **Self-approval prevention.** The review model required to test this does not exist yet:
  `GOV-03` (reviewer identity and anti-self-approval) depends on `COD-03`. Today
  `pull_requests.review_status` is a client-supplied string, so a test would assert the wrong
  control. `GOV-03` must add the `pr_reviews` model, reviewer identity, commit-SHA binding and
  merge-policy evaluation, then extend this suite with self-approval, stale-approval and
  changes-requested tests. Until then, no self-approval guarantee is claimed.
- **Backup, restore and RPO/RTO.** These require a real restore drill and measured recovery
  objectives. They are tracked by `OPS-01` and are not simulated by unit tests.
- **Multi-replica rate limiting.** The in-process limiter is not a distributed control; the edge
  must enforce the same budgets.

## Running locally

From `api/`:

```bash
gofmt -l .
go vet ./...
go test ./... -count=1 -race -timeout=180s
go test -tags integration ./tests/integration/... -count=1
```

Integration tests skip unless `DATABASE_URL` and `NATS_URL` are set and the composed stack is
running. From `ui/`:

```bash
npm run typecheck
npm run test
npm run build
```

Local success is necessary but not sufficient. The required pull request contexts are the
release evidence.
