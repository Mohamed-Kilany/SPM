<script setup lang="ts">
import { computed, onMounted, ref, watch } from 'vue'
import AppIcon from '../AppIcon.vue'
import EmptyState from './EmptyState.vue'
import { api } from '../../api/client'
import { useToastStore } from '../../stores/toastStore'
import { useWorkspaceStore } from '../../stores/workspaceStore'
import { shortId, timeAgo } from '../../lib/format'
import type {
  CodeSearchIndexStatus,
  CodeSearchQuery,
  CodeSearchResponse,
  CodeSearchResult,
  GitRepository,
} from '../../types/workspace'

const props = withDefaults(
  defineProps<{
    projectId: string
    repositories: GitRepository[]
    selectedRepositoryId?: string
    selectedRef?: string
    canWriteCode?: boolean
  }>(),
  { selectedRepositoryId: '', selectedRef: '', canWriteCode: false },
)

const emit = defineEmits<{
  (event: 'open-result', result: CodeSearchResult): void
  (event: 'result-count', count: number): void
}>()

const store = useWorkspaceStore()
const toast = useToastStore()

const PAGE_SIZE = 25
const languages = [
  'go', 'typescript', 'javascript', 'vue', 'python', 'java', 'kotlin', 'rust', 'ruby',
  'php', 'csharp', 'c', 'cpp', 'shell', 'powershell', 'sql', 'yaml', 'json', 'markdown',
  'css', 'html', 'xml', 'toml', 'config', 'terraform', 'protobuf', 'dockerfile', 'makefile', 'text',
]

function defaultBranchFor(id: string): string {
  return props.repositories.find((repo) => repo.id === id)?.default_branch || props.selectedRef || 'main'
}

const repositoryId = ref(props.selectedRepositoryId || '')
const branch = ref(repositoryId.value ? (props.selectedRef || defaultBranchFor(repositoryId.value)) : '')
const query = ref('')
const pathFilter = ref('')
const language = ref('')
const lastQuery = ref('')
const results = ref<CodeSearchResult[]>([])
const page = ref(1)
const hasMore = ref(false)
const loading = ref(false)
const loadingMore = ref(false)
const searched = ref(false)
const queryError = ref('')
const searchError = ref('')
const status = ref<CodeSearchIndexStatus | null>(null)
const statusLoading = ref(false)
const statusError = ref('')
const indexing = ref(false)
const indexError = ref('')
let generation = 0
let statusGeneration = 0

const selectedRepository = computed(
  () => props.repositories.find((repo) => repo.id === repositoryId.value) ?? null,
)

const branchNames = computed(() => {
  const names = new Set<string>()
  const selected = selectedRepository.value
  if (selected) {
    if (selected.default_branch) names.add(selected.default_branch)
    if (selected.id === props.selectedRepositoryId && props.selectedRef) names.add(props.selectedRef)
    for (const entry of store.branches) {
      if (entry.repository_id === selected.id && entry.status !== 'deleted') names.add(entry.name)
    }
  } else {
    for (const repo of props.repositories) {
      if (repo.default_branch) names.add(repo.default_branch)
    }
    for (const entry of store.branches) {
      if (entry.status !== 'deleted') names.add(entry.name)
    }
  }
  return [...names].sort((a, b) => a.localeCompare(b))
})

const indexActionLabel = computed(() => {
  if (indexing.value) return 'Indexing…'
  switch (status.value?.status) {
    case 'not_indexed':
      return 'Build index'
    case 'error':
      return 'Retry build'
    default:
      return 'Rebuild index'
  }
})

function resultKey(result: CodeSearchResult): string {
  return `${result.repository_id}:${result.branch}:${result.path}`
}

function clearResults(): void {
  generation++
  results.value = []
  searched.value = false
  lastQuery.value = ''
  searchError.value = ''
  hasMore.value = false
  loading.value = false
  loadingMore.value = false
  emit('result-count', 0)
}

function escapeRegExp(value: string): string {
  return value.replace(/[.*+?^${}()|[\]\\]/g, '\\$&')
}

// Splits plain text into safe interpolated segments so a query match can be
// marked without ever injecting HTML.
function highlightParts(text: string, needle: string): Array<{ text: string; match: boolean }> {
  const term = needle.trim()
  if (!term || !text) return [{ text, match: false }]
  const regex = new RegExp(escapeRegExp(term), 'gi')
  const parts: Array<{ text: string; match: boolean }> = []
  let last = 0
  for (const found of text.matchAll(regex)) {
    const index = found.index ?? 0
    if (index > last) parts.push({ text: text.slice(last, index), match: false })
    parts.push({ text: found[0], match: true })
    last = index + found[0].length
  }
  if (last < text.length) parts.push({ text: text.slice(last), match: false })
  return parts.length ? parts : [{ text, match: false }]
}

