import { expect, type Page, type TestInfo } from '@playwright/test'
import AxeBuilder from '@axe-core/playwright'

// WCAG 2.0 A/AA and 2.1 A/AA are the conformance targets the platform claims.
const AXE_TAGS = ['wcag2a', 'wcag2aa', 'wcag21a', 'wcag21aa']

// Moderate and minor findings are reported as evidence but do not fail the
// gate; serious and critical findings do.
const BLOCKING_IMPACTS = new Set(['serious', 'critical'])

export type AxeViolation = {
  id: string
  impact: string | null
  help: string
  helpUrl: string
  nodes: Array<{
    target: string[]
    html: string
    failureSummary: string | undefined
  }>
}

export type AxeReport = {
  label: string
  url: string
  scannedAt: string
  tags: string[]
  blockingImpacts: string[]
  violationCount: number
  blockingCount: number
  violations: AxeViolation[]
  incomplete: AxeViolation[]
  passCount: number
}

function slug(value: string): string {
  return value
    .toLowerCase()
    .replace(/[^a-z0-9]+/g, '-')
    .replace(/^-+|-+$/g, '')
    .slice(0, 60)
}

function targetSelectors(target: ReadonlyArray<unknown>): string[] {
  return target.map((part) => (typeof part === 'string' ? part : JSON.stringify(part)))
}

function summarize(violations: AxeViolation[]): string {
  if (violations.length === 0) return 'none'
  return violations
    .map((violation) => {
      const targets = violation.nodes.map((node) => node.target.join(' ')).join(' | ')
      return `[${violation.impact ?? 'unknown'}] ${violation.id}: ${violation.help} (${targets})`
    })
    .join('\n')
}

/**
 * Scans the current page with axe, attaches the complete report to the test and
 * fails only on serious or critical violations.
 *
 * Toasts fade with opacity; the helper waits for them to auto-dismiss so a
 * mid-transition contrast reading is not reported as a violation.
 */
export async function expectPageAccessible(
  page: Page,
  label: string,
  testInfo: TestInfo,
): Promise<void> {
  await expect(page.getByRole('button', { name: 'Dismiss notification' })).toHaveCount(0, {
    timeout: 9_000,
  })
  await page.waitForTimeout(100)

  const results = await new AxeBuilder({ page }).withTags(AXE_TAGS).analyze()
  const violations: AxeViolation[] = results.violations.map((violation) => ({
    id: violation.id,
    impact: violation.impact ?? null,
    help: violation.help,
    helpUrl: violation.helpUrl,
    nodes: violation.nodes.map((node) => ({
      target: targetSelectors(node.target),
      html: node.html,
      failureSummary: node.failureSummary,
    })),
  }))
  const incomplete: AxeViolation[] = results.incomplete.map((violation) => ({
    id: violation.id,
    impact: violation.impact ?? null,
    help: violation.help,
    helpUrl: violation.helpUrl,
    nodes: violation.nodes.map((node) => ({
      target: targetSelectors(node.target),
      html: node.html,
      failureSummary: node.failureSummary,
    })),
  }))
  const blocking = violations.filter((violation) =>
    BLOCKING_IMPACTS.has(violation.impact ?? ''),
  )
  const report: AxeReport = {
    label,
    url: page.url(),
    scannedAt: new Date().toISOString(),
    tags: AXE_TAGS,
    blockingImpacts: [...BLOCKING_IMPACTS],
    violationCount: violations.length,
    blockingCount: blocking.length,
    violations,
    incomplete,
    passCount: results.passes.length,
  }

  await testInfo.attach(`axe-${slug(label)}`, {
    contentType: 'application/json',
    body: Buffer.from(JSON.stringify(report, null, 2)),
  })

  if (violations.length > blocking.length) {
    testInfo.annotations.push({
      type: 'axe-advisory',
      description: `${label}: ${violations.length - blocking.length} non-blocking axe finding(s) in the attached report.`,
    })
  }

  expect(
    blocking,
    `${label}: axe serious/critical violations\n${summarize(blocking)}`,
  ).toEqual([])
}
