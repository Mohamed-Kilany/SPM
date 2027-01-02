<script setup lang="ts">
import { computed, onMounted, reactive, ref, watch, type Ref } from 'vue'
import AppIcon from '../AppIcon.vue'
import BaseModal from '../BaseModal.vue'
import EmptyState from './EmptyState.vue'
import StatusPill from './StatusPill.vue'
import { api } from '../../api/client'
import { useWorkspaceStore } from '../../stores/workspaceStore'
import { formatDateTime, shortId, timeAgo } from '../../lib/format'
import { parseUnifiedDiff, splitDiffRows } from '../../lib/diff'
import type {
  PullRequest,
  PullRequestCheck,
  PullRequestChecksResponse,
  PullRequestCommit,
  PullRequestCommitsResponse,
  PullRequestDetailResponse,
  PullRequestFile,
  PullRequestFileListResponse,
  PullRequestLabel,
  PullRequestListResponse,
  PullRequestReview,
  PullRequestReviewThread,
  PullRequestTimelineEvent,
  ReviewQueueItem,
  ReviewQueueResponse,
  ReviewTeam,
  ReviewTeamListResponse,
} from '../../types/workspace'

const props = withDefaults(
  defineProps<{
    projectId: string
    repositoryId?: string
    refreshKey?: number
    canMerge?: boolean
    canReview?: boolean
  }>(),
  {
    repositoryId: '',
    refreshKey: 0,
    canMerge: false,
    canReview: false,
  },
)

const emit = defineEmits<{
  (event: 'merge', pr: PullRequest): void
  (event: 'open-work-item', id: string): void
  (event: 'open-commit', sha: string): void
}>()

const store = useWorkspaceStore()

type DetailTab = 'conversation' | 'commits' | 'checks' | 'files'
type DiffMode = 'unified' | 'split'

const PAGE_SIZE = 20
const COMMIT_PAGE_SIZE = 30
const FILE_PAGE_SIZE = 50

const filters = reactive({
  state: 'all',
  author: '',
  reviewer: '',
  label: '',
})
const page = ref(1)
const pullRequests = ref<PullRequest[]>([])
const availableLabels = ref<PullRequestLabel[]>([])
const listHasMore = ref(false)
const listLoading = ref(false)
const listError = ref('')
const listSource = ref('')
const listWarnings = ref<string[]>([])

const selectedPr = ref<PullRequest | null>(null)
const detailTab = ref<DetailTab>('conversation')
const detail = ref<PullRequestDetailResponse | null>(null)
const detailLoading = ref(false)
const detailError = ref('')

const commits = ref<PullRequestCommit[]>([])
const commitsPage = ref(1)
const commitsHasMore = ref(false)
const commitsLoading = ref(false)
const commitsError = ref('')
const commitsLoaded = ref(false)
let commitsReset = true

const checksResponse = ref<PullRequestChecksResponse | null>(null)
const checksLoading = ref(false)
const checksError = ref('')
const checksLoaded = ref(false)
const expandedChecks = ref<Set<string>>(new Set())

const files = ref<PullRequestFile[]>([])
const filesPage = ref(1)
const filesHasMore = ref(false)
const filesLoading = ref(false)
const filesError = ref('')
const filesLoaded = ref(false)
const filesPatchLimited = ref(false)
const filesWarnings = ref<string[]>([])
let filesReset = true

const diffMode = ref<DiffMode>('unified')
const collapsedFiles = ref<Set<string>>(new Set())
const viewedFiles = ref<Set<string>>(new Set())

const logOpen = ref(false)
const logLoading = ref(false)
const logError = ref('')
const logText = ref('')
const logTitle = ref('Check job log')

const reviewState = ref('approved')
const reviewBody = ref('')
const reviewBusy = ref(false)
const reviewError = ref('')
const dismissingId = ref('')
const threadOpen = ref(false)
const threadPath = ref('')
const threadLine = ref<number | string>(0)
const threadBody = ref('')
const threadSuggestion = ref('')
const threadBusy = ref(false)
const threadError = ref('')
const replyByThread = reactive<Record<string, string>>({})
const replySuggestionByThread = reactive<Record<string, string>>({})
const replyBusy = ref('')

const reviewQueue = ref<ReviewQueueItem[]>([])
const queueLoading = ref(false)
const queueError = ref('')
const reviewTeams = ref<ReviewTeam[]>([])
const teamsLoading = ref(false)
const teamsError = ref('')
const teamsOpen = ref(false)
const teamForm = reactive({ name: '', slug: '', members: '' })
const teamBusy = ref(false)
const teamError = ref('')
const reviewerInput = ref('')
const selectedTeamSlug = ref('')
const assignBusy = ref(false)
const assignError = ref('')

// Shared stale-response guard for tab/list fetches. Each call invalidates the
// previous request so a fast filter or tab switch never paints old data.
function trackedLoader<T>(
  loading: Ref<boolean>,
  error: Ref<string>,
  fallback: string,
  apply: (value: T) => void,
  onError?: () => void,
) {
  let generation = 0
  return {
    load(run: () => Promise<T>): void {
      const current = ++generation
      loading.value = true
      error.value = ''
      run()
        .then((value) => {
          if (current === generation) apply(value)
        })
        .catch((cause) => {
          if (current !== generation) return
          error.value = cause instanceof Error ? cause.message : fallback
          onError?.()
        })
        .finally(() => {
          if (current === generation) loading.value = false
        })
    },
    cancel(): void {
      generation += 1
    },
  }
}

const listLoader = trackedLoader<PullRequestListResponse>(
  listLoading,
  listError,
  'Failed to load pull requests',
  (response) => {
    pullRequests.value = response.pull_requests ?? []
    availableLabels.value = response.available_labels ?? []
    listHasMore.value = Boolean(response.has_more)
    listSource.value = response.source || ''
    listWarnings.value = response.warnings ?? []
  },
  () => {
    pullRequests.value = []
    listHasMore.value = false
  },
)
const detailLoader = trackedLoader<PullRequestDetailResponse>(
  detailLoading,
  detailError,
  'Failed to load pull request',
  (response) => {
    detail.value = response
    selectedPr.value = response.pull_request
  },
)
const commitsLoader = trackedLoader<PullRequestCommitsResponse>(
  commitsLoading,
  commitsError,
  'Failed to load commits',
  (response) => {
    commits.value = commitsReset ? response.commits ?? [] : [...commits.value, ...(response.commits ?? [])]
    commitsHasMore.value = Boolean(response.has_more)
    commitsLoaded.value = true
  },
)
const checksLoader = trackedLoader<PullRequestChecksResponse>(
  checksLoading,
  checksError,
  'Failed to load checks',
  (response) => {
    checksResponse.value = response
    checksLoaded.value = true
  },
)
const filesLoader = trackedLoader<PullRequestFileListResponse>(
  filesLoading,
  filesError,
  'Failed to load changed files',
  (response) => {
    files.value = filesReset ? response.files ?? [] : [...files.value, ...(response.files ?? [])]
    filesHasMore.value = Boolean(response.has_more)
    filesPatchLimited.value = Boolean(response.patch_limited)
    filesWarnings.value = response.warnings ?? []
    filesLoaded.value = true
  },
)
const queueLoader = trackedLoader<ReviewQueueResponse>(
  queueLoading,
  queueError,
  'Failed to load review queue',
  (response) => {
    reviewQueue.value = response.items ?? []
  },
  () => {
    reviewQueue.value = []
  },
)
const teamsLoader = trackedLoader<ReviewTeamListResponse>(
  teamsLoading,
  teamsError,
  'Failed to load review teams',
  (response) => {
    reviewTeams.value = response.teams ?? []
  },
  () => {
    reviewTeams.value = []
  },
)

const workItemByID = computed(() => {
  const map = new Map<string, (typeof store.workItems)[number]>()
  for (const item of store.workItems) map.set(item.id, item)
  return map
})

const activePr = computed(() => detail.value?.pull_request ?? selectedPr.value)
const timeline = computed(() => detail.value?.timeline ?? [])
const detailWarnings = computed(() => detail.value?.warnings ?? [])
const reviews = computed(() => detail.value?.reviews ?? [])
const reviewThreads = computed(() => detail.value?.review_threads ?? [])
const mergeBox = computed(() => detail.value?.merge_box ?? null)
const mergeBoxAllowedMethods = computed(() => mergeBox.value?.allowed_merge_methods ?? [])
const mergeBoxDefaultMethod = computed(
  () => mergeBox.value?.default_merge_method ?? mergeBoxAllowedMethods.value[0] ?? 'merge',
)
const mergeBlockReason = computed(() => {
  const box = mergeBox.value
  if (!box?.blocked) return ''
  return box.reasons?.length ? box.reasons.join('; ') : 'Merge policy is not satisfied'
})

const checks = computed(() => checksResponse.value?.checks ?? [])
const requiredCheckCount = computed(() => checks.value.filter((check) => check.required).length)
const optionalCheckCount = computed(() => checks.value.filter((check) => !check.required).length)
const failingCheckCount = computed(
  () => checks.value.filter((check) => isFailingStatus(check.status) || check.status === 'missing').length,
)
const detailTabs = computed<Array<{ id: DetailTab; label: string; count: number | string }>>(() => [
  { id: 'conversation', label: 'Conversation', count: timeline.value.length },
  { id: 'commits', label: 'Commits', count: commits.value.length },
  { id: 'checks', label: 'Checks', count: checksResponse.value ? checks.value.length : '·' },
  { id: 'files', label: 'Files changed', count: filesLoaded.value ? files.value.length : '·' },
])

const parsedDiffs = computed(() => {
  const map = new Map<string, ReturnType<typeof parseUnifiedDiff>>()
  for (const file of files.value) {
    map.set(file.filename, parseUnifiedDiff(file.patch || ''))
  }
  return map
})

function linkedItem(id: string | null | undefined): string {
  if (!id) return ''
  return workItemByID.value.get(id)?.key ?? shortId(id, 8)
}

function sourceBranchName(pr: PullRequest): string {
  if (pr.source_branch) return pr.source_branch
  if (pr.source_branch_id) {
    const branch = store.branches.find((entry) => entry.id === pr.source_branch_id)
    if (branch?.name) return branch.name
  }
  return 'source'
}

function storageKey(kind: 'viewed' | 'collapsed', prId: string): string {
  return `spm.pr.${kind}:${props.projectId}:${prId}`
}

function readStoredSet(key: string): Set<string> {
  try {
    if (typeof window === 'undefined' || !window.localStorage) return new Set()
    const raw = window.localStorage.getItem(key)
    if (!raw) return new Set()
    const parsed: unknown = JSON.parse(raw)
    if (!Array.isArray(parsed)) return new Set()
    return new Set(parsed.filter((entry): entry is string => typeof entry === 'string'))
  } catch {
    return new Set()
  }
}

