import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import DeliveryGovernance from './DeliveryGovernance.vue'
import { api } from '../../api/client'
import { useAuthStore } from '../../stores/authStore'
import { useToastStore } from '../../stores/toastStore'
import { useWorkspaceStore } from '../../stores/workspaceStore'
import type { Deployment, Promotion, Workspace } from '../../types/workspace'

vi.mock('../../api/client', () => ({
  api: {
    updateEnvironmentApprovalPolicy: vi.fn(),
    createFreezeWindow: vi.fn(),
    deleteFreezeWindow: vi.fn(),
    createPromotion: vi.fn(),
    approvePromotion: vi.fn(),
    createPromotionFreezeException: vi.fn(),
    executePromotion: vi.fn(),
    rollbackDeployment: vi.fn(),
  },
}))

const updatePolicy = vi.mocked(api.updateEnvironmentApprovalPolicy)
const createFreeze = vi.mocked(api.createFreezeWindow)
const deleteFreeze = vi.mocked(api.deleteFreezeWindow)
const createPromotion = vi.mocked(api.createPromotion)
const approvePromotion = vi.mocked(api.approvePromotion)
const createException = vi.mocked(api.createPromotionFreezeException)
const executePromotion = vi.mocked(api.executePromotion)
const rollbackDeployment = vi.mocked(api.rollbackDeployment)

function makePromotion(overrides: Partial<Promotion> = {}): Promotion {
  return {
    id: 'promo-1',
    project_id: 'project-1',
    target_environment_id: 'env-prod',
    source_environment_id: 'env-staging',
    source_deployment_id: null,
    current_deployment_id: null,
    release_id: 'release-1',
    build_id: 'build-1',
    requested_by: 'user-requester',
    requested_by_name: 'Rita Requester',
    requested_by_role: 'maintainer',
    reason: 'Release train',
    candidate_version: 'bbbbbbbbbbbb',
    candidate_revision: 'bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb',
    current_version: 'aaaaaaaaaaaa',
    current_revision: 'aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa',
    version_diff: {
      from_version: 'aaaaaaaaaaaa',
      to_version: 'bbbbbbbbbbbb',
      from_revision: 'aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa',
      to_revision: 'bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb',
      changed: true,
      release_changed: false,
      images_added: [],
      images_removed: [],
      summary: 'aaaaaaaaaaaa -> bbbbbbbbbbbb',
    },
    policy_checks: [
      { key: 'build_ready', label: 'Candidate build', passed: true, blocking: true, detail: 'Build #7 is success' },
      { key: 'freeze_window', label: 'Freeze windows', passed: false, blocking: true, detail: 'Blocked by freeze window: Holiday freeze' },
      { key: 'approval_quorum', label: 'Approval quorum', passed: false, blocking: true, detail: '0 of 2 required approvals from owner, maintainer' },
    ],
    status: 'blocked',
    required_approvals: 2,
    approver_roles: ['owner', 'maintainer'],
    allow_self_approval: false,
    freeze_blocked: true,
    freeze_window_ids: ['window-1'],
    outcome: 'Blocked by active freeze window; grant an audited exception to continue',
    observed_deployment_id: null,
    executed_by: null,
    executed_at: null,
    completed_at: null,
    created_at: '2026-12-26T10:00:00Z',
    updated_at: '2026-12-26T10:00:00Z',
    approvals: [],
    freeze_exception: null,
    ...overrides,
  }
}

const deployment: Deployment = {
  id: 'deploy-2',
  project_id: 'project-1',
  environment_id: 'env-prod',
  build_id: 'build-2',
  release_id: 'release-1',
  status: 'healthy',
  health_status: 'healthy',
  sync_status: 'synced',
  version: 'bbbbbbbbbbbb',
  argo_app: 'atlas',
  argo_revision: 'bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb',
  target_revision: 'bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb',
  source_repo_url: '',
  source_path: 'deploy',
  images: [],
  metadata: {},
  deployed_by: null,
  previous_deployment_id: 'deploy-1',
  rollback_of_id: null,
  last_observed_at: '2026-12-26T11:00:00Z',
  observed_via: 'argocd-api',
  started_at: null,
  completed_at: null,
  created_at: '2026-12-26T11:00:00Z',
  updated_at: '2026-12-26T11:00:00Z',
  syncs: [],
}