async function loadStatus(): Promise<void> {
  const repository = selectedRepository.value
  const current = ++statusGeneration
  statusError.value = ''
  indexError.value = ''
  if (!repository) {
    status.value = null
    statusLoading.value = false
    return
  }
  statusLoading.value = true
  try {
    const response = await api.getRepositoryCodeSearch(props.projectId, repository.id, {
      branch: branch.value || repository.default_branch || 'main',
    })
    if (current !== statusGeneration) return
    status.value = response.status ?? null
  } catch (error) {
    if (current !== statusGeneration) return
    status.value = null
    statusError.value = error instanceof Error ? error.message : 'Failed to load index status'
  } finally {
    if (current === statusGeneration) statusLoading.value = false
  }
}

function onRepositoryChange(): void {
  const repository = selectedRepository.value
  if (repository) {
    const names = branchNames.value
    if (!branch.value || !names.includes(branch.value)) {
      branch.value = repository.default_branch || props.selectedRef || 'main'
    }
  } else {
    branch.value = ''
  }
  clearResults()
  void loadStatus()
}

function onBranchChange(): void {
  clearResults()
  void loadStatus()
}

async function indexRepository(): Promise<void> {
  const repository = selectedRepository.value
  if (!repository || !props.canWriteCode || indexing.value) return
  indexing.value = true
  indexError.value = ''
  try {
    const next = await api.indexRepositoryCodeSearch(
      props.projectId,
      repository.id,
      branch.value || repository.default_branch || 'main',
    )
    status.value = next
    statusError.value = ''
    const message =
      next.status === 'ready'
        ? `Indexed ${next.file_count} files.`
        : next.status === 'empty'
          ? 'Index built; no searchable text files were found.'
          : 'Index build finished.'
    toast.success(message, 'Code search')
    if (searched.value && query.value.trim().length >= 2) void runSearch(1)
  } catch (error) {
    indexError.value = error instanceof Error ? error.message : 'Failed to build the code search index'
    toast.error(indexError.value, 'Code search')
    void loadStatus()
  } finally {
    indexing.value = false
  }
}

function validateQuery(): string | null {
  const value = query.value.trim()
  if (value.length < 2) {
    queryError.value = 'Enter at least 2 characters to search.'
    return null
  }
  if (value.length > 200) {
    queryError.value = 'Search query must be at most 200 characters.'
    return null
  }
  queryError.value = ''
  return value
}

async function runSearch(targetPage = 1): Promise<void> {
  const q = validateQuery()
  if (!q) return
  const current = ++generation
  if (targetPage === 1) {
    loading.value = true
    loadingMore.value = false
  } else {
    loadingMore.value = true
  }
  searchError.value = ''
  const repository = selectedRepository.value
  const params: CodeSearchQuery = {
    q,
    branch: branch.value.trim() || undefined,
    path: pathFilter.value.trim() || undefined,
    language: language.value || undefined,
    page: targetPage,
    limit: PAGE_SIZE,
  }
  try {
    let response: CodeSearchResponse
    if (repository) {
      response = await api.getRepositoryCodeSearch(props.projectId, repository.id, params)
      if (current !== generation) return
      if (response.status) {
        status.value = response.status
        statusError.value = ''
      }
    } else {
      response = await api.getProjectCodeSearch(props.projectId, params)
    }
    if (current !== generation) return
    lastQuery.value = response.query || q
    searched.value = true
    page.value = response.page || targetPage
    hasMore.value = Boolean(response.has_more)
    const nextResults = response.results ?? []
    if (targetPage === 1) {
      results.value = nextResults
      emit('result-count', nextResults.length)
    } else {
      const seen = new Set(results.value.map(resultKey))
      const appended = nextResults.filter((result) => !seen.has(resultKey(result)))
      results.value = [...results.value, ...appended]
      emit('result-count', results.value.length)
    }
  } catch (error) {
    if (current !== generation) return
    searchError.value = error instanceof Error ? error.message : 'Code search failed'
    if (targetPage === 1) {
      results.value = []
      hasMore.value = false
      emit('result-count', 0)
    }
  } finally {
    if (current === generation) {
      loading.value = false
      loadingMore.value = false
    }
  }
}

watch(
  () => props.selectedRepositoryId,
  (id) => {
    if (!id || id === repositoryId.value) return
    repositoryId.value = id
    branch.value = props.selectedRef || defaultBranchFor(id)
    clearResults()
    void loadStatus()
  },
)

watch(
  () => props.selectedRef,
  (refName) => {
    if (!refName || !selectedRepository.value || branch.value === refName) return
    if (props.selectedRepositoryId && props.selectedRepositoryId !== repositoryId.value) return
    branch.value = refName
    clearResults()
    void loadStatus()
  },
)

