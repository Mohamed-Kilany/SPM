import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { createMemoryHistory, createRouter } from 'vue-router'
import WorkspaceCode from './WorkspaceCode.vue'
import { api } from '../../api/client'
import { useWorkspaceStore } from '../../stores/workspaceStore'
import type { Workspace } from '../../types/workspace'

vi.mock('../../api/client', () => ({
  api: {
    getRepositoryTree: vi.fn(),
    getRepositoryFile: vi.fn(),
    getRepositoryBlame: vi.fn(),
    getRepositoryBranches: vi.fn(),
    getRepositoryCommits: vi.fn(),
    getRepositoryTags: vi.fn(),
    getRepositoryCodeSearch: vi.fn(),
    getProjectCodeSearch: vi.fn(),
    indexRepositoryCodeSearch: vi.fn(),
    downloadRepositoryRaw: vi.fn(),
    provisionRepository: vi.fn(),
    syncRepository: vi.fn(),
    createBranch: vi.fn(),
    createPullRequest: vi.fn(),
    mergePullRequest: vi.fn(),
    getPullRequest: vi.fn(),
    getPullRequestFiles: vi.fn(),
  },
}))

const getRepositoryTree = vi.mocked(api.getRepositoryTree)
const getRepositoryFile = vi.mocked(api.getRepositoryFile)
const getRepositoryBlame = vi.mocked(api.getRepositoryBlame)
const getRepositoryCommits = vi.mocked(api.getRepositoryCommits)

const repositoryEntry = {
  type: 'file',
  name: 'big.log',
  path: 'big.log',
  sha: 'bigsha',
  size: 2 * 1024 * 1024,
}
const binaryEntry = {
  type: 'file',
  name: 'logo.bin',
  path: 'logo.bin',
  sha: 'binsha',
  size: 512,
}
const sourceEntry = {
  type: 'file',
  name: 'app.ts',
  path: 'src/app.ts',
  sha: 'appsha',
  size: 42,
}

function treeResponse(entries = [repositoryEntry, binaryEntry, sourceEntry], overrides = {}) {
  return {
    ref: 'main',
    path: '',
    entries,
    total: entries.length,
    offset: 0,
    limit: 200,
    has_more: false,
    ...overrides,
  }
}

function fixtureWorkspace(): Workspace {
  return {
    project: { id: 'project-1', name: 'Atlas', key_prefix: 'ATL' },
    repositories: [
      {
        id: 'repo-1',
        project_id: 'project-1',
        provider: 'gitea',
        name: 'atlas',
        url: '',
        default_branch: 'main',
        default_branch_sha: '',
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
      },
    ],
    branches: [],
    commits: [],
    tags: [],
    pull_requests: [],
    work_items: [],
  } as unknown as Workspace
}

function emptyPage() {
  return { page: 1, limit: 50, has_more: false, source: 'provider' as const }
}

async function mountCode() {
  const pinia = createPinia()
  setActivePinia(pinia)
  const store = useWorkspaceStore()
  store.projectId = 'project-1'
  store.workspace = fixtureWorkspace()
  const router = createRouter({
    history: createMemoryHistory(),
    routes: [{ path: '/projects/:id', name: 'workspace', component: { template: '<div />' } }],
  })
  await router.push({
    name: 'workspace',
    params: { id: 'project-1' },
    query: { tab: 'code' },
  })
  await router.isReady()
  const wrapper = mount(WorkspaceCode, {
    global: {
      plugins: [pinia, router],
      stubs: { teleport: true },
    },
  })
  await flushPromises()
  return wrapper
}

