# Test plans, suites, case versions and run snapshots

Test management has these layers:

```text
Test plan (cycle, dates, owner)
└── Test suite (ordered selection, assignee, archive)
    └── Test suite case (ordered membership)
Test run ── snapshots plan_id, suite_id, plan_name, suite_name
└── Test result ── snapshots test_cases.revision in case_revision
    └── Test step result ── snapshots step text, position and revision
```

A **test case** remains the reusable definition. A **plan** schedules a cycle, a
**suite** keeps an ordered selection inside that plan, and a **run** executes
whatever its scope resolved to. Runs copy the plan and suite names and each
case's revision, so renaming or archiving later never rewrites history.

Every case create and edit also writes an immutable **case version**: the same
case fields plus its steps exactly as they were at that revision. Run results
reference the revision they executed, and their step results snapshot the step
text, so a later rewrite of the case cannot change what a completed run shows.

## Case versions

`POST` and `PUT` on a test case insert one row into `test_case_versions` and its
`test_case_version_steps` in the same transaction as the case write. The snapshot
records:

- the case fields (`title`, `description`, `preconditions`, `type`, `priority`,
  `status`, `automation_ref`, `owner_id`, `tags`);
- `feature_title`, so history survives a feature rename;
- `changed_by`/`changed_by_name`, so the author is readable even after a rename;
- every step's `position`, `action`, `expected_result` and `test_data`.

`GET /projects/{id}/test-cases/{caseId}/versions` returns the newest revision
first, including each version's steps, plus `total`, `before` and `limit` paging.
Versions are never updated or deleted through the API; deleting the case
cascades its history. Migration `020_test_case_versions` backfilled one snapshot
for every existing case at its current revision, so history starts complete.

## Shared step templates

`test_shared_steps` is a project-scoped library of reusable steps (`name`,
`action`, `expected_result`, `test_data`). Inserting a template into a case
**copies** the text and records `test_steps.shared_step_id` as provenance.

Shared steps are revisioned: create returns the token, update and delete require
`If-Match`/`expected_version`, and the same `428`/`409`/`400` rules apply. Names
are unique per project. Editing or deleting a template never rewrites a case that
already used it: deletion nulls `shared_step_id` and keeps the copied text.

## JSON export and import

`GET /projects/{id}/test-cases/export` returns the portable document
`spm.test-cases.v1`:

```json
{
  "format": "spm.test-cases.v1",
  "exported_at": "2026-11-21T10:00:00Z",
  "project_id": "…",
  "cases": [{ "title": "…", "steps": [{ "action": "…", "expected_result": "…" }] }]
}
```

`POST /projects/{id}/test-cases/import` accepts the same shape. The document is
validated completely before the first insert and applied in one transaction, so
a single invalid case rejects the whole import. A case without `feature_id` is
resolved by case-insensitive `feature_title` within the project; an unknown
title is a `422`. Each imported case gets a version snapshot and the response
lists `id`, `title` and `revision` per case.

## Step ordering

The step editor supports drag-free ordering: move a step up or down with the
arrow buttons or with `Alt+↑` / `Alt+↓` while the step is focused. Step
positions are rewritten as a contiguous 1-based sequence in the same update, and
the new case version snapshots the new order.

## Lifecycle

Plans start as `draft`. They can move to `active`, back to `draft`, or to
`archived`. `archived` is terminal: an archived plan cannot be reactivated and
cannot accept new suites, membership changes or runs. Plans are never hard
deleted through the API; historical runs keep their snapshot. This is the
"explicit confirmation" substitute from `TST-01`: deletion is not offered at
all.

Suites are ordered by `position` inside a plan. A suite can be archived and
restored. An archived suite rejects membership changes and new runs, but remains
readable in history.

## API

