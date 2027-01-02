# Pull requests, checks and review evidence

The Code workspace presents pull requests as read-only projections of the
internal Git engine (Gitea) plus SPM's own CI evidence. Every endpoint requires
the `code.read` capability and resolves the project and repository server-side;
the browser never receives a provider token. Pull request creation, updates and
merges remain the existing audited mutation flows.

## Endpoints

| Route | Behaviour |
|---|---|
| `GET /api/v1/projects/{id}/pull-requests` | Lists pull requests with `repository_id`, `state` (`all,open,closed,merged,draft`), `author`, `reviewer`, `label`, `page` and `limit` (maximum 100). Returns `{pull_requests,page,limit,has_more,source,warnings,available_labels,filters}`. |
| `GET /api/v1/projects/{id}/pull-requests/{prId}` | Returns the normalized pull request, `available_labels`, `warnings`, `source`, the complete `timeline` of attributable conversation events, plus `reviews`, `review_threads` and the server-evaluated `merge_box` (see [`CODE-REVIEW.md`](CODE-REVIEW.md)). |
| `GET /api/v1/projects/{id}/pull-requests/{prId}/commits` | Provider commit page (`page`, `limit`, maximum 100): SHA, message, author identity, time, files count, additions and deletions. |
| `GET /api/v1/projects/{id}/pull-requests/{prId}/checks` | Required/optional checks from local build jobs and provider commit statuses, with steps, duration, failure reason, commit SHA and proxy log URL. |
| `GET /api/v1/projects/{id}/pull-requests/{prId}/checks/{jobId}/logs` | Streams the provider job log for the build job identified by its external provider job ID, bounded to 1 MiB. |
| `GET /api/v1/projects/{id}/pull-requests/{prId}/files` | Paginated changed files (`page`, `limit`, maximum 100) with unified patches backfilled from the bounded provider diff, `has_more`, `patch_limited` and `warnings`. |
| `POST /api/v1/projects/{id}/pull-requests/{prId}/merge` | Audited, idempotent merge. Accepts optional `strategy`, `commit_message`, `merge_commit_sha` and `delete_branch`; evaluates the merge box first, enforces the project merge method, returns `422 MERGE_POLICY_BLOCKED`/`MERGE_CONFLICT` with the merge box and `200` with `already_merged: true` on repeated requests. |
| `PUT /api/v1/projects/{id}/pull-requests/{prId}` | Updates pull request metadata; `status: "merged"` is executed through the same audited, idempotent merge path as `POST .../merge`. |

`docs/openapi.yaml` is generated from these routes and checked by the Go
contract tests. Unknown providers return `422 GIT_PROVIDER_UNSUPPORTED` for
provider-only reads; the list/detail endpoints fall back to the synchronized
projection cache with `source: "cache"` and a warning. Provider reviews are
synchronized into first-class `pr_reviews` rows on detail reads and webhooks;
review submission, dismissal, threads and merge-policy truth are documented in
[`CODE-REVIEW.md`](CODE-REVIEW.md). Merge method policy (`merge`, `squash`,
`rebase`), pre-merge conflict and branch-freshness checks, delete-branch
handling, idempotency and post-merge work item/branch/build/deployment link
transitions are also documented there.

## Pull request list and cache fallback

- **Provider first:** Gitea's `/pulls` endpoint is queried with coarse `state`,
  `poster` (author) and resolved label IDs pushed down. Because Gitea has no
  reviewer filter and no SPM draft/merged distinction in its list API, the API
  scans bounded provider pages (at most 20 pages of 50), applies the exact
  derived state, author, label and reviewer filters, and only then slices the
  requested page. Review lookups for the reviewer filter are capped at 150 PRs
  and produce a warning when the bound is reached.
- **Derived status:** `merged` → `merged`, provider `closed` → `closed`,
  provider draft → `draft`, otherwise `open`. Filters are disjoint: `open`
  excludes drafts, and `draft` selects only draft PRs.
