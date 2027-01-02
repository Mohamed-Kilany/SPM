<script setup lang="ts">
import { computed, nextTick, onMounted, reactive, ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import BaseModal from '../BaseModal.vue'
import AppIcon from '../AppIcon.vue'
import StatusPill from './StatusPill.vue'
import EmptyState from './EmptyState.vue'
import DeliveryGovernance from './DeliveryGovernance.vue'
import DoraMetrics from './DoraMetrics.vue'
import { useWorkspaceStore } from '../../stores/workspaceStore'
import { useAuthStore } from '../../stores/authStore'
import { useToastStore } from '../../stores/toastStore'
import { api, isRevisionConflict, revisionConflictMessage } from '../../api/client'
import { dateInputValue, statusLabel } from '../../lib/workspace'
import { formatDateTime, shortId, timeAgo } from '../../lib/format'
import {
  effectiveMergePolicyMethods,
  MERGE_METHODS,
  mergeBoxBlockReason,
  mergeBoxMethods,
  mergeMethodLabel,
} from '../../lib/merge'
import type { Build, Deployment, Environment, GitRepository, MergeStrategy, ProjectSettings, PullRequest, PullRequestMergeBox, Release, ReleaseReadiness, ReleaseScopeException } from '../../types/workspace'

const store = useWorkspaceStore()
const auth = useAuthStore()
const toast = useToastStore()
const route = useRoute()
const router = useRouter()

type DriftResource = {
  kind?: string
  namespace?: string
  name?: string
  status?: string
  message?: string
  health?: { status?: string; message?: string }
}

const expandedBuild = ref('')

function applyDeepLink(): void {
  const target = String(route.query.build ?? '')
    || String(route.query.deployment ?? '')
    || String(route.query.pr ?? '')
  if (!target) return
  const prefix = route.query.build ? 'build' : route.query.deployment ? 'deployment' : 'pr'
  if (prefix === 'build') expandedBuild.value = target
  void nextTick(() => {
    const element = document.getElementById(`${prefix}-${target}`)
    if (!element) return
    element.scrollIntoView({ behavior: 'smooth', block: 'center' })
    element.classList.add('ring-2', 'ring-indigo-400', 'ring-offset-1')
    window.setTimeout(() => element.classList.remove('ring-2', 'ring-indigo-400', 'ring-offset-1'), 2400)
  })
}

onMounted(applyDeepLink)
watch(() => route.query, applyDeepLink)

const repositories = computed(() => store.repositories)
const branches = computed(() => store.branches)
const pullRequests = computed(() => store.pullRequests)
const builds = computed(() => store.builds)
const deployments = computed(() => store.deployments)
const environments = computed(() =>
  [...(store.workspace?.environments ?? [])].sort((a, b) => a.position - b.position),
)
const releases = computed(() => store.releases)
const workItems = computed(() => store.workItems)
const healthChecks = computed(() => store.workspace?.health_checks ?? [])

// Capability gate for every write action in the delivery room. Reads
// (builds, deployments, health) are projections and always visible.
const canManageSettings = computed(() => auth.can(store.projectId, 'settings.write'))
const canPlan = computed(() => auth.can(store.projectId, 'planning.write'))
const canModerate = computed(
  () =>
    auth.isAdmin ||
    auth.projectRole(store.projectId) === 'owner' ||
    auth.projectRole(store.projectId) === 'maintainer',
)
const canWriteCode = computed(() => auth.can(store.projectId, 'code.write'))
const canMerge = computed(() => auth.can(store.projectId, 'pr.merge'))
const canDeploy = computed(() => auth.can(store.projectId, 'delivery.deploy'))
const canRollback = computed(() => auth.can(store.projectId, 'delivery.rollback'))
const governanceRef = ref<InstanceType<typeof DeliveryGovernance> | null>(null)

const openPrs = computed(() => pullRequests.value.filter((pr) => pr.status === 'open').length)
const successfulBuilds = computed(() => builds.value.filter((build) => build.status === 'success').length)
const healthyEnvironments = computed(
  () => environments.value.filter((environment) => latestDeployment(environment.id)?.health_status === 'healthy').length,
)

const deploymentsByEnvironment = computed(() => {
  const map = new Map<string, Deployment[]>()
  const sorted = [...deployments.value].sort(
    (a, b) => new Date(b.created_at).getTime() - new Date(a.created_at).getTime(),
  )
  for (const deployment of sorted) {
    const bucket = map.get(deployment.environment_id) ?? []
    bucket.push(deployment)
    map.set(deployment.environment_id, bucket)
  }
  return map
})

const latestDeploymentMap = computed(() => {
  const map = new Map<string, Deployment>()
  for (const [environmentId, history] of deploymentsByEnvironment.value) {
    if (history[0]) map.set(environmentId, history[0])
  }
  return map
})

const latestHealthMap = computed(() => {
  const map = new Map<string, (typeof healthChecks.value)[number]>()
  const sorted = [...healthChecks.value].sort(
    (a, b) => new Date(b.checked_at).getTime() - new Date(a.checked_at).getTime(),
  )
  for (const check of sorted) {
    if (!map.has(check.deployment_id)) map.set(check.deployment_id, check)
  }
  return map
})

const currentDeployments = computed(() =>
  environments.value
    .map((environment) => latestDeployment(environment.id))
    .filter((deployment): deployment is Deployment => Boolean(deployment)),
)

const reconciliationAlerts = computed(() =>
  currentDeployments.value.filter(
    (deployment) => isDrifted(deployment) || ['degraded', 'unhealthy'].includes(deployment.health_status),
  ),
)

const driftedDeployments = computed(() => currentDeployments.value.filter(isDrifted))

function latestDeployment(environmentId: string): Deployment | undefined {
  return latestDeploymentMap.value.get(environmentId)
}

function environmentDeployments(environmentId: string): Deployment[] {
  return deploymentsByEnvironment.value.get(environmentId) ?? []
}

function latestIsDrifted(environmentId: string): boolean {
  const deployment = latestDeployment(environmentId)
  return deployment ? isDrifted(deployment) : false
}

function latestDriftMessage(environmentId: string): string {
  const deployment = latestDeployment(environmentId)
  return deployment ? driftMessage(deployment) : ''
}

function latestHealth(deploymentId: string) {
  return latestHealthMap.value.get(deploymentId)
}

function repositoryName(repositoryId: string | null): string {
  if (!repositoryId) return 'No repository'
  return repositories.value.find((repository) => repository.id === repositoryId)?.name ?? 'Repository'
}

function environmentName(environmentId: string): string {
  return environments.value.find((environment) => environment.id === environmentId)?.name ?? 'Environment'
}

function releaseLabel(releaseId: string | null): string {
  if (!releaseId) return 'No release'
  const release = releases.value.find((entry) => entry.id === releaseId)
  return release ? `${release.name} - ${release.version}` : 'Release'
}

function workItemKey(workItemId: string | null): string {
  if (!workItemId) return '-'
  return workItems.value.find((entry) => entry.id === workItemId)?.key ?? '-'
}

function branchName(branchId: string | null): string {
  if (!branchId) return '-'
  return branches.value.find((branch) => branch.id === branchId)?.name ?? 'Branch'
}

function buildTitle(build: Build): string {
  const workflow = String(build.metadata?.workflow ?? '').trim()
  if (workflow) return workflow
  return build.number ? `Run ${build.number}` : `Build ${shortId(build.commit_sha)}`
}

function buildRunLabel(build: Build): string {
  const runNumber = String(build.metadata?.run_number ?? build.number ?? '').trim()
  return runNumber ? `Run #${runNumber}` : shortId(build.commit_sha)
}

function toggleBuild(build: Build): void {
  expandedBuild.value = expandedBuild.value === build.id ? '' : build.id
}

function buildPullRequestLabel(build: Build): string {
  const pullRequest = pullRequests.value.find((entry) => entry.id === build.pull_request_id)
  return pullRequest ? `PR #${pullRequest.number}` : ''
}

function formatDurationMS(value: number | null | undefined): string {
  if (!value || value <= 0) return '-'
  const seconds = Math.round(value / 1000)
  if (seconds < 60) return `${seconds}s`
  const minutes = Math.floor(seconds / 60)
  const rest = seconds % 60
  if (minutes < 60) return rest ? `${minutes}m ${rest}s` : `${minutes}m`
  const hours = Math.floor(minutes / 60)
  const remaining = minutes % 60
  return remaining ? `${hours}h ${remaining}m` : `${hours}h`
}

function formatBytes(value: number): string {
  if (!value || value <= 0) return '0 B'
  const units = ['B', 'KB', 'MB', 'GB']
  let size = value
  let unit = 0
  while (size >= 1024 && unit < units.length - 1) {
    size /= 1024
    unit += 1
  }
  return `${size.toFixed(unit === 0 ? 0 : 1)} ${units[unit]}`
}

function deploymentSource(deployment: Deployment): string {
  return String(deployment.metadata?.observed_via ?? deployment.metadata?.source ?? 'argocd')
}

function deploymentHealthMessage(deployment: Deployment): string {
  return String(deployment.metadata?.health_message ?? deployment.metadata?.operation_message ?? '').trim()
}

function isDrifted(deployment: Deployment): boolean {
  return deployment.sync_status === 'out_of_sync'
}

function isHexRevision(revision: string | null | undefined): boolean {
  return Boolean(revision && /^[0-9a-f]{40}$/i.test(revision)) || Boolean(revision && /^[0-9a-f]{64}$/i.test(revision))
}

function revisionLabel(revision: string | null | undefined): string {
  if (!revision) return '-'
  return revision.length > 12 ? revision.slice(0, 12) : revision
}

function revisionHref(revision: string | null | undefined): string {
  if (!isHexRevision(revision)) return ''
  return router.resolve({
    name: 'workspace',
    params: { id: store.projectId },
    query: { tab: 'code', commit: revision },
  }).href
}

function repositoryLabel(url: string): string {
  const trimmed = url.trim().replace(/\.git$/, '')
  if (!trimmed) return ''
  const parts = trimmed.split('/').filter(Boolean)
  return parts.slice(-2).join('/') || trimmed
}

function manifestLabel(deployment: Deployment): string {
  const repo = repositoryLabel(deployment.source_repo_url)
  const path = deployment.source_path.trim()
  if (repo && path) return `${repo}/${path}`
  return repo || path || 'Not reported'
}

function observedViaLabel(value: string): string {
  switch (value) {
    case 'argocd-api':
      return 'Argo CD polling'
    case 'argocd-webhook':
      return 'Argo CD webhook'
    case 'generic-webhook':
      return 'Provider webhook'
    default:
      return value || 'Argo CD'
  }
}

function evidenceDetails(deployment: Deployment): Record<string, unknown> {
  const latest = deployment.syncs?.[0]?.details ?? {}
  return { ...latest, ...deployment.metadata }
}

function driftResources(deployment: Deployment): DriftResource[] {
  const raw = evidenceDetails(deployment).drift_resources
  return Array.isArray(raw) ? (raw as DriftResource[]) : []
}

function deploymentImages(deployment: Deployment): string[] {
  if (deployment.images?.length) return deployment.images
  const raw = evidenceDetails(deployment).images
  return Array.isArray(raw) ? raw.filter((image): image is string => typeof image === 'string') : []
}

function deploymentProviderMessage(deployment: Deployment): string {
  return deploymentHealthMessage(deployment) ||
    String(evidenceDetails(deployment).operation_message ?? evidenceDetails(deployment).message ?? '').trim()
}

function driftMessage(deployment: Deployment): string {
  const message = deploymentHealthMessage(deployment)
  if (message) return message
  if (!isDrifted(deployment)) return ''
  if (deployment.target_revision && deployment.target_revision !== deployment.argo_revision) {
    return `Desired ${revisionLabel(deployment.target_revision)} differs from live ${revisionLabel(deployment.argo_revision)}.`
  }
  return 'Argo CD reports the application is out of sync with its desired state.'
}

// ---------------------------------------------------------------------------
// Read-only deployment evidence and history dialogs. These are projections of
// Argo CD state; there is deliberately no deployment write action here.
// ---------------------------------------------------------------------------

const evidenceOpen = ref(false)
const evidenceDeploymentId = ref('')
const evidenceDeployment = computed(
  () => deployments.value.find((deployment) => deployment.id === evidenceDeploymentId.value) ?? null,
)

function openEvidence(deployment: Deployment): void {
  evidenceDeploymentId.value = deployment.id
  evidenceOpen.value = true
}

const historyOpen = ref(false)
const historyEnvironmentId = ref('')
const historyEnvironment = computed(
  () => environments.value.find((environment) => environment.id === historyEnvironmentId.value) ?? null,
)
const historyDeployments = computed(() =>
  historyEnvironment.value ? environmentDeployments(historyEnvironment.value.id) : [],
)

function openEnvironmentHistory(environment: Environment): void {
  historyEnvironmentId.value = environment.id
  historyOpen.value = true
}

function openEvidenceFromHistory(deployment: Deployment): void {
  historyOpen.value = false
  openEvidence(deployment)
}

// ---------------------------------------------------------------------------
// Delivery policy and inbound integration
// ---------------------------------------------------------------------------

const settingsModal = ref(false)
const settingsBusy = ref(false)
const settingsError = ref('')
const settingsForm = reactive<ProjectSettings>({
  merge_policy: {
    require_linked_work_item: true,
    require_approved_review: false,
    require_passing_checks: true,
    required_approvals: 1,
    allow_self_approval: false,
    require_codeowners: false,
    allowed_merge_methods: ['merge', 'squash', 'rebase'],
    default_merge_method: 'merge',
    require_branch_up_to_date: false,
    delete_branch_on_merge: false,
  },
  board: {
    wip_limits: {},
    wip_hard_block: false,
  },
  auto_rollback: false,
  auto_deploy_on_build: false,
  auto_deploy_environment: 'staging',
  require_health_check: false,
  flaky_window_runs: 10,
})

function openSettings(): void {
  if (!canManageSettings.value) return
  const settings = store.project?.settings
  if (settings) {
    const methods = effectiveMergePolicyMethods(settings.merge_policy)
    Object.assign(settingsForm, {
      merge_policy: {
        ...settings.merge_policy,
        required_approvals: settings.merge_policy?.required_approvals ?? 1,
        allow_self_approval: settings.merge_policy?.allow_self_approval ?? false,
        require_codeowners: settings.merge_policy?.require_codeowners ?? false,
        allowed_merge_methods: methods.allowed,
        default_merge_method: methods.defaultMethod,
        require_branch_up_to_date: settings.merge_policy?.require_branch_up_to_date ?? false,
        delete_branch_on_merge: settings.merge_policy?.delete_branch_on_merge ?? false,
      },
      board: {
        wip_limits: { ...(settings.board?.wip_limits ?? {}) },
        wip_hard_block: settings.board?.wip_hard_block ?? false,
      },
      auto_rollback: settings.auto_rollback,
      auto_deploy_on_build: settings.auto_deploy_on_build,
      auto_deploy_environment: settings.auto_deploy_environment || 'staging',
      require_health_check: settings.require_health_check,
      flaky_window_runs: settings.flaky_window_runs || 10,
    })
  }
  settingsError.value = ''
  settingsModal.value = true
}

function isMergeMethodAllowed(method: MergeStrategy): boolean {
  return (settingsForm.merge_policy.allowed_merge_methods ?? []).includes(method)
}

function isOnlyAllowedMethod(method: MergeStrategy): boolean {
  const allowed = settingsForm.merge_policy.allowed_merge_methods ?? []
  return allowed.length <= 1 && allowed.includes(method)
}

function toggleAllowedMergeMethod(method: MergeStrategy): void {
  const current = new Set(settingsForm.merge_policy.allowed_merge_methods ?? [])
  if (current.has(method)) {
    if (current.size <= 1) return
    current.delete(method)
  } else {
    current.add(method)
  }
  const next = MERGE_METHODS.filter((entry) => current.has(entry))
  settingsForm.merge_policy.allowed_merge_methods = next
  const defaultMethod = settingsForm.merge_policy.default_merge_method
  if (!defaultMethod || !next.includes(defaultMethod)) {
    settingsForm.merge_policy.default_merge_method = next.includes('merge') ? 'merge' : next[0]
  }
}

async function saveSettings(): Promise<void> {
  if (!canManageSettings.value) return
  const allowed = settingsForm.merge_policy.allowed_merge_methods ?? []
  if (!allowed.length) {
    settingsError.value = 'Select at least one merge method.'
    return
  }
  if (!settingsForm.merge_policy.default_merge_method || !allowed.includes(settingsForm.merge_policy.default_merge_method)) {
    settingsForm.merge_policy.default_merge_method = allowed.includes('merge') ? 'merge' : allowed[0]
  }
  settingsBusy.value = true
  settingsError.value = ''
  try {
    await api.updateSettings(store.projectId, settingsForm)
    settingsModal.value = false
    await store.refresh()
    toast.success('Merge gates updated. CI and deployment state remain automatic.', 'Delivery policy')
  } catch (error) {
    settingsError.value = error instanceof Error ? error.message : 'Failed to update settings'
  } finally {
    settingsBusy.value = false
  }
}

const webhookRepo = ref<GitRepository | null>(null)
const webhookOpen = ref(false)
const webhookCopied = ref(false)

function showWebhook(repository: GitRepository): void {
  webhookRepo.value = repository
  webhookCopied.value = false
  webhookOpen.value = true
}

async function copyWebhook(): Promise<void> {
  if (!webhookRepo.value) return
  const value = `${webhookRepo.value.webhook_url}\nToken: ${webhookRepo.value.webhook_token}`
  try {
    await navigator.clipboard.writeText(value)
    webhookCopied.value = true
  } catch {
    webhookCopied.value = false
    toast.error('Clipboard access is unavailable. Select the values manually.', 'Webhook')
  }
}

// ---------------------------------------------------------------------------
// Repository
// ---------------------------------------------------------------------------

const repoModal = ref(false)
const repoBusy = ref(false)
const repoError = ref('')
const repoForm = reactive({ provider: 'gitea', name: '', url: '', default_branch: 'main', external_id: '' })

function openRepo(): void {
  if (!canWriteCode.value) return
  Object.assign(repoForm, {
    provider: 'gitea',
    name: store.project?.repo_name ?? '',
    url: '',
    default_branch: store.project?.default_branch ?? 'main',
    external_id: '',
  })
  repoError.value = ''
  repoModal.value = true
}

async function saveRepo(): Promise<void> {
  if (!canWriteCode.value) return
  if (!repoForm.name.trim()) {
    repoError.value = 'A repository name is required.'
    return
  }
  repoBusy.value = true
  try {
    await api.createRepository(store.projectId, { ...repoForm, name: repoForm.name.trim() })
    repoModal.value = false
    await store.refresh()
    toast.success('Repository linked to the project.', 'Source control')
  } catch (error) {
    repoError.value = error instanceof Error ? error.message : 'Failed to link repository'
  } finally {
    repoBusy.value = false
  }
}

// ---------------------------------------------------------------------------
// Branch
// ---------------------------------------------------------------------------

const branchModal = ref(false)
const branchBusy = ref(false)
const branchError = ref('')
const branchForm = reactive({ repository_id: '', work_item_id: '', name: '' })

function openBranch(): void {
  if (!canWriteCode.value) return
  Object.assign(branchForm, {
    repository_id: repositories.value[0]?.id ?? '',
    work_item_id: workItems.value[0]?.id ?? '',
    name: '',
  })
  branchError.value = ''
  branchModal.value = true
}

async function saveBranch(): Promise<void> {
  if (!canWriteCode.value) return
  if (!branchForm.repository_id) {
    branchError.value = 'Link a repository first.'
    return
  }
  if (!branchForm.work_item_id) {
    branchError.value = 'A branch must link to a work item.'
    return
  }
  if (!branchForm.name.trim()) {
    branchError.value = 'A branch name is required.'
    return
  }
  branchBusy.value = true
  try {
    await api.createBranch(store.projectId, {
      repository_id: branchForm.repository_id,
      work_item_id: branchForm.work_item_id,
      name: branchForm.name.trim(),
      head_commit_sha: '',
      created_by: null,
    })
    branchModal.value = false
    await store.refresh()
    toast.success('Branch created in Gitea and linked to its work item.', 'Source control')
  } catch (error) {
    branchError.value = error instanceof Error ? error.message : 'Failed to create branch'
  } finally {
    branchBusy.value = false
  }
}

// ---------------------------------------------------------------------------
// Pull request
// ---------------------------------------------------------------------------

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

const availablePrBranches = computed(() =>
  branches.value.filter(
    (branch) =>
      branch.repository_id === prForm.repository_id &&
      (!prForm.work_item_id || branch.work_item_id === prForm.work_item_id),
  ),
)

function openPr(): void {
  if (!canWriteCode.value) return
  Object.assign(prForm, {
    repository_id: repositories.value[0]?.id ?? '',
    work_item_id: workItems.value[0]?.id ?? '',
    title: '',
    description: '',
    source_branch_id: '',
    target_branch: store.project?.default_branch ?? 'main',
  })
  prError.value = ''
  prModal.value = true
}

async function savePr(): Promise<void> {
  if (!canWriteCode.value) return
  if (!prForm.repository_id) {
    prError.value = 'Link a repository first.'
    return
  }
  if (!prForm.work_item_id) {
    prError.value = 'A pull request must link to a work item.'
    return
  }
  if (!prForm.title.trim()) {
    prError.value = 'A pull request title is required.'
    return
  }
  if (!prForm.source_branch_id) {
    prError.value = 'Select the branch that contains the change.'
    return
  }
  prBusy.value = true
  try {
    const created = await api.createPullRequest(store.projectId, {
      repository_id: prForm.repository_id,
      work_item_id: prForm.work_item_id,
      number: 0,
      title: prForm.title.trim(),
      description: prForm.description,
      source_branch_id: prForm.source_branch_id,
      target_branch: prForm.target_branch.trim() || 'main',
      author: auth.user?.username ?? '',
      status: 'open',
      review_status: 'pending',
      merge_commit_sha: '',
    })
    prModal.value = false
    await store.refresh()
    toast.success(`Pull request #${created.number} opened in Gitea. Review state is synced automatically.`, 'Source control')
  } catch (error) {
    prError.value = error instanceof Error ? error.message : 'Failed to open pull request'
  } finally {
    prBusy.value = false
  }
}

const mergeOpen = ref(false)
const mergeBusy = ref(false)
const mergePrTarget = ref<PullRequest | null>(null)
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
  mergePrTarget.value = pr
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
  const pr = mergePrTarget.value
  if (!pr || mergeConfirmDisabled.value) return
  mergeBusy.value = true
  mergeError.value = ''
  try {
    await api.mergePullRequest(store.projectId, pr.id, {
      strategy: mergeMethod.value,
      commit_message: mergeCommitMessage.value.trim() || undefined,
      delete_branch: mergeDeleteBranch.value,
    })
    mergeOpen.value = false
    await store.refresh()
    toast.success(
      `PR #${pr.number} merged in Gitea. Build results will arrive from Gitea Actions automatically.`,
      'Merge complete',
    )
  } catch (error) {
    mergeError.value = error instanceof Error ? error.message : 'Merge failed'
    toast.error(mergeError.value, 'Source control')
  } finally {
    mergeBusy.value = false
  }
}