| Method | Path | Purpose |
|---|---|---|
| `POST` | `/projects/{id}/test-plans` | Create a plan (`draft` by default) |
| `PUT` | `/projects/{id}/test-plans/{planId}` | Update name, description, owner, dates or status |
| `PUT` | `/projects/{id}/test-plans/{planId}/suite-order` | Rewrite the order of every active suite |
| `POST` | `/projects/{id}/test-plans/{planId}/suites` | Create a suite |
| `PUT` | `/projects/{id}/test-plans/{planId}/suites/{suiteId}` | Update a suite or archive/restore it |
| `POST` | `/projects/{id}/test-plans/{planId}/suites/{suiteId}/cases` | Add cases by IDs, filter or CSV |
| `DELETE` | `/projects/{id}/test-plans/{planId}/suites/{suiteId}/cases/{caseId}` | Remove one membership row |
| `POST` | `/projects/{id}/test-cases` | Create a case and its first version snapshot |
| `PUT` | `/projects/{id}/test-cases/{caseId}` | Edit a case and snapshot the new revision |
| `DELETE` | `/projects/{id}/test-cases/{caseId}` | Delete a case, its steps and its history |
| `GET` | `/projects/{id}/test-cases/{caseId}/versions` | List case versions, newest first |
| `GET` | `/projects/{id}/test-cases/export` | Export every case as `spm.test-cases.v1` JSON |
| `POST` | `/projects/{id}/test-cases/import` | Import cases all-or-nothing |
| `POST` | `/projects/{id}/test-shared-steps` | Create a shared step template |
| `PUT` | `/projects/{id}/test-shared-steps/{sharedStepId}` | Update a template |
| `DELETE` | `/projects/{id}/test-shared-steps/{sharedStepId}` | Delete a template; copies keep their text |
| `POST` | `/projects/{id}/test-runs` | Create a run from IDs, filter, suite, plan or every case |
| `POST` | `/projects/{id}/test-runs/{runId}/finish` | Finish a run and return its summary |
| `PATCH` | `/projects/{id}/test-runs/{runId}/results/{resultId}` | Record a case-level result |
| `PATCH` | `/projects/{id}/test-runs/{runId}/results/{resultId}/steps/{stepResultId}` | Record a step result |
| `POST` | `/projects/{id}/test-runs/{runId}/results/{resultId}/steps/{stepResultId}/evidence` | Upload scanned step evidence |
| `POST` | `/projects/{id}/test-runs/{runId}/results/{resultId}/bug` | Create a linked bug from a failure |

Every mutation returns the standard revision envelope and ETag. Updates,
reorders and membership changes require `If-Match`, `?expected_version=` or an
`expected_version` body field:

- missing token → `428 REVISION_REQUIRED`;
- stale token → `409 REVISION_CONFLICT` with `current_version` and ETag;
- malformed token → `400 INVALID_REVISION`.

A run created from an archived plan returns `409 PLAN_ARCHIVED`; from an
archived suite it returns `409 TEST_SUITE_ARCHIVED`. Mutating an archived plan
returns `409 PLAN_STATE` and an archived suite returns `409 TEST_SUITE_ARCHIVED`.

## Membership resolution

`POST .../cases` accepts any combination of:

- `test_case_ids`: explicit IDs, all of which must belong to the project;
- `filter`: `feature_id`, `type`, `priority`, `status`; supplied fields are
  combined with `AND`;
- `csv`: one exact title per line. A leading `title`, `case` or `name` header is
  ignored, matching is case-insensitive, and the first created case wins a
  duplicate title.

The request is all-or-nothing. An unknown CSV title or an ID from another
project rejects the whole request. Every selector is merged, deduplicated and
appended in title order. Cases already in the suite are skipped and reported as
`skipped`; the response also returns `added`, `requested` and the new revision.

Reordering requires the **complete** active suite set. A partial list is a `422`
so a stale cart cannot silently drop a suite.

## Run scope

Run creation resolves cases in this precedence order:

1. `test_case_ids` — explicit selection;
2. `filter` — same filter object as suite membership;
3. `suite_id` — the suite's ordered membership;
4. `plan_id` — the union of cases in the plan's active suites;
5. no selection — every test case in the project.

