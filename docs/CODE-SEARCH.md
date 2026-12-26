# Code search index and runbook

COD-07 adds permission-aware, provider-local code search to the Code workspace.
Search is a read-only projection of the internal Git engine (Gitea): the API
fetches bounded snapshots with its server-side service token, stores plain-text
files in PostgreSQL and serves substring queries with `pg_trgm` GIN indexes.
There is no external search SaaS, network call or provider credential in the
browser.

## 1. Contract and authorization

| Route | Capability | Behaviour |
|---|---|---|
| `GET /api/v1/projects/{id}/code-search` | `code.read` | Search every indexed `ready` branch in the authorized project. Supports `q`, `repository_id`, `branch`, `path`, `language`, `page`, `limit`. Rate-limited to 120 requests/minute. |
| `GET /api/v1/projects/{id}/repositories/{repoId}/code-search` | `code.read` | Search one repository branch (defaults to the repository default branch). With `q` omitted it returns index status only. Rate-limited to 120 requests/minute. |
| `POST /api/v1/projects/{id}/repositories/{repoId}/code-search/index` | `code.write` | Rebuild one branch's local index immediately (`{"branch":"..."}` optional). Records the audited `code_search.index` event and activity on success. |

Every query is scoped by the authorized `project_id` from the route. Handler
middleware enforces the project capability before any handler runs; the SQL
transaction filters `i.project_id = $1` and, for repository searches, validates
that the repository belongs to that project. Unknown or cross-project
repository IDs return `404 NOT_FOUND` without revealing repository contents.
Multi-tenant isolation, role behavior (`tester` can read but not index, a
developer can index, non-members receive `403`), filters, pagination and
lifecycle evidence live in
[`api/tests/integration/code_search_test.go`](../api/tests/integration/code_search_test.go).

Search query bounds:

| Parameter | Bound |
|---|---|
| `q` | Required for project search; 2–200 Unicode runes after trimming; control/bidi characters rejected. |
| `branch` | At most 255 characters; exact branch filter. Omit on project search to search every indexed branch. |
| `path` | Path prefix, at most 512 characters; leading `/` removed; `..` and control characters rejected; matched case-insensitively as `ILIKE prefix%`. |
| `language` | Lowercase slug, at most 64 characters (see `DetectLanguage` in `api/internal/codesearch/text.go`); exact match. |
| `page`, `limit` | `page >= 1`; `limit` default 25, maximum 100; maximum search window is 1,000 results (`(page-1)*limit < 1000`), otherwise `400 VALIDATION_ERROR`. |