describe('WorkspaceCode code browser', () => {
  beforeEach(() => {
    vi.clearAllMocks()
    vi.stubGlobal('scrollTo', vi.fn())
    Element.prototype.scrollIntoView = vi.fn()
    Object.defineProperty(navigator, 'clipboard', {
      value: { writeText: vi.fn().mockResolvedValue(undefined) },
      configurable: true,
    })
    vi.spyOn(window.history, 'replaceState').mockImplementation(() => undefined)

    getRepositoryTree.mockResolvedValue(treeResponse())
    getRepositoryFile.mockImplementation(async (_project, _repo, _ref, path) => {
      if (path === 'big.log') {
        return {
          type: 'file',
          name: 'big.log',
          path,
          sha: 'bigsha',
          size: 2 * 1024 * 1024,
          content: '',
          encoding: '',
          binary: false,
          truncated: false,
          too_large: true,
          last_commit_sha: 'c2',
          last_commit_message: 'grow log',
          last_author_date: '2026-12-25T10:00:00Z',
        }
      }
      if (path === 'logo.bin') {
        return {
          type: 'file',
          name: 'logo.bin',
          path,
          sha: 'binsha',
          size: 512,
          content: '',
          encoding: '',
          binary: true,
          truncated: false,
          too_large: false,
          last_commit_message: 'add logo',
          last_author_date: '2026-12-24T10:00:00Z',
        }
      }
      return {
        type: 'file',
        name: 'app.ts',
        path,
        sha: 'appsha',
        size: 42,
        content: 'const answer = 42\n// comment\n',
        encoding: 'base64',
        binary: false,
        truncated: false,
        too_large: false,
        last_commit_message: 'update app',
        last_author_date: '2026-12-25T12:00:00Z',
      }
    })
    getRepositoryBlame.mockResolvedValue({
      ref: 'main',
      path: 'src/app.ts',
      sha: 'appsha',
      partial: false,
      lines: [
        {
          line: 1,
          sha: 'abcdef1234567890',
          message: 'add app',
          author_name: 'Ada Lovelace',
          author_email: 'ada@example.com',
          committed_at: '2026-12-25T10:00:00Z',
        },
      ],
    })
    vi.mocked(api.getRepositoryBranches).mockResolvedValue({ branches: [], ...emptyPage() })
    vi.mocked(api.getRepositoryTags).mockResolvedValue({ tags: [], ...emptyPage(), source: 'cache' })
    getRepositoryCommits.mockResolvedValue({
      ref: 'main',
      commits: [
        {
          sha: 'c2',
          message: 'update app',
          author_name: 'Ada',
          author_email: 'ada@example.com',
          committed_at: '2026-12-25T10:00:00Z',
        },
      ],
      ...emptyPage(),
    })
  })

  afterEach(() => {
    vi.unstubAllGlobals()
    vi.restoreAllMocks()
  })

  it('shows guarded large-file and binary metadata views with download actions', async () => {
    const wrapper = await mountCode()

    await wrapper.get('[data-testid="code-entry-big.log"]').trigger('click')
    await flushPromises()
    expect(wrapper.find('[data-testid="code-large-guard"]').exists()).toBe(true)
    expect(wrapper.get('[data-testid="code-large-guard"]').text()).toContain(
      'exceeds the 1 MB browser limit',
    )
    expect(wrapper.find('[data-testid="code-file-viewer"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="code-blame-toggle"]').exists()).toBe(false)
    expect(wrapper.find('[data-testid="code-download-guard"]').exists()).toBe(true)

    await wrapper.get('[data-testid="code-entry-logo.bin"]').trigger('click')
    await flushPromises()
    const guard = wrapper.get('[data-testid="code-binary-guard"]')
    expect(guard.text()).toContain('Binary file')
    expect(wrapper.text()).toContain('binsha')
    expect(wrapper.text()).toContain('add logo')
    expect(wrapper.find('[data-testid="code-download-guard"]').exists()).toBe(true)
    expect(wrapper.find('[data-testid="code-copy"]').exists()).toBe(false)
    wrapper.unmount()
  })

  it('pages large trees lazily and searches on the server', async () => {
    const a = { ...repositoryEntry, name: 'a.txt', path: 'a.txt' }
    const b = { ...binaryEntry, name: 'b.txt', path: 'b.txt' }
    const c = { ...sourceEntry, name: 'c.txt', path: 'c.txt' }
    const needle = { ...sourceEntry, name: 'needle.go', path: 'needle.go' }
    getRepositoryTree.mockImplementation(async (_project, _repo, _ref, _path, options = {}) => {
      if (options.q === 'needle') {
        return treeResponse([needle], { total: 1, offset: 0, has_more: false })
      }
      if ((options.offset ?? 0) >= 2) {
        return treeResponse([c], { total: 3, offset: 2, has_more: false })
      }
      return treeResponse([a, b], { total: 3, offset: 0, has_more: true })
    })

    const wrapper = await mountCode()
    expect(wrapper.find('[data-testid="code-entry-a.txt"]').exists()).toBe(true)
    expect(wrapper.find('[data-testid="code-entry-c.txt"]').exists()).toBe(false)
    await wrapper.get('[data-testid="code-tree-more"]').trigger('click')
    await flushPromises()
    expect(wrapper.find('[data-testid="code-entry-c.txt"]').exists()).toBe(true)
    expect(getRepositoryTree).toHaveBeenCalledWith(
      'project-1',
      'repo-1',
      'main',
      '',
      expect.objectContaining({ offset: 2, limit: 200, q: '' }),
    )

    await wrapper.get('[data-testid="code-tree-search"]').setValue('needle')
    await vi.waitFor(
      () =>
        expect(getRepositoryTree).toHaveBeenCalledWith(
          'project-1',
          'repo-1',
          'main',
          '',
          expect.objectContaining({ offset: 0, q: 'needle' }),
        ),
      { timeout: 2000 },
    )
    await flushPromises()
    expect(wrapper.find('[data-testid="code-entry-needle.go"]').exists()).toBe(true)
    expect(wrapper.find('[data-testid="code-entry-a.txt"]').exists()).toBe(false)
    wrapper.unmount()
  })

  it('highlights a file, shows blame, copies permalinks and filters history', async () => {
    const wrapper = await mountCode()
    await wrapper.get('[data-testid="code-entry-app.ts"]').trigger('click')
    await flushPromises()

    expect(wrapper.get('[data-testid="code-row-1"]').text()).toContain('const answer = 42')
    expect(wrapper.find('[data-testid="code-row-1"] .text-violet-700').exists()).toBe(true)
    const lineLink = wrapper.get('#code-line-1')
    expect(lineLink.attributes('href')).toContain('file=src/app.ts')
    expect(lineLink.attributes('href')).toContain('line=1')

    await wrapper.get('[data-testid="code-raw-toggle"]').trigger('click')
    expect(wrapper.get('[data-testid="code-raw-toggle"]').attributes('aria-pressed')).toBe('true')
    expect(wrapper.find('[data-testid="code-row-1"] .text-violet-700').exists()).toBe(false)
    await wrapper.get('[data-testid="code-raw-toggle"]').trigger('click')

    await wrapper.get('[data-testid="code-blame-toggle"]').trigger('click')
    await flushPromises()
    expect(getRepositoryBlame).toHaveBeenCalledWith(
      'project-1',
      'repo-1',
      'main',
      'src/app.ts',
    )
    const blameLine = wrapper.get('[data-testid="code-blame-line-1"]')
    expect(blameLine.text()).toContain('Ada Lovelace')
    expect(blameLine.attributes('title')).toContain('add app')
    expect(wrapper.get('#code-line-1').attributes('href')).toContain('blame=1')

    await wrapper.get('#code-line-1').trigger('click')
    await flushPromises()
    const copied = vi.mocked(navigator.clipboard.writeText).mock.calls[0]?.[0] ?? ''
    expect(copied).toContain('file=src/app.ts')
    expect(copied).toContain('line=1')
    expect(copied).toContain('blame=1')

    await wrapper.get('[data-testid="code-history"]').trigger('click')
    await flushPromises()
    expect(getRepositoryCommits).toHaveBeenCalledWith(
      'project-1',
      'repo-1',
      'main',
      1,
      50,
      'src/app.ts',
    )
    expect(wrapper.text()).toContain('File history for')
    expect(wrapper.text()).toContain('update app')

    const clearFilter = wrapper.findAll('button').find((button) => button.text() === 'Show all commits')
    expect(clearFilter).toBeTruthy()
    await clearFilter!.trigger('click')
    await flushPromises()
    expect(getRepositoryCommits).toHaveBeenLastCalledWith(
      'project-1',
      'repo-1',
      'main',
      1,
      50,
      '',
    )
    wrapper.unmount()
  })

  it('searches code from the lazy Search tab and opens the matched file line', async () => {
    const status = {
      repository_id: 'repo-1',
      branch: 'main',
      commit_sha: 'abcdef1234567890',
      status: 'ready',
      file_count: 1,
      line_count: 10,
      byte_count: 300,
      skipped_count: 0,
      truncated: false,
      stale: false,
      indexed_at: '2026-12-25T10:00:00Z',
      last_attempt_at: '2026-12-25T10:00:00Z',
      last_error: '',
    }
    const result = {
      repository_id: 'repo-1',
      repository_name: 'atlas',
      branch: 'main',
      path: 'deploy/configmap.yaml',
      line: 6,
      language: 'yaml',
      snippet: 'message: "SPM E2E delivery evidence"',
      commit_sha: 'abcdef1234567890',
      match_kind: 'content',
    }
    vi.mocked(api.getRepositoryCodeSearch).mockImplementation(async (_project, _repo, params = {}) => ({
      query: params.q ?? '',
      results: params.q ? [result] : [],
      page: 1,
      limit: 25,
      has_more: false,
      repository_id: 'repo-1',
      status,
    }))
    const manifest = [
      'apiVersion: v1',
      'kind: ConfigMap',
      'metadata:',
      '  name: spm-e2e',
      'data:',
      '  message: "SPM E2E delivery evidence"',
    ].join('\n')
    getRepositoryFile.mockImplementation(async (_project, _repo, _ref, path) => {
      if (path === 'deploy/configmap.yaml') {
        return {
          type: 'file',
          name: 'configmap.yaml',
          path,
          sha: 'manifestsha',
          size: manifest.length,
          content: manifest,
          encoding: 'base64',
          binary: false,
          truncated: false,
          too_large: false,
          last_commit_message: 'add manifest',
          last_author_date: '2026-12-25T10:00:00Z',
        }
      }
      return {
        type: 'file',
        name: 'app.ts',
        path,
        sha: 'appsha',
        size: 42,
        content: 'const answer = 42\n// comment\n',
        encoding: 'base64',
        binary: false,
        truncated: false,
        too_large: false,
      }
    })

    const wrapper = await mountCode()
    const searchTab = wrapper.findAll('button').find((button) => button.text().startsWith('Search'))
    expect(searchTab).toBeTruthy()
    await searchTab!.trigger('click')
    await vi.waitFor(() =>
      expect(wrapper.find('[data-testid="code-search-query"]').exists()).toBe(true),
    )
    await flushPromises()
    expect(wrapper.get('[data-testid="code-search-status"]').text()).toContain('Indexed 1 files')

    await wrapper.get('[data-testid="code-search-query"]').setValue('delivery evidence')
    await wrapper.get('[data-testid="code-search-form"]').trigger('submit')
    await flushPromises()
    const resultButton = wrapper.get('[data-testid="code-search-result-0"]')
    expect(resultButton.text()).toContain('deploy/configmap.yaml')
    expect(resultButton.text()).toContain('L6')

    await resultButton.trigger('click')
    await flushPromises()
    expect(getRepositoryFile).toHaveBeenCalledWith(
      'project-1',
      'repo-1',
      'main',
      'deploy/configmap.yaml',
    )
    expect(wrapper.get('[data-testid="code-file-path"]').text()).toBe('deploy/configmap.yaml')
    const row = wrapper.get('[data-testid="code-row-6"]')
    expect(row.text()).toContain('SPM E2E delivery evidence')
    expect(row.classes()).toContain('bg-amber-50')
    wrapper.unmount()
  })
})