function fixtureWorkspace(): Workspace {
  return {
    project: { id: 'project-1', name: 'Atlas', key_prefix: 'ATL' },
    environments: [
      {
        id: 'env-staging',
        project_id: 'project-1',
        name: 'Staging',
        type: 'staging',
        url: '',
        health_check_url: '',
        deploy_strategy: 'rolling',
        requires_approval: false,
        required_approvals: 0,
        approver_roles: ['owner', 'maintainer'],
        allow_self_approval: false,
        position: 2,
        created_at: '',
        updated_at: '',
      },
      {
        id: 'env-prod',
        project_id: 'project-1',
        name: 'Production',
        type: 'production',
        url: '',
        health_check_url: '',
        deploy_strategy: 'rolling',
        requires_approval: true,
        required_approvals: 2,
        approver_roles: ['owner', 'maintainer'],
        allow_self_approval: false,
        position: 3,
        created_at: '',
        updated_at: '',
      },
    ],
    freeze_windows: [
      {
        id: 'window-1',
        project_id: 'project-1',
        environment_id: null,
        name: 'Holiday freeze',
        reason: 'Change freeze',
        starts_at: '2026-12-26T00:00:00Z',
        ends_at: '2026-12-27T00:00:00Z',
        created_by: null,
        created_at: '',
        updated_at: '',
      },
    ],
    promotions: [
      makePromotion(),
      makePromotion({ id: 'promo-2', status: 'pending_approval', freeze_blocked: false, freeze_exception: null }),
      makePromotion({ id: 'promo-3', status: 'approved', freeze_blocked: false }),
    ],
    deployment_rollbacks: [
      {
        id: 'rollback-1',
        project_id: 'project-1',
        environment_id: 'env-prod',
        deployment_id: 'deploy-2',
        target_deployment_id: 'deploy-1',
        requested_by: 'user-owner',
        requested_by_name: 'Owen Owner',
        reason: 'Bad deployment health',
        impact: {
          environment_id: 'env-prod',
          environment_name: 'Production',
          environment_type: 'production',
          current_deployment_id: 'deploy-2',
          current_version: 'bbbbbbbbbbbb',
          current_revision: 'bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb',
          current_status: 'healthy',
          current_health: 'healthy',
          target_deployment_id: 'deploy-1',
          target_version: 'aaaaaaaaaaaa',
          target_revision: 'aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa',
          version_change: 'bbbbbbbbbbbb -> aaaaaaaaaaaa',
          release_changed: false,
          current_release_id: 'release-1',
          target_release_id: 'release-1',
          images_added: [],
          images_removed: [],
          summary: 'Roll back Production from bbbbbbbbbbbb to aaaaaaaaaaaa',
        },
        status: 'completed',
        outcome: 'Rollback completed: Argo CD observed aaaaaaaaaaaa healthy/synced in Production',
        observed_deployment_id: 'deploy-1',
        executed_by: 'user-owner',
        executed_at: '2026-12-26T11:05:00Z',
        completed_at: '2026-12-26T11:06:00Z',
        created_at: '2026-12-26T11:05:00Z',
        updated_at: '2026-12-26T11:06:00Z',
      },
    ],
    builds: [
      {
        id: 'build-1',
        project_id: 'project-1',
        commit_sha: 'bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb',
        branch: 'main',
        number: '7',
        status: 'success',
      },
    ],
    releases: [{ id: 'release-1', name: 'Checkout release', version: '1.2.0', status: 'released' }],
    deployments: [deployment],
  } as unknown as Workspace
}

