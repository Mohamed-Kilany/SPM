import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import WorkspaceCodeSearch from './WorkspaceCodeSearch.vue'
import { api } from '../../api/client'
import { useWorkspaceStore } from '../../stores/workspaceStore'
import type {
  CodeSearchIndexStatus,
  CodeSearchResponse,
  CodeSearchResult,
  GitRepository,
  Workspace,
} from '../../types/workspace'

vi.mock('../../api/client', () => ({
  api: {
    getRepositoryCodeSearch: vi.fn(),
    getProjectCodeSearch: vi.fn(),
    indexRepositoryCodeSearch: vi.fn(),
  },
}))

const getRepositoryCodeSearch = vi.mocked(api.getRepositoryCodeSearch)
const getProjectCodeSearch = vi.mocked(api.getProjectCodeSearch)
const indexRepositoryCodeSearch = vi.mocked(api.indexRepositoryCodeSearch)

const repository: GitRepository = {
  id: 'repo-1',
  project_id: 'project-1',
  provider: 'gitea',
  name: 'atlas',
  url: '',
  default_branch: 'main',
  default_branch_sha: 'abc123',
  default_branch_protected: false,
  external_id: '',
  provider_repo_id: 1,
  provider_full_name: 'org/atlas',
  sync_status: 'ok',
  last_sync_attempt_at: null,
  last_synced_at: null,
  last_sync_error: '',
  provider_updated_at: null,
  webhook_token: '',
  webhook_url: '',
  created_at: '2026-12-25T10:00:00Z',
  updated_at: '2026-12-25T10:00:00Z',
}

const readyStatus: CodeSearchIndexStatus = {
  repository_id: 'repo-1',
  branch: 'main',
  commit_sha: 'abcdef1234567890',
  status: 'ready',
  file_count: 12,
  line_count: 240,
  byte_count: 4096,
  skipped_count: 1,
  truncated: false,
  stale: false,
  indexed_at: '2026-12-25T10:00:00Z',
  last_attempt_at: '2026-12-25T10:00:00Z',
  last_error: '',
}

const firstResult: CodeSearchResult = {
  repository_id: 'repo-1',
  repository_name: 'atlas',
  branch: 'main',
  path: 'deploy/configmap.yaml',
  line: 6,
  language: 'yaml',
  snippet: 'message: "SPM E2E delivery evidence"',
  commit_sha: 'abc123',
  match_kind: 'content',
}

const secondResult: CodeSearchResult = {
  ...firstResult,
  path: 'src/app.ts',
  line: 3,
  language: 'typescript',
  snippet: 'const evidence = true',
}

function statusResponse(status: CodeSearchIndexStatus = readyStatus): CodeSearchResponse {
  return {
    query: '',
    results: [],
    page: 1,
    limit: 25,
    has_more: false,
    repository_id: 'repo-1',
    status,
  }
}

function mountSearch(props: Record<string, unknown> = {}) {
  const pinia = createPinia()
  setActivePinia(pinia)
  const store = useWorkspaceStore()
  store.projectId = 'project-1'
  store.workspace = {
    project: { id: 'project-1', name: 'Atlas', key_prefix: 'ATL' },
    repositories: [repository],
    branches: [],
    commits: [],
    tags: [],
    pull_requests: [],
    work_items: [],
  } as unknown as Workspace
  return mount(WorkspaceCodeSearch, {
    props: {
      projectId: 'project-1',
      repositories: [repository],
      selectedRepositoryId: 'repo-1',
      selectedRef: 'main',
      canWriteCode: true,
      ...props,
    },
    global: { plugins: [pinia] },
  })
}