onMounted(() => {
  void loadStatus()
})
</script>

<template>
  <div>
    <div class="border-b border-slate-100 px-4 py-4 sm:px-6">
      <div class="flex flex-wrap items-start justify-between gap-3">
        <div class="min-w-0">
          <h3 class="text-sm font-semibold text-slate-900">Provider-local code search</h3>
          <p class="mt-0.5 text-xs text-slate-500">
            Searches indexed plain-text files inside this project. No external search service is used.
          </p>
        </div>
        <button
          v-if="selectedRepository && canWriteCode"
          type="button"
          class="btn-secondary py-1.5 text-xs"
          data-testid="code-search-index"
          :disabled="indexing"
          @click="indexRepository"
        >
          <AppIcon v-if="indexing" name="loader" :size="13" class="animate-spin" />
          <AppIcon v-else name="refresh" :size="13" />
          {{ indexActionLabel }}
        </button>
      </div>

      <div v-if="selectedRepository" class="mt-3 rounded-xl border border-slate-200 bg-slate-50/60 px-3 py-2 text-xs text-slate-700">
        <div v-if="statusLoading" class="flex items-center gap-2 text-slate-500">
          <AppIcon name="loader" :size="13" class="animate-spin" />
          Checking index status…
        </div>
        <p v-else-if="statusError" class="text-red-700" role="alert">Index status unavailable: {{ statusError }}</p>
        <div v-else-if="status" data-testid="code-search-status">
          <div class="flex flex-wrap items-center gap-2">
            <template v-if="status.status === 'ready'">
              <span class="font-medium text-emerald-800">Indexed {{ status.file_count }} files</span>
              <span>{{ status.line_count.toLocaleString() }} lines</span>
              <span>· branch <span class="font-mono">{{ status.branch }}</span></span>
              <span v-if="status.commit_sha">· commit <span class="font-mono">{{ shortId(status.commit_sha, 10) }}</span></span>
              <span v-if="status.indexed_at">· {{ timeAgo(status.indexed_at) }}</span>
            </template>
            <span v-else-if="status.status === 'empty'" class="font-medium text-slate-700">
              Index is empty on <span class="font-mono">{{ status.branch }}</span>; no searchable text files were found.
            </span>
            <span v-else-if="status.status === 'error'" class="font-medium text-red-800">
              Index build failed on <span class="font-mono">{{ status.branch }}</span>.
            </span>
            <span v-else class="font-medium text-slate-700">
              Not indexed for branch <span class="font-mono">{{ status.branch }}</span>. Build the index to search it.
            </span>
            <span v-if="status.stale" class="badge bg-amber-50 text-amber-800 ring-amber-200">Stale</span>
            <span v-if="status.truncated" class="badge bg-amber-50 text-amber-800 ring-amber-200">Truncated</span>
            <span v-if="status.skipped_count > 0" class="badge bg-slate-100 text-slate-600 ring-slate-200">
              {{ status.skipped_count }} skipped
            </span>
          </div>
          <p v-if="status.last_error" class="mt-1 break-words text-amber-800">
            <span v-if="status.status !== 'error'">Last rebuild failed; the previous snapshot is still searchable: </span>
            {{ status.last_error }}
          </p>
        </div>
        <p v-if="indexError" class="mt-2 text-red-700" role="alert">{{ indexError }}</p>
        <p v-if="!canWriteCode" class="mt-1 text-[11px] text-slate-500">
          Manual indexing requires the code write capability.
        </p>
      </div>
    </div>

    <form class="space-y-3 border-b border-slate-100 px-4 py-4 sm:px-6" data-testid="code-search-form" @submit.prevent="runSearch(1)">
      <div class="flex flex-wrap items-end gap-2">
        <div class="min-w-0 flex-1">
          <label class="field-label" for="code-search-query">Search code</label>
          <input
            id="code-search-query"
            v-model="query"
            data-testid="code-search-query"
            type="search"
            class="field-input"
            placeholder="Search filenames and file contents…"
            maxlength="200"
            autocomplete="off"
          />
        </div>
        <button type="submit" class="btn-primary" data-testid="code-search-submit" :disabled="loading">
          <AppIcon v-if="loading" name="loader" :size="14" class="animate-spin" />
          <AppIcon v-else name="search" :size="14" />
          {{ loading ? 'Searching…' : 'Search' }}
        </button>
      </div>
      <div class="grid gap-3 sm:grid-cols-2 xl:grid-cols-4">
        <div>
          <label class="field-label" for="code-search-repo">Repository filter</label>
          <select
            id="code-search-repo"
            v-model="repositoryId"
            data-testid="code-search-repo"
            class="field-input"
            @change="onRepositoryChange"
          >
            <option value="">All repositories</option>
            <option v-for="repo in repositories" :key="repo.id" :value="repo.id">{{ repo.name }}</option>
          </select>
        </div>
        <div>
          <label class="field-label" for="code-search-branch">Branch filter</label>
          <select
            id="code-search-branch"
            v-model="branch"
            data-testid="code-search-branch"
            class="field-input font-mono text-xs"
            @change="onBranchChange"
          >
            <option v-if="!selectedRepository" value="">All branches</option>
            <option v-for="name in branchNames" :key="name" :value="name">{{ name }}</option>
          </select>
        </div>
        <div>
          <label class="field-label" for="code-search-path">Path prefix</label>
          <input
            id="code-search-path"
            v-model="pathFilter"
            data-testid="code-search-path"
            class="field-input font-mono text-xs"
            placeholder="deploy/"
            maxlength="512"
          />
        </div>
        <div>
          <label class="field-label" for="code-search-language">Language filter</label>
          <select
            id="code-search-language"
            v-model="language"
            data-testid="code-search-language"
            class="field-input"
          >
            <option value="">Any language</option>
            <option v-for="lang in languages" :key="lang" :value="lang">{{ lang }}</option>
          </select>
        </div>
      </div>
      <p v-if="queryError" class="text-xs text-red-700" role="alert">{{ queryError }}</p>
    </form>

    <div class="p-4 sm:p-6">
      <div v-if="searchError" class="rounded-xl border border-red-200 bg-red-50 p-4 text-sm text-red-800" role="alert">
        {{ searchError }}
      </div>
      <div v-else-if="loading" class="flex items-center gap-2 p-6 text-sm text-slate-500">
        <AppIcon name="loader" :size="16" class="animate-spin" />
        Searching code…
      </div>
      <EmptyState
        v-else-if="!searched"
        compact
        icon="search"
        title="Search repository code"
        description="Search filenames and file contents across indexed branches. Pick a repository to inspect or build its local index."
      />
      <template v-else>
        <p class="mb-3 text-xs text-slate-500">
          Showing {{ results.length }} result{{ results.length === 1 ? '' : 's' }} for
          <span class="font-medium text-slate-700">“{{ lastQuery }}”</span>
        </p>
        <div v-if="results.length" class="divide-y divide-slate-100 rounded-xl border border-slate-200" data-testid="code-search-results">
          <button
            v-for="(result, index) in results"
            :key="resultKey(result)"
            type="button"
            class="block w-full px-4 py-3 text-left hover:bg-slate-50"
            :data-testid="`code-search-result-${index}`"
            @click="emit('open-result', result)"
          >
            <span class="flex flex-wrap items-center gap-2">
              <AppIcon name="file" :size="15" class="flex-none text-slate-500" />
              <span class="min-w-0 flex-1 truncate font-mono text-xs text-slate-900">
                <template v-for="(part, partIndex) in highlightParts(result.path, lastQuery)" :key="partIndex">
                  <mark v-if="part.match" class="rounded bg-amber-100 px-0.5 text-slate-900">{{ part.text }}</mark>
                  <template v-else>{{ part.text }}</template>
                </template>
              </span>
              <span class="badge bg-slate-100 font-mono text-slate-600 ring-slate-200">L{{ result.line }}</span>
            </span>
            <span class="mt-1 block text-[11px] text-slate-500">
              {{ result.repository_name }} · <span class="font-mono">{{ result.branch }}</span> · {{ result.language }} · {{ result.match_kind }} match
            </span>
            <span class="mt-2 block overflow-x-auto whitespace-pre rounded-lg bg-slate-50 px-3 py-2 font-mono text-[11px] leading-5 text-slate-700">
              <template v-for="(part, partIndex) in highlightParts(result.snippet, lastQuery)" :key="partIndex">
                <mark v-if="part.match" class="rounded bg-amber-100 px-0.5 text-slate-900">{{ part.text }}</mark>
                <template v-else>{{ part.text }}</template>
              </template>
            </span>
          </button>
        </div>
        <EmptyState
          v-else
          compact
          icon="search"
          title="No matching code"
          :description="`No indexed files matched “${lastQuery}” with the current filters.`"
        />
        <div v-if="hasMore" class="mt-4 text-center">
          <button
            type="button"
            class="btn-secondary text-xs"
            data-testid="code-search-more"
            :disabled="loadingMore"
            @click="runSearch(page + 1)"
          >
            <AppIcon v-if="loadingMore" name="loader" :size="13" class="animate-spin" />
            Load more results
          </button>
        </div>
      </template>
    </div>
  </div>
</template>
