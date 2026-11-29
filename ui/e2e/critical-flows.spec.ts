import { expect, test, type APIRequestContext, type Page } from '@playwright/test'
import { expectPageAccessible } from './support/axe'

// Independent coverage for the critical flows outside the linked SDLC/STLC
// chain: discovery, project governance, credential rejection and the account
// page. Each flow runs against the real API and UI in the E2E stack and is
// scanned with axe.

const RUN = Date.now().toString(36)
const PROJECT_NAME = `E2E critical ${RUN}`
const SAVED_FILTER = `Critical ${RUN}`

type ProjectInfo = {
  id: string
  name: string
}

let cachedToken = ''
let cachedProjectId = ''

async function adminToken(request: APIRequestContext): Promise<string> {
  if (cachedToken) return cachedToken
  const login = await request.post('/api/v1/auth/login', {
    data: { username: 'admin', password: 'Admin@1234' },
  })
  expect(login.ok(), await login.text()).toBeTruthy()
  cachedToken = ((await login.json()) as { token: string }).token
  return cachedToken
}

async function ensureProject(request: APIRequestContext): Promise<string> {
  if (cachedProjectId) return cachedProjectId
  const token = await adminToken(request)
  const headers = { Authorization: `Bearer ${token}` }
  const created = await request.post('/api/v1/projects', {
    headers,
    data: {
      name: PROJECT_NAME,
      description: `Critical-flow coverage project ${RUN}`,
    },
  })
  expect(created.ok(), await created.text()).toBeTruthy()
  const project = (await created.json()) as ProjectInfo
  cachedProjectId = project.id

  // The workspace read path is the UI's first request. Poll it so a slow
  // projection or Gitea provisioning warning never turns into a flaky page load.
  await expect
    .poll(
      async () => {
        const response = await request.get(`/api/v1/projects/${project.id}/workspace`, {
          headers,
        })
        return response.status()
      },
      { timeout: 90_000, intervals: [1000, 2000, 3000] },
    )
    .toBe(200)

  return cachedProjectId
}

async function signIn(page: Page): Promise<void> {
  await page.goto('/login')
  await page.locator('input[autocomplete="username"]').fill('admin')
  await page.locator('input[autocomplete="current-password"]').fill('Admin@1234')
  await page.getByRole('button', { name: /^Sign in$/ }).click()
  await expect(page).toHaveURL(/\/projects$/)
}

test('search finds a project and saves a reusable filter', async ({ page, request }) => {
  await ensureProject(request)
  await signIn(page)

  await page.goto('/search')
  await expect(page.getByRole('heading', { name: 'Search & filters' })).toBeVisible()

  await page.getByLabel('Search query').fill(PROJECT_NAME)
  await page.getByRole('button', { name: 'Search', exact: true }).click()

  // The project section is rendered from the live search endpoint. Scope to the
  // result link: the query summary above the results also contains the name.
  await expect(
    page.getByRole('link').filter({ hasText: PROJECT_NAME }).first(),
  ).toBeVisible({ timeout: 30_000 })

  await page.getByLabel('Saved filter name').fill(SAVED_FILTER)
  await page.getByRole('button', { name: 'Save', exact: true }).click()
  await expect(page.getByRole('button', { name: SAVED_FILTER, exact: true })).toBeVisible()

  await expectPageAccessible(page, 'search results', test.info())
})

test('project settings persist a description change', async ({ page, request }) => {
  const projectId = await ensureProject(request)
  const description = `Settings verified by the E2E gate ${RUN}`
  await signIn(page)

  await page.goto(`/projects/${encodeURIComponent(projectId)}`)
  await expect(page.getByRole('heading', { name: PROJECT_NAME, exact: true })).toBeVisible({
    timeout: 120_000,
  })
  await page.getByTestId('workspace-tab-settings').click()
  await expect(page.getByRole('heading', { name: 'Settings', exact: true })).toBeVisible()

  // Custom fields can also define a "Description" input. Scope the edit to the
  // project details card so the test edits the project row, not a field.
  const projectDetails = page.locator('section').filter({
    has: page.getByRole('heading', { name: 'Project details', exact: true }),
  })
  await expect(projectDetails).toBeVisible()

  await projectDetails.getByLabel('Description').fill(description)
  await page.getByRole('button', { name: 'Save project', exact: true }).click()
  await expect(page.getByText('Project settings saved.')).toBeVisible()

  // The write must survive a fresh workspace snapshot, not just the local form.
  await page.reload()
  await expect(page.getByRole('heading', { name: PROJECT_NAME, exact: true })).toBeVisible({
    timeout: 120_000,
  })
  await page.getByTestId('workspace-tab-settings').click()
  await expect(projectDetails.getByLabel('Description')).toHaveValue(description)

  await expectPageAccessible(page, 'project settings', test.info())
})

test('invalid credentials are rejected without leaving the login page', async ({ page }) => {
  await page.goto('/login')
  await page.locator('input[autocomplete="username"]').fill('admin')
  await page.locator('input[autocomplete="current-password"]').fill('definitely-not-the-password')
  await page.getByRole('button', { name: /^Sign in$/ }).click()

  await expect(page.getByRole('alert')).toContainText(/invalid username or password/i)
  await expect(page).toHaveURL(/\/login/)
  await expect(page.getByRole('heading', { name: 'Welcome back' })).toBeVisible()

  await expectPageAccessible(page, 'login error', test.info())
})

test('profile shows the current session and saves the account form', async ({ page }) => {
  await signIn(page)
  await page.goto('/profile')
  await expect(page.getByRole('heading', { name: 'Profile & security' })).toBeVisible()
  await expect(page.getByRole('heading', { name: 'Active sessions' })).toBeVisible()
  await expect(page.getByText('This device', { exact: true })).toBeVisible()

  const displayName = page.getByLabel('Display name')
  const current = await displayName.inputValue()
  expect(current.length).toBeGreaterThan(0)
  await displayName.fill(current)
  await page.getByRole('button', { name: 'Save profile', exact: true }).click()
  await expect(page.getByText('Your profile has been saved.')).toBeVisible()

  await expectPageAccessible(page, 'profile', test.info())
})
