<script setup lang="ts">
import { computed, onMounted, ref, watch } from 'vue'
import { api } from '../../api/client'
import { useWorkspaceStore } from '../../stores/workspaceStore'
import type { DoraMetrics } from '../../types/workspace'

const store = useWorkspaceStore()
const windows = [7, 30, 90] as const
const days = ref<number>(30)
const metrics = ref<DoraMetrics | null>(null)
const loading = ref(false)
const error = ref('')
let requestToken = 0

async function load(): Promise<void> {
  if (!store.projectId) return
  const token = ++requestToken
  loading.value = true
  error.value = ''
  try {
    const next = await api.getDoraMetrics(store.projectId, days.value)
    if (token === requestToken) metrics.value = next
  } catch (err) {
    if (token === requestToken) {
      error.value = err instanceof Error ? err.message : 'Failed to load DORA metrics'
    }
  } finally {
    if (token === requestToken) loading.value = false
  }
}

function selectWindow(value: number): void {
  if (days.value === value) return
  days.value = value
  void load()
}

onMounted(() => void load())
watch(() => store.projectId, () => void load())
watch(
  () => store.workspace?.revision,
  (next, previous) => {
    if (next !== undefined && previous !== undefined && next !== previous) void load()
  },
)

const latestEvidence = computed(() =>
  [...(metrics.value?.deployments ?? [])].reverse().slice(0, 8),
)

function hoursLabel(seconds: number | null, hours: number | null): string {
  const value = hours ?? (seconds === null ? null : seconds / 3600)
  if (value === null || !Number.isFinite(value)) return 'No resolved data'
  return `${value.toFixed(value >= 100 ? 0 : 1)} h`
}

function rateLabel(rate: number | null): string {
  if (rate === null || !Number.isFinite(rate)) return 'No deployments'
  return `${(rate * 100).toFixed(1)}%`
}

function frequencyLabel(perWeek: number): string {
  if (!Number.isFinite(perWeek)) return '0'
  return `${perWeek.toFixed(2)} / week`
}

function utcTime(value: string): string {
  const date = new Date(value)
  if (Number.isNaN(date.getTime())) return '—'
  return `${date.toISOString().slice(0, 16).replace('T', ' ')} UTC`
}
</script>

