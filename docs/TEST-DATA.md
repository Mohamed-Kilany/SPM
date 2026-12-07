# Test data factories

`QAT-08` adds a deterministic factory for integration tests. One call creates a
project, one account per documented role and a complete planning, test, code,
build and deployment graph. Every row is synthetic, seed-derived and deleted
automatically.

The implementation lives in `api/tests/integration/factory.go`; the contract is
exercised by `api/tests/integration/factory_test.go` and runs in the
`Integration: real dependencies` CI job.

## Quick start

```go
func TestMyFeature(t *testing.T) {
    factory := NewFactory(t)          // registers t.Cleanup
    scenario := factory.NewScenario(t)

    workspace := fetchFactoryWorkspace(t, scenario.AdminToken, scenario.ProjectID)
    _ = workspace

    ownerToken := scenario.Login(t, "owner")
    _ = ownerToken
}
```

`NewFactory` skips the test unless `DATABASE_URL` and `NATS_URL` are set, so
ordinary `go test` runs without the integration stack remain unaffected.

## What one scenario contains

| Area | Fixture |
|---|---|
| Project | One active project owned by the `owner` role fixture |
| Roles | `owner`, `maintainer`, `developer`, `tester`, `viewer`, `global-viewer` |
| Planning | PRD, epic, feature, story, bug, sprint and release |
| Test management | Test plan, suite, manual case with steps, suite membership and a test run with a result |
| Code | Repository (`generic` provider), branch linked to the story and pull request linked to the branch |
| Delivery | Custom environment, build created by the signed CI webhook and deployment created by the signed CD webhook |

The global viewer owns a **second** project. SPM permits one owner per project,
so the fixture cannot also own the main scenario project. This second project
proves that a global `viewer` receives only `project.read`, `code.read` and
`delivery.read` even when the project role is `owner`.

Builds and deployments are not inserted directly. The factory sends signed
`/webhooks/ci/generic` and `/webhooks/cd/generic` deliveries using the
repository webhook token, so the real normalization and traceability paths run.
The `generic` repository provider keeps branch and pull request creation
independent of the optional Gitea container.

## Deterministic seeds

| Variable | Default | Purpose |
|---|---|---|
| `SPM_TEST_SEED` | `20261207` | Integer seed for every generated title, codename, SHA and identifier |
| `SPM_TEST_RUN_ID` | process start nanoseconds | Namespace for project, user and repository names |
| `SPM_TEST_KEEP_DATA` | unset | Set to `1` to keep rows for debugging instead of cleaning up |

Content is a pure function of the seed:

```go
factory := newFactory(t, 424242)
other := newFactory(t, 424242)
require.Equal(t, factory.Content(), other.Content())
```

Re-run a failed job with the same `SPM_TEST_SEED` to reproduce titles, steps,
commit SHAs, build identifiers and deployment revisions. Database UUIDs and
timestamps are allocated by PostgreSQL, so they are not reproducible; assert
relationships by ID rather than hard-coding UUIDs.

`SPM_TEST_RUN_ID` and a per-factory namespace prevent collisions between
repeated runs and parallel tests. Names are shaped as:

```
project:    QAT-08 <label> <codename> <namespace> <sequence>
user:       qat08-<namespace>-<sequence>-<label>@example.com
repository: qat08-<namespace>
```

## Role fixtures

The fixtures mirror [`docs/AUTHZ.md`](AUTHZ.md) and
`api/internal/auth/capabilities.go`. `Scenario.Login` signs in lazily on first
use and caches the token.

| Fixture | Global role | Project role | Effective capabilities |
|---|---|---|---|
| `owner` | `member` | `owner` | All |
| `maintainer` | `member` | `maintainer` | All |
| `developer` | `member` | `developer` | Read, planning, work items, tests, code write, PR review, delivery read/deploy |
| `tester` | `member` | `tester` | Read, work-item write, test write, delivery read |
| `viewer` | `member` | `viewer` | `project.read`, `code.read`, `delivery.read` |
| `global-viewer` | `viewer` | `owner` on the second project | `project.read`, `code.read`, `delivery.read` |

Membership changes invalidate a user's tokens until the next whole second. The
factory records the last change and `Scenario.Login` waits out that boundary
before the first sign-in. Tests should call `scenario.Login` rather than logging
in directly.

Every fixture shares the integration runner's client IP, so the test stack sets
`SPM_LOGIN_RATE_LIMIT=300` in `docker-compose.test.yml`. The production default
remains 30 logins per minute per IP.

The `owner` fixture creates the main project. This is deliberate: adding an
`owner` demotes the previous owner and invalidates their tokens, and the shared
admin session must stay valid for the rest of the suite. The shared admin uses
break-glass access for artifact creation and never becomes a project member.

## Cleanup

`NewFactory` registers `t.Cleanup`, so normal test completion, `require`
failures and subtests all trigger cleanup. `factory.CleanupNow()` runs it
immediately and is idempotent.

Cleanup is deliberately conservative:

- Only IDs recorded by this factory are considered.
- Project names must start with `QAT-08 ` and contain this factory's namespace.
- User names must start with `qat08-<namespace>-`.
- Projects are deleted before users so `projects.owner_id` cannot block the
  user delete; child tables cascade from `projects`.
- A row that fails the prefix check is left untouched and logged.
- If `DATABASE_URL` is empty or the database cannot be opened, cleanup logs and
  returns without deleting anything.

`SPM_TEST_KEEP_DATA=1` disables deletes and logs the kept IDs. Never point
`DATABASE_URL` at a production or shared database: the factory creates users and
projects through the public API and deletes them by ID.

## Parallel use

Each `NewFactory` gets a unique namespace from the test name, the run ID, the
seed and a process-wide counter. Two factories can create scenarios in parallel
without colliding on project names, usernames or repository names, and each
cleanup deletes only its own rows.

`TestFactoryParallel_Isolation` creates two scenarios concurrently and proves
each owner can read its own project but receives `403` for the other project.

Use `NewFactory(t)` inside each parallel subtest, not a factory shared across
subtests. A factory belongs to exactly one test or subtest.

## Synthetic data and PII

All generated accounts use the reserved `example.com` domain, and all generated
projects, users and repositories carry the `QAT-08` / `qat08-` prefixes. The
seed content describes a fictional workflow and never includes customer names,
addresses, phone numbers or production identifiers.

Do not import production dumps, copy real email addresses into fixtures or
attach real customer files. If a test needs a sensitive-looking value, generate
it from the seed and keep it on `example.com`.

## Related tests

| Test | Contract |
|---|---|
| `TestFactoryScenario_ArtifactCompleteness` | One call produces every artifact family and the links between them |
| `TestFactoryRoleFixtures_MatchAuthorizationMatrix` | `/auth/me` matches the documented role matrix, plus representative handler denials |
| `TestFactorySeed_IsDeterministic` | Equal seeds produce equal content; different seeds differ |
| `TestFactoryCleanup_IsScoped` | Cleanup removes only this factory's rows |
| `TestFactoryData_IsSynthetic` | Reserved domains and factory prefixes, seed-derived content |
| `TestFactoryParallel_Isolation` | Parallel scenarios do not share projects and cross-project reads are denied |

When the capability matrix changes, update `docs/AUTHZ.md`,
`api/internal/auth/capabilities.go` and the fixture table in this document
together. The integration test fails if `/auth/me` and the fixture expectations
drift.
