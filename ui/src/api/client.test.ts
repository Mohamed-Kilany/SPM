import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { api, ApiError } from './client'
import {
  REFRESH_TOKEN_KEY,
  SESSION_ID_KEY,
  TOKEN_KEY,
  USER_KEY,
} from '../lib/storage'

const user = {
  id: 'user-1',
  username: 'admin',
  email: 'admin@example.com',
  display_name: 'Admin',
  avatar_url: '',
  role: 'admin',
  project_ids: [],
}

function jsonResponse(status: number, body: unknown): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { 'content-type': 'application/json' },
  })
}

function unauthorized(code: string): Response {
  return jsonResponse(401, { error: { code, message: 'Unauthorized' } })
}

function loginPayload(token: string, refreshToken: string): unknown {
  return {
    token,
    refresh_token: refreshToken,
    session_id: 'session-1',
    expires_in: 900,
    user,
  }
}

describe('API client session refresh', () => {
  beforeEach(() => {
    localStorage.clear()
    localStorage.setItem(TOKEN_KEY, 'expired-token')
    localStorage.setItem(REFRESH_TOKEN_KEY, 'refresh-1')
    localStorage.setItem(SESSION_ID_KEY, 'session-1')
    localStorage.setItem(USER_KEY, JSON.stringify(user))
  })

  afterEach(() => {
    vi.unstubAllGlobals()
  })

  it('rotates the refresh token once for concurrent 401s and retries', async () => {
    let refreshCalls = 0
    const refreshed = vi.fn()
    window.addEventListener('spm:token-refreshed', refreshed)

    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const url = String(input)
        const authorization = new Headers(init?.headers).get('Authorization')
        if (url.endsWith('/api/v1/auth/refresh')) {
          refreshCalls += 1
          expect(await new Response(init?.body as string).json()).toEqual({
            refresh_token: 'refresh-1',
          })
          return jsonResponse(200, loginPayload('fresh-token', 'refresh-2'))
        }
        if (url.endsWith('/api/v1/auth/me')) {
          return authorization === 'Bearer fresh-token'
            ? jsonResponse(200, user)
            : unauthorized('SESSION_EXPIRED')
        }
        throw new Error(`unexpected request: ${url}`)
      }),
    )

    const [first, second] = await Promise.all([api.me(), api.me()])

    expect(first.id).toBe('user-1')
    expect(second.id).toBe('user-1')
    expect(refreshCalls).toBe(1)
    expect(refreshed).toHaveBeenCalledTimes(1)
    expect(localStorage.getItem(TOKEN_KEY)).toBe('fresh-token')
    expect(localStorage.getItem(REFRESH_TOKEN_KEY)).toBe('refresh-2')
    expect(localStorage.getItem(SESSION_ID_KEY)).toBe('session-1')

    window.removeEventListener('spm:token-refreshed', refreshed)
  })

  it('clears the session and emits unauthorized when refresh is rejected', async () => {
    const unauthorizedEvent = vi.fn()
    window.addEventListener('spm:unauthorized', unauthorizedEvent)

    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL) => {
        const url = String(input)
        if (url.endsWith('/api/v1/auth/refresh')) return unauthorized('INVALID_REFRESH_TOKEN')
        return unauthorized('SESSION_EXPIRED')
      }),
    )

    await expect(api.me()).rejects.toBeInstanceOf(ApiError)

    expect(localStorage.getItem(TOKEN_KEY)).toBeNull()
    expect(localStorage.getItem(REFRESH_TOKEN_KEY)).toBeNull()
    expect(localStorage.getItem(SESSION_ID_KEY)).toBeNull()
    expect(localStorage.getItem(USER_KEY)).toBeNull()
    expect(unauthorizedEvent).toHaveBeenCalledTimes(1)

    window.removeEventListener('spm:unauthorized', unauthorizedEvent)
  })

  it('keeps the session when the refresh request fails transiently', async () => {
    const unauthorizedEvent = vi.fn()
    window.addEventListener('spm:unauthorized', unauthorizedEvent)

    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL) => {
        const url = String(input)
        if (url.endsWith('/api/v1/auth/refresh')) {
          return jsonResponse(503, { error: { code: 'UNAVAILABLE', message: 'Try later' } })
        }
        return unauthorized('SESSION_EXPIRED')
      }),
    )

    const failure = await api.me().catch((error: unknown) => error)
    expect(failure).toBeInstanceOf(ApiError)
    expect((failure as ApiError).status).toBe(503)

    expect(localStorage.getItem(REFRESH_TOKEN_KEY)).toBe('refresh-1')
    expect(unauthorizedEvent).not.toHaveBeenCalled()

    window.removeEventListener('spm:unauthorized', unauthorizedEvent)
  })
})

