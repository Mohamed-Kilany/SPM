# Code review identity, threads, reviewers and merge policy

`GOV-03` replaces the client-supplied pull-request review string with first-class
reviewer identity, commit-bound approvals, threaded review comments and a
server-side merge box. `COD-04` adds project review teams, reviewer assignment
and removal, a per-reviewer queue, suggestion blocks, stale thread anchors and
CODEOWNERS-driven required approvals. `COD-05` adds merge method policy,
pre-merge conflict and branch-freshness checks, delete-branch handling,
idempotent audited merges and post-merge traceability transitions. The
implementation lives in
`api/internal/workspace/handler_reviews.go`,
`api/internal/workspace/handler_review_teams.go` and
`api/internal/workspace/codeowners.go`, with provider synchronization in
`api/internal/workspace/handler_pull_requests.go` and
`api/internal/webhook/gitea.go`. The Code workspace renders the policy result and
review controls in `ui/src/components/workspace/WorkspacePullRequests.vue`; the
merge policy modal is in `ui/src/components/workspace/WorkspaceDelivery.vue`.

## Data model

Migration `030_pr_reviews` is expand-only and adds:

- `pull_requests.author_id` (nullable FK to `users`, `ON DELETE SET NULL`) so
  anti-self-approval compares stable user IDs, not only provider logins.
- `pr_reviews`: `pull_request_id`, optional `reviewer_id`, `reviewer` login,
  `reviewer_name`, `provider` (`spm` or `gitea`), optional `provider_id`,
  `state`, `body`, `commit_sha`, `stale`, dismissal fields, and timestamps.
- `pr_review_threads`: file `path`, `line`, `commit_sha`, resolution state and
  actor/time, and `created_by`.
- `pr_review_comments`: plain-text comment rows attached to a thread (and
  optionally a review), with author identity and timestamps.

Migration `032_review_workflow` stays expand-only and adds:

- `pull_requests.requested_reviewer_teams` (JSONB array, default `[]`).
- `pr_review_comments.suggestion` (plain-text replacement, default `''`).
- `review_teams` (project-scoped name, unique slug per project, description,
  creator) and `review_team_members` (team/user membership with `added_by`).
- `pr_review_assignments`: one row per requested individual (`reviewer`,
  optional `reviewer_id`, `reviewer_name`) or review team (optional `team_id`,
  `team_name`), plus `assigned_by` and creation time. Partial unique indexes on
  `(pull_request_id, lower(reviewer)) WHERE team_name = ''` and
  `(pull_request_id, lower(team_name)) WHERE team_name <> ''` keep assignment
  reconciliation idempotent. Existing `pull_requests.requested_reviewers`
  entries are backfilled idempotently.

Every foreign key has a leading index. A partial unique index on
`(pull_request_id, provider, provider_id) WHERE provider_id IS NOT NULL` makes
provider review synchronization idempotent. The older unused
`pull_request_reviews` table from migration `012` is preserved untouched; it is
not read or written by this feature.

Canonical review states are `approved`, `changes_requested`, `commented` and
`dismissed`. Review comments and suggestions are plain text: control characters
are stripped, whitespace is trimmed, the body is required and bounded to 10,000
characters, and clients render both as text, never as HTML.

## Identity and review rules

1. **Server-resolved reviewer.** `POST .../reviews` resolves the actor from the
   authenticated JWT claims and the `users` row; a client cannot choose the
   reviewer identity or the approved commit. The request `state` and optional
   `body` are the only review inputs, and any client-supplied `commit_sha` is
   ignored.
2. **Commit binding.** The head SHA is resolved server-side from the pull
   request projection, its source branch, or the live Gitea provider. An
   approval requires a head commit (`422 HEAD_SHA_REQUIRED` otherwise).
3. **Anti-self-approval.** When `merge_policy.allow_self_approval` is false (the
   default), a pull request author receives `403 SELF_APPROVAL_FORBIDDEN` when
   attempting to approve or dismiss a review. Identity matches by user ID when
   available and falls back to case-insensitive login/display name comparison
   for legacy or provider rows.
4. **Duplicate approval.** A reviewer who already has an active approval for the
   current head commit receives `409 DUPLICATE_REVIEW`.
5. **Stale approvals.** Any push that changes the head SHA marks existing
   approvals stale. Stale approvals stay auditable but never count toward merge
   or `review_status`. Re-approving after the push creates a new current-head
   row; the reviewer can then approve again.
