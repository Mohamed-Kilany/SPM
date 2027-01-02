<script setup lang="ts">
import {
  computed,
  defineAsyncComponent,
  nextTick,
  onBeforeUnmount,
  onMounted,
  reactive,
  ref,
  watch,
} from 'vue'
import { useRoute, useRouter } from 'vue-router'
import AppIcon from '../AppIcon.vue'
import BaseModal from '../BaseModal.vue'
import EmptyState from './EmptyState.vue'
import { useWorkspaceStore } from '../../stores/workspaceStore'
import { useAuthStore } from '../../stores/authStore'
import { useToastStore } from '../../stores/toastStore'
import { api } from '../../api/client'
import { formatDateTime, shortId, timeAgo } from '../../lib/format'
import {
  highlightLines,
  languageFromPath,
  languageLabel,
  MAX_HIGHLIGHT_LINES,
  type SyntaxTokenKind,
} from '../../lib/highlight'
import { mergeBoxBlockReason, mergeBoxMethods, mergeMethodLabel } from '../../lib/merge'
import type {
  CodeSearchResult,
  GitBranch,
  GitCommit,
  GitTag,
  MergeStrategy,
  PullRequest,
  PullRequestMergeBox,
  RepositoryBlameResponse,
  RepositoryBranch,
  RepositoryCommit,
  RepositoryFile,
  RepositoryTreeEntry,
  RepositoryTreeResponse,
} from '../../types/workspace'

// The PR list/detail view, diff renderer, checks UI and code search are loaded
// only when their tab is opened, keeping the initial workspace chunk within
// the offline performance budget.
const WorkspacePullRequests = defineAsyncComponent(() => import('./WorkspacePullRequests.vue'))
const WorkspaceCodeSearch = defineAsyncComponent(() => import('./WorkspaceCodeSearch.vue'))

const store = useWorkspaceStore()
const auth = useAuthStore()
const toast = useToastStore()
const router = useRouter()
const route = useRoute()

const canWriteCode = computed(() => auth.can(store.projectId, 'code.write'))
const canMerge = computed(() => auth.can(store.projectId, 'pr.merge'))
const canReview = computed(() => auth.can(store.projectId, 'pr.review'))

type CodeView = 'source' | 'search' | 'commits' | 'branches' | 'tags' | 'pull-requests'
const activeView = ref<CodeView>('source')
const searchResultCount = ref(0)

const TREE_PAGE_SIZE = 200

const selectedRepoId = ref('')
const selectedRef = ref('')
const currentPath = ref('')

const tree = ref<RepositoryTreeResponse | null>(null)
const treeLoading = ref(false)
const treeLoadingMore = ref(false)
const treeError = ref('')
const treeQuery = ref('')
const treeTotal = ref(0)
const treeHasMore = ref(false)
let treeSearchTimer: ReturnType<typeof setTimeout> | undefined
let treeGeneration = 0

const selectedFile = ref<RepositoryFile | null>(null)
const fileLoading = ref(false)
const fileError = ref('')
const blameMode = ref(false)
const blameLoading = ref(false)
const blameError = ref('')
const blame = ref<RepositoryBlameResponse | null>(null)
const rawMode = ref(false)
const copyBusy = ref(false)
const downloadBusy = ref(false)
const activeLine = ref<number | null>(null)
let fileGeneration = 0

const commitPathFilter = ref('')

const liveBranches = ref<RepositoryBranch[]>([])
const liveCommits = ref<RepositoryCommit[]>([])
const liveTags = ref<GitTag[]>([])
const liveLoading = ref(false)
const branchesError = ref('')
const commitsError = ref('')
const tagsError = ref('')
const branchSource = ref<'provider' | 'cache'>('provider')
const commitSource = ref<'provider' | 'cache'>('provider')
const branchPage = ref(1)
const commitPage = ref(1)
const tagPage = ref(1)
const branchesHasMore = ref(false)
const commitsHasMore = ref(false)
const tagsHasMore = ref(false)
const listMoreBusy = ref('')

const provisionBusy = ref(false)
const syncBusy = ref(false)

const prRefreshKey = ref(0)

const branchModal = ref(false)
const branchBusy = ref(false)
const branchError = ref('')
const branchForm = reactive({ repository_id: '', work_item_id: '', name: '' })

const prModal = ref(false)
const prBusy = ref(false)
const prError = ref('')
const prForm = reactive({
  repository_id: '',
  work_item_id: '',
  title: '',
  description: '',
  source_branch_id: '',
  target_branch: 'main',
})

const mergeOpen = ref(false)
const mergeBusy = ref(false)
const mergeTarget = ref<PullRequest | null>(null)
const mergeSha = ref('')
const mergeBox = ref<PullRequestMergeBox | null>(null)
const mergeBoxLoading = ref(false)
const mergeBoxError = ref('')
const mergeMethod = ref<MergeStrategy>('merge')
const mergeCommitMessage = ref('')
const mergeDeleteBranch = ref(false)
const mergeError = ref('')
let mergeLoadGeneration = 0

const mergeAllowedMethods = computed(() => mergeBoxMethods(mergeBox.value).allowed)
const mergeBlockedReason = computed(() => mergeBoxBlockReason(mergeBox.value))
const mergeConfirmDisabled = computed(
  () =>
    mergeBusy.value ||
    mergeBoxLoading.value ||
    Boolean(mergeBoxError.value) ||
    !mergeBox.value ||
    Boolean(mergeBlockedReason.value),
)
const mergeDisabledTitle = computed(() => {
  if (mergeBoxLoading.value) return 'Checking merge policy'
  if (mergeBoxError.value) return `Merge policy could not be loaded: ${mergeBoxError.value}`
  if (mergeBlockedReason.value) return mergeBlockedReason.value
  if (!mergeBox.value) return 'Merge policy is not available'
  return ''
})

const repositories = computed(() => store.repositories)
const selectedRepository = computed(
  () => repositories.value.find((repo) => repo.id === selectedRepoId.value) ?? repositories.value[0] ?? null,
)
const effectiveRef = computed(
  () => selectedRef.value || selectedRepository.value?.default_branch || 'main',
)

const branchOptions = computed(() => {
  const names = new Set<string>()
  const repository = selectedRepository.value
  if (repository?.default_branch) names.add(repository.default_branch)
  for (const branch of liveBranches.value) names.add(branch.name)
  for (const branch of store.branches) {
    if (!repository || branch.repository_id === repository.id) names.add(branch.name)
  }
  return [...names].sort((a, b) => a.localeCompare(b))
})

const sortedTreeEntries = computed(() =>
  [...(tree.value?.entries ?? [])].sort((a, b) => {
    if (a.type === b.type) return a.name.localeCompare(b.name)
    return a.type === 'dir' ? -1 : 1
  }),
)

const breadcrumbs = computed(() => {
  const parts = currentPath.value.split('/').filter(Boolean)
  return parts.map((part, index) => ({
    name: part,
    path: parts.slice(0, index + 1).join('/'),
  }))
})

const fileLines = computed(() => {
  const content = selectedFile.value?.content ?? ''
  if (!content) return []
  return content.replace(/\r\n/g, '\n').replace(/\n$/, '').split('\n')
})

const fileViewable = computed(() => {
  const file = selectedFile.value
  return Boolean(file && file.type === 'file' && !file.binary && !file.too_large)
})

const fileLanguage = computed(() => languageFromPath(selectedFile.value?.path ?? ''))
const fileLanguageLabel = computed(() => languageLabel(fileLanguage.value))

const displayLineCount = computed(() => Math.min(fileLines.value.length, MAX_HIGHLIGHT_LINES))
const linesTruncated = computed(() => fileLines.value.length > MAX_HIGHLIGHT_LINES)
const lineNumbers = computed(() =>
  Array.from({ length: displayLineCount.value }, (_, index) => index + 1),
)

const highlightedLines = computed(() => {
  if (!fileViewable.value || rawMode.value) return []
  return highlightLines(fileLines.value.slice(0, displayLineCount.value), fileLanguage.value)
})

const blameByLine = computed(() => {
  const map = new Map<number, RepositoryBlameResponse['lines'][number]>()
  for (const line of blame.value?.lines ?? []) map.set(line.line, line)
  return map
})

const displayedBlame = computed(() =>
  lineNumbers.value.map((line) => ({ line, blame: blameByLine.value.get(line) ?? null })),
)

const workItems = computed(() => store.workItems)
const workItemByID = computed(() => {
  const map = new Map<string, (typeof workItems.value)[number]>()
  for (const item of workItems.value) map.set(item.id, item)
  return map
})

const pullRequests = computed(() =>
  [...store.pullRequests].sort((a, b) => b.number - a.number),
)
const openPullRequests = computed(
  () =>
    pullRequests.value.filter(
      (pr) =>
        (!selectedRepository.value || pr.repository_id === selectedRepository.value.id) &&
        pr.status === 'open',
    ).length,
)
const availablePrBranches = computed(() =>
  store.branches.filter(
    (branch) =>
      branch.repository_id === prForm.repository_id &&
      (!prForm.work_item_id || branch.work_item_id === prForm.work_item_id),
  ),
)

const views = computed<Array<{ key: CodeView; label: string; count: number }>>(() => [
  { key: 'source', label: 'Source', count: sortedTreeEntries.value.length },
  { key: 'search', label: 'Search', count: searchResultCount.value },
  { key: 'commits', label: 'Commits', count: liveCommits.value.length },
  { key: 'branches', label: 'Branches', count: branchOptions.value.length },
  { key: 'tags', label: 'Tags', count: liveTags.value.length },
  { key: 'pull-requests', label: 'Pull requests', count: openPullRequests.value },
])