`suite_id` must belong to `plan_id` when both are supplied. The run stores:

| Column | Meaning |
|---|---|
| `plan_id` / `suite_id` | Snapshot links; `ON DELETE SET NULL` so history survives plan removal |
| `plan_name` / `suite_name` | Names at run creation, unaffected by later renames |
| `test_results.case_revision` | `test_cases.revision` the result executed against |

Each result also creates `not_run` step results for every step in the case
revision it executes, copying `position`, `action`, `expected_result` and
`test_data` from `test_case_version_steps`. `test_step_id` links the current live
step when its position still matches and is nullable otherwise
(`ON DELETE SET NULL`), so editing the case later never rewrites an existing run.

| Column | Meaning |
|---|---|
| `test_step_results.case_revision` | Revision the step was executed against |
| `test_step_results.position` / `action` / `expected_result` / `test_data` | Snapshot of the version's step |
| `test_step_results.test_step_id` | Optional link to the live step, by position |

## Focused runner

`TestRunRunner.vue` executes one run in a dedicated modal, one step at a time.
The left list shows every step grouped by case with a status dot; the current
panel renders the snapshotted action, expected result and test data so later
case edits never change what the tester sees.

- **Status shortcuts:** `P` passed, `F` failed, `B` blocked, `S` skipped. The
  buttons carry the same hints. `←`/`→` (and `↑`/`↓`) move between steps,
  `G` raises a linked bug from the current failed step and `E` opens the
  evidence picker. Shortcuts are ignored while focus is in an input, textarea
  or select.
- **Autosave:** step notes are saved 700 ms after the last keystroke. Status
  changes save immediately. Closing or finishing flushes pending drafts, so a
  status click never waits for the note debounce.
- **Resume:** the current step, note drafts and evidence URLs are stored under
  `spm.runner.<projectId>.<runId>`. Reopening a run restores the draft and
  continues at the last step; finishing a run clears the key. Corrupt storage
  is ignored rather than blocking execution.
- **Deep link:** `?tab=tests&run=<runId>&focus=1` opens the focused runner;
  without `focus=1` the read-only run detail opens. Adding
  `&result=<resultId>&case=<caseId>` highlights and scrolls to the exact result
  evidence in the run detail.
- **Bug shortcut:** a failed step shows "Raise linked bug" (or `G`). The modal
  previews the captured run, case, step, environment, build, deployment and
  release/sprint context before the defect is written.

### Step evidence

`POST .../steps/{stepResultId}/evidence` is multipart with one `file` part.
Evidence reuses the work item attachment pipeline: extension allow-list,
magic-byte validation, active-markup rejection, EICAR detection, the configured
`ATTACHMENT_MAX_BYTES` limit (10 MiB by default) and ClamAV when
`CLAMAV_ADDR` is set. The attachment row uses
`entity_type='test_step_result'` and `entity_id=<stepResultId>`; the step's
`evidence_url` is set to the project-scoped download URL. Downloads require
`scan_status='clean'`. Replacing a file points the step at the new attachment;
the previous file stays addressable by ID for audit purposes.

## Defect creation and traceability

`POST .../test-runs/{runId}/results/{resultId}/bug` creates one defect from an
executed result. The request may override `title`, `description`, `severity`,
`priority`, `assignee_id`, `reproduction_steps`, `expected_result`,
`actual_result` and `step_result_id`. Defaults come from the result snapshot:

- The title is `Defect: <case> — step <n>: <action>` when a failed step exists,
  otherwise `Defect: <case>`.
- Without `step_result_id`, the first failed step is used. An explicit step must
  belong to the result (`400 VALIDATION_ERROR`).
- Expected and actual results fall back to the failed step, then the result.
- Reproduction steps default to the executed step actions.

The created work item stores `feature_id`, `environment_id`, `release_id` and
`sprint_id` from the run. Its description always appends a traceability block
with the run, case revision, result, step, environment, release, sprint, build
and deployment plus every executed step, expected/actual value and evidence
URL. The response returns the bug key and the artifact links written in the
same transaction:

