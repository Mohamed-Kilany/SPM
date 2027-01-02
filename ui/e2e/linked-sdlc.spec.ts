import { expect, test, type APIRequestContext, type Locator, type Page } from '@playwright/test'
import fs from 'node:fs'
import path from 'node:path'
import { expectPageAccessible } from './support/axe'

const RUN = Date.now().toString(36)
const PROJECT_NAME = `E2E SDLC ${RUN}`
const PRD_TITLE = `Traceable checkout requirement ${RUN}`
const EPIC_TITLE = `Checkout delivery epic ${RUN}`
const FEATURE_TITLE = `One-tap checkout ${RUN}`
const STORY_TITLE = `Checkout as a returning customer ${RUN}`
const TASK_TITLE = `Implement one-tap payment ${RUN}`
const SUBTASK_TITLE = `Add payment intent contract ${RUN}`
const CASE_TITLE = `Guest checkout with saved card ${RUN}`
const PLAN_NAME = `Release test plan ${RUN}`
const SUITE_NAME = `Checkout smoke ${RUN}`
const RUN_NAME = `Release regression ${RUN}`
const BUG_TITLE = `Saved card checkout returns 500 ${RUN}`
const RELEASE_NAME = `Checkout release ${RUN}`
const RELEASE_VERSION = `1.${new Date().getUTCFullYear() % 100}.0`
const SPRINT_NAME = `Sprint ${RUN}`
function isoDate(offsetDays: number): string {
  const date = new Date()
  date.setUTCDate(date.getUTCDate() + offsetDays)
  return date.toISOString().slice(0, 10)
}
const SPRINT_START = isoDate(0)
const SPRINT_END = isoDate(13)
const BRANCH_NAME = `feature/e2e-${RUN}-checkout`
const REVIEW_BRANCH_NAME = `feature/e2e-${RUN}-review`
const REVIEW_PR_TITLE = `Review checkout evidence ${RUN}`
const TAG_NAME = `v1.0.${RUN}`
const ARGO_APP_FALLBACK = `e2e-${RUN}`
const CI_WORKFLOW = `name: ci
on:
  push:
  workflow_dispatch:
defaults:
  run:
    shell: sh
jobs:
  build:
    runs-on: ubuntu-latest
    steps:
      - run: echo "SPM E2E CI evidence ${RUN}"
`
const DEPLOY_MANIFEST = `apiVersion: v1
kind: ConfigMap
metadata:
  name: spm-e2e-${RUN}
data:
  message: "SPM E2E delivery evidence ${RUN}"
`

type ProjectInfo = {
  id: string
  name: string
  repo_name: string
  app_name: string
}

type WorkspaceBuild = {
  id: string
  commit_sha: string
  branch: string
  status: string
  number: string
}

type WorkspacePullRequest = {
  number: number
  merge_commit_sha: string
}

type WorkspaceDeployment = {
  argo_app: string
  status: string
  health_status: string
  sync_status: string
  argo_revision: string
  target_revision: string
  source_path: string
}

type WorkspacePromotion = {
  id: string
  status: string
  candidate_revision: string
  candidate_version: string
  outcome: string
}

type WorkspaceRollback = {
  id: string
  status: string
  outcome: string
  impact: { version_change: string; summary: string }
}

type WorkspaceSummary = {
  pull_requests: WorkspacePullRequest[]
  builds: WorkspaceBuild[]
  deployments: WorkspaceDeployment[]
  promotions?: WorkspacePromotion[]
  deployment_rollbacks?: WorkspaceRollback[]
}

