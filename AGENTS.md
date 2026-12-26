# AGENTS.md — SPM maintenance guide

`TASKS.md` is the delivery source of truth. Product intent lives in
`docs/ENTERPRISE_SPEC.md`, runtime topology in `docs/ARCHITECTURE.md`, and the HTTP
contract in `docs/openapi.yaml`.

## Session handoff

1. Read the active card in `TASKS.md` and the current state at the end of this file.
2. Run `git status`, `git branch --show-current`, `gh pr list --state open` and
   `gh pr checks <n>` before editing. Continue only the active branch/PR.
3. Keep the worktree clean; finish the card's `TASKS.md` evidence before merging.
4. At the end of the task, rewrite the current-state section and leave the next
   concrete step explicit.

## Repository shape

- `api/` — Go 1.27 Gin API. Entrypoint `api/cmd/api`; domain packages are under
  `api/internal/` (`server` owns routes, `workspace` owns the aggregate snapshot,
  `webhook`/`gitengine`/`cdengine` own provider ingestion, `migrate` owns SQL).
- `ui/` — Vue 3 + Vite SPA. API client is `ui/src/api/client.ts`; the workspace
  store drives the shared project snapshot. Playwright specs live in `ui/e2e/`.
- `ai/` — stateless FastAPI retrieval/RAG service. It receives authorized context
  from the API and never reads PostgreSQL or calls the network directly.
- `docker-compose.yaml` — production stack (Postgres 18, NATS JetStream, Gitea,
  act_runner, k3s/Argo CD, API, AI, nginx, Envoy).
- `docker-compose.test.yml` — isolated CI stack with `test_*` services. Gitea is
  pinned to **1.27.3**; 1.25+ is required for the Actions run-detail/jobs APIs used
  for build evidence. Do not downgrade it.

## Commands that matter

Run from the stated directory. CI is Ubuntu; the local checkout is Windows
PowerShell, so `bash scripts/...` needs WSL/Git Bash.

```powershell
# API (from api/)
go build ./...
gofmt -w internal/<pkg>/<file>.go      # format only touched files
go vet ./...
go test ./... -count=1
go test ./internal/webhook -run TestName -count=1
go run ./cmd/openapi -check           # route contract drift
go run ./cmd/migrate-lint             # forward migration safety
go test ./... -race -timeout=180s     # CI-equivalent unit run

# UI (from ui/)
npm ci
npm run typecheck
npm run typecheck:e2e
npm test
npm run build
npm run bundle:check                  # hard gzip chunk budget

# AI (from ai/)
python -m pip install -r requirements-test.txt
python -m pytest -q
```

Full local gates: `powershell -File scripts/verify.ps1` (Docker-based),
`bash scripts/ci-integration.sh` (migration + real Postgres/NATS/Gitea),
`bash scripts/ci-e2e.sh` (whole browser stack). `scripts/openapi.ps1` regenerates
`docs/openapi.yaml`; commit the generated file with route changes.

## Repo-specific traps

- CI checks `gofmt -l internal cmd`, not the whole repo. With `core.autocrlf=true`
  untouched files show as unformatted; format only files you edited.
- Go integration tests use the `integration` build tag and require `DATABASE_URL`
  and `NATS_URL`. Without them they skip; a local skip is not evidence. Required
  live contexts are path-aware: integration runs for API/test-stack changes, E2E
  runs for API/UI/AI/edge/test-stack changes.
- Every mutation is authorized server-side, audited and streamed; UI hiding is not
  a security control. The platform is offline-first: no external telemetry,
  analytics or runtime network calls. The production UI is built by
  `ui/Dockerfile`; host `ui/dist` is not a runtime dependency.
- The E2E Argo CD surface is a deterministic API double. It exercises SPM's real
  client/reconciler, not a real Argo CD control plane; do not claim full Argo
  control-plane evidence from E2E.
- Migrations are embedded and applied at API startup in lexical order. Forward
  files are expand-only; contract/drop statements belong in
  `api/internal/migrate/rollback/NNN_*.sql` (never embedded). Update
  `schema_test.go`'s expected latest migration, add a leading index for every new
  FK, and run `go run ./cmd/migrate-lint`.
- `docs/openapi.yaml` is generated from route metadata in `api/internal/server`.
  Add the route there, run the generator, and keep UI client paths in sync; tests
  reject undocumented routes and unknown UI paths.
- UI changes must pass `npm run typecheck:e2e` and the bundle budget in addition
  to unit tests. The Playwright suite fails axe on **serious** or **critical**
  WCAG violations.