function syncStatusLabel(status?: string): string {
  switch (status) {
    case 'ok':
      return 'Synced'
    case 'missing':
      return 'Missing in Gitea'
    case 'renamed':
      return 'Renamed in Gitea'
    case 'error':
      return 'Sync error'
    case 'never':
    default:
      return 'Never synced'
  }
}

function syncStatusClass(status?: string): string {
  switch (status) {
    case 'ok':
      return 'bg-emerald-50 text-emerald-700 ring-emerald-200'
    case 'missing':
    case 'renamed':
      return 'bg-amber-50 text-amber-700 ring-amber-200'
    case 'error':
      return 'bg-red-50 text-red-700 ring-red-200'
    default:
      return 'bg-slate-100 text-slate-600 ring-slate-200'
  }
}

function cachedBranchRows(repositoryId: string): RepositoryBranch[] {
  return store.branches
    .filter((branch) => branch.repository_id === repositoryId && branch.status !== 'deleted')
    .map((branch) => ({
      name: branch.name,
      commit_sha: branch.head_commit_sha,
      commit_message: branch.commit_message || '',
      protected: Boolean(branch.protected),
      updated_at: branch.updated_at,
    }))
}

function cachedCommitRows(repositoryId: string): RepositoryCommit[] {
  return store.commits
    .filter((commit) => commit.repository_id === repositoryId)
    .map((commit: GitCommit) => ({
      sha: commit.sha,
      message: commit.message,
      author_name: commit.author_name,
      author_email: commit.author_email,
      committed_at: commit.committed_at,
    }))
}

function cachedTagRows(repositoryId: string): GitTag[] {
  return (store.tags ?? []).filter((tag) => tag.repository_id === repositoryId)
}

function linkedItem(id: string | null): string {
  if (!id) return ''
  return workItemByID.value.get(id)?.key ?? ''
}

function linkedBranch(name: string): GitBranch | undefined {
  return store.branches.find(
    (branch) => branch.repository_id === selectedRepository.value?.id && branch.name === name,
  )
}

function branchWorkItem(name: string): string | null {
  return linkedBranch(name)?.work_item_id ?? null
}

function branchLink(name: string): string {
  const id = branchWorkItem(name)
  return id ? linkedItem(id) : ''
}

function openWorkItem(id: string | null): void {
  if (!id) return
  void router.push({
    name: 'workspace',
    params: { id: store.projectId },
    query: { tab: 'board', item: id },
  })
}

function formatBytes(value: number): string {
  if (!Number.isFinite(value) || value <= 0) return '0 B'
  const units = ['B', 'KB', 'MB', 'GB']
  let size = value
  let unit = 0
  while (size >= 1024 && unit < units.length - 1) {
    size /= 1024
    unit += 1
  }
  return `${unit === 0 ? Math.round(size) : size.toFixed(1)} ${units[unit]}`
}

function ensureRepositorySelected(): void {
  if (!repositories.value.length) return
  if (!selectedRepoId.value || !repositories.value.some((repo) => repo.id === selectedRepoId.value)) {
    selectedRepoId.value = repositories.value[0].id
  }
  if (!selectedRef.value) {
    selectedRef.value = selectedRepository.value?.default_branch || 'main'
  }
}

async function loadTree(reset = true): Promise<void> {
  const repository = selectedRepository.value
  if (!repository) return
  const generation = reset ? ++treeGeneration : treeGeneration
  const offset = reset ? 0 : (tree.value?.entries.length ?? 0)
  if (reset) {
    treeLoading.value = true
    treeLoadingMore.value = false
  } else {
    treeLoadingMore.value = true
  }
  treeError.value = ''
  try {
    const response = await api.getRepositoryTree(
      store.projectId,
      repository.id,
      effectiveRef.value,
      currentPath.value,
      { offset, limit: TREE_PAGE_SIZE, q: treeQuery.value.trim() },
    )
    if (generation !== treeGeneration) return
    if (reset || !tree.value) {
      tree.value = response
    } else {
      const seen = new Set(tree.value.entries.map((entry) => entry.path))
      tree.value = {
        ...tree.value,
        entries: [
          ...tree.value.entries,
          ...response.entries.filter((entry) => !seen.has(entry.path)),
        ],
        total: response.total,
        offset: response.offset,
        limit: response.limit,
        has_more: response.has_more,
      }
    }
    treeTotal.value = response.total
    treeHasMore.value = response.has_more
  } catch (error) {
    if (generation !== treeGeneration) return
    if (reset) {
      tree.value = null
      treeTotal.value = 0
      treeHasMore.value = false
    }
    treeError.value = error instanceof Error ? error.message : 'Failed to load repository'
  } finally {
    if (reset) {
      if (generation === treeGeneration) treeLoading.value = false
    } else {
      treeLoadingMore.value = false
    }
  }
}

function queueTreeSearch(): void {
  if (treeSearchTimer) clearTimeout(treeSearchTimer)
  treeSearchTimer = setTimeout(() => {
    treeSearchTimer = undefined
    void loadTree(true)
  }, 250)
}

function applyTreeSearch(): void {
  if (treeSearchTimer) {
    clearTimeout(treeSearchTimer)
    treeSearchTimer = undefined
  }
  void loadTree(true)
}

function clearTreeSearch(): void {
  treeQuery.value = ''
  applyTreeSearch()
}

function loadMoreTree(): void {
  if (treeLoadingMore.value || !treeHasMore.value) return
  void loadTree(false)
}

function resetTreeSearchState(): void {
  if (treeSearchTimer) {
    clearTimeout(treeSearchTimer)
    treeSearchTimer = undefined
  }
  treeQuery.value = ''
}

async function loadLive(): Promise<void> {
  const repository = selectedRepository.value
  if (!repository) return
  liveLoading.value = true
  branchesError.value = ''
  commitsError.value = ''
  tagsError.value = ''
  branchPage.value = 1
  commitPage.value = 1
  tagPage.value = 1
  const fallbackBranches = cachedBranchRows(repository.id)
  const fallbackCommits = cachedCommitRows(repository.id)
  const fallbackTags = cachedTagRows(repository.id)
  try {
    const [branchResult, commitResult, tagResult] = await Promise.allSettled([
      api.getRepositoryBranches(store.projectId, repository.id, 1, 50),
      api.getRepositoryCommits(
        store.projectId,
        repository.id,
        effectiveRef.value,
        1,
        50,
        commitPathFilter.value,
      ),
      api.getRepositoryTags(store.projectId, repository.id, 1, 50),
    ])
    if (branchResult.status === 'fulfilled') {
      liveBranches.value = branchResult.value.branches
      branchesHasMore.value = Boolean(branchResult.value.has_more)
      branchSource.value = branchResult.value.source === 'cache' ? 'cache' : 'provider'
    } else if (fallbackBranches.length) {
      liveBranches.value = fallbackBranches
      branchesHasMore.value = false
      branchSource.value = 'cache'
    } else {
      liveBranches.value = []
      branchesHasMore.value = false
      branchSource.value = 'provider'
      branchesError.value =
        branchResult.reason instanceof Error ? branchResult.reason.message : 'Failed to load branches'
    }
    if (commitResult.status === 'fulfilled') {
      liveCommits.value = commitResult.value.commits
      commitsHasMore.value = Boolean(commitResult.value.has_more)
      commitSource.value = commitResult.value.source === 'cache' ? 'cache' : 'provider'
    } else if (!commitPathFilter.value && fallbackCommits.length) {
      liveCommits.value = fallbackCommits
      commitsHasMore.value = false
      commitSource.value = 'cache'
    } else {
      liveCommits.value = []
      commitsHasMore.value = false
      commitSource.value = 'provider'
      commitsError.value =
        commitResult.reason instanceof Error ? commitResult.reason.message : 'Failed to load commits'
    }
    if (tagResult.status === 'fulfilled') {
      liveTags.value = tagResult.value.tags
      tagsHasMore.value = Boolean(tagResult.value.has_more)
    } else if (fallbackTags.length) {
      liveTags.value = fallbackTags
      tagsHasMore.value = false
    } else {
      liveTags.value = []
      tagsHasMore.value = false
      tagsError.value = tagResult.reason instanceof Error ? tagResult.reason.message : 'Failed to load tags'
    }
  } finally {
    liveLoading.value = false
  }
}

async function loadMoreCommits(): Promise<void> {
  const repository = selectedRepository.value
  if (!repository || listMoreBusy.value) return
  listMoreBusy.value = 'commits'
  try {
    const nextPage = commitPage.value + 1
    const response = await api.getRepositoryCommits(
      store.projectId,
      repository.id,
      effectiveRef.value,
      nextPage,
      50,
      commitPathFilter.value,
    )
    const seen = new Set(liveCommits.value.map((commit) => commit.sha))
    liveCommits.value = [
      ...liveCommits.value,
      ...response.commits.filter((commit) => !seen.has(commit.sha)),
    ]
    commitPage.value = nextPage
    commitsHasMore.value = Boolean(response.has_more)
    commitSource.value = response.source === 'cache' ? 'cache' : 'provider'
  } catch (error) {
    toast.error(error instanceof Error ? error.message : 'Failed to load more commits', 'Source control')
  } finally {
    listMoreBusy.value = ''
  }
}

async function loadMoreBranches(): Promise<void> {
  const repository = selectedRepository.value
  if (!repository || listMoreBusy.value) return
  listMoreBusy.value = 'branches'
  try {
    const nextPage = branchPage.value + 1
    const response = await api.getRepositoryBranches(store.projectId, repository.id, nextPage, 50)
    const seen = new Set(liveBranches.value.map((branch) => branch.name))
    liveBranches.value = [
      ...liveBranches.value,
      ...response.branches.filter((branch) => !seen.has(branch.name)),
    ]
    branchPage.value = nextPage
    branchesHasMore.value = Boolean(response.has_more)
    branchSource.value = response.source === 'cache' ? 'cache' : 'provider'
  } catch (error) {
    toast.error(error instanceof Error ? error.message : 'Failed to load more branches', 'Source control')
  } finally {
    listMoreBusy.value = ''
  }
}