describe('WorkspaceCodeSearch', () => {
  beforeEach(() => {
    vi.clearAllMocks()
    getRepositoryCodeSearch.mockResolvedValue(statusResponse())
    getProjectCodeSearch.mockResolvedValue({
      query: '',
      results: [],
      page: 1,
      limit: 25,
      has_more: false,
    })
  })

  afterEach(() => {
    vi.restoreAllMocks()
  })

  it('shows index status and rebuilds the selected branch when permitted', async () => {
    const wrapper = mountSearch()
    await flushPromises()
    expect(getRepositoryCodeSearch).toHaveBeenCalledWith('project-1', 'repo-1', { branch: 'main' })
    expect(wrapper.get('[data-testid="code-search-status"]').text()).toContain('Indexed 12 files')
    expect(wrapper.get('[data-testid="code-search-status"]').text()).toContain('1 skipped')

    indexRepositoryCodeSearch.mockResolvedValue({ ...readyStatus, file_count: 15 })
    await wrapper.get('[data-testid="code-search-index"]').trigger('click')
    await flushPromises()
    expect(indexRepositoryCodeSearch).toHaveBeenCalledWith('project-1', 'repo-1', 'main')
    expect(wrapper.get('[data-testid="code-search-status"]').text()).toContain('Indexed 15 files')
    wrapper.unmount()

    getRepositoryCodeSearch.mockResolvedValue(
      statusResponse({ ...readyStatus, status: 'not_indexed', file_count: 0, line_count: 0, indexed_at: null }),
    )
    const readOnly = mountSearch({ canWriteCode: false })
    await flushPromises()
    expect(readOnly.get('[data-testid="code-search-status"]').text()).toContain('Not indexed for branch')
    expect(readOnly.find('[data-testid="code-search-index"]').exists()).toBe(false)
    readOnly.unmount()
  })

  it('validates queries, applies filters and renders snippets without HTML injection', async () => {
    const wrapper = mountSearch()
    await flushPromises()
    const callsBeforeInvalid = getRepositoryCodeSearch.mock.calls.length

    await wrapper.get('[data-testid="code-search-query"]').setValue('a')
    await wrapper.get('[data-testid="code-search-form"]').trigger('submit')
    await flushPromises()
    expect(wrapper.text()).toContain('Enter at least 2 characters to search.')
    expect(getRepositoryCodeSearch).toHaveBeenCalledTimes(callsBeforeInvalid)

    const payloadSnippet = 'const x = "<img src=x onerror=window.__searchXss=1> evidence"'
    getRepositoryCodeSearch.mockResolvedValue({
      query: 'evidence',
      results: [{ ...firstResult, snippet: payloadSnippet }],
      page: 1,
      limit: 25,
      has_more: false,
      repository_id: 'repo-1',
      status: readyStatus,
    })
    await wrapper.get('[data-testid="code-search-query"]').setValue('evidence')
    await wrapper.get('[data-testid="code-search-path"]').setValue('deploy/')
    await wrapper.get('[data-testid="code-search-language"]').setValue('yaml')
    await wrapper.get('[data-testid="code-search-form"]').trigger('submit')
    await flushPromises()

    expect(getRepositoryCodeSearch).toHaveBeenLastCalledWith('project-1', 'repo-1', {
      q: 'evidence',
      branch: 'main',
      path: 'deploy/',
      language: 'yaml',
      page: 1,
      limit: 25,
    })
    const result = wrapper.get('[data-testid="code-search-result-0"]')
    expect(result.text()).toContain('deploy/configmap.yaml')
    expect(result.text()).toContain('L6')
    expect(result.text()).toContain('main')
    expect(result.text()).toContain(payloadSnippet)
    expect(wrapper.find('img').exists()).toBe(false)
    expect(result.get('mark').text()).toBe('evidence')
    expect((window as unknown as Record<string, unknown>).__searchXss).toBeUndefined()

    await result.trigger('click')
    const emitted = wrapper.emitted('open-result')
    expect(emitted).toHaveLength(1)
    expect(emitted?.[0]?.[0]).toMatchObject({ path: 'deploy/configmap.yaml', line: 6 })
    wrapper.unmount()
  })

  it('surfaces search failures and pages project-wide results', async () => {
    getRepositoryCodeSearch.mockResolvedValueOnce(statusResponse()).mockRejectedValueOnce(
      new Error('Code search exceeded its time limit'),
    )
    const wrapper = mountSearch()
    await flushPromises()
    await wrapper.get('[data-testid="code-search-query"]').setValue('delivery')
    await wrapper.get('[data-testid="code-search-form"]').trigger('submit')
    await flushPromises()
    expect(wrapper.get('[role="alert"]').text()).toContain('Code search exceeded its time limit')
    wrapper.unmount()

    getProjectCodeSearch
      .mockResolvedValueOnce({
        query: 'delivery',
        results: [firstResult],
        page: 1,
        limit: 25,
        has_more: true,
      })
      .mockResolvedValueOnce({
        query: 'delivery',
        results: [secondResult],
        page: 2,
        limit: 25,
        has_more: false,
      })
    const projectWide = mountSearch({ selectedRepositoryId: '', selectedRef: '' })
    await projectWide.get('[data-testid="code-search-query"]').setValue('delivery')
    await projectWide.get('[data-testid="code-search-form"]').trigger('submit')
    await flushPromises()
    expect(getProjectCodeSearch).toHaveBeenNthCalledWith(1, 'project-1', {
      q: 'delivery',
      branch: undefined,
      path: undefined,
      language: undefined,
      page: 1,
      limit: 25,
    })
    expect(projectWide.findAll('[data-testid^="code-search-result-"]')).toHaveLength(1)
    await projectWide.get('[data-testid="code-search-more"]').trigger('click')
    await flushPromises()
    expect(getProjectCodeSearch).toHaveBeenNthCalledWith(2, 'project-1', {
      q: 'delivery',
      branch: undefined,
      path: undefined,
      language: undefined,
      page: 2,
      limit: 25,
    })
    expect(projectWide.findAll('[data-testid^="code-search-result-"]')).toHaveLength(2)
    expect(projectWide.find('[data-testid="code-search-more"]').exists()).toBe(false)
    expect(projectWide.emitted('result-count')).toEqual([[1], [2]])
    projectWide.unmount()
  })
})