function writeStoredSet(key: string, values: Set<string>): void {
  try {
    if (typeof window === 'undefined' || !window.localStorage) return
    window.localStorage.setItem(key, JSON.stringify([...values].sort()))
  } catch {
    // Storage can be disabled or full; viewed/collapsed state is a convenience.
  }
}

function restoreFileFlags(prId: string): void {
  viewedFiles.value = readStoredSet(storageKey('viewed', prId))
  collapsedFiles.value = readStoredSet(storageKey('collapsed', prId))
}

function toggleViewed(filename: string): void {
  const id = selectedPr.value?.id ?? ''
  const next = new Set(viewedFiles.value)
  if (next.has(filename)) next.delete(filename)
  else next.add(filename)
  viewedFiles.value = next
  if (id) writeStoredSet(storageKey('viewed', id), next)
}

function toggleCollapsed(filename: string): void {
  const id = selectedPr.value?.id ?? ''
  const next = new Set(collapsedFiles.value)
  if (next.has(filename)) next.delete(filename)
  else next.add(filename)
  collapsedFiles.value = next
  if (id) writeStoredSet(storageKey('collapsed', id), next)
}

function formatDuration(ms: number | null | undefined): string {
  const value = Number(ms ?? 0)
  if (!Number.isFinite(value) || value <= 0) return '0s'
  if (value < 1000) return `${Math.round(value)}ms`
  const totalSeconds = value / 1000
  if (totalSeconds < 60) return `${totalSeconds.toFixed(totalSeconds < 10 ? 1 : 0)}s`
  const minutes = Math.floor(totalSeconds / 60)
  const seconds = Math.round(totalSeconds % 60)
  return seconds > 0 ? `${minutes}m ${seconds}s` : `${minutes}m`
}

function isFailingStatus(status: string | null | undefined): boolean {
  return ['failure', 'error', 'timed_out', 'cancelled'].includes(String(status ?? ''))
}

const STATUS_LABELS: Record<string, string> = {
  success: 'Passed',
  failure: 'Failed',
  timed_out: 'Timed out',
  cancelled: 'Cancelled',
  skipped: 'Skipped',
  neutral: 'Neutral',
  warning: 'Warning',
  pending: 'Pending',
  queued: 'Queued',
  running: 'Running',
  missing: 'Missing',
}

const STATUS_CLASSES: Record<string, string> = {
  success: 'bg-emerald-50 text-emerald-700 ring-emerald-200',
  failure: 'bg-red-50 text-red-700 ring-red-200',
  timed_out: 'bg-red-50 text-red-700 ring-red-200',
  cancelled: 'bg-red-50 text-red-700 ring-red-200',
  missing: 'bg-orange-50 text-orange-700 ring-orange-200',
  running: 'bg-amber-50 text-amber-700 ring-amber-200',
  queued: 'bg-amber-50 text-amber-700 ring-amber-200',
  pending: 'bg-amber-50 text-amber-700 ring-amber-200',
  skipped: 'bg-slate-100 text-slate-600 ring-slate-200',
  neutral: 'bg-slate-100 text-slate-600 ring-slate-200',
}

function checkStatusLabel(status: string): string {
  return STATUS_LABELS[status] ?? (status ? status.replace(/_/g, ' ') : 'Unknown')
}

function checkStatusClass(status: string): string {
  return STATUS_CLASSES[status] ?? 'bg-sky-50 text-sky-700 ring-sky-200'
}

function checkIcon(status: string): string {
  if (status === 'success') return 'check-circle'
  if (isFailingStatus(status) || status === 'missing') return 'alert'
  return status === 'running' ? 'loader' : 'clock'
}

const TIMELINE_LABELS: Record<string, string> = {
  opened: 'opened this pull request',
  commented: 'commented',
  commits_pushed: 'pushed commits',
  merged: 'merged this pull request',
  closed: 'closed this pull request',
  reopened: 'reopened this pull request',
  renamed: 'changed the title',
  retargeted: 'changed the target branch',
  review_dismissed: 'dismissed a review',
  branch_deleted: 'deleted the branch',
}

function timelineTypeLabel(event: PullRequestTimelineEvent): string {
  switch (event.type) {
    case 'reviewed':
      return event.review_state ? `reviewed (${event.review_state.replace(/_/g, ' ').toLowerCase()})` : 'reviewed'
    case 'review_comment':
      return event.path
        ? `commented on ${event.path}${event.line ? `:${event.line}` : ''}`
        : 'commented on the diff'
    case 'labeled':
      return event.label ? `added label ${event.label}` : 'updated labels'
    case 'assigned':
      return event.assignee_team
        ? `assigned ${event.assignee_team}`
        : `assigned ${event.assignee || 'a reviewer'}`
    case 'review_requested':
      return `requested a review${event.assignee ? ` from ${event.assignee}` : ''}`
    default:
      return TIMELINE_LABELS[event.type] ?? (event.type ? event.type.replace(/_/g, ' ') : 'updated the pull request')
  }
}

function timelineTone(event: PullRequestTimelineEvent): string {
  if (event.type === 'opened') return 'bg-indigo-50 text-indigo-700'
  if (event.type === 'merged' || event.type === 'reviewed') return 'bg-emerald-50 text-emerald-700'
  if (event.type === 'closed' || event.type === 'review_dismissed') return 'bg-red-50 text-red-700'
  if (event.type === 'review_comment') return 'bg-violet-50 text-violet-700'
  if (event.type === 'commits_pushed') return 'bg-sky-50 text-sky-700'
  return 'bg-slate-100 text-slate-600'
}

function actorName(event: PullRequestTimelineEvent): string {
  return event.actor_name || event.actor || 'unknown'
}

function timelineContext(event: PullRequestTimelineEvent): string[] {
  const parts: string[] = []
  if (event.old_title || event.new_title) {
    parts.push(`${event.old_title || '(empty)'} → ${event.new_title || '(empty)'}`)
  }
  if (event.old_ref || event.new_ref) {
    parts.push(`${event.old_ref || '(none)'} → ${event.new_ref || '(none)'}`)
  }
  if (event.ref_issue_number) {
    parts.push(
      `${event.ref_action || 'referenced'} issue #${event.ref_issue_number}${event.ref_issue_title ? ` ${event.ref_issue_title}` : ''}`,
    )
  }
  if (event.review_comment_count) {
    parts.push(`${event.review_comment_count} inline comment${event.review_comment_count === 1 ? '' : 's'}`)
  }
  return parts
}

function loadList(resetPage = true): void {
  if (resetPage) page.value = 1
  listLoader.load(() =>
    api.listPullRequests(props.projectId, {
      repository_id: props.repositoryId || undefined,
      state: filters.state,
      author: filters.author.trim(),
      reviewer: filters.reviewer.trim(),
      label: filters.label,
      page: page.value,
      limit: PAGE_SIZE,
    }),
  )
}

function applyFilters(): void {
  loadList(true)
}

function resetFilters(): void {
  filters.state = 'all'
  filters.author = ''
  filters.reviewer = ''
  filters.label = ''
  loadList(true)
}

function nextPage(): void {
  if (!listHasMore.value || listLoading.value) return
  page.value += 1
  loadList(false)
}

function previousPage(): void {
  if (page.value <= 1 || listLoading.value) return
  page.value -= 1
  loadList(false)
}

function resetDetailCaches(): void {
  detail.value = null
  detailError.value = ''
  commits.value = []
  commitsPage.value = 1
  commitsHasMore.value = false
  commitsLoaded.value = false
  commitsError.value = ''
  checksResponse.value = null
  checksLoaded.value = false
  checksError.value = ''
  expandedChecks.value = new Set()
  files.value = []
  filesPage.value = 1
  filesHasMore.value = false
  filesLoaded.value = false
  filesError.value = ''
  filesPatchLimited.value = false
  filesWarnings.value = []
  logOpen.value = false
  logError.value = ''
  logText.value = ''
  reviewError.value = ''
  reviewBody.value = ''
  dismissingId.value = ''
  threadOpen.value = false
  threadError.value = ''
  threadPath.value = ''
  threadLine.value = 0
  threadBody.value = ''
  threadSuggestion.value = ''
  reviewerInput.value = ''
  selectedTeamSlug.value = ''
  assignError.value = ''
  teamError.value = ''
  for (const key of Object.keys(replyByThread)) delete replyByThread[key]
  for (const key of Object.keys(replySuggestionByThread)) delete replySuggestionByThread[key]
}

function openDetail(pr: PullRequest, tab: DetailTab = 'conversation'): void {
  selectedPr.value = pr
  detailTab.value = tab
  resetDetailCaches()
  restoreFileFlags(pr.id)
  if (tab === 'conversation') void loadDetail()
  else if (tab === 'commits') void loadCommits(true)
  else if (tab === 'checks') void loadChecks()
  else if (tab === 'files') void loadFiles(true)
}

function closeDetail(): void {
  selectedPr.value = null
  detail.value = null
  detailError.value = ''
  detailLoader.cancel()
  commitsLoader.cancel()
  checksLoader.cancel()
  filesLoader.cancel()
}

function loadDetail(): void {
  const pr = selectedPr.value
  if (!pr) return
  detailLoader.load(() => api.getPullRequest(props.projectId, pr.id))
}

function selectTab(tab: DetailTab): void {
  detailTab.value = tab
  if (tab === 'conversation' && !detail.value && !detailLoading.value) void loadDetail()
  if (tab === 'commits' && !commitsLoaded.value) void loadCommits(true)
  if (tab === 'checks' && !checksLoaded.value) void loadChecks()
  if (tab === 'files' && !filesLoaded.value) void loadFiles(true)
}

function refreshDetail(): void {
  if (!selectedPr.value) return
  if (detailTab.value === 'conversation') void loadDetail()
  else if (detailTab.value === 'commits') void loadCommits(true)
  else if (detailTab.value === 'checks') void loadChecks()
  else if (detailTab.value === 'files') void loadFiles(true)
}

function loadCommits(reset: boolean): void {
  const pr = selectedPr.value
  if (!pr) return
  if (reset) commitsPage.value = 1
  commitsReset = reset
  commitsLoader.load(() =>
    api.getPullRequestCommits(props.projectId, pr.id, commitsPage.value, COMMIT_PAGE_SIZE),
  )
}

function loadMoreCommits(): void {
  if (!commitsHasMore.value || commitsLoading.value) return
  commitsPage.value += 1
  loadCommits(false)
}

function loadChecks(): void {
  const pr = selectedPr.value
  if (!pr) return
  checksLoader.load(() => api.getPullRequestChecks(props.projectId, pr.id))
}