6. **Request changes and dismissal.** A `changes_requested` review blocks merge
   regardless of approvals until the same reviewer re-reviews or an authorized
   reviewer (`pr.review`, and not the author while self-approval is forbidden)
   dismisses it. Dismissal records `dismissed_by`, `dismissed_at` and
   `dismissal_reason`; an already-dismissed review returns
   `409 REVIEW_ALREADY_DISMISSED`.
7. **Comment-only reviews.** `commented` reviews are recorded and listed but
   never supersede an approval or changes-requested decision.
8. **Derived status.** `pull_requests.review_status` is recomputed from the
   latest decisive review per reviewer, excluding stale and disallowed
   self-approvals. `POST`/`PUT` pull request payloads cannot set it; the server
   ignores client `review_status` and returns `pending`, `approved` or
   `changes_requested` from real review rows only.

## Review teams, assignments and queue

Review teams are project-scoped groups of active project members. Team names
are required and bounded to 100 characters; slugs are lowercase letters,
digits, dots, underscores or hyphens (validated from `slug` or derived from the
name); descriptions are bounded to 500 characters; a team has at most 100
members, and a project has at most 20 teams. Every member must be an active user
with a `project_members` row in the project. Team mutations require
`member.write`; reads require `code.read`.

- Creating, updating and deleting teams is audited (`review_team.created`,
  `review_team.updated`, `review_team.deleted`) and recorded as `review_team`
  activity. Updating a team rewrites matching stored PR team tokens when its
  name or slug changes and keeps assignment labels in sync. Deleting a team
  strips its slug/name from every project pull request and removes its
  assignments inside the same transaction.
- `POST .../pull-requests/{prId}/reviewers` adds one or more individual logins
  and/or local team tokens to the stored `requested_reviewers` and
  `requested_reviewer_teams` arrays, rejecting unknown teams with
  `400 VALIDATION_ERROR`. Reviewer arrays are deduplicated case-insensitively
  and capped at 20 entries; teams are canonicalized to their local slug.
  `DELETE .../reviewers/{login}` and `DELETE .../reviewer-teams/{team}` remove a
  single request and return `404` when absent. Pull request create/update also
  accepts `requested_reviewers` and `requested_reviewer_teams` and reconciles
  assignment rows in the same transaction. Requester mutations require
  `pr.review`, are audited as `pull_request.reviewers.assigned` /
  `pull_request.reviewers.removed`, and emit `pull_request` activity.
- Provider detail/webhook synchronization preserves locally stored reviewer and
  team arrays on conflict and seeds missing assignment rows from them. Provider
  team tokens that do not match a local team are retained verbatim; tokens that
  match are canonicalized to the local team slug. This keeps SPM assignments
  authoritative while Gitea remains the source of truth for the read-only pull
  request projection.
- `GET /review-queue` lists open and draft pull requests in the authenticated
  user's project where the user is assigned directly (by user ID or login) or
  through a review team they belong to. Each item includes the pull request
  projection plus `my_review_state` (`pending` when the user has not reviewed)
  and `my_review_stale` when their latest approval is stale or bound to an older
  head commit. The queue is capped at 200 pull requests and requires
  `code.read`.

## Review threads, anchors, stale markers and suggestions

- A thread anchors to `path`, non-negative `line`, and a `commit_sha`. When the
  client omits `commit_sha`, the server resolves the pull request head SHA.
- Threads are stale when they are unresolved and their anchor commit differs
  from the current head SHA (for example after a rebase or new push). Resolved
  threads are never stale; reopening a stale thread restores the stale marker.
  Each list/single-thread response includes the computed `stale` boolean.
- Thread create and comment replies accept an optional `suggestion` plain-text
  block, sanitized with the same bounds as a comment body, stored on the comment
  and returned to clients.
- Resolve/unresolve (`PATCH .../threads/{threadId}` with `{resolved}`) requires
  `pr.review`, is enforced server-side, records the resolving actor and time,
  and is audited as `pull_request.review_thread.resolved` or
  `pull_request.review_thread.reopened` with the pull request number in the
  activity summary.

## Endpoints

All review, reviewer and thread mutations require `pr.review`; team mutations
require `member.write`; detail/list/team/queue reads require `code.read`.

