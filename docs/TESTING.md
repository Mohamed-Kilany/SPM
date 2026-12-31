# Testing and CI evidence

This document describes what the pull-request gate proves, how the live
integration and browser stacks are built, and how to reproduce them locally.
`TASKS.md` remains the source of truth for task status; this guide explains the
mechanics behind the `QAT-02` and `QAT-03` evidence.

## Test layers

| Layer | Command | Runs in the PR gate |
|---|---|---|
| Go unit and package tests | `cd api && go test ./... -race -count=1` | Yes, `Go: fmt, vet, test, build` |
| Go integration suite (build tag `integration`) | `bash scripts/ci-integration.sh` | Yes, `Integration: real dependencies` |
| UI unit tests | `cd ui && npm test` | Yes, `UI: typecheck, test, build` |
| Browser E2E and axe | `bash scripts/ci-e2e.sh` | Yes, `E2E: Playwright and axe` |
| Board stress budget | `cd ui && npm run test:e2e:perf` | No, run on demand (hardware-sensitive) |
| AI service tests | `cd ai && python -m pytest -q` | Yes, `AI: pytest` |

Both live jobs are path-aware so the required contexts are always present but
only pay for the stack when it can be affected:

- The integration job runs on `api/`, `nats/`, `docker-compose.test.yml`,
  `Dockerfile.test`, `scripts/ci-integration.sh` or the PR workflow.
- The browser job runs on `api/`, `ai/`, `ui/`, `nats/`, `envoy/`,
  `docker-compose.test.yml`, `Dockerfile.test`, `scripts/ci-e2e.sh`,
  `scripts/act-runner-config.yaml` or the PR workflow.

Other pull requests get a fast green check, so the median gate stays within its
budget.

## Integration stack

`docker-compose.test.yml` defines an isolated Compose project (`spm-test`) with
its own network and volumes. The integration job starts only the services the Go
suite needs:

| Service | Purpose |
|---|---|
| `test_postgres` | Real PostgreSQL 18, fresh volume on every run |
| `test_nats` | Real NATS JetStream with the repository configuration |
| `test_gitea` | Real Gitea instance for webhook and repository integration |
| `test_api_backend` | API built from the pull request, migrations applied at startup |
| `test_runner` | Compiles and runs `api/tests/integration` with the `integration` tag |

The UI and edge services are not started by the integration job; the browser job
starts them. The full test stack still includes every service for manual
inspection.

PostgreSQL and NATS bind only to `127.0.0.1` on the runner (`55432` and `54222`
by default) so the upgrade rehearsal can reach them. They are not published by
the production stack.

## Browser E2E stack

The browser job starts the same isolated stack with the `e2e` profile and adds:

| Service | Purpose |
|---|---|
| `test_ai_service` | Real CPU-only AI service used by the workspace copilot |
| `test_ui_static` | Vue SPA built from the pull request |
| `test_ui_envoy` | Production edge configuration, browser-facing on `127.0.0.1:8080` |
| `test_argo_stub` | Deterministic Argo CD API double on `127.0.0.1:9090` |
| `test_act_runner` | Gitea Actions runner that executes the linked spec's workflow |

Gitea is published on `127.0.0.1:3000` for the Playwright runner. The API and
the runner job containers use the internal `http://test_gitea:3000` address.
Ports are overridable with `SPM_TEST_ENVOY_PORT`, `SPM_TEST_GITEA_PORT` and
`SPM_TEST_ARGO_PORT`.

`scripts/ci-e2e.sh` bootstraps the stack at runtime:

1. build the API, AI, UI and Argo-double images;
2. start PostgreSQL, NATS and Gitea;
3. create the `spm-admin` Gitea user, generate a scoped API token and create the
   `spm` organization;
4. generate an Actions runner registration token and start the runner;
5. start the API, AI service, UI, Envoy and Argo double;
6. install the Playwright browser and run the functional suite.

The runner executes jobs as sibling `alpine:3.21` containers on the Compose
network, so the linked spec's workflow is a real build with real Gitea Actions
state. The Argo double replaces only the control plane that would need a
privileged Kubernetes cluster: SPM's real Argo CD client and delivery reconciler
still list, match and project Applications. The production Compose stack runs
real Argo CD.

## Deterministic data

The test database starts from the embedded migrations. `007_seed_data.sql`
creates four accounts with fixed test-only credentials:

| User | Password | Role |
|---|---|---|
| `admin` | `Admin@1234` | admin |
| `demo` | `Demo@1234` | member |
| `developer` | `Demo@1234` | member |
| `tester` | `Demo@1234` | viewer |

The suites create unique users, projects and repositories per run. Volumes are
removed after every run, so no state leaks between pull requests. The credentials
are test fixtures, never production secrets.

## Test isolation and session invalidation

Membership and ownership changes invalidate the affected user's tokens so the
new roles take effect on the next request. Because JWTs carry second-precision
issue times, a sign-in made in the same wall-clock second as the change is also
rejected; the ownership tests wait for the next second before signing in again.
This is product behavior, not a test-only switch. The suite still asserts that
the pre-change token is rejected, then verifies the new role with a fresh
token.

## What the integration gate proves

1. **Migrations from zero.** The API starts against a fresh database and every
   embedded migration is applied and recorded in `schema_migrations`. The script
   compares the recorded count with the migration files and fails on a mismatch.