| Source | Target | Link type |
|---|---|---|
| `test_result` | `work_item` | `found_bug` |
| `test_run` | `work_item` | `found_bug` |
| `test_case` | `work_item` | `found_bug` |
| `build` (when present) | `work_item` | `found_bug` |
| `deployment` (when present) | `work_item` | `found_bug` |

`test_results.bug_work_item_id` and, when a step was selected that step's
`bug_work_item_id`, point back to the bug. Repeatedly opening the same result
therefore resolves to the existing defect.

### Duplicate protection

Before inserting, the API searches open bugs (`status` not in `done`,
`cancelled`, `closed`, `verified`) in the project. A match is a normalized title
(case-insensitive, whitespace collapsed) or an existing link from the same test
result. A match returns:

```json
{
  "error": { "code": "DUPLICATE_BUG", "message": "A similar open bug already exists" },
  "duplicates": [
    { "id": "…", "key": "SPM-42", "title": "Checkout hangs", "status": "in_progress", "match_on": "test_result" }
  ]
}
```

`match_on` is `test_result` when the result or an artifact link already points
at the bug, otherwise `title`. Sending `force: true` creates the defect anyway
and relinks the result to the newest bug. The UI renders the matches and offers
"Create anyway"; a normal cancel leaves the existing bug untouched.

### Bulk creation

`POST .../test-runs/{runId}/bugs` accepts optional `result_ids` and `force`.
Omitting `result_ids` targets every result that is failed or has a failed step.
Unknown IDs return `400 INVALID_RESULT_IDS`. Each item is independent and
reports one status:

| Status | Meaning |
|---|---|
| `created` | Bug created, result/step linked, `bug_id` and `key` returned |
| `duplicate` | Open duplicates returned; retry with `force: true` to create |
| `skipped` | `already_linked` or `not_failed` |
| `failed` | `load_failed`, `duplicate_check_failed` or `create_failed` |

The response is a summary (`requested`, `created`, `duplicates`, `skipped`,
`failed`) plus per-item details, so a partial batch never rolls back successful
items. The UI preselects unlinked failures, disables results that already have
a bug, and lists the outcome for every selected case.

### Audit and events

Single creation records the `test.bug.create` audit action with the work item,
source result, run, case, step, environment, build and deployment. Bulk
creation records `test.bug.create` per created bug and one `test.bug.bulk_create`
summary event. Both paths call `recordActivity`, which inserts a project
activity row and publishes `workspace.changed` to SSE subscribers.

## Finishing and pass rate

`POST .../test-runs/{runId}/finish` is idempotent:

- An in-progress run with `not_run` cases returns `409 RUN_INCOMPLETE` unless
  the body is `{"force": true}`. The UI opens a confirmation instead of
  finishing silently.
- A forced finish leaves `not_run` counts in the summary and records the
  outcome as `incomplete`.
- Otherwise the outcome is `failed` when any case failed and `passed` when all
  remaining cases passed, were blocked or were skipped.
- Repeating finish on a completed run returns the same counts with
  `already_completed: true`; it never double counts the metric.

Automatic completion still happens when the last case receives a result, so
finish is primarily the explicit boundary and summary view. Runs snapshot the
case revision, so a completed run's summary is stable.

`spm_test_runs_completed_total{outcome}` is incremented exactly once per
transition to `completed`, with `outcome` limited to `passed`, `failed` or
`incomplete`. The pass rate is:

```text
passed / (passed + failed)
```

Blocked, skipped and `not_run` cases are excluded from the denominator and
reported separately; a forced incomplete run is visible through its
`incomplete` counter rather than being hidden in the pass rate.

## Automated result ingestion

