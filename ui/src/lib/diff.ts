/**
 * Minimal unified-diff parser used by the pull request review view. It keeps
 * the original hunk text untouched (no HTML is generated) so callers can render
 * patches with escaped Vue interpolation.
 */

export type DiffLineKind = 'context' | 'add' | 'del'

export interface DiffLine {
  kind: DiffLineKind
  oldNumber: number | null
  newNumber: number | null
  text: string
}

export interface DiffHunk {
  header: string
  oldStart: number
  oldLines: number
  newStart: number
  newLines: number
  lines: DiffLine[]
}

export interface ParsedDiff {
  hunks: DiffHunk[]
  additions: number
  deletions: number
  binary: boolean
}

export interface SplitDiffRow {
  left: DiffLine | null
  right: DiffLine | null
  paired: boolean
}

const HUNK_HEADER = /^@@ -(\d+)(?:,(\d+))? \+(\d+)(?:,(\d+))? @@(.*)$/

export function isBinaryPatch(patch: string): boolean {
  return /^(Binary files |GIT binary patch)/m.test(patch)
}

export function parseUnifiedDiff(patch: string): ParsedDiff {
  const result: ParsedDiff = {
    hunks: [],
    additions: 0,
    deletions: 0,
    binary: isBinaryPatch(patch),
  }
  if (!patch) return result
  const lines = patch.replace(/\r\n/g, '\n').split('\n')
  let hunk: DiffHunk | null = null
  let oldRemaining = 0
  let newRemaining = 0
  let oldNumber = 0
  let newNumber = 0

  const finishHunk = () => {
    if (hunk) result.hunks.push(hunk)
    hunk = null
  }

  for (const rawLine of lines) {
    if (rawLine.startsWith('diff --git ')) {
      finishHunk()
      continue
    }
    const header = HUNK_HEADER.exec(rawLine)
    if (header) {
      finishHunk()
      oldNumber = Number.parseInt(header[1], 10)
      oldRemaining = header[2] === undefined ? 1 : Number.parseInt(header[2], 10)
      newNumber = Number.parseInt(header[3], 10)
      newRemaining = header[4] === undefined ? 1 : Number.parseInt(header[4], 10)
      hunk = {
        header: rawLine,
        oldStart: oldNumber,
        oldLines: oldRemaining,
        newStart: newNumber,
        newLines: newRemaining,
        lines: [],
      }
      continue
    }
    if (!hunk) continue
    if (rawLine.startsWith('\\ No newline at end of file')) continue
    if (rawLine.startsWith('--- ') || rawLine.startsWith('+++ ')) continue

    const marker = rawLine[0] ?? ''
    if (marker === '+') {
      hunk.lines.push({
        kind: 'add',
        oldNumber: null,
        newNumber,
        text: rawLine.slice(1),
      })
      newNumber += 1
      newRemaining -= 1
      result.additions += 1
      if (oldRemaining <= 0 && newRemaining <= 0) {
        // Keep collecting in case the provider emitted an unannotated blank
        // context line, but stop only when the next hunk header appears.
      }
      continue
    }
    if (marker === '-') {
      hunk.lines.push({
        kind: 'del',
        oldNumber,
        newNumber: null,
        text: rawLine.slice(1),
      })
      oldNumber += 1
      oldRemaining -= 1
      result.deletions += 1
      continue
    }
    if (marker === ' ' || (rawLine === '' && (oldRemaining > 0 || newRemaining > 0))) {
      hunk.lines.push({
        kind: 'context',
        oldNumber,
        newNumber,
        text: rawLine.slice(1),
      })
      oldNumber += 1
      newNumber += 1
      oldRemaining -= 1
      newRemaining -= 1
      continue
    }
    if (marker === '\\') continue
    // A non-diff line ends the current hunk (for example a trailing blank line
    // after the final hunk).
    if (oldRemaining <= 0 && newRemaining <= 0) {
      finishHunk()
    }
  }
  finishHunk()
  return result
}

/**
 * Pair deletions with additions for side-by-side rendering. Context lines
 * appear on both sides; change blocks are paired line-by-line and padded with
 * empty cells when one side has fewer lines.
 */
export function splitDiffRows(hunk: DiffHunk): SplitDiffRow[] {
  const rows: SplitDiffRow[] = []
  let index = 0
  while (index < hunk.lines.length) {
    const line = hunk.lines[index]
    if (line.kind === 'context') {
      rows.push({ left: line, right: line, paired: true })
      index += 1
      continue
    }
    const deletions: DiffLine[] = []
    const additions: DiffLine[] = []
    while (index < hunk.lines.length && hunk.lines[index].kind !== 'context') {
      const changed = hunk.lines[index]
      if (changed.kind === 'del') deletions.push(changed)
      else additions.push(changed)
      index += 1
    }
    const count = Math.max(deletions.length, additions.length)
    for (let offset = 0; offset < count; offset += 1) {
      rows.push({
        left: deletions[offset] ?? null,
        right: additions[offset] ?? null,
        paired: Boolean(deletions[offset] && additions[offset]),
      })
    }
  }
  return rows
}