async function loadMoreTags(): Promise<void> {
  const repository = selectedRepository.value
  if (!repository || listMoreBusy.value) return
  listMoreBusy.value = 'tags'
  try {
    const nextPage = tagPage.value + 1
    const response = await api.getRepositoryTags(store.projectId, repository.id, nextPage, 50)
    const seen = new Set(liveTags.value.map((tag) => tag.id))
    liveTags.value = [...liveTags.value, ...response.tags.filter((tag) => !seen.has(tag.id))]
    tagPage.value = nextPage
    tagsHasMore.value = Boolean(response.has_more)
  } catch (error) {
    toast.error(error instanceof Error ? error.message : 'Failed to load more tags', 'Source control')
  } finally {
    listMoreBusy.value = ''
  }
}

async function loadRepository(): Promise<void> {
  if (!selectedRepository.value) return
  await Promise.all([loadTree(), loadLive()])
}

function resetFileModes(): void {
  blameMode.value = false
  blameLoading.value = false
  blameError.value = ''
  blame.value = null
  rawMode.value = false
  activeLine.value = null
}

function clearFileSelection(): void {
  fileGeneration++
  selectedFile.value = null
  fileError.value = ''
  fileLoading.value = false
  resetFileModes()
}

function scrollToLine(line: number): void {
  const maxLine = Math.max(displayLineCount.value, 1)
  const target = Math.min(Math.max(line, 1), maxLine)
  activeLine.value = target
  const element = document.getElementById(`code-line-${target}`)
  if (!element) return
  element.scrollIntoView({ behavior: 'smooth', block: 'center' })
}

async function loadBlame(generation = fileGeneration): Promise<void> {
  const repository = selectedRepository.value
  const file = selectedFile.value
  if (!repository || !file || !fileViewable.value) return
  blameLoading.value = true
  blameError.value = ''
  try {
    const response = await api.getRepositoryBlame(
      store.projectId,
      repository.id,
      effectiveRef.value,
      file.path,
    )
    if (generation !== fileGeneration) return
    blame.value = response
  } catch (error) {
    if (generation !== fileGeneration) return
    blame.value = null
    blameError.value = error instanceof Error ? error.message : 'Failed to load blame'
  } finally {
    if (generation === fileGeneration) blameLoading.value = false
  }
}

function toggleBlame(): void {
  const file = selectedFile.value
  if (!file || !fileViewable.value) return
  if (blameMode.value) {
    blameMode.value = false
    return
  }
  rawMode.value = false
  blameMode.value = true
  if (blame.value && blame.value.path === file.path && blame.value.ref === effectiveRef.value) return
  void loadBlame()
}

function toggleRaw(): void {
  if (!fileViewable.value) return
  if (rawMode.value) {
    rawMode.value = false
    return
  }
  rawMode.value = true
  blameMode.value = false
}

async function openFile(
  path: string,
  line: number | null = null,
  withBlame = false,
): Promise<void> {
  const repository = selectedRepository.value
  if (!repository || !path) return
  const generation = ++fileGeneration
  fileLoading.value = true
  fileError.value = ''
  selectedFile.value = null
  resetFileModes()
  try {
    const file = await api.getRepositoryFile(
      store.projectId,
      repository.id,
      effectiveRef.value,
      path,
    )
    if (generation !== fileGeneration) return
    selectedFile.value = file
    if (withBlame && file.type === 'file' && !file.binary && !file.too_large) {
      blameMode.value = true
      void loadBlame(generation)
    }
    if (line && line > 0) {
      await nextTick()
      scrollToLine(line)
    }
  } catch (error) {
    if (generation !== fileGeneration) return
    fileError.value = error instanceof Error ? error.message : 'Failed to load file'
  } finally {
    if (generation === fileGeneration) fileLoading.value = false
  }
}

async function writeClipboard(text: string): Promise<void> {
  if (navigator.clipboard?.writeText) {
    await navigator.clipboard.writeText(text)
    return
  }
  const area = document.createElement('textarea')
  area.value = text
  area.setAttribute('readonly', '')
  area.style.position = 'fixed'
  area.style.opacity = '0'
  document.body.appendChild(area)
  area.select()
  const copied = document.execCommand('copy')
  area.remove()
  if (!copied) throw new Error('Clipboard is unavailable')
}

async function copyFileContent(): Promise<void> {
  const file = selectedFile.value
  if (!file || !fileViewable.value) return
  copyBusy.value = true
  try {
    await writeClipboard(file.content)
    toast.success('File contents copied.', 'Source control')
  } catch {
    toast.error('Unable to copy file contents.', 'Source control')
  } finally {
    copyBusy.value = false
  }
}

function linePermalink(line: number): string {
  const query: Record<string, string> = { tab: 'code' }
  if (selectedRepository.value) query.repo = selectedRepository.value.id
  if (effectiveRef.value) query.ref = effectiveRef.value
  if (selectedFile.value?.path) query.file = selectedFile.value.path
  if (line > 0) query.line = String(line)
  if (blameMode.value && !rawMode.value) query.blame = '1'
  const resolved = router.resolve({
    name: 'workspace',
    params: { id: store.projectId },
    query,
  })
  return `${window.location.origin}${resolved.href}`
}

async function copyLinePermalink(line: number): Promise<void> {
  activeLine.value = line
  const url = linePermalink(line)
  try {
    window.history.replaceState(window.history.state, '', url)
    await writeClipboard(url)
    toast.success(`Permalink to line ${line} copied.`, 'Source control')
  } catch {
    toast.error('Unable to copy the permalink.', 'Source control')
  }
}

function blameLineTitle(line: number): string {
  const entry = blameByLine.value.get(line)
  if (!entry) return ''
  const author = entry.author_name || entry.author_email || 'Unknown author'
  const when = entry.committed_at ? formatDateTime(entry.committed_at) : 'Unknown date'
  return `${author} · ${when}${entry.message ? ` · ${entry.message}` : ''}`
}

async function downloadSelectedFile(): Promise<void> {
  const repository = selectedRepository.value
  const file = selectedFile.value
  if (!repository || !file || downloadBusy.value) return
  downloadBusy.value = true
  try {
    const result = await api.downloadRepositoryRaw(
      store.projectId,
      repository.id,
      effectiveRef.value,
      file.path,
    )
    const url = URL.createObjectURL(result.blob)
    const anchor = document.createElement('a')
    anchor.href = url
    anchor.download = result.filename || file.name || 'download'
    document.body.appendChild(anchor)
    anchor.click()
    anchor.remove()
    window.setTimeout(() => URL.revokeObjectURL(url), 1000)
  } catch (error) {
    toast.error(error instanceof Error ? error.message : 'Failed to download file', 'Source control')
  } finally {
    downloadBusy.value = false
  }
}

function openHistory(path: string): void {
  if (!path) return
  commitPathFilter.value = path
  activeView.value = 'commits'
  void loadLive()
}

function clearCommitPathFilter(): void {
  commitPathFilter.value = ''
  void loadLive()
}

function tokenClass(kind: SyntaxTokenKind): string {
  switch (kind) {
    case 'keyword':
      return 'text-violet-700'
    case 'string':
      return 'text-emerald-700'
    case 'comment':
      return 'italic text-slate-400'
    case 'number':
      return 'text-amber-700'
    case 'literal':
      return 'text-sky-700'
    case 'type':
      return 'text-cyan-700'
    case 'property':
      return 'text-indigo-700'
    case 'tag':
      return 'text-rose-700'
    case 'attr':
      return 'text-amber-700'
    case 'meta':
      return 'text-slate-500'
    case 'addition':
      return 'bg-emerald-50 text-emerald-800'
    case 'deletion':
      return 'bg-red-50 text-red-800'
    default:
      return ''
  }
}

function openEntry(entry: RepositoryTreeEntry): void {
  if (entry.type === 'dir') {
    currentPath.value = entry.path
    clearFileSelection()
    resetTreeSearchState()
    void loadTree()
    return
  }
  void openFile(entry.path)
}

function goToPath(path: string): void {
  currentPath.value = path
  clearFileSelection()
  resetTreeSearchState()
  void loadTree()
}

function onRepositoryChange(): void {
  selectedRef.value = selectedRepository.value?.default_branch || 'main'
  currentPath.value = ''
  commitPathFilter.value = ''
  treeError.value = ''
  clearFileSelection()
  resetTreeSearchState()
  void loadRepository()
}

async function changeRef(): Promise<void> {
  currentPath.value = ''
  clearFileSelection()
  resetTreeSearchState()
  await loadRepository()
}

async function selectRef(name: string): Promise<void> {
  selectedRef.value = name
  activeView.value = 'source'
  await changeRef()
}

async function refreshRepository(): Promise<void> {
  try {
    await store.refresh()
    await loadRepository()
    toast.success('Repository refreshed.', 'Source control')
  } catch (error) {
    toast.error(error instanceof Error ? error.message : 'Failed to refresh repository', 'Source control')
  }
}

async function repairRepository(): Promise<void> {
  if (!canWriteCode.value) return
  const repository = selectedRepository.value
  if (!repository || provisionBusy.value) return
  provisionBusy.value = true
  try {
    await api.provisionRepository(store.projectId, repository.id)
    await store.refresh()
    await loadRepository()
    toast.success('Repository and webhook repaired.', 'Source control')
  } catch (error) {
    toast.error(error instanceof Error ? error.message : 'Failed to repair repository', 'Source control')
  } finally {
    provisionBusy.value = false
  }
}