function mountComponent(role: 'owner' | 'developer' = 'owner') {
  const pinia = createPinia()
  setActivePinia(pinia)
  const store = useWorkspaceStore()
  store.projectId = 'project-1'
  store.workspace = fixtureWorkspace()
  vi.spyOn(store, 'refresh').mockResolvedValue(undefined)
  const auth = useAuthStore()
  auth.setUser({
    id: 'user-owner',
    username: 'owner',
    email: 'owner@example.com',
    display_name: 'Owen Owner',
    avatar_url: '',
    role: 'member',
    project_ids: ['project-1'],
    projects: [
      {
        project_id: 'project-1',
        role,
        capabilities:
          role === 'owner'
            ? ['project.read', 'delivery.deploy', 'delivery.rollback']
            : ['project.read', 'delivery.deploy'],
      },
    ],
  })
  const wrapper = mount(DeliveryGovernance, {
    global: { plugins: [pinia], stubs: { teleport: true } },
  })
  return { wrapper, store }
}

describe('DeliveryGovernance', () => {
  beforeEach(() => {
    vi.clearAllMocks()
    window.localStorage.clear()
    updatePolicy.mockResolvedValue({})
    createFreeze.mockResolvedValue({})
    deleteFreeze.mockResolvedValue({ id: 'window-1' })
    createPromotion.mockResolvedValue({})
    approvePromotion.mockResolvedValue(makePromotion({ status: 'approved' }))
    createException.mockResolvedValue({})
    executePromotion.mockResolvedValue({ promotion: makePromotion({ status: 'executing' }) })
    rollbackDeployment.mockResolvedValue({
      impact: { summary: 'Roll back Production from bbbbbbbbbbbb to aaaaaaaaaaaa' },
    })
  })

  afterEach(() => {
    useToastStore().clear()
    vi.restoreAllMocks()
  })

  it('shows version diff, policy checks, approvals, freeze windows and rollback outcomes', async () => {
    const { wrapper } = mountComponent()
    await flushPromises()
    const text = wrapper.text()
    expect(text).toContain('Production - 2 approval(s) from owner, maintainer; self-approval blocked')
    expect(text).toContain('aaaaaaaaaaaa -> bbbbbbbbbbbb')
    expect(text).toContain('Blocked by freeze window: Holiday freeze')
    expect(text).toContain('0 of 2 required approvals')
    expect(text).toContain('Holiday freeze')
    expect(text).toContain('bbbbbbbbbbbb -> aaaaaaaaaaaa')
    expect(text).toContain('Rollback completed')
    expect(wrapper.findAll('[data-testid="promotion-row"]')).toHaveLength(3)
    expect(wrapper.findAll('[data-testid="policy-check"]').length).toBeGreaterThanOrEqual(3)
  })

  it('updates approval policy, creates and removes freeze windows, and requests promotions', async () => {
    const { wrapper, store } = mountComponent()
    await flushPromises()

    const productionRow = wrapper
      .findAll('[data-testid="approval-policy-row"]')
      .find((row) => row.text().includes('Production'))!
    await productionRow.findAll('button').find((button) => button.text() === 'Policy')!.trigger('click')
    await flushPromises()
    expect(wrapper.find('[role="dialog"]').text()).toContain('Environment approval policy')
    await wrapper.get('#policy-required').setValue('1')
    await wrapper.findAll('input[type="checkbox"]').find((input) => input.element.parentElement?.textContent?.includes('maintainer'))!.setValue(false)
    await wrapper.findAll('button').find((button) => button.text() === 'Save policy')!.trigger('click')
    await flushPromises()
    expect(updatePolicy).toHaveBeenCalledWith('project-1', 'env-prod', {
      requires_approval: true,
      required_approvals: 1,
      approver_roles: ['owner'],
      allow_self_approval: false,
    })
    expect(store.refresh).toHaveBeenCalled()

    await wrapper.get('[data-testid="open-freeze-window"]').trigger('click')
    await flushPromises()
    await wrapper.get('#freeze-name').setValue('Winter freeze')
    await wrapper.get('#freeze-window-reason').setValue('No releases during audit')
    await wrapper.findAll('button').find((button) => button.text() === 'Create freeze window')!.trigger('click')
    await flushPromises()
    expect(createFreeze).toHaveBeenCalledWith(
      'project-1',
      expect.objectContaining({
        name: 'Winter freeze',
        reason: 'No releases during audit',
        starts_at: expect.any(String),
        ends_at: expect.any(String),
      }),
    )

    await wrapper.get('[data-testid="open-promotion"]').trigger('click')
    await flushPromises()
    await wrapper.get('#promotion-target').setValue('env-prod')
    await wrapper.get('#promotion-build').setValue('build-1')
    await wrapper.get('#promotion-release').setValue('release-1')
    await wrapper.get('#promotion-reason').setValue('Promote verified build')
    await wrapper.findAll('button').find((button) => button.text() === 'Request promotion')!.trigger('click')
    await flushPromises()
    expect(createPromotion).toHaveBeenCalledWith('project-1', {
      target_environment_id: 'env-prod',
      source_environment_id: null,
      build_id: 'build-1',
      release_id: 'release-1',
      reason: 'Promote verified build',
    })

    vi.spyOn(window, 'confirm').mockReturnValue(true)
    await wrapper.findAll('button').find((button) => button.text() === 'Remove')!.trigger('click')
    await flushPromises()
    expect(deleteFreeze).toHaveBeenCalledWith('project-1', 'window-1')
  })

  it('records approvals, freeze exceptions and executions through audited API actions', async () => {
    const { wrapper } = mountComponent()
    await flushPromises()

    await wrapper.findAll('button').find((button) => button.text() === 'Approve')!.trigger('click')
    await flushPromises()
    expect(approvePromotion).toHaveBeenCalledWith('project-1', 'promo-2', { decision: 'approved' })

    await wrapper.findAll('button').find((button) => button.text() === 'Grant exception')!.trigger('click')
    await flushPromises()
    await wrapper.get('#promotion-exception-reason').setValue('Critical regression fix')
    await wrapper.findAll('button').find((button) => button.text() === 'Grant exception' && button.attributes('class')?.includes('btn-primary'))!.trigger('click')
    await flushPromises()
    expect(createException).toHaveBeenCalledWith('project-1', 'promo-1', { reason: 'Critical regression fix' })

    await wrapper.findAll('button').find((button) => button.text() === 'Execute promotion')!.trigger('click')
    await flushPromises()
    expect(executePromotion).toHaveBeenCalledWith('project-1', 'promo-3')
  })

  it('requests rollback with impact/outcome and enforces delivery.rollback in the UI', async () => {
    const owner = mountComponent('owner')
    await flushPromises()
    owner.wrapper.vm.openRollback(deployment)
    await flushPromises()
    expect(owner.wrapper.find('[role="dialog"]').text()).toContain('Request rollback')
    await owner.wrapper.get('#rollback-reason').setValue('Unhealthy deployment')
    await owner.wrapper.findAll('button').find((button) => button.text() === 'Request rollback')!.trigger('click')
    await flushPromises()
    expect(rollbackDeployment).toHaveBeenCalledWith('project-1', 'deploy-2', { reason: 'Unhealthy deployment' })
    owner.wrapper.unmount()

    rollbackDeployment.mockClear()
    const developer = mountComponent('developer')
    await flushPromises()
    developer.wrapper.vm.openRollback(deployment)
    await flushPromises()
    expect(developer.wrapper.find('[role="dialog"]').exists()).toBe(false)
    expect(rollbackDeployment).not.toHaveBeenCalled()
  })
})
