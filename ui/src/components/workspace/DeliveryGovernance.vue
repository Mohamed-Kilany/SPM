<script setup lang="ts">
import { computed, reactive, ref } from 'vue'
import BaseModal from '../BaseModal.vue'
import StatusPill from './StatusPill.vue'
import { useWorkspaceStore } from '../../stores/workspaceStore'
import { useAuthStore } from '../../stores/authStore'
import { useToastStore } from '../../stores/toastStore'
import { api } from '../../api/client'
import { formatDateTime } from '../../lib/format'
import type { Deployment, Environment, Promotion } from '../../types/workspace'

const store = useWorkspaceStore()
const auth = useAuthStore()
const toast = useToastStore()

const roles = ['owner', 'maintainer', 'developer', 'admin']
const environments = computed(() =>
  [...(store.workspace?.environments ?? [])].sort((a, b) => a.position - b.position),
)
const windows = computed(() => store.workspace?.freeze_windows ?? [])
const promotions = computed(() => store.workspace?.promotions ?? [])
const rollbacks = computed(() => store.workspace?.deployment_rollbacks ?? [])
const canDeploy = computed(() => auth.can(store.projectId, 'delivery.deploy'))
const canRollback = computed(() => auth.can(store.projectId, 'delivery.rollback'))
const canModerate = computed(
  () =>
    auth.isAdmin ||
    auth.projectRole(store.projectId) === 'owner' ||
    auth.projectRole(store.projectId) === 'maintainer',
)

const busy = ref('')
const working = computed(() => busy.value !== '')
const formError = ref('')
const failure = (error: unknown, fallback: string) => (error instanceof Error ? error.message : fallback)
const envName = (id: string | null | undefined) =>
  (id && environments.value.find((environment) => environment.id === id)?.name) || (id ? 'Environment' : 'All environments')
const rev = (value: string | null | undefined) => (value ? String(value).slice(0, 12) : '')

function approvalSummary(environment: Environment): string {
  if (!environment.required_approvals) return 'No approvals required'
  return `${environment.required_approvals} approval(s) from ${environment.approver_roles.join(', ')}${
    environment.allow_self_approval ? '; self-approval allowed' : '; self-approval blocked'
  }`
}

async function run<T>(task: () => Promise<T>, fallback: string): Promise<T | undefined> {
  busy.value = 'form'
  formError.value = ''
  try {
    return await task()
  } catch (error) {
    formError.value = failure(error, fallback)
    return undefined
  } finally {
    busy.value = ''
  }
}

const modal = ref('')
const modalOpen = computed({
  get: () => modal.value !== '',
  set: (open: boolean) => {
    if (!open) modal.value = ''
  },
})
const modalMeta: Record<string, [string, string]> = {
  policy: ['Environment approval policy', 'Save policy'],
  freeze: ['Create freeze window', 'Create freeze window'],
  promotion: ['Request promotion', 'Request promotion'],
  exception: ['Grant freeze exception', 'Grant exception'],
  rollback: ['Request rollback', 'Request rollback'],
}
const modalTitle = computed(() => modalMeta[modal.value]?.[0] ?? '')
const modalAction = computed(() => modalMeta[modal.value]?.[1] ?? 'Save')

// Approval policy
const policyEnvId = ref('')
const policyForm = reactive({ required: 0, roles: [] as string[], allowSelf: false })

function openPolicy(environment: Environment): void {
  if (!canModerate.value) return
  policyEnvId.value = environment.id
  policyForm.required = environment.required_approvals ?? (environment.requires_approval ? 1 : 0)
  policyForm.roles = [...(environment.approver_roles?.length ? environment.approver_roles : ['owner', 'maintainer'])]
  policyForm.allowSelf = environment.allow_self_approval
  formError.value = ''
  modal.value = 'policy'
}

