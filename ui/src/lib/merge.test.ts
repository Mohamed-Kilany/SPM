import { describe, expect, it } from 'vitest'
import type { MergeStrategy } from '../types/workspace'
import {
  canonicalMergeMethods,
  effectiveMergePolicyMethods,
  mergeBoxBlockReason,
  mergeBoxMethods,
  mergeMethodLabel,
} from './merge'

describe('merge policy helpers', () => {
  it('normalizes settings merge methods in canonical order', () => {
    expect(effectiveMergePolicyMethods()).toEqual({
      allowed: ['merge', 'squash', 'rebase'],
      defaultMethod: 'merge',
    })
    expect(
      effectiveMergePolicyMethods({
        allowed_merge_methods: ['rebase', 'squash', 'octopus'] as unknown as MergeStrategy[],
        default_merge_method: 'squash',
      }),
    ).toEqual({
      allowed: ['squash', 'rebase'],
      defaultMethod: 'squash',
    })
    expect(
      effectiveMergePolicyMethods({
        allowed_merge_methods: ['rebase'],
        default_merge_method: 'merge',
      }),
    ).toEqual({
      allowed: ['rebase'],
      defaultMethod: 'rebase',
    })
    expect(canonicalMergeMethods(['squash', 'merge', 'squash'])).toEqual(['merge', 'squash'])
    expect(mergeMethodLabel('squash')).toBe('Squash and merge')
  })

  it('uses only allowed merge methods from the merge box', () => {
    expect(mergeBoxMethods(undefined)).toEqual({
      allowed: ['merge'],
      defaultMethod: 'merge',
    })
    expect(
      mergeBoxMethods({
        blocked: false,
        reasons: [],
        required_approvals: 0,
        allow_self_approval: false,
        approval_count: 0,
        approvals: [],
        stale_approvals: [],
        changes_requested_by: [],
        linked_work_item: true,
        required_checks_known: true,
        required_checks: [],
        failing_checks: [],
        pending_checks: [],
        allowed_merge_methods: ['merge', 'squash'],
        default_merge_method: 'squash',
      }),
    ).toEqual({
      allowed: ['merge', 'squash'],
      defaultMethod: 'squash',
    })
  })

  it('surfaces explicit blocked reasons', () => {
    expect(mergeBoxBlockReason(null)).toBe('')
    expect(
      mergeBoxBlockReason({
        blocked: true,
        reasons: ['Merge conflict with main', 'Branch behind'],
        required_approvals: 0,
        allow_self_approval: false,
        approval_count: 0,
        approvals: [],
        stale_approvals: [],
        changes_requested_by: [],
        linked_work_item: true,
        required_checks_known: true,
        required_checks: [],
        failing_checks: [],
        pending_checks: [],
      }),
    ).toBe('Merge conflict with main; Branch behind')
  })
})