`POST /api/v1/projects/{id}/test-runs/import` accepts either **JUnit XML** or
**SPM JSON**. The format comes from `?format=junit|json`, the
`X-SPM-Import-Format` header, or is inferred: a body whose first non-space
character is `<` is parsed as XML; otherwise it is parsed as JSON. The body is
limited to 8 MiB. CI identifiers may be sent in the payload, query string
(`run_id`, `commit`, `environment_id`, `feature_id`), or headers
(`X-SPM-Run-ID`, `X-SPM-Commit`); query/header values win over the payload.
Every import must link to an environment in the project.

### JUnit XML

The parser accepts `<testsuites>` or a single `<testsuite>` root, including
nested suites. The suite path is the slash-joined ancestor suite names (for
example `api/auth`). Each `<testcase>` becomes one result:

| JUnit element / attribute | Result field |
|---|---|
| ancestor `testsuite/@name` | `suite` (slash-joined) |
| `@classname`, `@name`, `@time` | `classname`, `name`, `duration_ms` (`seconds * 1000`) |
| optional `@automation_ref`, `@evidence_url` | explicit automation identity and evidence link |
| absent child | `passed` |
| `<failure>` or `<error>` | `failed` with `message` and body in `actual_result` |
| `<skipped>` | `skipped` with its message in `actual_result` |

Root or suite attributes `run_id` and `commit` seed the idempotency key when no
query/header identifier is supplied.

### SPM JSON

```json
{
  "run_id": "gitea-run-4821",
  "commit": "4f2c9ab",
  "environment_id": "0192f3a4-0000-7000-8000-000000000001",
  "feature_id": "0192f3a4-0000-7000-8000-000000000002",
  "source": "ci",
  "results": [
    {
      "test_case_id": "0192f3a4-0000-7000-8000-000000000003",
      "suite": "api",
      "classname": "TestLogin",
      "name": "TestLogin",
      "status": "passed",
      "duration_ms": 250,
      "actual_result": "",
      "evidence_url": "https://ci.internal/runs/4821/login.png",
      "steps": []
    }
  ]
}
```

`status` accepts `passed`, `failed`, `blocked`, `skipped` or `not_run` (plus
`pass`, `success`, `failure`, `error`, `pending` aliases). `evidence_url` must
be an `http(s)` URL or an absolute application path, at most 2048 characters.

### Matching and unmatched tests

For every result, identity is derived from `suite`, `classname` and `name`
(trimmed; canonical `suite/classname/name`, legacy `classname.name`). Matching
runs in this order within the project:

1. explicit `test_case_id` when it belongs to the project;
2. existing `test_cases.automation_ref` equal to explicit `automation_ref`,
   then the canonical `suite/classname/name`, then legacy `classname.name`;
3. existing `test_cases.title` equal to `title` (or `name`).

When a result matches, its result row records `import_metadata` (`source`,
`run_id`, `commit`, `suite`, `classname`, `name`, `identity`, `matched_by`,
`matched_ref`) and the result `evidence_url`. If no case matches and
`feature_id` is supplied, the API creates an automated, ready test case under
that feature with the explicit ref or canonical identity as `automation_ref` and
snapshots its first version. If no feature is supplied, the result is stored in
`test_import_unmatched` and returned in `unmatched_tests[]`; it is counted in
`total` and `unmatched` and never silently dropped. The response is:

```json
{
  "id": "0192f3a4-0000-7000-8000-000000000010",
  "duplicate": false,
  "total": 4,
  "matched": 3,
  "created": 0,
  "unmatched": 1,
  "run_status": "completed",
  "unmatched_tests": [
    {
      "suite": "api/auth",
      "classname": "TestMissing",
      "name": "TestUnknown",
      "automation_ref": "",
      "identity": "api/auth/TestMissing/TestUnknown",
      "status": "failed",
      "reason": "No matching test case and no feature selected for auto-creation"
    }
  ]
}
```

`run_status` is `completed` unless at least one imported result is `not_run`
(then `in_progress`). Imported `passed`/`failed`/`blocked`/`skipped` results
record `completed_at`; runs without a single linked result still complete.

### Idempotency