async function savePolicy(): Promise<void> {
  if (!canModerate.value || !policyEnvId.value) return
  if (policyForm.required > 0 && !policyForm.roles.length) {
    formError.value = 'Select at least one approver role.'
    return
  }
  const saved = await run(async () => {
    await api.updateEnvironmentApprovalPolicy(store.projectId, policyEnvId.value, {
      requires_approval: policyForm.required > 0,
      required_approvals: Number(policyForm.required) || 0,
      approver_roles: policyForm.roles,
      allow_self_approval: policyForm.allowSelf,
    })
    modal.value = ''
    await store.refresh()
    return true
  }, 'Failed to update approval policy')
  if (saved) toast.success('Approval policy updated.', 'Delivery governance')
}

// Freeze windows
const freezeForm = reactive({ name: '', reason: '' })

function openFreeze(): void {
  if (!canModerate.value) return
  freezeForm.name = ''
  freezeForm.reason = ''
  formError.value = ''
  modal.value = 'freeze'
}

async function saveFreeze(): Promise<void> {
  if (!canModerate.value) return
  if (!freezeForm.name.trim() || !freezeForm.reason.trim()) {
    formError.value = 'A freeze window name and reason are required.'
    return
  }
  const saved = await run(async () => {
    const now = Date.now()
    await api.createFreezeWindow(store.projectId, {
      name: freezeForm.name.trim(),
      reason: freezeForm.reason.trim(),
      starts_at: new Date(now - 60_000).toISOString(),
      ends_at: new Date(now + 24 * 60 * 60_000).toISOString(),
    })
    modal.value = ''
    await store.refresh()
    return true
  }, 'Failed to create freeze window')
  if (saved) toast.success('Freeze window created. Promotions in scope now need an audited exception.', 'Delivery governance')
}

async function removeFreeze(windowId: string): Promise<void> {
  if (!canModerate.value || !window.confirm('Remove this freeze window?')) return
  try {
    await api.deleteFreezeWindow(store.projectId, windowId)
    await store.refresh()
    toast.success('Freeze window removed.', 'Delivery governance')
  } catch (error) {
    toast.error(failure(error, 'Failed to remove freeze window'), 'Delivery governance')
  }
}

// Promotions
const promotionForm = reactive({
  target_environment_id: '',
  source_environment_id: '',
  build_id: '',
  release_id: '',
  reason: '',
})

function openPromotion(): void {
  if (!canDeploy.value) return
  Object.assign(promotionForm, {
    target_environment_id:
      environments.value.find((environment) => environment.type === 'production')?.id ??
      environments.value[0]?.id ??
      '',
    source_environment_id: '',
    build_id: '',
    release_id: '',
    reason: '',
  })
  formError.value = ''
  modal.value = 'promotion'
}

async function savePromotion(): Promise<void> {
  if (!canDeploy.value) return
  if (!promotionForm.target_environment_id) {
    formError.value = 'Select a target environment.'
    return
  }
  if (!promotionForm.source_environment_id && !promotionForm.build_id) {
    formError.value = 'Select a source environment or a candidate build.'
    return
  }
  const saved = await run(async () => {
    await api.createPromotion(store.projectId, {
      target_environment_id: promotionForm.target_environment_id,
      source_environment_id: promotionForm.source_environment_id || null,
      build_id: promotionForm.build_id || null,
      release_id: promotionForm.release_id || null,
      reason: promotionForm.reason.trim(),
    })
    modal.value = ''
    await store.refresh()
    return true
  }, 'Failed to request promotion')
  if (saved) toast.success('Promotion requested with version diff and policy checks.', 'Delivery governance')
}

async function decidePromotion(promotion: Promotion, decision: string): Promise<void> {
  if (!canDeploy.value) return
  busy.value = promotion.id
  try {
    const updated = (await api.approvePromotion(store.projectId, promotion.id, { decision })) as Promotion
    await store.refresh()
    toast.success(`Promotion decision recorded: ${updated.status.replace('_', ' ')}.`, 'Delivery governance')
  } catch (error) {
    toast.error(failure(error, 'Failed to record approval'), 'Delivery governance')
  } finally {
    busy.value = ''
  }
}