- **Projection cache:** each provider PR returned by list or detail is upserted
  into `pull_requests` (`029_pull_request_projection`) so the normalized
  workspace snapshot and offline fallback include labels, requested reviewers,
  head/base SHAs, branches, stats, draft/mergeable flags, closure/merge
  metadata and merge author. Gitea `pull_request` webhooks enrich the same row
  with the full payload (labels, requested reviewers, stats, draft/mergeable,
  `closed_at`, `merged_by`), preserving existing values when a generic webhook
  omits a field. When the provider is unavailable or not Gitea, the handler
  serves filtered rows from that cache and reports `source: "cache"`.
- **Secrets and bounds:** labels are resolved through bounded `/labels` pages;
  label filters are case-insensitive names resolved to provider IDs. Labels
  from the provider and comments/review bodies are plain text; clients render
  them escaped.

## Check status mapping

Checks are assembled in `api/internal/workspace/handler_pull_requests.go` from:

1. **Local build jobs** linked to the pull request (`builds.pull_request_id`) or
   matching its head commit (`builds.commit_sha = pr.head_sha`), loaded with
   their `build_jobs` and `build_steps` evidence. When a build has no jobs, the
   run itself is one check.
2. **Provider combined commit statuses** for the head SHA.
3. **Provider branch protection rules** for the target branch. Exact names and
   `*`/`?` glob patterns in `status_check_contexts` mark matching check
   contexts as required. If the rules cannot be read, `required_known` is
   `false` and the UI labels requirement badges as unknown instead of guessing.
4. **Missing required contexts:** every protected context without a matching
   check is synthesized as `status: "missing"` with an explicit failure reason.

Provider status vocabulary is normalized as follows:

| Provider value | SPM check status |
|---|---|
| `success`, `succeeded`, `passed`, `pass` | `success` |
| `failure`, `failed`, `error`, `errored` | `failure` |
| `cancelled`, `canceled`, `cancel` | `cancelled` |
| `timed_out`, `timeout` | `timed_out` |
| `skipped`, `skip` | `skipped` |
| `neutral` | `neutral` |
| `warning`, `warn` | `warning` |
| `pending`, `waiting`, `requested` | `pending` |
| `queued`, `waiting_for_runner` | `queued` |
| `running`, `in_progress`, `inprogress` | `running` |
| completed with an unknown conclusion | `success` |

A local job keeps its resolved status; when it is still queued/pending/running
and the provider reports a terminal status for the same context, the terminal
provider result wins. Failures derive a human reason from the first failing
step (`Step "Run tests" failed`, timed out or cancelled), otherwise from a
non-generic conclusion, the provider description, or the job name. Each check
includes `required`, `required_known`, `duration_ms`, `commit_sha`, `steps`
and its provider metadata. Checks are ordered failing/missing first, then
running, pending, warning, skipped and passing, with required checks first.

### Job log proxy

A failed check links to:

- its **commit** (`commit_sha`) through the Code workspace commit view;
- its **job steps** via the expandable steps list;
- its **provider run** (`provider_url`) as read-only metadata; and
- its **log** through the SPM route
  `GET /projects/{id}/pull-requests/{prId}/checks/{jobId}/logs`.

The log route only accepts a provider job ID belonging to a `build_jobs` row
whose build is associated with the same project/repository/pull request (or
head commit). The provider token stays server-side; responses are
`text/plain; charset=utf-8` with `X-Content-Type-Options: nosniff` and
`Cache-Control: no-store`, and the body is bounded to `1 MiB`
(`MaxWorkflowJobLogBytes`). A missing provider log returns
`404 CHECK_LOG_NOT_FOUND`.

## Conversation timeline

The detail response includes an `opened` event synthesized from the projection
(actor, description, timestamp and head commit) plus provider timeline events,
issue comments, submitted reviews and per-review inline review comments. Gitea
omits inline `code` review comments from the issue timeline endpoint, so the
handler fetches them explicitly from each review with inline comments (bounded
to the first 50 reviews). Events are deduplicated by provider event/comment ID,
review events are enriched with state, body, commit and inline-comment count,
and the merged list is sorted ascending by creation time.

