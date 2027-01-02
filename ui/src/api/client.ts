import {
  clearStoredSession,
  getStoredRefreshToken,
  getStoredToken,
  setStoredRefreshToken,
  setStoredSessionId,
  setStoredToken,
} from '../lib/storage'
import type {
  AdminUser,
  DirectoryUser,
  OffboardingImpact,
  OffboardingResult,
  OwnershipTransfer,
  OwnershipTransferInbox,
  ProjectMember,
} from '../types/admin'
import type { AuditEvent, AuditFilters, AuditPage, AuditVerification } from '../types/audit'
import type { AiAskResponse, AiInsightResponse, AiSearchResponse } from '../types/ai'
import type { SearchResponse } from '../types/search'
import { noteMutation } from '../lib/mutations'
import type {
  AuthUser,
  CreateProjectResponse,
  CreateTicketPayload,
  CreatedTicketResponse,
  LoginResponse,
  ProjectSnapshot,
  ProjectSummary,
  SessionListResponse,
  StreamTicketResponse,
  UpdateTicketPayload,
} from '../types/project'
import type {
  ProjectReport,
  ProjectSettings,
  PullRequestChecksResponse,
  PullRequestCommitsResponse,
  PullRequestDetailResponse,
  PullRequestFileListResponse,
  PullRequestListResponse,
  PullRequestMergeBox,
  PullRequestReview,
  PullRequestReviewComment,
  PullRequestReviewThread,
  ReleaseReadiness,
  DoraMetrics,
  ReviewerAssignmentInput,
  ReviewerAssignmentResponse,
  ReviewQueueResponse,
  ReviewTeam,
  ReviewTeamInput,
  ReviewTeamListResponse,
  ReleaseScopeException,
  CodeSearchIndexStatus,
  CodeSearchQuery,
  CodeSearchResponse,
  RepositoryBlameResponse,
  RepositoryBranchPage,
  RepositoryCommitPage,
  RepositoryFile,
  RepositoryListResponse,
  RepositorySyncResult,
  RepositoryTagPage,
  RepositoryTreeResponse,
  SprintClosePreview,
  SprintMetrics,
  BugCreateInput,
  BugCreateResult,
  BulkBugResult,
  CustomField,
  CustomFieldValue,
  ProjectLabel,
  SavedFilter,
  TestCaseVersionList,
  TestCoverageException,
  TestCoverageResponse,
  TestImportResult,
  TestRunFinishResult,
  TestStepEvidence,
  TraceabilityResponse,
  Attachment,
  Comment,
  LinkedArtifact,
  WorkItemDetail,
  Workspace,
} from '../types/workspace'

const API_BASE = (import.meta.env.VITE_API_BASE_URL ?? '').replace(/\/$/, '')

function pullRequestPath(projectId: string, prId?: string): string {
  const base = `/api/v1/projects/${encodeURIComponent(projectId)}/pull-requests`
  return prId ? `${base}/${encodeURIComponent(prId)}` : base
}

function codeSearchQueryString(params: CodeSearchQuery): string {
  const query = new URLSearchParams()
  for (const key of ['q', 'repository_id', 'branch', 'path', 'language'] as const) {
    const value = params[key]?.trim()
    if (value) query.set(key, value)
  }
  if (params.page !== undefined) query.set('page', String(params.page))
  if (params.limit !== undefined) query.set('limit', String(params.limit))
  return query.toString()
}

export class ApiError extends Error {
  readonly status: number
  readonly code: string
  readonly details: unknown

  constructor(message: string, status: number, code = 'REQUEST_FAILED', details?: unknown) {
    super(message)
    this.name = 'ApiError'
    this.status = status
    this.code = code
    this.details = details
  }
}

interface RequestOptions {
  method?: string
  body?: unknown
  auth?: boolean
  signal?: AbortSignal
  timeoutMs?: number
  headers?: Record<string, string>
  /** Internal: prevents a retried request from starting another refresh. */
  skipAuthRefresh?: boolean
  /** Internal: suppresses the global sign-out event for expected 401s. */
  suppressUnauthorized?: boolean
}

export interface RevisionedResult {
  id: string
  revision: number
  deleted?: boolean
}

export interface MergePullRequestOptions {
  merge_commit_sha?: string
  strategy?: string
  commit_message?: string
  delete_branch?: boolean
}

export interface MergePullRequestResult {
  id: string
  status: string
  number: number
  merge_commit_sha?: string
  strategy?: string
  delete_branch?: boolean
  already_merged?: boolean
  merge_box?: PullRequestMergeBox
  build_id?: string | null
}

export function isRevisionConflict(error: unknown): boolean {
  return error instanceof ApiError && error.code === 'REVISION_CONFLICT'
}

export function revisionConflictMessage(action: string): string {
  return `This ${action} changed in another session. The workspace has been refreshed; review the latest values and try again.`
}

function ifMatch(revision: number): Record<string, string> {
  return { 'If-Match': `"${revision}"` }
}

interface RawResult<T> {
  data: T
  response: Response
}

function notifyUnauthorized(): void {
  if (typeof window !== 'undefined') {
    window.dispatchEvent(new CustomEvent('spm:unauthorized'))
  }
}

function notifyTokenRefreshed(session: LoginResponse): void {
  if (typeof window !== 'undefined') {
    window.dispatchEvent(new CustomEvent<LoginResponse>('spm:token-refreshed', { detail: session }))
  }
}

let refreshInFlight: Promise<void> | null = null

/**
 * Serializes refresh across tabs when the Web Locks API is available. Without
 * it, two tabs could rotate the same token and trip server-side reuse
 * detection, which revokes the whole session family.
 */
async function withRefreshLock(task: () => Promise<void>): Promise<void> {
  const locks = typeof navigator !== 'undefined' ? navigator.locks : undefined
  if (locks?.request) {
    await locks.request('spm-token-refresh', task)
    return
  }
  await task()
}

/**
 * Exchanges the stored refresh token for a new access token. Concurrent
 * callers share one request so a burst of 401s cannot rotate the token twice
 * and trip server-side reuse detection.
 */
async function refreshAccessToken(): Promise<void> {
  const observedToken = getStoredRefreshToken()
  if (!observedToken) {
    throw new ApiError('Your session has expired. Please sign in again.', 401, 'SESSION_EXPIRED')
  }

  if (!refreshInFlight) {
    refreshInFlight = withRefreshLock(async () => {
      const refreshToken = getStoredRefreshToken()
      if (!refreshToken) {
        throw new ApiError('Your session has expired. Please sign in again.', 401, 'SESSION_EXPIRED')
      }
      // Another tab rotated the token while this one waited for the lock.
      if (refreshToken !== observedToken) return

      const session = await request<LoginResponse>('/api/v1/auth/refresh', {
        method: 'POST',
        body: { refresh_token: refreshToken },
        auth: false,
        timeoutMs: 15_000,
        skipAuthRefresh: true,
      })
      setStoredToken(session.token)
      setStoredRefreshToken(session.refresh_token)
      setStoredSessionId(session.session_id)
      notifyTokenRefreshed(session)
    }).finally(() => {
      refreshInFlight = null
    })
  }

  return refreshInFlight
}