const exceptionTargetId = ref('')
const exceptionReason = ref('')

function openException(promotion: Promotion): void {
  if (!canModerate.value) return
  exceptionTargetId.value = promotion.id
  exceptionReason.value = ''
  formError.value = ''
  modal.value = 'exception'
}

async function submitException(): Promise<void> {
  if (!canModerate.value || !exceptionTargetId.value || !exceptionReason.value.trim()) {
    formError.value = 'A freeze exception reason is required.'
    return
  }
  const saved = await run(async () => {
    await api.createPromotionFreezeException(store.projectId, exceptionTargetId.value, {
      reason: exceptionReason.value.trim(),
    })
    modal.value = ''
    await store.refresh()
    return true
  }, 'Failed to record freeze exception')
  if (saved) toast.success('Audited freeze exception recorded.', 'Delivery governance')
}

async function executePromotion(promotion: Promotion): Promise<void> {
  if (!canDeploy.value) return
  busy.value = promotion.id
  try {
    const result = (await api.executePromotion(store.projectId, promotion.id)) as { promotion?: Promotion }
    await store.refresh()
    toast.success(
      `Promotion ${result?.promotion?.status ?? 'started'}; waiting for Argo CD to settle the outcome.`,
      'Delivery governance',
    )
  } catch (error) {
    await store.refresh()
    toast.error(failure(error, 'Failed to execute promotion'), 'Delivery governance')
  } finally {
    busy.value = ''
  }
}

// Rollbacks
const rollbackDeploymentId = ref('')
const rollbackReason = ref('')
const rollbackDeployment = computed(
  () => store.deployments.find((deployment) => deployment.id === rollbackDeploymentId.value) ?? null,
)

function openRollback(deployment: Deployment): void {
  if (!canRollback.value) return
  rollbackDeploymentId.value = deployment.id
  rollbackReason.value = ''
  formError.value = ''
  modal.value = 'rollback'
}

async function submitRollback(): Promise<void> {
  if (!canRollback.value || !rollbackDeploymentId.value) return
  if (!rollbackReason.value.trim()) {
    formError.value = 'Explain why this environment is being rolled back.'
    return
  }
  const result = await run(async () => {
    const response = (await api.rollbackDeployment(store.projectId, rollbackDeploymentId.value, {
      reason: rollbackReason.value.trim(),
    })) as { impact?: { summary?: string } }
    modal.value = ''
    await store.refresh()
    return response
  }, 'Failed to request rollback')
  if (result) toast.success(result.impact?.summary || 'Rollback requested; waiting for Argo CD.', 'Delivery governance')
}

function submitModal(): void {
  if (modal.value === 'policy') void savePolicy()
  else if (modal.value === 'freeze') void saveFreeze()
  else if (modal.value === 'promotion') void savePromotion()
  else if (modal.value === 'exception') void submitException()
  else if (modal.value === 'rollback') void submitRollback()
}

defineExpose({ openRollback })
</script>