Every event carries `actor` (login) and `actor_name` (display name or login
fallback). Event types are normalized to `opened`, `commented`, `reviewed`,
`review_comment`, `commits_pushed`, `labeled`, `assigned`, `review_requested`,
`renamed`, `retargeted`, `merged`, `closed`, `reopened`, `review_dismissed`,
`branch_deleted`, `pinned` and `unpinned`, with context fields for labels,
title/target-branch changes, linked issues, assignees, paths/lines, diff hunks
and commit SHAs. Comment and review bodies are rendered with normal Vue
interpolation, never raw HTML.

## Files changed, unified/split diff and viewed state

Gitea 1.27's `ChangedFile` schema omits patch content. The handler pages the
provider `/pulls/{index}/files` endpoint and backfills patches from the raw
`/pulls/{index}.diff` response (bounded to `2 MiB`, `MaxPullRequestDiffBytes`).
The diff parser follows rename headers, quoted paths, deletion/new-file markers,
CRLF input and binary sections; when the diff is truncated, `patch_limited` is
`true` and a warning explains that some patches are omitted.

The UI (`WorkspacePullRequests.vue` + `ui/src/lib/diff.ts`) renders each file
with a collapsible patch, unified or side-by-side split layout, additions and
deletions, rename metadata, a binary/no-text fallback and a **Viewed** checkbox.
Collapsed and viewed state are persisted per project and pull request in
`localStorage` (`spm.pr.collapsed:<project>:<pr>` and
`spm.pr.viewed:<project>:<pr>`); diff rendering is dependency-free and performs
no network calls.

The pull request workspace component is lazy-loaded only when the Pull requests
tab is opened, keeping the initial workspace chunk under the offline bundle
budget. `ui/vite.config.ts` disables Vite's legacy modulepreload polyfill
(`modulePreload: false`) because the SPA relies on native ESM imports; the
lazy chunk and its shared dependencies still load same-origin without external
requests.

## Verification

```powershell
# API provider/unit/performance tests and OpenAPI drift
cd api
go test ./internal/gitengine ./internal/workspace ./internal/server -count=1
go test ./... -count=1
go vet ./...
go run ./cmd/openapi -check

# UI types, unit tests, bundle budget and E2E types
cd ..\ui
npm run typecheck
npm run typecheck:e2e
npm test
npm run build
npm run bundle:check
```

- `api/internal/gitengine/pulls_test.go` exercises provider pull request list
  filters, detail/sub-resource normalization, pagination headers, combined
  status latest-per-context merging, branch protection mapping, diff parsing
  and 1 MiB/2 MiB truncation bounds against fixture Gitea responses.
- `api/internal/workspace/handler_pull_requests_test.go` covers status/review
  mapping, required-context globs, required/optional check assembly and failure
  reasons, complete timeline merging and a 5,000-row filter/pagination plus
  1,200-check performance bound.
- `api/tests/integration/code_prs_test.go` (build tag `integration`) runs the
  real handlers against PostgreSQL and a fixture Gitea server for list filters
  and pagination, detail timeline, commits, checks/logs, files/diff backfill,
  validation errors and provider-outage cache fallback. Requires `DATABASE_URL`
  and `NATS_URL`; skipped otherwise and authoritative in CI.
- `ui/src/lib/diff.test.ts` covers unified parsing, split pairing, CRLF/no-
  newline markers and binary detection; `WorkspacePullRequests.test.ts` covers
  list filters/pagination, merge/work-item events, timeline attribution, checks
  steps/logs/commit links, unified/split/collapse/viewed persistence and file
  paging.
- `ui/e2e/linked-sdlc.spec.ts` drives the real Gitea-backed PR list, merged
  state filter, detail timeline, commits, checks/job log, split diff, viewed
  and collapsed files plus accessibility and zero external browser requests.

Live integration and E2E runs require Docker and are authoritative in CI.
