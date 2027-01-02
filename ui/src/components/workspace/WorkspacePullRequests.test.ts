import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import WorkspacePullRequests from './WorkspacePullRequests.vue'
import { api } from '../../api/client'
import { useWorkspaceStore } from '../../stores/workspaceStore'
import type { PullRequest, Workspace } from '../../types/workspace'

vi.mock('../../api/client', () => ({
  api: {
    listPullRequests: vi.fn(),
    getPullRequest: vi.fn(),
    getPullRequestCommits: vi.fn(),
    getPullRequestChecks: vi.fn(),
    getPullRequestFiles: vi.fn(),
    getPullRequestJobLogs: vi.fn(),
    submitPullRequestReview: vi.fn(),
    dismissPullRequestReview: vi.fn(),
    createPullRequestReviewThread: vi.fn(),
    addPullRequestReviewComment: vi.fn(),
    updatePullRequestReviewThread: vi.fn(),
    listReviewTeams: vi.fn(),
    createReviewTeam: vi.fn(),
    deleteReviewTeam: vi.fn(),
    getReviewQueue: vi.fn(),
    addPullRequestReviewers: vi.fn(),
    removePullRequestReviewer: vi.fn(),
    removePullRequestReviewerTeam: vi.fn(),
  },
}))

const listPullRequests = vi.mocked(api.listPullRequests)
const getPullRequest = vi.mocked(api.getPullRequest)
const getPullRequestCommits = vi.mocked(api.getPullRequestCommits)
const getPullRequestChecks = vi.mocked(api.getPullRequestChecks)
const getPullRequestFiles = vi.mocked(api.getPullRequestFiles)
const getPullRequestJobLogs = vi.mocked(api.getPullRequestJobLogs)
const submitPullRequestReview = vi.mocked(api.submitPullRequestReview)
const dismissPullRequestReview = vi.mocked(api.dismissPullRequestReview)
const createPullRequestReviewThread = vi.mocked(api.createPullRequestReviewThread)
const addPullRequestReviewComment = vi.mocked(api.addPullRequestReviewComment)
const updatePullRequestReviewThread = vi.mocked(api.updatePullRequestReviewThread)
const listReviewTeams = vi.mocked(api.listReviewTeams)
const createReviewTeam = vi.mocked(api.createReviewTeam)
const deleteReviewTeam = vi.mocked(api.deleteReviewTeam)
const getReviewQueue = vi.mocked(api.getReviewQueue)
const addPullRequestReviewers = vi.mocked(api.addPullRequestReviewers)
const removePullRequestReviewer = vi.mocked(api.removePullRequestReviewer)
const removePullRequestReviewerTeam = vi.mocked(api.removePullRequestReviewerTeam)

const label = { id: 1, name: 'bug', color: 'dc2626', description: 'Defect' }

function makePr(overrides: Partial<PullRequest> = {}): PullRequest {
  return {
    id: 'pr-1',
    repository_id: 'repo-1',
    work_item_id: 'item-1',
    number: 7,
    title: 'Implement PR checks',
    description: 'Adds required checks and review controls.',
    source_branch_id: 'branch-1',
    target_branch: 'main',
    author: 'ada',
    status: 'open',
    review_status: 'pending',
    merge_commit_sha: '',
    labels: [label],
    requested_reviewers: ['grace'],
    head_sha: 'headsha1234567890abcdef',
    base_sha: 'basesha0987654321fedcba',
    source_branch: 'feature/code-prs',
    html_url: '',
    additions: 42,
    deletions: 7,
    changed_files: 3,
    comments_count: 2,
    draft: false,
    mergeable: true,
    closed_at: null,
    merged_by: '',
    created_at: '2026-12-25T10:00:00Z',
    updated_at: '2026-12-25T11:00:00Z',
    merged_at: null,
    ...overrides,
  }
}

function fixtureWorkspace(): Workspace {
  return {
    project: { id: 'project-1', name: 'Atlas', key_prefix: 'ATL' },
    repositories: [],
    branches: [
      {
        id: 'branch-1',
        repository_id: 'repo-1',
        work_item_id: 'item-1',
        name: 'feature/code-prs',
        head_commit_sha: 'headsha1234567890abcdef',
        status: 'open',
        merged_at: null,
        created_at: '2026-12-25T09:00:00Z',
        updated_at: '2026-12-25T10:00:00Z',
      },
    ],
    commits: [],
    tags: [],
    pull_requests: [],
    work_items: [
      {
        id: 'item-1',
        project_id: 'project-1',
        key: 'ATL-7',
        item_number: 7,
        feature_id: null,
        title: 'Implement PR checks',
        status: 'in_progress',
      },
    ],
  } as unknown as Workspace
}