function envValue(key: string, fallback = ''): string {
  if (process.env[key]) return process.env[key]!
  const file = path.resolve(process.cwd(), '..', '.env')
  if (!fs.existsSync(file)) return fallback
  for (const line of fs.readFileSync(file, 'utf8').split(/\r?\n/)) {
    const match = line.match(/^\s*([A-Za-z_][A-Za-z0-9_]*)\s*=\s*(.*)\s*$/)
    if (match?.[1] === key) return (match[2] ?? '').replace(/^['"]|['"]$/g, '')
  }
  return fallback
}

async function selectByText(select: Locator, text: string): Promise<void> {
  const option = select.locator('option').filter({ hasText: text }).first()
  await expect(option).toHaveCount(1)
  const value = await option.getAttribute('value')
  if (!value) throw new Error(`No option value found for ${text}`)
  await select.selectOption(value)
}

async function openTab(page: Page, tab: string): Promise<void> {
  await page.getByTestId(`workspace-tab-${tab}`).click()
  await expect(page.getByTestId(`workspace-tab-${tab}`)).toBeVisible()
}

async function dragCardToColumn(page: Page, card: Locator, columnKey: string): Promise<void> {
  const column = page.locator(`[data-board-column$=":${columnKey}"]`).first()
  // Start on the title paragraph. The card header holds a checkbox and the
  // parent link is a button; pointer-down on either is intentionally not a drag
  // handle, and a card whose centre lands on one would never start a move.
  const handle = card.locator('p').first()
  // Hover first so actionability waits for any closing dialog overlay to stop
  // covering the board before the pointer sequence begins.
  await handle.hover()
  const source = await handle.boundingBox()
  const target = await column.boundingBox()
  if (!source || !target) throw new Error(`Cannot drag to column ${columnKey}`)
  const startX = source.x + source.width / 2
  const startY = source.y + source.height / 2
  await page.mouse.move(startX, startY)
  await page.mouse.down()
  // Cross the 6 px pointer threshold, then drop on the column header. The
  // header is not interactive; the empty-column "Add item" button below it is.
  await page.mouse.move(startX + 12, startY + 6, { steps: 3 })
  await page.mouse.move(target.x + target.width / 2, target.y + 20, { steps: 12 })
  await page.mouse.up()
}

let cachedAdminToken = ''

async function adminToken(request: APIRequestContext): Promise<string> {
  if (cachedAdminToken) return cachedAdminToken
  const login = await request.post('/api/v1/auth/login', {
    data: { username: 'admin', password: 'Admin@1234' },
  })
  expect(login.ok(), await login.text()).toBeTruthy()
  cachedAdminToken = ((await login.json()) as { token: string }).token
  return cachedAdminToken
}

async function addProjectMaintainer(
  request: APIRequestContext,
  projectId: string,
  username: string,
  displayName: string,
  password: string,
): Promise<string> {
  const token = await adminToken(request)
  const headers = { Authorization: `Bearer ${token}` }
  const created = await request.post('/api/v1/admin/users', {
    headers,
    data: { username, email: `${username}@example.com`, display_name: displayName, password, role: 'member' },
  })
  expect(created.status(), await created.text()).toBe(201)
  const userId = ((await created.json()) as { id: string }).id
  const member = await request.post(`/api/v1/projects/${encodeURIComponent(projectId)}/members`, {
    headers,
    data: { user_id: userId, role: 'maintainer' },
  })
  expect(member.ok(), await member.text()).toBeTruthy()
  // Membership changes invalidate tokens up to the next whole second, so log
  // in after that boundary instead of reusing a same-second token.
  await new Promise((resolve) => setTimeout(resolve, 1500))
  const login = await request.post('/api/v1/auth/login', { data: { username, password } })
  expect(login.ok(), await login.text()).toBeTruthy()
  return ((await login.json()) as { token: string }).token
}

async function projectDetails(
  request: APIRequestContext,
  projectName: string,
): Promise<ProjectInfo> {
  const token = await adminToken(request)
  const response = await request.get('/api/v1/projects', {
    headers: { Authorization: `Bearer ${token}` },
  })
  expect(response.ok(), await response.text()).toBeTruthy()
  const projects = (await response.json()) as ProjectInfo[]
  const project = projects.find((entry) => entry.name === projectName)
  if (!project?.repo_name) throw new Error(`Project ${projectName} has no provisioned repository`)
  return project
}

async function getWorkspace(
  request: APIRequestContext,
  projectId: string,
): Promise<WorkspaceSummary> {
  const token = await adminToken(request)
  const response = await request.get(`/api/v1/projects/${encodeURIComponent(projectId)}/workspace`, {
    headers: { Authorization: `Bearer ${token}` },
  })
  expect(response.ok(), await response.text()).toBeTruthy()
  return (await response.json()) as WorkspaceSummary
}

async function waitForGiteaRepo(request: APIRequestContext, repoName: string): Promise<void> {
  const root = envValue('GITEA_ROOT_URL', 'http://localhost:3000')
  const token = envValue('GITEA_API_TOKEN')
  const org = envValue('GITEA_ORG', 'spm')
  expect(token, 'GITEA_API_TOKEN must be configured for the E2E repository').not.toBe('')
  const url = `${root}/api/v1/repos/${encodeURIComponent(org)}/${encodeURIComponent(repoName)}`
  await expect
    .poll(
      async () => {
        const response = await request.get(url, { headers: { Authorization: `token ${token}` } })
        return response.status()
      },
      { timeout: 120_000, intervals: [1000, 2000, 3000] },
    )
    .toBe(200)
}

async function putGiteaFile(
  request: APIRequestContext,
  repoName: string,
  filePath: string,
  content: string,
  message: string,
  branch = 'main',
): Promise<void> {
  const root = envValue('GITEA_ROOT_URL', 'http://localhost:3000')
  const token = envValue('GITEA_API_TOKEN')
  const org = envValue('GITEA_ORG', 'spm')
  expect(token, 'GITEA_API_TOKEN must be configured for the E2E commit').not.toBe('')
  const encodedPath = filePath.split('/').map((part) => encodeURIComponent(part)).join('/')
  const url = `${root}/api/v1/repos/${encodeURIComponent(org)}/${encodeURIComponent(repoName)}/contents/${encodedPath}`
  const headers = { Authorization: `token ${token}` }
  let sha = ''
  const existing = await request.get(`${url}?ref=${encodeURIComponent(branch)}`, { headers })
  if (existing.ok()) {
    const payload = (await existing.json()) as { sha?: string }
    sha = payload.sha ?? ''
  }
  const data: Record<string, string> = {
    content: Buffer.from(content).toString('base64'),
    message,
    branch,
  }
  if (sha) data.sha = sha
  const response = sha
    ? await request.put(url, { headers, data })
    : await request.post(url, { headers, data })
  expect(response.ok(), await response.text()).toBeTruthy()
}

async function createGiteaTag(
  request: APIRequestContext,
  repoName: string,
  tagName: string,
  target: string,
  message: string,
): Promise<void> {
  const root = envValue('GITEA_ROOT_URL', 'http://localhost:3000')
  const token = envValue('GITEA_API_TOKEN')
  const org = envValue('GITEA_ORG', 'spm')
  expect(token, 'GITEA_API_TOKEN must be configured for the E2E tag').not.toBe('')
  const headers = { Authorization: `token ${token}` }
  const branchResponse = await request.get(
    `${root}/api/v1/repos/${encodeURIComponent(org)}/${encodeURIComponent(repoName)}/branches/${encodeURIComponent(target)}`,
    { headers },
  )
  let sha = ''
  if (branchResponse.ok()) {
    const branch = (await branchResponse.json()) as { commit?: { id?: string } }
    sha = branch.commit?.id ?? ''
  }
  const response = await request.post(
    `${root}/api/v1/repos/${encodeURIComponent(org)}/${encodeURIComponent(repoName)}/tags`,
    { headers, data: { tag_name: tagName, target: sha || target, message } },
  )
  expect(response.ok(), await response.text()).toBeTruthy()
}

async function createArgoApplication(
  request: APIRequestContext,
  appName: string,
  repoName: string,
  namespace: string,
  revision: string,
): Promise<void> {
  const argoUrl = envValue('E2E_ARGOCD_URL', 'http://localhost:9090')
  const org = envValue('GITEA_ORG', 'spm')
  const app = {
    apiVersion: 'argoproj.io/v1alpha1',
    kind: 'Application',
    metadata: {
      name: appName,
      namespace: 'argocd',
      labels: { 'spm.io/environment': 'production' },
    },
    spec: {
      project: 'default',
      source: {
        repoURL: `http://gitea:3000/${encodeURIComponent(org)}/${encodeURIComponent(repoName)}.git`,
        targetRevision: revision,
        path: 'deploy',
      },
      destination: {
        server: 'https://kubernetes.default.svc',
        namespace,
      },
      syncPolicy: {
        automated: { prune: true, selfHeal: true },
        syncOptions: ['CreateNamespace=true'],
      },
    },
  }
  const response = await request.post(`${argoUrl}/api/v1/applications?upsert=true`, { data: app })
  expect(response.ok(), await response.text()).toBeTruthy()
}

async function waitForArgoHealthy(request: APIRequestContext, appName: string): Promise<void> {
  const argoUrl = envValue('E2E_ARGOCD_URL', 'http://localhost:9090')
  await expect
    .poll(
      async () => {
        const response = await request.get(
          `${argoUrl}/api/v1/applications/${encodeURIComponent(appName)}`,
        )
        if (!response.ok()) return `HTTP ${response.status()}`
        const app = (await response.json()) as {
          status?: { sync?: { status?: string }; health?: { status?: string } }
        }
        return `${app.status?.sync?.status ?? ''}/${app.status?.health?.status ?? ''}`
      },
      { timeout: 150_000, intervals: [2000, 3000, 5000] },
    )
    .toBe('Synced/Healthy')
}

async function setArgoStatus(
  request: APIRequestContext,
  appName: string,
  status: Record<string, unknown>,
): Promise<void> {
  const argoUrl = envValue('E2E_ARGOCD_URL', 'http://localhost:9090')
  const response = await request.post(
    `${argoUrl}/api/v1/applications/${encodeURIComponent(appName)}/status`,
    { data: status },
  )
  expect(response.ok(), await response.text()).toBeTruthy()
}

async function waitForDeployment(
  request: APIRequestContext,
  projectId: string,
  appName: string,
): Promise<void> {
  await expect
    .poll(
      async () => {
        const workspace = await getWorkspace(request, projectId)
        const deployment = workspace.deployments.find((entry) => entry.argo_app === appName)
        return deployment ? `${deployment.status}/${deployment.health_status}` : ''
      },
      { timeout: 150_000, intervals: [2000, 3000, 5000] },
    )
    .toBe('healthy/healthy')
}

async function expectAccessible(page: Page, label: string): Promise<void> {
  await expectPageAccessible(page, label, test.info())
}

test('linked SDLC/STLC flow from story to Argo CD health', async ({ page, request }) => {
  test.setTimeout(600_000)
  const browserErrors: string[] = []
  const expectedConsoleErrors: string[] = []
  const expectedConflictErrors: string[] = []
  const externalRequests: string[] = []
  let expectSimulatedMoveFailure = false
  page.on('pageerror', (error) => browserErrors.push(error.message))
  page.on('console', (message) => {
    if (message.type() !== 'error') return
    const text = message.text()
    // Chromium logs every non-2xx response as a console error. The board-move
    // rollback below intentionally simulates one 500 and the duplicate-defect
    // check intentionally returns one 409; account for exactly those logs
    // instead of weakening the zero-error assertion for everything else.
    if (expectSimulatedMoveFailure && text.includes('500 (Internal Server Error)')) {
      expectedConsoleErrors.push(text)
      return
    }
    if (text.includes('409 (Conflict)')) {
      expectedConflictErrors.push(text)
      return
    }
    browserErrors.push(text)
  })
  page.on('request', (request) => {
    const url = new URL(request.url())
    if (!['http:', 'https:'].includes(url.protocol)) return
    if (!['localhost', '127.0.0.1'].includes(url.hostname)) externalRequests.push(request.url())
  })
  // Lifecycle actions such as unfreeze and cancel ask for confirmation.
  page.on('dialog', (dialog) => dialog.accept())

  // -----------------------------------------------------------------------
  // Sign in and provision a clean project through the UI.
  // -----------------------------------------------------------------------
  await page.goto('/login')
  await page.locator('input[autocomplete="username"]').fill('admin')
  await page.locator('input[autocomplete="current-password"]').fill('Admin@1234')
  await page.getByRole('button', { name: /^Sign in$/ }).click()
  await expect(page).toHaveURL(/\/projects$/)
  await expect(page.getByRole('heading', { name: 'Projects', exact: true })).toBeVisible()
  await expectAccessible(page, 'projects')

  await page.getByRole('button', { name: 'New project' }).click()
  const projectDialog = page.getByRole('dialog', { name: 'New project' })
  await projectDialog.getByPlaceholder('e.g. Atlas Commerce').fill(PROJECT_NAME)
  await projectDialog.getByPlaceholder('What is this project delivering?').fill(
    'UI-created SDLC and STLC chain verified from requirement to Argo CD health.',
  )
  await projectDialog.getByRole('button', { name: 'Create project' }).click()
  await expect(page).toHaveURL(/\/projects\/[0-9a-f-]+$/, { timeout: 120_000 })
  await expect(page.getByRole('heading', { name: PROJECT_NAME, exact: true })).toBeVisible({
    timeout: 120_000,
  })
  await expect(page.getByTestId('workspace-tab-overview')).toBeVisible()
  const project = await projectDetails(request, PROJECT_NAME)
  const repoName = project.repo_name
  const appName = project.app_name || ARGO_APP_FALLBACK
  await waitForGiteaRepo(request, repoName)
  await putGiteaFile(
    request,
    repoName,
    '.gitea/workflows/ci.yml',
    CI_WORKFLOW,
    `ci: add SPM E2E workflow ${RUN}`,
  )
  await putGiteaFile(
    request,
    repoName,
    'deploy/configmap.yaml',
    DEPLOY_MANIFEST,
    `deploy: add Argo CD demo manifest ${RUN}`,
  )
  await createGiteaTag(request, repoName, TAG_NAME, 'main', `e2e release tag ${RUN}`)
  await expect(page.getByRole('button', { name: /refresh/i })).toHaveCount(0)
  await expect(page.getByText('Live', { exact: true })).toHaveCount(0)
  await expectAccessible(page, 'workspace overview')

  // -----------------------------------------------------------------------
  // Planning: PRD -> epic -> feature.
  // -----------------------------------------------------------------------
  await openTab(page, 'planning')
  await page.getByRole('button', { name: /New PRD/ }).click()
  const prdDialog = page.getByRole('dialog', { name: 'New product requirement' })
  await prdDialog.locator('#prd-title').fill(PRD_TITLE)
  await prdDialog.locator('#prd-summary').fill('Returning customers complete checkout without re-entering card data.')
  await prdDialog.locator('#prd-content').fill(
    'Problem: returning customers abandon checkout. Scope: saved-card payment and receipt. Acceptance: one-tap checkout succeeds and is traceable to production health.',
  )
  await prdDialog.getByRole('button', { name: 'Create PRD' }).click()
  await expect(prdDialog).toBeHidden()
  await expect(page.getByText(PRD_TITLE, { exact: true }).first()).toBeVisible()

  await page.getByRole('button', { name: /New epic/ }).click()
  const epicDialog = page.getByRole('dialog', { name: 'New epic' })
  await epicDialog.locator('#epic-title').fill(EPIC_TITLE)
  await selectByText(epicDialog.locator('#epic-prd'), PRD_TITLE)
  await epicDialog.locator('#epic-description').fill('Deliver a frictionless saved-card checkout outcome.')
  await epicDialog.getByRole('button', { name: 'Create epic' }).click()
  await expect(epicDialog).toBeHidden()
  await expect(page.getByText(EPIC_TITLE, { exact: true }).first()).toBeVisible()

  await page.getByRole('button', { name: /New feature/ }).click()
  const featureDialog = page.getByRole('dialog', { name: 'New feature' })
  await featureDialog.locator('#feature-title').fill(FEATURE_TITLE)
  await selectByText(featureDialog.locator('#feature-epic'), EPIC_TITLE)
  await featureDialog.locator('#feature-description').fill('Customers pay with a saved card in a single interaction.')
  await featureDialog.locator('#feature-ac').fill('Given a saved card, when the customer confirms, then payment succeeds and a receipt is shown.')
  await featureDialog.locator('#feature-estimate').fill('8')
  await featureDialog.getByRole('button', { name: 'Create feature' }).click()
  await expect(featureDialog).toBeHidden()
  await expect(page.getByText(FEATURE_TITLE, { exact: true }).first()).toBeVisible()
  await expectAccessible(page, 'planning')

  // -----------------------------------------------------------------------
  // Board: story -> task -> subtask.
  // -----------------------------------------------------------------------
  await openTab(page, 'board')
  await page.getByRole('button', { name: /New work item/ }).click()
  const storyDialog = page.getByRole('dialog', { name: 'New work item' })
  await storyDialog.locator('#item-type').selectOption('story')
  await storyDialog.locator('#item-title').fill(STORY_TITLE)
  await selectByText(storyDialog.locator('#item-feature'), FEATURE_TITLE)
  await storyDialog.locator('#item-description').fill('Returning customer completes checkout with a saved card.')
  await storyDialog.getByRole('button', { name: 'Create work item' }).click()
  await expect(storyDialog).toBeHidden()
  await expect(page.getByText(STORY_TITLE, { exact: true }).first()).toBeVisible()

  await page.getByRole('button', { name: /New work item/ }).click()
  const taskDialog = page.getByRole('dialog', { name: 'New work item' })
  await taskDialog.locator('#item-type').selectOption('task')
  await taskDialog.locator('#item-title').fill(TASK_TITLE)
  await selectByText(taskDialog.locator('#item-feature'), FEATURE_TITLE)
  await selectByText(taskDialog.locator('#item-parent'), STORY_TITLE)
  await taskDialog.getByRole('button', { name: 'Create work item' }).click()
  await expect(taskDialog).toBeHidden()
  await expect(page.getByText(TASK_TITLE, { exact: true }).first()).toBeVisible()

  await page.getByRole('button', { name: /New work item/ }).click()
  const subtaskDialog = page.getByRole('dialog', { name: 'New work item' })
  await subtaskDialog.locator('#item-type').selectOption('subtask')
  await subtaskDialog.locator('#item-title').fill(SUBTASK_TITLE)
  await selectByText(subtaskDialog.locator('#item-feature'), FEATURE_TITLE)
  await selectByText(subtaskDialog.locator('#item-parent'), TASK_TITLE)
  await subtaskDialog.getByRole('button', { name: 'Create work item' }).click()
  await expect(subtaskDialog).toBeHidden()
  await expect(page.getByText(SUBTASK_TITLE, { exact: true }).first()).toBeVisible()

  // BRD-02: pointer drag rolls back on failure and retries; keyboard moves
  // announce the new position; bulk moves report a per-item result.
  const boardColumn = (key: string) =>
    page.locator(`[data-board-column$=":${key}"]`).first()
  // Match the card's title paragraph, not any descendant text: a child card's
  // parent link contains the parent title, so hasText alone would match both.
  const cardByTitle = (title: string) =>
    page
      .locator('[data-board-card]')
      .filter({ has: page.locator('p').filter({ hasText: title }) })
      .first()
  const statusMutations: string[] = []
  page.on('request', (request) => {
    if (
      request.method() === 'PATCH' &&
      /\/work-items\/[^/]+\/status$/.test(request.url())
    ) {
      statusMutations.push(request.url())
    }
  })
  let failNextMove = true
  const statusRoute = '**/api/v1/projects/*/work-items/*/status'
  await page.route(statusRoute, async (route) => {
    if (route.request().method() === 'PATCH' && failNextMove) {
      failNextMove = false
      await route.fulfill({
        status: 500,
        contentType: 'application/json',
        body: JSON.stringify({
          error: { code: 'INTERNAL_ERROR', message: 'Simulated board move failure' },
        }),
      })
      return
    }
    await route.continue()
  })

  const taskCard = cardByTitle(TASK_TITLE)
  await expect(taskCard).toBeVisible()
  expectSimulatedMoveFailure = true
  await dragCardToColumn(page, taskCard, 'in_progress')
  const failureBanner = page.getByTestId('board-move-failure')
  await expect(failureBanner).toContainText('Simulated board move failure')
  await expect.poll(() => expectedConsoleErrors.length).toBe(1)
  expectSimulatedMoveFailure = false
  await expect(boardColumn('backlog')).toContainText(TASK_TITLE)
  await failureBanner.getByRole('button', { name: 'Retry' }).click()
  await expect(boardColumn('in_progress')).toContainText(TASK_TITLE)
  await expect(failureBanner).toBeHidden()
  // One failed PATCH for the drag and one successful PATCH for Retry. A second
  // mutation from the same gesture would make this three.
  await expect.poll(() => statusMutations.length).toBe(2)
  await page.unroute(statusRoute)

  const storyCard = cardByTitle(STORY_TITLE)
  await storyCard.focus()
  await page.keyboard.press('Alt+ArrowRight')
  await expect(boardColumn('ready')).toContainText(STORY_TITLE)
  await expect(page.getByTestId('board-announcer')).toContainText('position')
  // The card is rendered optimistically before the PATCH resolves. Wait for
  // the completion toast, which is emitted after the workspace refresh, before
  // asking for the reverse move; a still-pending card ignores the keypress.
  await expect(page.getByText(/moved to Ready\./)).toBeVisible()
  await page.keyboard.press('Alt+ArrowLeft')
  await expect(boardColumn('backlog')).toContainText(STORY_TITLE)
  // The reverse move must also settle before the card is selected: a stale
  // revision would make the bulk move report a conflict.
  await expect(page.getByText(/moved to Backlog\./)).toBeVisible()

  await cardByTitle(STORY_TITLE).getByRole('checkbox', { name: /Select/ }).check()
  await cardByTitle(SUBTASK_TITLE).getByRole('checkbox', { name: /Select/ }).check()
  const bulkBar = page.getByTestId('board-bulk-bar')
  await expect(bulkBar).toContainText('2 selected')
  await bulkBar.getByLabel('Bulk move target column').selectOption('ready')
  await bulkBar.getByRole('button', { name: 'Move selected' }).click()
  const bulkDialog = page.getByRole('dialog', { name: 'Bulk move results' })
  await expect(bulkDialog).toBeVisible()
  await expect(bulkDialog).toContainText('2 moved')
  await expect(bulkDialog.getByTestId('bulk-move-results')).toContainText(STORY_TITLE)
  await bulkDialog.getByRole('button', { name: 'Close', exact: true }).click()
  await expect(bulkDialog).toBeHidden()

  await expectAccessible(page, 'board')

  // -----------------------------------------------------------------------
  // Test lab: case -> ordered steps -> run -> failed step -> linked bug.
  // -----------------------------------------------------------------------
  await openTab(page, 'tests')
  await page.getByRole('button', { name: /New test case/ }).click()
  const caseDialog = page.getByRole('dialog', { name: 'New test case' })
  await caseDialog.locator('#case-title').fill(CASE_TITLE)
  await selectByText(caseDialog.locator('#case-feature'), FEATURE_TITLE)
  await caseDialog.locator('#case-description').fill('Verify a saved card completes checkout without re-entry.')
  await caseDialog.locator('#case-preconditions').fill('Signed in customer with one saved card and a non-empty cart.')
  await caseDialog.locator('#case-automation').fill('e2e/traceability.spec.ts')
  await caseDialog.getByPlaceholder('Action: what does the tester do?').fill('Open checkout with a saved card selected.')
  await caseDialog.getByPlaceholder('Expected: what should happen?').fill('The saved card is selected and the payment action is available.')
  await caseDialog.getByRole('button', { name: 'Add step' }).click()
  await caseDialog.getByPlaceholder('Action: what does the tester do?').nth(1).fill('Confirm the one-tap payment.')
  await caseDialog.getByPlaceholder('Expected: what should happen?').nth(1).fill('Payment succeeds, the order is created and a receipt is shown.')
  await caseDialog.getByRole('button', { name: 'Create test case' }).click()
  await expect(caseDialog).toBeHidden()
  await expect(page.getByText(CASE_TITLE, { exact: true }).first()).toBeVisible()
  await expectAccessible(page, 'test lab')

  // A plan schedules the cycle, a suite keeps an ordered selection and the run
  // snapshots both names plus each case revision.
  await page.getByRole('button', { name: /New test plan/ }).click()
  const planDialog = page.getByRole('dialog', { name: 'New test plan' })
  await planDialog.locator('#plan-name').fill(PLAN_NAME)
  await planDialog.locator('#plan-description').fill('Checkout regression cycle for the release candidate.')
  await planDialog.getByRole('button', { name: 'Create test plan' }).click()
  await expect(planDialog).toBeHidden()
  const planBoard = page.getByTestId('test-plan-board')
  await expect(planBoard).toContainText(PLAN_NAME)

  await planBoard.getByRole('button', { name: /New suite/ }).first().click()
  const suiteDialog = page.getByRole('dialog', { name: 'New test suite' })
  await suiteDialog.locator('#suite-name').fill(SUITE_NAME)
  await suiteDialog.getByRole('button', { name: 'Create test suite' }).click()
  await expect(suiteDialog).toBeHidden()
  const suiteRow = page.getByTestId('suite-row').filter({ hasText: SUITE_NAME }).first()
  await expect(suiteRow).toBeVisible()

  await suiteRow.getByRole('button', { name: 'Add cases' }).click()
  const addCasesDialog = page.getByRole('dialog', { name: 'Add cases to suite' })
  await addCasesDialog.locator('#add-cases-mode').selectOption('csv')
  await addCasesDialog.locator('#add-cases-csv').fill(CASE_TITLE)
  await addCasesDialog.getByRole('button', { name: 'Add cases' }).click()
  await expect(addCasesDialog).toBeHidden()
  await expect(page.getByTestId('suite-case').filter({ hasText: CASE_TITLE })).toBeVisible()

  await suiteRow.getByRole('button', { name: 'Run suite' }).click()
  const runDialog = page.getByRole('dialog', { name: 'New test run' })
  await expect(runDialog.locator('#run-scope')).toHaveValue('suite')
  await runDialog.locator('#run-name').fill(RUN_NAME)
  await runDialog.locator('#run-env').selectOption({ label: 'Staging' })
  await runDialog.getByRole('button', { name: 'Start test run' }).click()
  await expect(runDialog).toBeHidden()

  const detail = page.getByRole('dialog', { name: RUN_NAME })
  await expect(detail).toBeVisible()
  await expect(detail).toContainText(PLAN_NAME)
  await expect(detail).toContainText(SUITE_NAME)

  // The focused runner opens from the run detail, records a step from the
  // keyboard and keeps the snapshot context visible.
  await detail.getByRole('button', { name: 'Open runner' }).click()
  const runner = page
    .getByRole('dialog', { name: RUN_NAME })
    // The read-only detail closes while the runner opens, so both dialogs
    // briefly share the run name. The runner is the one with the step panel.
    .filter({ has: page.getByTestId('runner-step') })
  await expect(runner).toBeVisible()
  await expect(runner.getByTestId('runner-step')).toContainText('Open checkout with a saved card selected.')
  const savedStep = page.waitForResponse(
    (response) =>
      response.request().method() === 'PATCH' &&
      response.url().includes('/test-runs/') &&
      response.url().includes('/steps/'),
  )
  await page.keyboard.press('p')
  expect((await savedStep).ok()).toBeTruthy()
  await expect(runner.getByText('1 passed')).toBeVisible()
  await runner.getByRole('button', { name: 'Next', exact: true }).click()
  await expect(runner.getByTestId('runner-step')).toContainText('Confirm the one-tap payment.')
  await runner.getByRole('button', { name: 'Close', exact: true }).click()
  await expect(runner).toBeHidden()

  // Reopen the read-only detail to raise the bug from the failed step.
  await page.getByText(RUN_NAME, { exact: true }).first().click()
  await expect(detail).toBeVisible()
  const firstStep = detail.getByTestId('test-step-result').first()
  await firstStep.getByRole('button', { name: 'Failed', exact: true }).click()
  await expect(firstStep.getByRole('button', { name: /Raise bug/ })).toBeVisible()
  await firstStep.getByRole('button', { name: /Raise bug/ }).click()

  const bugDialog = page.getByRole('dialog', { name: 'Raise a linked defect' })
  await expect(bugDialog.getByTestId('bug-context')).toContainText(RUN_NAME)
  await expect(bugDialog.getByTestId('bug-context')).toContainText(CASE_TITLE)
  await expect(bugDialog.getByTestId('bug-context')).toContainText('Environment:')
  await bugDialog.locator('#bug-title').fill(BUG_TITLE)
  await bugDialog.locator('#bug-description').fill('The saved-card payment endpoint returned an unexpected server error.')
  await bugDialog.locator('#bug-severity').selectOption('critical')
  await bugDialog.locator('#bug-priority').selectOption('critical')
  await bugDialog.locator('#bug-actual').fill('HTTP 500 from the payment intent endpoint.')
  await bugDialog.getByRole('button', { name: 'Create linked bug' }).click()
  await expect(bugDialog).toBeHidden()
  await expect(detail.getByText('Bug linked')).toBeVisible()

  // Re-raising from the same failed step reports the open defect instead of
  // silently creating a duplicate; the result link matches even with a new title.
  await firstStep.getByRole('button', { name: /Raise bug/ }).click()
  const duplicateDialog = page.getByRole('dialog', { name: 'Raise a linked defect' })
  await duplicateDialog.getByRole('button', { name: 'Create linked bug' }).click()
  await expect(duplicateDialog.getByTestId('bug-duplicates')).toContainText(BUG_TITLE)
  await duplicateDialog.getByRole('button', { name: 'Cancel', exact: true }).click()
  await expect(duplicateDialog).toBeHidden()

  // Bulk entry stays available but disables results that already have a bug.
  await detail.getByTestId('open-bulk-bugs').click()
  const bulkBugDialog = page.getByRole('dialog', { name: 'Create defects from failures' })
  await expect(bulkBugDialog.getByTestId('bulk-bug-candidates')).toContainText('Bug already linked')
  await bulkBugDialog.getByRole('button', { name: 'Cancel', exact: true }).click()
  await expect(bulkBugDialog).toBeHidden()

  await detail.getByRole('button', { name: 'Close', exact: true }).click()
  await expect(detail).toBeHidden()

  await openTab(page, 'board')
  await expect(page.getByText(BUG_TITLE, { exact: true }).first()).toBeVisible()

  // -----------------------------------------------------------------------
  // Delivery: release -> branch -> CI -> PR -> merge -> build.
  // -----------------------------------------------------------------------
  await openTab(page, 'delivery')
  await page.getByRole('button', { name: 'Release', exact: true }).first().click()
  const releaseDialog = page.getByRole('dialog', { name: 'Plan release' })
  await releaseDialog.locator('#release-name').fill(RELEASE_NAME)
  await releaseDialog.locator('#release-version').fill(RELEASE_VERSION)
  await releaseDialog.locator('#release-milestone').fill(isoDate(7))
  await releaseDialog.getByRole('button', { name: 'Plan release' }).click()
  await expect(releaseDialog).toBeHidden()
  await expect(page.getByText(RELEASE_NAME, { exact: true }).first()).toBeVisible()

  // Releases start planned. The state changes, freeze, exceptions and sign-off
  // all run from the release card and never from a free-form status select.
  const releaseRow = page.getByTestId('release-row').filter({ hasText: RELEASE_NAME }).first()
  await expect(releaseRow).toContainText('Planned')
  await releaseRow.getByRole('button', { name: 'Start progress', exact: true }).click()
  await expect(releaseRow).toContainText('In progress')

  await releaseRow.getByRole('button', { name: 'Freeze', exact: true }).click()
  const freezeDialog = page.getByRole('dialog', { name: 'Freeze release scope' })
  await freezeDialog.locator('#freeze-reason').fill('Release candidate verification')
  await freezeDialog.getByRole('button', { name: 'Freeze release' }).click()
  await expect(freezeDialog).toBeHidden()
  await expect(releaseRow).toContainText('Frozen')
  await expect(releaseRow).toContainText('Release candidate verification')

  await releaseRow.getByRole('button', { name: 'Exceptions', exact: true }).click()
  const exceptionsDialog = page.getByRole('dialog', { name: 'Release scope exceptions' })
  await exceptionsDialog.locator('#exception-type').selectOption('feature')
  await exceptionsDialog.locator('#exception-reason').fill('Attach delivery feature to the release candidate')
  await exceptionsDialog.getByRole('button', { name: 'Add exception' }).click()
  await expect(exceptionsDialog.getByText('Attach delivery feature to the release candidate')).toBeVisible()
  await exceptionsDialog.getByRole('button', { name: 'Close', exact: true }).click()
  await expect(exceptionsDialog).toBeHidden()

  await releaseRow.getByRole('button', { name: 'Unfreeze', exact: true }).click()
  await expect(releaseRow).not.toContainText('Frozen')

  await page.getByRole('button', { name: 'Branch', exact: true }).first().click()
  const branchDialog = page.getByRole('dialog', { name: 'Link branch' })
  await selectByText(branchDialog.locator('#new-branch-item'), TASK_TITLE)
  await branchDialog.locator('#new-branch-name').fill(BRANCH_NAME)
  await branchDialog.getByRole('button', { name: 'Link branch' }).click()
  await expect(branchDialog).toBeHidden()
  await expect(page.getByText(BRANCH_NAME, { exact: true }).first()).toBeVisible()
  await putGiteaFile(
    request,
    repoName,
    `.spm/${RUN}-branch.md`,
    `# SPM E2E evidence\n\nbranch ${RUN}\n`,
    `test: add branch evidence ${RUN}`,
    BRANCH_NAME,
  )
  const branchBuild = page.getByTestId('build-row').filter({ hasText: BRANCH_NAME }).first()
  await expect(branchBuild).toContainText('Passed', { timeout: 150_000 })

  // Build evidence is a provider projection: expanding the run shows the
  // attempt/trigger summary, the real Gitea job, its steps and the log link.
  await branchBuild.locator('button').first().click()
  const buildEvidence = branchBuild.getByTestId('build-evidence')
  await expect(buildEvidence).toBeVisible()
  await expect(buildEvidence).toContainText('Attempt')
  await expect(buildEvidence).toContainText('Evidence synced')
  await expect(buildEvidence.getByTestId('build-job').first()).toBeVisible({ timeout: 90_000 })
  await expect(buildEvidence.getByTestId('build-step').first()).toBeVisible()
  await expect(buildEvidence.getByRole('link', { name: /Open run/ })).toBeVisible()

  await page.getByRole('button', { name: 'PR', exact: true }).first().click()
  const prDialog = page.getByRole('dialog', { name: 'Open pull request' })
  await prDialog.locator('#pr-title').fill(`Implement ${FEATURE_TITLE}`)
  await prDialog.locator('#pr-description').fill('Links the checkout implementation to its story, task and CI evidence.')
  await selectByText(prDialog.locator('#pr-item'), TASK_TITLE)
  await selectByText(prDialog.locator('#pr-source'), BRANCH_NAME)
  await prDialog.getByRole('button', { name: 'Open PR' }).click()
  await expect(prDialog).toBeHidden()
  const prLabel = page.getByText(new RegExp(`#\\d+ Implement ${FEATURE_TITLE}`)).first()
  await expect(prLabel).toBeVisible()
  const prNumber = (await prLabel.textContent())?.match(/#(\d+)/)?.[1] ?? '1'

  await page.getByRole('button', { name: 'Merge PR' }).click()
  const mergeDialog = page.getByRole('dialog', { name: 'Merge pull request' })
  await expect(mergeDialog.getByTestId('merge-box-summary')).toContainText('Ready to merge')
  await expect(mergeDialog.getByTestId('merge-method-select')).toHaveValue('merge')
  await expect(mergeDialog.getByTestId('merge-method-select').locator('option')).toHaveCount(3)
  await mergeDialog.getByRole('button', { name: 'Merge in Gitea' }).click()
  await expect(mergeDialog).toBeHidden({ timeout: 60_000 })
  await expect(page.getByText('Merged', { exact: true }).first()).toBeVisible({ timeout: 60_000 })

  let mergeSHA = ''
  await expect
    .poll(
      async () => {
        const workspace = await getWorkspace(request, project.id)
        const pullRequest = workspace.pull_requests.find(
          (entry) => entry.number === Number(prNumber),
        )
        mergeSHA = pullRequest?.merge_commit_sha ?? ''
        return mergeSHA
      },
      { timeout: 90_000, intervals: [2000, 3000, 5000] },
    )
    .not.toBe('')

  let mergeBuild: WorkspaceBuild | undefined
  await expect
    .poll(
      async () => {
        const workspace = await getWorkspace(request, project.id)
        mergeBuild = workspace.builds.find((build) => build.commit_sha === mergeSHA)
        return mergeBuild?.status ?? ''
      },
      { timeout: 150_000, intervals: [2000, 3000, 5000] },
    )
    .toBe('success')
  await expect(
    page.getByTestId('build-row').filter({ hasText: `Run #${mergeBuild?.number}` }).first(),
  ).toContainText('Passed', { timeout: 30_000 })

  // Attach the feature to the release so release readiness is evidence-based.
  await openTab(page, 'planning')
  await page.getByRole('button', { name: FEATURE_TITLE, exact: true }).click()
  const editFeatureDialog = page.getByRole('dialog', { name: 'Edit feature' })
  await selectByText(editFeatureDialog.locator('#feature-release'), RELEASE_NAME)
  await editFeatureDialog.getByRole('button', { name: 'Save feature' }).click()
  await expect(editFeatureDialog).toBeHidden()

  // -----------------------------------------------------------------------
  // Deployment: Argo CD Application -> read-only SPM projection. The E2E stack
  // serves the Argo CD API from a deterministic double; SPM's real client and
  // delivery reconciler consume it.
  // -----------------------------------------------------------------------
  await openTab(page, 'delivery')
  await createArgoApplication(request, appName, repoName, `spm-${RUN}`, mergeSHA)
  await waitForArgoHealthy(request, appName)
  await waitForDeployment(request, project.id, appName)

  // Reload once so the browser reads the reconciled deployment projection even
  // if an SSE reconnect happened while Argo CD was rolling out.
  await page.reload()
  await expect(page.getByTestId('workspace-tab-delivery')).toBeVisible({ timeout: 120_000 })
  await openTab(page, 'delivery')

  const deploymentRow = page.getByTestId('deployment-row').filter({ hasText: appName }).first()
  await expect(deploymentRow).toBeVisible({ timeout: 150_000 })
  await expect(deploymentRow).toContainText('Production')
  await expect(deploymentRow).toContainText('Healthy')
  await expect(deploymentRow).toContainText('Synced')
  await expect(deploymentRow).toContainText(mergeSHA.slice(0, 12))
  await expectAccessible(page, 'delivery')

  // The environment card exposes the exact Argo application, sync state,
  // live revision and an immutable deployment history.
  const environmentCard = page.getByTestId('environment-card').filter({ hasText: 'Production' }).first()
  await expect(environmentCard).toContainText(appName)
  await expect(environmentCard).toContainText('Synced')
  await expect(environmentCard).toContainText('Healthy')
  await expect(environmentCard).toContainText(mergeSHA.slice(0, 12))
  await environmentCard.getByTestId('environment-history').click()
  const historyDialog = page.getByRole('dialog', { name: /Production deployment history/ })
  await expect(historyDialog).toContainText(appName)
  await expect(historyDialog).toContainText(mergeSHA.slice(0, 12))
  await historyDialog.getByRole('button', { name: 'Close', exact: true }).click()
  await expect(historyDialog).toBeHidden()

  // Simulate provider drift through the Argo double. SPM must project the
  // OutOfSync/Degraded state, the resource evidence and the exact revision.
  await setArgoStatus(request, appName, {
    sync: { status: 'OutOfSync' },
    health: { status: 'Degraded', message: 'ConfigMap checksum mismatch' },
    operationState: { phase: 'Failed', message: 'one resource is out of sync' },
    summary: { images: [`spm/${repoName}:${mergeSHA.slice(0, 7)}`] },
    resources: [{
      group: '',
      version: 'v1',
      kind: 'ConfigMap',
      namespace: `spm-${RUN}`,
      name: 'checkout-config',
      status: 'OutOfSync',
      health: { status: 'Degraded', message: 'checksum mismatch' },
    }],
  })
  await expect
    .poll(
      async () => {
        const workspace = await getWorkspace(request, project.id)
        const deployment = workspace.deployments.find((entry) => entry.argo_app === appName)
        return deployment ? `${deployment.sync_status}/${deployment.health_status}` : ''
      },
      { timeout: 150_000, intervals: [2000, 3000, 5000] },
    )
    .toBe('out_of_sync/degraded')

  await page.reload()
  await expect(page.getByTestId('workspace-tab-delivery')).toBeVisible({ timeout: 120_000 })
  await openTab(page, 'delivery')
  const driftedCard = page.getByTestId('environment-card').filter({ hasText: 'Production' }).first()
  await expect(driftedCard.getByTestId('environment-drift')).toContainText('Out of sync')
  await expect(driftedCard.getByTestId('environment-drift')).toContainText('ConfigMap checksum mismatch')
  const reconciliationAlerts = page.getByTestId('delivery-reconciliation-alerts')
  await expect(reconciliationAlerts).toBeVisible()
  await expect(reconciliationAlerts).toContainText('ConfigMap checksum mismatch')

  const driftedRow = page.getByTestId('deployment-row').filter({ hasText: appName }).first()
  await expect(driftedRow).toContainText('Out of sync')
  await driftedRow.getByTestId('deployment-evidence').click()
  const evidenceDialog = page.getByRole('dialog', { name: new RegExp(`Deployment evidence.*${appName}`) })
  await expect(evidenceDialog).toContainText('Out of sync')
  await expect(evidenceDialog).toContainText('ConfigMap')
  await expect(evidenceDialog).toContainText('checksum mismatch')
  await expect(evidenceDialog).toContainText(mergeSHA)
  await evidenceDialog.getByRole('button', { name: 'Close', exact: true }).click()
  await expect(evidenceDialog).toBeHidden()

  // Recovery is also a provider observation: sync and health return to normal
  // without an SPM write.
  await setArgoStatus(request, appName, {
    sync: { status: 'Synced' },
    health: { status: 'Healthy', message: 'all resources healthy' },
    operationState: { phase: 'Succeeded', message: 'synced' },
    resources: [],
  })
  await expect
    .poll(
      async () => {
        const workspace = await getWorkspace(request, project.id)
        const deployment = workspace.deployments.find((entry) => entry.argo_app === appName)
        return deployment ? `${deployment.sync_status}/${deployment.health_status}` : ''
      },
      { timeout: 150_000, intervals: [2000, 3000, 5000] },
    )
    .toBe('synced/healthy')
  await page.reload()
  await expect(page.getByTestId('workspace-tab-delivery')).toBeVisible({ timeout: 120_000 })
  await openTab(page, 'delivery')
  await expect(page.getByTestId('deployment-row').filter({ hasText: appName }).first()).toContainText('Synced')
  await expectAccessible(page, 'delivery')

  // -----------------------------------------------------------------------
  // DEL-03: governed promotion, approvals, freeze exception and rollback.
  // Argo CD remains the writer; SPM records control decisions and settles the
  // outcome from the deterministic Argo API double's observed revision.
  // -----------------------------------------------------------------------
  const workspaceBeforeGovernance = await getWorkspace(request, project.id)
  const candidateBuild = workspaceBeforeGovernance.builds.find((build) => build.branch === BRANCH_NAME)
  expect(candidateBuild, 'branch build for the promotion candidate').toBeDefined()
  expect(candidateBuild!.status).toBe('success')
  const candidateSHA = candidateBuild!.commit_sha
  expect(candidateSHA).not.toBe(mergeSHA)

  const policyRow = page.getByTestId('approval-policy-row').filter({ hasText: 'Production' }).first()
  await policyRow.getByRole('button', { name: 'Policy', exact: true }).click()
  const approvalPolicyDialog = page.getByRole('dialog', { name: 'Environment approval policy' })
  await expect(approvalPolicyDialog).toBeVisible()
  await approvalPolicyDialog.locator('#policy-required').fill('1')
  await approvalPolicyDialog.getByLabel('admin', { exact: true }).check()
  await approvalPolicyDialog.getByRole('button', { name: 'Save policy', exact: true }).click()
  await expect(approvalPolicyDialog).toBeHidden()
  await expect(policyRow).toContainText('1 approval(s) from owner, maintainer, admin; self-approval blocked')

  const freezeName = `Holiday freeze ${RUN}`
  await page.getByTestId('open-freeze-window').click()
  const freezeWindowDialog = page.getByRole('dialog', { name: 'Create freeze window' })
  await freezeWindowDialog.locator('#freeze-name').fill(freezeName)
  await freezeWindowDialog.locator('#freeze-window-reason').fill('Release window closed')
  await freezeWindowDialog.getByRole('button', { name: 'Create freeze window', exact: true }).click()
  await expect(freezeWindowDialog).toBeHidden()
  await expect(page.getByTestId('freeze-window-row').filter({ hasText: freezeName }).first()).toContainText(
    'Release window closed',
  )

  await page.getByTestId('open-promotion').click()
  const promotionDialog = page.getByRole('dialog', { name: 'Request promotion' })
  await expect(promotionDialog).toBeVisible()
  await expect(promotionDialog.locator('#promotion-target option:checked')).toHaveText('Production')
  await selectByText(promotionDialog.locator('#promotion-build'), candidateSHA.slice(0, 12))
  await selectByText(promotionDialog.locator('#promotion-release'), RELEASE_NAME)
  await promotionDialog.locator('#promotion-reason').fill('Promote verified branch build')
  await promotionDialog.getByRole('button', { name: 'Request promotion', exact: true }).click()
  await expect(promotionDialog).toBeHidden()
  const promotionRow = page.getByTestId('promotion-row').filter({ hasText: 'Production' }).first()
  await expect(promotionRow).toContainText('Blocked')
  await expect(promotionRow).toContainText('Blocked by freeze window')
  await expect(promotionRow).toContainText(candidateSHA.slice(0, 12))
  await expect(promotionRow).toContainText(mergeSHA.slice(0, 12))
  await expect(promotionRow).toContainText('0 of 1 required approvals')

  let promotionID = ''
  await expect
    .poll(
      async () => {
        const workspace = await getWorkspace(request, project.id)
        const promotion = (workspace.promotions ?? []).find(
          (entry) => entry.candidate_revision === candidateSHA,
        )
        promotionID = promotion?.id ?? ''
        return promotion?.status ?? ''
      },
      { timeout: 30_000, intervals: [1000, 2000] },
    )
    .toBe('blocked')

  const selfApproval = await request.post(
    `/api/v1/projects/${encodeURIComponent(project.id)}/promotions/${promotionID}/approvals`,
    { headers: { Authorization: `Bearer ${await adminToken(request)}` }, data: { decision: 'approved' } },
  )
  const selfApprovalBody = await selfApproval.text()
  expect(selfApproval.status(), selfApprovalBody).toBe(403)
  expect(selfApprovalBody).toContain('SELF_APPROVAL_FORBIDDEN')

  await promotionRow.getByRole('button', { name: 'Grant exception', exact: true }).click()
  const exceptionDialog = page.getByRole('dialog', { name: 'Grant freeze exception' })
  await expect(exceptionDialog).toBeVisible()
  await exceptionDialog.locator('#promotion-exception-reason').fill('Critical checkout regression fix')
  await exceptionDialog.getByRole('button', { name: 'Grant exception', exact: true }).click()
  await expect(exceptionDialog).toBeHidden()
  await expect(promotionRow).toContainText(/pending approval/i)
  await expect(promotionRow).toContainText('Audited freeze exception granted by')
  await expect(promotionRow).toContainText('Freeze exception granted; awaiting required approvals')

  const reviewerToken = await addProjectMaintainer(
    request,
    project.id,
    `mina-${RUN}`,
    'Mina Maintainer',
    'Reviewer@1234',
  )
  const approval = await request.post(
    `/api/v1/projects/${encodeURIComponent(project.id)}/promotions/${promotionID}/approvals`,
    { headers: { Authorization: `Bearer ${reviewerToken}` }, data: { decision: 'approved' } },
  )
  expect(approval.status(), await approval.text()).toBe(201)
  await expect
    .poll(
      async () => {
        const workspace = await getWorkspace(request, project.id)
        return workspace.promotions?.find((entry) => entry.id === promotionID)?.status ?? ''
      },
      { timeout: 30_000, intervals: [1000, 2000] },
    )
    .toBe('approved')

  await page.reload()
  await expect(page.getByTestId('workspace-tab-delivery')).toBeVisible({ timeout: 120_000 })
  await openTab(page, 'delivery')
  const approvedPromotionRow = page.getByTestId('promotion-row').filter({ hasText: 'Production' }).first()
  await expect(approvedPromotionRow).toContainText('Approved')
  await expect(approvedPromotionRow).toContainText('Mina Maintainer')
  await expect(approvedPromotionRow).toContainText('maintainer')
  await expect(approvedPromotionRow).toContainText('Approval quorum satisfied')

  await approvedPromotionRow.getByRole('button', { name: 'Execute promotion', exact: true }).click()
  await expect(approvedPromotionRow).toContainText(/executing/i, { timeout: 30_000 })
  await expect(approvedPromotionRow).toContainText('Waiting for Argo CD')
  await setArgoStatus(request, appName, {
    sync: { status: 'Synced', revision: candidateSHA },
    health: { status: 'Healthy', message: 'candidate revision healthy' },
    operationState: { phase: 'Succeeded', message: 'candidate synced' },
    summary: { images: [`spm/${repoName}:${candidateSHA.slice(0, 7)}`] },
    resources: [],
  })
  await expect
    .poll(
      async () => {
        const workspace = await getWorkspace(request, project.id)
        return workspace.promotions?.find((entry) => entry.id === promotionID)?.status ?? ''
      },
      { timeout: 150_000, intervals: [2000, 3000, 5000] },
    )
    .toBe('completed')

  await page.reload()
  await expect(page.getByTestId('workspace-tab-delivery')).toBeVisible({ timeout: 120_000 })
  await openTab(page, 'delivery')
  const completedPromotionRow = page.getByTestId('promotion-row').filter({ hasText: 'Production' }).first()
  await expect(completedPromotionRow).toContainText('Completed')
  await expect(completedPromotionRow).toContainText('Promotion completed')
  const candidateRow = page
    .getByTestId('deployment-row')
    .filter({ hasText: appName })
    .filter({ hasText: candidateSHA.slice(0, 12) })
    .first()
  await expect(candidateRow).toBeVisible({ timeout: 30_000 })
  await expect(candidateRow).toContainText('Healthy')
  await expect(candidateRow).toContainText('Synced')

  await candidateRow.getByTestId('deployment-rollback').click()
  const rollbackDialog = page.getByRole('dialog', { name: 'Request rollback' })
  await expect(rollbackDialog).toBeVisible()
  await expect(rollbackDialog).toContainText(candidateSHA.slice(0, 12))
  await rollbackDialog.locator('#rollback-reason').fill('Return to verified main revision')
  await rollbackDialog.getByRole('button', { name: 'Request rollback', exact: true }).click()
  await expect(rollbackDialog).toBeHidden()
  const rollbackRow = page.getByTestId('rollback-row').first()
  await expect(rollbackRow).toContainText(/executing/i)
  await expect(rollbackRow).toContainText(`${candidateSHA.slice(0, 12)} -> ${mergeSHA.slice(0, 12)}`)

  await setArgoStatus(request, appName, {
    sync: { status: 'Synced', revision: mergeSHA },
    health: { status: 'Healthy', message: 'rollback healthy' },
    operationState: { phase: 'Succeeded', message: 'rollback synced' },
    summary: { images: [`spm/${repoName}:${mergeSHA.slice(0, 7)}`] },
    resources: [],
  })
  await expect
    .poll(
      async () => {
        const workspace = await getWorkspace(request, project.id)
        return workspace.deployment_rollbacks?.[0]?.status ?? ''
      },
      { timeout: 150_000, intervals: [2000, 3000, 5000] },
    )
    .toBe('completed')

  await page.reload()
  await expect(page.getByTestId('workspace-tab-delivery')).toBeVisible({ timeout: 120_000 })
  await openTab(page, 'delivery')
  const completedRollbackRow = page.getByTestId('rollback-row').first()
  await expect(completedRollbackRow).toContainText('Completed')
  await expect(completedRollbackRow).toContainText('Rollback completed')
  await expect(completedRollbackRow).toContainText(
    `${candidateSHA.slice(0, 12)} -> ${mergeSHA.slice(0, 12)}`,
  )
  const restoredRow = page
    .getByTestId('deployment-row')
    .filter({ hasText: appName })
    .filter({ hasText: mergeSHA.slice(0, 12) })
    .first()
  await expect(restoredRow).toContainText('Healthy')
  await expectAccessible(page, 'delivery')

  // -----------------------------------------------------------------------
  // Sprint and report import close the planning/test reporting loop.
  // -----------------------------------------------------------------------
  await openTab(page, 'reports')
  await expect(page.getByRole('heading', { name: 'Reports & release control' })).toBeVisible()
  await page.getByRole('button', { name: 'Sprint', exact: true }).click()
  const sprintDialog = page.getByRole('dialog', { name: 'Plan a sprint' })
  await sprintDialog.locator('#sprint-name').fill(SPRINT_NAME)
  await sprintDialog.locator('#sprint-goal').fill('Ship traceable saved-card checkout.')
  await sprintDialog.locator('#sprint-capacity').fill('24')
  await sprintDialog.locator('#sprint-start').fill(SPRINT_START)
  await sprintDialog.locator('#sprint-end').fill(SPRINT_END)
  await sprintDialog.getByRole('button', { name: 'Create sprint' }).click()
  await expect(sprintDialog).toBeHidden()

  const sprintCard = page.getByTestId('sprint-row').filter({ hasText: SPRINT_NAME }).first()
  await expect(sprintCard).toBeVisible()
  await expect(sprintCard).toContainText('Planned')
  await sprintCard.getByRole('button', { name: 'Start', exact: true }).click()
  const startDialog = page.getByRole('dialog', { name: 'Start sprint' })
  await startDialog.getByRole('button', { name: 'Start sprint' }).click()
  await expect(startDialog).toBeHidden()
  await expect(sprintCard).toContainText('Active')

  await openTab(page, 'board')
  await page.getByText(TASK_TITLE, { exact: true }).first().click()
  const taskDrawer = page.getByRole('dialog', { name: TASK_TITLE })
  await expect(taskDrawer).toBeVisible()
  await taskDrawer.getByRole('button', { name: 'Edit', exact: true }).click()
  const taskEditDialog = page.getByRole('dialog', { name: /· Task$/ })
  await taskEditDialog.locator('#item-sprint').selectOption({ label: SPRINT_NAME })
  await taskEditDialog.getByRole('button', { name: 'Save work item' }).click()
  await expect(taskEditDialog).toBeHidden()

  await openTab(page, 'reports')
  await expect(sprintCard).toContainText('Active')
  await expect(sprintCard.getByText(/0\/1 items/)).toBeVisible()

  await sprintCard.getByRole('button', { name: 'Metrics', exact: true }).click()
  const metricsDialog = page.getByRole('dialog', { name: `Sprint metrics · ${SPRINT_NAME}` })
  await expect(metricsDialog.getByText('Committed', { exact: true })).toBeVisible()
  await expect(metricsDialog.getByText('Completed', { exact: true })).toBeVisible()
  await expect(metricsDialog.getByText('Velocity', { exact: true })).toBeVisible()
  await metricsDialog.getByRole('button', { name: 'Close', exact: true }).click()
  await expect(metricsDialog).toBeHidden()

  await sprintCard.getByRole('button', { name: 'Close', exact: true }).click()
  const closeDialog = page.getByRole('dialog', { name: 'Close sprint' })
  await expect(closeDialog).toContainText('1 incomplete')
  await expect(closeDialog).toContainText(TASK_TITLE)
  await closeDialog.getByRole('button', { name: 'Close sprint' }).click()
  await expect(closeDialog).toBeHidden()
  await expect(sprintCard).toContainText('Completed')
  await expect(sprintCard).toContainText('1 carried over')

  await page.getByRole('button', { name: 'Import results' }).click()
  const importDialog = page.getByRole('dialog', { name: 'Import automated test results' })
  await importDialog.locator('#import-environment').selectOption({ label: 'Staging' })
  await selectByText(importDialog.locator('#import-feature'), FEATURE_TITLE)
  await importDialog.locator('#import-run-id').fill(`e2e-run-${RUN}`)
  const junit = `<?xml version="1.0" encoding="UTF-8"?>
<testsuites>
  <testsuite name="e2e" tests="2">
    <testcase classname="e2e.traceability" name="${CASE_TITLE}" time="0.12" />
    <testcase classname="e2e.health" name="Automated health smoke ${RUN}" time="0.08" />
  </testsuite>
</testsuites>`
  await importDialog.locator('#import-file').setInputFiles({
    name: 'junit-e2e.xml',
    mimeType: 'application/xml',
    buffer: Buffer.from(junit),
  })
  await importDialog.getByRole('button', { name: 'Import results' }).click()
  await expect(importDialog.getByText('2 result(s): 1 matched, 1 created, 0 unmatched.')).toBeVisible()
  // Replaying the same CI run ID is idempotent and reports the duplicate
  // without creating a second run or additional results.
  await importDialog.getByRole('button', { name: 'Import results' }).click()
  await expect(importDialog.getByTestId('import-duplicate')).toBeVisible()
  await expect(importDialog.getByText('2 result(s): 1 matched, 1 created, 0 unmatched.')).toBeVisible()
  await importDialog.getByRole('button', { name: 'Close', exact: true }).click()
  await expect(importDialog).toBeHidden()

  // Imported passing results clear the test gate; the open critical defect still
  // blocks release sign-off until it is worked through its bug workflow.
  const readinessButton = page.getByRole('button', { name: new RegExp(RELEASE_NAME) })
  await expect(readinessButton).toContainText('Blocked')
  await expect(page.getByText('2/2 latest test results passed')).toBeVisible()
  await expect(page.getByText('1 open critical bug(s), 1 open in total')).toBeVisible()

  await openTab(page, 'board')
  await page.getByText(BUG_TITLE, { exact: true }).first().click()
  const bugDrawer = page.getByRole('dialog', { name: BUG_TITLE })
  await expect(bugDrawer).toBeVisible()
  await bugDrawer.getByRole('button', { name: 'Edit', exact: true }).click()
  const bugEditDialog = page.getByRole('dialog', { name: /· Bug$/ })
  await expect(bugEditDialog).toBeVisible()
  for (const status of ['Triaged', 'In progress', 'Fixed', 'Verified', 'Closed']) {
    await bugEditDialog.getByRole('button', { name: new RegExp(`→ ${status}$`) }).click()
  }
  await expect(bugEditDialog.getByText('Closed', { exact: true }).first()).toBeVisible()
  await bugEditDialog.getByRole('button', { name: 'Cancel', exact: true }).click()
  await expect(bugEditDialog).toBeHidden()

  await openTab(page, 'reports')
  await expect(readinessButton).toContainText('Ready')
  await expect(page.getByText('No open defects in the release scope')).toBeVisible()
  await expect(page.getByText('Delivery evidence', { exact: true })).toBeVisible()
  await expectAccessible(page, 'reports')

  // Sign-off records evidence for the in-progress release, then the release
  // moves to released without a free-form status edit.
  await openTab(page, 'delivery')
  await expect(releaseRow).toContainText('In progress')
  await releaseRow.getByRole('button', { name: 'Sign off', exact: true }).click()
  const signOffDialog = page.getByRole('dialog', { name: 'Release sign-off' })
  await expect(signOffDialog.getByText('Ready', { exact: true })).toBeVisible()
  await signOffDialog
    .locator('#sign-off-evidence')
    .fill('Regression suite green; no open critical bugs; release notes approved.')
  await signOffDialog.getByRole('button', { name: 'Record sign-off' }).click()
  await expect(signOffDialog).toBeHidden()
  await expect(releaseRow).toContainText('Signed off')
  await releaseRow.getByRole('button', { name: 'Mark released', exact: true }).click()
  await expect(releaseRow).toContainText('Released')

  await openTab(page, 'reports')
  const downloadPromise = page.waitForEvent('download')
  await page.getByRole('button', { name: /Coverage CSV/ }).click()
  const download = await downloadPromise
  expect(download.suggestedFilename()).toContain('features')

  // Prepare an open pull request plus CODEOWNERS policy so the review workflow
  // can be exercised in the Code tab after the original change is merged.
  await putGiteaFile(
    request,
    repoName,
    '.github/CODEOWNERS',
    '*.md @org/platform-reviewers\n',
    `chore: add codeowners ${RUN}`,
    'main',
  )
  await openTab(page, 'delivery')
  await page.getByRole('button', { name: 'Merge policy' }).click()
  const policyDialog = page.getByRole('dialog', { name: 'Merge policy' })
  await expect(policyDialog.getByTestId('merge-policy-method-merge')).toBeChecked()
  await expect(policyDialog.getByTestId('merge-policy-method-squash')).toBeChecked()
  await expect(policyDialog.getByTestId('merge-policy-method-rebase')).toBeChecked()
  await expect(policyDialog.getByTestId('merge-policy-default-method')).toHaveValue('merge')
  await policyDialog.getByTestId('merge-policy-codeowners').check()
  await policyDialog.getByRole('button', { name: 'Save policy' }).click()
  await expect(policyDialog).toBeHidden()
  await page.getByRole('button', { name: 'Branch', exact: true }).first().click()
  const reviewBranchDialog = page.getByRole('dialog', { name: 'Link branch' })
  await selectByText(reviewBranchDialog.locator('#new-branch-item'), TASK_TITLE)
  await reviewBranchDialog.locator('#new-branch-name').fill(REVIEW_BRANCH_NAME)
  await reviewBranchDialog.getByRole('button', { name: 'Link branch' }).click()
  await expect(reviewBranchDialog).toBeHidden()
  await putGiteaFile(
    request,
    repoName,
    `.spm/${RUN}-review.md`,
    `# SPM E2E review evidence\n\nreview ${RUN}\n`,
    `test: add review evidence ${RUN}`,
    REVIEW_BRANCH_NAME,
  )
  await page.getByRole('button', { name: 'PR', exact: true }).first().click()
  const reviewPrDialog = page.getByRole('dialog', { name: 'Open pull request' })
  await reviewPrDialog.locator('#pr-title').fill(REVIEW_PR_TITLE)
  await reviewPrDialog.locator('#pr-description').fill('Open review workflow evidence.')
  await selectByText(reviewPrDialog.locator('#pr-item'), TASK_TITLE)
  await selectByText(reviewPrDialog.locator('#pr-source'), REVIEW_BRANCH_NAME)
  await reviewPrDialog.getByRole('button', { name: 'Open PR' }).click()
  await expect(reviewPrDialog).toBeHidden()
  await expect(page.getByText(new RegExp(`#\\d+ ${REVIEW_PR_TITLE}`)).first()).toBeVisible()

  // -----------------------------------------------------------------------
  // In-app Code browser: real repository, tree/file, highlighting, blame,
  // permalinks, file history, download, branches, commits, tags and PRs.
  // -----------------------------------------------------------------------
  await page.context().grantPermissions(['clipboard-read', 'clipboard-write'])
  await openTab(page, 'code')
  await expect(page.getByRole('heading', { name: 'Code', exact: true })).toBeVisible()
  const repoPicker = page.getByRole('combobox', { name: 'Repository' })
  await expect(repoPicker.locator('option:checked')).toHaveText(repoName)
  await page.getByRole('button', { name: 'Sync', exact: true }).click()
  await expect(page.getByText('Synced', { exact: true })).toBeVisible({ timeout: 30_000 })
  await page.getByRole('button', { name: 'deploy', exact: true }).click()
  await expect(page.getByText('configmap.yaml', { exact: true })).toBeVisible()
  await page.getByText('configmap.yaml', { exact: true }).click()
  await expect(page.getByTestId('code-file-path')).toHaveText('deploy/configmap.yaml')
  await expect(page.getByText(`SPM E2E delivery evidence ${RUN}`)).toBeVisible()
  await expect(page.getByTestId('code-row-1')).toBeVisible()
  await expect(page.locator('#code-line-1')).toHaveAttribute(
    'href',
    /file=(deploy%2Fconfigmap\.yaml|deploy\/configmap\.yaml)/,
  )
  await expect(page.locator('#code-line-1')).toHaveAttribute('href', /line=1/)
  await expect(page.locator('#code-line-1')).toHaveAttribute('href', /ref=main/)

  // Copy uses the authenticated SPM API data and browser clipboard.
  await page.getByTestId('code-copy').click()
  await expect(page.getByText('File contents copied.')).toBeVisible()
  await expect.poll(() => page.evaluate(() => navigator.clipboard.readText())).toBe(DEPLOY_MANIFEST)

  // Raw mode disables highlighting but keeps the source readable.
  await page.getByTestId('code-raw-toggle').click()
  await expect(page.getByTestId('code-raw-toggle')).toHaveAttribute('aria-pressed', 'true')
  await expect(page.getByText(`SPM E2E delivery evidence ${RUN}`)).toBeVisible()
  await page.getByTestId('code-raw-toggle').click()

  // Blame shows author/time metadata and the line permalink preserves context.
  await page.getByTestId('code-blame-toggle').click()
  const blameLine = page.getByTestId('code-blame-line-1')
  await expect(blameLine).toBeVisible()
  await expect(blameLine).toHaveAttribute('title', /deploy: add Argo CD demo manifest/)
  await expect(blameLine).toContainText('·')
  await page.locator('#code-line-1').click()
  await expect(page).toHaveURL(/line=1/)
  await expect(page).toHaveURL(/blame=1/)
  const permalink = page.url()
  await expect.poll(() => page.evaluate(() => navigator.clipboard.readText())).toBe(permalink)

  // A fresh load of the permalink reopens the file, line and blame state.
  await page.goto(permalink)
  await expect(page.getByTestId('code-file-path')).toHaveText('deploy/configmap.yaml')
  await expect(page.getByTestId('code-blame-line-1')).toHaveAttribute(
    'title',
    /deploy: add Argo CD demo manifest/,
  )
  await expect(page.getByText(`SPM E2E delivery evidence ${RUN}`)).toBeVisible()

  // File history filters the commit list and can be cleared.
  await page.getByTestId('code-history').click()
  await expect(page.getByText('File history for', { exact: false })).toBeVisible()
  await expect(page.getByText('deploy/configmap.yaml', { exact: true })).toBeVisible()
  await expect(page.getByText(`deploy: add Argo CD demo manifest ${RUN}`)).toBeVisible()
  await page.getByRole('button', { name: 'Show all commits' }).click()
  await expect(page.getByText('File history for', { exact: false })).toHaveCount(0)
  await expect(page.getByText(`deploy: add Argo CD demo manifest ${RUN}`)).toBeVisible()

  // Download streams the raw file through SPM, not Gitea directly.
  await page.getByRole('button', { name: /^Source/ }).click()
  await expect(page.getByTestId('code-file-path')).toHaveText('deploy/configmap.yaml')
  const fileDownloadPromise = page.waitForEvent('download')
  await page.getByTestId('code-download').click()
  const fileDownload = await fileDownloadPromise
  expect(fileDownload.suggestedFilename()).toBe('configmap.yaml')

  await page.getByRole('button', { name: /^Branches/ }).click()
  const branchRow = page.locator(`[id="code-branch-${BRANCH_NAME}"]`)
  await expect(branchRow).toBeVisible()
  await page.getByRole('button', { name: /^Commits/ }).click()
  await expect(page.getByText(`deploy: add Argo CD demo manifest ${RUN}`)).toBeVisible()
  await page.getByRole('button', { name: /^Tags/ }).click()
  const tagRow = page.locator(`[id="code-tag-${TAG_NAME}"]`)
  await expect(tagRow).toBeVisible()
  await expect(tagRow).toContainText(`e2e release tag ${RUN}`)

  // Provider-local code search builds the branch index, filters by path and
  // language, returns a safe snippet and jumps to the matched file line.
  await page.getByRole('button', { name: /^Search/ }).click()
  await expect(page.getByRole('heading', { name: 'Provider-local code search' })).toBeVisible()
  await expect(page.getByTestId('code-search-status')).toBeVisible({ timeout: 30_000 })
  await page.getByTestId('code-search-index').click()
  await expect(page.getByTestId('code-search-status')).toContainText(/Indexed \d+ files/, {
    timeout: 60_000,
  })
  await page.getByTestId('code-search-query').fill(`SPM E2E delivery evidence ${RUN}`)
  await page.getByTestId('code-search-path').fill('deploy/')
  await page.getByTestId('code-search-language').selectOption('yaml')
  await page.getByTestId('code-search-submit').click()
  const codeSearchResult = page.getByTestId('code-search-result-0')
  await expect(codeSearchResult).toBeVisible({ timeout: 30_000 })
  await expect(codeSearchResult).toContainText('deploy/configmap.yaml')
  await expect(codeSearchResult).toContainText('L6')
  await expect(codeSearchResult).toContainText('main')
  await expect(codeSearchResult).toContainText(`SPM E2E delivery evidence ${RUN}`)
  await expectAccessible(page, 'code search')
  await codeSearchResult.click()
  await expect(page.getByTestId('code-file-path')).toHaveText('deploy/configmap.yaml')
  await expect(page.getByTestId('code-row-6')).toContainText(`SPM E2E delivery evidence ${RUN}`)
  await expect(page.getByTestId('code-row-6')).toHaveClass(/bg-amber-50/)

  await page.getByRole('button', { name: /^Pull requests/ }).click()
  const prTitlePattern = new RegExp(`#\\d+ Implement ${FEATURE_TITLE}`)
  await expect(page.getByText(prTitlePattern)).toBeVisible({ timeout: 30_000 })
  await page.getByTestId('pr-filter-state').selectOption('merged')
  await expect(page.getByText(prTitlePattern)).toBeVisible({ timeout: 30_000 })
  await page.getByTestId('pr-filter-reset').click()
  await expect(page.getByText(prTitlePattern)).toBeVisible({ timeout: 30_000 })
  await expectAccessible(page, 'code')

  // Review workflow on the open PR: teams, reviewer assignment, queue,
  // suggestions, stale anchors after a push and resolve/reopen.
  const reviewTitlePattern = new RegExp(`#\\d+ ${REVIEW_PR_TITLE}`)
  await page.getByTestId('pr-teams-open').click()
  const teamsDialog = page.getByRole('dialog', { name: 'Review teams' })
  await teamsDialog.getByTestId('pr-team-name').fill('Platform Reviewers')
  await teamsDialog.getByTestId('pr-team-slug').fill('platform-reviewers')
  await teamsDialog.getByTestId('pr-team-members').fill('admin')
  await teamsDialog.getByTestId('pr-team-create').click()
  await expect(teamsDialog.getByTestId('pr-team-row-platform-reviewers')).toBeVisible()
  await teamsDialog.getByRole('button', { name: 'Close', exact: true }).click()
  await expect(teamsDialog).toBeHidden()

  await expect(page.getByRole('button', { name: reviewTitlePattern })).toBeVisible({ timeout: 30_000 })
  await page.getByRole('button', { name: reviewTitlePattern }).click()
  await expect(page.getByTestId('pr-reviewers')).toBeVisible({ timeout: 30_000 })
  const codeownersCard = page.getByTestId('pr-codeowners')
  await expect(codeownersCard).toBeVisible()
  await expect(codeownersCard).toContainText('*.md')
  await expect(codeownersCard).toContainText('@org/platform-reviewers')
  await expect(codeownersCard).toContainText('owner approval required')
  await expect(page.getByTestId('pr-merge-box')).toContainText('Code owner approval')
  await expect(page.getByTestId('pr-merge-methods')).toContainText('merge, squash, rebase')
  await expect(page.getByTestId('pr-merge-blocked-hint')).toContainText('Code owner approval')
  await expect(page.getByTestId('pr-merge-button')).toBeDisabled()

  await page.getByTestId('pr-reviewer-input').fill('admin')
  await page.getByTestId('pr-reviewer-team-select').selectOption('platform-reviewers')
  await page.getByTestId('pr-reviewer-add').click()
  await expect(page.getByTestId('pr-remove-reviewer-admin')).toBeVisible()
  await expect(page.getByTestId('pr-remove-team-platform-reviewers')).toBeVisible()

  await page.getByTestId('pr-detail-back').click()
  await expect(page.getByTestId('pr-review-queue')).toBeVisible()
  await page.getByTestId('pr-review-queue').getByRole('button', { name: 'Refresh' }).click()
  const queueItem = page
    .getByTestId('pr-review-queue')
    .locator('button')
    .filter({ hasText: REVIEW_PR_TITLE })
    .first()
  await expect(queueItem).toBeVisible({ timeout: 30_000 })
  await expect(queueItem).toContainText('pending')
  await queueItem.click()
  await expect(page.getByTestId('pr-reviewers')).toBeVisible()

  await page.getByTestId('pr-thread-new').click()
  await page.getByTestId('pr-thread-path').fill(`.spm/${RUN}-review.md`)
  await page.getByTestId('pr-thread-line').fill('1')
  await page.getByTestId('pr-thread-body').fill(`Please capture review evidence ${RUN}`)
  await page.getByTestId('pr-thread-suggestion').fill(`# Suggested review evidence ${RUN}`)
  await page.getByTestId('pr-thread-submit').click()
  await expect(page.getByTestId('pr-thread-suggestion-view')).toContainText(
    `# Suggested review evidence ${RUN}`,
  )
  const threadCard = page.locator('article[data-testid^="pr-thread-"]').first()
  await expect(threadCard).toContainText('Open')
  await expect(threadCard.getByTestId('pr-thread-stale')).toHaveCount(0)

  await putGiteaFile(
    request,
    repoName,
    `.spm/${RUN}-review.md`,
    `# SPM E2E review evidence\n\nreview ${RUN}\nupdated\n`,
    `test: update review evidence ${RUN}`,
    REVIEW_BRANCH_NAME,
  )
  await page.getByTestId('pr-detail-refresh').click()
  await expect(threadCard.getByTestId('pr-thread-stale')).toBeVisible({ timeout: 30_000 })
  await expect(threadCard).toContainText('Stale anchor')
  await page.getByTestId('pr-thread-toggle').click()
  await expect(threadCard).toContainText('Resolved')
  await expect(threadCard.getByTestId('pr-thread-stale')).toHaveCount(0)
  await page.getByTestId('pr-thread-toggle').click()
  await expect(threadCard).toContainText('Open')
  await expect(threadCard.getByTestId('pr-thread-stale')).toBeVisible()

  await page.getByTestId('pr-remove-reviewer-admin').click()
  await expect(page.getByTestId('pr-remove-reviewer-admin')).toHaveCount(0)
  await page.getByTestId('pr-remove-team-platform-reviewers').click()
  await expect(page.getByTestId('pr-remove-team-platform-reviewers')).toHaveCount(0)
  await expectAccessible(page, 'code review')
  await page.getByTestId('pr-detail-back').click()
  await expect(page.getByTestId('pr-review-queue')).toBeVisible()

  // Detail tabs: conversation timeline, commits, checks, logs and split diff.
  await page.getByRole('button', { name: prTitlePattern }).first().click()
  await expect(page.getByTestId('pr-detail-back')).toBeVisible()
  await expect(page.getByTestId('pr-timeline')).toBeVisible({ timeout: 30_000 })
  await expect(page.getByTestId('pr-timeline')).toContainText('opened this pull request')

  await page.getByTestId('pr-tab-commits').click()
  await expect(page.getByTestId('pr-commits')).toContainText(
    `test: add branch evidence ${RUN}`,
    { timeout: 30_000 },
  )

  await page.getByTestId('pr-tab-checks').click()
  await expect(page.getByTestId('pr-checks')).toBeVisible({ timeout: 60_000 })
  await expect(page.getByTestId('pr-checks-summary')).toContainText('checks')
  const firstCheck = page
    .getByTestId('pr-checks')
    .locator('article')
    .filter({ has: page.getByTestId('pr-check-log') })
    .first()
  await expect(firstCheck).toContainText('Passed')
  await expect(firstCheck.getByTestId('pr-check-commit')).toBeVisible()
  await firstCheck.getByTestId('pr-check-log').click()
  await expect(page.getByTestId('pr-log-content')).toContainText(
    `SPM E2E CI evidence ${RUN}`,
    { timeout: 30_000 },
  )
  await page.getByRole('dialog').getByRole('button', { name: 'Close', exact: true }).click()
  await expect(page.getByRole('dialog')).toBeHidden()

  await page.getByTestId('pr-tab-files').click()
  await expect(page.getByTestId('pr-files')).toContainText(
    `.spm/${RUN}-branch.md`,
    { timeout: 30_000 },
  )
  await expect(page.getByTestId('pr-files')).toContainText('# SPM E2E evidence')
  await page.getByTestId('pr-file-viewed-0').check()
  await expect(page.getByTestId('pr-file-viewed-0')).toBeChecked()
  await page.getByTestId('pr-diff-split').click()
  await expect(page.getByTestId('pr-diff-split')).toHaveAttribute('aria-pressed', 'true')
  await page.getByTestId('pr-file-toggle-0').click()
  await expect(page.getByTestId('pr-file-row-0')).not.toContainText('# SPM E2E evidence')
  await page.getByTestId('pr-file-toggle-0').click()
  await expect(page.getByTestId('pr-file-row-0')).toContainText('# SPM E2E evidence')
  await expectAccessible(page, 'code')

  // -----------------------------------------------------------------------
  // Traceability: one feature row with no gaps and complete delivery health.
  // -----------------------------------------------------------------------
  await openTab(page, 'traceability')
  await expect(page.getByRole('heading', { name: 'Traceability matrix' })).toBeVisible()
  await expect(page.getByRole('button', { name: /refresh/i })).toHaveCount(0)
  const featureRow = page.getByRole('row').filter({ hasText: FEATURE_TITLE })
  await expect(featureRow).toBeVisible()
  await expect(featureRow).toContainText('1 story')
  await expect(featureRow).toContainText('2 PRs')
  await expect(featureRow).toContainText('Chain complete')
  await expect(page.getByText('Every feature has a complete requirement-to-health chain.')).toBeVisible()
  await expect(page.getByText('0 gaps', { exact: true })).toBeVisible()
  // TST-05: both linked cases have passing latest results, so the feature is
  // covered and each case links to its exact run/result evidence.
  await expect(featureRow.getByTestId('coverage-status')).toHaveText('Covered')
  await expect(featureRow).toContainText('2/2 passed')
  await expect(featureRow.getByTestId('coverage-evidence-link')).toHaveCount(2)
  await expect(page.getByTestId('coverage-gap-count')).toContainText('0 coverage gaps')
  // TST-05: the manual run failed CASE_TITLE and the imported JUnit run
  // passed it, so the windowed history surfaces it as flaky with both exact
  // pass/fail evidence entries.
  const flakyPanel = page
    .locator('section')
    .filter({ has: page.getByRole('heading', { name: /Flaky tests/ }) })
  await expect(flakyPanel).toContainText('1 flaky')
  await expect(flakyPanel).toContainText(CASE_TITLE)
  await expect(flakyPanel).toContainText('1 passed · 1 failed / 2')
  await expect(flakyPanel.getByRole('button', { name: /Failed/ })).toBeVisible()
  await expect(flakyPanel.getByRole('button', { name: /Passed/ })).toBeVisible()
  await expectAccessible(page, 'traceability')

  // Marking the feature not applicable removes it from coverage gaps; removing
  // the exception restores the computed covered status.
  await featureRow.getByRole('button', { name: 'Mark N/A' }).click()
  const coverageExceptionDialog = page.getByRole('dialog', { name: 'Not applicable for test coverage' })
  await coverageExceptionDialog.locator('#coverage-exception-reason').fill('E2E documentation-only feature exception')
  await coverageExceptionDialog.getByRole('button', { name: 'Save exception' }).click()
  await expect(coverageExceptionDialog).toBeHidden()
  await expect(featureRow.getByTestId('coverage-status')).toHaveText('Not applicable')
  await featureRow.getByRole('button', { name: 'Edit N/A reason' }).click()
  await expect(coverageExceptionDialog).toBeVisible()
  await coverageExceptionDialog.getByRole('button', { name: 'Remove exception' }).click()
  await expect(coverageExceptionDialog).toBeHidden()
  await expect(featureRow.getByTestId('coverage-status')).toHaveText('Covered')

  // Opening a matrix evidence cell lands on the exact run result and case.
  await featureRow.getByTestId('coverage-evidence-link').first().click()
  await expect(page).toHaveURL(/tab=tests/)
  await expect(page).toHaveURL(/run=/)
  await expect(page).toHaveURL(/result=/)
  await expect(page).toHaveURL(/case=/)
  const activeResult = page.locator('[data-testid="test-result"][data-active-result="true"]')
  await expect(activeResult).toHaveCount(1)
  await expect(activeResult).toBeVisible()
  await expect(activeResult).toContainText('Imported from junit')

  expect(expectedConsoleErrors, 'simulated 500 console logs').toHaveLength(1)
  expect(expectedConflictErrors, 'duplicate-defect 409 console logs').toHaveLength(1)
  expect(browserErrors, `browser errors: ${browserErrors.join('\n')}`).toEqual([])
  expect(externalRequests, `external browser requests: ${externalRequests.join('\n')}`).toEqual([])
})