async function requestRaw<T>(path: string, options: RequestOptions = {}): Promise<RawResult<T>> {
  const {
    method = 'GET',
    body,
    auth = true,
    signal,
    timeoutMs,
    headers: extraHeaders,
    skipAuthRefresh = false,
    suppressUnauthorized = false,
  } = options
  const headers = new Headers({ Accept: 'application/json' })

  if (extraHeaders) {
    for (const [name, value] of Object.entries(extraHeaders)) headers.set(name, value)
  }
  if (body !== undefined && !(typeof FormData !== 'undefined' && body instanceof FormData)) {
    headers.set('Content-Type', 'application/json')
  }
  if (auth) {
    const token = getStoredToken()
    if (token) headers.set('Authorization', `Bearer ${token}`)
  }

  const controller = timeoutMs ? new AbortController() : null
  const timer = controller ? window.setTimeout(() => controller.abort(), timeoutMs) : null
  const abortFromCaller = () => controller?.abort()

  if (controller && signal) {
    if (signal.aborted) controller.abort()
    else signal.addEventListener('abort', abortFromCaller, { once: true })
  }

  try {
    const response = await fetch(`${API_BASE}${path}`, {
      method,
      headers,
      body:
        body === undefined
          ? undefined
          : typeof FormData !== 'undefined' && body instanceof FormData
            ? body
            : JSON.stringify(body),
      signal: controller?.signal ?? signal,
      credentials: 'same-origin',
    })

    const contentType = response.headers.get('content-type') ?? ''
    const data = contentType.includes('application/json')
      ? await response.json().catch(() => null)
      : null

    if (!response.ok) {
      if (response.status === 401 && auth) {
        if (!skipAuthRefresh && getStoredRefreshToken()) {
          try {
            await refreshAccessToken()
            return await requestRaw<T>(path, { ...options, skipAuthRefresh: true })
          } catch (refreshError) {
            if (
              refreshError instanceof ApiError &&
              (refreshError.status === 401 || refreshError.status === 403)
            ) {
              clearStoredSession()
              if (!suppressUnauthorized) notifyUnauthorized()
            } else {
              // Network or server failures must not silently sign the user out.
              throw refreshError
            }
          }
        } else if (!suppressUnauthorized) {
          notifyUnauthorized()
        }
      }
      const message =
        data?.error?.message ??
        (response.status === 401
          ? 'Your session has expired. Please sign in again.'
          : `Request failed (HTTP ${response.status})`)
      throw new ApiError(message, response.status, data?.error?.code ?? 'REQUEST_FAILED', data)
    }

    if (method !== 'GET' && method !== 'HEAD') noteMutation()
    return { data: data as T, response }
  } catch (error) {
    if (error instanceof ApiError) throw error
    if (error instanceof DOMException && error.name === 'AbortError') {
      throw new ApiError('The request timed out. Please try again.', 0, 'TIMEOUT')
    }
    throw new ApiError('Unable to reach the server. Check your connection and retry.', 0, 'NETWORK_ERROR')
  } finally {
    if (timer !== null) window.clearTimeout(timer)
    if (controller && signal) signal.removeEventListener('abort', abortFromCaller)
  }
}

async function request<T>(path: string, options: RequestOptions = {}): Promise<T> {
  const { data } = await requestRaw<T>(path, options)
  return data
}

async function fetchBinary(path: string): Promise<Response> {
  const send = async (): Promise<Response> => {
    const headers = new Headers()
    const token = getStoredToken()
    if (token) headers.set('Authorization', `Bearer ${token}`)
    try {
      return await fetch(`${API_BASE}${path}`, {
        headers,
        credentials: 'same-origin',
      })
    } catch {
      throw new ApiError('Unable to reach the server. Check your connection and retry.', 0, 'NETWORK_ERROR')
    }
  }

  let response = await send()
  if (response.status === 401) {
    if (getStoredRefreshToken()) {
      try {
        await refreshAccessToken()
      } catch (refreshError) {
        if (
          refreshError instanceof ApiError &&
          (refreshError.status === 401 || refreshError.status === 403)
        ) {
          clearStoredSession()
          notifyUnauthorized()
        }
        throw refreshError
      }
      response = await send()
    } else {
      notifyUnauthorized()
    }
  }
  if (!response.ok) {
    let message = `Request failed (HTTP ${response.status})`
    let code = 'REQUEST_FAILED'
    const contentType = response.headers.get('content-type') ?? ''
    if (contentType.includes('application/json')) {
      try {
        const payload = (await response.json()) as { error?: { message?: string; code?: string } }
        message = payload?.error?.message ?? message
        code = payload?.error?.code ?? code
      } catch {
        // Keep the status-based fallback message.
      }
    }
    throw new ApiError(message, response.status, code)
  }
  return response
}

function attachmentFilename(disposition: string, fallback: string): string {
  const encoded = /filename\*=UTF-8''([^;]+)/i.exec(disposition)
  if (encoded?.[1]) {
    try {
      return decodeURIComponent(encoded[1].trim())
    } catch {
      // Fall through to the quoted/plain forms.
    }
  }
  const quoted = /filename="([^"]+)"/i.exec(disposition)
  if (quoted?.[1]) return quoted[1]
  const plain = /filename=([^;]+)/i.exec(disposition)
  return plain?.[1]?.trim() || fallback
}

