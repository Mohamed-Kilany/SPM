import type { MergePolicy, MergeStrategy, PullRequestMergeBox } from '../types/workspace'

export const MERGE_METHODS: MergeStrategy[] = ['merge', 'squash', 'rebase']

const MERGE_METHOD_LABELS: Record<MergeStrategy, string> = {
  merge: 'Merge commit',
  squash: 'Squash and merge',
  rebase: 'Rebase and merge',
}

export function mergeMethodLabel(method: string): string {
  return MERGE_METHOD_LABELS[method as MergeStrategy] ?? method
}

export function canonicalMergeMethods(values: string[] | undefined): MergeStrategy[] {
  const requested = new Set(values ?? [])
  return MERGE_METHODS.filter((method) => requested.has(method))
}

export function effectiveMergePolicyMethods(policy?: Partial<MergePolicy> | null): {
  allowed: MergeStrategy[]
  defaultMethod: MergeStrategy
} {
  const raw = policy?.allowed_merge_methods
  const canonical = raw === undefined ? [...MERGE_METHODS] : canonicalMergeMethods(raw)
  const allowed = canonical.length ? canonical : ([...MERGE_METHODS] as MergeStrategy[])
  const requested = policy?.default_merge_method
  const defaultMethod =
    requested && allowed.includes(requested)
      ? requested
      : allowed.includes('merge')
        ? 'merge'
        : allowed[0]!
  return { allowed, defaultMethod }
}

export function mergeBoxMethods(box?: PullRequestMergeBox | null): {
  allowed: MergeStrategy[]
  defaultMethod: MergeStrategy
} {
  const canonical =
    box?.allowed_merge_methods === undefined
      ? (['merge'] as MergeStrategy[])
      : canonicalMergeMethods(box.allowed_merge_methods)
  const allowed = canonical.length ? canonical : (['merge'] as MergeStrategy[])
  const requested = box?.default_merge_method
  const defaultMethod =
    requested && allowed.includes(requested)
      ? requested
      : allowed.includes('merge')
        ? 'merge'
        : allowed[0]!
  return { allowed, defaultMethod }
}

export function mergeBoxBlockReason(box?: PullRequestMergeBox | null): string {
  if (!box?.blocked) return ''
  return box.reasons?.length ? box.reasons.join('; ') : 'Merge policy is not satisfied'
}