- The E2E stack runs a real Gitea Actions runner. Build job/step evidence arrives
  through the delivery reconciler, so assertions may need up to ~30 s (default
  `SPM_DELIVERY_RECONCILE_SECONDS`). Gitea task lists alone do not expose
  conclusions; run detail is authoritative.
- Builds and deployments are read-only provider projections. There is deliberately
  no API for a human to set a build result; do not add one.
- Do not edit applied migrations, and do not commit `.env`, kubeconfigs, backups,
  dumps, models or `ui/dist`.

## PR and merge rules

- `master` is protected: PR-only, squash merge, no direct/force pushes. One task
  per branch/PR; use `feature/ fix/ change/ docs/ chore/ test/ perf/` prefixes and
  Conventional Commit messages. Reference the task ID in the PR body.
- Required contexts: `Go: fmt, vet, test, build`, `UI: typecheck, test, build`,
  `AI: pytest`, `Compose: config`, `Integration: real dependencies`,
  `E2E: Playwright and axe`, the `CodeQL*` contexts, `Images: docker build`, and
  `Security: dependency review`.
- Maintenance convention for this repository: **do not delete branches**, even
  after merge (this overrides the older `CONTRIBUTING.md` wording). Merge with
  `gh pr merge <n> --squash --delete-branch=false` only when the current head has
  all required checks green.
- When a card moves to `DONE`, update its `TASKS.md` status, acceptance evidence,
  Appendix C totals and the changelog row in the same PR. Never claim live
  integration/E2E/restore/RPO-RTO evidence that was not actually run; CI is the
  authority.
- Security claims must match the code. Self-approval tests stay unclaimed until
  `GOV-03` exists; `OPS-01` stays in progress until a real restore drill and
  measured RPO/RTO exist.

## Current maintenance state (update this section per task)

**Snapshot:** 2026-12-26.

- `master` contains DEL-01 (`630cd9d`), DEL-02 (PR #87, code head `08e32c2`),
  COD-01 (PR #93, code head `513d36a`), COD-02 (PR #95, code head `a14f37c`),
  COD-03 (PR #96, code head `114aa5f`), GOV-03 (PR #97, code head `b8cd13e`),
  COD-07 (PR #98, code head `167f64a`), COD-04 (PR #99, code head `45d8bcd`)
  and DEL-03 (PR #100, code head `4fd7648`, all 11 required contexts green in
  run 52004487662). All are DONE in `TASKS.md`; Phase 5 is 9 done / 3 todo,
  Phase 1 is 6 done / 6 todo and the overall plan is 41 done / 87 todo. Open
  Dependabot alerts: **0**; re-check after dependency changes. Run `git log -1`
  for the exact current head.
- Next ready card: **DEL-04** (DORA metrics, SSE and outbox reliability, branch
  `feature/delivery-dora-outbox`), unblocked by DEL-01..DEL-03. Keep event
  delivery provider-local with no external telemetry/SaaS, derive metrics from
  real builds/deployments, make SSE reconnect ordered/deduplicated and preserve
  NATS outage events through a transactional outbox with DLQ retry.
- Blocked/deferred: `COD-05` needs `COD-04` (done) and `TST-05` (still todo);
  `COD-06` needs `COD-05`; `QAT-01` is at 22.2% Go coverage versus the
  75%/90% target; `QAT-04/05/06/10` have TODO dependencies. `OPS-01` remains
  IN PROGRESS pending WAL/PITR, a real restore drill and measured RPO/RTO;
  `OPS-02`, `OPS-03`, `OPS-11` depend on it.
- UI gzip budget is very tight after DEL-03 (`238.1 KiB` of `238.3 KiB` JS
  gzip; ~0.2 KiB headroom), so upcoming view code must stay lazy or compact
  and pass `npm run bundle:check`.
- Baseline toolchain is now Go `1.27.5` with `golang.org/x/net` `v0.64.0` and
  `golang.org/x/crypto` `v0.60.0` (security bump in PR #93 for reachable
  GO-2026-7051/7052); all Go builder images use `golang:1.27.5-alpine`.
- Local environment: Docker/PostgreSQL are not available, so live integration,
  E2E, backup and restore runs are CI/operator work here. `api/tests/integration`
  skips without `DATABASE_URL`/`NATS_URL`.

When starting the next task, replace this section with the new active branch/PR,
head SHA, acceptance target and any new blocker; keep it short enough to read with
the rest of the file.
