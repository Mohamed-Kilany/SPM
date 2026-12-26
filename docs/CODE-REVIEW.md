# Code review identity, threads and merge policy

`GOV-03` replaces the client-supplied pull-request review string with first-class
reviewer identity, commit-bound approvals, threaded review comments and a
server-side merge box. The implementation lives in
`api/internal/workspace/handler_reviews.go`, with provider synchronization in
`api/internal/workspace/handler_pull_requests.go` and
`api/internal/webhook/gitea.go`. The Code workspace renders the policy result and
review controls in `ui/src/components/workspace/WorkspacePullRequests.vue`.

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

Every foreign key has a leading index. A partial unique index on
`(pull_request_id, provider, provider_id) WHERE provider_id IS NOT NULL` makes
provider review synchronization idempotent. The older unused
`pull_request_reviews` table from migration `012` is preserved untouched; it is
not read or written by this feature.

Canonical review states are `approved`, `changes_requested`, `commented` and
`dismissed`. Review comments are plain text: control characters are stripped,
whitespace is trimmed, the body is required and bounded to 10,000 characters, and
clients render it escaped as text, never as HTML.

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

Reviewer assignment is supported through the optional `requested_reviewers`
array (maximum 20, deduplicated case-insensitively) on pull request create and
update. Updating the list records the `pull_request.reviewers.assigned` audit
event.

## Endpoints

All review and thread mutations require `pr.review`; detail/list reads require
`code.read`.

| Route | Behaviour |
|---|---|
| `POST /api/v1/projects/{id}/pull-requests/{prId}/reviews` | Submit `{state, body?}` where `state` is `approved`, `changes_requested` or `commented`. A body is required for changes-requested and comment reviews. Returns `201` with the review row. |
| `POST /api/v1/projects/{id}/pull-requests/{prId}/reviews/{reviewId}/dismiss` | Dismiss a review with optional `{reason}`. Returns the dismissed review. |
| `POST /api/v1/projects/{id}/pull-requests/{prId}/threads` | Create a thread and its first comment with `{path, line, commit_sha?, body}`. Returns `201` with the thread and comments. |
| `POST /api/v1/projects/{id}/pull-requests/{prId}/threads/{threadId}/comments` | Add a plain-text reply `{body}` to a thread. Returns `201` with the comment. |
| `PATCH /api/v1/projects/{id}/pull-requests/{prId}/threads/{threadId}` | Resolve or reopen a thread with `{resolved: true|false}`. Resolution records the actor and time. |

`GET /api/v1/projects/{id}/pull-requests/{prId}` now returns `reviews`,
`review_threads` and `merge_box` alongside the existing projection, timeline,
labels, warnings and source. Provider detail reads synchronize Gitea reviews
into `pr_reviews`, preserving local SPM reviews and recomputing the status.

Error codes are stable: `SELF_APPROVAL_FORBIDDEN`, `DUPLICATE_REVIEW`,
`HEAD_SHA_REQUIRED`, `REVIEW_ALREADY_DISMISSED`, `MERGE_POLICY_BLOCKED` and
`GIT_MERGE_FAILED`, plus the standard `VALIDATION_ERROR`, `NOT_FOUND` and
`UNAUTHORIZED` envelopes. Blocked merges return `422` with `details` (the reason
list) and the full `merge_box`.

## Merge box and policy evaluation

`projects.settings.merge_policy` accepts:

```json
{
  "merge_policy": {
    "require_linked_work_item": true,
    "require_approved_review": true,
    "required_approvals": 1,
    "allow_self_approval": false,
    "require_passing_checks": true
  }
}
```

`required_approvals` is validated to `0..20` and effective approvals are always
at least one when `require_approved_review` is enabled (`max(1, required)`).
The evaluator (`evaluatePullRequestMergeBox`) is a pure function over the policy,
author identity, head SHA, reviews, linked work item and check evidence; the DB
wrapper (`buildPullRequestMergeBox`) loads those inputs server-side.

The merge box returns `blocked` and a complete `reasons` list so the UI can
explain every blocker at once:

- missing linked work item when required;
- active `changes_requested` reviews (listing reviewers);
- fewer than N distinct valid non-author approvals on the current head, with
  explicit reasons for stale approvals and disallowed self-approvals;
- failing, missing or pending required check contexts from provider branch
  protection and build evidence.