function toggleCheckExpanded(id: string): void {
  const next = new Set(expandedChecks.value)
  if (next.has(id)) next.delete(id)
  else next.add(id)
  expandedChecks.value = next
}

function canOpenLog(check: PullRequestCheck): boolean {
  return Boolean(check.external_id && check.kind === 'job')
}

function openLog(check: PullRequestCheck): void {
  if (!selectedPr.value || !canOpenLog(check)) return
  logTitle.value = `${check.name || check.context} log`
  logText.value = ''
  logError.value = ''
  logOpen.value = true
  logLoading.value = true
  const prId = selectedPr.value.id
  const externalId = check.external_id ?? ''
  api
    .getPullRequestJobLogs(props.projectId, prId, externalId)
    .then((text) => {
      logText.value = text
    })
    .catch((error) => {
      logError.value = error instanceof Error ? error.message : 'Failed to load job log'
    })
    .finally(() => {
      logLoading.value = false
    })
}

function loadFiles(reset: boolean): void {
  const pr = selectedPr.value
  if (!pr) return
  if (reset) {
    filesPage.value = 1
    files.value = []
  }
  filesReset = reset
  filesLoader.load(() => api.getPullRequestFiles(props.projectId, pr.id, filesPage.value, FILE_PAGE_SIZE))
}

function loadMoreFiles(): void {
  if (!filesHasMore.value || filesLoading.value) return
  filesPage.value += 1
  loadFiles(false)
}

function parsedFor(file: PullRequestFile) {
  return parsedDiffs.value.get(file.filename) ?? parseUnifiedDiff(file.patch || '')
}

function unifiedRowClass(kind: string): string {
  if (kind === 'add') return 'bg-emerald-50/80'
  if (kind === 'del') return 'bg-red-50/80'
  return 'bg-white'
}

function markerFor(kind: string): string {
  if (kind === 'add') return '+'
  if (kind === 'del') return '-'
  return ' '
}

function errorText(cause: unknown, fallback: string): string {
  return cause instanceof Error ? cause.message : fallback
}

function teamLabel(token: string): string {
  const normalized = token.trim().toLowerCase().replace(/^@/, '')
  const team = reviewTeams.value.find(
    (entry) => entry.slug.toLowerCase() === normalized || entry.name.toLowerCase() === normalized,
  )
  return team?.name ?? token
}

function reviewerSummary(pr: PullRequest): string {
  const people = pr.requested_reviewers ?? []
  const teams = (pr.requested_reviewer_teams ?? []).map((team) => `@${teamLabel(team)}`)
  return [...people, ...teams].join(', ')
}

function loadQueue(): void {
  queueLoader.load(() => api.getReviewQueue(props.projectId))
}

function loadTeams(): void {
  teamsLoader.load(() => api.listReviewTeams(props.projectId))
}

function openTeams(): void {
  teamsOpen.value = true
  teamError.value = ''
  loadTeams()
}

async function createTeam(): Promise<void> {
  if (teamBusy.value) return
  const name = teamForm.name.trim()
  if (!name) {
    teamError.value = 'A team name is required'
    return
  }
  const members = teamForm.members
    .split(',')
    .map((member) => member.trim())
    .filter(Boolean)
  teamBusy.value = true
  teamError.value = ''
  try {
    await api.createReviewTeam(props.projectId, {
      name,
      slug: teamForm.slug.trim(),
      members,
    })
    teamForm.name = ''
    teamForm.slug = ''
    teamForm.members = ''
    loadTeams()
  } catch (cause) {
    teamError.value = errorText(cause, 'Failed to create review team')
  } finally {
    teamBusy.value = false
  }
}

async function deleteTeam(team: ReviewTeam): Promise<void> {
  if (teamBusy.value) return
  teamBusy.value = true
  teamError.value = ''
  try {
    await api.deleteReviewTeam(props.projectId, team.id)
    loadTeams()
    if (selectedPr.value) loadDetail()
  } catch (cause) {
    teamError.value = errorText(cause, 'Failed to delete review team')
  } finally {
    teamBusy.value = false
  }
}

async function assignReviewers(): Promise<void> {
  const pr = selectedPr.value
  if (!pr || assignBusy.value) return
  const reviewer = reviewerInput.value.trim()
  const team = selectedTeamSlug.value
  if (!reviewer && !team) {
    assignError.value = 'Enter a reviewer login or select a review team'
    return
  }
  const payload: { reviewers?: string[]; teams?: string[] } = {}
  if (reviewer) payload.reviewers = [reviewer]
  if (team) payload.teams = [team]
  assignBusy.value = true
  assignError.value = ''
  try {
    await api.addPullRequestReviewers(props.projectId, pr.id, payload)
    reviewerInput.value = ''
    selectedTeamSlug.value = ''
    loadDetail()
  } catch (cause) {
    assignError.value = errorText(cause, 'Failed to request reviewers')
  } finally {
    assignBusy.value = false
  }
}

async function removeReviewer(login: string): Promise<void> {
  const pr = selectedPr.value
  if (!pr || assignBusy.value) return
  assignBusy.value = true
  assignError.value = ''
  try {
    await api.removePullRequestReviewer(props.projectId, pr.id, login)
    loadDetail()
  } catch (cause) {
    assignError.value = errorText(cause, 'Failed to remove reviewer')
  } finally {
    assignBusy.value = false
  }
}

async function removeReviewerTeam(team: string): Promise<void> {
  const pr = selectedPr.value
  if (!pr || assignBusy.value) return
  assignBusy.value = true
  assignError.value = ''
  try {
    await api.removePullRequestReviewerTeam(props.projectId, pr.id, team)
    loadDetail()
  } catch (cause) {
    assignError.value = errorText(cause, 'Failed to remove review team')
  } finally {
    assignBusy.value = false
  }
}

function reviewStateClass(review: PullRequestReview): string {
  if (review.state === 'approved') return 'bg-emerald-50 text-emerald-700 ring-emerald-200'
  if (review.state === 'changes_requested') return 'bg-red-50 text-red-700 ring-red-200'
  if (review.state === 'dismissed') return 'bg-slate-100 text-slate-600 ring-slate-200'
  return 'bg-sky-50 text-sky-700 ring-sky-200'
}

async function submitReview(): Promise<void> {
  const pr = selectedPr.value
  if (!pr || reviewBusy.value) return
  if (reviewState.value !== 'approved' && !reviewBody.value.trim()) {
    reviewError.value = 'A review comment is required for changes requested and comment reviews'
    return
  }
  reviewBusy.value = true
  reviewError.value = ''
  try {
    await api.submitPullRequestReview(props.projectId, pr.id, {
      state: reviewState.value,
      body: reviewBody.value.trim(),
    })
    reviewBody.value = ''
    loadDetail()
  } catch (cause) {
    reviewError.value = errorText(cause, 'Failed to submit review')
  } finally {
    reviewBusy.value = false
  }
}

async function dismissReview(review: PullRequestReview): Promise<void> {
  const pr = selectedPr.value
  if (!pr || dismissingId.value) return
  dismissingId.value = review.id
  reviewError.value = ''
  try {
    await api.dismissPullRequestReview(props.projectId, pr.id, review.id)
    loadDetail()
  } catch (cause) {
    reviewError.value = errorText(cause, 'Failed to dismiss review')
  } finally {
    dismissingId.value = ''
  }
}

async function createThread(): Promise<void> {
  const pr = selectedPr.value
  if (!pr || threadBusy.value) return
  const path = threadPath.value.trim()
  const body = threadBody.value.trim()
  if (!path || !body) {
    threadError.value = 'A file path and comment are required'
    return
  }
  threadBusy.value = true
  threadError.value = ''
  try {
    const payload: { path: string; line: number; body: string; suggestion?: string } = {
      path,
      line: Math.max(0, Number(threadLine.value) || 0),
      body,
    }
    const suggestion = threadSuggestion.value.trim()
    if (suggestion) payload.suggestion = suggestion
    await api.createPullRequestReviewThread(props.projectId, pr.id, payload)
    threadPath.value = ''
    threadLine.value = 0
    threadBody.value = ''
    threadSuggestion.value = ''
    threadOpen.value = false
    loadDetail()
  } catch (cause) {
    threadError.value = errorText(cause, 'Failed to create review thread')
  } finally {
    threadBusy.value = false
  }
}

async function replyThread(thread: PullRequestReviewThread): Promise<void> {
  const pr = selectedPr.value
  const body = (replyByThread[thread.id] ?? '').trim()
  const suggestion = (replySuggestionByThread[thread.id] ?? '').trim()
  if (!pr || !body || replyBusy.value) return
  replyBusy.value = thread.id
  threadError.value = ''
  try {
    if (suggestion) {
      await api.addPullRequestReviewComment(props.projectId, pr.id, thread.id, body, suggestion)
    } else {
      await api.addPullRequestReviewComment(props.projectId, pr.id, thread.id, body)
    }
    replyByThread[thread.id] = ''
    replySuggestionByThread[thread.id] = ''
    loadDetail()
  } catch (cause) {
    threadError.value = errorText(cause, 'Failed to add review comment')
  } finally {
    replyBusy.value = ''
  }
}

async function toggleThread(thread: PullRequestReviewThread): Promise<void> {
  const pr = selectedPr.value
  if (!pr || threadBusy.value) return
  threadBusy.value = true
  threadError.value = ''
  try {
    await api.updatePullRequestReviewThread(props.projectId, pr.id, thread.id, !thread.resolved)
    loadDetail()
  } catch (cause) {
    threadError.value = errorText(cause, 'Failed to update review thread')
  } finally {
    threadBusy.value = false
  }
}

onMounted(() => {
  void loadList(true)
  loadQueue()
  loadTeams()
})

watch(
  () => props.repositoryId,
  () => {
    closeDetail()
    loadList(true)
  },
)

watch(
  () => props.refreshKey,
  () => {
    loadList(true)
    if (selectedPr.value) refreshDetail()
  },
)
</script>

