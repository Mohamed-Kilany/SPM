import { describe, expect, it } from 'vitest'
import { isBinaryPatch, parseUnifiedDiff, splitDiffRows } from './diff'

describe('parseUnifiedDiff', () => {
  it('parses hunks with line numbers and counts additions/deletions', () => {
    const patch = `@@ -10,4 +10,5 @@ function greet() {
 const a = 1
-const b = 2
+const b = 3
+const c = 4
 return a + b
@@ -30,2 +31,2 @@
-old
+new`

    const parsed = parseUnifiedDiff(patch)
    expect(parsed.additions).toBe(3)
    expect(parsed.deletions).toBe(2)
    expect(parsed.binary).toBe(false)
    expect(parsed.hunks).toHaveLength(2)

    const first = parsed.hunks[0]
    expect(first.oldStart).toBe(10)
    expect(first.newStart).toBe(10)
    expect(first.lines.map((line) => [line.kind, line.oldNumber, line.newNumber, line.text])).toEqual([
      ['context', 10, 10, 'const a = 1'],
      ['del', 11, null, 'const b = 2'],
      ['add', null, 11, 'const b = 3'],
      ['add', null, 12, 'const c = 4'],
      ['context', 12, 13, 'return a + b'],
    ])
  })

  it('handles omitted counts, CRLF, no-newline markers and binary patches', () => {
    expect(parseUnifiedDiff('@@ -1 +1 @@\r\n-a\r\n+b\r\n\\ No newline at end of file\r\n').hunks[0].lines).toHaveLength(2)
    expect(isBinaryPatch('diff --git a/logo.png b/logo.png\nBinary files /dev/null and b/logo.png differ')).toBe(true)
    expect(parseUnifiedDiff('Binary files a/a.bin and b/a.bin differ').binary).toBe(true)
    expect(parseUnifiedDiff('plain text without a hunk').hunks).toEqual([])
  })

  it('pairs deletions and additions for split view and pads uneven blocks', () => {
    const parsed = parseUnifiedDiff(`@@ -1,4 +1,3 @@
 keep
-old one
-old two
+new one
+new two
+new three
 tail`)
    const rows = splitDiffRows(parsed.hunks[0])
    expect(rows.map((row) => [row.left?.text ?? null, row.right?.text ?? null])).toEqual([
      ['keep', 'keep'],
      ['old one', 'new one'],
      ['old two', 'new two'],
      [null, 'new three'],
      ['tail', 'tail'],
    ])
    expect(rows[1].paired).toBe(true)
    expect(rows[3].paired).toBe(false)
  })
})