When required contexts are known and non-empty, all matching required checks
must pass (`success`, `skipped` or `neutral` are accepted). When branch
protection or required contexts are unavailable or empty, the legacy fallback
requires a successful CI build for the source branch or merge commit. Both
`POST .../merge` and `PUT` with `status: "merged"` evaluate the merge box before
calling Gitea; a direct API caller cannot bypass the policy. Merges record the
approval count and approval names in the `pull_request.merge` audit event.

## Provider synchronization

- **Detail read:** `GetPullRequest` lists Gitea reviews and upserts each known
  review (`approved`, `request_changes`/`rejected`, `commented`, `dismissed`)
  into `pr_reviews` keyed by `(pull_request_id, 'gitea', provider_id)`. Reviewer
  usernames are resolved to `users.id` when possible. Review comments remain a
  provider timeline projection; first-class threads are SPM-authored.
- **Pull request webhook:** `pull_request` events keep `author_id` and mark
  approvals stale when the head SHA changes. `pull_request_review` events parse
  the review id, state, reviewer, body, commit SHA, timestamps and dismissal
  action, then upsert the same row and refresh the derived status.
- **Offline/cache fallback:** when Gitea is unavailable, `GetPullRequest` serves
  the cached projection plus local reviews, threads and merge box with a warning.
  Provider projections remain read-only; no build or merge result is manually
  writable.

## UI merge box and review controls

The conversation tab renders:

- a merge box showing blocked/ready state, approval count against the required
  count, stale approval count, all server reasons verbatim, and valid approvers;
- a review form (approve, request changes, comment) for members with
  `pr.review` on open pull requests;
- the review history with provider/commit binding, stale badges, dismissal
  reason and dismiss action;
- resolvable threaded file comments with replies and reopen support.

Controls are hidden without `pr.review`, but the server enforces every mutation
independently. The UI chunk remains the lazy `WorkspacePullRequests` chunk; the
bundle budget was raised slightly for the review UI and is tracked in
`docs/BOARD-PERFORMANCE.md`.

## Audit, activity and telemetry

Audit events (append-only `audit_events`): `pull_request.review.submitted`,
`pull_request.review.dismissed`, `pull_request.review.rejected`,
`pull_request.review_thread.created`, `pull_request.review_thread.resolved`,
`pull_request.review_thread.reopened`,
`pull_request.review_comment.created` and
`pull_request.reviewers.assigned`. Activity events use `reviewed`,
`review_dismissed`, `review_thread`, `review_thread_resolved`,
`review_thread_reopened` and `review_comment` and are streamed to the workspace.

Prometheus metrics on the internal `/metrics` listener:

- `spm_pr_reviews_total{state,result}` — counter with bounded `state`
  (`approved`, `changes_requested`, `commented`, `other`) and `result`
  (`submitted`, `dismissed`, `rejected`, `other`).
- `spm_pr_review_latency_seconds{state}` — histogram from pull request creation
  to a submitted review, with bounded state labels.

See `docs/OBSERVABILITY.md` for queries and alert guidance.

## Verification

- Unit tests (`api/internal/workspace/handler_reviews_test.go`) cover canonical
  and provider state mapping, author identity matching, N distinct non-author
  approvals, duplicate reviewer collapse, stale approvals and renewal,
  changes-requested blocking/dismissal, required checks (including missing and
  pending), linked-work-item policy, derived status and reviewer normalization.
- Integration test (`api/tests/integration/code_reviews_test.go`) uses real
  PostgreSQL with a deterministic Gitea HTTP double: provider review sync,
  self-approval rejection, duplicate rejection, client `review_status` override
  ignored, changes-requested blocking, author dismiss denial, authorized
  dismissal, thread create/reply/resolve/reopen, stale approval after push,
  renewal, failing required check blocking, successful merge, and audit rows.
- Webhook unit tests (`api/internal/webhook/workspace_sync_test.go`) cover
  provider review state mapping and dismissal.
- UI tests (`ui/src/components/workspace/WorkspacePullRequests.test.ts`) assert
  every merge-box reason is rendered, review submit/dismiss calls, thread
  create/reply/resolve calls and hidden controls without `pr.review`.
- Route, OpenAPI and authorization tests cover the five new routes and
  `pr.review` capability enforcement.

Rollback companion: `api/internal/migrate/rollback/030_pr_reviews.sql` drops the
new indexes/tables and `pull_requests.author_id`; it is never embedded or
applied automatically.