// ---------------------------------------------------------------------------
// Environment
// ---------------------------------------------------------------------------

const envModal = ref(false)
const envBusy = ref(false)
const envError = ref('')
const envForm = reactive({
  name: '',
  type: 'custom',
  url: '',
  health_check_url: '',
  deploy_strategy: 'rolling',
  requires_approval: false,
  position: 0,
})

function openEnvironment(): void {
  if (!canDeploy.value) return
  Object.assign(envForm, {
    name: '',
    type: 'custom',
    url: '',
    health_check_url: '',
    deploy_strategy: 'rolling',
    requires_approval: false,
    position: environments.value.length + 1,
  })
  envError.value = ''
  envModal.value = true
}

async function saveEnvironment(): Promise<void> {
  if (!canDeploy.value) return
  if (!envForm.name.trim()) {
    envError.value = 'An environment name is required.'
    return
  }
  envBusy.value = true
  try {
    await api.createEnvironment(store.projectId, {
      ...envForm,
      name: envForm.name.trim(),
      position: Number(envForm.position) || environments.value.length + 1,
    })
    envModal.value = false
    await store.refresh()
    toast.success('Environment added. Argo CD health will populate it automatically.', 'Environments')
  } catch (error) {
    envError.value = error instanceof Error ? error.message : 'Failed to create environment'
  } finally {
    envBusy.value = false
  }
}

// ---------------------------------------------------------------------------
// Release
// ---------------------------------------------------------------------------

const releaseModal = ref(false)
const releaseBusy = ref(false)
const releaseError = ref('')
const releaseEditingId = ref<string | null>(null)
const releaseForm = reactive({
  name: '',
  version: '',
  status: 'planned',
  planned_at: '',
  milestone_at: '',
  notes: '',
})