<template>
  <section class="card p-5" data-testid="dora-dashboard" aria-labelledby="dora-title">
    <div class="flex flex-wrap items-start justify-between gap-3">
      <div>
        <h3 id="dora-title" class="text-sm font-semibold text-slate-900">DORA metrics</h3>
        <p class="mt-1 text-xs text-slate-600">
          Production deployments in a rolling UTC window of whole days. Metrics are computed from
          observed builds and deployments.
        </p>
      </div>
      <div class="flex flex-wrap items-center gap-1" role="group" aria-label="DORA window">
        <button
          v-for="option in windows"
          :key="option"
          type="button"
          class="rounded-lg px-2.5 py-1 text-xs font-semibold ring-1 transition"
          :class="
            days === option
              ? 'bg-indigo-600 text-white ring-indigo-600'
              : 'bg-white text-slate-600 ring-slate-200 hover:text-slate-900'
          "
          :aria-pressed="days === option"
          @click="selectWindow(option)"
        >
          {{ option }} days
        </button>
      </div>
    </div>

    <div v-if="error" role="alert" class="mt-4 flex items-start gap-2 rounded-lg bg-red-50 p-3 text-xs text-red-700 ring-1 ring-red-200">
      <p class="flex-1">{{ error }}</p>
      <button type="button" class="font-semibold underline" @click="load">Retry</button>
    </div>

    <div v-else-if="loading && !metrics" class="mt-4 grid gap-3 sm:grid-cols-2 xl:grid-cols-4" aria-hidden="true">
      <div v-for="index in 4" :key="index" class="skeleton h-24 rounded-xl" />
    </div>

    <template v-else-if="metrics">
      <p class="mt-3 text-[10px] text-slate-500" data-testid="dora-window">
        {{ utcTime(metrics.window.from) }} to {{ utcTime(metrics.window.to) }} ·
        {{ metrics.window.days }} days ({{ metrics.window.timezone }})
      </p>
      <dl class="mt-3 grid gap-3 sm:grid-cols-2 xl:grid-cols-4">
        <div class="rounded-xl border border-slate-200 bg-slate-50/60 p-3" data-testid="dora-frequency">
          <dt class="text-[10px] font-semibold uppercase tracking-wide text-slate-600">Deployment frequency</dt>
          <dd class="mt-1 text-2xl font-semibold text-slate-900">
            {{ frequencyLabel(metrics.deployment_frequency.per_week) }}
          </dd>
          <dd class="mt-1 text-[10px] text-slate-600">
            {{ metrics.deployment_frequency.per_day.toFixed(2) }} / day ·
            {{ metrics.deployment_frequency.successful_deployments }} successful
          </dd>
        </div>
        <div class="rounded-xl border border-slate-200 bg-slate-50/60 p-3" data-testid="dora-lead-time">
          <dt class="text-[10px] font-semibold uppercase tracking-wide text-slate-600">Lead time (median)</dt>
          <dd class="mt-1 text-2xl font-semibold text-slate-900">
            {{ hoursLabel(metrics.lead_time.median_seconds, metrics.lead_time.median_hours) }}
          </dd>
          <dd class="mt-1 text-[10px] text-slate-600">
            {{ metrics.lead_time.samples }} samples · {{ metrics.lead_time.excluded }} excluded
          </dd>
        </div>
        <div class="rounded-xl border border-slate-200 bg-slate-50/60 p-3" data-testid="dora-cfr">
          <dt class="text-[10px] font-semibold uppercase tracking-wide text-slate-600">Change failure rate</dt>
          <dd class="mt-1 text-2xl font-semibold text-slate-900">
            {{ rateLabel(metrics.change_failure_rate.rate) }}
          </dd>
          <dd class="mt-1 text-[10px] text-slate-600">
            {{ metrics.change_failure_rate.failed_deployments }} of
            {{ metrics.change_failure_rate.total_deployments }} terminal deployments ·
            {{ metrics.change_failure_rate.unresolved_failures }} trailing failures
          </dd>
        </div>
        <div class="rounded-xl border border-slate-200 bg-slate-50/60 p-3" data-testid="dora-mttr">
          <dt class="text-[10px] font-semibold uppercase tracking-wide text-slate-600">Mean time to recovery (median)</dt>
          <dd class="mt-1 text-2xl font-semibold text-slate-900">
            {{ hoursLabel(metrics.mttr.median_seconds, metrics.mttr.median_hours) }}
          </dd>
          <dd class="mt-1 text-[10px] text-slate-600">
            {{ metrics.mttr.resolved_incidents }} resolved ·
            {{ metrics.mttr.unresolved_incidents }} unresolved of {{ metrics.mttr.incidents }}
          </dd>
        </div>
      </dl>

      <details class="mt-4 rounded-xl border border-slate-200 bg-white" data-testid="dora-evidence">
        <summary class="cursor-pointer px-3 py-2 text-xs font-semibold text-slate-700">
          Deployment evidence ({{ metrics.deployments.length }} in window)
        </summary>
        <div v-if="latestEvidence.length" class="overflow-x-auto border-t border-slate-100">
          <table class="w-full min-w-[560px] text-left text-[11px]">
            <caption class="sr-only">
              Latest production deployment evidence used for the DORA metrics window
            </caption>
            <thead>
              <tr class="border-b border-slate-100 text-[10px] uppercase tracking-wide text-slate-500">
                <th scope="col" class="px-3 py-2 font-semibold">Environment</th>
                <th scope="col" class="px-3 py-2 font-semibold">Status</th>
                <th scope="col" class="px-3 py-2 font-semibold">Commit</th>
                <th scope="col" class="px-3 py-2 font-semibold">Completed</th>
                <th scope="col" class="px-3 py-2 font-semibold">Lead time</th>
              </tr>
            </thead>
            <tbody>
              <tr v-for="row in latestEvidence" :key="row.id" class="border-b border-slate-50 last:border-b-0">
                <td class="px-3 py-2 font-medium text-slate-800">{{ row.environment_name }}</td>
                <td class="px-3 py-2 text-slate-600">{{ row.status }}{{ row.rollback ? ' (rollback)' : '' }}</td>
                <td class="px-3 py-2 font-mono text-slate-600">{{ row.commit_sha ? row.commit_sha.slice(0, 10) : '—' }}</td>
                <td class="px-3 py-2 text-slate-600">{{ utcTime(row.completed_at) }}</td>
                <td class="px-3 py-2 text-slate-600">
                  {{ row.lead_time_seconds === null ? '—' : hoursLabel(row.lead_time_seconds, row.lead_time_seconds / 3600) }}
                </td>
              </tr>
            </tbody>
          </table>
        </div>
        <p v-else class="border-t border-slate-100 px-3 py-3 text-xs text-slate-600">
          No terminal production deployments completed in this window.
        </p>
        <p v-if="metrics.deployments.length > latestEvidence.length" class="border-t border-slate-100 px-3 py-2 text-[10px] text-slate-500">
          Showing the latest {{ latestEvidence.length }} of {{ metrics.deployments.length }} deployments.
        </p>
      </details>
    </template>

    <p v-else-if="!loading" class="mt-4 text-xs text-slate-600">No DORA metrics available.</p>
  </section>
</template>