describe('API client code browser requests', () => {
  beforeEach(() => {
    localStorage.clear()
    localStorage.setItem(TOKEN_KEY, 'code-token')
  })

  afterEach(() => {
    vi.unstubAllGlobals()
  })

  it('sends tree pagination/search, blame and path-history parameters', async () => {
    const urls: string[] = []
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL) => {
        const url = String(input)
        urls.push(url)
        if (url.includes('/tree?')) {
          return jsonResponse(200, {
            ref: 'main',
            path: 'generated',
            entries: [],
            total: 10000,
            offset: 200,
            limit: 500,
            has_more: true,
          })
        }
        if (url.includes('/blame?')) {
          return jsonResponse(200, {
            ref: 'main',
            path: 'src/app.ts',
            sha: 'sha',
            lines: [
              {
                line: 1,
                sha: 'abc',
                message: 'initial',
                author_name: 'Ada',
                author_email: 'ada@example.com',
                committed_at: '2026-12-25T10:00:00Z',
              },
            ],
            partial: false,
          })
        }
        return jsonResponse(200, {
          ref: 'main',
          path: 'src/app.ts',
          commits: [],
          page: 1,
          limit: 50,
          has_more: false,
          source: 'provider',
        })
      }),
    )

    const tree = await api.getRepositoryTree('project-1', 'repo-1', 'main', 'generated', {
      offset: 200,
      limit: 500,
      q: 'needle',
    })
    expect(tree.total).toBe(10000)
    expect(urls[0]).toContain('offset=200')
    expect(urls[0]).toContain('limit=500')
    expect(urls[0]).toContain('q=needle')

    const blame = await api.getRepositoryBlame('project-1', 'repo-1', 'main', 'src/app.ts')
    expect(blame.lines[0]?.author_name).toBe('Ada')
    expect(urls[1]).toContain('path=src%2Fapp.ts')
    expect(urls[1]).toContain('ref=main')

    await api.getRepositoryCommits('project-1', 'repo-1', 'main', 1, 50, 'src/app.ts')
    expect(urls[2]).toContain('path=src%2Fapp.ts')
  })

  it('downloads raw repository files with auth and parses the attachment filename', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        expect(String(input)).toContain('/repositories/repo-1/raw?')
        expect(new Headers(init?.headers).get('Authorization')).toBe('Bearer code-token')
        return new Response(new Uint8Array([0x89, 0x50, 0x4e, 0x47]), {
          status: 200,
          headers: {
            'content-type': 'application/octet-stream',
            'content-disposition': 'attachment; filename="logo.png"',
          },
        })
      }),
    )

    const raw = await api.downloadRepositoryRaw('project-1', 'repo-1', 'main', 'assets/logo.png')
    expect(raw.filename).toBe('logo.png')
    expect(raw.contentType).toBe('application/octet-stream')
    expect(raw.blob.size).toBe(4)
  })

  it('sends code search filters and indexes a branch', async () => {
    const urls: string[] = []
    const bodies: unknown[] = []
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const url = String(input)
        urls.push(url)
        expect(new Headers(init?.headers).get('Authorization')).toBe('Bearer code-token')
        const status = {
          repository_id: 'repo-1',
          branch: 'main',
          commit_sha: 'abc123',
          status: 'ready',
          file_count: 2,
          line_count: 20,
          byte_count: 512,
          skipped_count: 0,
          truncated: false,
          stale: false,
          last_error: '',
        }
        if (url.endsWith('/code-search/index')) {
          bodies.push(JSON.parse(String(init?.body ?? '{}')))
          return jsonResponse(200, status)
        }
        if (url.includes('/repositories/repo-1/code-search')) {
          return jsonResponse(200, {
            query: '',
            results: [],
            page: 1,
            limit: 25,
            has_more: false,
            repository_id: 'repo-1',
            status,
          })
        }
        if (url.includes('/projects/project-1/code-search?')) {
          return jsonResponse(200, {
            query: 'needle',
            results: [],
            page: 2,
            limit: 10,
            has_more: false,
          })
        }
        throw new Error(`unexpected request: ${url}`)
      }),
    )

    const status = await api.getRepositoryCodeSearch('project-1', 'repo-1')
    expect(urls[0]).toContain('/api/v1/projects/project-1/repositories/repo-1/code-search')
    expect(urls[0]).not.toContain('?')
    expect(status.status?.status).toBe('ready')

    await api.getProjectCodeSearch('project-1', {
      q: 'needle',
      repository_id: 'repo-1',
      branch: 'main',
      path: 'src/',
      language: 'go',
      page: 2,
      limit: 10,
    })
    expect(urls[1]).toContain('/api/v1/projects/project-1/code-search?')
    expect(urls[1]).toContain('q=needle')
    expect(urls[1]).toContain('repository_id=repo-1')
    expect(urls[1]).toContain('branch=main')
    expect(urls[1]).toContain('path=src%2F')
    expect(urls[1]).toContain('language=go')
    expect(urls[1]).toContain('page=2')
    expect(urls[1]).toContain('limit=10')

    const indexed = await api.indexRepositoryCodeSearch('project-1', 'repo-1', 'dev')
    expect(urls[2]).toContain('/api/v1/projects/project-1/repositories/repo-1/code-search/index')
    expect(bodies[0]).toEqual({ branch: 'dev' })
    expect(indexed.file_count).toBe(2)
  })

  it('sends pull request filters, detail sub-resources and text job logs', async () => {
    const urls: string[] = []
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const url = String(input)
        urls.push(url)
        expect(new Headers(init?.headers).get('Authorization')).toBe('Bearer code-token')
        if (url.includes('/pull-requests?')) {
          return jsonResponse(200, {
            pull_requests: [],
            page: 2,
            limit: 20,
            has_more: true,
            source: 'provider',
            warnings: [],
            available_labels: [],
            filters: { state: 'merged', author: 'ada', reviewer: 'grace', label: 'bug' },
          })
        }
        if (url.endsWith('/pull-requests/pr-1')) {
          return jsonResponse(200, {
            pull_request: { id: 'pr-1' },
            timeline: [],
            available_labels: [],
            warnings: [],
            source: 'provider',
          })
        }
        if (url.includes('/commits?')) {
          return jsonResponse(200, { number: 7, commits: [], page: 2, limit: 30, has_more: false })
        }
        if (url.endsWith('/checks')) {
          return jsonResponse(200, {
            pull_request_id: 'pr-1',
            number: 7,
            head_sha: 'abc',
            base_branch: 'main',
            checks: [],
            required_contexts: [],
            required_known: false,
            warnings: [],
            source: 'local',
          })
        }
        if (url.includes('/files?')) {
          return jsonResponse(200, {
            number: 7,
            files: [],
            page: 2,
            limit: 50,
            has_more: false,
            patch_limited: false,
            warnings: [],
          })
        }
        if (url.endsWith('/checks/42/logs')) {
          return new Response('line one\nline two\n', {
            status: 200,
            headers: { 'content-type': 'text/plain; charset=utf-8' },
          })
        }
        throw new Error(`unexpected request: ${url}`)
      }),
    )

    await api.listPullRequests('project-1', {
      repository_id: 'repo-1',
      state: 'merged',
      author: 'ada',
      reviewer: 'grace',
      label: 'bug',
      page: 2,
      limit: 20,
    })
    expect(urls[0]).toContain('/api/v1/projects/project-1/pull-requests?')
    expect(urls[0]).toContain('repository_id=repo-1')
    expect(urls[0]).toContain('state=merged')
    expect(urls[0]).toContain('author=ada')
    expect(urls[0]).toContain('reviewer=grace')
    expect(urls[0]).toContain('label=bug')
    expect(urls[0]).toContain('page=2')
    expect(urls[0]).toContain('limit=20')

    await api.getPullRequest('project-1', 'pr-1')
    expect(urls[1]).toContain('/api/v1/projects/project-1/pull-requests/pr-1')

    await api.getPullRequestCommits('project-1', 'pr-1', 2, 30)
    expect(urls[2]).toContain('/pull-requests/pr-1/commits?page=2&limit=30')

    await api.getPullRequestChecks('project-1', 'pr-1')
    expect(urls[3]).toContain('/pull-requests/pr-1/checks')

    await api.getPullRequestFiles('project-1', 'pr-1', 2, 50)
    expect(urls[4]).toContain('/pull-requests/pr-1/files?page=2&limit=50')

    const log = await api.getPullRequestJobLogs('project-1', 'pr-1', '42')
    expect(log).toBe('line one\nline two\n')
    expect(urls[5]).toContain('/pull-requests/pr-1/checks/42/logs')
  })

  it('sends review team, queue, reviewer assignment and suggestion requests', async () => {
    const requests: Array<{ url: string; method: string; body: unknown }> = []
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const url = String(input)
        const method = init?.method ?? 'GET'
        const body = init?.body ? JSON.parse(String(init.body)) : undefined
        requests.push({ url, method, body })
        expect(new Headers(init?.headers).get('Authorization')).toBe('Bearer code-token')
        if (method === 'DELETE') return new Response(null, { status: 204 })
        if (url.endsWith('/review-teams') && method === 'GET') {
          return jsonResponse(200, { teams: [], count: 0 })
        }
        if (url.includes('/review-teams')) {
          return jsonResponse(200, { id: 'team-1', name: 'Docs' })
        }
        if (url.endsWith('/review-queue')) {
          return jsonResponse(200, { items: [], count: 0 })
        }
        if (url.endsWith('/pull-requests/pr-1/reviewers')) {
          return jsonResponse(200, { pull_request: { id: 'pr-1' }, assignments: [] })
        }
        if (url.endsWith('/threads')) {
          return jsonResponse(201, { id: 'thread-1' })
        }
        if (url.endsWith('/comments')) {
          return jsonResponse(201, { id: 'comment-1', body: 'please fix' })
        }
        if (url.endsWith('/threads/thread-1')) {
          return jsonResponse(200, { id: 'thread-1', resolved: true })
        }
        throw new Error(`unexpected request: ${method} ${url}`)
      }),
    )

    await api.listReviewTeams('project-1')
    await api.createReviewTeam('project-1', { name: 'Docs', slug: 'docs', members: ['grace'] })
    await api.updateReviewTeam('project-1', 'team-1', { name: 'Docs 2' })
    await api.deleteReviewTeam('project-1', 'team-1')
    await api.getReviewQueue('project-1')
    await api.addPullRequestReviewers('project-1', 'pr-1', {
      reviewers: ['grace'],
      teams: ['docs'],
    })
    await api.removePullRequestReviewer('project-1', 'pr-1', 'grace')
    await api.removePullRequestReviewerTeam('project-1', 'pr-1', 'docs')
    await api.createPullRequestReviewThread('project-1', 'pr-1', {
      path: 'src/app.ts',
      line: 4,
      body: 'fix',
      suggestion: 'const a = 1;',
    })
    await api.addPullRequestReviewComment(
      'project-1',
      'pr-1',
      'thread-1',
      'please fix',
      'return true;',
    )
    await api.updatePullRequestReviewThread('project-1', 'pr-1', 'thread-1', true)

    expect(requests[0]).toMatchObject({
      method: 'GET',
      url: '/api/v1/projects/project-1/review-teams',
    })
    expect(requests[1]).toMatchObject({
      method: 'POST',
      url: '/api/v1/projects/project-1/review-teams',
      body: { name: 'Docs', slug: 'docs', members: ['grace'] },
    })
    expect(requests[2]).toMatchObject({
      method: 'PUT',
      url: '/api/v1/projects/project-1/review-teams/team-1',
      body: { name: 'Docs 2' },
    })
    expect(requests[3]).toMatchObject({
      method: 'DELETE',
      url: '/api/v1/projects/project-1/review-teams/team-1',
    })
    expect(requests[4]).toMatchObject({
      method: 'GET',
      url: '/api/v1/projects/project-1/review-queue',
    })
    expect(requests[5]).toMatchObject({
      method: 'POST',
      url: '/api/v1/projects/project-1/pull-requests/pr-1/reviewers',
      body: { reviewers: ['grace'], teams: ['docs'] },
    })
    expect(requests[6]).toMatchObject({
      method: 'DELETE',
      url: '/api/v1/projects/project-1/pull-requests/pr-1/reviewers/grace',
    })
    expect(requests[7]).toMatchObject({
      method: 'DELETE',
      url: '/api/v1/projects/project-1/pull-requests/pr-1/reviewer-teams/docs',
    })
    expect(requests[8]).toMatchObject({
      method: 'POST',
      url: '/api/v1/projects/project-1/pull-requests/pr-1/threads',
      body: { path: 'src/app.ts', line: 4, body: 'fix', suggestion: 'const a = 1;' },
    })
    expect(requests[9]).toMatchObject({
      method: 'POST',
      url: '/api/v1/projects/project-1/pull-requests/pr-1/threads/thread-1/comments',
      body: { body: 'please fix', suggestion: 'return true;' },
    })
    expect(requests[10]).toMatchObject({
      method: 'PATCH',
      url: '/api/v1/projects/project-1/pull-requests/pr-1/threads/thread-1',
      body: { resolved: true },
    })
  })

  it('sends merge method, commit message and delete-branch options', async () => {
    const requests: Array<{ url: string; method: string; body: unknown }> = []
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const url = String(input)
        const method = init?.method ?? 'GET'
        const body = init?.body ? JSON.parse(String(init.body)) : undefined
        requests.push({ url, method, body })
        return jsonResponse(200, {
          id: 'pr-1', status: 'merged', number: 7,
          merge_commit_sha: 'mergedsha', strategy: 'squash', delete_branch: true,
          already_merged: false,
        })
      }),
    )

    await api.mergePullRequest('project-1', 'pr-1', 'legacysha')
    const result = await api.mergePullRequest('project-1', 'pr-1', '', {
      strategy: 'squash',
      commit_message: 'Squash and merge',
      delete_branch: true,
    })

    expect(requests[0]).toEqual({
      method: 'POST',
      url: '/api/v1/projects/project-1/pull-requests/pr-1/merge',
      body: { merge_commit_sha: 'legacysha' },
    })
    expect(requests[1]).toEqual({
      method: 'POST',
      url: '/api/v1/projects/project-1/pull-requests/pr-1/merge',
      body: {
        strategy: 'squash',
        commit_message: 'Squash and merge',
        delete_branch: true,
      },
    })
    expect(result.strategy).toBe('squash')
    expect(result.delete_branch).toBe(true)
  })
})