| Route | Behaviour |
|---|---|
| `POST /api/v1/projects/{id}/pull-requests/{prId}/reviews` | Submit `{state, body?}` where `state` is `approved`, `changes_requested` or `commented`. A body is required for changes-requested and comment reviews. Returns `201` with the review row. |
| `POST /api/v1/projects/{id}/pull-requests/{prId}/reviews/{reviewId}/dismiss` | Dismiss a review with optional `{reason}`. Returns the dismissed review. |
| `POST /api/v1/projects/{id}/pull-requests/{prId}/threads` | Create a thread and its first comment with `{path, line, commit_sha?, body, suggestion?}`. Returns `201` with the thread and comments. |
| `POST /api/v1/projects/{id}/pull-requests/{prId}/threads/{threadId}/comments` | Add a plain-text reply `{body, suggestion?}` to a thread. Returns `201` with the comment. |
| `PATCH /api/v1/projects/{id}/pull-requests/{prId}/threads/{threadId}` | Resolve or reopen a thread with `{resolved: true|false}`. Resolution records the actor and time. |
| `GET /api/v1/projects/{id}/review-teams` | List project review teams with members. Returns `{teams, count}`. |
| `POST /api/v1/projects/{id}/review-teams` | Create a team `{name, slug?, description?, members?}`. Returns `201`; duplicate slug returns `409 TEAM_EXISTS`. |
| `PUT /api/v1/projects/{id}/review-teams/{teamId}` | Update a team and keep assignments/PR tokens consistent. Returns the updated team. |
| `DELETE /api/v1/projects/{id}/review-teams/{teamId}` | Delete a team, stripping it from assignments and pull requests. Returns `204`. |
| `GET /api/v1/projects/{id}/review-queue` | List open/draft pull requests assigned to the authenticated reviewer directly or via a team. Returns `{items, count}`. |
| `POST /api/v1/projects/{id}/pull-requests/{prId}/reviewers` | Add reviewers/teams `{reviewers?, teams?}`. Returns `{pull_request, assignments}`. |
| `DELETE /api/v1/projects/{id}/pull-requests/{prId}/reviewers/{login}` | Remove a requested reviewer. Returns `204` or `404`. |
| `DELETE /api/v1/projects/{id}/pull-requests/{prId}/reviewer-teams/{team}` | Remove a requested review team. Returns `204` or `404`. |

`GET /api/v1/projects/{id}/pull-requests/{prId}` now returns `reviews`,
`review_threads` and `merge_box` alongside the existing projection, timeline,
labels, warnings and source. Provider detail reads synchronize Gitea reviews
into `pr_reviews`, preserving local SPM reviews and recomputing the status.

Error codes are stable: `SELF_APPROVAL_FORBIDDEN`, `DUPLICATE_REVIEW`,
`HEAD_SHA_REQUIRED`, `REVIEW_ALREADY_DISMISSED`, `MERGE_POLICY_BLOCKED`,
`MERGE_CONFLICT`, `TEAM_EXISTS` and `GIT_MERGE_FAILED`, plus the standard
`VALIDATION_ERROR`, `NOT_FOUND` and `UNAUTHORIZED` envelopes. Blocked merges
return `422` with `details` (the reason list) and the full `merge_box`.

## Merge box and policy evaluation

`projects.settings.merge_policy` accepts:

```json
{
  "merge_policy": {
    "require_linked_work_item": true,
    "require_approved_review": true,
    "required_approvals": 1,
    "allow_self_approval": false,
    "require_passing_checks": true,
    "require_codeowners": true,
    "allowed_merge_methods": ["merge", "squash", "rebase"],
    "default_merge_method": "merge",
    "require_branch_up_to_date": false,
    "delete_branch_on_merge": false
  }
}
```

`required_approvals` is validated to `0..20` and effective approvals are always
at least one when `require_approved_review` is enabled (`max(1, required)`).
`require_codeowners` is opt-in (default false) and the delivery merge policy
modal exposes it alongside required approvals and self-approval policy.

Merge method and freshness fields are validated in `UpdateSettings` and
normalized when stored settings are decoded:

- `allowed_merge_methods` accepts a non-empty deduplicated subset of `merge`,
  `squash` and `rebase` (canonical order `merge`, `squash`, `rebase`). Omitted
  or `null` means all three supported methods; an explicit empty list or an
  unsupported token is rejected with `400 VALIDATION_ERROR`.
- `default_merge_method` defaults to `merge` and must be one of the allowed
  methods. When omitted, it is `merge` if allowed, otherwise the first allowed
  method. `POST .../merge` and `PUT` with `status: "merged"` accept
  `strategy`, `commit_message`, `merge_commit_sha` and optional `delete_branch`.
  An omitted `strategy` uses the project default; an unsupported or disallowed
  method returns `422 MERGE_POLICY_BLOCKED` with the full merge box before any
  provider call.