2. **Upgrade from the previous commit.** The script reads the migration files at
   `BASE_SHA` (the pull request base), applies them to a scratch database,
   records those versions, inserts a sentinel project, and starts the current
   API against that database. The current API must apply only the new
   migrations, become healthy, preserve the sentinel row and end with the
   current migration count. This is the N−1 database rehearsal; it does not
   replace the full release rehearsal in `docs/RELEASING.md`.
3. **Real dependencies.** The suite talks to PostgreSQL, NATS and Gitea over the
   Compose network. No database or message-bus mock is used. `DEL-04` adds
   `TestEventOutbox_ReplaysDurableEventsAfterNATSOutage` (offline enqueue in an
   isolated schema, unavailable-relay handling, then ordered replay and
   JetStream evidence after the publisher connection closes),
   `TestEventOutbox_DeadLetterListAndOperatorRetry` (real relay dead-letters a
   conflicting row, admin list/retry and audit), the ordered SSE reconnect tests
   in `sse_test.go`, and `TestDeliveryDora_*` (reconciliation against inserted
   builds, commits and deployments). Unit tests cover the DORA formulas, SSE
   replay/dedupe decisions and outbox backoff/admin validation without a live
   stack; `scripts/ci-integration.sh` remains the authority for the live tests.
4. **Failure diagnostics.** On failure the workflow uploads
   `integration-diagnostics` containing the Compose logs, the verbose Go test
   log (including failure stack traces) and the upgraded API log. There is no
   separate distributed-trace export yet; tracing is tracked by `OBS-02`.

## What the browser gate proves

`ui/e2e/linked-sdlc.spec.ts` drives one linked SDLC/STLC chain through the real
UI and API: project creation, PRD → epic → feature → story → task → subtask,
branch, commit, pull request, merge, a real Gitea Actions build, test plan,
suite, case, run, linked bug, release, sign-off and release, and finally an Argo
CD Application projected as a healthy deployment. It also exercises the DEL-03
governance path: approval policy, a freeze window that blocks a production
promotion, a reasoned freeze exception, real-identity approval, execution
settled by the Argo double, and a governed rollback with a reported outcome. It
asserts that no browser console error occurs and that the page makes no
non-local requests.

`ui/e2e/critical-flows.spec.ts` covers the critical paths outside that chain:

- search across projects with a saved filter;
- project settings persistence across a fresh workspace snapshot;
- invalid credentials rejected without leaving the login page;
- the profile page and its current-session evidence.

Every scan uses `ui/e2e/support/axe.ts`. The helper scans WCAG 2.0/2.1 A and AA
tags, attaches the complete report (violations, incomplete checks and pass count)
to the Playwright test, and fails on **serious** or **critical** violations.
Moderate and minor findings are attached as advisory evidence and do not fail
the gate.

On failure the workflow uploads `e2e-diagnostics` containing:

- `e2e-stack.log` — Compose logs for every service;
- `e2e-tests.log` — the Playwright console output;
- `ui/test-results/` — traces, screenshots and retained videos;
- `ui/playwright-report/` — the HTML report, including attached axe reports.

## Running locally

Both live stacks require a local Docker engine. From the repository root:

```bash
# Full isolated stack: PostgreSQL, NATS, Gitea, API, UI, edge and the suite.
docker compose -f docker-compose.test.yml up --build --exit-code-from test_runner

# Or reproduce the integration CI path, including migration and upgrade checks.
BASE_SHA="$(git rev-parse HEAD~1)" bash scripts/ci-integration.sh

# Browser gate: builds the E2E stack, bootstraps Gitea and runs Playwright.
bash scripts/ci-e2e.sh

# Keep either stack after a failed run for inspection.
KEEP_STACK=1 bash scripts/ci-e2e.sh
```

Local Playwright runs default to the installed Chrome channel. CI sets
`E2E_CHANNEL=bundled` and uses the Playwright-managed Chromium build. The board
stress spec is excluded from the functional run and is executed separately:

```bash
cd ui
npm run test:e2e:perf
```

The scripts remove the test volumes on success and on failure unless
`KEEP_STACK=1` is set. The Compose project name keeps them isolated from a local
`spm` stack.

To run only the tagged Go suite against an already-running stack:

```bash
docker compose -f docker-compose.test.yml run --rm --no-deps test_runner
```

## Known gaps

- `TestResourceLimits_IdleMemoryWithinBudget` needs the Docker CLI inside the
  test runner and skips when it is unavailable. The configured-limit sum is
  still checked, and the Compose definitions are validated separately. A
  dedicated resource-budget job belongs with `OPS-08`/`OPS-14`.
- The browser gate runs Chromium only. A cross-browser and device matrix is
  tracked as `GAP-43`; it is not part of the required context.
- The E2E stack uses the Argo CD API double, not a real Argo CD control plane.
  Argo CD itself is exercised in the production Compose stack; the gate covers
  SPM's client, reconciler and delivery projection.
- The 2,000-card stress budget is hardware-sensitive and runs on demand, not in
  the required gate.
- The upgrade rehearsal uses the pull request base commit as N−1. Once releases
  are published, the same script can be pointed at a release tag with
  `BASE_SHA`.
- Distributed tracing and trace export are `OBS-02`; the current failure
  artifacts are log-, test-output- and axe-report-based.