The idempotency key is `run:<run_id>` when a run ID is present, otherwise
`commit:<commit>`. A partial unique index on
`test_runs (project_id, import_key) WHERE import_key <> ''` enforces uniqueness,
and each import transaction serializes on per-project advisory locks for the
run ID and commit before looking up an existing run. Replaying the same run ID
or commit returns the original run and stored counts with `duplicate: true` and
does not insert results, unmatched rows, cases or activities. A commit-only
replay also finds a run originally imported with a run ID plus that commit, and
a later run-ID request with the same commit resolves a commit-only run. A
successful or duplicate import records the `test.import.completed` audit action
(a duplicate replay carries `reason: "duplicate import replay"`).

The import dialog exposes optional run ID and commit fields, displays the exact
summary line, a duplicate notice and the unmatched-test list. Validation errors
use `400 INVALID_PAYLOAD`/`VALIDATION_ERROR` or `422 TRACEABILITY_ERROR` when no
environment is linked.

## Coverage matrix and gap register

`GET /api/v1/projects/{id}/test-coverage` (requires `project.read`) returns a
feature-by-feature coverage matrix, a gap register, flaky details and a status
summary for every feature in the project. `flaky_window_runs` (2-100) may
override the project's window for that read.

Coverage uses each linked test case's **latest result**, selected by
`completed_at` (falling back to `updated_at`, then `created_at`, with the result
UUID as a deterministic tie-break). Status is assigned in this precedence:

| Status | Formula |
|---|---|
| `not_applicable` | the feature has an explicit coverage exception |
| `covered` | at least one linked case and **every** linked case's latest result is `passed` |
| `partial` | at least one linked case's latest result is `passed`, but not all |
| `gap` | no linked cases, or no linked case's latest result is `passed` |

Feature counts (`total_cases`, `passed_cases`, `failed_cases`, `not_run_cases`)
summarize the latest result of each linked case; `blocked`/`skipped`/missing
results count as not passed. `reason` explains the status. `evidence[]` lists
one entry per linked case with `test_case_id`, `test_case_title`,
`automation_ref`, `test_run_id`, `test_run_name`, `test_result_id`, latest
`status`, `completed_at`, imported `evidence_url` and an `internal_url` of the
form:

```text
/projects/<projectId>?tab=tests&run=<runId>&result=<resultId>&case=<caseId>
```

The matrix links each evidence entry to that URL; opening it shows the exact
run and highlights the result in the Test lab. A case with no result has
`status: not_run`, null run/result IDs and a case-only link.

The gap register (`gaps[]`) excludes `not_applicable` features. A feature with
no linked cases contributes one feature-level gap (`test_case_id: null`); each
linked case whose latest result is not `passed` contributes a case-level gap
with its latest run/result IDs, evidence URL and internal deep link. Skipped,
blocked and not-run results remain visible gaps rather than being hidden.

Coverage exceptions are stored in `test_coverage_exceptions` (one per feature,
reason 3-500 characters) and managed with:

- `PUT /api/v1/projects/{id}/features/{featureId}/test-coverage-exception`
  with `{"reason": "..."}` (requires `test.write`) — upserts the exception,
  records activity and audit action `test.coverage_exception.set`, and returns
  the exception.
- `DELETE .../test-coverage-exception` (requires `test.write`) — removes the
  exception, restores the computed status, records activity and audit action
  `test.coverage_exception.remove`, and returns `204`.

Exceptions never delete test cases or historical results.

## Flaky detection metric

A test case is **flaky** when, among its most recent `window_runs`
pass/fail executions, at least one result is `passed` and at least one is
`failed`. `blocked`, `skipped` and `not_run` results are ignored: they neither
consume the window nor make a case flaky. The default window is **10**
(`settings.flaky_window_runs`, validated 2-100 in project settings and on
`PUT /settings`); `GET /test-coverage?flaky_window_runs=N` can override it for a
single read. Invalid stored or supplied values fall back/are rejected
respectively.