async function syncRepository(): Promise<void> {
  if (!canWriteCode.value) return
  const repository = selectedRepository.value
  if (!repository || syncBusy.value) return
  syncBusy.value = true
  try {
    const result = await api.syncRepository(store.projectId, repository.id)
    await store.refresh()
    await loadRepository()
    if (result.sync_status === 'ok') {
      toast.success(
        `Repository synchronized from Gitea: ${result.branch_count} branches, ${result.tag_count} tags.`,
        'Source control',
      )
    } else {
      toast.error(result.last_sync_error || `Repository sync ${result.sync_status}.`, 'Source control')
    }
  } catch (error) {
    toast.error(error instanceof Error ? error.message : 'Failed to synchronize repository', 'Source control')
  } finally {
    syncBusy.value = false
  }
}

async function openSearchResult(result: CodeSearchResult): Promise<void> {
  if (!repositories.value.some((repo) => repo.id === result.repository_id)) return
  selectedRepoId.value = result.repository_id
  selectedRef.value = result.branch || selectedRepository.value?.default_branch || 'main'
  currentPath.value = result.path.includes('/') ? result.path.slice(0, result.path.lastIndexOf('/')) : ''
  commitPathFilter.value = ''
  clearFileSelection()
  resetTreeSearchState()
  activeView.value = 'source'
  void loadTree()
  await openFile(result.path, result.line)
}

async function openCommitFromPr(sha: string): Promise<void> {
  if (!sha) return
  selectedRef.value = sha
  currentPath.value = ''
  selectedFile.value = null
  activeView.value = 'source'
  await loadTree(true)
}

function openBranchModal(): void {
  if (!canWriteCode.value) return
  const item = workItems.value[0]
  Object.assign(branchForm, {
    repository_id: selectedRepository.value?.id ?? repositories.value[0]?.id ?? '',
    work_item_id: item?.id ?? '',
    name: item ? `feature/${item.key.toLowerCase()}` : '',
  })
  branchError.value = ''
  branchModal.value = true
}

async function saveBranch(): Promise<void> {
  if (!canWriteCode.value) return
  if (!branchForm.repository_id || !branchForm.work_item_id || !branchForm.name.trim()) {
    branchError.value = 'Repository, work item and branch name are required.'
    return
  }
  branchBusy.value = true
  branchError.value = ''
  try {
    await api.createBranch(store.projectId, {
      repository_id: branchForm.repository_id,
      work_item_id: branchForm.work_item_id,
      name: branchForm.name.trim(),
      head_commit_sha: '',
      created_by: null,
    })
    branchModal.value = false
    activeView.value = 'branches'
    await store.refresh()
    await loadLive()
    toast.success('Branch created in the internal Git engine and linked to its work item.', 'Source control')
  } catch (error) {
    branchError.value = error instanceof Error ? error.message : 'Failed to create branch'
  } finally {
    branchBusy.value = false
  }
}

function openPrModal(): void {
  if (!canWriteCode.value) return
  const item = workItems.value[0]
  const repositoryId = selectedRepository.value?.id ?? repositories.value[0]?.id ?? ''
  const branch = store.branches.find(
    (entry) => entry.repository_id === repositoryId && entry.work_item_id === item?.id,
  )
  Object.assign(prForm, {
    repository_id: repositoryId,
    work_item_id: item?.id ?? '',
    title: item?.title ?? '',
    description: '',
    source_branch_id: branch?.id ?? '',
    target_branch: selectedRepository.value?.default_branch ?? 'main',
  })
  prError.value = ''
  prModal.value = true
}

async function savePr(): Promise<void> {
  if (!canWriteCode.value) return
  if (!prForm.repository_id || !prForm.work_item_id || !prForm.title.trim()) {
    prError.value = 'Repository, work item and title are required.'
    return
  }
  if (!prForm.source_branch_id) {
    prError.value = 'Select the linked branch that contains the change.'
    return
  }
  prBusy.value = true
  prError.value = ''
  try {
    const created = await api.createPullRequest(store.projectId, {
      repository_id: prForm.repository_id,
      work_item_id: prForm.work_item_id,
      number: 0,
      title: prForm.title.trim(),
      description: prForm.description,
      source_branch_id: prForm.source_branch_id,
      target_branch: prForm.target_branch.trim() || 'main',
      author: '',
      status: 'open',
      review_status: 'pending',
      merge_commit_sha: '',
    })
    prModal.value = false
    selectedRepoId.value = prForm.repository_id
    selectedRef.value = prForm.target_branch.trim() || selectedRepository.value?.default_branch || 'main'
    activeView.value = 'pull-requests'
    prRefreshKey.value += 1
    await store.refresh()
    await loadLive()
    toast.success(`Pull request #${created.number} opened.`, 'Source control')
  } catch (error) {
    prError.value = error instanceof Error ? error.message : 'Failed to open pull request'
  } finally {
    prBusy.value = false
  }
}

async function loadMergeBox(pr: PullRequest): Promise<void> {
  const generation = ++mergeLoadGeneration
  mergeBoxLoading.value = true
  mergeBoxError.value = ''
  try {
    const detail = await api.getPullRequest(store.projectId, pr.id)
    if (generation !== mergeLoadGeneration) return
    const box = detail.merge_box ?? null
    mergeBox.value = box
    const methods = mergeBoxMethods(box)
    mergeMethod.value = methods.defaultMethod
    mergeDeleteBranch.value = box?.delete_branch_on_merge ?? false
  } catch (error) {
    if (generation !== mergeLoadGeneration) return
    mergeBox.value = null
    mergeBoxError.value = error instanceof Error ? error.message : 'Failed to evaluate merge policy'
  } finally {
    if (generation === mergeLoadGeneration) mergeBoxLoading.value = false
  }
}

function openMerge(pr: PullRequest): void {
  if (!canMerge.value) return
  mergeTarget.value = pr
  mergeSha.value = ''
  mergeBox.value = null
  mergeBoxError.value = ''
  mergeError.value = ''
  mergeMethod.value = 'merge'
  mergeCommitMessage.value = ''
  mergeDeleteBranch.value = false
  mergeOpen.value = true
  void loadMergeBox(pr)
}

watch(mergeOpen, (open) => {
  if (!open) mergeLoadGeneration += 1
})

async function confirmMerge(): Promise<void> {
  if (!canMerge.value) return
  const pr = mergeTarget.value
  if (!pr || mergeConfirmDisabled.value) return
  mergeBusy.value = true
  mergeError.value = ''
  try {
    await api.mergePullRequest(store.projectId, pr.id, {
      merge_commit_sha: mergeSha.value.trim() || undefined,
      strategy: mergeMethod.value,
      commit_message: mergeCommitMessage.value.trim() || undefined,
      delete_branch: mergeDeleteBranch.value,
    })
    mergeOpen.value = false
    prRefreshKey.value += 1
    await store.refresh()
    await loadLive()
    toast.success(`PR #${pr.number} merged and recorded.`, 'Merge complete')
  } catch (error) {
    mergeError.value = error instanceof Error ? error.message : 'Merge failed'
    toast.error(mergeError.value, 'Source control')
  } finally {
    mergeBusy.value = false
  }
}

function applyDeepLink(): void {
  const repoId = String(route.query.repo ?? '')
  if (repoId && repositories.value.some((repo) => repo.id === repoId)) {
    selectedRepoId.value = repoId
  }
  const ref = String(route.query.ref ?? '')
  if (ref) selectedRef.value = ref

  if (route.query.pr) activeView.value = 'pull-requests'
  else if (route.query.branch) activeView.value = 'branches'
  else if (route.query.commit) activeView.value = 'commits'
  else if (route.query.file) activeView.value = 'source'

  const file = String(route.query.file ?? '')
  if (file) {
    currentPath.value = file.includes('/') ? file.slice(0, file.lastIndexOf('/')) : ''
    const parsedLine = Number.parseInt(String(route.query.line ?? ''), 10)
    const line = Number.isFinite(parsedLine) && parsedLine > 0 ? parsedLine : null
    const withBlame = String(route.query.blame ?? '') === '1'
    void nextTick(() => openFile(file, line, withBlame))
  }

  const target = String(route.query.pr ?? route.query.branch ?? route.query.commit ?? '')
  if (!target) return
  const elementId = route.query.pr
    ? `code-pr-${target}`
    : route.query.branch
      ? `code-branch-${store.branches.find((branch) => branch.id === target)?.name ?? target}`
      : `code-commit-${target}`
  void nextTick(() => {
    const element = document.getElementById(elementId)
    if (!element) return
    element.scrollIntoView({ behavior: 'smooth', block: 'center' })
    element.classList.add('bg-indigo-50/60')
    window.setTimeout(() => element.classList.remove('bg-indigo-50/60'), 2400)
  })
}

onBeforeUnmount(() => {
  if (treeSearchTimer) clearTimeout(treeSearchTimer)
})

onMounted(() => {
  applyDeepLink()
  ensureRepositorySelected()
  void loadRepository()
})

watch(
  repositories,
  () => {
    const hadRepository = Boolean(selectedRepoId.value)
    ensureRepositorySelected()
    if (!hadRepository) void loadRepository()
  },
)

watch(
  () => route.query,
  () => {
    applyDeepLink()
    void loadRepository()
  },
  { deep: true },
)
</script>

