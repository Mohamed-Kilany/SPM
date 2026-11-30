import { beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import WorkItemDrawer from '../components/workspace/WorkItemDrawer.vue'
import AiCopilot from '../components/workspace/AiCopilot.vue'
import AppIcon from '../components/AppIcon.vue'
import { api } from '../api/client'
import { useWorkspaceStore } from '../stores/workspaceStore'
import type { AiAskResponse } from '../types/ai'
import type { WorkItemDetail } from '../types/workspace'

vi.mock('../api/client', async (importOriginal) => {
  const actual = await importOriginal<typeof import('../api/client')>()
  return {
    ...actual,
    api: {
      ...actual.api,
      getWorkItemDetail: vi.fn(),
      aiAsk: vi.fn(),
      aiSearch: vi.fn(),
      aiInsights: vi.fn(),
    },
  }
})

const getDetail = vi.mocked(api.getWorkItemDetail)
const ask = vi.mocked(api.aiAsk)

const PAYLOAD = '<img src=x onerror="window.__spmXss=1">'
const NOW = '2026-01-01T00:00:00Z'

function detailFixture(): WorkItemDetail {
  return {
    id: 'item-1',
    project_id: 'project-1',
    key: 'SPM-1',
    item_number: 1,
    feature_id: null,
    parent_id: null,
    type: 'task',
    title: 'Security fixture',
    description: PAYLOAD,
    acceptance_criteria: '',
    status: 'todo',
    priority: 'medium',
    severity: null,
    assignee_id: null,
    reporter_id: null,
    estimate_points: null,
    sprint_id: null,
    release_id: null,
    environment_id: null,
    due_date: null,
    reproduction_steps: '',
    expected_result: '',
    actual_result: '',
    labels: [],
    created_at: NOW,
    updated_at: NOW,
    closed_at: null,
    revision: 1,
    children: [],
    comments: [
      {
        id: 'comment-1',
        project_id: 'project-1',
        entity_type: 'work_item',
        entity_id: 'item-1',
        author_id: 'user-1',
        author_name: 'Eve',
        body: PAYLOAD,
        mentions: [],
        created_at: NOW,
        updated_at: NOW,
        edited_at: null,
      },
    ],
    attachments: [
      {
        id: 'attachment-1',
        project_id: 'project-1',
        entity_type: 'work_item',
        entity_id: 'item-1',
        filename: `${PAYLOAD}.txt`,
        mime_type: 'text/plain',
        size_bytes: 42,
        checksum_sha256: 'abc',
        scan_status: 'clean',
        scan_engine: 'test',
        uploaded_by: null,
        uploader_name: 'Eve',
        created_at: NOW,
        download_url: '/api/v1/projects/project-1/attachments/attachment-1/download',
      },
    ],
    watchers: [],
    watching: false,
    links: [],
    activity: [],
    branches: [],
    pull_requests: [],
    child_count: 0,
    comment_count: 1,
    attachment_count: 1,
    watcher_count: 0,
  }
}

function mountDrawer() {
  const pinia = createPinia()
  setActivePinia(pinia)
  useWorkspaceStore().projectId = 'project-1'
  return mount(WorkItemDrawer, {
    props: { modelValue: true, itemId: 'item-1' },
    global: { plugins: [pinia], stubs: { teleport: true } },
  })
}

function expectInert(wrapper: ReturnType<typeof mount>) {
  expect(wrapper.find('img').exists()).toBe(false)
  expect(wrapper.find('script').exists()).toBe(false)
  expect(wrapper.find('iframe').exists()).toBe(false)
  expect(wrapper.text()).toContain(PAYLOAD)
}

beforeEach(() => {
  setActivePinia(createPinia())
  vi.clearAllMocks()
  getDetail.mockResolvedValue(detailFixture())
  ask.mockResolvedValue({
    answer: PAYLOAD,
    citations: [
      {
        id: 'citation-1',
        title: PAYLOAD,
        type: 'work_item',
        url: 'https://evidence.example/item-1',
      },
    ],
    confidence: 0.9,
    engine: 'test',
    elapsed_ms: 5,
  } satisfies AiAskResponse)
  delete (window as unknown as Record<string, unknown>).__spmXss
})

describe('XSS regression', () => {
  it('renders work item descriptions as text', async () => {
    const wrapper = mountDrawer()
    await flushPromises()

    expectInert(wrapper)
    expect((window as unknown as Record<string, unknown>).__spmXss).toBeUndefined()
    wrapper.unmount()
  })

  it('renders comment bodies as text', async () => {
    const wrapper = mountDrawer()
    await flushPromises()

    await wrapper.get('[data-tab="comments"]').trigger('click')
    await flushPromises()

    expectInert(wrapper)
    expect((window as unknown as Record<string, unknown>).__spmXss).toBeUndefined()
    wrapper.unmount()
  })

  it('renders attachment filenames as text', async () => {
    const wrapper = mountDrawer()
    await flushPromises()

    await wrapper.get('[data-tab="attachments"]').trigger('click')
    await flushPromises()

    expectInert(wrapper)
    expect((window as unknown as Record<string, unknown>).__spmXss).toBeUndefined()
    wrapper.unmount()
  })

  it('renders AI answers and citation titles as text', async () => {
    const pinia = createPinia()
    setActivePinia(pinia)
    useWorkspaceStore().projectId = 'project-1'
    const wrapper = mount(AiCopilot, { global: { plugins: [pinia] } })

    await wrapper.get('form').trigger('submit')
    await flushPromises()

    expect(wrapper.find('img').exists()).toBe(false)
    expect(wrapper.find('script').exists()).toBe(false)
    expect(wrapper.text()).toContain(PAYLOAD)
    expect((window as unknown as Record<string, unknown>).__spmXss).toBeUndefined()

    const citation = wrapper.get('a[href="https://evidence.example/item-1"]')
    expect(citation.attributes('rel')).toContain('noopener')
    expect(citation.attributes('rel')).toContain('noreferrer')
    wrapper.unmount()
  })

  it('only renders registered icon markup', () => {
    const malicious = mount(AppIcon, { props: { name: PAYLOAD } })
    expect(malicious.find('img').exists()).toBe(false)
    expect(malicious.get('svg').element.innerHTML).toBe('')
    malicious.unmount()

    const registered = mount(AppIcon, { props: { name: 'search' } })
    expect(registered.get('svg').element.innerHTML).not.toBe('')
    registered.unmount()
  })

  it('keeps raw HTML sinks confined to the static icon registry', () => {
    const sources = import.meta.glob('../**/*.vue', {
      query: '?raw',
      import: 'default',
      eager: true,
    }) as Record<string, string>

    const unsafe = Object.entries(sources)
      .filter(([, source]) => /v-html|innerHTML|outerHTML|insertAdjacentHTML|document\.write/.test(source))
      .map(([path]) => path.replace(/^\.\.\//, ''))
      .sort()

    expect(unsafe).toEqual(['components/AppIcon.vue'])
  })
})