`GET /test-coverage` reports `flaky_window_runs`, and `flaky_tests[]` with each
flaky case's `window_runs`, `sample_size`, `passed` and `failed` counts plus a
newest-first `history[]` of the exact run/result evidence links used for the
decision. The workspace metrics field `flaky_test_count` and the report
`flaky_tests` column use the same windowed detector with the project's
configured window. The formula is therefore:

```text
flaky(case, window) =
  count(passed in latest window pass/fail results) > 0
  AND count(failed in latest window pass/fail results) > 0
```

## Assignment and validation

- Plan owners and suite assignees must be project members (`422
  VALIDATION_ERROR`).
- Plan names and suite names are required, trimmed and limited to 255
  characters.
- `end_date` must not be before `start_date`.
- A new plan cannot start as `archived`.
- Filter enums match the case enums: `manual|automated`,
  `low|medium|high|critical`, `draft|ready|deprecated`.

## UI

The Test lab exposes a plan board above the case/run lists. It provides plan
creation and activation/archive, suite creation, up/down ordering, filter or CSV
case ingestion, membership removal and "Run suite". The run dialog exposes all
five scopes and shows the resolved case count before starting. Actions that the
API would reject (archived plan or suite) are hidden or disabled.

The case editor adds step reorder buttons and `Alt+↑`/`Alt+↓`, shared-template
insertion and a template manager, a per-case version history modal, and
Export/Import JSON buttons. Run step results render from their snapshot columns
first, falling back to live steps only when `test_step_id` is still linked.

## Evidence

- `api/internal/migrate/sql/019_test_plans_suites.sql` and its rollback
  companion define the plan/suite schema and revision triggers.
- `api/internal/migrate/sql/020_test_case_versions.sql` and its rollback
  companion define versions, shared steps and step-result snapshots, including
  the backfill of existing cases and the rollback treatment of snapshot-only
  step results.
- `api/internal/migrate/schema_test.go` enforces the latest migration, indexes
  and rollback completeness.
- `api/internal/workspace/handler_test_plans_test.go` covers plan transitions,
  date parsing and case deduplication.
- `api/internal/workspace/handler_test_versions_test.go` covers request
  normalization for versioned case and shared-step writes.
- `api/internal/workspace/handler_test_bugs_test.go` covers title
  normalization, automatic titles/reproduction, step selection, context
  composition, artifact-link targets, bulk skip reasons and summary counts.
- `ui/src/lib/testBugs.test.ts` covers the client-side context preview,
  deployment selection, duplicate-error extraction and bulk labels.
- `ui/e2e/linked-sdlc.spec.ts` raises a defect from a failed step, asserts the
  captured context, re-raises the same result to check the duplicate warning,
  and confirms the bulk dialog disables an already-linked result.
- `api/internal/migrate/sql/035_test_automation_ingest.sql` and its rollback
  companion add `test_runs` import keys, result evidence/metadata, unmatched
  import rows and coverage exceptions, with their leading indexes.
- `api/internal/workspace/testdata/junit-ci.xml` and
  `api/internal/workspace/test_automation_test.go` cover JUnit fixture parsing,
  identity/status/evidence normalization, idempotency keys, coverage formulas,
  gap evidence and windowed flaky history.
- `api/tests/integration/test_automation_ingest_test.go` (integration tag)
  proves JUnit matching/unmatched persistence, run-ID/commit idempotency,
  auto-created cases, coverage evidence links, exception audit/gap suppression
  and windowed flaky detection against real PostgreSQL.
- `ui/src/api/client.test.ts` covers coverage/exception calls and import
  idempotency query parameters.
- `ui/e2e/linked-sdlc.spec.ts` imports a JUnit run twice with the same run ID to
  verify duplicate handling, then asserts the coverage matrix status and exact
  evidence links, marks and unmarks a feature not applicable, and opens the
  linked result evidence in the Test lab.
- `ui/e2e/linked-sdlc.spec.ts` creates a plan, creates a suite, adds a case by
  CSV, runs the suite and asserts the snapshot context in the run detail.