- `require_branch_up_to_date` defaults to false. When true the API compares the
  source head against the target branch through Gitea's compare endpoint; a
  behind branch is blocked with the commit count, and an unavailable comparison
  fails closed with an explicit reason.
- `delete_branch_on_merge` defaults to false. A merge request's optional
  `delete_branch` overrides the project value for that merge. The local source
  branch row records `deleted` when deletion applies, otherwise `merged`.
- A legacy zero-value policy and stored documents without the new keys remain
  well-formed; `decodeSettings` fills defaults and canonicalizes malformed
  stored method lists tolerantly.

The evaluator (`evaluatePullRequestMergeBox`) is a pure function over the
policy, author identity, head SHA, reviews, linked work item, CODEOWNERS
evaluation, check evidence, conflict state and branch freshness; the DB wrapper
(`buildPullRequestMergeBox`) loads those inputs server-side.

The merge box returns `blocked` and a complete `reasons` list so the UI can
explain every blocker at once:

- missing linked work item when required;
- active `changes_requested` reviews (listing reviewers);
- fewer than N distinct valid non-author approvals on the current head, with
  explicit reasons for stale approvals and disallowed self-approvals;
- unsatisfied CODEOWNERS requirements, or a fail-closed reason when the
  CODEOWNERS file or changed-file list cannot be loaded while the policy
  requires it;
- failing, missing or pending required check contexts from provider branch
  protection and build evidence;
- merge conflicts with the target branch when the provider reports the pull
  request is not mergeable, or a fail-closed reason when conflict verification
  with the provider fails;
- a behind source branch (with commit count) or unverified freshness when
  `require_branch_up_to_date` is enabled.

The merge box also returns `require_codeowners`, `codeowners_loaded`,
`codeowners_source` and `codeowners_requirements` (`pattern`, `paths`, `owners`,
`approved_by`, `satisfied`) so the UI can render the matching rules. It
publishes the policy and provider state needed by merge clients:
`allowed_merge_methods`, `default_merge_method`, `require_branch_up_to_date`,
`delete_branch_on_merge`, `target_branch`, `mergeable_known`, `mergeable`,
`has_conflicts`, `branch_up_to_date_known`, `branch_up_to_date` and
`branch_behind_by`. Provider checks are only required for open/draft pull
requests; historical merged/closed detail is not marked conflicted.

When required contexts are known and non-empty, all matching required checks
must pass (`success`, `skipped` or `neutral` are accepted). When branch
protection or required contexts are unavailable or empty, the legacy fallback
requires a successful CI build for the source branch or merge commit.

## Merge execution, idempotency and post-merge links

Both `POST .../merge` and `PUT` with `status: "merged"` evaluate the merge box
and resolve the strategy before calling Gitea; a direct API caller cannot
bypass the policy. The merge path:

- Locks the pull request row (`SELECT ... FOR UPDATE`) inside one transaction so
  concurrent or repeated merge requests serialize and cannot double-merge.
- Sends the resolved lowercase Gitea merge payload (`do`, optional
  `merge_title_field`/`merge_message_field`, `head_commit_id` and
  `delete_branch_after_merge`). Provider conflict responses return
  `422 MERGE_CONFLICT` with `merge_box.has_conflicts = true`; other provider
  rejections return `422 GIT_MERGE_FAILED`; a provider `already merged` response
  is treated as an idempotent completion rather than a failure.
- Resolves the target branch head from Gitea as the authoritative
  `merge_commit_sha`, then atomically marks the pull request `merged` with
  `merged_at`, marks the source branch `deleted`/`merged`, and moves a linked
  bug to `fixed` or another non-terminal work item to `in_review` (terminal
  states stay untouched).
- Appends exactly one `pull_request.merge` audit event and one `merged`
  activity event. Audit `after` state includes number, merge commit SHA,
  strategy, delete-branch choice, approval count and approver names; activity
  metadata includes SHA, strategy and delete-branch choice.
- Returns `200` with `id`, `status`, `number`, `merge_commit_sha`, `strategy`,
  `delete_branch`, `already_merged: false` and the evaluated `merge_box`.
  Repeated requests for an already-merged pull request return the stable merged
  projection with `already_merged: true`, no provider call, no second audit or
  activity event and no double merge.

