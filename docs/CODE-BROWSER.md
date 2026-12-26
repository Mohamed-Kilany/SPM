# Code browser, blame and history

The Code workspace is a read-only projection of the internal Git engine (Gitea).
Every request is authorized against the SPM project and executed with the API's
server-side service token, so the browser never talks to Gitea directly and never
receives a provider credential. There is no write path for files, blame or file
history; mutations remain branch, pull request and repository-sync flows.

## Endpoints

All routes require the `code.read` capability and a Gitea-backed repository
(`provider = "gitea"`). Unsupported providers return `422 GIT_PROVIDER_UNSUPPORTED`;
a missing repository/ref/path returns `404 REPOSITORY_NOT_FOUND`; a provider
failure returns `502 GIT_READ_FAILED`.

| Route | Behaviour |
|---|---|
| `GET /api/v1/projects/{id}/repositories/{repoId}/tree` | Directory listing at `ref`/`path`. Server-side pagination with `offset` and `limit` (default 200, maximum 500), plus case-insensitive `q` filename/path filtering. Returns `{ref,path,entries,total,offset,limit,has_more}`. |
| `GET /api/v1/projects/{id}/repositories/{repoId}/blob` | Reads file metadata and, for viewable text files, content (`path`, `ref`). Adds `too_large`, `binary`, `truncated` and last-commit metadata. |
| `GET /api/v1/projects/{id}/repositories/{repoId}/blame` | Line attribution for a text file up to 1 MB (`path`, `ref`). Returns `{ref,path,sha,lines,partial}`. |
| `GET /api/v1/projects/{id}/repositories/{repoId}/raw` | Streams the provider's raw/LFS-resolved bytes as an attachment (`path`, `ref`) without buffering the whole file. Works for binary and >1 MB files. |
| `GET /api/v1/projects/{id}/repositories/{repoId}/commits` | Provider commit page. Optional `path` restricts the result to file history; cache fallback is skipped for path-filtered requests so stale unrelated commits are never shown. |

`docs/openapi.yaml` is generated from these routes and is kept in sync by the Go
contract tests.

## Large and binary file guards

`GET .../blob` first asks Gitea's extended contents endpoint
(`/contents-ext/{path}?includes=commit_metadata,commit_message`) for metadata
only. The API checks the returned size before requesting any content:

- **Files over 1 MB** (`MaxRepositoryFileBytes = 1 << 20`) return
  `too_large: true` with `content: ""`; the content endpoint is never called.
  The UI renders a guarded panel with path, size, SHA and last-change metadata
  plus a download action instead of attempting to highlight the blob.
- **Binary files** (small files containing a NUL byte or invalid UTF-8) return
  `binary: true` with `content: ""`. The UI shows the metadata table and a
  download action; blame is refused with `422 FILE_UNVIEWABLE`.
- **Guarded viewer controls:** the UI also caps syntax highlighting and rendered
  rows at 2,000 lines and falls back to unhighlighted plain text for lines over
  4,000 characters. Copy and download always operate on the original file bytes.

The raw stream is bounded by the provider response and copied directly to the
client with `Content-Disposition: attachment` and `X-Content-Type-Options:
nosniff`; large files are not loaded into API memory.

## Tree navigation at scale

A 10,000-entry directory is never returned in one page. The API sorts the
provider listing once (`sort.SliceStable`) and slices it to the requested page;
the UI loads 200 entries initially, shows "Showing X of Y", filters with `q`, and
appends subsequent pages with **Load more**. The tree column scrolls
independently so a large directory remains navigable.

## Offline syntax highlighting

Highlighting is implemented in `ui/src/lib/highlight.ts` with no external
dependency, CDN, web font or runtime network call. It recognises common
repository languages by filename/extension (TypeScript/JavaScript, Go, Python,
JSON, YAML, SQL, Shell, CSS, Markdown, HTML/XML/Vue, TOML, Dockerfile and diff)
and emits typed tokens. Vue renders tokens with normal text interpolation, never
`v-html`, so file content cannot become markup. Multi-line block comments,
Python triple-quoted strings and Markdown fences carry state across lines.

## Blame and file history

Blame is derived entirely from provider data; the API image does not need a
local git binary or clone:

1. Fetch bounded file history with `GET /repos/{org}/{repo}/commits?path=...`.
2. For each commit (newest first, capped at 100 commits across up to 4 pages of
   50), fetch `/git/commits/{sha}.diff` (capped at 2 MiB).
3. Extract the section for the current path (following renames) and reverse the
   diff hunks against the working lines, attributing added lines to the commit
   and restoring deleted lines for older commits.
4. Stop once every working line is attributed, or after a bound, marking
   `partial: true`. Any still-unattributed lines fall back to the oldest
   processed commit.

The UI **Blame** toggle displays author, relative commit time and short SHA per
line, with the full author/date/commit message in the line tooltip. The
**History** action opens the Commits view filtered to the file; **Show all
commits** clears the filter.

**Line permalinks** are ordinary workspace URLs such as
`?tab=code&repo=<id>&ref=main&file=deploy/configmap.yaml&line=12&blame=1`.
Clicking a line number copies the link and updates the address bar; reloading a
link reopens the repository, ref, file, line highlight and blame state. `Raw`
toggles plain unhighlighted rendering, and `Copy`/`Download` use the
authenticated SPM API (download fetches an authenticated blob rather than
navigating directly to Gitea).

## Code search

The Code workspace exposes a lazy **Search** tab backed by the provider-local
PostgreSQL index documented in [`CODE-SEARCH.md`](CODE-SEARCH.md). It searches
indexed branches with repository, branch, path-prefix and language filters,
shows path, line, branch and a sanitized plain-text snippet, pages results with
**Load more**, and opens a result at the matched file and line in the Source
viewer. Query matches are rendered as plain interpolated text segments, never
HTML. Users with `code.write` can build or rebuild the selected repository
branch index from the status banner.

## Verification

```powershell
# API unit + fixture tests (mock Gitea)
cd api
go test ./internal/gitengine ./internal/workspace ./internal/server -count=1
go test ./... -count=1
go vet ./...
go run ./cmd/openapi -check

# UI typecheck, highlighting/client unit tests, budget
cd ..\ui
npm run typecheck
npm run typecheck:e2e
npm test
npm run build
npm run bundle:check
```

- `api/internal/gitengine/code_browser_test.go` covers metadata-first large-file
  and binary guards, raw streaming, header-aware path history pagination, diff
  selection (including rename and header-like hunk lines) and reverse-hunk blame
  attribution against fixture provider responses.
- `api/internal/workspace/handler_code_test.go` builds a 10,000-entry fixture
  tree and asserts page/search bounds and navigation timing.
- `api/tests/integration/code_browser_test.go` (build tag `integration`) runs the
  real workspace handlers against PostgreSQL and a fixture Gitea server,
  covering 10,000-entry tree paging/search, blob guards, raw downloads, path
  history, blame and `FILE_UNVIEWABLE` rejection. Requires `DATABASE_URL` and
  `NATS_URL`; skipped otherwise.
- `ui/src/lib/highlight.test.ts` covers language detection, token integrity,
  escaping-safe output, multi-line state and the 2,000-line performance cap;
  `ui/src/api/client.test.ts` covers tree/commits/blame query parameters and
  authenticated raw downloads.
- `ui/e2e/linked-sdlc.spec.ts` drives the real Gitea-backed Code tab through
  tree navigation, file highlighting, copy, raw mode, blame, line permalinks
  (including reload) and file history, then checks branches, commits, tags and
  pull requests plus accessibility and zero external browser requests.

Live integration and E2E runs require Docker and are authoritative in CI.
