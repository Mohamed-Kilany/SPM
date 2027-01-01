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

**Snapshot:** 2027-01-01.

- `master` contains dependency PRs #101-#107 (including `pgx v5.14.0` and the
  UI toolchain bumps), DEL-04 (PR #108, final code head `627f520`) and TST-05
  (PR #109, final code head `b3ba3ba`, all 11 required contexts green in run
  [53149349703](https://github.com/Mohamed-Kilany/SPM/actions/runs/53149349703)).
  DEL-04 and TST-05 are DONE in `TASKS.md`; Phase 4 is 12 done / 1 todo, Phase
  5 is 10 done / 2 todo, Phase 1 is 6 done / 6 todo and the overall plan is 43
  done / 85 todo. Open Dependabot alerts: **0**; re-check after dependency
  changes. Run `git log -1` for the exact current head.
- Next ready card: **COD-05** (merge box, policies and merge methods, branch
  `feature/code-merge-policy`), now unblocked by COD-04 and TST-05; it is the
  remaining dependency for `COD-06`. Other unblocked P1 cards are `UX-01`,
  `SRH-01`, `AI-01`, `OBS-02`, `OPS-07`, `OPS-12` and `QAT-01`.
- Blocked/deferred: `COD-06` needs `COD-05`; `QAT-04/05/06/10` have TODO
  dependencies. `OPS-01` remains IN PROGRESS pending WAL/PITR, a real restore
  drill and measured RPO/RTO; `OPS-02`, `OPS-03`, `OPS-11` depend on it.
  `QAT-01` is still open at 22.2% Go coverage versus the 75%/90% target.
- UI gzip budget is `310,000 B` (`302.7 KiB`) JS gzip (`20,000 B` CSS, largest
  chunk `156,250 B`) after the 25% TST-05 reset; measured `247,479 B`
  (`241.7 KiB`, 61.1 KiB headroom) with largest chunk `123,807 B`
  (`120.9 KiB` / `152.6 KiB`). Keep upcoming view code lazy or compact and pass
  `npm run bundle:check`.
- Baseline toolchain is Go `1.27.5` with `golang.org/x/net` `v0.64.0` and
  `golang.org/x/crypto` `v0.60.0` (security bump in PR #93 for reachable
  GO-2026-7051/7052); all Go builder images use `golang:1.27.5-alpine`.
- Local environment: Docker/PostgreSQL are not available, so live integration,
  E2E, backup and restore runs are CI/operator work here. `api/tests/integration`
  skips without `DATABASE_URL`/`NATS_URL`.

When starting the next task, replace this section with the new active branch/PR,
head SHA, acceptance target and any new blocker; keep it short enough to read with
the rest of the file.