Traceability links pull requests to a feature through a direct work-item link
or through the source branch's work item; builds link through the merged commit
SHA, an explicit `builds.pull_request_id` or a linked work item; deployments
link through those builds or a release. This keeps work item, branch, build and
deployment evidence connected after merge.

## CODEOWNERS evaluation

When `merge_policy.require_codeowners` is true, the API reads `CODEOWNERS` from
the target branch in documented GitHub precedence order: `.github/CODEOWNERS`,
`CODEOWNERS`, then `docs/CODEOWNERS`. Comments, blank lines and ownerless rules
are skipped; only `@user` and `@org/team` tokens are treated as owners. Glob
rules support bare patterns anywhere in the tree, anchored paths, `*`, `**`,
`?` and directory patterns, with the last matching pattern winning for each
path.

Changed files are listed in bounded pages (10 pages of 100 files). A CODEOWNERS
rule matches when any current-head, valid approval comes from the named `@user`
or from a member of a matching local review team. Local teams match by slug or
name, and org-qualified tokens such as `@org/platform-reviewers` also match the
last path segment against a local team slug/name. A requirement is satisfied by
at least one matching approval; the matching approver names are returned in
`approved_by`. If the policy is enabled and CODEOWNERS cannot be loaded, the
file is binary/too large, or changed files exceed the evaluation bound, merge is
blocked with an explicit fail-closed reason. Provider detail fallback and
missing provider configuration also block rather than silently allowing merge.

## Provider synchronization

- **Detail read:** `GetPullRequest` lists Gitea reviews and upserts each known
  review (`approved`, `request_changes`/`rejected`, `commented`, `dismissed`)
  into `pr_reviews` keyed by `(pull_request_id, 'gitea', provider_id)`. Reviewer
  usernames are resolved to `users.id` when possible. Review comments remain a
  provider timeline projection; first-class threads are SPM-authored. Stored
  reviewer/team arrays are kept, and missing assignment rows are seeded from
  them.
- **Pull request webhook:** `pull_request` events keep `author_id`, parse both
  `requested_reviewers_teams` and `requested_reviewer_teams` payload spellings,
  preserve stored reviewer/team arrays on conflict, seed assignments and mark
  approvals stale when the head SHA changes. `pull_request_review` events parse
  the review id, state, reviewer, body, commit SHA, timestamps and dismissal
  action, then upsert the same row and refresh the derived status.
- **Offline/cache fallback:** when Gitea is unavailable, `GetPullRequest` serves
  the cached projection plus local reviews, threads and merge box with a warning.
  Provider projections remain read-only; no build or merge result is manually
  writable.

## UI merge box and review controls

The pull-request view renders:

- **List view:** a "My review queue" panel (refreshable, showing review state
  and stale badges; clicking an item opens its detail), a "Teams" modal to list,
  create and remove review teams, and reviewer/team summaries on each row.
- **Conversation tab:** reviewer chips with remove actions plus a reviewer
  login input and team selector for open pull requests; a merge box showing
  blocked/ready state, approval count against the required count, stale approval
  count, all server reasons verbatim, valid approvers, and a CODEOWNERS panel
  with matching patterns, owners, paths, satisfaction state and approvers; a
  review form (approve, request changes, comment) for members with `pr.review` on
  open pull requests; the review history with provider/commit binding, stale
  badges, dismissal reason and dismiss action; resolvable threaded file comments
  with commit anchors, stale badges, replies, optional suggestion blocks and
  reopen support.

Controls are hidden without `pr.review`, but the server enforces every mutation
independently. The merge box also displays allowed merge methods and default,
target branch, conflict status, branch freshness/behind count and delete-branch
policy. The detail merge action is disabled with the blocking reason until the
merge box is clear. Both merge modals load the live merge box, hide unsupported
methods, expose only allowed methods plus optional commit message and
delete-branch controls, and keep the confirm action disabled with an explicit
reason while the policy is blocked, loading or unavailable. The delivery
"Merge policy" modal exposes required approvals, self-approval and CODEOWNERS
gates plus allowed methods/default, require-up-to-date and delete-branch-on-merge
settings. The UI chunk remains the lazy `WorkspacePullRequests` chunk; the
bundle budget is tracked in `docs/BOARD-PERFORMANCE.md`.

## Audit, activity and telemetry

