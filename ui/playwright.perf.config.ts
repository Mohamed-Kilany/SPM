import { defineConfig } from '@playwright/test'
import base from './playwright.config'

// Separate entry point for the 2,000-card board stress spec. Its frame-rate and
// interaction budgets depend on the host, so it is deliberately excluded from
// the required functional gate and run on demand:
//
//   npm run test:e2e:perf
export default defineConfig({
  ...base,
  testIgnore: [],
  testMatch: ['**/board-scale.spec.ts'],
  reporter: [['list']],
})