function openRelease(release?: Release): void {
  if (!canPlan.value) return
  releaseEditingId.value = release?.id ?? null
  Object.assign(releaseForm, {
    name: release?.name ?? '',
    version: release?.version ?? '',
    status: release?.status ?? 'planned',
    planned_at: dateInputValue(release?.planned_at),
    milestone_at: dateInputValue(release?.milestone_at),
    notes: release?.notes ?? '',
  })
  releaseError.value = ''
  releaseModal.value = true
}

async function saveRelease(): Promise<void> {
  if (!canPlan.value) return
  if (!releaseForm.name.trim() || !releaseForm.version.trim()) {
    releaseError.value = 'Release name and version are required.'
    return
  }
  releaseBusy.value = true
  try {
    const payload = {
      name: releaseForm.name.trim(),
      version: releaseForm.version.trim(),
      status: releaseForm.status,
      planned_at: releaseForm.planned_at || null,
      milestone_at: releaseForm.milestone_at || null,
      notes: releaseForm.notes,
    }
    if (releaseEditingId.value) {
      const current = store.releases.find((release) => release.id === releaseEditingId.value)
      if (!current) {
        releaseError.value = 'This release no longer exists. Close the dialog and refresh.'
        return
      }
      await api.updateRelease(store.projectId, releaseEditingId.value, payload, current.revision)
      toast.success('Release updated.', 'Release')
    } else {
      await api.createRelease(store.projectId, payload)
      toast.success('Release planned. Deployments and test runs can now reference it.', 'Release')
    }
    releaseModal.value = false
    await store.refresh()
  } catch (error) {
    if (isRevisionConflict(error)) {
      await store.refresh()
      releaseError.value = revisionConflictMessage('release')
      return
    }
    releaseError.value = error instanceof Error ? error.message : 'Failed to save release'
  } finally {
    releaseBusy.value = false
  }
}

// ---------------------------------------------------------------------------
// Release lifecycle: freeze, scope exceptions, sign-off and state changes.
// ---------------------------------------------------------------------------

const releaseActionBusy = ref('')

function releasePayload(release: Release, status: string) {
  return {
    name: release.name,
    version: release.version,
    status,
    planned_at: release.planned_at,
    milestone_at: release.milestone_at,
    notes: release.notes,
  }
}

async function transitionRelease(release: Release, status: string): Promise<void> {
  if (!canPlan.value) return
  releaseActionBusy.value = release.id
  try {
    await api.updateRelease(store.projectId, release.id, releasePayload(release, status), release.revision)
    toast.success(`Release ${release.version} is ${status.replace('_', ' ')}.`, 'Release')
    await store.refresh()
  } catch (error) {
    if (isRevisionConflict(error)) {
      await store.refresh()
      toast.error(revisionConflictMessage('release'))
      return
    }
    toast.error(error instanceof Error ? error.message : 'Failed to update release')
  } finally {
    releaseActionBusy.value = ''
  }
}

async function cancelRelease(release: Release): Promise<void> {
  if (!window.confirm(`Cancel release ${release.version}?`)) return
  await transitionRelease(release, 'cancelled')
}

const freezeModal = ref(false)
const freezeBusy = ref(false)
const freezeError = ref('')
const freezeTargetId = ref('')
const freezeReason = ref('')

function openFreeze(release: Release): void {
  if (!canModerate.value) return
  freezeTargetId.value = release.id
  freezeReason.value = ''
  freezeError.value = ''
  freezeModal.value = true
}

async function confirmFreeze(): Promise<void> {
  const release = releases.value.find((entry) => entry.id === freezeTargetId.value)
  if (!release || !canModerate.value) return
  if (!freezeReason.value.trim()) {
    freezeError.value = 'Describe why the release is frozen.'
    return
  }
  freezeBusy.value = true
  freezeError.value = ''
  try {
    await api.freezeRelease(store.projectId, release.id, freezeReason.value.trim(), release.revision)
    freezeModal.value = false
    toast.success(`Release ${release.version} frozen. Scope changes now need an exception.`, 'Release')
    await store.refresh()
  } catch (error) {
    if (isRevisionConflict(error)) {
      await store.refresh()
      freezeError.value = revisionConflictMessage('release')
      return
    }
    freezeError.value = error instanceof Error ? error.message : 'Failed to freeze release'
  } finally {
    freezeBusy.value = false
  }
}

async function unfreezeRelease(release: Release): Promise<void> {
  if (!canModerate.value || !window.confirm(`Unfreeze release ${release.version}?`)) return
  releaseActionBusy.value = release.id
  try {
    await api.unfreezeRelease(store.projectId, release.id, release.revision)
    toast.success(`Release ${release.version} unfrozen.`, 'Release')
    await store.refresh()
  } catch (error) {
    if (isRevisionConflict(error)) {
      await store.refresh()
      toast.error(revisionConflictMessage('release'))
      return
    }
    toast.error(error instanceof Error ? error.message : 'Failed to unfreeze release')
  } finally {
    releaseActionBusy.value = ''
  }
}

const signOffModal = ref(false)
const signOffBusy = ref(false)
const signOffLoading = ref(false)
const signOffError = ref('')
const signOffTargetId = ref('')
const signOffEvidence = ref('')
const signOffReadiness = ref<ReleaseReadiness | null>(null)

const signOffTarget = computed(() => releases.value.find((release) => release.id === signOffTargetId.value) ?? null)

async function openSignOff(release: Release): Promise<void> {
  if (!canModerate.value) return
  signOffTargetId.value = release.id
  signOffEvidence.value = release.sign_off_evidence
  signOffReadiness.value = null
  signOffError.value = ''
  signOffModal.value = true
  signOffLoading.value = true
  try {
    const result = await api.getReleaseReadiness(store.projectId)
    signOffReadiness.value = result.releases.find((entry) => entry.release_id === release.id) ?? null
  } catch (error) {
    signOffError.value = error instanceof Error ? error.message : 'Failed to load release readiness'
  } finally {
    signOffLoading.value = false
  }
}

async function confirmSignOff(): Promise<void> {
  const release = signOffTarget.value
  if (!release || !canModerate.value) return
  if (signOffEvidence.value.trim().length < 10) {
    signOffError.value = 'Evidence must be at least 10 characters.'
    return
  }
  if (signOffReadiness.value && !signOffReadiness.value.ready) {
    signOffError.value = 'Readiness gates must pass before sign-off.'
    return
  }
  signOffBusy.value = true
  signOffError.value = ''
  try {
    await api.signOffRelease(store.projectId, release.id, signOffEvidence.value.trim(), release.revision)
    signOffModal.value = false
    toast.success(`Release ${release.version} signed off.`, 'Release')
    await store.refresh()
  } catch (error) {
    if (isRevisionConflict(error)) {
      await store.refresh()
      signOffError.value = revisionConflictMessage('release')
      return
    }
    signOffError.value = error instanceof Error ? error.message : 'Failed to sign off release'
  } finally {
    signOffBusy.value = false
  }
}

const exceptionsModal = ref(false)
const exceptionsBusy = ref(false)
const exceptionsError = ref('')
const exceptionsTargetId = ref('')
const exceptions = ref<ReleaseScopeException[]>([])
const exceptionType = ref<'work_item' | 'feature' | 'epic'>('work_item')
const exceptionEntityId = ref('')
const exceptionReason = ref('')

const exceptionsTarget = computed(() => releases.value.find((release) => release.id === exceptionsTargetId.value) ?? null)
const exceptionOptions = computed(() => {
  if (exceptionType.value === 'work_item') {
    return workItems.value.map((item) => ({ id: item.id, label: `${item.key} · ${item.title}` }))
  }
  if (exceptionType.value === 'feature') {
    return store.features.map((feature) => ({ id: feature.id, label: feature.title }))
  }
  return store.epics.map((epic) => ({ id: epic.id, label: epic.title }))
})

async function loadExceptions(): Promise<void> {
  if (!exceptionsTargetId.value) return
  exceptionsBusy.value = true
  exceptionsError.value = ''
  try {
    exceptions.value = await api.listReleaseExceptions(store.projectId, exceptionsTargetId.value)
  } catch (error) {
    exceptionsError.value = error instanceof Error ? error.message : 'Failed to load scope exceptions'
  } finally {
    exceptionsBusy.value = false
  }
}

function openExceptions(release: Release): void {
  if (!canModerate.value) return
  exceptionsTargetId.value = release.id
  exceptionType.value = 'work_item'
  exceptionEntityId.value = ''
  exceptionReason.value = ''
  exceptions.value = []
  exceptionsError.value = ''
  exceptionsModal.value = true
  void loadExceptions()
}

async function addException(): Promise<void> {
  if (!canModerate.value || !exceptionsTargetId.value || !exceptionReason.value.trim()) {
    exceptionsError.value = 'A reason is required.'
    return
  }
  exceptionsBusy.value = true
  exceptionsError.value = ''
  try {
    await api.createReleaseException(store.projectId, exceptionsTargetId.value, {
      entity_type: exceptionType.value,
      entity_id: exceptionEntityId.value || null,
      reason: exceptionReason.value.trim(),
    })
    exceptionEntityId.value = ''
    exceptionReason.value = ''
    await loadExceptions()
    toast.success('Scope exception recorded.', 'Release')
  } catch (error) {
    exceptionsError.value = error instanceof Error ? error.message : 'Failed to record scope exception'
  } finally {
    exceptionsBusy.value = false
  }
}
</script>