describe('API client test automation ingestion and coverage', () => {
  beforeEach(() => {
    localStorage.clear()
    localStorage.setItem(TOKEN_KEY, 'test-token')
  })

  afterEach(() => {
    vi.unstubAllGlobals()
  })

  it('calls coverage and exception endpoints with encoded identifiers', async () => {
    const requests: Array<{ method: string; url: string; body?: unknown }> = []
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const url = String(input)
        const method = init?.method ?? 'GET'
        const body = init?.body ? JSON.parse(String(init.body)) : undefined
        requests.push({ method, url, body })
        if (method === 'DELETE') return new Response(null, { status: 204 })
        if (method === 'GET' && url.includes('/test-coverage?')) {
          return jsonResponse(200, {
            generated_at: '2027-01-01T00:00:00Z',
            flaky_window_runs: 10,
            summary: { total: 0, covered: 0, partial: 0, gap: 0, not_applicable: 0 },
            features: [],
            gaps: [],
            flaky_tests: [],
          })
        }
        return jsonResponse(200, {
          id: 'exception-1',
          project_id: 'project/1',
          feature_id: 'feature 1',
          reason: 'Docs only',
          created_by: null,
          created_at: '2027-01-01T00:00:00Z',
          updated_at: '2027-01-01T00:00:00Z',
        })
      }),
    )

    const coverage = await api.getTestCoverage('project/1', 25)
    expect(coverage.flaky_window_runs).toBe(10)
    const exception = await api.putTestCoverageException('project/1', 'feature 1', 'Docs only')
    expect(exception.reason).toBe('Docs only')
    await api.deleteTestCoverageException('project/1', 'feature 1')

    expect(requests[0]).toMatchObject({
      method: 'GET',
      url: '/api/v1/projects/project%2F1/test-coverage?flaky_window_runs=25',
    })
    expect(requests[1]).toMatchObject({
      method: 'PUT',
      url: '/api/v1/projects/project%2F1/features/feature%201/test-coverage-exception',
      body: { reason: 'Docs only' },
    })
    expect(requests[2]).toMatchObject({
      method: 'DELETE',
      url: '/api/v1/projects/project%2F1/features/feature%201/test-coverage-exception',
    })
  })

  it('sends run ID and commit idempotency keys when importing results', async () => {
    const requests: Array<{ url: string; body?: string }> = []
    vi.stubGlobal(
      'fetch',
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        requests.push({ url: String(input), body: init?.body ? String(init.body) : undefined })
        return jsonResponse(201, {
          id: 'run-1',
          duplicate: true,
          total: 2,
          matched: 1,
          created: 1,
          unmatched: 0,
          run_status: 'completed',
          unmatched_tests: [],
        })
      }),
    )

    const result = await api.importTestRun(
      'project-1',
      '<testsuites />',
      'junit',
      'environment-1',
      'feature-1',
      ' ci-run-7 ',
      ' abc123 ',
    )

    expect(result.duplicate).toBe(true)
    expect(result.unmatched_tests).toEqual([])
    expect(requests[0].url).toContain('/api/v1/projects/project-1/test-runs/import?')
    expect(requests[0].url).toContain('format=junit')
    expect(requests[0].url).toContain('environment_id=environment-1')
    expect(requests[0].url).toContain('feature_id=feature-1')
    expect(requests[0].url).toContain('run_id=ci-run-7')
    expect(requests[0].url).toContain('commit=abc123')
    expect(requests[0].body).toBe('<testsuites />')
  })
})