export const api = {
  async login(username: string, password: string): Promise<LoginResponse> {
    return request<LoginResponse>('/api/v1/auth/login', {
      method: 'POST',
      body: { username, password },
      auth: false,
      timeoutMs: 15_000,
    })
  },

  async me(): Promise<AuthUser> {
    return request<AuthUser>('/api/v1/auth/me', { timeoutMs: 15_000 })
  },

  async updateProfile(payload: {
    display_name?: string
    email?: string
    avatar_url?: string
  }): Promise<AuthUser> {
    return request<AuthUser>('/api/v1/auth/me', {
      method: 'PATCH',
      body: payload,
      timeoutMs: 15_000,
    })
  },

  async changePassword(currentPassword: string, newPassword: string): Promise<void> {
    await requestRaw<void>('/api/v1/auth/password', {
      method: 'POST',
      body: { current_password: currentPassword, new_password: newPassword },
      timeoutMs: 15_000,
    })
  },

  /** Revokes the server-side session. Failures are ignored so local sign-out
   * always succeeds; an expired access token is refreshed first so the session
   * is still revoked server-side. */
  async logout(): Promise<void> {
    try {
      await requestRaw<void>('/api/v1/auth/logout', {
        method: 'POST',
        timeoutMs: 10_000,
        suppressUnauthorized: true,
      })
    } catch {
      // Best effort.
    }
  },

  async listSessions(): Promise<SessionListResponse> {
    return request<SessionListResponse>('/api/v1/auth/sessions', { timeoutMs: 15_000 })
  },

  async revokeSession(sessionId: string): Promise<void> {
    await requestRaw<void>(`/api/v1/auth/sessions/${encodeURIComponent(sessionId)}`, {
      method: 'DELETE',
      timeoutMs: 15_000,
    })
  },

  async revokeOtherSessions(): Promise<{ revoked: number }> {
    return request<{ revoked: number }>('/api/v1/auth/sessions/revoke-others', {
      method: 'POST',
      timeoutMs: 15_000,
    })
  },

  async listDirectoryUsers(query = ''): Promise<DirectoryUser[]> {
    const params = new URLSearchParams()
    if (query) params.set('q', query)
    const suffix = params.toString() ? `?${params.toString()}` : ''
    return request<DirectoryUser[]>(`/api/v1/users${suffix}`)
  },

  async search(query: string, limit = 40): Promise<SearchResponse> {
    const params = new URLSearchParams({ q: query, limit: String(limit) })
    return request<SearchResponse>(`/api/v1/search?${params.toString()}`, { timeoutMs: 20_000 })
  },

  async adminListUsers(): Promise<AdminUser[]> {
    return request<AdminUser[]>('/api/v1/admin/users')
  },

  async adminCreateUser(payload: {
    username: string
    email: string
    display_name: string
    role: string
    password: string
  }): Promise<{ id: string }> {
    return request<{ id: string }>('/api/v1/admin/users', {
      method: 'POST',
      body: payload,
      timeoutMs: 20_000,
    })
  },

  async adminUpdateUser(
    userId: string,
    payload: {
      email?: string
      display_name?: string
      avatar_url?: string
      role?: string
      is_active?: boolean
      password?: string
    },
  ): Promise<{ id: string }> {
    return request<{ id: string }>(`/api/v1/admin/users/${encodeURIComponent(userId)}`, {
      method: 'PATCH',
      body: payload,
      timeoutMs: 20_000,
    })
  },

  /** Previews every project, assignment, approval and artifact an offboarding
   * would affect before the admin chooses successors. */
  async adminOffboardingImpact(userId: string): Promise<OffboardingImpact> {
    return request<OffboardingImpact>(
      `/api/v1/admin/users/${encodeURIComponent(userId)}/offboarding`,
      { timeoutMs: 20_000 },
    )
  },

  /** Deactivates a user, reassigns their work and revokes every session in one
   * transaction. `reassign_to` is required when the preview says so. */
  async adminOffboardUser(
    userId: string,
    payload: {
      reason: string
      reassign_to?: string
      project_owners?: Record<string, string>
    },
  ): Promise<OffboardingResult> {
    return request<OffboardingResult>(
      `/api/v1/admin/users/${encodeURIComponent(userId)}/offboarding`,
      { method: 'POST', body: payload, timeoutMs: 30_000 },
    )
  },

  async adminListAuditEvents(filters: AuditFilters = {}): Promise<AuditPage> {
    const params = new URLSearchParams()
    for (const [key, value] of Object.entries(filters)) {
      if (value !== undefined && value !== null && String(value).trim() !== '') {
        params.set(key, String(value))
      }
    }
    const suffix = params.toString() ? `?${params.toString()}` : ''
    return request<AuditPage>(`/api/v1/admin/audit/events${suffix}`, { timeoutMs: 20_000 })
  },

  async adminGetAuditEvent(id: string): Promise<AuditEvent> {
    return request<AuditEvent>(`/api/v1/admin/audit/events/${encodeURIComponent(id)}`, {
      timeoutMs: 20_000,
    })
  },

  async adminVerifyAuditChain(): Promise<AuditVerification> {
    return request<AuditVerification>('/api/v1/admin/audit/verify', { timeoutMs: 60_000 })
  },

  async adminExportAudit(
    filters: AuditFilters,
    format: 'csv' | 'json',
  ): Promise<{ blob: Blob; filename: string }> {
    const params = new URLSearchParams({ format })
    for (const [key, value] of Object.entries(filters)) {
      if (value !== undefined && value !== null && String(value).trim() !== '') {
        params.set(key, String(value))
      }
    }
    const token = getStoredToken()
    const response = await fetch(`${API_BASE}/api/v1/admin/audit/export?${params.toString()}`, {
      headers: token ? { Authorization: `Bearer ${token}` } : {},
    })
    if (!response.ok) {
      throw new ApiError(`Export failed (HTTP ${response.status})`, response.status, 'EXPORT_FAILED')
    }
    const disposition = response.headers.get('content-disposition') ?? ''
    const match = disposition.match(/filename="?([^"]+)"?/)
    return {
      blob: await response.blob(),
      filename: match?.[1] ?? `audit.${format}`,
    }
  },

  /** Short-lived, single-use SSE credential bound to one project; never put the JWT in the URL. */
  async streamTicket(projectId: string): Promise<StreamTicketResponse> {
    return request<StreamTicketResponse>('/api/v1/auth/stream-ticket', {
      method: 'POST',
      body: { project_id: projectId },
      timeoutMs: 10_000,
    })
  },

  async listProjects(): Promise<ProjectSummary[]> {
    return request<ProjectSummary[]>('/api/v1/projects')
  },

  async createProject(name: string, description: string): Promise<CreateProjectResponse> {
    return request<CreateProjectResponse>('/api/v1/projects', {
      method: 'POST',
      body: { name, description },
      timeoutMs: 30_000,
    })
  },

  async getProject(id: string): Promise<ProjectSnapshot> {
    const { data, response } = await requestRaw<ProjectSnapshot['state']>(
      `/api/v1/projects/${encodeURIComponent(id)}`,
    )
    const sequence = Number(response.headers.get('X-Snapshot-Sequence') ?? 0)
    return { state: data, sequence: Number.isFinite(sequence) ? sequence : 0 }
  },

  async createTicket(projectId: string, payload: CreateTicketPayload): Promise<CreatedTicketResponse> {
    return request<CreatedTicketResponse>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/tickets`,
      { method: 'POST', body: payload, timeoutMs: 20_000 },
    )
  },

  async updateTicket(
    projectId: string,
    ticketId: string,
    payload: UpdateTicketPayload,
  ): Promise<CreatedTicketResponse> {
    return request<CreatedTicketResponse>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/tickets/${encodeURIComponent(ticketId)}`,
      { method: 'PUT', body: payload, timeoutMs: 20_000 },
    )
  },

  async changeTicketState(
    projectId: string,
    ticketId: string,
    state: string,
  ): Promise<CreatedTicketResponse> {
    return request<CreatedTicketResponse>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/tickets/${encodeURIComponent(ticketId)}/state`,
      { method: 'PATCH', body: { state }, timeoutMs: 20_000 },
    )
  },

  async deleteTicket(projectId: string, ticketId: string): Promise<CreatedTicketResponse> {
    return request<CreatedTicketResponse>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/tickets/${encodeURIComponent(ticketId)}`,
      { method: 'DELETE', timeoutMs: 20_000 },
    )
  },

  // --- SDLC / STLC workspace -------------------------------------------------

  async getWorkspace(projectId: string): Promise<Workspace> {
    return request<Workspace>(`/api/v1/projects/${encodeURIComponent(projectId)}/workspace`)
  },

  async aiSearch(projectId: string, query: string): Promise<AiSearchResponse> {
    const params = new URLSearchParams({ q: query })
    return request<AiSearchResponse>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/ai/search?${params.toString()}`,
      { timeoutMs: 30_000 },
    )
  },

  async aiAsk(projectId: string, question: string): Promise<AiAskResponse> {
    return request<AiAskResponse>(`/api/v1/projects/${encodeURIComponent(projectId)}/ai/ask`, {
      method: 'POST',
      body: { question },
      timeoutMs: 60_000,
    })
  },

  async aiInsights(projectId: string): Promise<AiInsightResponse> {
    return request<AiInsightResponse>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/ai/insights`,
      { timeoutMs: 30_000 },
    )
  },

  async getTraceability(projectId: string): Promise<TraceabilityResponse> {
    return request<TraceabilityResponse>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/traceability`,
    )
  },

  async getTestCoverage(projectId: string, flakyWindowRuns?: number): Promise<TestCoverageResponse> {
    const query = flakyWindowRuns ? `?flaky_window_runs=${flakyWindowRuns}` : ''
    return request<TestCoverageResponse>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/test-coverage${query}`,
    )
  },

  async putTestCoverageException(
    projectId: string,
    featureId: string,
    reason: string,
  ): Promise<TestCoverageException> {
    return request<TestCoverageException>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/features/${encodeURIComponent(featureId)}/test-coverage-exception`,
      { method: 'PUT', body: { reason } },
    )
  },

  async deleteTestCoverageException(projectId: string, featureId: string): Promise<void> {
    await request<void>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/features/${encodeURIComponent(featureId)}/test-coverage-exception`,
      { method: 'DELETE' },
    )
  },

  async getReports(projectId: string): Promise<ProjectReport> {
    return request<ProjectReport>(`/api/v1/projects/${encodeURIComponent(projectId)}/reports`)
  },

  async getReleaseReadiness(projectId: string): Promise<{ releases: ReleaseReadiness[] }> {
    return request<{ releases: ReleaseReadiness[] }>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/release-readiness`,
    )
  },
  async getDoraMetrics(projectId: string, days = 30): Promise<DoraMetrics> {
    return request<DoraMetrics>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/dora?days=${encodeURIComponent(String(days))}`,
    )
  },

  async getSettings(projectId: string): Promise<ProjectSettings> {
    return request<ProjectSettings>(`/api/v1/projects/${encodeURIComponent(projectId)}/settings`)
  },

  async updateSettings(projectId: string, payload: ProjectSettings): Promise<ProjectSettings> {
    return request<ProjectSettings>(`/api/v1/projects/${encodeURIComponent(projectId)}/settings`, {
      method: 'PUT',
      body: payload,
    })
  },

  async updateProject(
    projectId: string,
    payload: {
      name?: string
      description?: string
      key_prefix?: string
      default_branch?: string
      status?: string
    },
  ): Promise<{ id: string }> {
    return request<{ id: string }>(`/api/v1/projects/${encodeURIComponent(projectId)}`, {
      method: 'PATCH',
      body: payload,
    })
  },

  async listProjectMembers(projectId: string): Promise<ProjectMember[]> {
    return request<ProjectMember[]>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/members`,
    )
  },

  async addProjectMember(
    projectId: string,
    userId: string,
    role: string,
  ): Promise<{ user_id: string; role: string }> {
    return request<{ user_id: string; role: string }>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/members`,
      { method: 'POST', body: { user_id: userId, role } },
    )
  },

  async updateProjectMember(
    projectId: string,
    userId: string,
    role: string,
  ): Promise<{ user_id: string; role: string }> {
    return request<{ user_id: string; role: string }>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/members/${encodeURIComponent(userId)}`,
      { method: 'PATCH', body: { role } },
    )
  },

  async removeProjectMember(projectId: string, userId: string): Promise<void> {
    await requestRaw<void>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/members/${encodeURIComponent(userId)}`,
      { method: 'DELETE' },
    )
  },

  async listOwnershipTransfers(projectId: string): Promise<OwnershipTransfer[]> {
    return request<OwnershipTransfer[]>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/ownership-transfers`,
    )
  },

  async requestOwnershipTransfer(
    projectId: string,
    payload: { to_user_id: string; reason?: string },
  ): Promise<OwnershipTransfer> {
    return request<OwnershipTransfer>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/ownership-transfers`,
      { method: 'POST', body: payload, timeoutMs: 20_000 },
    )
  },

  async acceptOwnershipTransfer(projectId: string, transferId: string): Promise<OwnershipTransfer> {
    return request<OwnershipTransfer>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/ownership-transfers/${encodeURIComponent(transferId)}/accept`,
      { method: 'POST', timeoutMs: 20_000 },
    )
  },

  async declineOwnershipTransfer(projectId: string, transferId: string): Promise<OwnershipTransfer> {
    return request<OwnershipTransfer>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/ownership-transfers/${encodeURIComponent(transferId)}/decline`,
      { method: 'POST', timeoutMs: 20_000 },
    )
  },

  async confirmOwnershipTransfer(projectId: string, transferId: string): Promise<OwnershipTransfer> {
    return request<OwnershipTransfer>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/ownership-transfers/${encodeURIComponent(transferId)}/confirm`,
      { method: 'POST', timeoutMs: 20_000 },
    )
  },

  async cancelOwnershipTransfer(projectId: string, transferId: string): Promise<OwnershipTransfer> {
    return request<OwnershipTransfer>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/ownership-transfers/${encodeURIComponent(transferId)}`,
      { method: 'DELETE', timeoutMs: 20_000 },
    )
  },

  async listMyOwnershipTransfers(): Promise<OwnershipTransferInbox> {
    return request<OwnershipTransferInbox>('/api/v1/auth/ownership-transfers', {
      timeoutMs: 15_000,
    })
  },

  async importTestRun(
    projectId: string,
    payload: string | unknown,
    format: 'junit' | 'json' = 'junit',
    environmentId = '',
    featureId = '',
    runId = '',
    commit = '',
  ): Promise<TestImportResult> {
    const token = getStoredToken()
    const query = new URLSearchParams({ format })
    if (environmentId) query.set('environment_id', environmentId)
    if (featureId) query.set('feature_id', featureId)
    if (runId.trim()) query.set('run_id', runId.trim())
    if (commit.trim()) query.set('commit', commit.trim())
    const response = await fetch(
      `${API_BASE}/api/v1/projects/${encodeURIComponent(projectId)}/test-runs/import?${query.toString()}`,
      {
        method: 'POST',
        headers: {
          Accept: 'application/json',
          'Content-Type': format === 'junit' ? 'application/xml' : 'application/json',
          ...(token ? { Authorization: `Bearer ${token}` } : {}),
        },
        body: typeof payload === 'string' ? payload : JSON.stringify(payload),
      },
    )
    const data = await response.json().catch(() => null)
    if (!response.ok) {
      throw new ApiError(
        data?.error?.message ?? `Import failed (HTTP ${response.status})`,
        response.status,
        data?.error?.code ?? 'IMPORT_FAILED',
      )
    }
    return data
  },

  async downloadReport(
    projectId: string,
    type: string,
    format: 'csv' | 'json',
  ): Promise<{ blob: Blob; filename: string }> {
    const token = getStoredToken()
    const response = await fetch(
      `${API_BASE}/api/v1/projects/${encodeURIComponent(projectId)}/reports/export?type=${encodeURIComponent(type)}&format=${format}`,
      { headers: token ? { Authorization: `Bearer ${token}` } : {} },
    )
    if (!response.ok) {
      throw new ApiError(`Export failed (HTTP ${response.status})`, response.status, 'EXPORT_FAILED')
    }
    const disposition = response.headers.get('content-disposition') ?? ''
    const match = disposition.match(/filename="?([^"]+)"?/)
    return { blob: await response.blob(), filename: match?.[1] ?? `report.${format}` }
  },

  async createPRD(projectId: string, payload: unknown): Promise<RevisionedResult> {
    return request<RevisionedResult>(`/api/v1/projects/${encodeURIComponent(projectId)}/prds`, {
      method: 'POST',
      body: payload,
    })
  },

  async updatePRD(
    projectId: string,
    prdId: string,
    payload: unknown,
    revision: number,
  ): Promise<RevisionedResult> {
    return request<RevisionedResult>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/prds/${encodeURIComponent(prdId)}`,
      { method: 'PUT', body: payload, headers: ifMatch(revision) },
    )
  },

  async deletePRD(projectId: string, prdId: string, revision: number): Promise<RevisionedResult> {
    return request<RevisionedResult>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/prds/${encodeURIComponent(prdId)}`,
      { method: 'DELETE', headers: ifMatch(revision) },
    )
  },

  async createEpic(projectId: string, payload: unknown): Promise<RevisionedResult> {
    return request<RevisionedResult>(`/api/v1/projects/${encodeURIComponent(projectId)}/epics`, {
      method: 'POST',
      body: payload,
    })
  },

  async updateEpic(
    projectId: string,
    epicId: string,
    payload: unknown,
    revision: number,
  ): Promise<RevisionedResult> {
    return request<RevisionedResult>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/epics/${encodeURIComponent(epicId)}`,
      { method: 'PUT', body: payload, headers: ifMatch(revision) },
    )
  },

  async createFeature(projectId: string, payload: unknown): Promise<RevisionedResult> {
    return request<RevisionedResult>(`/api/v1/projects/${encodeURIComponent(projectId)}/features`, {
      method: 'POST',
      body: payload,
    })
  },

  async deleteEpic(projectId: string, epicId: string, revision: number): Promise<RevisionedResult> {
    return request<RevisionedResult>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/epics/${encodeURIComponent(epicId)}`,
      { method: 'DELETE', headers: ifMatch(revision) },
    )
  },

  async deleteFeature(
    projectId: string,
    featureId: string,
    revision: number,
  ): Promise<RevisionedResult> {
    return request<RevisionedResult>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/features/${encodeURIComponent(featureId)}`,
      { method: 'DELETE', headers: ifMatch(revision) },
    )
  },

  async updateFeature(
    projectId: string,
    featureId: string,
    payload: unknown,
    revision: number,
  ): Promise<RevisionedResult> {
    return request<RevisionedResult>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/features/${encodeURIComponent(featureId)}`,
      { method: 'PUT', body: payload, headers: ifMatch(revision) },
    )
  },

  async createWorkItem(
    projectId: string,
    payload: unknown,
  ): Promise<RevisionedResult & { key?: string }> {
    return request<RevisionedResult & { key?: string }>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/work-items`,
      { method: 'POST', body: payload },
    )
  },

  async updateWorkItem(
    projectId: string,
    itemId: string,
    payload: unknown,
    revision: number,
  ): Promise<RevisionedResult> {
    return request<RevisionedResult>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/work-items/${encodeURIComponent(itemId)}`,
      { method: 'PUT', body: payload, headers: ifMatch(revision) },
    )
  },

  async changeWorkItemStatus(
    projectId: string,
    itemId: string,
    status: string,
    revision: number,
  ): Promise<RevisionedResult & { status: string }> {
    return request<RevisionedResult & { status: string }>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/work-items/${encodeURIComponent(itemId)}/status`,
      { method: 'PATCH', body: { status }, headers: ifMatch(revision) },
    )
  },

  async deleteWorkItem(
    projectId: string,
    itemId: string,
    revision: number,
  ): Promise<RevisionedResult> {
    return request<RevisionedResult>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/work-items/${encodeURIComponent(itemId)}`,
      { method: 'DELETE', headers: ifMatch(revision) },
    )
  },

  async getWorkItemDetail(projectId: string, itemId: string): Promise<WorkItemDetail> {
    return request<WorkItemDetail>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/work-items/${encodeURIComponent(itemId)}`,
    )
  },

  async createComment(projectId: string, itemId: string, body: string): Promise<Comment> {
    return request<Comment>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/work-items/${encodeURIComponent(itemId)}/comments`,
      { method: 'POST', body: { body } },
    )
  },

  async updateComment(projectId: string, commentId: string, body: string): Promise<Comment> {
    return request<Comment>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/comments/${encodeURIComponent(commentId)}`,
      { method: 'PATCH', body: { body } },
    )
  },

  async deleteComment(projectId: string, commentId: string): Promise<void> {
    await request<null>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/comments/${encodeURIComponent(commentId)}`,
      { method: 'DELETE' },
    )
  },

  async setWorkItemWatching(
    projectId: string,
    itemId: string,
    watching: boolean,
  ): Promise<{ watching: boolean }> {
    return request<{ watching: boolean }>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/work-items/${encodeURIComponent(itemId)}/watch`,
      { method: watching ? 'POST' : 'DELETE', body: watching ? {} : undefined },
    )
  },

  async uploadAttachment(projectId: string, itemId: string, file: File): Promise<Attachment> {
    const form = new FormData()
    form.append('file', file)
    return request<Attachment>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/work-items/${encodeURIComponent(itemId)}/attachments`,
      { method: 'POST', body: form },
    )
  },

  async downloadAttachment(projectId: string, attachmentId: string): Promise<Blob> {
    const { response } = await requestRaw<unknown>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/attachments/${encodeURIComponent(attachmentId)}/download`,
    )
    return response.blob()
  },

  async deleteAttachment(projectId: string, attachmentId: string): Promise<void> {
    await request<null>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/attachments/${encodeURIComponent(attachmentId)}`,
      { method: 'DELETE' },
    )
  },

  async createWorkItemLink(
    projectId: string,
    itemId: string,
    payload: { target_type: string; target_id: string; link_type?: string },
  ): Promise<LinkedArtifact> {
    return request<LinkedArtifact>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/work-items/${encodeURIComponent(itemId)}/links`,
      { method: 'POST', body: payload },
    )
  },

  async deleteWorkItemLink(projectId: string, itemId: string, linkId: string): Promise<void> {
    await request<null>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/work-items/${encodeURIComponent(itemId)}/links/${encodeURIComponent(linkId)}`,
      { method: 'DELETE' },
    )
  },

  async listLabels(projectId: string): Promise<ProjectLabel[]> {
    return request<ProjectLabel[]>(`/api/v1/projects/${encodeURIComponent(projectId)}/labels`)
  },

  async createLabel(
    projectId: string,
    payload: { name: string; color: string },
  ): Promise<ProjectLabel> {
    return request<ProjectLabel>(`/api/v1/projects/${encodeURIComponent(projectId)}/labels`, {
      method: 'POST',
      body: payload,
    })
  },

  async updateLabel(
    projectId: string,
    labelId: string,
    payload: { name: string; color: string },
  ): Promise<ProjectLabel> {
    return request<ProjectLabel>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/labels/${encodeURIComponent(labelId)}`,
      { method: 'PUT', body: payload },
    )
  },

  async deleteLabel(projectId: string, labelId: string): Promise<void> {
    await request<null>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/labels/${encodeURIComponent(labelId)}`,
      { method: 'DELETE' },
    )
  },

  async listCustomFields(projectId: string, includeArchived = false): Promise<CustomField[]> {
    const suffix = includeArchived ? '?include_archived=true' : ''
    return request<CustomField[]>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/custom-fields${suffix}`,
    )
  },

  async createCustomField(projectId: string, payload: unknown): Promise<CustomField> {
    return request<CustomField>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/custom-fields`,
      { method: 'POST', body: payload },
    )
  },

  async updateCustomField(
    projectId: string,
    fieldId: string,
    payload: unknown,
  ): Promise<CustomField> {
    return request<CustomField>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/custom-fields/${encodeURIComponent(fieldId)}`,
      { method: 'PUT', body: payload },
    )
  },

  async deleteCustomField(projectId: string, fieldId: string, purge = false): Promise<void> {
    const suffix = purge ? '?purge=true' : ''
    await request<null>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/custom-fields/${encodeURIComponent(fieldId)}${suffix}`,
      { method: 'DELETE' },
    )
  },

  async getWorkItemCustomFields(
    projectId: string,
    itemId: string,
  ): Promise<CustomFieldValue[]> {
    return request<CustomFieldValue[]>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/work-items/${encodeURIComponent(itemId)}/custom-fields`,
    )
  },

  async putWorkItemCustomFields(
    projectId: string,
    itemId: string,
    values: Record<string, unknown>,
  ): Promise<CustomFieldValue[]> {
    return request<CustomFieldValue[]>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/work-items/${encodeURIComponent(itemId)}/custom-fields`,
      { method: 'PUT', body: { values } },
    )
  },

  async listSavedFilters(projectId: string, scope?: string): Promise<SavedFilter[]> {
    const suffix = scope ? `?scope=${encodeURIComponent(scope)}` : ''
    return request<SavedFilter[]>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/saved-filters${suffix}`,
    )
  },

  async createSavedFilter(projectId: string, payload: unknown): Promise<SavedFilter> {
    return request<SavedFilter>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/saved-filters`,
      { method: 'POST', body: payload },
    )
  },

  async updateSavedFilter(
    projectId: string,
    filterId: string,
    payload: unknown,
    revision: number,
  ): Promise<SavedFilter> {
    return request<SavedFilter>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/saved-filters/${encodeURIComponent(filterId)}`,
      { method: 'PUT', body: payload, headers: ifMatch(revision) },
    )
  },

  async deleteSavedFilter(projectId: string, filterId: string): Promise<void> {
    await request<null>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/saved-filters/${encodeURIComponent(filterId)}`,
      { method: 'DELETE' },
    )
  },

  async createSprint(projectId: string, payload: unknown): Promise<RevisionedResult> {
    return request<RevisionedResult>(`/api/v1/projects/${encodeURIComponent(projectId)}/sprints`, {
      method: 'POST',
      body: payload,
    })
  },

  async updateSprint(
    projectId: string,
    sprintId: string,
    payload: unknown,
    revision: number,
  ): Promise<RevisionedResult> {
    return request<RevisionedResult>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/sprints/${encodeURIComponent(sprintId)}`,
      { method: 'PUT', body: payload, headers: ifMatch(revision) },
    )
  },

  async startSprint(projectId: string, sprintId: string, revision: number): Promise<RevisionedResult> {
    return request<RevisionedResult>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/sprints/${encodeURIComponent(sprintId)}/start`,
      { method: 'POST', body: {}, headers: ifMatch(revision) },
    )
  },

  async getSprintMetrics(
    projectId: string,
    sprintId: string,
    timeZone?: string,
  ): Promise<SprintMetrics> {
    const query = timeZone ? `?time_zone=${encodeURIComponent(timeZone)}` : ''
    return request<SprintMetrics>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/sprints/${encodeURIComponent(sprintId)}/metrics${query}`,
    )
  },

  async previewSprintClose(
    projectId: string,
    sprintId: string,
    policy: string,
    nextSprintId?: string | null,
  ): Promise<SprintClosePreview> {
    const params = new URLSearchParams({ policy })
    if (nextSprintId) params.set('next_sprint_id', nextSprintId)
    return request<SprintClosePreview>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/sprints/${encodeURIComponent(sprintId)}/close-preview?${params.toString()}`,
    )
  },

  async closeSprint(
    projectId: string,
    sprintId: string,
    payload: { policy: string; next_sprint_id?: string | null; note?: string },
    revision: number,
  ): Promise<RevisionedResult> {
    return request<RevisionedResult>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/sprints/${encodeURIComponent(sprintId)}/close`,
      { method: 'POST', body: payload, headers: ifMatch(revision) },
    )
  },

  async createRelease(projectId: string, payload: unknown): Promise<RevisionedResult> {
    return request<RevisionedResult>(`/api/v1/projects/${encodeURIComponent(projectId)}/releases`, {
      method: 'POST',
      body: payload,
    })
  },

  async updateRelease(
    projectId: string,
    releaseId: string,
    payload: unknown,
    revision: number,
  ): Promise<RevisionedResult> {
    return request<RevisionedResult>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/releases/${encodeURIComponent(releaseId)}`,
      { method: 'PUT', body: payload, headers: ifMatch(revision) },
    )
  },

  async freezeRelease(
    projectId: string,
    releaseId: string,
    reason: string,
    revision: number,
  ): Promise<RevisionedResult> {
    return request<RevisionedResult>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/releases/${encodeURIComponent(releaseId)}/freeze`,
      { method: 'POST', body: { reason }, headers: ifMatch(revision) },
    )
  },

  async unfreezeRelease(projectId: string, releaseId: string, revision: number): Promise<RevisionedResult> {
    return request<RevisionedResult>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/releases/${encodeURIComponent(releaseId)}/freeze`,
      { method: 'DELETE', headers: ifMatch(revision) },
    )
  },

  async listReleaseExceptions(projectId: string, releaseId: string): Promise<ReleaseScopeException[]> {
    const result = await request<{ exceptions: ReleaseScopeException[] }>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/releases/${encodeURIComponent(releaseId)}/exceptions`,
    )
    return result.exceptions
  },

  async createReleaseException(
    projectId: string,
    releaseId: string,
    payload: { entity_type: string; entity_id?: string | null; reason: string },
  ): Promise<ReleaseScopeException> {
    return request<ReleaseScopeException>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/releases/${encodeURIComponent(releaseId)}/exceptions`,
      { method: 'POST', body: payload },
    )
  },

  async signOffRelease(
    projectId: string,
    releaseId: string,
    evidence: string,
    revision: number,
  ): Promise<RevisionedResult> {
    return request<RevisionedResult>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/releases/${encodeURIComponent(releaseId)}/sign-off`,
      { method: 'POST', body: { evidence }, headers: ifMatch(revision) },
    )
  },

  async createTestPlan(projectId: string, payload: unknown): Promise<RevisionedResult> {
    return request<RevisionedResult>(`/api/v1/projects/${encodeURIComponent(projectId)}/test-plans`, {
      method: 'POST',
      body: payload,
    })
  },

  async updateTestPlan(
    projectId: string,
    planId: string,
    payload: unknown,
    revision: number,
  ): Promise<RevisionedResult> {
    return request<RevisionedResult>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/test-plans/${encodeURIComponent(planId)}`,
      { method: 'PUT', body: payload, headers: ifMatch(revision) },
    )
  },

  async createTestSuite(
    projectId: string,
    planId: string,
    payload: unknown,
  ): Promise<RevisionedResult & { plan_id: string; position: number }> {
    return request<RevisionedResult & { plan_id: string; position: number }>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/test-plans/${encodeURIComponent(planId)}/suites`,
      { method: 'POST', body: payload },
    )
  },

  async updateTestSuite(
    projectId: string,
    planId: string,
    suiteId: string,
    payload: unknown,
    revision: number,
  ): Promise<RevisionedResult & { plan_id: string }> {
    return request<RevisionedResult & { plan_id: string }>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/test-plans/${encodeURIComponent(planId)}/suites/${encodeURIComponent(suiteId)}`,
      { method: 'PUT', body: payload, headers: ifMatch(revision) },
    )
  },

  async reorderTestSuites(
    projectId: string,
    planId: string,
    suiteIds: string[],
    revision: number,
  ): Promise<RevisionedResult> {
    return request<RevisionedResult>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/test-plans/${encodeURIComponent(planId)}/suite-order`,
      { method: 'PUT', body: { suite_ids: suiteIds }, headers: ifMatch(revision) },
    )
  },

  async addTestSuiteCases(
    projectId: string,
    planId: string,
    suiteId: string,
    payload: unknown,
    revision: number,
  ): Promise<RevisionedResult & { added: number; skipped: number; requested: number }> {
    return request<RevisionedResult & { added: number; skipped: number; requested: number }>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/test-plans/${encodeURIComponent(planId)}/suites/${encodeURIComponent(suiteId)}/cases`,
      { method: 'POST', body: payload, headers: ifMatch(revision) },
    )
  },

  async removeTestSuiteCase(
    projectId: string,
    planId: string,
    suiteId: string,
    caseId: string,
    revision: number,
  ): Promise<RevisionedResult & { removed: string }> {
    return request<RevisionedResult & { removed: string }>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/test-plans/${encodeURIComponent(planId)}/suites/${encodeURIComponent(suiteId)}/cases/${encodeURIComponent(caseId)}`,
      { method: 'DELETE', headers: ifMatch(revision) },
    )
  },

  async createTestCase(projectId: string, payload: unknown): Promise<RevisionedResult> {
    return request<RevisionedResult>(`/api/v1/projects/${encodeURIComponent(projectId)}/test-cases`, {
      method: 'POST',
      body: payload,
    })
  },

  async updateTestCase(
    projectId: string,
    caseId: string,
    payload: unknown,
    revision: number,
  ): Promise<RevisionedResult> {
    return request<RevisionedResult>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/test-cases/${encodeURIComponent(caseId)}`,
      { method: 'PUT', body: payload, headers: ifMatch(revision) },
    )
  },

  async deleteTestCase(
    projectId: string,
    caseId: string,
    revision: number,
  ): Promise<RevisionedResult> {
    return request<RevisionedResult>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/test-cases/${encodeURIComponent(caseId)}`,
      { method: 'DELETE', headers: ifMatch(revision) },
    )
  },

  async listTestCaseVersions(projectId: string, caseId: string): Promise<TestCaseVersionList> {
    return request<TestCaseVersionList>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/test-cases/${encodeURIComponent(caseId)}/versions`,
    )
  },

  async exportTestCases(projectId: string): Promise<unknown> {
    return request<unknown>(`/api/v1/projects/${encodeURIComponent(projectId)}/test-cases/export`)
  },

  async importTestCases(projectId: string, payload: unknown): Promise<{ imported: number }> {
    return request<{ imported: number }>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/test-cases/import`,
      { method: 'POST', body: payload },
    )
  },

  async createSharedStep(projectId: string, payload: unknown): Promise<RevisionedResult> {
    return request<RevisionedResult>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/test-shared-steps`,
      { method: 'POST', body: payload },
    )
  },

  async updateSharedStep(
    projectId: string,
    sharedStepId: string,
    payload: unknown,
    revision: number,
  ): Promise<RevisionedResult> {
    return request<RevisionedResult>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/test-shared-steps/${encodeURIComponent(sharedStepId)}`,
      { method: 'PUT', body: payload, headers: ifMatch(revision) },
    )
  },

  async deleteSharedStep(
    projectId: string,
    sharedStepId: string,
    revision: number,
  ): Promise<RevisionedResult> {
    return request<RevisionedResult>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/test-shared-steps/${encodeURIComponent(sharedStepId)}`,
      { method: 'DELETE', headers: ifMatch(revision) },
    )
  },

  async createTestRun(projectId: string, payload: unknown): Promise<RevisionedResult> {
    return request<RevisionedResult>(`/api/v1/projects/${encodeURIComponent(projectId)}/test-runs`, {
      method: 'POST',
      body: payload,
    })
  },

  async patchTestResult(
    projectId: string,
    runId: string,
    resultId: string,
    payload: unknown,
  ): Promise<{ id: string; status: string }> {
    return request<{ id: string; status: string }>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/test-runs/${encodeURIComponent(runId)}/results/${encodeURIComponent(resultId)}`,
      { method: 'PATCH', body: payload },
    )
  },

  async patchTestStepResult(
    projectId: string,
    runId: string,
    resultId: string,
    stepResultId: string,
    payload: unknown,
  ): Promise<{ id: string; status: string }> {
    return request<{ id: string; status: string }>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/test-runs/${encodeURIComponent(runId)}/results/${encodeURIComponent(resultId)}/steps/${encodeURIComponent(stepResultId)}`,
      { method: 'PATCH', body: payload },
    )
  },

  async finishTestRun(
    projectId: string,
    runId: string,
    force = false,
  ): Promise<TestRunFinishResult> {
    return request<TestRunFinishResult>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/test-runs/${encodeURIComponent(runId)}/finish`,
      { method: 'POST', body: { force } },
    )
  },

  async uploadTestStepEvidence(
    projectId: string,
    runId: string,
    resultId: string,
    stepResultId: string,
    file: File,
  ): Promise<TestStepEvidence> {
    const form = new FormData()
    form.append('file', file)
    return request<TestStepEvidence>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/test-runs/${encodeURIComponent(runId)}/results/${encodeURIComponent(resultId)}/steps/${encodeURIComponent(stepResultId)}/evidence`,
      { method: 'POST', body: form, timeoutMs: 60_000 },
    )
  },

  async createBugFromResult(
    projectId: string,
    runId: string,
    resultId: string,
    payload: BugCreateInput,
  ): Promise<BugCreateResult> {
    return request<BugCreateResult>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/test-runs/${encodeURIComponent(runId)}/results/${encodeURIComponent(resultId)}/bug`,
      { method: 'POST', body: payload },
    )
  },

  async bulkCreateBugsFromRun(
    projectId: string,
    runId: string,
    payload: { result_ids: string[]; force?: boolean },
  ): Promise<BulkBugResult> {
    return request<BulkBugResult>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/test-runs/${encodeURIComponent(runId)}/bugs`,
      { method: 'POST', body: payload },
    )
  },

  async createRepository(projectId: string, payload: unknown): Promise<{ id: string }> {
    return request<{ id: string }>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/repositories`,
      { method: 'POST', body: payload },
    )
  },

  async getRepositoryTree(
    projectId: string,
    repoId: string,
    ref = '',
    path = '',
    options: { offset?: number; limit?: number; q?: string } = {},
  ): Promise<RepositoryTreeResponse> {
    const params = new URLSearchParams()
    if (ref) params.set('ref', ref)
    if (path) params.set('path', path)
    if (options.offset !== undefined) params.set('offset', String(options.offset))
    if (options.limit !== undefined) params.set('limit', String(options.limit))
    if (options.q) params.set('q', options.q)
    const query = params.toString()
    return request<RepositoryTreeResponse>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/repositories/${encodeURIComponent(repoId)}/tree${query ? `?${query}` : ''}`,
    )
  },

  async getRepositoryFile(
    projectId: string,
    repoId: string,
    ref: string,
    path: string,
  ): Promise<RepositoryFile> {
    const params = new URLSearchParams({ path })
    if (ref) params.set('ref', ref)
    return request<RepositoryFile>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/repositories/${encodeURIComponent(repoId)}/blob?${params.toString()}`,
    )
  },

  async getRepositoryBlame(
    projectId: string,
    repoId: string,
    ref: string,
    path: string,
  ): Promise<RepositoryBlameResponse> {
    const params = new URLSearchParams({ path })
    if (ref) params.set('ref', ref)
    return request<RepositoryBlameResponse>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/repositories/${encodeURIComponent(repoId)}/blame?${params.toString()}`,
      { timeoutMs: 60_000 },
    )
  },

  async getProjectCodeSearch(
    projectId: string,
    params: CodeSearchQuery = {},
  ): Promise<CodeSearchResponse> {
    const query = codeSearchQueryString(params)
    return request<CodeSearchResponse>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/code-search${query ? `?${query}` : ''}`,
      { timeoutMs: 15_000 },
    )
  },

  async getRepositoryCodeSearch(
    projectId: string,
    repoId: string,
    params: CodeSearchQuery = {},
  ): Promise<CodeSearchResponse> {
    const query = codeSearchQueryString(params)
    return request<CodeSearchResponse>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/repositories/${encodeURIComponent(repoId)}/code-search${query ? `?${query}` : ''}`,
      { timeoutMs: 15_000 },
    )
  },

  async indexRepositoryCodeSearch(
    projectId: string,
    repoId: string,
    branch = '',
  ): Promise<CodeSearchIndexStatus> {
    return request<CodeSearchIndexStatus>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/repositories/${encodeURIComponent(repoId)}/code-search/index`,
      { method: 'POST', body: branch ? { branch } : {}, timeoutMs: 45_000 },
    )
  },

  async downloadRepositoryRaw(
    projectId: string,
    repoId: string,
    ref: string,
    path: string,
  ): Promise<{ blob: Blob; filename: string; contentType: string }> {
    const params = new URLSearchParams({ path })
    if (ref) params.set('ref', ref)
    const response = await fetchBinary(
      `/api/v1/projects/${encodeURIComponent(projectId)}/repositories/${encodeURIComponent(repoId)}/raw?${params.toString()}`,
    )
    const disposition = response.headers.get('content-disposition') ?? ''
    const fallback = path.split('/').pop() || 'download'
    return {
      blob: await response.blob(),
      filename: attachmentFilename(disposition, fallback),
      contentType: response.headers.get('content-type') ?? 'application/octet-stream',
    }
  },

  async listRepositories(
    projectId: string,
    page = 1,
    limit = 50,
  ): Promise<RepositoryListResponse> {
    const params = new URLSearchParams({ page: String(page), limit: String(limit) })
    return request<RepositoryListResponse>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/repositories?${params.toString()}`,
    )
  },

  async syncRepository(
    projectId: string,
    repoId: string,
  ): Promise<RepositorySyncResult> {
    return request<RepositorySyncResult>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/repositories/${encodeURIComponent(repoId)}/sync`,
      { method: 'POST', timeoutMs: 30_000 },
    )
  },

  async getRepositoryCommits(
    projectId: string,
    repoId: string,
    ref = '',
    page = 1,
    limit = 30,
    path = '',
  ): Promise<RepositoryCommitPage> {
    const params = new URLSearchParams({ page: String(page), limit: String(limit) })
    if (ref) params.set('ref', ref)
    if (path) params.set('path', path)
    return request<RepositoryCommitPage>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/repositories/${encodeURIComponent(repoId)}/commits?${params.toString()}`,
    )
  },

  async getRepositoryBranches(
    projectId: string,
    repoId: string,
    page = 1,
    limit = 50,
  ): Promise<RepositoryBranchPage> {
    const params = new URLSearchParams({ page: String(page), limit: String(limit) })
    return request<RepositoryBranchPage>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/repositories/${encodeURIComponent(repoId)}/branches?${params.toString()}`,
    )
  },

  async getRepositoryTags(
    projectId: string,
    repoId: string,
    page = 1,
    limit = 50,
  ): Promise<RepositoryTagPage> {
    const params = new URLSearchParams({ page: String(page), limit: String(limit) })
    return request<RepositoryTagPage>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/repositories/${encodeURIComponent(repoId)}/tags?${params.toString()}`,
    )
  },

  async listPullRequests(
    projectId: string,
    params: {
      repository_id?: string
      state?: string
      author?: string
      reviewer?: string
      label?: string
      page?: number
      limit?: number
    } = {},
  ): Promise<PullRequestListResponse> {
    const query = new URLSearchParams()
    for (const key of ['repository_id', 'state', 'author', 'reviewer', 'label'] as const) {
      const value = params[key]
      if (value) query.set(key, value)
    }
    query.set('page', String(params.page ?? 1))
    query.set('limit', String(params.limit ?? 20))
    return request<PullRequestListResponse>(`${pullRequestPath(projectId)}?${query}`, { timeoutMs: 60_000 })
  },

  async getPullRequest(projectId: string, prId: string): Promise<PullRequestDetailResponse> {
    return request<PullRequestDetailResponse>(pullRequestPath(projectId, prId), { timeoutMs: 60_000 })
  },

  async getPullRequestCommits(
    projectId: string,
    prId: string,
    page = 1,
    limit = 30,
  ): Promise<PullRequestCommitsResponse> {
    return request<PullRequestCommitsResponse>(
      `${pullRequestPath(projectId, prId)}/commits?page=${page}&limit=${limit}`,
    )
  },

  async getPullRequestChecks(projectId: string, prId: string): Promise<PullRequestChecksResponse> {
    return request<PullRequestChecksResponse>(`${pullRequestPath(projectId, prId)}/checks`, {
      timeoutMs: 60_000,
    })
  },

  async getPullRequestFiles(
    projectId: string,
    prId: string,
    page = 1,
    limit = 50,
  ): Promise<PullRequestFileListResponse> {
    return request<PullRequestFileListResponse>(
      `${pullRequestPath(projectId, prId)}/files?page=${page}&limit=${limit}`,
      { timeoutMs: 60_000 },
    )
  },

  async getPullRequestJobLogs(
    projectId: string,
    prId: string,
    jobId: string,
  ): Promise<string> {
    const response = await fetchBinary(
      `${pullRequestPath(projectId, prId)}/checks/${encodeURIComponent(jobId)}/logs`,
    )
    return response.text()
  },

  async submitPullRequestReview(
    projectId: string,
    prId: string,
    payload: { state: string; body?: string },
  ): Promise<PullRequestReview> {
    return request<PullRequestReview>(`${pullRequestPath(projectId, prId)}/reviews`, {
      method: 'POST',
      body: payload,
    })
  },

  async dismissPullRequestReview(
    projectId: string,
    prId: string,
    reviewId: string,
    reason = '',
  ): Promise<PullRequestReview> {
    return request<PullRequestReview>(
      `${pullRequestPath(projectId, prId)}/reviews/${encodeURIComponent(reviewId)}/dismiss`,
      { method: 'POST', body: { reason } },
    )
  },

  async createPullRequestReviewThread(
    projectId: string,
    prId: string,
    payload: { path: string; line?: number; commit_sha?: string; body: string; suggestion?: string },
  ): Promise<PullRequestReviewThread> {
    return request<PullRequestReviewThread>(`${pullRequestPath(projectId, prId)}/threads`, {
      method: 'POST',
      body: payload,
    })
  },

  async addPullRequestReviewComment(
    projectId: string,
    prId: string,
    threadId: string,
    body: string,
    suggestion = '',
  ): Promise<PullRequestReviewComment> {
    return request<PullRequestReviewComment>(
      `${pullRequestPath(projectId, prId)}/threads/${encodeURIComponent(threadId)}/comments`,
      { method: 'POST', body: suggestion ? { body, suggestion } : { body } },
    )
  },

  async updatePullRequestReviewThread(
    projectId: string,
    prId: string,
    threadId: string,
    resolved: boolean,
  ): Promise<PullRequestReviewThread> {
    return request<PullRequestReviewThread>(
      `${pullRequestPath(projectId, prId)}/threads/${encodeURIComponent(threadId)}`,
      { method: 'PATCH', body: { resolved } },
    )
  },

  async listReviewTeams(projectId: string): Promise<ReviewTeamListResponse> {
    return request<ReviewTeamListResponse>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/review-teams`,
    )
  },

  async createReviewTeam(projectId: string, payload: ReviewTeamInput): Promise<ReviewTeam> {
    return request<ReviewTeam>(`/api/v1/projects/${encodeURIComponent(projectId)}/review-teams`, {
      method: 'POST',
      body: payload,
    })
  },

  async updateReviewTeam(
    projectId: string,
    teamId: string,
    payload: ReviewTeamInput,
  ): Promise<ReviewTeam> {
    return request<ReviewTeam>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/review-teams/${encodeURIComponent(teamId)}`,
      { method: 'PUT', body: payload },
    )
  },

  async deleteReviewTeam(projectId: string, teamId: string): Promise<void> {
    await request<null>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/review-teams/${encodeURIComponent(teamId)}`,
      { method: 'DELETE' },
    )
  },

  async getReviewQueue(projectId: string): Promise<ReviewQueueResponse> {
    return request<ReviewQueueResponse>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/review-queue`,
    )
  },

  async addPullRequestReviewers(
    projectId: string,
    prId: string,
    payload: ReviewerAssignmentInput,
  ): Promise<ReviewerAssignmentResponse> {
    return request<ReviewerAssignmentResponse>(
      `${pullRequestPath(projectId, prId)}/reviewers`,
      { method: 'POST', body: payload },
    )
  },

  async removePullRequestReviewer(
    projectId: string,
    prId: string,
    login: string,
  ): Promise<void> {
    await request<null>(
      `${pullRequestPath(projectId, prId)}/reviewers/${encodeURIComponent(login)}`,
      { method: 'DELETE' },
    )
  },

  async removePullRequestReviewerTeam(
    projectId: string,
    prId: string,
    team: string,
  ): Promise<void> {
    await request<null>(
      `${pullRequestPath(projectId, prId)}/reviewer-teams/${encodeURIComponent(team)}`,
      { method: 'DELETE' },
    )
  },

  async provisionRepository(
    projectId: string,
    repoId: string,
  ): Promise<{ id: string; name: string; status: string }> {
    return request<{ id: string; name: string; status: string }>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/repositories/${encodeURIComponent(repoId)}/provision`,
      { method: 'POST', timeoutMs: 30_000 },
    )
  },

  async createBranch(projectId: string, payload: unknown): Promise<{ id: string }> {
    return request<{ id: string }>(`/api/v1/projects/${encodeURIComponent(projectId)}/branches`, {
      method: 'POST',
      body: payload,
    })
  },

  async createPullRequest(projectId: string, payload: unknown): Promise<{ id: string; number: number; html_url: string }> {
    return request<{ id: string; number: number; html_url: string }>(pullRequestPath(projectId), {
      method: 'POST',
      body: payload,
      timeoutMs: 30_000,
    })
  },

  async updatePullRequest(
    projectId: string,
    prId: string,
    payload: unknown,
  ): Promise<{ id: string; status: string; build_id?: string | null }> {
    return request<{ id: string; status: string; build_id?: string | null }>(
      pullRequestPath(projectId, prId),
      { method: 'PUT', body: payload },
    )
  },

  async mergePullRequest(
    projectId: string,
    prId: string,
    mergeSHAOrOptions: string | MergePullRequestOptions = '',
    extra: MergePullRequestOptions = {},
  ): Promise<MergePullRequestResult> {
    const payload: MergePullRequestOptions = {
      ...(typeof mergeSHAOrOptions === 'string'
        ? mergeSHAOrOptions
          ? { merge_commit_sha: mergeSHAOrOptions }
          : {}
        : mergeSHAOrOptions),
      ...extra,
    }
    if (!payload.merge_commit_sha?.trim()) delete payload.merge_commit_sha
    if (!payload.commit_message?.trim()) delete payload.commit_message
    return request<MergePullRequestResult>(
      `${pullRequestPath(projectId, prId)}/merge`,
      { method: 'POST', body: payload, timeoutMs: 30_000 },
    )
  },

  async createEnvironment(projectId: string, payload: unknown): Promise<{ id: string }> {
    return request<{ id: string }>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/environments`,
      { method: 'POST', body: payload },
    )
  },

  async updateEnvironmentApprovalPolicy(
    projectId: string,
    envId: string,
    payload: { requires_approval: boolean; required_approvals: number; approver_roles: string[]; allow_self_approval: boolean },
  ): Promise<unknown> {
    return request(
      `/api/v1/projects/${encodeURIComponent(projectId)}/environments/${encodeURIComponent(envId)}/approval-policy`,
      { method: 'PUT', body: payload },
    )
  },

  async createFreezeWindow(projectId: string, payload: unknown): Promise<unknown> {
    return request(`/api/v1/projects/${encodeURIComponent(projectId)}/freeze-windows`, {
      method: 'POST',
      body: payload,
    })
  },

  async deleteFreezeWindow(projectId: string, windowId: string): Promise<{ id: string }> {
    return request(
      `/api/v1/projects/${encodeURIComponent(projectId)}/freeze-windows/${encodeURIComponent(windowId)}`,
      { method: 'DELETE' },
    )
  },

  async createPromotion(projectId: string, payload: unknown): Promise<unknown> {
    return request(`/api/v1/projects/${encodeURIComponent(projectId)}/promotions`, {
      method: 'POST',
      body: payload,
    })
  },

  async approvePromotion(projectId: string, promotionId: string, payload: { decision: string; comment?: string }): Promise<unknown> {
    return request(
      `/api/v1/projects/${encodeURIComponent(projectId)}/promotions/${encodeURIComponent(promotionId)}/approvals`,
      { method: 'POST', body: payload },
    )
  },

  async createPromotionFreezeException(projectId: string, promotionId: string, payload: { reason: string }): Promise<unknown> {
    return request(
      `/api/v1/projects/${encodeURIComponent(projectId)}/promotions/${encodeURIComponent(promotionId)}/freeze-exception`,
      { method: 'POST', body: payload },
    )
  },

  async executePromotion(projectId: string, promotionId: string): Promise<unknown> {
    return request(
      `/api/v1/projects/${encodeURIComponent(projectId)}/promotions/${encodeURIComponent(promotionId)}/execute`,
      { method: 'POST', body: {} },
    )
  },

  async rollbackDeployment(projectId: string, deploymentId: string, payload: { reason: string; target_deployment_id?: string | null }): Promise<unknown> {
    return request(
      `/api/v1/projects/${encodeURIComponent(projectId)}/deployments/${encodeURIComponent(deploymentId)}/rollback`,
      { method: 'POST', body: payload },
    )
  },

  async createLink(projectId: string, payload: unknown): Promise<{ id: string }> {
    return request<{ id: string }>(`/api/v1/projects/${encodeURIComponent(projectId)}/links`, {
      method: 'POST',
      body: payload,
    })
  },

  async deleteLink(projectId: string, linkId: string): Promise<{ id: string }> {
    return request<{ id: string }>(
      `/api/v1/projects/${encodeURIComponent(projectId)}/links/${encodeURIComponent(linkId)}`,
      { method: 'DELETE' },
    )
  },
}