<template>
  <section class="card overflow-hidden" data-testid="delivery-governance">
    <div class="flex flex-wrap items-center justify-between gap-2 border-b border-slate-100 px-5 py-4">
      <div>
        <h3 class="text-sm font-semibold text-slate-900">Change governance</h3>
        <p class="mt-0.5 text-[11px] text-slate-500">
          Promotions, approvals, freeze windows and rollbacks are audited control records; Argo CD remains the deployment writer.
        </p>
      </div>
      <div class="flex flex-wrap gap-1">
        <button v-if="canModerate" type="button" class="btn-ghost text-xs" data-testid="open-freeze-window" @click="openFreeze">
          Freeze window
        </button>
        <button v-if="canDeploy" type="button" class="btn-ghost text-xs" data-testid="open-promotion" @click="openPromotion">
          Promotion
        </button>
      </div>
    </div>

    <div class="grid gap-4 p-4 lg:grid-cols-2">
      <div class="pr-stack">
        <div>
          <h4 class="pr-section">Environment approval policies</h4>
          <ul v-if="environments.length" class="mt-2 space-y-1.5">
            <li
              v-for="environment in environments"
              :key="environment.id"
              data-testid="approval-policy-row"
              class="flex items-center justify-between gap-2 pr-card text-[11px]"
            >
              <span class="min-w-0">
                <span class="font-semibold capitalize text-slate-800">{{ environment.name }}</span>
                <span class="text-slate-600"> - {{ approvalSummary(environment) }}</span>
              </span>
              <button
                v-if="canModerate"
                type="button"
                class="flex-none font-semibold text-indigo-600 hover:text-indigo-700"
                @click="openPolicy(environment)"
              >
                Policy
              </button>
            </li>
          </ul>
          <p v-else class="pr-hint">No environments configured.</p>
        </div>

        <div>
          <h4 class="pr-section">Freeze windows</h4>
          <ul v-if="windows.length" class="mt-2 space-y-1.5">
            <li
              v-for="window in windows"
              :key="window.id"
              data-testid="freeze-window-row"
              class="pr-card text-[11px]"
            >
              <div class="flex items-center justify-between gap-2">
                <span class="font-semibold text-slate-800">{{ window.name }}</span>
                <button
                  v-if="canModerate"
                  type="button"
                  class="font-semibold text-red-600 hover:text-red-700"
                  @click="removeFreeze(window.id)"
                >
                  Remove
                </button>
              </div>
              <p class="text-slate-600">
                {{ envName(window.environment_id) }} - {{ formatDateTime(window.starts_at) }} to {{ formatDateTime(window.ends_at) }}
              </p>
              <p class="text-slate-500">{{ window.reason }}</p>
            </li>
          </ul>
          <p v-else class="pr-hint">No freeze windows.</p>
        </div>

        <div v-if="rollbacks.length">
          <h4 class="pr-section">Rollback records</h4>
          <ul class="mt-2 space-y-1.5">
            <li
              v-for="rollback in rollbacks"
              :key="rollback.id"
              data-testid="rollback-row"
              class="pr-card text-[11px]"
            >
              <div class="pr-row">
                <span class="font-semibold text-slate-800">{{ envName(rollback.environment_id) }}</span>
                <StatusPill :status="rollback.status" />
                <span class="text-slate-600">{{ rollback.impact.version_change }}</span>
              </div>
              <p class="mt-1 text-slate-600">{{ rollback.impact.summary }}</p>
              <p v-if="rollback.outcome" class="mt-1 text-slate-700">{{ rollback.outcome }}</p>
            </li>
          </ul>
        </div>
      </div>

      <div>
        <h4 class="pr-section">Promotions</h4>
        <div v-if="promotions.length" class="mt-2 space-y-2">
          <article
            v-for="promotion in promotions"
            :key="promotion.id"
            data-testid="promotion-row"
            class="pr-card text-[11px]"
          >
            <div class="pr-row">
              <span class="font-semibold capitalize text-slate-900">{{ envName(promotion.target_environment_id) }}</span>
              <StatusPill :status="promotion.status" />
              <span class="text-slate-500">{{ promotion.requested_by_name }} ({{ promotion.requested_by_role || 'unknown' }})</span>
              <span class="ml-auto text-slate-500">{{ formatDateTime(promotion.created_at) }}</span>
            </div>
            <p class="mt-1 font-medium text-slate-700">
              {{ promotion.version_diff.summary || `${promotion.current_version || 'none'} -> ${promotion.candidate_version || 'candidate'}` }}
            </p>
            <p v-if="promotion.reason" class="mt-0.5 text-slate-500">{{ promotion.reason }}</p>
            <ul class="mt-2 grid gap-1 sm:grid-cols-2">
              <li
                v-for="check in promotion.policy_checks"
                :key="check.key"
                data-testid="policy-check"
                class="flex gap-1.5"
                :class="check.passed ? 'text-emerald-700' : 'text-red-700'"
              >
                <span class="font-semibold">{{ check.passed ? '[OK]' : '[FAIL]' }}</span>
                <span><span class="font-semibold">{{ check.label }}:</span> {{ check.detail }}</span>
              </li>
            </ul>
            <div v-if="promotion.approvals.length" class="mt-2 space-y-0.5">
              <p
                v-for="approval in promotion.approvals"
                :key="approval.id"
                data-testid="promotion-approval"
                class="text-slate-600"
              >
                <span class="font-semibold text-slate-800">{{ approval.approver_name }}</span>
                ({{ approval.approver_role }}) {{ approval.decision }}<span v-if="approval.comment"> - {{ approval.comment }}</span>
              </p>
            </div>
            <p v-if="promotion.outcome" data-testid="promotion-outcome" class="mt-1 text-slate-700">{{ promotion.outcome }}</p>
            <div class="mt-2 flex flex-wrap gap-2">
              <button
                v-if="promotion.status === 'blocked' && canModerate"
                type="button"
                class="rounded-lg border border-amber-300 bg-amber-50 px-2 py-1 font-semibold text-amber-800 hover:bg-amber-100"
                @click="openException(promotion)"
              >
                Grant exception
              </button>
              <template v-if="promotion.status === 'pending_approval' && canDeploy">
                <button
                  type="button"
                  class="rounded-lg border border-indigo-200 bg-indigo-50 px-2 py-1 font-semibold text-indigo-700 hover:bg-indigo-100"
                  :disabled="busy === promotion.id"
                  @click="decidePromotion(promotion, 'approved')"
                >
                  Approve
                </button>
                <button
                  type="button"
                  class="rounded-lg border border-red-200 bg-red-50 px-2 py-1 font-semibold text-red-700 hover:bg-red-100"
                  :disabled="busy === promotion.id"
                  @click="decidePromotion(promotion, 'rejected')"
                >
                  Reject
                </button>
              </template>
              <button
                v-if="promotion.status === 'approved' && canDeploy"
                type="button"
                class="rounded-lg border border-emerald-200 bg-emerald-50 px-2 py-1 font-semibold text-emerald-700 hover:bg-emerald-100 disabled:opacity-60"
                :disabled="busy === promotion.id"
                @click="executePromotion(promotion)"
              >
                Execute promotion
              </button>
            </div>
          </article>
        </div>
        <p v-else class="pr-hint">No promotions yet.</p>
      </div>
    </div>

    <BaseModal v-model="modalOpen" :title="modalTitle" :persistent="working">
      <div v-if="modal === 'policy'" class="pr-stack">
        <div>
          <label class="field-label" for="policy-required">Required approvals</label>
          <input id="policy-required" v-model.number="policyForm.required" type="number" min="0" max="20" class="field-input" data-autofocus />
        </div>
        <fieldset>
          <legend class="field-label">Approver roles</legend>
          <div class="flex flex-wrap gap-3">
            <label v-for="role in roles" :key="role" class="flex items-center gap-1.5 text-xs capitalize text-slate-700">
              <input v-model="policyForm.roles" type="checkbox" :value="role" class="h-4 w-4 rounded border-slate-300 text-indigo-600" />
              {{ role }}
            </label>
          </div>
        </fieldset>
        <label class="flex items-center gap-2 text-xs text-slate-600">
          <input v-model="policyForm.allowSelf" type="checkbox" class="h-4 w-4 rounded border-slate-300 text-indigo-600" />
          Allow the requester to approve their own promotion
        </label>
        <p v-if="formError" class="pr-error">{{ formError }}</p>
      </div>

      <div v-else-if="modal === 'freeze'" class="pr-stack">
        <div>
          <label class="field-label" for="freeze-name">Name</label>
          <input id="freeze-name" v-model="freezeForm.name" class="field-input" data-autofocus />
        </div>
        <p class="text-xs text-slate-600">Applies to all environments for the next 24 hours unless removed earlier.</p>
        <div>
          <label class="field-label" for="freeze-window-reason">Reason</label>
          <textarea id="freeze-window-reason" v-model="freezeForm.reason" rows="2" class="field-input" />
        </div>
        <p v-if="formError" class="pr-error">{{ formError }}</p>
      </div>

      <div v-else-if="modal === 'promotion'" class="pr-stack">
        <div>
          <label class="field-label" for="promotion-target">Target environment</label>
          <select id="promotion-target" v-model="promotionForm.target_environment_id" class="field-input" data-autofocus>
            <option v-for="environment in environments" :key="environment.id" :value="environment.id">{{ environment.name }}</option>
          </select>
        </div>
        <div>
          <label class="field-label" for="promotion-source">Source environment (optional)</label>
          <select id="promotion-source" v-model="promotionForm.source_environment_id" class="field-input">
            <option value="">None</option>
            <option
              v-for="environment in environments"
              :key="environment.id"
              :value="environment.id"
              :disabled="environment.id === promotionForm.target_environment_id"
            >{{ environment.name }}</option>
          </select>
        </div>
        <div>
          <label class="field-label" for="promotion-build">Candidate build (optional if a source environment is set)</label>
          <select id="promotion-build" v-model="promotionForm.build_id" class="field-input">
            <option value="">From source deployment</option>
            <option v-for="build in store.builds" :key="build.id" :value="build.id">
              {{ build.commit_sha.slice(0, 12) }} - {{ build.branch || 'build' }} - {{ build.status }}
            </option>
          </select>
        </div>
        <div>
          <label class="field-label" for="promotion-release">Release (required for production)</label>
          <select id="promotion-release" v-model="promotionForm.release_id" class="field-input">
            <option value="">No release</option>
            <option v-for="release in store.releases" :key="release.id" :value="release.id">{{ release.name }} ({{ release.version }})</option>
          </select>
        </div>
        <div>
          <label class="field-label" for="promotion-reason">Reason</label>
          <textarea id="promotion-reason" v-model="promotionForm.reason" rows="2" class="field-input" />
        </div>
        <p v-if="formError" class="pr-error">{{ formError }}</p>
      </div>

      <div v-else-if="modal === 'exception'" class="pr-stack">
        <p class="text-xs text-slate-600">
          An audited exception covers the active freeze windows on this promotion. Newly active freeze windows still block execution.
        </p>
        <div>
          <label class="field-label" for="promotion-exception-reason">Reason</label>
          <textarea id="promotion-exception-reason" v-model="exceptionReason" rows="2" class="field-input" data-autofocus />
        </div>
        <p v-if="formError" class="pr-error">{{ formError }}</p>
      </div>

      <div v-else-if="modal === 'rollback'" class="pr-stack">
        <p v-if="rollbackDeployment" class="rounded-lg bg-slate-50 px-3 py-2 text-xs text-slate-700">
          Current {{ rev(rollbackDeployment.argo_revision) || rollbackDeployment.version }} ({{ rollbackDeployment.sync_status }}/{{ rollbackDeployment.health_status }}).
          SPM asks Argo CD to observe the latest earlier deployment revision and records the impact, environment state and outcome.
        </p>
        <div>
          <label class="field-label" for="rollback-reason">Reason</label>
          <textarea id="rollback-reason" v-model="rollbackReason" rows="2" class="field-input" data-autofocus />
        </div>
        <p v-if="formError" class="pr-error">{{ formError }}</p>
      </div>

      <template #footer>
        <button type="button" class="btn-secondary" :disabled="working" @click="modal = ''">Cancel</button>
        <button type="button" class="btn-primary" :disabled="working" @click="submitModal">{{ modalAction }}</button>
      </template>
    </BaseModal>
  </section>
</template>