<template>
  <div class="space-y-6">
    <header class="flex flex-wrap items-start justify-between gap-4">
      <div>
        <p class="text-[10px] font-semibold uppercase tracking-[0.2em] text-indigo-600">Source control</p>
        <h2 class="mt-2 text-xl font-semibold tracking-tight text-slate-900">Code</h2>
      </div>
      <div class="flex flex-wrap items-center gap-2">
        <button type="button" class="btn-secondary" :disabled="!selectedRepository || treeLoading" @click="refreshRepository">
          <AppIcon name="refresh" :size="15" :class="{ 'animate-spin': treeLoading }" />
          Refresh
        </button>
        <button v-if="selectedRepository && canWriteCode" type="button" class="btn-secondary" :disabled="syncBusy" @click="syncRepository">
          <AppIcon v-if="syncBusy" name="loader" :size="15" class="animate-spin" />
          <AppIcon v-else name="refresh" :size="15" />
          {{ syncBusy ? 'Syncing…' : 'Sync' }}
        </button>
        <button v-if="selectedRepository && canWriteCode" type="button" class="btn-secondary" :disabled="provisionBusy" @click="repairRepository">
          <AppIcon v-if="provisionBusy" name="loader" :size="15" class="animate-spin" />
          <AppIcon v-else name="shield" :size="15" />
          Repair
        </button>
        <button v-if="canWriteCode" type="button" class="btn-secondary" :disabled="!repositories.length || !workItems.length" @click="openBranchModal">
          <AppIcon name="branch" :size="15" />
          New branch
        </button>
        <button v-if="canWriteCode" type="button" class="btn-primary" :disabled="!repositories.length || !workItems.length" @click="openPrModal">
          <AppIcon name="pullRequest" :size="15" />
          Open pull request
        </button>
      </div>
    </header>

    <div class="grid gap-3 sm:grid-cols-2 xl:grid-cols-4">
      <div class="card p-4">
        <p class="text-[10px] font-semibold uppercase tracking-[0.16em] text-slate-500">Repositories</p>
        <p class="mt-1 text-2xl font-semibold text-slate-900">{{ repositories.length }}</p>
      </div>
      <div class="card p-4">
        <p class="text-[10px] font-semibold uppercase tracking-[0.16em] text-slate-500">Branches</p>
        <p class="mt-1 text-2xl font-semibold text-slate-900">{{ branchOptions.length }}</p>
      </div>
      <div class="card p-4">
        <p class="text-[10px] font-semibold uppercase tracking-[0.16em] text-slate-500">Commits</p>
        <p class="mt-1 text-2xl font-semibold text-slate-900">{{ liveCommits.length }}</p>
      </div>
      <div class="card p-4">
        <p class="text-[10px] font-semibold uppercase tracking-[0.16em] text-slate-500">Open pull requests</p>
        <p class="mt-1 text-2xl font-semibold text-slate-900">{{ openPullRequests }}</p>
      </div>
    </div>

    <div v-if="!repositories.length" class="card p-6">
      <EmptyState title="No repository linked" />
    </div>

    <template v-else>
      <section class="card p-4 sm:p-5">
        <div class="flex flex-wrap items-center gap-3">
          <span class="flex h-10 w-10 flex-none items-center justify-center rounded-xl bg-slate-100 text-slate-700">
            <AppIcon name="repo" :size="19" />
          </span>
          <div class="min-w-0 flex-1">
            <div class="flex flex-wrap items-center gap-2">
              <select v-model="selectedRepoId" class="field-input w-auto min-w-52 py-1.5 text-sm font-semibold" aria-label="Repository" @change="onRepositoryChange">
                <option v-for="repo in repositories" :key="repo.id" :value="repo.id">{{ repo.name }}</option>
              </select>
              <span class="badge bg-emerald-50 text-emerald-700 ring-emerald-200">Internal Git</span>
            </div>
            <p class="mt-1 flex flex-wrap items-center gap-1.5 text-xs text-slate-500">
              <span>{{ selectedRepository?.provider === 'gitea' ? 'Gitea engine' : selectedRepository?.provider }}</span>
              <span>· default branch <span class="font-mono">{{ selectedRepository?.default_branch }}</span></span>
              <span
                v-if="selectedRepository?.default_branch_protected"
                class="badge bg-amber-50 text-amber-700 ring-amber-200"
              >Protected</span>
              <span class="badge ring-1" :class="syncStatusClass(selectedRepository?.sync_status)">
                {{ syncStatusLabel(selectedRepository?.sync_status) }}
              </span>
              <span v-if="selectedRepository?.last_synced_at">· synced {{ timeAgo(selectedRepository.last_synced_at) }}</span>
              <span v-else>· never synced</span>
              <span v-if="selectedRepository?.webhook_url">· webhook registered</span>
            </p>
            <p
              v-if="selectedRepository?.last_sync_error"
              class="mt-2 rounded-lg border border-red-200 bg-red-50 px-3 py-2 text-xs text-red-800"
            >
              {{ selectedRepository.last_sync_error }}
            </p>
          </div>
          <label class="flex items-center gap-2 text-xs text-slate-600">
            <span class="font-medium">Ref</span>
            <select v-model="selectedRef" class="field-input w-52 py-1.5 font-mono text-xs" @change="changeRef">
              <option v-for="name in branchOptions" :key="name" :value="name">{{ name }}</option>
            </select>
          </label>
        </div>
      </section>

      <section class="card overflow-hidden">
        <div class="flex gap-1 overflow-x-auto border-b border-slate-200 px-4">
          <button
            v-for="view in views"
            :key="view.key"
            type="button"
            class="flex shrink-0 items-center gap-2 border-b-2 px-3 py-3 text-sm font-medium"
            :class="
              activeView === view.key
                ? 'border-indigo-600 text-indigo-700'
                : 'border-transparent text-slate-600 hover:border-slate-300 hover:text-slate-800'
            "
            @click="activeView = view.key"
          >
            {{ view.label }}
            <span class="rounded-full bg-slate-100 px-1.5 py-0.5 text-[10px] font-semibold text-slate-600">{{ view.count }}</span>
          </button>
        </div>

        <div v-if="activeView === 'source'">
          <div class="flex flex-wrap items-center gap-2 border-b border-slate-100 px-4 py-3 sm:px-6">
            <button type="button" class="rounded-md px-1.5 py-0.5 text-xs font-medium text-slate-600 hover:bg-slate-100" @click="goToPath('')">
              root
            </button>
            <template v-for="crumb in breadcrumbs" :key="crumb.path">
              <AppIcon name="chevronRight" :size="12" class="text-slate-400" />
              <button type="button" class="rounded-md px-1.5 py-0.5 text-xs font-medium text-slate-600 hover:bg-slate-100" @click="goToPath(crumb.path)">
                {{ crumb.name }}
              </button>
            </template>
            <span class="ml-auto font-mono text-[11px] text-slate-500">{{ effectiveRef }}</span>
          </div>

          <div class="grid gap-0 lg:grid-cols-[minmax(220px,320px)_1fr]">
            <div class="min-w-0 border-b border-slate-200 lg:border-b-0 lg:border-r">
              <div class="border-b border-slate-100 p-3">
                <label class="sr-only" for="code-tree-search">Filter files in this folder</label>
                <div class="flex items-center gap-1.5">
                  <input
                    id="code-tree-search"
                    v-model="treeQuery"
                    data-testid="code-tree-search"
                    type="search"
                    class="field-input min-w-0 flex-1 py-1.5 text-xs"
                    placeholder="Filter this folder…"
                    @input="queueTreeSearch"
                    @keydown.enter.prevent="applyTreeSearch"
                  />
                  <button v-if="treeQuery" type="button" class="btn-secondary px-2 py-1.5 text-xs" @click="clearTreeSearch">
                    Clear
                  </button>
                </div>
                <p v-if="tree && treeTotal > 0" class="mt-2 text-[10px] text-slate-500">
                  Showing {{ sortedTreeEntries.length }} of {{ treeTotal }} entries
                  <span v-if="treeQuery.trim()">for “{{ treeQuery.trim() }}”</span>
                </p>
              </div>
              <div class="max-h-[60vh] overflow-auto">
                <div v-if="treeLoading" class="flex items-center gap-2 p-6 text-sm text-slate-500">
                  <AppIcon name="loader" :size="16" class="animate-spin" />
                  Loading tree…
                </div>
                <div v-else-if="treeError" class="p-4 sm:p-6">
                  <div class="rounded-xl border border-amber-200 bg-amber-50 p-4 text-sm text-amber-900">
                    <p class="font-semibold">Repository unavailable</p>
                    <p class="mt-1 text-xs leading-relaxed">{{ treeError }}</p>
                    <button v-if="canWriteCode" type="button" class="btn-secondary mt-3 py-1.5 text-xs" :disabled="provisionBusy" @click="repairRepository">
                      <AppIcon v-if="provisionBusy" name="loader" :size="13" class="animate-spin" />
                      <AppIcon v-else name="shield" :size="13" />
                      Repair repository
                    </button>
                  </div>
                </div>
                <div v-else-if="!sortedTreeEntries.length" class="p-4 sm:p-6">
                  <EmptyState compact :title="treeQuery.trim() ? 'No matching files' : 'Empty repository'" />
                  <button v-if="treeQuery.trim()" type="button" class="btn-secondary mt-3 w-full py-1.5 text-xs" @click="clearTreeSearch">
                    Clear filter
                  </button>
                </div>
                <div v-else>
                  <ul class="divide-y divide-slate-100">
                    <li v-for="entry in sortedTreeEntries" :key="entry.path">
                      <button
                        type="button"
                        class="flex w-full items-center gap-3 px-4 py-2.5 text-left hover:bg-slate-50"
                        :data-testid="`code-entry-${entry.name}`"
                        @click="openEntry(entry)"
                      >
                        <AppIcon :name="entry.type === 'dir' ? 'folder' : 'file'" :size="16" class="flex-none text-slate-500" />
                        <span
                          class="min-w-0 flex-1 truncate font-mono text-xs"
                          :class="entry.type === 'dir' ? 'font-semibold text-slate-900' : 'text-slate-700'"
                        >
                          {{ entry.name }}
                        </span>
                        <span v-if="entry.type !== 'dir'" class="flex-none text-[10px] text-slate-500">{{ formatBytes(entry.size) }}</span>
                      </button>
                    </li>
                  </ul>
                  <div v-if="treeHasMore" class="border-t border-slate-100 p-3 text-center">
                    <button
                      type="button"
                      class="btn-secondary py-1.5 text-xs"
                      data-testid="code-tree-more"
                      :disabled="treeLoadingMore"
                      @click="loadMoreTree"
                    >
                      <AppIcon v-if="treeLoadingMore" name="loader" :size="13" class="animate-spin" />
                      Load more ({{ Math.max(treeTotal - sortedTreeEntries.length, 0) }} remaining)
                    </button>
                  </div>
                </div>
              </div>
            </div>

            <div class="min-w-0">
              <div v-if="fileLoading" class="flex items-center gap-2 p-6 text-sm text-slate-500">
                <AppIcon name="loader" :size="16" class="animate-spin" />
                Loading file…
              </div>
              <div v-else-if="fileError" class="p-4 sm:p-6">
                <div class="rounded-xl border border-red-200 bg-red-50 p-4 text-sm text-red-800">{{ fileError }}</div>
              </div>
              <div v-else-if="selectedFile" class="min-w-0">
                <div class="border-b border-slate-100 px-4 py-3 sm:px-6">
                  <div class="flex flex-wrap items-center gap-2">
                    <AppIcon name="file" :size="15" class="flex-none text-slate-500" />
                    <span class="min-w-0 flex-1 truncate font-mono text-xs text-slate-800" data-testid="code-file-path">{{ selectedFile.path }}</span>
                    <span class="text-[10px] text-slate-500">{{ formatBytes(selectedFile.size) }}</span>
                    <span v-if="fileViewable" class="badge bg-slate-100 text-slate-600 ring-slate-200">{{ fileLanguageLabel }}</span>
                    <span v-if="selectedFile.binary" class="badge bg-slate-100 text-slate-600 ring-slate-200">Binary</span>
                    <span v-if="selectedFile.too_large" class="badge bg-amber-50 text-amber-700 ring-amber-200">Large file</span>
                    <span v-if="selectedFile.truncated" class="badge bg-amber-50 text-amber-700 ring-amber-200">Truncated</span>
                    <div class="flex flex-wrap items-center gap-1.5">
                      <button
                        v-if="fileViewable"
                        type="button"
                        class="btn-secondary py-1.5 text-xs"
                        data-testid="code-blame-toggle"
                        :aria-pressed="blameMode"
                        @click="toggleBlame"
                      >
                        Blame
                      </button>
                      <button
                        v-if="fileViewable"
                        type="button"
                        class="btn-secondary py-1.5 text-xs"
                        data-testid="code-raw-toggle"
                        :aria-pressed="rawMode"
                        @click="toggleRaw"
                      >
                        Raw
                      </button>
                      <button
                        v-if="fileViewable"
                        type="button"
                        class="btn-secondary py-1.5 text-xs"
                        data-testid="code-copy"
                        :disabled="copyBusy"
                        @click="copyFileContent"
                      >
                        Copy
                      </button>
                      <button
                        type="button"
                        class="btn-secondary py-1.5 text-xs"
                        data-testid="code-download"
                        :disabled="downloadBusy"
                        @click="downloadSelectedFile"
                      >
                        Download
                      </button>
                      <button
                        type="button"
                        class="btn-secondary py-1.5 text-xs"
                        data-testid="code-history"
                        @click="openHistory(selectedFile.path)"
                      >
                        History
                      </button>
                    </div>
                  </div>
                  <p
                    v-if="selectedFile.last_commit_message || selectedFile.last_author_date"
                    class="mt-1 flex flex-wrap items-center gap-1 text-[11px] text-slate-500"
                  >
                    <span class="font-medium text-slate-600">Last change:</span>
                    <span>{{ selectedFile.last_commit_message || 'No commit message' }}</span>
                    <span v-if="selectedFile.last_commit_sha" class="font-mono">· {{ shortId(selectedFile.last_commit_sha, 10) }}</span>
                    <span v-if="selectedFile.last_author_date">· {{ timeAgo(selectedFile.last_author_date) }}</span>
                  </p>
                </div>

                <div v-if="!fileViewable" class="p-4 sm:p-6">
                  <div v-if="selectedFile.binary" class="rounded-xl border border-slate-200 bg-slate-50 p-4" data-testid="code-binary-guard">
                    <p class="text-sm font-semibold text-slate-900">Binary file</p>
                    <p class="mt-1 text-xs leading-relaxed text-slate-600">
                      This file is binary and cannot be displayed in the browser. Metadata is shown for reference and the original bytes can be downloaded.
                    </p>
                    <button type="button" class="btn-secondary mt-3 py-1.5 text-xs" data-testid="code-download-guard" :disabled="downloadBusy" @click="downloadSelectedFile">
                      Download file
                    </button>
                  </div>
                  <div v-else-if="selectedFile.too_large" class="rounded-xl border border-amber-200 bg-amber-50 p-4" data-testid="code-large-guard">
                    <p class="text-sm font-semibold text-amber-950">Large file not rendered</p>
                    <p class="mt-1 text-xs leading-relaxed text-amber-900">
                      This file is {{ formatBytes(selectedFile.size) }}, which exceeds the 1 MB browser limit. Download it to inspect the full contents without freezing the page.
                    </p>
                    <button type="button" class="btn-secondary mt-3 py-1.5 text-xs" data-testid="code-download-guard" :disabled="downloadBusy" @click="downloadSelectedFile">
                      Download file
                    </button>
                  </div>
                  <div v-else class="rounded-xl border border-slate-200 bg-slate-50 p-4">
                    <p class="text-sm font-semibold text-slate-900">{{ selectedFile.type || 'Non-file entry' }}</p>
                    <p class="mt-1 text-xs text-slate-600">This entry is not a regular text file in the browser.</p>
                    <button type="button" class="btn-secondary mt-3 py-1.5 text-xs" :disabled="downloadBusy" @click="downloadSelectedFile">
                      Download file
                    </button>
                  </div>
                  <dl class="mt-4 grid gap-3 rounded-xl border border-slate-200 p-4 text-xs sm:grid-cols-2">
                    <div>
                      <dt class="text-[10px] font-semibold uppercase tracking-wide text-slate-500">Path</dt>
                      <dd class="mt-0.5 break-all font-mono text-slate-800">{{ selectedFile.path }}</dd>
                    </div>
                    <div>
                      <dt class="text-[10px] font-semibold uppercase tracking-wide text-slate-500">Size</dt>
                      <dd class="mt-0.5 text-slate-800">{{ formatBytes(selectedFile.size) }} ({{ selectedFile.size.toLocaleString() }} bytes)</dd>
                    </div>
                    <div>
                      <dt class="text-[10px] font-semibold uppercase tracking-wide text-slate-500">Type</dt>
                      <dd class="mt-0.5 text-slate-800">{{ selectedFile.type || 'file' }}</dd>
                    </div>
                    <div>
                      <dt class="text-[10px] font-semibold uppercase tracking-wide text-slate-500">SHA</dt>
                      <dd class="mt-0.5 break-all font-mono text-slate-800">{{ selectedFile.sha || '—' }}</dd>
                    </div>
                    <div>
                      <dt class="text-[10px] font-semibold uppercase tracking-wide text-slate-500">Last change</dt>
                      <dd class="mt-0.5 text-slate-800">{{ selectedFile.last_commit_message || '—' }}</dd>
                    </div>
                    <div>
                      <dt class="text-[10px] font-semibold uppercase tracking-wide text-slate-500">Author date</dt>
                      <dd class="mt-0.5 text-slate-800">{{ selectedFile.last_author_date ? formatDateTime(selectedFile.last_author_date) : '—' }}</dd>
                    </div>
                  </dl>
                </div>

                <div v-else>
                  <div v-if="blameError" class="border-b border-red-200 bg-red-50 px-4 py-2 text-xs text-red-800 sm:px-6">
                    {{ blameError }}
                  </div>
                  <div v-else-if="blameMode && blame?.partial" class="border-b border-amber-200 bg-amber-50 px-4 py-2 text-xs text-amber-900 sm:px-6">
                    Blame history is bounded; attribution may be incomplete for older lines.
                  </div>
                  <div v-if="blameLoading" class="flex items-center gap-2 border-b border-slate-100 px-4 py-2 text-xs text-slate-500 sm:px-6">
                    <AppIcon name="loader" :size="13" class="animate-spin" />
                    Loading blame…
                  </div>
                  <div class="max-h-[70vh] overflow-auto" tabindex="0" data-testid="code-file-viewer">
                    <div v-if="!fileLines.length" class="p-6 text-sm text-slate-500">This file is empty.</div>
                    <template v-else>
                      <div v-if="linesTruncated" class="border-b border-amber-200 bg-amber-50 px-4 py-2 text-xs text-amber-900">
                        Showing the first {{ displayLineCount.toLocaleString() }} of {{ fileLines.length.toLocaleString() }} lines for performance. Download or copy the file for the complete contents.
                      </div>
                      <div class="flex min-w-max">
                        <div
                          v-if="blameMode && !rawMode"
                          class="w-52 flex-none border-r border-slate-100 bg-slate-50 font-mono text-[10px] leading-6 text-slate-600"
                          data-testid="code-blame-panel"
                        >
                          <div
                            v-for="row in displayedBlame"
                            :key="row.line"
                            class="flex h-6 items-center gap-1 overflow-hidden whitespace-nowrap px-2"
                            :title="blameLineTitle(row.line)"
                            :data-testid="`code-blame-line-${row.line}`"
                          >
                            <template v-if="row.blame">
                              <span class="truncate">{{ row.blame.author_name || row.blame.author_email || 'Unknown' }}</span>
                              <span class="flex-none text-slate-400">·</span>
                              <span class="flex-none">{{ timeAgo(row.blame.committed_at) }}</span>
                              <span class="flex-none font-mono text-indigo-700">{{ shortId(row.blame.sha, 7) }}</span>
                            </template>
                            <span v-else class="text-slate-400">—</span>
                          </div>
                        </div>
                        <div class="select-none border-r border-slate-100 bg-slate-50 text-right font-mono text-[11px] leading-6 text-slate-600">
                          <div v-for="n in lineNumbers" :key="n" class="flex h-6 items-center justify-end px-2">
                            <a
                              :id="`code-line-${n}`"
                              :href="linePermalink(n)"
                              class="rounded px-1 hover:bg-indigo-50 hover:text-indigo-700"
                              :class="activeLine === n ? 'font-semibold text-indigo-700' : ''"
                              :aria-label="`Permalink to line ${n}`"
                              data-testid="code-line-link"
                              @click.prevent="copyLinePermalink(n)"
                            >
                              {{ n }}
                            </a>
                          </div>
                        </div>
                        <div class="flex-1">
                          <div
                            v-for="n in lineNumbers"
                            :key="n"
                            class="h-6 whitespace-pre px-4 font-mono text-[12px] leading-6 text-slate-800"
                            :class="activeLine === n ? 'bg-amber-50' : ''"
                            :data-testid="`code-row-${n}`"
                          >
                            <template v-if="rawMode || !highlightedLines[n - 1]">{{ fileLines[n - 1] }}</template>
                            <template v-else>
                              <span v-for="(token, tokenIndex) in highlightedLines[n - 1]" :key="tokenIndex" :class="tokenClass(token.kind)">{{ token.text }}</span>
                            </template>
                          </div>
                        </div>
                      </div>
                    </template>
                  </div>
                </div>
              </div>
              <div v-else class="flex min-h-[280px] flex-col items-center justify-center p-8 text-center">
                <span class="flex h-12 w-12 items-center justify-center rounded-2xl bg-slate-100 text-slate-500">
                  <AppIcon name="code" :size="22" />
                </span>
                <p class="mt-3 text-sm font-semibold text-slate-900">Browse the repository</p>
              </div>
            </div>
          </div>
        </div>

        <WorkspaceCodeSearch
          v-else-if="activeView === 'search'"
          :project-id="store.projectId"
          :repositories="repositories"
          :selected-repository-id="selectedRepository?.id ?? ''"
          :selected-ref="effectiveRef"
          :can-write-code="canWriteCode"
          @open-result="openSearchResult"
          @result-count="searchResultCount = $event"
        />

        <div v-else-if="activeView === 'commits'">
          <div v-if="liveLoading" class="flex items-center gap-2 p-6 text-sm text-slate-500">
            <AppIcon name="loader" :size="16" class="animate-spin" />
            Loading commits…
          </div>
          <div v-else-if="commitsError && !liveCommits.length" class="p-6">
            <div class="rounded-xl border border-red-200 bg-red-50 p-4 text-sm text-red-800">{{ commitsError }}</div>
          </div>
          <template v-else>
            <div
              v-if="commitPathFilter"
              class="flex flex-wrap items-center gap-2 border-b border-indigo-100 bg-indigo-50/60 px-4 py-2.5 text-xs text-indigo-900 sm:px-6"
            >
              <AppIcon name="file" :size="13" />
              <span>File history for <span class="font-mono font-semibold">{{ commitPathFilter }}</span></span>
              <button type="button" class="btn-secondary ml-auto py-1 text-xs" @click="clearCommitPathFilter">
                Show all commits
              </button>
            </div>
            <div
              v-if="commitSource === 'cache'"
              class="border-b border-amber-200 bg-amber-50 px-4 py-2 text-xs text-amber-900 sm:px-6"
            >
              Live Gitea read is unavailable; showing the last synchronized commit inventory.
            </div>
            <div v-if="liveCommits.length" class="divide-y divide-slate-100">
              <div
                v-for="commit in liveCommits"
                :id="`code-commit-${commit.sha}`"
                :key="commit.sha"
                class="flex scroll-mt-24 items-start gap-3 px-4 py-4 transition-colors sm:px-6"
              >
                <span class="mt-0.5 flex h-8 w-8 flex-none items-center justify-center rounded-full bg-slate-100 font-mono text-[10px] font-semibold text-slate-600">
                  {{ shortId(commit.sha, 2) }}
                </span>
                <div class="min-w-0 flex-1">
                  <p class="text-sm font-medium text-slate-900">{{ commit.message }}</p>
                  <p class="mt-1 text-[11px] text-slate-500">
                    <span class="font-mono">{{ shortId(commit.sha, 10) }}</span>
                    · {{ commit.author_name || commit.author_email }}
                    · {{ timeAgo(commit.committed_at) }}
                  </p>
                </div>
              </div>
            </div>
            <div v-if="commitsHasMore" class="border-t border-slate-100 p-4 text-center">
              <button
                type="button"
                class="btn-secondary text-xs"
                :disabled="listMoreBusy === 'commits'"
                @click="loadMoreCommits"
              >
                <AppIcon v-if="listMoreBusy === 'commits'" name="loader" :size="13" class="animate-spin" />
                Load more commits
              </button>
            </div>
            <div v-else-if="!liveCommits.length" class="p-6">
              <EmptyState title="No commits" />
            </div>
          </template>
        </div>

        <div v-else-if="activeView === 'branches'">
          <div v-if="liveLoading" class="flex items-center gap-2 p-6 text-sm text-slate-500">
            <AppIcon name="loader" :size="16" class="animate-spin" />
            Loading branches…
          </div>
          <div v-else-if="branchesError && !liveBranches.length" class="p-6">
            <div class="rounded-xl border border-red-200 bg-red-50 p-4 text-sm text-red-800">{{ branchesError }}</div>
          </div>
          <template v-else>
            <div
              v-if="branchSource === 'cache'"
              class="border-b border-amber-200 bg-amber-50 px-4 py-2 text-xs text-amber-900 sm:px-6"
            >
              Live Gitea read is unavailable; showing the last synchronized branch inventory.
            </div>
            <div v-if="liveBranches.length" class="divide-y divide-slate-100">
              <div
                v-for="branch in liveBranches"
                :id="`code-branch-${branch.name}`"
                :key="branch.name"
                class="flex scroll-mt-24 flex-wrap items-center gap-3 px-4 py-3.5 transition-colors sm:px-6"
              >
                <AppIcon name="branch" :size="17" class="flex-none text-slate-500" />
                <div class="min-w-0 flex-1">
                  <div class="flex flex-wrap items-center gap-2">
                    <p class="truncate font-mono text-sm font-medium text-slate-900">{{ branch.name }}</p>
                    <span v-if="branch.protected" class="badge bg-amber-50 text-amber-700 ring-amber-200">Protected</span>
                    <span v-if="branch.name === selectedRepository?.default_branch" class="badge bg-slate-100 text-slate-600 ring-slate-200">Default</span>
                  </div>
                  <p class="mt-0.5 text-[11px] text-slate-500">
                    {{ branch.commit_message || 'No commit message' }}
                    · <span class="font-mono">{{ shortId(branch.commit_sha, 10) }}</span>
                    · updated {{ timeAgo(branch.updated_at) }}
                  </p>
                </div>
                <button
                  v-if="branchWorkItem(branch.name)"
                  type="button"
                  class="badge bg-indigo-50 font-mono text-indigo-700 ring-indigo-200 hover:bg-indigo-100"
                  @click="openWorkItem(branchWorkItem(branch.name))"
                >
                  {{ branchLink(branch.name) }}
                </button>
                <button type="button" class="btn-secondary py-1.5 text-xs" @click="selectRef(branch.name)">
                  Browse
                </button>
              </div>
            </div>
            <div v-if="branchesHasMore" class="border-t border-slate-100 p-4 text-center">
              <button
                type="button"
                class="btn-secondary text-xs"
                :disabled="listMoreBusy === 'branches'"
                @click="loadMoreBranches"
              >
                <AppIcon v-if="listMoreBusy === 'branches'" name="loader" :size="13" class="animate-spin" />
                Load more branches
              </button>
            </div>
            <div v-else-if="!liveBranches.length" class="p-6">
              <EmptyState title="No branches" />
            </div>
          </template>
        </div>

        <div v-else-if="activeView === 'tags'">
          <div v-if="liveLoading" class="flex items-center gap-2 p-6 text-sm text-slate-500">
            <AppIcon name="loader" :size="16" class="animate-spin" />
            Loading tags…
          </div>
          <div v-else-if="tagsError && !liveTags.length" class="p-6">
            <div class="rounded-xl border border-red-200 bg-red-50 p-4 text-sm text-red-800">{{ tagsError }}</div>
          </div>
          <template v-else>
            <div v-if="liveTags.length" class="divide-y divide-slate-100">
              <div
                v-for="tag in liveTags"
                :id="`code-tag-${tag.name}`"
                :key="tag.id"
                class="flex scroll-mt-24 items-start gap-3 px-4 py-3.5 transition-colors sm:px-6"
              >
                <AppIcon name="tag" :size="17" class="mt-0.5 flex-none text-slate-500" />
                <div class="min-w-0 flex-1">
                  <div class="flex flex-wrap items-center gap-2">
                    <p class="truncate font-mono text-sm font-medium text-slate-900">{{ tag.name }}</p>
                    <span class="badge bg-slate-100 font-mono text-slate-600 ring-slate-200">
                      {{ shortId(tag.commit_sha, 10) }}
                    </span>
                  </div>
                  <p class="mt-0.5 text-[11px] text-slate-500">
                    {{ tag.message || 'No tag message' }}
                    · {{ tag.tagger_name || tag.tagger_email || 'Unknown tagger' }}
                    · {{ tag.tagged_at ? timeAgo(tag.tagged_at) : 'Unknown date' }}
                  </p>
                </div>
              </div>
            </div>
            <div v-if="tagsHasMore" class="border-t border-slate-100 p-4 text-center">
              <button
                type="button"
                class="btn-secondary text-xs"
                :disabled="listMoreBusy === 'tags'"
                @click="loadMoreTags"
              >
                <AppIcon v-if="listMoreBusy === 'tags'" name="loader" :size="13" class="animate-spin" />
                Load more tags
              </button>
            </div>
            <div v-else-if="!liveTags.length" class="p-6">
              <EmptyState title="No tags" />
            </div>
          </template>
        </div>

        <WorkspacePullRequests
          v-else
          :project-id="store.projectId"
          :repository-id="selectedRepository?.id ?? ''"
          :refresh-key="prRefreshKey"
          :can-merge="canMerge"
          :can-review="canReview"
          @merge="openMerge"
          @open-work-item="openWorkItem"
          @open-commit="openCommitFromPr"
        />
      </section>
    </template>

    <BaseModal
      v-model="branchModal"
      title="Create linked branch"
      max-width="md"
      :persistent="branchBusy"
    >
      <div class="space-y-4">
        <div>
          <label class="field-label" for="code-branch-repo">Repository</label>
          <select id="code-branch-repo" v-model="branchForm.repository_id" class="field-input">
            <option v-for="repo in repositories" :key="repo.id" :value="repo.id">{{ repo.name }}</option>
          </select>
        </div>
        <div>
          <label class="field-label" for="code-branch-item">Work item</label>
          <select id="code-branch-item" v-model="branchForm.work_item_id" class="field-input">
            <option v-for="item in workItems" :key="item.id" :value="item.id">{{ item.key }} · {{ item.title }}</option>
          </select>
        </div>
        <div>
          <label class="field-label" for="code-branch-name">Branch name</label>
          <input id="code-branch-name" v-model="branchForm.name" data-autofocus class="field-input font-mono text-xs" placeholder="feature/spm-123-checkout-retry" />
        </div>
        <p v-if="branchError" class="rounded-lg bg-red-50 px-3 py-2 text-xs text-red-700">{{ branchError }}</p>
      </div>
      <template #footer>
        <button type="button" class="btn-secondary" :disabled="branchBusy" @click="branchModal = false">Cancel</button>
        <button type="button" class="btn-primary" :disabled="branchBusy" @click="saveBranch">
          <AppIcon v-if="branchBusy" name="loader" :size="14" class="animate-spin" />
          {{ branchBusy ? 'Creating…' : 'Create branch' }}
        </button>
      </template>
    </BaseModal>

    <BaseModal
      v-model="prModal"
      title="Open pull request"
      max-width="lg"
      :persistent="prBusy"
    >
      <div class="space-y-4">
        <div class="grid gap-4 sm:grid-cols-2">
          <div>
            <label class="field-label" for="code-pr-repo">Repository</label>
            <select id="code-pr-repo" v-model="prForm.repository_id" class="field-input">
              <option v-for="repo in repositories" :key="repo.id" :value="repo.id">{{ repo.name }}</option>
            </select>
          </div>
          <div>
            <label class="field-label" for="code-pr-item">Work item</label>
            <select id="code-pr-item" v-model="prForm.work_item_id" class="field-input">
              <option v-for="item in workItems" :key="item.id" :value="item.id">{{ item.key }} · {{ item.title }}</option>
            </select>
          </div>
        </div>
        <div>
          <label class="field-label" for="code-pr-title">Title</label>
          <input id="code-pr-title" v-model="prForm.title" data-autofocus class="field-input" />
        </div>
        <div>
          <label class="field-label" for="code-pr-description">Description</label>
          <textarea id="code-pr-description" v-model="prForm.description" rows="2" class="field-input" />
        </div>
        <div class="grid gap-4 sm:grid-cols-2">
          <div>
            <label class="field-label" for="code-pr-source">Source branch</label>
            <select id="code-pr-source" v-model="prForm.source_branch_id" class="field-input">
              <option value="">Select a linked branch</option>
              <option v-for="branch in availablePrBranches" :key="branch.id" :value="branch.id">{{ branch.name }}</option>
            </select>
            <p v-if="!availablePrBranches.length" class="mt-1 text-[11px] text-amber-700">Create a branch for this work item first.</p>
          </div>
          <div>
            <label class="field-label" for="code-pr-target">Target branch</label>
            <input id="code-pr-target" v-model="prForm.target_branch" class="field-input" />
          </div>
        </div>
        <p v-if="prError" class="rounded-lg bg-red-50 px-3 py-2 text-xs text-red-700">{{ prError }}</p>
      </div>
      <template #footer>
        <button type="button" class="btn-secondary" :disabled="prBusy" @click="prModal = false">Cancel</button>
        <button type="button" class="btn-primary" :disabled="prBusy" @click="savePr">
          <AppIcon v-if="prBusy" name="loader" :size="14" class="animate-spin" />
          {{ prBusy ? 'Opening…' : 'Open pull request' }}
        </button>
      </template>
    </BaseModal>

    <BaseModal
      v-model="mergeOpen"
      title="Merge pull request"
      :description="mergeTarget ? `#${mergeTarget.number} ${mergeTarget.title}` : ''"
      max-width="md"
      :persistent="mergeBusy"
    >
      <div class="space-y-4">
        <div v-if="mergeBoxLoading" class="text-xs text-slate-500" role="status" data-testid="code-merge-box-loading">
          Checking merge policy…
        </div>
        <div v-else-if="mergeBoxError" class="rounded-lg bg-red-50 px-3 py-2 text-xs text-red-700" role="alert" data-testid="code-merge-box-error">
          Merge policy could not be loaded: {{ mergeBoxError }}
        </div>
        <template v-else-if="mergeBox">
          <div
            class="rounded-xl border p-3"
            :class="mergeBox.blocked ? 'border-amber-200 bg-amber-50' : 'border-emerald-200 bg-emerald-50'"
            data-testid="code-merge-box-summary"
          >
            <p class="text-xs font-semibold uppercase tracking-wide" :class="mergeBox.blocked ? 'text-amber-900' : 'text-emerald-900'">
              {{ mergeBox.blocked ? 'Merge blocked' : 'Ready to merge' }}
            </p>
            <ul v-if="mergeBox.blocked && mergeBox.reasons.length" class="mt-1 list-disc space-y-0.5 pl-4 text-xs text-amber-950" data-testid="code-merge-box-reasons">
              <li v-for="(reason, index) in mergeBox.reasons" :key="index">{{ reason }}</li>
            </ul>
            <p class="mt-1 text-[11px] text-slate-600">
              <span v-if="mergeBox.target_branch">Target {{ mergeBox.target_branch }}</span>
              <span v-if="mergeBox.mergeable_known"> · {{ mergeBox.has_conflicts ? 'Conflicts detected' : 'No merge conflicts' }}</span>
              <span v-if="mergeBox.branch_up_to_date_known">
                · {{ mergeBox.branch_up_to_date ? 'Branch up to date' : `Branch ${mergeBox.branch_behind_by ?? 1} commit(s) behind` }}
              </span>
              <span v-else-if="mergeBox.require_branch_up_to_date"> · Branch freshness not verified</span>
            </p>
          </div>
          <div class="grid gap-4 sm:grid-cols-2">
            <div>
              <label class="field-label" for="code-merge-method">Merge method</label>
              <select id="code-merge-method" v-model="mergeMethod" class="field-input" data-testid="code-merge-method-select">
                <option v-for="method in mergeAllowedMethods" :key="method" :value="method">{{ mergeMethodLabel(method) }}</option>
              </select>
            </div>
            <div>
              <span class="field-label">Source branch</span>
              <label class="flex items-center gap-2 text-xs text-slate-600">
                <input v-model="mergeDeleteBranch" type="checkbox" class="h-4 w-4 rounded border-slate-300 text-indigo-600 focus:ring-indigo-500" data-testid="code-merge-delete-branch" />
                Delete branch after merge
              </label>
            </div>
          </div>
          <div>
            <label class="field-label" for="code-merge-message">Commit message (optional)</label>
            <input id="code-merge-message" v-model="mergeCommitMessage" class="field-input" placeholder="Merge commit message" />
          </div>
          <p v-if="mergeBlockedReason" class="text-xs font-medium text-amber-800" data-testid="code-merge-blocked-reason">
            Merge disabled: {{ mergeBlockedReason }}
          </p>
        </template>
        <div>
          <label class="field-label" for="code-merge-sha">Merge commit SHA (optional)</label>
          <input id="code-merge-sha" v-model="mergeSha" data-autofocus class="field-input font-mono text-xs" placeholder="Leave blank to use the branch head" />
        </div>
        <p v-if="mergeError" class="rounded-lg bg-red-50 px-3 py-2 text-xs text-red-700" role="alert" data-testid="code-merge-error">{{ mergeError }}</p>
      </div>
      <template #footer>
        <button type="button" class="btn-secondary" :disabled="mergeBusy" @click="mergeOpen = false">Cancel</button>
        <button
          type="button"
          class="btn-primary"
          :disabled="mergeConfirmDisabled"
          :title="mergeDisabledTitle"
          data-testid="code-merge-confirm"
          @click="confirmMerge"
        >
          <AppIcon v-if="mergeBusy" name="loader" :size="14" class="animate-spin" />
          {{ mergeBusy ? 'Merging…' : 'Merge pull request' }}
        </button>
      </template>
    </BaseModal>
  </div>
</template>