<template>
  <div class="space-y-5">
    <div class="flex flex-wrap items-center justify-between gap-3">
      <div>
        <h2 class="text-lg font-semibold tracking-tight text-slate-900">Delivery control room</h2>
      </div>
      <div class="flex flex-wrap gap-2">
        <button v-if="canManageSettings" type="button" class="btn-secondary" @click="openSettings">
          <AppIcon name="lock" :size="15" /> Merge policy
        </button>
        <button v-if="canPlan" type="button" class="btn-secondary" @click="openRelease()">
          <AppIcon name="flag" :size="15" /> Release
        </button>
        <button v-if="canWriteCode" type="button" class="btn-secondary" @click="openBranch">
          <AppIcon name="branch" :size="15" /> Branch
        </button>
        <button v-if="canWriteCode" type="button" class="btn-primary" @click="openPr">
          <AppIcon name="plus" :size="15" /> Pull request
        </button>
      </div>
    </div>

    <section class="grid gap-4 sm:grid-cols-2 xl:grid-cols-4">
      <article class="card p-5">
        <div class="flex items-center justify-between">
          <div>
            <p class="text-xs font-semibold uppercase tracking-wide text-slate-600">Repositories</p>
            <p class="mt-2 text-3xl font-semibold text-slate-900">{{ repositories.length }}</p>
            <p class="mt-1 text-xs text-slate-600">{{ branches.length }} branches - {{ openPrs }} open PRs</p>
          </div>
          <span class="flex h-10 w-10 items-center justify-center rounded-xl bg-slate-100 text-slate-600"><AppIcon name="repo" :size="19" /></span>
        </div>
      </article>
      <article class="card p-5">
        <div class="flex items-center justify-between">
          <div>
            <p class="text-xs font-semibold uppercase tracking-wide text-slate-600">Gitea Actions</p>
            <p class="mt-2 text-3xl font-semibold text-slate-900">{{ builds.length }}</p>
            <p class="mt-1 text-xs text-slate-600">{{ successfulBuilds }} passed - {{ builds.filter((build) => build.status === 'failure').length }} failed</p>
          </div>
          <span class="flex h-10 w-10 items-center justify-center rounded-xl bg-sky-50 text-sky-700"><AppIcon name="server" :size="19" /></span>
        </div>
      </article>
      <article class="card p-5">
        <div class="flex items-center justify-between">
          <div>
            <p class="text-xs font-semibold uppercase tracking-wide text-slate-600">Argo CD</p>
            <p class="mt-2 text-3xl font-semibold text-slate-900">{{ deployments.length }}</p>
            <p class="mt-1 text-xs text-slate-600">{{ healthyEnvironments }}/{{ environments.length }} environments healthy · {{ driftedDeployments.length }} drifted</p>
          </div>
          <span class="flex h-10 w-10 items-center justify-center rounded-xl bg-emerald-50 text-emerald-700"><AppIcon name="rocket" :size="19" /></span>
        </div>
      </article>
      <article class="card p-5">
        <div class="flex items-center justify-between">
          <div>
            <p class="text-xs font-semibold uppercase tracking-wide text-slate-600">Releases</p>
            <p class="mt-2 text-3xl font-semibold text-slate-900">{{ releases.length }}</p>
            <p class="mt-1 text-xs text-slate-600">{{ releases.filter((release) => release.status === 'released').length }} shipped</p>
          </div>
          <span class="flex h-10 w-10 items-center justify-center rounded-xl bg-indigo-50 text-indigo-600"><AppIcon name="flag" :size="19" /></span>
        </div>
      </article>
    </section>

    <DoraMetrics />

    <section
      v-if="reconciliationAlerts.length"
      class="card border-amber-200 bg-amber-50/70 p-5"
      data-testid="delivery-reconciliation-alerts"
      aria-labelledby="delivery-alert-title"
    >
      <div class="flex items-start gap-3">
        <span class="mt-0.5 flex h-9 w-9 flex-none items-center justify-center rounded-xl bg-amber-100 text-amber-700">
          <AppIcon name="alert" :size="17" />
        </span>
        <div class="min-w-0">
          <h3 id="delivery-alert-title" class="text-sm font-semibold text-amber-900">Reconciliation needs attention</h3>
          <p class="mt-1 text-xs text-amber-800">
            Drift and degraded health are reported by Argo CD. Open an observation to see the exact revision, manifest and provider message.
          </p>
          <ul class="mt-3 space-y-2">
            <li v-for="deployment in reconciliationAlerts" :key="deployment.id">
              <button
                type="button"
                class="flex w-full flex-wrap items-center gap-2 rounded-lg border border-amber-200 bg-white/80 px-3 py-2 text-left text-xs text-amber-900 hover:bg-white"
                @click="openEvidence(deployment)"
              >
                <span class="font-semibold">{{ environmentName(deployment.environment_id) }}</span>
                <span class="text-amber-700">{{ deployment.argo_app }}</span>
                <StatusPill :status="deployment.sync_status" />
                <StatusPill :status="deployment.health_status" />
                <span class="min-w-0 flex-1 truncate text-amber-800">{{ driftMessage(deployment) }}</span>
                <span class="text-[10px] font-semibold uppercase tracking-wide text-amber-700">Evidence</span>
              </button>
            </li>
          </ul>
        </div>
      </div>
    </section>

    <section class="card overflow-hidden">
      <div class="flex flex-wrap items-center justify-between gap-2 border-b border-slate-100 px-5 py-4">
        <div>
          <h3 class="text-sm font-semibold text-slate-900">Environment pipeline</h3>
        </div>
        <button v-if="canDeploy" type="button" class="btn-ghost text-xs" @click="openEnvironment">
          <AppIcon name="plus" :size="13" /> Add environment
        </button>
      </div>
      <div v-if="environments.length" class="grid gap-3 p-4 sm:grid-cols-2 xl:grid-cols-4">
        <article
          v-for="environment in environments"
          :key="environment.id"
          class="rounded-xl border border-slate-200 bg-slate-50/60 p-4"
          data-testid="environment-card"
        >
          <div class="flex items-start justify-between gap-2">
            <div class="flex items-center gap-2">
              <span class="flex h-8 w-8 items-center justify-center rounded-lg bg-white text-slate-600 shadow-sm ring-1 ring-slate-200">
                <AppIcon :name="environment.type === 'production' ? 'lock' : 'server'" :size="15" />
              </span>
              <div>
                <p class="text-sm font-semibold capitalize text-slate-900">{{ environment.name }}</p>
                <p class="text-[10px] capitalize text-slate-600">{{ environment.type }} - {{ environment.deploy_strategy }}</p>
              </div>
            </div>
            <div class="flex flex-col items-end gap-1">
              <StatusPill :status="latestDeployment(environment.id)?.sync_status || 'unknown'" />
              <StatusPill :status="latestDeployment(environment.id)?.health_status || 'unknown'" />
            </div>
          </div>
          <dl class="mt-3 space-y-1.5 rounded-lg bg-white p-2.5 text-[10px] ring-1 ring-slate-100">
            <div class="flex items-baseline justify-between gap-2">
              <dt class="text-slate-500">Argo application</dt>
              <dd
                class="truncate font-mono font-semibold text-slate-800"
                :title="latestDeployment(environment.id)?.argo_app || ''"
              >{{ latestDeployment(environment.id)?.argo_app || 'Not observed' }}</dd>
            </div>
            <div class="flex items-baseline justify-between gap-2">
              <dt class="text-slate-500">Live revision</dt>
              <dd
                class="truncate font-mono font-semibold text-slate-800"
                :title="latestDeployment(environment.id)?.argo_revision || ''"
              >{{ revisionLabel(latestDeployment(environment.id)?.argo_revision) }}</dd>
            </div>
            <div
              v-if="latestIsDrifted(environment.id) && latestDeployment(environment.id)?.target_revision && latestDeployment(environment.id)?.target_revision !== latestDeployment(environment.id)?.argo_revision"
              class="flex items-baseline justify-between gap-2"
            >
              <dt class="text-slate-500">Target revision</dt>
              <dd
                class="truncate font-mono font-semibold text-amber-700"
                :title="latestDeployment(environment.id)?.target_revision || ''"
              >{{ revisionLabel(latestDeployment(environment.id)?.target_revision) }}</dd>
            </div>
            <div class="flex items-baseline justify-between gap-2">
              <dt class="text-slate-500">Last observed</dt>
              <dd class="text-slate-600">
                {{ latestDeployment(environment.id) ? timeAgo(latestDeployment(environment.id)?.last_observed_at ?? latestDeployment(environment.id)?.updated_at) : 'Waiting for Argo CD' }}
              </dd>
            </div>
          </dl>
          <p
            v-if="latestIsDrifted(environment.id)"
            data-testid="environment-drift"
            class="mt-3 rounded-lg bg-amber-50 p-2 text-[10px] leading-relaxed text-amber-800 ring-1 ring-amber-200"
          >
            <span class="font-semibold">Out of sync.</span>
            {{ latestDriftMessage(environment.id) }}
          </p>
          <div class="mt-3 flex items-center justify-between gap-2 text-[10px] text-slate-500">
            <span class="inline-flex items-center gap-1.5">
              <AppIcon name="check-circle" :size="12" />
              Read-only from Argo CD
            </span>
            <button
              v-if="environmentDeployments(environment.id).length"
              type="button"
              class="inline-flex items-center gap-1 font-semibold text-indigo-600 hover:text-indigo-700"
              data-testid="environment-history"
              @click="openEnvironmentHistory(environment)"
            >
              <AppIcon name="history" :size="12" />
              History ({{ environmentDeployments(environment.id).length }})
            </button>
          </div>
        </article>
      </div>
      <div v-else class="p-5">
        <EmptyState
          icon="server"
          compact
          title="No environments"
          :action-label="canDeploy ? 'Add environment' : ''"
          @action="openEnvironment"
        />
      </div>
    </section>

    <DeliveryGovernance ref="governanceRef" />

    <div class="grid gap-5 xl:grid-cols-3">
      <section class="card xl:col-span-2">
        <div class="flex flex-wrap items-center justify-between gap-2 border-b border-slate-100 px-5 py-4">
          <div>
            <h3 class="text-sm font-semibold text-slate-900">Source control</h3>
          </div>
          <div v-if="canWriteCode" class="flex gap-1">
            <button type="button" class="btn-ghost text-xs" @click="openRepo">
              <AppIcon name="plus" :size="13" /> Repository
            </button>
            <button type="button" class="btn-ghost text-xs" @click="openBranch">
              <AppIcon name="branch" :size="13" /> Branch
            </button>
          </div>
        </div>

        <div v-if="repositories.length" class="border-b border-slate-100 px-5 py-3">
          <div class="flex flex-wrap gap-2">
            <div v-for="repository in repositories" :key="repository.id" class="flex items-center gap-2 rounded-lg border border-slate-200 bg-slate-50 px-3 py-2">
              <AppIcon name="repo" :size="14" class="text-slate-600" />
              <div>
                <p class="text-xs font-semibold text-slate-800">{{ repository.name }}</p>
                <p class="text-[10px] capitalize text-slate-600">{{ repository.provider }} - {{ repository.default_branch }}</p>
              </div>
              <button
                type="button"
                class="ml-1 rounded px-1.5 py-0.5 text-[10px] font-semibold text-slate-600 hover:bg-white hover:text-indigo-700"
                title="Show inbound webhook configuration"
                @click="showWebhook(repository)"
              >
                Webhook
              </button>
            </div>
          </div>
        </div>

        <div v-if="branches.length" class="divide-y divide-slate-100">
          <div v-for="branch in branches" :key="branch.id" class="flex flex-wrap items-center gap-2 px-5 py-3">
            <span class="flex h-7 w-7 items-center justify-center rounded bg-slate-100 text-slate-600"><AppIcon name="branch" :size="13" /></span>
            <div class="min-w-0 flex-1">
              <p class="truncate font-mono text-xs font-medium text-slate-800">{{ branch.name }}</p>
              <p class="mt-0.5 text-[10px] text-slate-600">
                {{ workItemKey(branch.work_item_id) }} - {{ repositoryName(branch.repository_id) }} - {{ timeAgo(branch.updated_at) }}
              </p>
            </div>
            <StatusPill :status="branch.status" />
          </div>
        </div>
        <div v-else class="px-5 py-8 text-center">
          <button v-if="canWriteCode" type="button" class="btn-secondary" @click="openBranch">
            <AppIcon name="branch" :size="13" /> Link branch
          </button>
          <p v-else class="text-xs text-slate-600">No branches linked yet.</p>
        </div>
      </section>

      <section class="card">
        <div class="flex items-center justify-between border-b border-slate-100 px-5 py-4">
          <div>
            <h3 class="text-sm font-semibold text-slate-900">Pull requests</h3>
          </div>
          <button v-if="canWriteCode" type="button" class="btn-ghost text-xs" @click="openPr"><AppIcon name="plus" :size="13" /> PR</button>
        </div>
        <div v-if="pullRequests.length" class="max-h-[430px] divide-y divide-slate-100 overflow-y-auto">
          <div v-for="pr in pullRequests" :key="pr.id" :id="`pr-${pr.id}`" class="scroll-mt-24 px-5 py-3 transition-shadow">
            <div class="flex items-start justify-between gap-2">
              <div class="min-w-0">
                <p class="truncate text-xs font-semibold text-slate-800">#{{ pr.number }} {{ pr.title }}</p>
                <p class="mt-0.5 truncate text-[10px] text-slate-600">
                  {{ workItemKey(pr.work_item_id) }} - {{ branchName(pr.source_branch_id) }} -> {{ pr.target_branch }}
                </p>
              </div>
              <StatusPill :status="pr.status" />
            </div>
            <div class="mt-2 flex items-center justify-between">
              <span class="text-[10px] text-slate-600">{{ pr.author || 'Unassigned' }} - {{ pr.review_status }}</span>
              <button
                v-if="pr.status === 'open' && canMerge"
                type="button"
                class="rounded-lg border border-indigo-200 bg-indigo-50 px-2 py-1 text-[10px] font-semibold text-indigo-700 hover:bg-indigo-100"
                @click="openMerge(pr)"
              >
                Merge PR
              </button>
            </div>
          </div>
        </div>
        <div v-else class="p-5">
          <EmptyState compact title="No pull requests" />
        </div>
      </section>
    </div>

    <div class="grid gap-5 xl:grid-cols-3">
      <section class="card xl:col-span-2">
        <div class="flex flex-wrap items-center justify-between gap-2 border-b border-slate-100 px-5 py-4">
          <div>
            <h3 class="text-sm font-semibold text-slate-900">Builds - Gitea Actions</h3>
          </div>
          <span class="inline-flex items-center gap-1 rounded-full border border-emerald-200 bg-emerald-50 px-2.5 py-1 text-[10px] font-semibold text-emerald-700">
            <AppIcon name="check-circle" :size="12" /> Auto-synced
          </span>
        </div>
        <div v-if="builds.length" class="divide-y divide-slate-100">
          <div v-for="build in builds" :key="build.id" :id="`build-${build.id}`" data-testid="build-row" class="scroll-mt-24">
            <button
              type="button"
              class="flex w-full flex-wrap items-center gap-3 px-5 py-3 text-left transition hover:bg-slate-50"
              :aria-expanded="expandedBuild === build.id"
              @click="toggleBuild(build)"
            >
              <span class="flex h-8 w-8 items-center justify-center rounded-lg" :class="build.status === 'success' ? 'bg-emerald-50 text-emerald-700' : build.status === 'failure' ? 'bg-red-50 text-red-600' : 'bg-sky-50 text-sky-700'">
                <AppIcon name="server" :size="14" />
              </span>
              <div class="min-w-0 flex-1">
                <p class="truncate text-xs font-semibold text-slate-800">
                  {{ buildTitle(build) }}
                  <span class="font-normal text-slate-600">- {{ build.branch || 'No branch' }}</span>
                </p>
                <p class="mt-0.5 truncate text-[10px] text-slate-600">
                  {{ buildRunLabel(build) }}<span v-if="build.attempt > 1"> · attempt {{ build.attempt }}</span><span v-if="build.trigger_event"> · {{ build.trigger_event }}</span>
                  - {{ repositoryName(build.repository_id) }} - {{ timeAgo(build.updated_at) }}
                </p>
                <p v-if="build.jobs.length || build.artifacts.length" class="mt-0.5 truncate text-[10px] text-slate-500">
                  {{ build.jobs.length }} job{{ build.jobs.length === 1 ? '' : 's' }} · {{ build.artifacts.length }} artifact{{ build.artifacts.length === 1 ? '' : 's' }} · {{ formatDurationMS(build.duration_ms) }}
                </p>
              </div>
              <StatusPill :status="build.status" />
              <AppIcon :name="expandedBuild === build.id ? 'chevronDown' : 'chevronRight'" :size="14" class="text-slate-400" />
            </button>
            <div v-if="expandedBuild === build.id" data-testid="build-evidence" class="border-t border-slate-100 bg-slate-50/60 px-5 py-4">
              <div class="grid gap-3 text-[11px] text-slate-600 sm:grid-cols-2 lg:grid-cols-4">
                <div>
                  <p class="font-semibold text-slate-800">Attempt</p>
                  <p>{{ build.attempt }}</p>
                </div>
                <div>
                  <p class="font-semibold text-slate-800">Trigger</p>
                  <p>{{ build.trigger_event || '-' }}<span v-if="build.trigger_actor"> by {{ build.trigger_actor }}</span></p>
                </div>
                <div>
                  <p class="font-semibold text-slate-800">Duration</p>
                  <p>{{ formatDurationMS(build.duration_ms) }}</p>
                </div>
                <div>
                  <p class="font-semibold text-slate-800">Started</p>
                  <p>{{ build.started_at ? formatDateTime(build.started_at) : '-' }}</p>
                </div>
                <div>
                  <p class="font-semibold text-slate-800">Pull request</p>
                  <p>{{ buildPullRequestLabel(build) || '-' }}</p>
                </div>
                <div>
                  <p class="font-semibold text-slate-800">Work item</p>
                  <p>{{ workItemKey(build.work_item_id) }}</p>
                </div>
                <div>
                  <p class="font-semibold text-slate-800">Evidence synced</p>
                  <p>{{ build.evidence_synced_at ? timeAgo(build.evidence_synced_at) : 'Pending' }}</p>
                </div>
                <div>
                  <p class="font-semibold text-slate-800">Commit</p>
                  <p class="font-mono">{{ shortId(build.commit_sha, 12) }}</p>
                </div>
              </div>
              <div class="mt-3 flex flex-wrap gap-3 text-[11px] font-semibold">
                <a v-if="build.logs_url" :href="build.logs_url" target="_blank" rel="noopener noreferrer" class="inline-flex items-center gap-1 text-indigo-700 hover:text-indigo-800">
                  Open run <AppIcon name="external" :size="11" />
                </a>
              </div>

              <div v-if="build.jobs.length" class="mt-4">
                <h4 class="text-[10px] font-semibold uppercase tracking-wide text-slate-500">Jobs</h4>
                <div class="mt-2 space-y-2">
                  <div v-for="job in build.jobs" :key="job.id" data-testid="build-job" class="rounded-lg border border-slate-200 bg-white px-3 py-2">
                    <div class="flex flex-wrap items-center gap-2">
                      <StatusPill :status="job.status" />
                      <span class="text-xs font-semibold text-slate-800">{{ job.name || `Job ${job.external_id}` }}</span>
                      <span v-if="job.runner_name" class="text-[10px] text-slate-500">{{ job.runner_name }}</span>
                      <span class="ml-auto text-[10px] text-slate-500">{{ formatDurationMS(job.duration_ms) }}</span>
                      <a v-if="job.logs_url" :href="job.logs_url" target="_blank" rel="noopener noreferrer" class="text-[10px] font-semibold text-indigo-700 hover:text-indigo-800">Logs</a>
                    </div>
                    <ol v-if="job.steps.length" class="mt-2 space-y-1 border-t border-slate-100 pt-2">
                      <li v-for="step in job.steps" :key="step.id" data-testid="build-step" class="flex flex-wrap items-center gap-2 text-[11px]">
                        <span class="w-5 text-right text-slate-400">{{ step.number }}</span>
                        <StatusPill :status="step.status" />
                        <span class="text-slate-700">{{ step.name }}</span>
                        <span class="ml-auto text-slate-500">{{ formatDurationMS(step.duration_ms) }}</span>
                      </li>
                    </ol>
                  </div>
                </div>
              </div>

              <div v-if="build.artifacts.length" class="mt-4">
                <h4 class="text-[10px] font-semibold uppercase tracking-wide text-slate-500">Artifacts</h4>
                <ul class="mt-2 space-y-1">
                  <li v-for="artifact in build.artifacts" :key="artifact.id" data-testid="build-artifact" class="flex flex-wrap items-center gap-2 text-[11px]">
                    <AppIcon name="download" :size="12" class="text-slate-500" />
                    <span class="font-semibold text-slate-800">{{ artifact.name }}</span>
                    <span class="text-slate-500">{{ formatBytes(artifact.size_bytes) }}</span>
                    <span v-if="artifact.expired" class="text-amber-700">Expired</span>
                    <a v-if="artifact.download_url && !artifact.expired" :href="artifact.download_url" target="_blank" rel="noopener noreferrer" class="ml-auto font-semibold text-indigo-700 hover:text-indigo-800">Download</a>
                  </li>
                </ul>
              </div>

              <p v-if="!build.jobs.length && !build.artifacts.length" class="mt-3 text-[11px] text-slate-500">
                Provider evidence for jobs and artifacts appears here as the run progresses.
              </p>
            </div>
          </div>
        </div>
        <div v-else class="p-5">
          <EmptyState compact title="No builds" />
        </div>
      </section>

      <section class="card">
        <div class="flex items-center justify-between border-b border-slate-100 px-5 py-4">
          <div>
            <h3 class="text-sm font-semibold text-slate-900">Releases</h3>
          </div>
          <button v-if="canPlan" type="button" class="btn-ghost text-xs" @click="openRelease()"><AppIcon name="plus" :size="13" /> Release</button>
        </div>
        <div v-if="releases.length" class="divide-y divide-slate-100">
          <div v-for="release in releases" :key="release.id" data-testid="release-row" class="px-5 py-3">
            <div class="flex items-start justify-between gap-2">
              <div class="min-w-0">
                <p class="truncate text-xs font-semibold text-slate-800">{{ release.name }}</p>
                <p class="mt-0.5 text-[10px] text-slate-600">
                  {{ release.version }} - {{ release.planned_at ? formatDateTime(release.planned_at) : 'No date' }}
                </p>
                <p v-if="release.frozen_at" class="mt-1 text-[10px] font-semibold text-amber-700">
                  Frozen {{ formatDateTime(release.frozen_at) }}<span v-if="release.freeze_reason"> · {{ release.freeze_reason }}</span>
                </p>
                <p v-if="release.signed_off_at" class="mt-1 text-[10px] font-semibold text-emerald-700">
                  Signed off {{ formatDateTime(release.signed_off_at) }}
                </p>
              </div>
              <StatusPill :status="release.status" />
            </div>
            <div v-if="canPlan" class="mt-2 flex flex-wrap justify-end gap-2">
              <button
                v-if="canModerate && !release.frozen_at && ['planned', 'in_progress'].includes(release.status)"
                type="button"
                class="text-[10px] font-semibold text-slate-700 hover:text-slate-900"
                :disabled="releaseActionBusy === release.id"
                @click="openFreeze(release)"
              >
                Freeze
              </button>
              <button
                v-if="canModerate && release.frozen_at"
                type="button"
                class="text-[10px] font-semibold text-amber-700 hover:text-amber-800"
                :disabled="releaseActionBusy === release.id"
                @click="unfreezeRelease(release)"
              >
                Unfreeze
              </button>
              <button
                v-if="canModerate && release.frozen_at"
                type="button"
                class="text-[10px] font-semibold text-slate-700 hover:text-slate-900"
                @click="openExceptions(release)"
              >
                Exceptions
              </button>
              <button
                v-if="canModerate && ['planned', 'in_progress'].includes(release.status)"
                type="button"
                class="text-[10px] font-semibold text-indigo-600 hover:text-indigo-700"
                @click="openSignOff(release)"
              >
                {{ release.signed_off_at ? 'Update sign-off' : 'Sign off' }}
              </button>
              <button
                v-if="release.status === 'planned'"
                type="button"
                class="text-[10px] font-semibold text-slate-700 hover:text-slate-900"
                :disabled="releaseActionBusy === release.id"
                @click="transitionRelease(release, 'in_progress')"
              >
                Start progress
              </button>
              <button
                v-if="release.status === 'in_progress' && release.signed_off_at"
                type="button"
                class="text-[10px] font-semibold text-emerald-700 hover:text-emerald-800"
                :disabled="releaseActionBusy === release.id"
                @click="transitionRelease(release, 'released')"
              >
                Mark released
              </button>
              <button
                v-if="['planned', 'in_progress'].includes(release.status)"
                type="button"
                class="text-[10px] font-semibold text-indigo-600 hover:text-indigo-700"
                @click="openRelease(release)"
              >
                Edit release
              </button>
              <button
                v-if="['planned', 'in_progress'].includes(release.status)"
                type="button"
                class="text-[10px] font-semibold text-red-600 hover:text-red-700"
                @click="cancelRelease(release)"
              >
                Cancel
              </button>
            </div>
          </div>
        </div>
        <div v-else class="p-5">
          <EmptyState compact title="No releases" />
        </div>
      </section>
    </div>

    <section class="card">
      <div class="flex flex-wrap items-center justify-between gap-2 border-b border-slate-100 px-5 py-4">
        <div>
          <h3 class="text-sm font-semibold text-slate-900">Deployments - Argo CD</h3>
        </div>
        <span class="inline-flex items-center gap-1 rounded-full border border-emerald-200 bg-emerald-50 px-2.5 py-1 text-[10px] font-semibold text-emerald-700">
          <AppIcon name="check-circle" :size="12" /> Auto-synced
        </span>
      </div>

      <div v-if="deployments.length" class="overflow-x-auto">
        <table class="w-full min-w-[1050px] text-left">
          <thead class="table-head">
            <tr>
              <th class="px-5 py-2.5">Environment</th>
              <th class="px-3 py-2.5">Argo application</th>
              <th class="px-3 py-2.5">Revision / manifest</th>
              <th class="px-3 py-2.5">Build / release</th>
              <th class="px-3 py-2.5">Sync</th>
              <th class="px-3 py-2.5">Health</th>
              <th class="px-5 py-2.5">Evidence</th>
            </tr>
          </thead>
          <tbody>
            <tr v-for="deployment in deployments" :key="deployment.id" :id="`deployment-${deployment.id}`" data-testid="deployment-row" class="table-row scroll-mt-24 transition-shadow">
              <td class="px-5 py-3">
                <p class="text-xs font-semibold capitalize text-slate-800">{{ environmentName(deployment.environment_id) }}</p>
                <p class="mt-0.5 text-[10px] capitalize text-slate-600">{{ statusLabel(deployment.status) }} · {{ deploymentSource(deployment) }}</p>
              </td>
              <td class="px-3 py-3">
                <p class="font-mono text-xs text-slate-700">{{ deployment.argo_app || '-' }}</p>
              </td>
              <td class="px-3 py-3">
                <div class="space-y-0.5">
                  <a
                    v-if="revisionHref(deployment.argo_revision)"
                    :href="revisionHref(deployment.argo_revision)"
                    class="font-mono text-[10px] font-semibold text-indigo-600 underline decoration-dotted hover:text-indigo-700"
                    :title="deployment.argo_revision"
                  >{{ revisionLabel(deployment.argo_revision) }}</a>
                  <p
                    v-else
                    class="font-mono text-[10px] font-semibold text-slate-700"
                    :title="deployment.argo_revision"
                  >{{ revisionLabel(deployment.argo_revision || deployment.version) }}</p>
                  <p class="max-w-[240px] truncate text-[10px] text-slate-500" :title="deployment.source_repo_url">
                    {{ manifestLabel(deployment) }}
                  </p>
                  <p
                    v-if="isDrifted(deployment) && deployment.target_revision && deployment.target_revision !== deployment.argo_revision"
                    class="text-[10px] font-semibold text-amber-700"
                  >Target {{ revisionLabel(deployment.target_revision) }}</p>
                </div>
              </td>
              <td class="px-3 py-3">
                <p class="text-[10px] text-slate-600">{{ deployment.build_id ? shortId(deployment.build_id) : 'No build' }}</p>
                <p class="text-[10px] text-slate-600">{{ releaseLabel(deployment.release_id) }}</p>
              </td>
              <td class="px-3 py-3">
                <StatusPill :status="deployment.sync_status" />
                <p v-if="isDrifted(deployment)" class="mt-1 max-w-[180px] truncate text-[10px] font-semibold text-amber-700" :title="driftMessage(deployment)">
                  Drift detected
                </p>
              </td>
              <td class="px-3 py-3">
                <StatusPill :status="deployment.health_status" />
                <p v-if="deploymentHealthMessage(deployment)" class="mt-1 max-w-[220px] truncate text-[10px] text-slate-600" :title="deploymentHealthMessage(deployment)">
                  {{ deploymentHealthMessage(deployment) }}
                </p>
                <p v-else-if="latestHealth(deployment.id)" class="mt-1 text-[10px] text-slate-600">
                  {{ latestHealth(deployment.id)?.status }}
                </p>
              </td>
              <td class="px-5 py-3">
                <div class="flex flex-wrap items-center gap-1">
                  <button
                    v-if="canRollback"
                    type="button"
                    class="btn-ghost text-[10px]"
                    data-testid="deployment-rollback"
                    @click="governanceRef?.openRollback(deployment)"
                  >
                    Rollback
                  </button>
                  <button
                    type="button"
                    class="btn-ghost text-[10px]"
                    data-testid="deployment-evidence"
                    @click="openEvidence(deployment)"
                  >
                    <AppIcon name="external" :size="12" /> Open
                  </button>
                </div>
                <p class="mt-1 text-[10px] text-slate-600">
                  {{ timeAgo(deployment.last_observed_at ?? deployment.updated_at) }}
                </p>
              </td>
            </tr>
          </tbody>
        </table>
      </div>
      <div v-else class="p-5">
        <EmptyState icon="rocket" compact title="No deployments observed" />
      </div>
    </section>

    <!-- Repository modal -->
    <BaseModal v-model="repoModal" title="Link repository" max-width="md" :persistent="repoBusy">
      <div class="space-y-4">
        <div>
          <label class="field-label" for="repo-name">Name</label>
          <input id="repo-name" v-model="repoForm.name" data-autofocus class="field-input" placeholder="spm-platform" />
        </div>
        <div class="grid gap-4 sm:grid-cols-2">
          <div>
            <label class="field-label" for="repo-provider">Provider</label>
            <select id="repo-provider" v-model="repoForm.provider" class="field-input">
              <option value="gitea">Gitea</option>
              <option value="github">GitHub</option>
              <option value="gitlab">GitLab</option>
              <option value="generic">Generic Git</option>
            </select>
          </div>
          <div>
            <label class="field-label" for="repo-branch">Default branch</label>
            <input id="repo-branch" v-model="repoForm.default_branch" class="field-input" />
          </div>
        </div>
        <div>
          <label class="field-label" for="repo-url">Repository URL</label>
          <input id="repo-url" v-model="repoForm.url" class="field-input" placeholder="Internal clone URL or provider URL" />
        </div>
        <div>
          <label class="field-label" for="repo-external">External ID</label>
          <input id="repo-external" v-model="repoForm.external_id" class="field-input" placeholder="Optional provider ID" />
        </div>
        <p v-if="repoError" class="rounded-lg bg-red-50 px-3 py-2 text-xs text-red-700">{{ repoError }}</p>
      </div>
      <template #footer>
        <button type="button" class="btn-secondary" :disabled="repoBusy" @click="repoModal = false">Cancel</button>
        <button type="button" class="btn-primary" :disabled="repoBusy" @click="saveRepo">
          <AppIcon v-if="repoBusy" name="loader" :size="14" class="animate-spin" /> Link repository
        </button>
      </template>
    </BaseModal>

    <!-- Branch modal -->
    <BaseModal v-model="branchModal" title="Link branch" max-width="md" :persistent="branchBusy">
      <div class="space-y-4">
        <div>
          <label class="field-label" for="new-branch-repo">Repository</label>
          <select id="new-branch-repo" v-model="branchForm.repository_id" class="field-input">
            <option value="">Select a repository</option>
            <option v-for="repository in repositories" :key="repository.id" :value="repository.id">{{ repository.name }}</option>
          </select>
        </div>
        <div>
          <label class="field-label" for="new-branch-item">Work item</label>
          <select id="new-branch-item" v-model="branchForm.work_item_id" class="field-input">
            <option value="">Select a work item</option>
            <option v-for="item in workItems" :key="item.id" :value="item.id">{{ item.key }} - {{ item.title }}</option>
          </select>
        </div>
        <div>
          <label class="field-label" for="new-branch-name">Branch name</label>
          <input id="new-branch-name" v-model="branchForm.name" class="field-input font-mono text-xs" placeholder="feature/SPM-12-checkout" />
        </div>
        <p v-if="branchError" class="rounded-lg bg-red-50 px-3 py-2 text-xs text-red-700">{{ branchError }}</p>
      </div>
      <template #footer>
        <button type="button" class="btn-secondary" :disabled="branchBusy" @click="branchModal = false">Cancel</button>
        <button type="button" class="btn-primary" :disabled="branchBusy" @click="saveBranch">
          <AppIcon v-if="branchBusy" name="loader" :size="14" class="animate-spin" /> Link branch
        </button>
      </template>
    </BaseModal>

    <!-- Pull request modal -->
    <BaseModal v-model="prModal" title="Open pull request" max-width="lg" :persistent="prBusy">
      <div class="space-y-4">
        <div class="grid gap-4 sm:grid-cols-2">
          <div>
            <label class="field-label" for="pr-repo">Repository</label>
            <select id="pr-repo" v-model="prForm.repository_id" class="field-input">
              <option value="">Select a repository</option>
              <option v-for="repository in repositories" :key="repository.id" :value="repository.id">{{ repository.name }}</option>
            </select>
          </div>
          <div>
            <label class="field-label" for="pr-item">Work item</label>
            <select id="pr-item" v-model="prForm.work_item_id" class="field-input">
              <option value="">Select a work item</option>
              <option v-for="item in workItems" :key="item.id" :value="item.id">{{ item.key }} - {{ item.title }}</option>
            </select>
          </div>
        </div>
        <div>
          <label class="field-label" for="pr-title">Title</label>
          <input id="pr-title" v-model="prForm.title" data-autofocus class="field-input" placeholder="Implement one-tap payment" />
        </div>
        <div>
          <label class="field-label" for="pr-description">Description</label>
          <textarea id="pr-description" v-model="prForm.description" rows="2" class="field-input" />
        </div>
        <div class="grid gap-4 sm:grid-cols-2">
          <div>
            <label class="field-label" for="pr-source">Source branch</label>
            <select id="pr-source" v-model="prForm.source_branch_id" class="field-input">
              <option value="">Select a linked branch</option>
              <option v-for="branch in availablePrBranches" :key="branch.id" :value="branch.id">{{ branch.name }} ({{ workItemKey(branch.work_item_id) }})</option>
            </select>
            <p v-if="!availablePrBranches.length" class="mt-1 text-[11px] text-amber-700">Create a branch for the selected work item first.</p>
          </div>
          <div>
            <label class="field-label" for="pr-target">Target branch</label>
            <input id="pr-target" v-model="prForm.target_branch" class="field-input" />
          </div>
        </div>
        <p v-if="prError" class="rounded-lg bg-red-50 px-3 py-2 text-xs text-red-700">{{ prError }}</p>
      </div>
      <template #footer>
        <button type="button" class="btn-secondary" :disabled="prBusy" @click="prModal = false">Cancel</button>
        <button type="button" class="btn-primary" :disabled="prBusy" @click="savePr">
          <AppIcon v-if="prBusy" name="loader" :size="14" class="animate-spin" /> Open PR
        </button>
      </template>
    </BaseModal>

    <!-- Merge modal -->
    <BaseModal v-model="mergeOpen" title="Merge pull request" :description="mergePrTarget ? `#${mergePrTarget.number} ${mergePrTarget.title}` : ''" max-width="md" :persistent="mergeBusy">
      <div class="space-y-4">
        <div v-if="mergeBoxLoading" class="text-xs text-slate-500" role="status" data-testid="merge-box-loading">
          Checking merge policy…
        </div>
        <div v-else-if="mergeBoxError" class="rounded-lg bg-red-50 px-3 py-2 text-xs text-red-700" role="alert" data-testid="merge-box-error">
          Merge policy could not be loaded: {{ mergeBoxError }}
        </div>
        <template v-else-if="mergeBox">
          <div
            class="rounded-xl border p-3"
            :class="mergeBox.blocked ? 'border-amber-200 bg-amber-50' : 'border-emerald-200 bg-emerald-50'"
            data-testid="merge-box-summary"
          >
            <p class="text-xs font-semibold uppercase tracking-wide" :class="mergeBox.blocked ? 'text-amber-900' : 'text-emerald-900'">
              {{ mergeBox.blocked ? 'Merge blocked' : 'Ready to merge' }}
            </p>
            <ul v-if="mergeBox.blocked && mergeBox.reasons.length" class="mt-1 list-disc space-y-0.5 pl-4 text-xs text-amber-950" data-testid="merge-box-reasons">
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
              <label class="field-label" for="delivery-merge-method">Merge method</label>
              <select id="delivery-merge-method" v-model="mergeMethod" class="field-input" data-testid="merge-method-select">
                <option v-for="method in mergeAllowedMethods" :key="method" :value="method">{{ mergeMethodLabel(method) }}</option>
              </select>
            </div>
            <div>
              <span class="field-label">Source branch</span>
              <label class="flex items-center gap-2 text-xs text-slate-600">
                <input v-model="mergeDeleteBranch" type="checkbox" class="h-4 w-4 rounded border-slate-300 text-indigo-600 focus:ring-indigo-500" data-testid="merge-delete-branch" />
                Delete branch after merge
              </label>
            </div>
          </div>
          <div>
            <label class="field-label" for="delivery-merge-message">Commit message (optional)</label>
            <input id="delivery-merge-message" v-model="mergeCommitMessage" class="field-input" placeholder="Merge commit message" />
          </div>
          <p v-if="mergeBlockedReason" class="text-xs font-medium text-amber-800" data-testid="merge-blocked-reason">
            Merge disabled: {{ mergeBlockedReason }}
          </p>
        </template>
        <p v-if="mergeError" class="rounded-lg bg-red-50 px-3 py-2 text-xs text-red-700" role="alert" data-testid="merge-error">{{ mergeError }}</p>
      </div>
      <template #footer>
        <button type="button" class="btn-secondary" :disabled="mergeBusy" @click="mergeOpen = false">Cancel</button>
        <button
          type="button"
          class="btn-primary"
          :disabled="mergeConfirmDisabled"
          :title="mergeDisabledTitle"
          data-testid="merge-confirm"
          @click="confirmMerge"
        >
          <AppIcon v-if="mergeBusy" name="loader" :size="14" class="animate-spin" /> Merge in Gitea
        </button>
      </template>
    </BaseModal>

    <!-- Environment modal -->
    <BaseModal v-model="envModal" title="Add environment" max-width="md" :persistent="envBusy">
      <div class="space-y-4">
        <div class="grid gap-4 sm:grid-cols-2">
          <div>
            <label class="field-label" for="env-name">Name</label>
            <input id="env-name" v-model="envForm.name" data-autofocus class="field-input" placeholder="staging" />
          </div>
          <div>
            <label class="field-label" for="env-type">Type</label>
            <select id="env-type" v-model="envForm.type" class="field-input">
              <option value="development">Development</option>
              <option value="staging">Staging</option>
              <option value="production">Production</option>
              <option value="custom">Custom</option>
            </select>
          </div>
        </div>
        <div>
          <label class="field-label" for="env-url">URL</label>
          <input id="env-url" v-model="envForm.url" class="field-input" placeholder="https://staging.example.com" />
        </div>
        <div>
          <label class="field-label" for="env-health">Health check URL</label>
          <input id="env-health" v-model="envForm.health_check_url" class="field-input" placeholder="https://staging.example.com/health" />
        </div>
        <div class="grid gap-4 sm:grid-cols-2">
          <div>
            <label class="field-label" for="env-strategy">Deploy strategy</label>
            <select id="env-strategy" v-model="envForm.deploy_strategy" class="field-input">
              <option value="rolling">Rolling</option>
              <option value="blue_green">Blue / green</option>
              <option value="canary">Canary</option>
              <option value="recreate">Recreate</option>
            </select>
          </div>
          <div>
            <label class="field-label" for="env-position">Position</label>
            <input id="env-position" v-model="envForm.position" type="number" min="0" class="field-input" />
          </div>
        </div>
        <label class="flex items-center gap-2 text-xs text-slate-600">
          <input v-model="envForm.requires_approval" type="checkbox" class="h-4 w-4 rounded border-slate-300 text-indigo-600 focus:ring-indigo-500" />
          Requires approval before deployment
        </label>
        <p v-if="envError" class="rounded-lg bg-red-50 px-3 py-2 text-xs text-red-700">{{ envError }}</p>
      </div>
      <template #footer>
        <button type="button" class="btn-secondary" :disabled="envBusy" @click="envModal = false">Cancel</button>
        <button type="button" class="btn-primary" :disabled="envBusy" @click="saveEnvironment">
          <AppIcon v-if="envBusy" name="loader" :size="14" class="animate-spin" /> Add environment
        </button>
      </template>
    </BaseModal>

    <!-- Release modal -->
    <BaseModal v-model="releaseModal" :title="releaseEditingId ? 'Edit release' : 'Plan release'" max-width="md" :persistent="releaseBusy">
      <div class="space-y-4">
        <div class="grid gap-4 sm:grid-cols-2">
          <div>
            <label class="field-label" for="release-name">Name</label>
            <input id="release-name" v-model="releaseForm.name" data-autofocus class="field-input" placeholder="Summer checkout" />
          </div>
          <div>
            <label class="field-label" for="release-version">Version</label>
            <input id="release-version" v-model="releaseForm.version" class="field-input" placeholder="1.4.0" />
          </div>
        </div>
        <div class="grid gap-4 sm:grid-cols-2">
          <div>
            <label class="field-label" for="release-date">Planned date</label>
            <input id="release-date" v-model="releaseForm.planned_at" type="date" class="field-input" />
          </div>
          <div>
            <label class="field-label" for="release-milestone">Milestone</label>
            <input id="release-milestone" v-model="releaseForm.milestone_at" type="date" class="field-input" />
          </div>
        </div>
        <p class="rounded-lg bg-slate-50 px-3 py-2 text-xs text-slate-600">
          Releases start as planned. Use Start progress, Sign off, Freeze and Mark released on the release
          card so readiness, scope freeze and audit evidence are enforced together.
        </p>
        <div>
          <label class="field-label" for="release-notes">Notes</label>
          <textarea id="release-notes" v-model="releaseForm.notes" rows="3" class="field-input" />
        </div>
        <p v-if="releaseError" class="rounded-lg bg-red-50 px-3 py-2 text-xs text-red-700">{{ releaseError }}</p>
      </div>
      <template #footer>
        <button type="button" class="btn-secondary" :disabled="releaseBusy" @click="releaseModal = false">Cancel</button>
        <button type="button" class="btn-primary" :disabled="releaseBusy" @click="saveRelease">
          <AppIcon v-if="releaseBusy" name="loader" :size="14" class="animate-spin" /> {{ releaseEditingId ? 'Save release' : 'Plan release' }}
        </button>
      </template>
    </BaseModal>

    <!-- Release freeze modal -->
    <BaseModal v-model="freezeModal" title="Freeze release scope" max-width="md" :persistent="freezeBusy">
      <div class="space-y-3">
        <p class="text-sm text-slate-700">
          While {{ releases.find((release) => release.id === freezeTargetId)?.version ?? 'the release' }} is frozen,
          moving work items, features or epics into or out of it requires a recorded scope exception.
        </p>
        <div>
          <label class="field-label" for="freeze-reason">Reason</label>
          <textarea id="freeze-reason" v-model="freezeReason" rows="3" class="field-input" data-autofocus placeholder="Release candidate is in verification" />
        </div>
        <p v-if="freezeError" class="rounded-lg bg-red-50 px-3 py-2 text-xs text-red-700">{{ freezeError }}</p>
      </div>
      <template #footer>
        <button type="button" class="btn-secondary" :disabled="freezeBusy" @click="freezeModal = false">Cancel</button>
        <button type="button" class="btn-primary" :disabled="freezeBusy" @click="confirmFreeze">
          <AppIcon v-if="freezeBusy" name="loader" :size="14" class="animate-spin" /> Freeze release
        </button>
      </template>
    </BaseModal>

    <!-- Release sign-off modal -->
    <BaseModal v-model="signOffModal" title="Release sign-off" max-width="lg" :persistent="signOffBusy">
      <div class="space-y-4">
        <p class="text-sm text-slate-700">
          Sign-off records who approved {{ signOffTarget?.version ?? 'the release' }}, when, and a SHA-256 digest
          of the evidence in the audit trail. Readiness gates must pass first.
        </p>
        <div v-if="signOffLoading" class="text-xs text-slate-600">Evaluating readiness…</div>
        <div v-else-if="signOffReadiness" class="rounded-xl border border-slate-200 p-4">
          <div class="flex items-center justify-between gap-2">
            <p class="text-sm font-semibold text-slate-800">Readiness {{ signOffReadiness.score }}%</p>
            <span
              class="rounded-full px-2 py-0.5 text-[10px] font-semibold"
              :class="signOffReadiness.ready ? 'bg-emerald-50 text-emerald-700' : 'bg-amber-50 text-amber-700'"
            >
              {{ signOffReadiness.ready ? 'Ready' : 'Blocked' }}
            </span>
          </div>
          <ul class="mt-3 space-y-1.5 text-xs">
            <li v-for="gate in signOffReadiness.gates" :key="gate.key" class="flex items-start gap-2">
              <span
                class="mt-1 h-2 w-2 flex-none rounded-full"
                :class="gate.status === 'pass' ? 'bg-emerald-500' : gate.status === 'warn' ? 'bg-amber-500' : 'bg-red-500'"
              />
              <span class="text-slate-600"><span class="font-semibold text-slate-800">{{ gate.label }}:</span> {{ gate.detail }}</span>
            </li>
          </ul>
        </div>
        <div>
          <label class="field-label" for="sign-off-evidence">Evidence</label>
          <textarea
            id="sign-off-evidence"
            v-model="signOffEvidence"
            rows="4"
            class="field-input"
            placeholder="QA sign-off on build 1234; regression suite green; no open critical bugs"
          />
          <p class="mt-1 text-[11px] text-slate-600">At least 10 characters. The audit trail stores only the digest.</p>
        </div>
        <p v-if="signOffTarget?.signed_off_at" class="text-[11px] text-slate-600">
          Current sign-off: {{ formatDateTime(signOffTarget.signed_off_at) }}
        </p>
        <p v-if="signOffError" class="rounded-lg bg-red-50 px-3 py-2 text-xs text-red-700">{{ signOffError }}</p>
      </div>
      <template #footer>
        <button type="button" class="btn-secondary" :disabled="signOffBusy" @click="signOffModal = false">Cancel</button>
        <button
          type="button"
          class="btn-primary"
          :disabled="signOffBusy || signOffLoading || (signOffReadiness != null && !signOffReadiness.ready)"
          @click="confirmSignOff"
        >
          <AppIcon v-if="signOffBusy" name="loader" :size="14" class="animate-spin" /> Record sign-off
        </button>
      </template>
    </BaseModal>

    <!-- Release scope exceptions modal -->
    <BaseModal v-model="exceptionsModal" title="Release scope exceptions" max-width="lg" :persistent="exceptionsBusy">
      <div class="space-y-4">
        <p class="text-sm text-slate-700">
          Exceptions authorize moving scope into or out of
          {{ exceptionsTarget?.version ?? 'the release' }} while it is frozen. Omit the entity to authorize
          a whole type.
        </p>
        <div v-if="exceptionsBusy && !exceptions.length" class="text-xs text-slate-600">Loading exceptions…</div>
        <ul v-else-if="exceptions.length" class="max-h-44 space-y-2 overflow-y-auto" tabindex="0">
          <li v-for="exception in exceptions" :key="exception.id" class="rounded-lg border border-slate-200 px-3 py-2 text-xs">
            <p class="font-semibold text-slate-800">
              {{ exception.entity_type.replace('_', ' ') }}
              <span v-if="exception.entity_id" class="font-normal text-slate-600"> · {{ exception.entity_id }}</span>
              <span v-else class="font-normal text-slate-600"> · all</span>
            </p>
            <p class="mt-1 text-slate-600">{{ exception.reason }}</p>
            <p class="mt-1 text-[10px] text-slate-600">{{ formatDateTime(exception.created_at) }}</p>
          </li>
        </ul>
        <p v-else class="text-xs text-slate-600">No exceptions recorded.</p>
        <div class="grid gap-3 sm:grid-cols-2">
          <div>
            <label class="field-label" for="exception-type">Scope type</label>
            <select
              id="exception-type"
              v-model="exceptionType"
              class="field-input"
              @change="exceptionEntityId = ''"
            >
              <option value="work_item">Work item</option>
              <option value="feature">Feature</option>
              <option value="epic">Epic</option>
            </select>
          </div>
          <div>
            <label class="field-label" for="exception-entity">Entity</label>
            <select id="exception-entity" v-model="exceptionEntityId" class="field-input">
              <option value="">Any {{ exceptionType.replace('_', ' ') }}</option>
              <option v-for="option in exceptionOptions" :key="option.id" :value="option.id">{{ option.label }}</option>
            </select>
          </div>
        </div>
        <div>
          <label class="field-label" for="exception-reason">Reason</label>
          <input id="exception-reason" v-model="exceptionReason" class="field-input" placeholder="Approved critical bug fix" />
        </div>
        <p v-if="exceptionsError" class="rounded-lg bg-red-50 px-3 py-2 text-xs text-red-700">{{ exceptionsError }}</p>
      </div>
      <template #footer>
        <button type="button" class="btn-secondary" :disabled="exceptionsBusy" @click="exceptionsModal = false">Close</button>
        <button type="button" class="btn-primary" :disabled="exceptionsBusy" @click="addException">
          <AppIcon v-if="exceptionsBusy" name="loader" :size="14" class="animate-spin" /> Add exception
        </button>
      </template>
    </BaseModal>

    <!-- Delivery policy modal -->
    <BaseModal v-model="settingsModal" title="Merge policy" max-width="lg" :persistent="settingsBusy">
      <div class="space-y-4">
        <div class="rounded-xl border border-slate-200 p-4">
          <p class="text-sm font-semibold text-slate-800">Merge gates</p>
          <div class="mt-3 space-y-2.5">
            <label class="flex items-start gap-3 text-xs text-slate-600">
              <input v-model="settingsForm.merge_policy.require_linked_work_item" type="checkbox" class="mt-0.5 h-4 w-4 rounded border-slate-300 text-indigo-600 focus:ring-indigo-500" />
              <span><span class="font-semibold text-slate-800">Require a linked work item.</span> A pull request without a story, task or bug cannot be merged.</span>
            </label>
            <label class="flex items-start gap-3 text-xs text-slate-600">
              <input v-model="settingsForm.merge_policy.require_approved_review" type="checkbox" class="mt-0.5 h-4 w-4 rounded border-slate-300 text-indigo-600 focus:ring-indigo-500" />
              <span><span class="font-semibold text-slate-800">Require an approved review.</span> The review status must be approved before merge.</span>
            </label>
            <label class="flex items-start gap-3 text-xs text-slate-600">
              <input v-model="settingsForm.merge_policy.require_passing_checks" type="checkbox" class="mt-0.5 h-4 w-4 rounded border-slate-300 text-indigo-600 focus:ring-indigo-500" />
              <span><span class="font-semibold text-slate-800">Require passing CI.</span> A successful Gitea Actions run for the source branch is mandatory.</span>
            </label>
            <label class="flex items-start gap-3 text-xs text-slate-600">
              <input v-model="settingsForm.merge_policy.require_codeowners" type="checkbox" class="mt-0.5 h-4 w-4 rounded border-slate-300 text-indigo-600 focus:ring-indigo-500" data-testid="merge-policy-codeowners" />
              <span><span class="font-semibold text-slate-800">Require CODEOWNERS approval.</span> Every changed path with a matching owner rule needs a current-head approval from that user or review team.</span>
            </label>
            <label class="flex items-start gap-3 text-xs text-slate-600">
              <input v-model="settingsForm.merge_policy.allow_self_approval" type="checkbox" class="mt-0.5 h-4 w-4 rounded border-slate-300 text-indigo-600 focus:ring-indigo-500" />
              <span><span class="font-semibold text-slate-800">Allow self-approval.</span> Off by default so a pull request author cannot approve their own change.</span>
            </label>
            <label class="flex items-center gap-3 text-xs text-slate-600">
              <span class="font-semibold text-slate-800">Required approvals</span>
              <input v-model.number="settingsForm.merge_policy.required_approvals" type="number" min="0" max="20" class="field-input w-20 py-1 text-xs" aria-label="Required approvals" />
              <span class="text-slate-500">Distinct non-author approvals on the current head.</span>
            </label>
          </div>
        </div>
        <div class="rounded-xl border border-slate-200 p-4">
          <p class="text-sm font-semibold text-slate-800">Merge methods</p>
          <div class="mt-3 flex flex-wrap gap-4">
            <label v-for="method in MERGE_METHODS" :key="method" class="flex items-center gap-2 text-xs text-slate-600">
              <input
                type="checkbox"
                class="h-4 w-4 rounded border-slate-300 text-indigo-600 focus:ring-indigo-500"
                :checked="isMergeMethodAllowed(method)"
                :disabled="isOnlyAllowedMethod(method)"
                :data-testid="`merge-policy-method-${method}`"
                @change="toggleAllowedMergeMethod(method)"
              />
              <span class="font-semibold text-slate-800">{{ mergeMethodLabel(method) }}</span>
            </label>
          </div>
          <div class="mt-3 max-w-xs">
            <label class="field-label" for="merge-policy-default-method">Default merge method</label>
            <select
              id="merge-policy-default-method"
              v-model="settingsForm.merge_policy.default_merge_method"
              class="field-input py-1.5 text-xs"
              data-testid="merge-policy-default-method"
            >
              <option
                v-for="method in settingsForm.merge_policy.allowed_merge_methods ?? []"
                :key="method"
                :value="method"
              >
                {{ mergeMethodLabel(method) }}
              </option>
            </select>
          </div>
          <div class="mt-3 space-y-2.5">
            <label class="flex items-start gap-3 text-xs text-slate-600">
              <input v-model="settingsForm.merge_policy.require_branch_up_to_date" type="checkbox" class="mt-0.5 h-4 w-4 rounded border-slate-300 text-indigo-600 focus:ring-indigo-500" data-testid="merge-policy-up-to-date" />
              <span><span class="font-semibold text-slate-800">Require branch up to date.</span> Block merge until the source branch contains the target branch head; unknown comparisons fail closed.</span>
            </label>
            <label class="flex items-start gap-3 text-xs text-slate-600">
              <input v-model="settingsForm.merge_policy.delete_branch_on_merge" type="checkbox" class="mt-0.5 h-4 w-4 rounded border-slate-300 text-indigo-600 focus:ring-indigo-500" data-testid="merge-policy-delete-branch" />
              <span><span class="font-semibold text-slate-800">Delete branch on merge.</span> Remove the source branch after a successful merge unless the merge request overrides it.</span>
            </label>
          </div>
        </div>
        <div class="rounded-xl border border-slate-200 p-4">
          <p class="text-sm font-semibold text-slate-800">Test automation</p>
          <label class="mt-3 flex flex-wrap items-center gap-3 text-xs text-slate-600">
            <span class="font-semibold text-slate-800">Flaky detection window</span>
            <input
              v-model.number="settingsForm.flaky_window_runs"
              type="number"
              min="2"
              max="100"
              class="field-input w-20 py-1 text-xs"
              aria-label="Flaky detection window in runs"
              data-testid="flaky-window-runs"
            />
            <span class="text-slate-500">Recent pass/fail executions inspected before a case is flagged flaky (2-100).</span>
          </label>
        </div>
        <p v-if="settingsError" class="rounded-lg bg-red-50 px-3 py-2 text-xs text-red-700">{{ settingsError }}</p>
      </div>
      <template #footer>
        <button type="button" class="btn-secondary" :disabled="settingsBusy" @click="settingsModal = false">Cancel</button>
        <button type="button" class="btn-primary" :disabled="settingsBusy" @click="saveSettings">
          <AppIcon v-if="settingsBusy" name="loader" :size="14" class="animate-spin" /> Save policy
        </button>
      </template>
    </BaseModal>

    <!-- Webhook integration modal -->
    <BaseModal v-model="webhookOpen" title="Inbound webhook" :description="webhookRepo?.name || ''" max-width="lg">
      <div v-if="webhookRepo" class="space-y-4">
        <div>
          <p class="field-label">Payload URL</p>
          <code class="block break-all rounded-lg border border-slate-200 bg-slate-50 px-3 py-2 font-mono text-[11px] text-slate-700">{{ webhookRepo.webhook_url || 'No webhook URL recorded' }}</code>
        </div>
        <div>
          <p class="field-label">Secret token</p>
          <code class="block break-all rounded-lg border border-slate-200 bg-slate-50 px-3 py-2 font-mono text-[11px] text-slate-700">{{ webhookRepo.webhook_token || 'No token recorded' }}</code>
        </div>
        <p v-if="webhookCopied" class="text-xs font-semibold text-emerald-700">Copied to clipboard.</p>
      </div>
      <template #footer>
        <button type="button" class="btn-secondary" @click="webhookOpen = false">Close</button>
        <button type="button" class="btn-primary" @click="copyWebhook">
          <AppIcon name="link" :size="14" /> Copy configuration
        </button>
      </template>
    </BaseModal>

    <!-- Deployment evidence modal. Every field is provider evidence; there is no edit action. -->
    <BaseModal
      v-model="evidenceOpen"
      :title="evidenceDeployment ? `Deployment evidence · ${evidenceDeployment.argo_app || 'Argo CD'}` : 'Deployment evidence'"
      max-width="lg"
    >
      <div v-if="evidenceDeployment" class="space-y-4">
        <div class="grid gap-3 sm:grid-cols-2">
          <div class="rounded-xl border border-slate-200 p-3">
            <p class="text-[10px] font-semibold uppercase tracking-wide text-slate-500">Environment</p>
            <p class="mt-1 text-sm font-semibold capitalize text-slate-900">{{ environmentName(evidenceDeployment.environment_id) }}</p>
            <div class="mt-2 flex flex-wrap gap-1">
              <StatusPill :status="evidenceDeployment.sync_status" />
              <StatusPill :status="evidenceDeployment.health_status" />
              <StatusPill :status="evidenceDeployment.status" />
            </div>
          </div>
          <div class="rounded-xl border border-slate-200 p-3">
            <p class="text-[10px] font-semibold uppercase tracking-wide text-slate-500">Manifest source</p>
            <p class="mt-1 break-all font-mono text-xs font-semibold text-slate-800">{{ manifestLabel(evidenceDeployment) }}</p>
            <p class="mt-1 break-all text-[10px] text-slate-500">{{ evidenceDeployment.source_repo_url || 'Repository URL not reported' }}</p>
          </div>
          <div class="rounded-xl border border-slate-200 p-3">
            <p class="text-[10px] font-semibold uppercase tracking-wide text-slate-500">Live revision</p>
            <a
              v-if="revisionHref(evidenceDeployment.argo_revision)"
              :href="revisionHref(evidenceDeployment.argo_revision)"
              class="mt-1 block break-all font-mono text-xs font-semibold text-indigo-600 underline decoration-dotted hover:text-indigo-700"
            >{{ evidenceDeployment.argo_revision }}</a>
            <p v-else class="mt-1 break-all font-mono text-xs font-semibold text-slate-800">{{ evidenceDeployment.argo_revision || '-' }}</p>
            <p v-if="evidenceDeployment.target_revision" class="mt-1 text-[10px] text-slate-500">
              Target <span class="font-mono text-amber-700">{{ evidenceDeployment.target_revision }}</span>
            </p>
          </div>
          <div class="rounded-xl border border-slate-200 p-3">
            <p class="text-[10px] font-semibold uppercase tracking-wide text-slate-500">Last observed</p>
            <p class="mt-1 text-xs font-semibold text-slate-800">{{ formatDateTime(evidenceDeployment.last_observed_at ?? evidenceDeployment.updated_at) }}</p>
            <p class="mt-1 text-[10px] text-slate-500">{{ observedViaLabel(evidenceDeployment.observed_via) }} · {{ statusLabel(evidenceDeployment.status) }}</p>
          </div>
        </div>

        <div v-if="deploymentImages(evidenceDeployment).length">
          <p class="field-label">Images</p>
          <ul class="mt-1 space-y-1">
            <li
              v-for="image in deploymentImages(evidenceDeployment)"
              :key="image"
              class="break-all rounded-lg bg-slate-50 px-3 py-1.5 font-mono text-[11px] text-slate-700"
            >{{ image }}</li>
          </ul>
        </div>

        <div v-if="driftResources(evidenceDeployment).length">
          <p class="field-label">Drift evidence</p>
          <ul class="mt-1 divide-y divide-amber-100 rounded-xl border border-amber-200 bg-amber-50/60">
            <li v-for="(resource, index) in driftResources(evidenceDeployment)" :key="`${resource.kind}-${resource.namespace}-${resource.name}-${index}`" class="px-3 py-2">
              <p class="text-xs font-semibold text-amber-900">
                {{ resource.kind || 'Resource' }} {{ resource.namespace ? `${resource.namespace}/` : '' }}{{ resource.name || '' }}
              </p>
              <p class="mt-0.5 text-[10px] text-amber-800">
                {{ resource.status || 'Unknown' }} / {{ resource.health?.status || 'Unknown' }}
                <span v-if="resource.health?.message || resource.message">— {{ resource.health?.message || resource.message }}</span>
              </p>
            </li>
          </ul>
        </div>

        <div v-if="deploymentProviderMessage(evidenceDeployment)">
          <p class="field-label">Provider message</p>
          <p class="mt-1 rounded-lg bg-slate-50 px-3 py-2 text-xs text-slate-700">{{ deploymentProviderMessage(evidenceDeployment) }}</p>
        </div>

        <div>
          <p class="field-label">Sync history</p>
          <ol v-if="evidenceDeployment.syncs.length" class="mt-1 space-y-2">
            <li
              v-for="sync in evidenceDeployment.syncs"
              :key="sync.id"
              class="flex flex-wrap items-center gap-2 rounded-lg border border-slate-200 px-3 py-2 text-[11px]"
            >
              <span class="font-semibold text-slate-700">{{ formatDateTime(sync.observed_at) }}</span>
              <StatusPill :status="sync.sync_status" />
              <StatusPill :status="sync.health_status" />
              <span class="font-mono text-slate-600" :title="sync.revision">{{ revisionLabel(sync.revision) }}</span>
              <span v-if="sync.target_revision && sync.target_revision !== sync.revision" class="text-amber-700">
                target {{ revisionLabel(sync.target_revision) }}
              </span>
              <span class="ml-auto text-slate-500">{{ observedViaLabel(sync.observed_via) }}</span>
            </li>
          </ol>
          <p v-else class="mt-1 text-xs text-slate-600">No state transitions observed yet.</p>
        </div>
      </div>
      <p v-else class="text-sm text-slate-600">This observation is no longer in the workspace.</p>
      <template #footer>
        <button type="button" class="btn-secondary" @click="evidenceOpen = false">Close</button>
      </template>
    </BaseModal>

    <!-- Per-environment deployment history. Revisions are immutable Argo observations. -->
    <BaseModal
      v-model="historyOpen"
      :title="historyEnvironment ? `${historyEnvironment.name} deployment history` : 'Deployment history'"
      max-width="lg"
    >
      <div v-if="historyEnvironment" class="space-y-4">
        <p class="text-xs text-slate-600">
          Every row is an Argo CD observation with the exact live revision, manifest source and provider status.
        </p>
        <ol v-if="historyDeployments.length" class="divide-y divide-slate-100 rounded-xl border border-slate-200">
          <li v-for="deployment in historyDeployments" :key="deployment.id" class="flex flex-wrap items-center gap-3 px-4 py-3">
            <div class="min-w-0 flex-1">
              <p class="font-mono text-xs font-semibold text-slate-800" :title="deployment.argo_revision">{{ revisionLabel(deployment.argo_revision) }}</p>
              <p class="mt-0.5 text-[10px] text-slate-600">{{ manifestLabel(deployment) }}</p>
              <p class="mt-0.5 text-[10px] text-slate-500">
                {{ formatDateTime(deployment.last_observed_at ?? deployment.updated_at) }} · {{ observedViaLabel(deployment.observed_via) }}
              </p>
            </div>
            <StatusPill :status="deployment.sync_status" />
            <StatusPill :status="deployment.health_status" />
            <button type="button" class="btn-ghost text-[10px]" @click="openEvidenceFromHistory(deployment)">Evidence</button>
          </li>
        </ol>
        <EmptyState v-else compact title="No deployments observed" />
      </div>
      <template #footer>
        <button type="button" class="btn-secondary" @click="historyOpen = false">Close</button>
      </template>
    </BaseModal>
  </div>
</template>