<template>
  <div class="space-y-4">
    <template v-if="!selectedPr">
      <div class="pr-toolbar">
        <div class="min-w-[130px]">
          <label class="field-label" for="pr-filter-state">State</label>
          <select
            id="pr-filter-state"
            v-model="filters.state"
            class="field-input py-1.5 text-xs"
            data-testid="pr-filter-state"
            @change="applyFilters"
          >
            <option value="all">All states</option>
            <option value="open">Open</option>
            <option value="draft">Draft</option>
            <option value="merged">Merged</option>
            <option value="closed">Closed</option>
          </select>
        </div>
        <div class="min-w-[140px] flex-1">
          <label class="field-label" for="pr-filter-author">Author</label>
          <input
            id="pr-filter-author"
            v-model="filters.author"
            class="field-input py-1.5 text-xs"
            placeholder="Login"
            data-testid="pr-filter-author"
            @keydown.enter.prevent="applyFilters"
          />
        </div>
        <div class="min-w-[140px] flex-1">
          <label class="field-label" for="pr-filter-reviewer">Reviewer</label>
          <input
            id="pr-filter-reviewer"
            v-model="filters.reviewer"
            class="field-input py-1.5 text-xs"
            placeholder="Requested or reviewed by"
            data-testid="pr-filter-reviewer"
            @keydown.enter.prevent="applyFilters"
          />
        </div>
        <div class="min-w-[150px]">
          <label class="field-label" for="pr-filter-label">Label</label>
          <select
            id="pr-filter-label"
            v-model="filters.label"
            class="field-input py-1.5 text-xs"
            data-testid="pr-filter-label"
            @change="applyFilters"
          >
            <option value="">All labels</option>
            <option v-if="filters.label && !availableLabels.some((label) => label.name === filters.label)" :value="filters.label">
              {{ filters.label }}
            </option>
            <option v-for="label in availableLabels" :key="`${label.id}-${label.name}`" :value="label.name">
              {{ label.name }}
            </option>
          </select>
        </div>
        <div class="flex items-center gap-2 pb-0.5">
          <button type="button" class="btn-primary pr-btn" data-testid="pr-filter-apply" @click="applyFilters">
            <AppIcon name="filter" :size="13" />
            Apply
          </button>
          <button type="button" class="btn-secondary pr-btn" data-testid="pr-filter-reset" @click="resetFilters">
            Reset
          </button>
        </div>
        <div class="flex items-center gap-2 pb-0.5">
          <button
            type="button"
            class="btn-secondary pr-btn"
            :disabled="listLoading"
            data-testid="pr-list-refresh"
            @click="loadList(false)"
          >
            <AppIcon name="refresh" :size="13" :class="{ 'animate-spin': listLoading }" />
            Refresh
          </button>
          <button type="button" class="btn-secondary pr-btn" data-testid="pr-teams-open" @click="openTeams">
            <AppIcon name="users" :size="13" />
            Teams
          </button>
        </div>
      </div>

      <div class="mx-4 mt-4 rounded-xl border border-slate-200 bg-white p-3 sm:mx-6" data-testid="pr-review-queue">
        <div class="flex items-center justify-between gap-2">
          <p class="pr-section">My review queue</p>
          <button type="button" class="pr-link" :disabled="queueLoading" @click="loadQueue">
            {{ queueLoading ? 'Loading…' : 'Refresh' }}
          </button>
        </div>
        <p v-if="queueError" class="mt-1 text-xs text-red-700" role="alert">{{ queueError }}</p>
        <ul v-else-if="reviewQueue.length" class="mt-2 space-y-1">
          <li v-for="item in reviewQueue" :key="item.id">
            <button
              type="button"
              class="flex w-full flex-wrap items-center gap-2 text-left text-xs hover:text-indigo-700"
              :data-testid="`pr-queue-row-${item.number}`"
              @click="openDetail(item)"
            >
              <span class="font-semibold">#{{ item.number }} {{ item.title }}</span>
              <span class="badge pr-badge-muted">{{ item.my_review_state.replace(/_/g, ' ') }}</span>
              <span v-if="item.my_review_stale" class="badge bg-amber-50 text-amber-700 ring-amber-200">Stale</span>
            </button>
          </li>
        </ul>
        <p v-else-if="!queueLoading" class="mt-1 text-xs text-slate-500">No open pull requests are waiting for your review.</p>
      </div>

      <div v-if="listLoading" class="flex items-center gap-2 p-6 text-sm text-slate-500" role="status">
        <AppIcon name="loader" :size="16" class="animate-spin" />
        Loading pull requests…
      </div>
      <div v-else-if="listError" class="p-6">
        <div class="pr-alert" role="alert">
          {{ listError }}
          <button type="button" class="ml-2 font-semibold underline" @click="loadList(false)">Retry</button>
        </div>
      </div>
      <template v-else>
        <div
          v-if="listWarnings.length || listSource === 'cache'"
          class="mx-4 mt-4 pr-notice sm:mx-6"
          role="status"
          data-testid="pr-list-warnings"
        >
          <p v-if="listSource === 'cache'" class="font-semibold">Showing synchronized pull request cache.</p>
          <ul v-if="listWarnings.length" class="mt-1 list-disc space-y-0.5 pl-4">
            <li v-for="(warning, index) in listWarnings" :key="index">{{ warning }}</li>
          </ul>
        </div>

        <div v-if="pullRequests.length" class="divide-y divide-slate-100" data-testid="pr-list">
          <div
            v-for="pr in pullRequests"
            :id="`code-pr-${pr.id}`"
            :key="pr.id"
            class="pr-list-row"
            :data-testid="`pr-row-${pr.number}`"
          >
            <span class="mt-0.5 flex h-9 w-9 flex-none items-center justify-center rounded-full bg-violet-50 text-violet-700">
              <AppIcon name="pullRequest" :size="17" />
            </span>
            <div class="min-w-0 flex-1">
              <div class="pr-row">
                <button
                  type="button"
                  class="text-left text-sm font-semibold text-slate-900 hover:text-indigo-700"
                  @click="openDetail(pr)"
                >
                  #{{ pr.number }} {{ pr.title }}
                </button>
                <StatusPill :status="pr.status" />
                <span v-if="pr.draft" class="badge pr-badge-muted">Draft</span>
                <span v-if="pr.review_status" class="badge pr-badge-muted">
                  Review {{ pr.review_status.replace(/_/g, ' ') }}
                </span>
              </div>
              <p class="mt-1 text-xs text-slate-500">
                {{ pr.author || 'Unknown author' }} wants to merge
                <span class="font-mono">{{ sourceBranchName(pr) }}</span>
                <span aria-hidden="true">→</span>
                <span class="font-mono">{{ pr.target_branch }}</span>
                · {{ timeAgo(pr.created_at) }}
              </p>
              <div v-if="pr.labels?.length" class="mt-2 flex flex-wrap gap-1.5">
                <span
                  v-for="label in pr.labels ?? []"
                  :key="`${pr.id}-${label.id}-${label.name}`"
                  class="pr-label text-[10px]"
                >
                  <span class="h-2 w-2 rounded-full" :style="{ backgroundColor: `#${label.color || '64748b'}` }" />
                  {{ label.name }}
                </span>
              </div>
              <div class="mt-2 flex flex-wrap items-center gap-2 text-[11px]">
                <button
                  v-if="pr.work_item_id"
                  type="button"
                  class="pr-item-label"
                  @click="emit('open-work-item', pr.work_item_id)"
                >
                  <AppIcon name="link" :size="11" />
                  {{ linkedItem(pr.work_item_id) }}
                </button>
                <span class="text-slate-500">{{ formatDateTime(pr.created_at) }}</span>
                <span v-if="typeof pr.additions === 'number' || typeof pr.deletions === 'number'" class="text-slate-500">
                  <span class="font-semibold text-emerald-700">+{{ pr.additions ?? 0 }}</span>
                  <span class="ml-1 font-semibold text-red-700">-{{ pr.deletions ?? 0 }}</span>
                  <span v-if="typeof pr.changed_files === 'number'" class="ml-1">across {{ pr.changed_files }} file{{ pr.changed_files === 1 ? '' : 's' }}</span>
                </span>
                <span v-if="pr.comments_count" class="text-slate-500">{{ pr.comments_count }} comment{{ pr.comments_count === 1 ? '' : 's' }}</span>
                <span v-if="reviewerSummary(pr)" class="text-slate-500">Reviewers: {{ reviewerSummary(pr) }}</span>
              </div>
            </div>
            <div class="pr-row">
              <button type="button" class="btn-secondary pr-btn" @click="openDetail(pr, 'files')">
                <AppIcon name="file" :size="12" />
                Files
              </button>
              <button type="button" class="btn-secondary pr-btn" @click="openDetail(pr)">
                View details
              </button>
              <button
                v-if="pr.status === 'open' && canMerge"
                type="button"
                class="pr-merge-btn"
                @click="emit('merge', pr)"
              >
                Merge PR
              </button>
            </div>
          </div>
        </div>
        <div v-else class="p-6">
          <EmptyState
            title="No pull requests"
            :description="filters.state !== 'all' || filters.author || filters.reviewer || filters.label ? 'No pull requests match the current filters.' : ''"
          />
        </div>

        <div class="flex flex-wrap items-center justify-between gap-2 border-t border-slate-100 px-4 py-3 text-xs text-slate-600 sm:px-6">
          <span>Page {{ page }}</span>
          <div class="flex items-center gap-2">
            <button
              type="button"
              class="btn-secondary pr-btn"
              :disabled="page <= 1 || listLoading"
              data-testid="pr-prev-page"
              @click="previousPage"
            >
              <AppIcon name="chevronLeft" :size="13" />
              Previous
            </button>
            <button
              type="button"
              class="btn-secondary pr-btn"
              :disabled="!listHasMore || listLoading"
              data-testid="pr-next-page"
              @click="nextPage"
            >
              Next
              <AppIcon name="chevronRight" :size="13" />
            </button>
          </div>
        </div>
      </template>
    </template>

    <template v-else>
      <div class="pr-head">
        <div class="flex flex-wrap items-start justify-between gap-3">
          <div class="min-w-0">
            <button type="button" class="text-xs font-semibold text-indigo-700 hover:underline" data-testid="pr-detail-back" @click="closeDetail">
              ← Back to pull requests
            </button>
            <div v-if="activePr" class="mt-2 flex flex-wrap items-center gap-2">
              <h2 class="text-base font-semibold tracking-tight text-slate-900">#{{ activePr.number }} {{ activePr.title }}</h2>
              <StatusPill :status="activePr.status" />
              <span v-if="activePr.review_status" class="badge pr-badge-muted">
                Review {{ activePr.review_status.replace(/_/g, ' ') }}
              </span>
            </div>
            <p v-if="activePr" class="mt-1 text-xs text-slate-500">
              {{ activePr.author || 'Unknown author' }} wants to merge
              <span class="font-mono">{{ sourceBranchName(activePr) }}</span>
              <span aria-hidden="true">→</span>
              <span class="font-mono">{{ activePr.target_branch }}</span>
              <span v-if="activePr.head_sha"> · head {{ shortId(activePr.head_sha, 10) }}</span>
              <span v-if="activePr.base_sha"> · base {{ shortId(activePr.base_sha, 10) }}</span>
            </p>
          </div>
          <div class="pr-row">
            <button type="button" class="btn-secondary pr-btn" :disabled="detailLoading" data-testid="pr-detail-refresh" @click="refreshDetail">
              <AppIcon name="refresh" :size="13" :class="{ 'animate-spin': detailLoading }" />
              Refresh
            </button>
            <button
              v-if="activePr?.work_item_id"
              type="button"
              class="btn-secondary pr-btn"
              @click="emit('open-work-item', activePr.work_item_id)"
            >
              <AppIcon name="link" :size="12" />
              {{ linkedItem(activePr.work_item_id) }}
            </button>
            <button
              v-if="activePr?.status === 'open' && canMerge"
              type="button"
              class="pr-merge-btn"
              :disabled="Boolean(mergeBlockReason)"
              :title="mergeBlockReason || 'Merge this pull request'"
              data-testid="pr-merge-button"
              @click="emit('merge', activePr)"
            >
              Merge PR
            </button>
          </div>
        </div>
        <div v-if="activePr" class="mt-2 flex flex-wrap items-center gap-2 text-[11px]">
          <span
            v-for="label in activePr.labels ?? []"
            :key="`${activePr.id}-detail-${label.id}-${label.name}`"
            class="pr-label"
          >
            <span class="h-2 w-2 rounded-full" :style="{ backgroundColor: `#${label.color || '64748b'}` }" />
            {{ label.name }}
          </span>
          <span v-if="reviewerSummary(activePr)" class="text-slate-500">
            Reviewers: {{ reviewerSummary(activePr) }}
          </span>
          <span class="text-slate-500">
            +{{ activePr.additions ?? 0 }} / -{{ activePr.deletions ?? 0 }} ·
            {{ activePr.changed_files ?? 0 }} files
          </span>
        </div>
        <div
          class="pr-tabs"
          role="tablist"
          aria-label="Pull request detail"
        >
          <button
            v-for="tab in detailTabs"
            :id="`pr-tab-${tab.id}`"
            :key="tab.id"
            type="button"
            role="tab"
            :aria-selected="detailTab === tab.id"
            :aria-controls="detailTab === tab.id ? `pr-panel-${tab.id}` : undefined"
            class="pr-tab"
            :class="detailTab === tab.id ? 'pr-tab-on' : 'pr-tab-off'"
            :data-testid="`pr-tab-${tab.id}`"
            @click="selectTab(tab.id)"
          >
            {{ tab.label }}
            <span class="ml-1 rounded-full bg-slate-100 px-1.5 py-0.5 text-[10px] text-slate-600">{{ tab.count }}</span>
          </button>
        </div>
      </div>

      <section
        v-if="detailTab === 'conversation'"
        id="pr-panel-conversation"
        role="tabpanel"
        aria-labelledby="pr-tab-conversation"
        class="pr-section-panel"
      >
        <div v-if="detailLoading" class="pr-loading" role="status">
          <AppIcon name="loader" :size="16" class="animate-spin" />
          Loading conversation…
        </div>
        <div v-else-if="detailError" class="pr-alert" role="alert">
          {{ detailError }}
          <button type="button" class="ml-2 font-semibold underline" @click="loadDetail">Retry</button>
        </div>
        <template v-else>
          <div v-if="detailWarnings.length" class="mb-3 pr-notice" role="status">
            <p class="font-semibold">Some conversation data could not be loaded.</p>
            <ul class="mt-1 list-disc space-y-0.5 pl-4">
              <li v-for="(warning, index) in detailWarnings" :key="index">{{ warning }}</li>
            </ul>
          </div>
          <div v-if="activePr?.description" class="mb-4 rounded-xl border border-slate-200 bg-slate-50 p-4">
            <p class="pr-section">Description</p>
            <p class="mt-1 whitespace-pre-wrap break-words text-sm text-slate-800">{{ activePr.description }}</p>
          </div>

          <div v-if="activePr" class="mb-4 rounded-xl border border-slate-200 bg-white p-3" data-testid="pr-reviewers">
            <p class="pr-section">Reviewers</p>
            <div class="mt-2 flex flex-wrap gap-1.5">
              <span v-for="login in activePr.requested_reviewers ?? []" :key="`reviewer-${login}`" class="pr-chip">
                {{ login }}
                <button
                  v-if="canReview && activePr.status === 'open'"
                  type="button"
                  class="ml-1 font-semibold text-slate-500 hover:text-red-700"
                  :aria-label="`Remove reviewer ${login}`"
                  :data-testid="`pr-remove-reviewer-${login}`"
                  @click="removeReviewer(login)"
                >×</button>
              </span>
              <span v-for="team in activePr.requested_reviewer_teams ?? []" :key="`team-${team}`" class="pr-chip">
                @{{ teamLabel(team) }}
                <button
                  v-if="canReview && activePr.status === 'open'"
                  type="button"
                  class="ml-1 font-semibold text-slate-500 hover:text-red-700"
                  :aria-label="`Remove review team ${teamLabel(team)}`"
                  :data-testid="`pr-remove-team-${team}`"
                  @click="removeReviewerTeam(team)"
                >×</button>
              </span>
              <span v-if="!reviewerSummary(activePr)" class="pr-muted">No reviewers requested.</span>
            </div>
            <div v-if="canReview && activePr.status === 'open'" class="mt-2 flex flex-wrap items-center gap-2">
              <input
                v-model="reviewerInput"
                class="field-input w-40 py-1.5 text-xs"
                placeholder="Reviewer login"
                aria-label="Reviewer login"
                data-testid="pr-reviewer-input"
                @keydown.enter.prevent="assignReviewers"
              />
              <select
                v-model="selectedTeamSlug"
                class="field-input w-44 py-1.5 text-xs"
                aria-label="Review team"
                data-testid="pr-reviewer-team-select"
              >
                <option value="">Select team…</option>
                <option v-for="team in reviewTeams" :key="team.id" :value="team.slug">{{ team.name }} ({{ team.slug }})</option>
              </select>
              <button type="button" class="btn-secondary pr-btn" :disabled="assignBusy" data-testid="pr-reviewer-add" @click="assignReviewers">
                Request review
              </button>
            </div>
            <p v-if="assignError" class="mt-1 text-xs font-medium text-red-700" role="alert" data-testid="pr-reviewer-error">{{ assignError }}</p>
          </div>

          <div
            v-if="mergeBox"
            class="mb-4 rounded-xl border p-3"
            :class="mergeBox.blocked ? 'border-amber-200 bg-amber-50' : 'border-emerald-200 bg-emerald-50'"
            data-testid="pr-merge-box"
          >
            <div class="pr-row">
              <p class="text-xs font-semibold uppercase tracking-wide" :class="mergeBox.blocked ? 'text-amber-900' : 'text-emerald-900'">
                {{ mergeBox.blocked ? 'Merge blocked' : 'Ready to merge' }}
              </p>
              <span class="badge pr-badge-neutral" data-testid="pr-merge-approvals">
                {{ mergeBox.approval_count }} / {{ mergeBox.required_approvals }} approvals
              </span>
              <span v-if="mergeBox.stale_approvals.length" class="badge bg-amber-100 text-amber-800 ring-amber-300">
                {{ mergeBox.stale_approvals.length }} stale
              </span>
            </div>
            <ul v-if="mergeBox.blocked && mergeBox.reasons.length" class="mt-2 list-disc space-y-0.5 pl-4 text-xs text-amber-950" data-testid="pr-merge-reasons">
              <li v-for="(reason, index) in mergeBox.reasons" :key="index">{{ reason }}</li>
            </ul>
            <p v-else-if="!mergeBox.blocked" class="mt-1 text-xs text-emerald-900">
              All required reviews, checks and linked work are satisfied.
            </p>
            <p v-if="activePr?.status === 'open' && mergeBlockReason" class="mt-1 text-[11px] font-medium text-amber-900" data-testid="pr-merge-blocked-hint">
              Merge disabled: {{ mergeBlockReason }}
            </p>
            <div class="mt-2 flex flex-wrap gap-x-4 gap-y-1 text-[11px] text-slate-600">
              <span v-if="mergeBoxAllowedMethods.length" data-testid="pr-merge-methods">
                Methods: {{ mergeBoxAllowedMethods.join(', ') }} · default {{ mergeBoxDefaultMethod }}
              </span>
              <span v-if="mergeBox.target_branch" data-testid="pr-merge-target">
                Target {{ mergeBox.target_branch }}
              </span>
              <span
                v-if="mergeBox.mergeable_known"
                data-testid="pr-merge-conflicts"
                :class="mergeBox.has_conflicts ? 'font-semibold text-amber-900' : ''"
              >
                {{ mergeBox.has_conflicts ? 'Merge conflicts detected with target branch' : 'No merge conflicts detected' }}
              </span>
              <span
                v-if="mergeBox.branch_up_to_date_known"
                data-testid="pr-merge-freshness"
                :class="mergeBox.branch_up_to_date === false ? 'font-semibold text-amber-900' : ''"
              >
                {{ mergeBox.branch_up_to_date ? 'Branch is up to date' : `Branch is ${mergeBox.branch_behind_by ?? 1} commit(s) behind target` }}
              </span>
              <span
                v-else-if="mergeBox.require_branch_up_to_date"
                data-testid="pr-merge-freshness"
                class="font-semibold text-amber-900"
              >
                Branch freshness not verified
              </span>
              <span v-if="mergeBox.delete_branch_on_merge" data-testid="pr-merge-delete-branch">
                Source branch is deleted after merge
              </span>
            </div>
            <p v-if="mergeBox.approvals.length" class="mt-1 text-[11px] text-slate-600">
              Approved by {{ mergeBox.approvals.join(', ') }}
            </p>
            <p v-if="mergeBox.allow_self_approval" class="mt-1 text-[11px] text-slate-600">Self-approval is allowed by project policy.</p>
            <div v-if="mergeBox.require_codeowners" class="mt-2 rounded-lg border border-slate-200/80 bg-white/70 p-2" data-testid="pr-codeowners">
              <p class="text-[11px] font-semibold text-slate-700">
                CODEOWNERS required
                <span v-if="mergeBox.codeowners_loaded" class="font-normal text-slate-500">· {{ mergeBox.codeowners_source || 'loaded' }}</span>
                <span v-else class="font-normal text-red-700">· not loaded</span>
              </p>
              <ul v-if="(mergeBox.codeowners_requirements ?? []).length" class="mt-1 space-y-1 text-[11px] text-slate-700">
                <li v-for="requirement in mergeBox.codeowners_requirements ?? []" :key="requirement.pattern">
                  <span class="font-mono">{{ requirement.pattern }}</span>
                  <span :class="requirement.satisfied ? 'text-emerald-700' : 'text-amber-800'">
                    {{ requirement.satisfied ? 'satisfied' : 'owner approval required' }}
                  </span>
                  · {{ requirement.owners.join(', ') }} · {{ requirement.paths.join(', ') }}
                  <span v-if="requirement.approved_by.length">({{ requirement.approved_by.join(', ') }})</span>
                </li>
              </ul>
            </div>
          </div>

          <div v-if="canReview && activePr?.status === 'open'" class="mb-4 rounded-xl border border-slate-200 bg-white p-3" data-testid="pr-review-form">
            <p class="pr-section">Submit review</p>
            <div class="mt-2 flex flex-wrap items-start gap-2">
              <select v-model="reviewState" class="field-input w-40 py-1.5 text-xs" aria-label="Review decision" data-testid="pr-review-state">
                <option value="approved">Approve</option>
                <option value="changes_requested">Request changes</option>
                <option value="commented">Comment</option>
              </select>
              <textarea
                v-model="reviewBody"
                rows="2"
                class="field-input min-w-[12rem] flex-1 py-1.5 text-xs"
                placeholder="Review comment"
                aria-label="Review comment"
                data-testid="pr-review-body"
              ></textarea>
              <button type="button" class="btn-primary pr-btn" :disabled="reviewBusy" data-testid="pr-review-submit" @click="submitReview">
                <AppIcon v-if="reviewBusy" name="loader" :size="12" class="animate-spin" />
                Submit review
              </button>
            </div>
            <p class="pr-hint">Approvals bind to the current head commit; stale or self approvals are ignored when policy forbids them.</p>
          </div>
          <p v-if="reviewError" class="mb-3 text-xs font-medium text-red-700" role="alert" data-testid="pr-review-error">{{ reviewError }}</p>

          <div v-if="reviews.length" class="mb-4 space-y-2" data-testid="pr-reviews">
            <p class="pr-section">Reviews</p>
            <div v-for="review in reviews" :key="review.id" class="pr-card" data-testid="pr-review-row">
              <div class="pr-row">
                <span class="text-xs font-semibold text-slate-900">{{ review.reviewer_name || review.reviewer || 'Unknown reviewer' }}</span>
                <span class="badge" :class="reviewStateClass(review)">{{ review.state.replace(/_/g, ' ') }}</span>
                <span v-if="review.stale" class="badge bg-amber-50 text-amber-700 ring-amber-200">Stale</span>
                <span class="text-[11px] text-slate-500">{{ review.provider }} · {{ formatDateTime(review.submitted_at) }}</span>
                <span v-if="review.commit_sha" class="font-mono text-[11px] text-slate-500">{{ shortId(review.commit_sha, 8) }}</span>
                <button
                  v-if="canReview && review.state !== 'dismissed'"
                  type="button"
                  class="pr-danger-link"
                  :disabled="dismissingId === review.id"
                  data-testid="pr-review-dismiss"
                  @click="dismissReview(review)"
                >
                  Dismiss
                </button>
              </div>
              <p v-if="review.body" class="mt-1 whitespace-pre-wrap break-words text-xs text-slate-700">{{ review.body }}</p>
              <p v-if="review.state === 'dismissed' && review.dismissal_reason" class="pr-hint">
                Dismissed: {{ review.dismissal_reason }}
              </p>
            </div>
          </div>

          <div class="mb-4" data-testid="pr-review-threads">
            <div class="mb-2 flex items-center justify-between gap-2">
              <p class="pr-section">Review threads</p>
              <button
                v-if="canReview && activePr?.status === 'open'"
                type="button"
                class="btn-secondary pr-btn-xs"
                data-testid="pr-thread-new"
                @click="threadOpen = !threadOpen"
              >
                {{ threadOpen ? 'Cancel' : 'New thread' }}
              </button>
            </div>
            <div v-if="threadOpen" class="mb-3 space-y-2 rounded-xl border border-slate-200 p-3" data-testid="pr-thread-form">
              <div class="flex flex-wrap gap-2">
                <input
                  v-model="threadPath"
                  class="field-input min-w-[10rem] flex-1 py-1.5 text-xs"
                  placeholder="src/path/file.ts"
                  aria-label="Thread file path"
                  data-testid="pr-thread-path"
                />
                <input
                  v-model.number="threadLine"
                  type="number"
                  min="0"
                  class="field-input w-24 py-1.5 text-xs"
                  placeholder="Line"
                  aria-label="Thread line"
                  data-testid="pr-thread-line"
                />
              </div>
              <textarea
                v-model="threadBody"
                rows="2"
                class="field-input text-xs"
                placeholder="Comment on this file and line"
                aria-label="Thread comment"
                data-testid="pr-thread-body"
              ></textarea>
              <textarea
                v-model="threadSuggestion"
                rows="2"
                class="field-input font-mono text-xs"
                placeholder="Suggested replacement (optional)"
                aria-label="Thread suggestion"
                data-testid="pr-thread-suggestion"
              ></textarea>
              <button type="button" class="btn-primary pr-btn" :disabled="threadBusy" data-testid="pr-thread-submit" @click="createThread">
                Start thread
              </button>
            </div>
            <p v-if="threadError" class="mb-2 text-xs font-medium text-red-700" role="alert" data-testid="pr-thread-error">{{ threadError }}</p>
            <div v-if="reviewThreads.length" class="space-y-2">
              <article
                v-for="thread in reviewThreads"
                :key="thread.id"
                class="rounded-xl border border-slate-200 px-3 py-2.5"
                :data-testid="`pr-thread-${thread.id}`"
              >
                <div class="pr-row">
                  <span class="pr-chip">
                    {{ thread.path }}<span v-if="thread.line">:{{ thread.line }}</span>
                  </span>
                  <span class="badge" :class="thread.resolved ? 'bg-emerald-50 text-emerald-700 ring-emerald-200' : 'bg-amber-50 text-amber-700 ring-amber-200'">
                    {{ thread.resolved ? 'Resolved' : 'Open' }}
                  </span>
                  <span v-if="thread.stale" class="badge bg-amber-50 text-amber-700 ring-amber-200" data-testid="pr-thread-stale">Stale anchor</span>
                  <span v-if="thread.commit_sha" class="font-mono text-[10px] text-slate-500">{{ shortId(thread.commit_sha, 8) }}</span>
                  <button
                    v-if="canReview"
                    type="button"
                    class="pr-link ml-auto"
                    :disabled="threadBusy"
                    data-testid="pr-thread-toggle"
                    @click="toggleThread(thread)"
                  >
                    {{ thread.resolved ? 'Reopen' : 'Resolve' }}
                  </button>
                </div>
                <div class="mt-2 space-y-1.5">
                  <div v-for="comment in thread.comments" :key="comment.id" class="pr-comment">
                    <p class="text-[11px] font-semibold text-slate-700">
                      {{ comment.author_name || comment.author || 'Unknown' }}
                      <span class="font-normal text-slate-500">· {{ timeAgo(comment.created_at) }}</span>
                    </p>
                    <p class="mt-0.5 whitespace-pre-wrap break-words text-xs text-slate-800">{{ comment.body }}</p>
                    <pre
                      v-if="comment.suggestion"
                      class="mt-1 overflow-x-auto rounded-lg bg-emerald-50 p-2 font-mono text-[11px] text-emerald-900"
                      tabindex="0"
                      data-testid="pr-thread-suggestion-view"
                    ><code>{{ comment.suggestion }}</code></pre>
                  </div>
                </div>
                <div v-if="canReview" class="mt-2 flex flex-wrap gap-2">
                  <input
                    v-model="replyByThread[thread.id]"
                    class="field-input min-w-[10rem] flex-1 py-1.5 text-xs"
                    placeholder="Reply to thread"
                    :aria-label="`Reply to thread on ${thread.path}`"
                    :data-testid="`pr-thread-reply-input-${thread.id}`"
                  />
                  <input
                    v-model="replySuggestionByThread[thread.id]"
                    class="field-input min-w-[9rem] flex-1 py-1.5 font-mono text-xs"
                    placeholder="Suggested replacement (optional)"
                    :aria-label="`Suggested replacement for thread on ${thread.path}`"
                    :data-testid="`pr-thread-reply-suggestion-${thread.id}`"
                  />
                  <button
                    type="button"
                    class="btn-secondary pr-btn"
                    :disabled="replyBusy === thread.id"
                    :data-testid="`pr-thread-reply-${thread.id}`"
                    @click="replyThread(thread)"
                  >
                    Reply
                  </button>
                </div>
              </article>
            </div>
            <p v-else class="pr-muted" data-testid="pr-thread-empty">No review threads yet.</p>
          </div>

          <div v-if="timeline.length" class="relative space-y-4" data-testid="pr-timeline">
            <div
              v-for="event in timeline"
              :key="event.id"
              class="flex gap-3"
              :data-testid="`pr-timeline-event-${event.id}`"
            >
              <span class="pr-avatar" :class="timelineTone(event)">
                <AppIcon :name="event.type === 'commented' || event.type === 'review_comment' ? 'inbox' : event.type === 'commits_pushed' ? 'commit' : event.type === 'merged' ? 'check-circle' : 'pullRequest'" :size="14" />
              </span>
              <div class="pr-timeline-card">
                <div class="flex flex-wrap items-center gap-x-2 gap-y-1">
                  <span class="text-xs font-semibold text-slate-900">{{ actorName(event) }}</span>
                  <span v-if="event.actor && event.actor_name && event.actor !== event.actor_name" class="text-[11px] text-slate-500">@{{ event.actor }}</span>
                  <span class="text-xs text-slate-600">{{ timelineTypeLabel(event) }}</span>
                  <span class="text-[11px] text-slate-500" :title="formatDateTime(event.created_at)">{{ timeAgo(event.created_at) }}</span>
                </div>
                <p v-if="event.body" class="mt-2 whitespace-pre-wrap break-words text-sm text-slate-800">{{ event.body }}</p>
                <div v-if="timelineContext(event).length" class="mt-1 space-y-0.5 text-xs text-slate-600">
                  <p v-for="(line, index) in timelineContext(event)" :key="index">{{ line }}</p>
                </div>
                <div v-if="event.path" class="mt-2 rounded-lg bg-slate-50 px-2 py-1.5 font-mono text-[11px] text-slate-700">
                  {{ event.path }}<span v-if="event.line">:{{ event.line }}</span>
                </div>
                <pre v-if="event.diff_hunk" class="mt-2 max-h-40 overflow-auto rounded-lg bg-slate-50 p-2 font-mono text-[11px] leading-5 text-slate-700" tabindex="0"><code>{{ event.diff_hunk }}</code></pre>
                <div v-if="event.commit_sha" class="mt-2">
                  <button
                    type="button"
                    class="pr-sha-btn"
                    @click="emit('open-commit', event.commit_sha)"
                  >
                    <AppIcon name="commit" :size="11" />
                    {{ shortId(event.commit_sha, 12) }}
                  </button>
                </div>
              </div>
            </div>
          </div>
          <div v-else class="p-4">
            <EmptyState compact title="No conversation events" />
          </div>
        </template>
      </section>

      <section
        v-else-if="detailTab === 'commits'"
        id="pr-panel-commits"
        role="tabpanel"
        aria-labelledby="pr-tab-commits"
        class="pr-section-panel"
      >
        <div v-if="commitsLoading && !commits.length" class="pr-loading" role="status">
          <AppIcon name="loader" :size="16" class="animate-spin" />
          Loading commits…
        </div>
        <div v-else-if="commitsError && !commits.length" class="pr-alert" role="alert">
          {{ commitsError }}
          <button type="button" class="ml-2 font-semibold underline" @click="loadCommits(true)">Retry</button>
        </div>
        <template v-else>
          <div v-if="commitsError" class="pr-errbox" role="alert">{{ commitsError }}</div>
          <div v-if="commits.length" class="divide-y divide-slate-100" data-testid="pr-commits">
            <div v-for="commit in commits" :key="commit.sha" class="pr-line">
              <span class="mt-0.5 flex h-8 w-8 flex-none items-center justify-center rounded-full bg-slate-100 text-slate-600">
                <AppIcon name="commit" :size="14" />
              </span>
              <div class="min-w-0 flex-1">
                <p class="whitespace-pre-wrap break-words text-sm font-medium text-slate-900">{{ commit.message }}</p>
                <p class="mt-1 text-xs text-slate-500">
                  {{ commit.author_name || commit.author_login || 'Unknown author' }}
                  <span v-if="commit.author_login">@{{ commit.author_login }}</span>
                  · {{ formatDateTime(commit.committed_at) }}
                </p>
                <div class="mt-1 flex flex-wrap items-center gap-2 text-[11px] text-slate-600">
                  <button
                    type="button"
                    class="rounded-md bg-slate-100 px-2 py-0.5 font-mono font-semibold text-slate-700 hover:bg-slate-200"
                    @click="emit('open-commit', commit.sha)"
                  >
                    {{ shortId(commit.sha, 12) }}
                  </button>
                  <span v-if="commit.files_count">{{ commit.files_count }} file{{ commit.files_count === 1 ? '' : 's' }}</span>
                  <span v-if="commit.additions" class="font-semibold text-emerald-700">+{{ commit.additions }}</span>
                  <span v-if="commit.deletions" class="font-semibold text-red-700">-{{ commit.deletions }}</span>
                </div>
              </div>
            </div>
          </div>
          <div v-else class="p-4">
            <EmptyState compact title="No commits" />
          </div>
          <div v-if="commitsHasMore" class="mt-3 text-center">
            <button type="button" class="btn-secondary text-xs" :disabled="commitsLoading" @click="loadMoreCommits">
              <AppIcon v-if="commitsLoading" name="loader" :size="13" class="animate-spin" />
              Load more commits
            </button>
          </div>
        </template>
      </section>

      <section
        v-else-if="detailTab === 'checks'"
        id="pr-panel-checks"
        role="tabpanel"
        aria-labelledby="pr-tab-checks"
        class="pr-section-panel"
      >
        <div v-if="checksLoading && !checksResponse" class="pr-loading" role="status">
          <AppIcon name="loader" :size="16" class="animate-spin" />
          Loading checks…
        </div>
        <div v-else-if="checksError && !checksResponse" class="pr-alert" role="alert">
          {{ checksError }}
          <button type="button" class="ml-2 font-semibold underline" @click="loadChecks">Retry</button>
        </div>
        <template v-else>
          <div v-if="checksError" class="pr-errbox" role="alert">{{ checksError }}</div>
          <div v-if="checksResponse" class="mb-4 flex flex-wrap items-center gap-2 text-xs text-slate-600" data-testid="pr-checks-summary">
            <span class="badge pr-badge-neutral">{{ checks.length }} checks</span>
            <span class="badge bg-indigo-50 text-indigo-700 ring-indigo-200">{{ requiredCheckCount }} required</span>
            <span class="badge pr-badge-neutral">{{ optionalCheckCount }} optional</span>
            <span v-if="failingCheckCount" class="badge bg-red-50 text-red-700 ring-red-200">{{ failingCheckCount }} failing or missing</span>
            <span v-if="checksResponse.head_sha" class="font-mono text-[11px] text-slate-500">head {{ shortId(checksResponse.head_sha, 12) }}</span>
            <span v-if="checksResponse.required_known" class="text-slate-500">Required contexts from {{ checksResponse.base_branch }} protection</span>
            <span v-else class="text-amber-700">Required status rules unavailable; badges may be incomplete</span>
          </div>
          <div v-if="checksResponse?.warnings?.length" class="mb-3 pr-notice" role="status">
            <ul class="list-disc space-y-0.5 pl-4">
              <li v-for="(warning, index) in checksResponse.warnings" :key="index">{{ warning }}</li>
            </ul>
          </div>
          <div v-if="checks.length" class="space-y-2" data-testid="pr-checks">
            <article
              v-for="check in checks"
              :key="check.id"
              class="pr-check-card"
              :class="isFailingStatus(check.status) || check.status === 'missing' ? 'border-red-200' : 'border-slate-200'"
              :data-testid="`pr-check-${check.id}`"
            >
              <div class="pr-check-row">
                <span
                  class="pr-round"
                  :class="checkStatusClass(check.status)"
                >
                  <AppIcon :name="checkIcon(check.status)" :size="14" :class="{ 'animate-spin': check.status === 'running' }" />
                </span>
                <div class="min-w-0 flex-1">
                  <div class="pr-row">
                    <p class="text-sm font-semibold text-slate-900">{{ check.name || check.context }}</p>
                    <span class="inline-flex items-center gap-1 rounded-full px-2 py-0.5 text-[11px] font-semibold ring-1 ring-inset" :class="checkStatusClass(check.status)">
                      {{ checkStatusLabel(check.status) }}
                    </span>
                    <span
                      v-if="check.required_known"
                      class="badge"
                      :class="check.required ? 'bg-indigo-50 text-indigo-700 ring-indigo-200' : 'bg-slate-100 text-slate-600 ring-slate-200'"
                    >
                      {{ check.required ? 'Required' : 'Optional' }}
                    </span>
                    <span v-else class="badge bg-amber-50 text-amber-700 ring-amber-200">Requirement unknown</span>
                  </div>
                  <p v-if="check.context && check.context !== check.name" class="mt-0.5 font-mono text-[11px] text-slate-500">{{ check.context }}</p>
                  <p v-if="check.description" class="mt-1 text-xs text-slate-600">{{ check.description }}</p>
                  <p v-if="check.failure_reason" class="mt-1 text-xs font-medium text-red-700" data-testid="pr-check-failure">
                    {{ check.failure_reason }}
                  </p>
                  <div class="mt-1 flex flex-wrap items-center gap-x-3 gap-y-1 text-[11px] text-slate-600">
                    <span>Duration {{ formatDuration(check.duration_ms) }}</span>
                    <span v-if="check.workflow">Workflow {{ check.workflow }}</span>
                    <span v-if="check.event">Event {{ check.event }}</span>
                    <span v-if="check.started_at">{{ formatDateTime(check.started_at) }}</span>
                  </div>
                  <div class="mt-2 flex flex-wrap items-center gap-2">
                    <button
                      v-if="check.steps.length"
                      type="button"
                      class="pr-mini-btn"
                      :aria-expanded="expandedChecks.has(check.id)"
                      @click="toggleCheckExpanded(check.id)"
                    >
                      <AppIcon :name="expandedChecks.has(check.id) ? 'chevronDown' : 'chevronRight'" :size="11" />
                      {{ expandedChecks.has(check.id) ? 'Hide' : 'Show' }} job steps
                    </button>
                    <button
                      v-if="canOpenLog(check)"
                      type="button"
                      class="btn-secondary pr-btn-xs"
                      data-testid="pr-check-log"
                      @click="openLog(check)"
                    >
                      <AppIcon name="file" :size="11" />
                      View job log
                    </button>
                    <button
                      v-if="check.commit_sha"
                      type="button"
                      class="pr-sha-btn"
                      data-testid="pr-check-commit"
                      @click="emit('open-commit', check.commit_sha)"
                    >
                      <AppIcon name="commit" :size="11" />
                      Commit {{ shortId(check.commit_sha, 10) }}
                    </button>
                  </div>
                  <div v-if="expandedChecks.has(check.id)" class="pr-steps" data-testid="pr-check-steps">
                    <ul class="space-y-1">
                      <li v-for="step in check.steps" :key="`${check.id}-${step.number}`" class="flex flex-wrap items-center gap-2 text-[11px]">
                        <span class="font-mono text-slate-500">#{{ step.number }}</span>
                        <span class="font-medium text-slate-800">{{ step.name }}</span>
                        <span class="rounded-full px-1.5 py-0.5 font-semibold ring-1 ring-inset" :class="checkStatusClass(step.status)">
                          {{ checkStatusLabel(step.status) }}
                        </span>
                        <span class="text-slate-600">{{ formatDuration(step.duration_ms) }}</span>
                      </li>
                    </ul>
                  </div>
                </div>
              </div>
            </article>
          </div>
          <div v-else class="p-4">
            <EmptyState compact title="No checks reported" description="No local build jobs or provider commit statuses were found for this pull request." />
          </div>
        </template>
      </section>

      <section
        v-else-if="detailTab === 'files'"
        id="pr-panel-files"
        role="tabpanel"
        aria-labelledby="pr-tab-files"
        class="pr-section-panel"
      >
        <div class="mb-3 flex flex-wrap items-center justify-between gap-2">
          <div class="flex flex-wrap items-center gap-2 text-xs text-slate-600">
            <span v-if="filesLoaded" class="badge pr-badge-neutral">{{ files.length }} changed file{{ files.length === 1 ? '' : 's' }}</span>
            <span v-if="viewedFiles.size" class="badge bg-emerald-50 text-emerald-700 ring-emerald-200">{{ viewedFiles.size }} viewed</span>
          </div>
          <div class="inline-flex rounded-lg border border-slate-200 bg-white p-0.5" role="group" aria-label="Diff layout">
            <button
              type="button"
              class="rounded-md px-2.5 py-1 text-[11px] font-semibold"
              :class="diffMode === 'unified' ? 'bg-indigo-600 text-white' : 'text-slate-600 hover:bg-slate-50'"
              :aria-pressed="diffMode === 'unified'"
              data-testid="pr-diff-unified"
              @click="diffMode = 'unified'"
            >
              Unified
            </button>
            <button
              type="button"
              class="rounded-md px-2.5 py-1 text-[11px] font-semibold"
              :class="diffMode === 'split' ? 'bg-indigo-600 text-white' : 'text-slate-600 hover:bg-slate-50'"
              :aria-pressed="diffMode === 'split'"
              data-testid="pr-diff-split"
              @click="diffMode = 'split'"
            >
              Split
            </button>
          </div>
        </div>
        <div v-if="filesPatchLimited" class="mb-3 pr-notice" role="status">
          Diff exceeded the 2 MiB browser patch bound; some patches are omitted.
        </div>
        <div v-if="filesWarnings.length" class="mb-3 pr-notice" role="status">
          <ul class="list-disc space-y-0.5 pl-4">
            <li v-for="(warning, index) in filesWarnings" :key="index">{{ warning }}</li>
          </ul>
        </div>
        <div v-if="filesLoading && !files.length" class="pr-loading" role="status">
          <AppIcon name="loader" :size="16" class="animate-spin" />
          Loading changed files…
        </div>
        <div v-else-if="filesError && !files.length" class="pr-alert" role="alert">
          {{ filesError }}
          <button type="button" class="ml-2 font-semibold underline" @click="loadFiles(true)">Retry</button>
        </div>
        <template v-else>
          <div v-if="filesError" class="pr-errbox" role="alert">{{ filesError }}</div>
          <div v-if="files.length" class="space-y-3" data-testid="pr-files">
            <article
              v-for="(file, index) in files"
              :key="`${file.filename}-${index}`"
              class="overflow-hidden rounded-xl border border-slate-200"
              :data-testid="`pr-file-row-${index}`"
            >
              <div class="pr-file-head">
                <button
                  type="button"
                  class="pr-chevron-btn"
                  :aria-expanded="!collapsedFiles.has(file.filename)"
                  :aria-label="`${collapsedFiles.has(file.filename) ? 'Expand' : 'Collapse'} diff for ${file.filename}`"
                  :data-testid="`pr-file-toggle-${index}`"
                  @click="toggleCollapsed(file.filename)"
                >
                  <AppIcon :name="collapsedFiles.has(file.filename) ? 'chevronRight' : 'chevronDown'" :size="14" />
                </button>
                <span class="badge pr-badge-muted">{{ file.status || 'modified' }}</span>
                <div class="min-w-0 flex-1">
                  <p class="truncate font-mono text-xs text-slate-800">{{ file.filename }}</p>
                  <p v-if="file.previous_filename" class="truncate text-[10px] text-slate-500">Renamed from {{ file.previous_filename }}</p>
                </div>
                <span class="text-[11px] font-semibold text-emerald-700">+{{ file.additions }}</span>
                <span class="text-[11px] font-semibold text-red-700">-{{ file.deletions }}</span>
                <label class="pr-file-toggle">
                  <input
                    type="checkbox"
                    class="h-3.5 w-3.5 rounded border-slate-300 text-indigo-600"
                    :checked="viewedFiles.has(file.filename)"
                    :data-testid="`pr-file-viewed-${index}`"
                    @change="toggleViewed(file.filename)"
                  />
                  Viewed
                </label>
              </div>
              <div v-if="!collapsedFiles.has(file.filename)">
                <template v-if="parsedFor(file).hunks.length">
                  <div
                    v-for="(hunk, hunkIndex) in parsedFor(file).hunks"
                    :key="`${file.filename}-hunk-${hunkIndex}`"
                    class="overflow-x-auto border-t border-slate-200"
                    tabindex="0"
                  >
                    <div class="bg-slate-100 px-3 py-1 font-mono text-[11px] text-slate-600">{{ hunk.header }}</div>
                    <template v-if="diffMode === 'unified'">
                      <div
                        v-for="(line, lineIndex) in hunk.lines"
                        :key="`${file.filename}-u-${hunkIndex}-${lineIndex}`"
                        class="pr-diff-row"
                        :class="unifiedRowClass(line.kind)"
                      >
                        <span class="pr-num">{{ line.oldNumber ?? '' }}</span>
                        <span class="pr-num">{{ line.newNumber ?? '' }}</span>
                        <span
                          class="select-none text-center font-semibold"
                          :class="line.kind === 'add' ? 'text-emerald-700' : line.kind === 'del' ? 'text-red-700' : 'text-slate-500'"
                        >{{ markerFor(line.kind) }}</span>
                        <pre class="pr-diff-text">{{ line.text || ' ' }}</pre>
                      </div>
                    </template>
                    <template v-else>
                      <div
                        v-for="(row, rowIndex) in splitDiffRows(hunk)"
                        :key="`${file.filename}-s-${hunkIndex}-${rowIndex}`"
                        class="grid min-w-[760px] grid-cols-2 border-t border-slate-100 font-mono text-[11px] leading-5"
                      >
                        <div
                          class="grid grid-cols-[3rem_1.25rem_1fr] border-r border-slate-200"
                          :class="row.left ? unifiedRowClass(row.left.kind) : 'bg-slate-50'"
                        >
                          <span class="pr-num">{{ row.left?.oldNumber ?? '' }}</span>
                          <span class="select-none text-center font-semibold" :class="row.left?.kind === 'del' ? 'text-red-700' : 'text-slate-500'">{{ row.left ? markerFor(row.left.kind) : '' }}</span>
                          <pre class="pr-diff-text">{{ row.left ? (row.left.text || ' ') : '' }}</pre>
                        </div>
                        <div class="grid grid-cols-[3rem_1.25rem_1fr]" :class="row.right ? unifiedRowClass(row.right.kind) : 'bg-slate-50'">
                          <span class="pr-num">{{ row.right?.newNumber ?? '' }}</span>
                          <span class="select-none text-center font-semibold" :class="row.right?.kind === 'add' ? 'text-emerald-700' : 'text-slate-500'">{{ row.right ? markerFor(row.right.kind) : '' }}</span>
                          <pre class="pr-diff-text">{{ row.right ? (row.right.text || ' ') : '' }}</pre>
                        </div>
                      </div>
                    </template>
                  </div>
                </template>
                <p v-else-if="file.binary || parsedFor(file).binary" class="px-3 py-3 text-xs text-slate-600">
                  Binary file — no textual diff available.
                </p>
                <pre v-else-if="file.patch" class="pr-pre" tabindex="0"><code>{{ file.patch }}</code></pre>
                <p v-else class="px-3 py-3 text-xs text-slate-500">No textual diff available.</p>
              </div>
            </article>
          </div>
          <div v-else class="p-4">
            <EmptyState compact title="No changed files" />
          </div>
          <div v-if="filesHasMore" class="mt-3 text-center">
            <button type="button" class="btn-secondary text-xs" :disabled="filesLoading" data-testid="pr-files-more" @click="loadMoreFiles">
              <AppIcon v-if="filesLoading" name="loader" :size="13" class="animate-spin" />
              Load more files
            </button>
          </div>
        </template>
      </section>
    </template>

    <BaseModal v-model="teamsOpen" title="Review teams" max-width="lg">
      <div class="space-y-3" data-testid="pr-teams-modal">
        <p class="text-xs text-slate-600">
          Review teams group active project members for reviewer requests and CODEOWNERS matching.
        </p>
        <div v-if="teamsLoading && !reviewTeams.length" class="pr-loading" role="status">
          <AppIcon name="loader" :size="16" class="animate-spin" />
          Loading review teams…
        </div>
        <div v-else-if="teamsError" class="pr-alert" role="alert">
          {{ teamsError }}
          <button type="button" class="ml-2 font-semibold underline" @click="loadTeams">Retry</button>
        </div>
        <ul v-else-if="reviewTeams.length" class="space-y-1.5" data-testid="pr-team-list">
          <li
            v-for="team in reviewTeams"
            :key="team.id"
            class="flex items-start justify-between gap-2 rounded-lg border border-slate-200 px-3 py-2"
            :data-testid="`pr-team-row-${team.slug}`"
          >
            <div class="min-w-0">
              <p class="text-xs font-semibold text-slate-800">
                {{ team.name }} <span class="font-mono font-normal text-slate-500">@{{ team.slug }}</span>
              </p>
              <p class="mt-0.5 break-words text-[11px] text-slate-500">
                {{ team.description || 'No description' }}
                · {{ team.members.length }} member{{ team.members.length === 1 ? '' : 's' }}<span v-if="team.members.length">: {{ team.members.join(', ') }}</span>
              </p>
            </div>
            <button
              type="button"
              class="pr-danger-link"
              :disabled="teamBusy"
              :data-testid="`pr-team-delete-${team.slug}`"
              @click="deleteTeam(team)"
            >
              Remove
            </button>
          </li>
        </ul>
        <p v-else class="pr-muted">No review teams yet.</p>
        <div class="space-y-2 rounded-xl border border-slate-200 p-3" data-testid="pr-team-form">
          <p class="pr-section">New review team</p>
          <div class="flex flex-wrap gap-2">
            <input
              v-model="teamForm.name"
              class="field-input min-w-[9rem] flex-1 py-1.5 text-xs"
              placeholder="Team name"
              aria-label="Team name"
              data-testid="pr-team-name"
            />
            <input
              v-model="teamForm.slug"
              class="field-input w-40 py-1.5 font-mono text-xs"
              placeholder="slug (optional)"
              aria-label="Team slug"
              data-testid="pr-team-slug"
            />
          </div>
          <input
            v-model="teamForm.members"
            class="field-input py-1.5 text-xs"
            placeholder="Members (comma-separated usernames)"
            aria-label="Team members"
            data-testid="pr-team-members"
          />
          <button type="button" class="btn-primary pr-btn" :disabled="teamBusy" data-testid="pr-team-create" @click="createTeam">
            Create team
          </button>
          <p v-if="teamError" class="text-xs font-medium text-red-700" role="alert" data-testid="pr-team-error">{{ teamError }}</p>
        </div>
      </div>
      <template #footer>
        <button type="button" class="btn-secondary" @click="teamsOpen = false">Close</button>
      </template>
    </BaseModal>

    <BaseModal v-model="logOpen" :title="logTitle" max-width="lg">
      <div v-if="logLoading" class="pr-loading" role="status">
        <AppIcon name="loader" :size="16" class="animate-spin" />
        Loading job log…
      </div>
      <div v-else-if="logError" class="pr-alert" role="alert">
        {{ logError }}
      </div>
      <pre
        v-else
        class="pr-log-pre"
        tabindex="0"
        data-testid="pr-log-content"
      ><code>{{ logText || 'No log output was returned for this job.' }}</code></pre>
      <template #footer>
        <button type="button" class="btn-secondary" @click="logOpen = false">Close</button>
      </template>
    </BaseModal>
  </div>
</template>
