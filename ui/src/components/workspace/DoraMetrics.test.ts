import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import DoraMetrics from './DoraMetrics.vue'
import { api } from '../../api/client'
import { useWorkspaceStore } from '../../stores/workspaceStore'
import type { DoraMetrics as DoraMetricsData, Workspace } from '../../types/workspace'

vi.mock('../../api/client', () => ({
  api: {
    getDoraMetrics: vi.fn(),
  },
}))

const getDoraMetrics = vi.mocked(api.getDoraMetrics)

function fixtureMetrics(days = 30): DoraMetricsData {
  return {
    generated_at: '2026-12-31T00:00:00Z',
    window: {
      from: '2026-12-01T00:00:00Z',
      to: '2026-12-31T00:00:00Z',
      days,
      timezone: 'UTC',
    },
    deployment_frequency: {
      successful_deployments: 6,
      per_day: 0.2,
      per_week: 1.4,
    },
    lead_time: {
      samples: 4,
      excluded: 1,
      median_seconds: 7200,
      median_hours: 2,
    },
    change_failure_rate: {
      total_deployments: 8,
      failed_deployments: 2,
      rate: 0.25,
      unresolved_failures: 1,
    },
    mttr: {
      incidents: 2,
      resolved_incidents: 1,
      unresolved_incidents: 1,
      median_seconds: 5400,
      median_hours: 1.5,
    },
    deployments: [
      {
        id: 'deploy-1',
        environment_id: 'env-prod',
        environment_name: 'Production',
        build_id: 'build-1',
        commit_sha: 'abcdef1234567890',
        status: 'healthy',
        completed_at: '2026-12-30T12:00:00Z',
        failed: false,
        rollback: false,
        change_start: '2026-12-30T10:00:00Z',
        lead_time_seconds: 7200,
      },
      {
        id: 'deploy-2',
        environment_id: 'env-prod',
        environment_name: 'Production',
        build_id: 'build-2',
        commit_sha: '',
        status: 'rolled_back',
        completed_at: '2026-12-30T18:00:00Z',
        failed: true,
        rollback: true,
        change_start: null,
        lead_time_seconds: null,
      },
    ],
  }
}

function mountDashboard(): ReturnType<typeof mount> {
  const pinia = createPinia()
  setActivePinia(pinia)
  const store = useWorkspaceStore()
  store.projectId = 'project-1'
  store.workspace = { revision: 4 } as unknown as Workspace
  return mount(DoraMetrics, { global: { plugins: [pinia] } })
}

describe('DoraMetrics', () => {
  beforeEach(() => {
    getDoraMetrics.mockReset()
    getDoraMetrics.mockResolvedValue(fixtureMetrics())
  })

  afterEach(() => {
    vi.restoreAllMocks()
  })

  it('loads and renders the four DORA metrics with evidence', async () => {
    const wrapper = mountDashboard()
    await flushPromises()

    expect(getDoraMetrics).toHaveBeenCalledWith('project-1', 30)
    expect(wrapper.get('[data-testid="dora-frequency"]').text()).toContain('1.40 / week')
    expect(wrapper.get('[data-testid="dora-frequency"]').text()).toContain('6 successful')
    expect(wrapper.get('[data-testid="dora-lead-time"]').text()).toContain('2.0 h')
    expect(wrapper.get('[data-testid="dora-cfr"]').text()).toContain('25.0%')
    expect(wrapper.get('[data-testid="dora-mttr"]').text()).toContain('1.5 h')
    expect(wrapper.get('[data-testid="dora-window"]').text()).toContain('UTC')
    const rows = wrapper.findAll('[data-testid="dora-evidence"] tbody tr')
    expect(rows).toHaveLength(2)
    expect(rows[0]?.text()).toContain('rolled_back')
    expect(rows[0]?.text()).toContain('rollback')
    expect(rows[1]?.text()).toContain('abcdef1234')
  })

  it('reloads when the window selector changes', async () => {
    const wrapper = mountDashboard()
    await flushPromises()

    getDoraMetrics.mockResolvedValue(fixtureMetrics(7))
    const sevenDays = wrapper.findAll('button').find((button) => button.text() === '7 days')
    expect(sevenDays?.attributes('aria-pressed')).toBe('false')
    await sevenDays!.trigger('click')
    await flushPromises()

    expect(getDoraMetrics).toHaveBeenLastCalledWith('project-1', 7)
    expect(wrapper.get('[data-testid="dora-window"]').text()).toContain('7 days')
    expect(sevenDays?.attributes('aria-pressed')).toBe('true')
  })

  it('shows an alert and retries after a failed request', async () => {
    getDoraMetrics.mockRejectedValueOnce(new Error('DORA unavailable'))
    const wrapper = mountDashboard()
    await flushPromises()

    expect(wrapper.get('[role="alert"]').text()).toContain('DORA unavailable')

    getDoraMetrics.mockResolvedValue(fixtureMetrics())
    await wrapper.get('[role="alert"] button').trigger('click')
    await flushPromises()

    expect(wrapper.find('[role="alert"]').exists()).toBe(false)
    expect(wrapper.get('[data-testid="dora-cfr"]').text()).toContain('25.0%')
  })

  it('renders an empty state when the window has no deployments', async () => {
    getDoraMetrics.mockResolvedValue({
      ...fixtureMetrics(),
      deployment_frequency: { successful_deployments: 0, per_day: 0, per_week: 0 },
      lead_time: { samples: 0, excluded: 0, median_seconds: null, median_hours: null },
      change_failure_rate: {
        total_deployments: 0,
        failed_deployments: 0,
        rate: null,
        unresolved_failures: 0,
      },
      mttr: {
        incidents: 0,
        resolved_incidents: 0,
        unresolved_incidents: 0,
        median_seconds: null,
        median_hours: null,
      },
      deployments: [],
    })
    const wrapper = mountDashboard()
    await flushPromises()

    expect(wrapper.get('[data-testid="dora-cfr"]').text()).toContain('No deployments')
    expect(wrapper.get('[data-testid="dora-lead-time"]').text()).toContain('No resolved data')
    expect(wrapper.get('[data-testid="dora-evidence"]').text()).toContain(
      'No terminal production deployments completed in this window',
    )
  })
})