Audit events (append-only `audit_events`): `pull_request.review.submitted`,
`pull_request.review.dismissed`, `pull_request.review.rejected`,
`pull_request.review_thread.created`, `pull_request.review_thread.resolved`,
`pull_request.review_thread.reopened`,
`pull_request.review_comment.created`, `pull_request.reviewers.assigned`,
`pull_request.reviewers.removed`, `review_team.created`,
`review_team.updated` and `review_team.deleted`. Activity events use `reviewed`,
`review_dismissed`, `review_thread`, `review_thread_resolved`,
`review_thread_reopened`, `review_comment`, `reviewers_assigned`,
`reviewers_removed` and `review_team` and are streamed to the workspace.

Prometheus metrics on the internal `/metrics` listener:

- `spm_pr_reviews_total{state,result}` — counter with bounded `state`
  (`approved`, `changes_requested`, `commented`, `other`) and `result`
  (`submitted`, `dismissed`, `rejected`, `other`).
- `spm_pr_review_latency_seconds{state}` — histogram from pull request creation
  to a submitted review, with bounded state labels.
- `spm_pr_merges_total{method,result}` — counter with bounded `method`
  (`merge`, `squash`, `rebase`, `other`) and `result` (`merged`, `blocked`,
  `conflict`, `failed`, `already_merged`, `other`).
- `spm_pr_merge_duration_seconds{method}` — histogram of merge request latency
  by bounded method label.

Reviewer assignment, review-team CRUD, the review queue and CODEOWNERS gate
reasons are exposed through audit/activity events and merge-box responses
without adding new metric labels. See `docs/OBSERVABILITY.md` for queries and
alert guidance.

## Verification

- Unit tests (`api/internal/workspace/handler_reviews_test.go` and
  `codeowners_test.go`) cover canonical and provider state mapping, author
  identity matching, N distinct non-author approvals, duplicate reviewer
  collapse, stale approvals and renewal, changes-requested blocking/dismissal,
  required checks (including missing and pending), linked-work-item policy,
  derived status, reviewer normalization, CODEOWNERS parsing/globs/team
  matching, fail-closed merge-box requirements, stale thread anchors and
  suggestion normalization.
- Merge policy unit tests (`api/internal/workspace/merge_policy_test.go`,
  `api/internal/gitengine/client_test.go` and `api/internal/metrics/metrics_test.go`)
  cover the method/default matrix, settings normalization, conflict and
  freshness reasons, strategy resolution, provider payloads/lowercase keys,
  merge error classification, compare refs and bounded merge metrics.
- Merge integration test (`api/tests/integration/merge_policy_test.go`) uses
  real PostgreSQL with a deterministic Gitea HTTP double: settings validation,
  canonical policy storage, merge box fields, pre-merge conflict blocking,
  provider conflict race, disallowed strategy, behind branch blocking, default
  squash strategy, delete-branch override, branch/work-item/audit/activity
  transitions and idempotent repeated POST/PUT merges with a single provider
  call and single audit row.
- Integration test (`api/tests/integration/code_reviews_test.go`) uses real
  PostgreSQL with a deterministic Gitea HTTP double: provider review sync,
  self-approval rejection, duplicate rejection, client `review_status` override
  ignored, changes-requested blocking, author dismiss denial, authorized
  dismissal, thread create/reply/suggestions/resolve/reopen, stale thread
  markers across a pushed head, stale approval after push, CODEOWNERS
  requirement blocking and satisfaction, renewal, provider preservation of
  reviewer/team assignments, review-team create/update/delete, reviewer
  assignment/removal and queue visibility, failing required check blocking,
  successful merge, and audit rows for every review/reviewer/team action.
- Webhook unit tests (`api/internal/webhook/workspace_sync_test.go`) cover
  provider review state mapping and dismissal plus reviewer-team payload
  parsing.
- UI tests (`ui/src/components/workspace/WorkspacePullRequests.test.ts` and
  `ui/src/api/client.test.ts`) assert every merge-box reason is rendered,
  review submit/dismiss calls, thread create/reply/suggestion/resolve calls,
  stale anchor and suggestion rendering, CODEOWNERS requirements, the review
  queue, team management, reviewer assignment/removal and hidden controls
  without `pr.review`.
- Route, OpenAPI and authorization tests cover the thirteen review workflow
  routes and their capability enforcement.

Rollback companions: `api/internal/migrate/rollback/030_pr_reviews.sql` and
`api/internal/migrate/rollback/032_review_workflow.sql` drop the new
indexes/tables/columns; they are never embedded or applied automatically.