Each request runs inside a read-only transaction with
`SET LOCAL statement_timeout = '1500ms'` and a 2-second service context. A
timeout maps to `504 CODE_SEARCH_TIMEOUT` and increments the timeout metric.
Wildcards in the query are escaped (`%`, `_`, `\`) before `ILIKE`, so user input
cannot turn into a full-index match.

## 2. Index model and crawl bounds

Migration [`031_code_search.sql`](../api/internal/migrate/sql/031_code_search.sql)
is expand-only and adds:

- `code_search_indexes`: one snapshot per `(repository_id, branch)` with the
  indexed `commit_sha`, status (`ready`, `empty` or `error`), counters
  (`file_count`, `line_count`, `byte_count`, `skipped_count`, `truncated`),
  `indexed_at`, `last_attempt_at` and `last_error`.
- `code_search_documents`: plain-text `path`, `language`, size/line counts and
  `content` for each snapshot, keyed by `index_id`.
- Trigram GIN indexes on `code_search_documents.path` and `content` backed by
  the `pg_trgm` extension.

A scheduled or manual run resolves the branch head through the read-only
Gitea projection, walks the recursive tree in bounded pages and downloads each
blob bounded by the context and size checks. The local limits in
`api/internal/codesearch/types.go` are:

| Limit | Value |
|---|---|
| Files per snapshot | 2,000 |
| Tree pages / entries per page | 20 / 500 |
| Total indexed text | 8 MiB |
| Per-file text | 1 MiB |
| Crawl/commit wall-clock | 30 seconds |
| Snippet | 240 runes, single line |

Directories, submodules, symlinks, binary files (invalid UTF-8 or NUL bytes),
oversized files and unsafe paths are skipped. Hitting a file, page, byte or
time bound marks the snapshot `truncated: true` instead of growing without
limit. Line endings are normalized to `\n` and a UTF-8 BOM is stripped so line
numbers match the Code browser.

A successful crawl swaps documents atomically in one transaction: upsert the
index row, delete the previous branch documents and `COPY` the new snapshot.
The previous snapshot is preserved when a crawl or transaction fails.

### Status and staleness

`GET .../code-search` without `q` returns the index status for the selected
repository branch:

- `not_indexed`: no row exists; build the index.
- `ready`: searchable snapshot with documents.
- `empty`: snapshot exists but contained no searchable text files.
- `error`: the first build (or a build over an error row) failed; `last_error`
  records a bounded, single-line reason.

A failed rebuild over an existing `ready`/`empty` row leaves the status and
documents intact, updates `last_error` and marks `stale: true`; search keeps
serving the last good snapshot. `stale` is also true when the indexed
`commit_sha` differs from the repository's synchronized
`default_branch_sha` on the default branch, so a provider push shows up as a
stale index until the next scheduled or manual pass. Search only reads rows
whose status is `ready`.

## 3. Background refresh and manual rebuild

`codesearch.Service.Start` runs one pass immediately at API startup and then
every `SPM_CODE_SEARCH_INDEX_SECONDS` (default `900` = 15 minutes; valid range
60–86,400 seconds; invalid or out-of-range values fall back to the default).
Each pass selects up to 100 Gitea repositories in creation order and indexes
each repository's default branch. A scheduled pass skips a branch whose head
still matches a `ready`/`empty` snapshot; a manual rebuild always forces the
crawl.

Operators can trigger a rebuild from the Code → Search tab (**Build index** /
**Rebuild index**, available with `code.write`) or directly:

```bash
curl -sS -X POST \
  -H "Authorization: Bearer $SPM_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"branch":"main"}' \
  "http://localhost:8080/api/v1/projects/$PROJECT_ID/repositories/$REPO_ID/code-search/index"
```

The response is the resulting `CodeSearchIndexStatus`. Only Gitea-backed
repositories can be indexed; other providers return
`422 GIT_PROVIDER_UNSUPPORTED`.

### Operator checks

```sql
SELECT r.name, i.branch, i.status, i.commit_sha, i.file_count, i.line_count,
       i.skipped_count, i.truncated, i.last_attempt_at, i.last_error
FROM code_search_indexes i
JOIN git_repositories r ON r.id = i.repository_id
WHERE i.project_id = '<project-uuid>'
ORDER BY r.name, i.branch;
```

Search results always carry repository name, branch, path, line, language,
commit SHA, match kind (`path`, `content` or `both`) and a sanitized plain-text
snippet. Snippets remove control and bidi characters, collapse whitespace and
bound length around the match. The UI renders path, snippet and query highlight
segments through text interpolation only (never `v-html`), so repository content
cannot become markup.

### Troubleshooting

| Symptom | Check / action |
|---|---|
| Search returns no matches | Inspect the status banner or SQL above; build the index for that branch. `path`, `branch` and `language` filters compose and may be too narrow. |
| Status is `error` | Read `last_error`; check the API can reach Gitea with its service token and that the branch exists. Fix the provider and retry **Build index**. |
| Status is `stale` | A newer provider head or a failed rebuild is recorded. Rebuild the branch, or wait for the scheduled pass. |
| `504 CODE_SEARCH_TIMEOUT` | The query exceeded 1.5–2 seconds. Narrow the query/filters; check `spm_code_search_query_duration_seconds` and database load. |
| `503 CODE_SEARCH_UNAVAILABLE` | The API was started without the code-search service; inspect `cmd/api` wiring and startup logs. |
| Need to reset one branch | After confirming the audit trail, an operator can delete that row (`DELETE FROM code_search_indexes WHERE repository_id = '<repo-uuid>' AND branch = 'main';`); documents cascade and the next manual or scheduled pass rebuilds it. |

## 4. Telemetry

Metrics are exposed on the internal metrics listener (see
[`OBSERVABILITY.md`](OBSERVABILITY.md)) with bounded labels only:

| Metric | Type | Labels | Meaning |
|---|---|---|---|
| `spm_code_search_queries_total` | counter | `result` (`ok`, `empty`, `validation`, `timeout`, `forbidden`, `not_found`, `error`) | Search requests by outcome |
| `spm_code_search_query_duration_seconds` | histogram | `result` | Search latency including snippet extraction |
| `spm_code_search_index_runs_total` | counter | `trigger` (`manual`, `scheduled`), `result` (`success`, `skipped`, `error`) | Index runs by trigger and outcome |
| `spm_code_search_index_duration_seconds` | histogram | `trigger` | Index run latency |

```promql
# Search p95 latency (target < 500 ms on the reference index)
histogram_quantile(0.95,
  sum by (le) (rate(spm_code_search_query_duration_seconds[5m])))

# Timeouts or index failures in the last 15 minutes
sum(rate(spm_code_search_queries_total{result="timeout"}[5m])) > 0
sum(rate(spm_code_search_index_runs_total{result="error"}[15m])) > 0
```

## 5. Verification

```powershell
# API unit/fixture tests (no database required)
cd api
go test ./internal/codesearch ./internal/gitengine ./internal/workspace ./internal/metrics -count=1
go run ./cmd/openapi -check
go run ./cmd/migrate-lint

# Integration (requires DATABASE_URL and NATS_URL; CI is authoritative)
go test -tags integration ./tests/integration -run 'TestCodeSearch' -count=1
```

- `api/internal/codesearch/text_test.go` covers query normalization/bounds,
  language detection, binary/text normalization, LIKE escaping and error
  truncation; `api/internal/gitengine/code_search_test.go` covers recursive
  tree paging and bounded blob decoding; `api/internal/workspace/handler_code_search_test.go`
  covers handler validation and timeout/not-found mapping;
  `api/internal/metrics/metrics_test.go` covers bounded metric labels.
- `api/tests/integration/code_search_test.go` (build tag `integration`) runs
  the real workspace handlers and `codesearch.Service` against PostgreSQL, a
  fixture Gitea provider and NATS. It covers role and project permission
  boundaries, cross-project denial without content leakage, filters,
  pagination/validation bounds, failed-rebuild preservation, audit events and
  timeout handling. `TestCodeSearch_ReferenceIndexP95Under500ms` indexes a
  1,000-file, 20-line-per-file Go repository (20,000 lines), warms the path and
  asserts the p95 over 25 bounded queries is below 500 ms, logging p50, p95 and
  max for the CI run.
- UI coverage: `ui/src/components/workspace/WorkspaceCodeSearch.test.ts`
  covers status/build, validation/filters, safe snippet highlighting, pagination
  and error display; `WorkspaceCode.test.ts` covers lazy Search tab loading and
  opening a result at the matched file line; `ui/src/api/client.test.ts` covers
  query parameters and index requests.
- `ui/e2e/linked-sdlc.spec.ts` builds the index for the real E2E Gitea
  repository, searches with path and language filters, checks the result
  metadata, runs axe on the Search tab and opens the matched file line.

Local integration/E2E skips are not evidence; live runs require the Docker
test stack and are reported by CI.