function emptyList(overrides: Record<string, unknown> = {}) {
  return {
    pull_requests: [],
    page: 1,
    limit: 20,
    has_more: false,
    source: 'provider' as const,
    warnings: [],
    available_labels: [label],
    filters: { state: 'all', author: '', reviewer: '', label: '' },
    ...overrides,
  }
}

function mountComponent(overrides: Record<string, unknown> = {}) {
  const pinia = createPinia()
  setActivePinia(pinia)
  const store = useWorkspaceStore()
  store.projectId = 'project-1'
  store.workspace = fixtureWorkspace()
  return mount(WorkspacePullRequests, {
    props: {
      projectId: 'project-1',
      repositoryId: 'repo-1',
      canMerge: true,
      ...overrides,
    },
    global: {
      plugins: [pinia],
      stubs: { teleport: true },
    },
  })
}

describe('WorkspacePullRequests', () => {
  beforeEach(() => {
    vi.clearAllMocks()
    window.localStorage.clear()
    listPullRequests.mockResolvedValue(emptyList())
    getPullRequest.mockResolvedValue({
      pull_request: makePr(),
      timeline: [],
      available_labels: [label],
      warnings: [],
      source: 'provider',
    })
    getPullRequestCommits.mockResolvedValue({
      number: 7,
      commits: [],
      page: 1,
      limit: 30,
      has_more: false,
    })
    getPullRequestChecks.mockResolvedValue({
      pull_request_id: 'pr-1',
      number: 7,
      head_sha: 'headsha1234567890abcdef',
      base_branch: 'main',
      checks: [],
      required_contexts: [],
      required_known: true,
      warnings: [],
      source: 'provider',
    })
    getPullRequestFiles.mockResolvedValue({
      number: 7,
      files: [],
      page: 1,
      limit: 50,
      has_more: false,
      patch_limited: false,
      warnings: [],
    })
    getReviewQueue.mockResolvedValue({ items: [], count: 0 })
    listReviewTeams.mockResolvedValue({ teams: [], count: 0 })
    createReviewTeam.mockResolvedValue({
      id: 'team-new',
      project_id: 'project-1',
      name: 'Docs Owners',
      slug: 'docs-owners',
      description: '',
      members: ['grace', 'linus'],
      created_by: null,
      created_at: '2026-12-25T10:00:00Z',
      updated_at: '2026-12-25T10:00:00Z',
    })
    deleteReviewTeam.mockResolvedValue(undefined)
    addPullRequestReviewers.mockResolvedValue({
      pull_request: makePr(),
      assignments: [],
    })
    removePullRequestReviewer.mockResolvedValue(undefined)
    removePullRequestReviewerTeam.mockResolvedValue(undefined)
  })

  afterEach(() => {
    vi.restoreAllMocks()
  })

  it('filters, paginates, and emits merge and linked work item actions', async () => {
    const first = makePr()
    const second = makePr({ id: 'pr-2', number: 8, title: 'Second request' })
    listPullRequests.mockImplementation(async (_projectId, params = {}) =>
      emptyList({
        pull_requests: params.page === 2 ? [second] : [first],
        page: params.page ?? 1,
        has_more: params.page !== 2,
      }),
    )

    const wrapper = mountComponent()
    await flushPromises()
    expect(listPullRequests).toHaveBeenCalledWith('project-1', {
      repository_id: 'repo-1',
      state: 'all',
      author: '',
      reviewer: '',
      label: '',
      page: 1,
      limit: 20,
    })
    expect(wrapper.get('[data-testid="pr-row-7"]').text()).toContain('#7 Implement PR checks')
    expect(wrapper.get('[data-testid="pr-row-7"]').text()).toContain('bug')

    await wrapper.get('[data-testid="pr-next-page"]').trigger('click')
    await flushPromises()
    expect(wrapper.find('[data-testid="pr-row-8"]').exists()).toBe(true)
    expect(listPullRequests).toHaveBeenLastCalledWith(
      'project-1',
      expect.objectContaining({ page: 2 }),
    )

    await wrapper.get('[data-testid="pr-prev-page"]').trigger('click')
    await flushPromises()
    expect(wrapper.find('[data-testid="pr-row-7"]').exists()).toBe(true)

    await wrapper.get('[data-testid="pr-filter-state"]').setValue('merged')
    await flushPromises()
    await wrapper.get('[data-testid="pr-filter-author"]').setValue('Ada')
    await wrapper.get('[data-testid="pr-filter-reviewer"]').setValue('Grace')
    await wrapper.get('[data-testid="pr-filter-label"]').setValue('bug')
    await flushPromises()
    await wrapper.get('[data-testid="pr-filter-apply"]').trigger('click')
    await flushPromises()
    expect(listPullRequests).toHaveBeenLastCalledWith('project-1', {
      repository_id: 'repo-1',
      state: 'merged',
      author: 'Ada',
      reviewer: 'Grace',
      label: 'bug',
      page: 1,
      limit: 20,
    })

    await wrapper.get('[data-testid="pr-filter-reset"]').trigger('click')
    await flushPromises()
    expect(listPullRequests).toHaveBeenLastCalledWith(
      'project-1',
      expect.objectContaining({ state: 'all', author: '', reviewer: '', label: '', page: 1 }),
    )

    const row = wrapper.get('[data-testid="pr-row-7"]')
    const mergeButton = row.findAll('button').find((button) => button.text().includes('Merge PR'))
    expect(mergeButton).toBeTruthy()
    await mergeButton!.trigger('click')
    expect(wrapper.emitted('merge')?.[0]?.[0]).toMatchObject({ id: 'pr-1', number: 7 })

    const workItemButton = row.findAll('button').find((button) => button.text().includes('ATL-7'))
    expect(workItemButton).toBeTruthy()
    await workItemButton!.trigger('click')
    expect(wrapper.emitted('open-work-item')?.[0]).toEqual(['item-1'])
    wrapper.unmount()
  })

  it('shows a complete attributable conversation timeline and commit links', async () => {
    getPullRequest.mockResolvedValue({
      pull_request: makePr(),
      timeline: [
        {
          id: 'opened:0',
          type: 'opened',
          actor: 'ada',
          actor_name: 'Ada Lovelace',
          body: 'Adds required checks and review controls.',
          created_at: '2026-12-25T10:00:00Z',
        },
        {
          id: 'review:3',
          type: 'reviewed',
          actor: 'grace',
          actor_name: 'Grace Hopper',
          body: 'Looks good after the rename.',
          review_id: 3,
          review_state: 'APPROVED',
          review_comment_count: 1,
          commit_sha: 'reviewsha1234567890',
          created_at: '2026-12-25T10:30:00Z',
        },
        {
          id: 'rc:9',
          type: 'review_comment',
          actor: 'linus',
          actor_name: 'Linus Torvalds',
          body: 'Please rename this variable.',
          path: 'src/app.ts',
          line: 12,
          diff_hunk: '@@ -10,2 +10,2 @@\n-const b = 2\n+const b = 3',
          review_id: 3,
          commit_sha: 'reviewsha1234567890',
          created_at: '2026-12-25T10:20:00Z',
        },
        {
          id: 'timeline:5',
          type: 'merged',
          actor: 'ada',
          actor_name: 'Ada Lovelace',
          body: '',
          commit_sha: 'mergesha1234567890',
          created_at: '2026-12-25T11:00:00Z',
        },
      ],
      available_labels: [label],
      warnings: ['Timeline may be partial'],
      source: 'provider',
    })
    listPullRequests.mockResolvedValue(emptyList({ pull_requests: [makePr()] }))

    const wrapper = mountComponent()
    await flushPromises()
    await wrapper
      .get('[data-testid="pr-row-7"]')
      .findAll('button')
      .find((button) => button.text().includes('#7 Implement PR checks'))!
      .trigger('click')
    await flushPromises()

    expect(getPullRequest).toHaveBeenCalledWith('project-1', 'pr-1')
    const timeline = wrapper.get('[data-testid="pr-timeline"]')
    expect(timeline.text()).toContain('Ada Lovelace')
    expect(timeline.text()).toContain('Grace Hopper')
    expect(timeline.text()).toContain('Linus Torvalds')
    expect(timeline.text()).toContain('commented on src/app.ts:12')
    expect(timeline.text()).toContain('Please rename this variable.')
    expect(timeline.text()).toContain('reviewed (approved)')
    expect(timeline.text()).toContain('merged this pull request')
    expect(timeline.text()).toContain('const b = 3')
    expect(wrapper.text()).toContain('Timeline may be partial')

    const commentEvent = wrapper.get('[data-testid="pr-timeline-event-rc:9"]')
    const commitButton = commentEvent.findAll('button').find((button) => button.text().includes('reviewsha123'))
    expect(commitButton).toBeTruthy()
    await commitButton!.trigger('click')
    expect(wrapper.emitted('open-commit')?.[0]).toEqual(['reviewsha1234567890'])

    const commitsTab = wrapper.get('[data-testid="pr-tab-commits"]')
    await commitsTab.trigger('click')
    await flushPromises()
    expect(getPullRequestCommits).toHaveBeenCalledWith('project-1', 'pr-1', 1, 30)
    wrapper.unmount()
  })

  it('shows required and optional checks with duration, failure reason, logs and steps', async () => {
    getPullRequestChecks.mockResolvedValue({
      pull_request_id: 'pr-1',
      number: 7,
      head_sha: 'headsha1234567890abcdef',
      base_branch: 'main',
      checks: [
        {
          id: 'job:1',
          kind: 'job',
          name: 'test',
          context: 'CI / test (pull_request)',
          workflow: 'CI',
          job_name: 'test',
          event: 'pull_request',
          status: 'failure',
          conclusion: 'failure',
          required: true,
          required_known: true,
          duration_ms: 65000,
          failure_reason: 'Step "Run tests" failed',
          description: 'CI #12',
          logs_url: '/api/v1/projects/project-1/pull-requests/pr-1/checks/42/logs',
          provider_url: '',
          commit_sha: 'headsha1234567890abcdef',
          build_id: 'build-1',
          job_id: 'job-1',
          external_id: '42',
          attempt: 1,
          started_at: '2026-12-25T10:05:00Z',
          completed_at: '2026-12-25T10:06:05Z',
          steps: [
            { number: 1, name: 'Checkout', status: 'success', conclusion: 'success', duration_ms: 2000 },
            { number: 2, name: 'Run tests', status: 'failure', conclusion: 'failure', duration_ms: 63000 },
          ],
        },
        {
          id: 'status:2:lint',
          kind: 'status',
          name: 'lint',
          context: 'lint',
          workflow: '',
          job_name: '',
          event: '',
          status: 'success',
          conclusion: 'success',
          required: false,
          required_known: true,
          duration_ms: 1200,
          failure_reason: '',
          description: 'Lint passed',
          logs_url: '',
          provider_url: '',
          commit_sha: 'headsha1234567890abcdef',
          started_at: null,
          completed_at: null,
          steps: [],
        },
        {
          id: 'required:docs',
          kind: 'required',
          name: 'docs',
          context: 'docs',
          workflow: '',
          job_name: '',
          event: '',
          status: 'missing',
          conclusion: '',
          required: true,
          required_known: true,
          duration_ms: 0,
          failure_reason: 'Required check has not reported for this commit',
          description: '',
          logs_url: '',
          provider_url: '',
          commit_sha: 'headsha1234567890abcdef',
          started_at: null,
          completed_at: null,
          steps: [],
        },
      ],
      required_contexts: ['test', 'docs'],
      required_known: true,
      warnings: ['Branch protection lookup used cache'],
      source: 'provider',
    })
    getPullRequestJobLogs.mockResolvedValue('line one\nRun tests failed: expected 2, got 3')
    listPullRequests.mockResolvedValue(emptyList({ pull_requests: [makePr()] }))

    const wrapper = mountComponent()
    await flushPromises()
    await wrapper.get('[data-testid="pr-row-7"]').findAll('button').find((button) => button.text() === 'View details')!.trigger('click')
    await flushPromises()
    await wrapper.get('[data-testid="pr-tab-checks"]').trigger('click')
    await flushPromises()

    expect(getPullRequestChecks).toHaveBeenCalledWith('project-1', 'pr-1')
    expect(wrapper.get('[data-testid="pr-checks-summary"]').text()).toContain('3 checks')
    expect(wrapper.get('[data-testid="pr-checks-summary"]').text()).toContain('2 required')
    expect(wrapper.get('[data-testid="pr-checks-summary"]').text()).toContain('1 optional')
    expect(wrapper.text()).toContain('Branch protection lookup used cache')
    const failed = wrapper.get('[data-testid="pr-check-job:1"]')
    expect(failed.text()).toContain('Failed')
    expect(failed.text()).toContain('Required')
    expect(failed.text()).toContain('Step "Run tests" failed')
    expect(failed.text()).toContain('1m 5s')
    expect(wrapper.get('[data-testid="pr-check-status:2:lint"]').text()).toContain('Optional')
    expect(wrapper.get('[data-testid="pr-check-status:2:lint"]').text()).toContain('1.2s')
    expect(wrapper.get('[data-testid="pr-check-required:docs"]').text()).toContain('Missing')

    await failed.findAll('button').find((button) => button.text().includes('Show job steps'))!.trigger('click')
    const steps = wrapper.get('[data-testid="pr-check-steps"]')
    expect(steps.text()).toContain('Checkout')
    expect(steps.text()).toContain('Run tests')
    expect(steps.text()).toContain('1m 3s')

    await failed.get('[data-testid="pr-check-log"]').trigger('click')
    await flushPromises()
    expect(getPullRequestJobLogs).toHaveBeenCalledWith('project-1', 'pr-1', '42')
    expect(wrapper.get('[data-testid="pr-log-content"]').text()).toContain('Run tests failed: expected 2, got 3')

    await failed.get('[data-testid="pr-check-commit"]').trigger('click')
    expect(wrapper.emitted('open-commit')?.[0]).toEqual(['headsha1234567890abcdef'])
    wrapper.unmount()
  })

  it('renders files changed in unified/split modes, collapses, persists viewed state and pages', async () => {
    const patch = '@@ -1,2 +1,2 @@\n const x = 1\n-const y = 2\n+const y = 3'
    const firstFile = {
      filename: 'src/app.ts',
      status: 'modified',
      additions: 1,
      deletions: 1,
      changes: 2,
      patch,
    }
    const secondFile = {
      filename: 'assets/logo.png',
      status: 'added',
      additions: 0,
      deletions: 0,
      changes: 0,
      patch: '',
      binary: true,
    }
    const thirdFile = {
      filename: 'docs/readme.md',
      status: 'modified',
      additions: 1,
      deletions: 0,
      changes: 1,
      patch: '@@ -1 +1,2 @@\n old\n+new',
    }
    getPullRequestFiles.mockImplementation(async (_projectId, _prId, page = 1) => ({
      number: 7,
      files: page === 2 ? [thirdFile] : [firstFile, secondFile],
      page,
      limit: 50,
      has_more: page === 1,
      patch_limited: true,
      warnings: page === 1 ? ['Diff warning'] : [],
    }))
    listPullRequests.mockResolvedValue(emptyList({ pull_requests: [makePr()] }))

    const wrapper = mountComponent()
    await flushPromises()
    await wrapper.get('[data-testid="pr-row-7"]').findAll('button').find((button) => button.text() === 'Files')!.trigger('click')
    await flushPromises()

    expect(getPullRequestFiles).toHaveBeenCalledWith('project-1', 'pr-1', 1, 50)
    expect(wrapper.text()).toContain('Diff warning')
    const first = wrapper.get('[data-testid="pr-file-row-0"]')
    expect(first.text()).toContain('src/app.ts')
    expect(first.text()).toContain('const y = 3')
    expect(first.text()).toContain('const y = 2')
    expect(wrapper.get('[data-testid="pr-file-row-1"]').text()).toContain('Binary file')

    await wrapper.get('[data-testid="pr-diff-split"]').trigger('click')
    expect(wrapper.get('[data-testid="pr-diff-split"]').attributes('aria-pressed')).toBe('true')
    expect(first.text()).toContain('const y = 2')
    expect(first.text()).toContain('const y = 3')

    await wrapper.get('[data-testid="pr-file-toggle-0"]').trigger('click')
    expect(wrapper.get('[data-testid="pr-file-row-0"]').text()).not.toContain('const y = 2')
    const viewed = wrapper.get('[data-testid="pr-file-viewed-0"]')
    await viewed.setValue(true)
    expect((viewed.element as HTMLInputElement).checked).toBe(true)

    const storedViewed = window.localStorage.getItem('spm.pr.viewed:project-1:pr-1') ?? ''
    expect(JSON.parse(storedViewed)).toEqual(['src/app.ts'])
    const storedCollapsed = window.localStorage.getItem('spm.pr.collapsed:project-1:pr-1') ?? ''
    expect(JSON.parse(storedCollapsed)).toEqual(['src/app.ts'])

    await wrapper.get('[data-testid="pr-files-more"]').trigger('click')
    await flushPromises()
    expect(getPullRequestFiles).toHaveBeenLastCalledWith('project-1', 'pr-1', 2, 50)
    expect(wrapper.text()).toContain('docs/readme.md')
    wrapper.unmount()

    const remounted = mountComponent()
    await flushPromises()
    await remounted.get('[data-testid="pr-row-7"]').findAll('button').find((button) => button.text() === 'Files')!.trigger('click')
    await flushPromises()
    expect((remounted.get('[data-testid="pr-file-viewed-0"]').element as HTMLInputElement).checked).toBe(true)
    expect(remounted.get('[data-testid="pr-file-row-0"]').text()).not.toContain('const y = 2')
    remounted.unmount()
  })

  it('explains merge blockers and submits, dismisses and resolves reviews and threads', async () => {
    const review = {
      id: 'review-1',
      pull_request_id: 'pr-1',
      reviewer: 'grace',
      reviewer_name: 'Grace Hopper',
      provider: 'gitea',
      state: 'changes_requested',
      body: 'Fix docs',
      commit_sha: 'headsha1234567890abcdef',
      stale: false,
      dismissal_reason: '',
      submitted_at: '2026-12-25T10:30:00Z',
      created_at: '2026-12-25T10:30:00Z',
      updated_at: '2026-12-25T10:30:00Z',
    }
    const thread = {
      id: 'thread-1',
      pull_request_id: 'pr-1',
      path: 'src/app.ts',
      line: 12,
      commit_sha: 'headsha1234567890abcdef',
      resolved: false,
      created_at: '2026-12-25T10:20:00Z',
      updated_at: '2026-12-25T10:20:00Z',
      comments: [
        {
          id: 'comment-1',
          thread_id: 'thread-1',
          pull_request_id: 'pr-1',
          author: 'grace',
          author_name: 'Grace Hopper',
          body: 'Rename this.',
          created_at: '2026-12-25T10:20:00Z',
          updated_at: '2026-12-25T10:20:00Z',
        },
      ],
    }
    getPullRequest.mockResolvedValue({
      pull_request: makePr(),
      timeline: [],
      available_labels: [label],
      warnings: [],
      source: 'provider',
      reviews: [review],
      review_threads: [thread],
      merge_box: {
        blocked: true,
        reasons: [
          'Changes requested by Grace Hopper must be resolved or dismissed before merge',
          'Required check "docs" has not reported for this commit',
        ],
        required_approvals: 1,
        allow_self_approval: false,
        approval_count: 0,
        approvals: [],
        stale_approvals: ['Linus Torvalds'],
        changes_requested_by: ['Grace Hopper'],
        linked_work_item: true,
        required_checks_known: true,
        required_checks: ['docs'],
        failing_checks: ['docs'],
        pending_checks: [],
        allowed_merge_methods: ['merge', 'squash'],
        default_merge_method: 'squash',
        require_branch_up_to_date: true,
        delete_branch_on_merge: true,
        target_branch: 'main',
        mergeable_known: true,
        mergeable: false,
        has_conflicts: true,
        branch_up_to_date_known: true,
        branch_up_to_date: false,
        branch_behind_by: 2,
      },
    })
    submitPullRequestReview.mockResolvedValue({ ...review, state: 'changes_requested' })
    dismissPullRequestReview.mockResolvedValue({ ...review, state: 'dismissed' })
    createPullRequestReviewThread.mockResolvedValue({ ...thread, id: 'thread-new' })
    addPullRequestReviewComment.mockResolvedValue(thread.comments[0])
    updatePullRequestReviewThread.mockResolvedValue({ ...thread, resolved: true })
    listPullRequests.mockResolvedValue(emptyList({ pull_requests: [makePr()] }))

    const wrapper = mountComponent({ canReview: true })
    await flushPromises()
    await wrapper.get('[data-testid="pr-row-7"]').findAll('button').find((button) => button.text() === 'View details')!.trigger('click')
    await flushPromises()

    const mergeBox = wrapper.get('[data-testid="pr-merge-box"]')
    expect(mergeBox.text()).toContain('Merge blocked')
    expect(mergeBox.text()).toContain('0 / 1 approvals')
    expect(mergeBox.text()).toContain('1 stale')
    expect(mergeBox.text()).toContain('Changes requested by Grace Hopper must be resolved or dismissed before merge')
    expect(mergeBox.text()).toContain('Required check "docs" has not reported for this commit')
    expect(wrapper.get('[data-testid="pr-merge-methods"]').text()).toContain('merge, squash')
    expect(wrapper.get('[data-testid="pr-merge-methods"]').text()).toContain('default squash')
    expect(wrapper.get('[data-testid="pr-merge-conflicts"]').text()).toContain('Merge conflicts detected')
    expect(wrapper.get('[data-testid="pr-merge-freshness"]').text()).toContain('2 commit(s) behind target')
    expect(wrapper.get('[data-testid="pr-merge-delete-branch"]').text()).toContain('deleted after merge')
    const mergeButton = wrapper.get('[data-testid="pr-merge-button"]')
    expect(mergeButton.attributes('disabled')).toBeDefined()
    expect(wrapper.get('[data-testid="pr-merge-blocked-hint"]').text()).toContain('Changes requested by Grace Hopper')

    const reviewRow = wrapper.get('[data-testid="pr-review-row"]')
    expect(reviewRow.text()).toContain('Grace Hopper')
    expect(reviewRow.text()).toContain('changes requested')
    expect(reviewRow.text()).toContain('Fix docs')
    await wrapper.get('[data-testid="pr-review-dismiss"]').trigger('click')
    await flushPromises()
    expect(dismissPullRequestReview).toHaveBeenCalledWith('project-1', 'pr-1', 'review-1')

    await wrapper.get('[data-testid="pr-review-state"]').setValue('changes_requested')
    await wrapper.get('[data-testid="pr-review-body"]').setValue('Please add docs')
    await wrapper.get('[data-testid="pr-review-submit"]').trigger('click')
    await flushPromises()
    expect(submitPullRequestReview).toHaveBeenCalledWith('project-1', 'pr-1', {
      state: 'changes_requested',
      body: 'Please add docs',
    })

    await wrapper.get('[data-testid="pr-thread-new"]').trigger('click')
    await wrapper.get('[data-testid="pr-thread-path"]').setValue('src/reviews.ts')
    await wrapper.get('[data-testid="pr-thread-line"]').setValue('9')
    await wrapper.get('[data-testid="pr-thread-body"]').setValue('Cover this branch')
    await wrapper.get('[data-testid="pr-thread-submit"]').trigger('click')
    await flushPromises()
    expect(createPullRequestReviewThread).toHaveBeenCalledWith('project-1', 'pr-1', {
      path: 'src/reviews.ts',
      line: 9,
      body: 'Cover this branch',
    })

    const threadCard = wrapper.get('[data-testid="pr-thread-thread-1"]')
    expect(threadCard.text()).toContain('src/app.ts:12')
    expect(threadCard.text()).toContain('Rename this.')
    await wrapper.get('[data-testid="pr-thread-reply-input-thread-1"]').setValue('Will fix')
    await wrapper.get('[data-testid="pr-thread-reply-thread-1"]').trigger('click')
    await flushPromises()
    expect(addPullRequestReviewComment).toHaveBeenCalledWith('project-1', 'pr-1', 'thread-1', 'Will fix')

    await wrapper.get('[data-testid="pr-thread-toggle"]').trigger('click')
    await flushPromises()
    expect(updatePullRequestReviewThread).toHaveBeenCalledWith('project-1', 'pr-1', 'thread-1', true)
    wrapper.unmount()

    const readOnly = mountComponent()
    await flushPromises()
    await readOnly.get('[data-testid="pr-row-7"]').findAll('button').find((button) => button.text() === 'View details')!.trigger('click')
    await flushPromises()
    expect(readOnly.find('[data-testid="pr-review-form"]').exists()).toBe(false)
    expect(readOnly.find('[data-testid="pr-thread-new"]').exists()).toBe(false)
    expect(readOnly.find('[data-testid="pr-review-dismiss"]').exists()).toBe(false)
    readOnly.unmount()
  })

  it('shows the review queue, manages teams, assigns reviewers and renders CODEOWNERS, stale anchors and suggestions', async () => {
    const team = {
      id: 'team-1',
      project_id: 'project-1',
      name: 'Platform Reviewers',
      slug: 'platform-reviewers',
      description: 'Owns platform code',
      members: ['grace'],
      created_by: null,
      created_at: '2026-12-25T10:00:00Z',
      updated_at: '2026-12-25T10:00:00Z',
    }
    const thread = {
      id: 'thread-1',
      pull_request_id: 'pr-1',
      path: 'src/app.ts',
      line: 12,
      commit_sha: 'oldcommitsha1234567890',
      resolved: false,
      stale: true,
      created_at: '2026-12-25T10:20:00Z',
      updated_at: '2026-12-25T10:20:00Z',
      comments: [
        {
          id: 'comment-1',
          thread_id: 'thread-1',
          pull_request_id: 'pr-1',
          author: 'grace',
          author_name: 'Grace Hopper',
          body: 'Rename this.',
          suggestion: 'return ok(values);',
          created_at: '2026-12-25T10:20:00Z',
          updated_at: '2026-12-25T10:20:00Z',
        },
      ],
    }
    const pr = makePr({
      requested_reviewers: ['grace'],
      requested_reviewer_teams: ['platform-reviewers'],
    })
    listPullRequests.mockResolvedValue(emptyList({ pull_requests: [pr] }))
    getReviewQueue.mockResolvedValue({
      items: [{ ...pr, my_review_state: 'pending', my_review_stale: false }],
      count: 1,
    })
    listReviewTeams.mockResolvedValue({ teams: [team], count: 1 })
    getPullRequest.mockResolvedValue({
      pull_request: pr,
      timeline: [],
      available_labels: [label],
      warnings: [],
      source: 'provider',
      reviews: [],
      review_threads: [thread],
      merge_box: {
        blocked: true,
        reasons: ['Code owner approval from @org/platform-reviewers is required for src/app.ts'],
        required_approvals: 1,
        allow_self_approval: false,
        approval_count: 0,
        approvals: [],
        stale_approvals: [],
        changes_requested_by: [],
        linked_work_item: true,
        required_checks_known: true,
        required_checks: [],
        failing_checks: [],
        pending_checks: [],
        require_codeowners: true,
        codeowners_loaded: true,
        codeowners_source: 'CODEOWNERS',
        codeowners_requirements: [
          {
            pattern: '*.ts',
            paths: ['src/app.ts'],
            owners: ['@org/platform-reviewers'],
            approved_by: [],
            satisfied: false,
          },
        ],
      },
    })
    createPullRequestReviewThread.mockResolvedValue({ ...thread, id: 'thread-new' })
    addPullRequestReviewComment.mockResolvedValue(thread.comments[0])

    const wrapper = mountComponent({ canReview: true })
    await flushPromises()
    expect(getReviewQueue).toHaveBeenCalledWith('project-1')
    expect(listReviewTeams).toHaveBeenCalledWith('project-1')
    const queue = wrapper.get('[data-testid="pr-review-queue"]')
    expect(queue.text()).toContain('#7 Implement PR checks')
    expect(queue.text()).toContain('pending')

    await wrapper.get('[data-testid="pr-queue-row-7"]').trigger('click')
    await flushPromises()
    expect(getPullRequest).toHaveBeenCalledWith('project-1', 'pr-1')

    const reviewers = wrapper.get('[data-testid="pr-reviewers"]')
    expect(reviewers.text()).toContain('grace')
    expect(reviewers.text()).toContain('@Platform Reviewers')
    await wrapper.get('[data-testid="pr-reviewer-input"]').setValue('linus')
    await wrapper.get('[data-testid="pr-reviewer-team-select"]').setValue('platform-reviewers')
    await wrapper.get('[data-testid="pr-reviewer-add"]').trigger('click')
    await flushPromises()
    expect(addPullRequestReviewers).toHaveBeenCalledWith('project-1', 'pr-1', {
      reviewers: ['linus'],
      teams: ['platform-reviewers'],
    })
    await wrapper.get('[data-testid="pr-remove-reviewer-grace"]').trigger('click')
    await flushPromises()
    expect(removePullRequestReviewer).toHaveBeenCalledWith('project-1', 'pr-1', 'grace')
    await wrapper.get('[data-testid="pr-remove-team-platform-reviewers"]').trigger('click')
    await flushPromises()
    expect(removePullRequestReviewerTeam).toHaveBeenCalledWith(
      'project-1',
      'pr-1',
      'platform-reviewers',
    )

    const codeowners = wrapper.get('[data-testid="pr-codeowners"]')
    expect(codeowners.text()).toContain('CODEOWNERS')
    expect(codeowners.text()).toContain('*.ts')
    expect(codeowners.text()).toContain('@org/platform-reviewers')
    expect(codeowners.text()).toContain('owner approval required')

    const threadCard = wrapper.get('[data-testid="pr-thread-thread-1"]')
    expect(threadCard.text()).toContain('Stale anchor')
    expect(threadCard.text()).toContain('oldcommi')
    expect(threadCard.text()).toContain('return ok(values);')

    await wrapper.get('[data-testid="pr-thread-new"]').trigger('click')
    await wrapper.get('[data-testid="pr-thread-path"]').setValue('src/reviews.ts')
    await wrapper.get('[data-testid="pr-thread-line"]').setValue('9')
    await wrapper.get('[data-testid="pr-thread-body"]').setValue('Please fix this branch')
    await wrapper.get('[data-testid="pr-thread-suggestion"]').setValue('const fixed = true;')
    await wrapper.get('[data-testid="pr-thread-submit"]').trigger('click')
    await flushPromises()
    expect(createPullRequestReviewThread).toHaveBeenCalledWith('project-1', 'pr-1', {
      path: 'src/reviews.ts',
      line: 9,
      body: 'Please fix this branch',
      suggestion: 'const fixed = true;',
    })

    await wrapper.get('[data-testid="pr-thread-reply-input-thread-1"]').setValue('Applied the fix')
    await wrapper.get('[data-testid="pr-thread-reply-suggestion-thread-1"]').setValue('return true;')
    await wrapper.get('[data-testid="pr-thread-reply-thread-1"]').trigger('click')
    await flushPromises()
    expect(addPullRequestReviewComment).toHaveBeenCalledWith(
      'project-1',
      'pr-1',
      'thread-1',
      'Applied the fix',
      'return true;',
    )

    await wrapper.get('[data-testid="pr-detail-back"]').trigger('click')
    await flushPromises()
    await wrapper.get('[data-testid="pr-teams-open"]').trigger('click')
    await flushPromises()
    expect(wrapper.get('[data-testid="pr-team-row-platform-reviewers"]').text()).toContain(
      'Platform Reviewers',
    )
    await wrapper.get('[data-testid="pr-team-name"]').setValue('Docs Owners')
    await wrapper.get('[data-testid="pr-team-slug"]').setValue('docs-owners')
    await wrapper.get('[data-testid="pr-team-members"]').setValue('grace, linus')
    await wrapper.get('[data-testid="pr-team-create"]').trigger('click')
    await flushPromises()
    expect(createReviewTeam).toHaveBeenCalledWith('project-1', {
      name: 'Docs Owners',
      slug: 'docs-owners',
      members: ['grace', 'linus'],
    })
    await wrapper.get('[data-testid="pr-team-delete-platform-reviewers"]').trigger('click')
    await flushPromises()
    expect(deleteReviewTeam).toHaveBeenCalledWith('project-1', 'team-1')
    wrapper.unmount()
  })
})
