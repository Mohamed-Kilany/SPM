// Offline, dependency-free syntax highlighting for the code browser.
//
// The highlighter is intentionally small and line-oriented: it emits plain
// token arrays rather than HTML so Vue escapes every file byte and no fetched
// content can ever become markup. No CDN, font or remote grammar is used.

export type SyntaxTokenKind =
  | 'plain'
  | 'keyword'
  | 'string'
  | 'comment'
  | 'number'
  | 'literal'
  | 'type'
  | 'property'
  | 'tag'
  | 'attr'
  | 'meta'
  | 'addition'
  | 'deletion'

export interface SyntaxToken {
  text: string
  kind: SyntaxTokenKind
}

export interface HighlightState {
  /** Closing delimiter when a block comment or Markdown fence spans lines. */
  blockComment: string | null
  /** Closing delimiter for a Python triple-quoted string spanning lines. */
  tripleQuote: string | null
}

export type LanguageId =
  | 'ts'
  | 'js'
  | 'go'
  | 'python'
  | 'json'
  | 'yaml'
  | 'sql'
  | 'shell'
  | 'css'
  | 'markdown'
  | 'html'
  | 'xml'
  | 'toml'
  | 'dockerfile'
  | 'diff'
  | 'text'

export const MAX_HIGHLIGHT_LINES = 2000
const MAX_HIGHLIGHT_LINE_LENGTH = 4000

const LITERALS = 'true false null undefined NaN Infinity nil ~'
const JS_TYPES = 'any boolean never number object string symbol unknown void bigint'
const GO_TYPES =
  'any bool byte complex64 complex128 error float32 float64 int int8 int16 int32 int64 rune string uint uint8 uint16 uint32 uint64 uintptr'
const PYTHON_TYPES = 'str int float bool list dict set tuple bytes object complex frozenset bytearray'

interface LanguageSpec {
  keywords: Set<string>
  literals: Set<string>
  types?: Set<string>
  quotes?: string
  lineComments?: string[]
  hashCommentNeedsSpace?: boolean
  blockComment?: [string, string]
  keySeparators?: string
  caseInsensitive?: boolean
}

function words(value: string): Set<string> {
  return new Set(value.split(/\s+/).filter(Boolean))
}

const SPECS: Record<Exclude<LanguageId, 'html' | 'xml' | 'markdown' | 'diff' | 'text'>, LanguageSpec> = {
  ts: {
    keywords: words(
      'abstract as async await break case catch class const continue debugger declare default delete do else enum export extends finally for from function get if implements import in infer instanceof interface keyof let namespace new of package private protected public readonly return satisfies set static super switch this throw try type typeof var void while with yield',
    ),
    literals: words(LITERALS),
    types: words(JS_TYPES),
    quotes: '"\'`',
    lineComments: ['//'],
    blockComment: ['/*', '*/'],
    keySeparators: ':',
  },
  js: {
    keywords: words(
      'as async await break case catch class const continue debugger default delete do else export extends finally for from function get if import in instanceof let new of return set static super switch this throw try typeof var void while with yield',
    ),
    literals: words(LITERALS),
    types: words(JS_TYPES),
    quotes: '"\'`',
    lineComments: ['//'],
    blockComment: ['/*', '*/'],
    keySeparators: ':',
  },
  go: {
    keywords: words(
      'break case const continue default defer else fallthrough for func go goto if import interface map package range return select struct switch type var chan make new len cap append copy delete close panic recover',
    ),
    literals: words(LITERALS),
    types: words(GO_TYPES),
    quotes: '"\'`',
    lineComments: ['//'],
    blockComment: ['/*', '*/'],
    keySeparators: ':',
  },
  python: {
    keywords: words(
      'and as assert async await break case class continue def del elif else except finally for from global if import in is lambda match nonlocal not or pass raise return try while with yield',
    ),
    literals: words(LITERALS),
    types: words(PYTHON_TYPES),
    quotes: '"\'',
    lineComments: ['#'],
    keySeparators: ':',
  },
  json: {
    keywords: new Set(),
    literals: words(LITERALS),
    quotes: '"',
    keySeparators: ':',
  },
  yaml: {
    keywords: new Set(),
    literals: words(LITERALS),
    quotes: '"\'',
    lineComments: ['#'],
    hashCommentNeedsSpace: true,
    keySeparators: ':',
  },
  sql: {
    keywords: words(
      'select from where and or not insert into values update set delete create table alter drop join left right inner outer full on group by order having limit offset union all distinct as case when then else end is in like between primary key foreign references index view begin commit rollback transaction',
    ),
    literals: words(LITERALS),
    quotes: '"\'',
    lineComments: ['--'],
    blockComment: ['/*', '*/'],
    keySeparators: '',
    caseInsensitive: true,
  },
  shell: {
    keywords: words(
      'if then else elif fi for while until do done case esac function in return exit export local readonly set unset source echo cd pwd test command trap shift',
    ),
    literals: words(LITERALS),
    quotes: '"\'',
    lineComments: ['#'],
    keySeparators: '',
  },
  css: {
    keywords: words('important inherit initial unset revert none auto'),
    literals: words(LITERALS),
    quotes: '"\'',
    blockComment: ['/*', '*/'],
    keySeparators: ':',
  },
  toml: {
    keywords: new Set(),
    literals: words(LITERALS),
    quotes: '"\'',
    lineComments: ['#'],
    hashCommentNeedsSpace: true,
    keySeparators: '=:',
  },
  dockerfile: {
    keywords: words(
      'from run cmd copy add env arg expose entrypoint workdir user label volume healthcheck shell onbuild stopsignal',
    ),
    literals: words(LITERALS),
    quotes: '"\'',
    lineComments: ['#'],
    keySeparators: '',
    caseInsensitive: true,
  },
}

function pushToken(tokens: SyntaxToken[], text: string, kind: SyntaxTokenKind): void {
  if (!text) return
  const last = tokens[tokens.length - 1]
  if (last && last.kind === kind) last.text += text
  else tokens.push({ text, kind })
}

function isWordStart(ch: string): boolean {
  const code = ch.charCodeAt(0)
  return (code >= 65 && code <= 90) || (code >= 97 && code <= 122) || code === 95 || code === 36
}

function isWordPart(ch: string): boolean {
  const code = ch.charCodeAt(0)
  return isWordStart(ch) || (code >= 48 && code <= 57)
}

function isDigit(ch: string): boolean {
  const code = ch.charCodeAt(0)
  return code >= 48 && code <= 57
}

function matchesLineComment(line: string, index: number, comment: string, needsSpace: boolean): boolean {
  if (!line.startsWith(comment, index)) return false
  if (!needsSpace || index === 0) return true
  const previous = line[index - 1]
  return previous === ' ' || previous === '\t'
}

function propertyAfter(rest: string, separators: string | undefined): boolean {
  if (!separators) return false
  const trimmed = rest.trimStart()
  if (!trimmed) return false
  if (trimmed.startsWith('::')) return false
  return separators.includes(trimmed[0])
}

function highlightCodeLine(
  line: string,
  spec: LanguageSpec,
  language: LanguageId,
  state: HighlightState,
): SyntaxToken[] {
  const tokens: SyntaxToken[] = []
  let index = 0

  while (index < line.length) {
    if (state.blockComment && spec.blockComment) {
      const end = line.indexOf(state.blockComment, index)
      if (end === -1) {
        pushToken(tokens, line.slice(index), 'comment')
        return tokens
      }
      const stop = end + state.blockComment.length
      pushToken(tokens, line.slice(index, stop), 'comment')
      state.blockComment = null
      index = stop
      continue
    }
    if (state.tripleQuote) {
      const end = line.indexOf(state.tripleQuote, index)
      if (end === -1) {
        pushToken(tokens, line.slice(index), 'string')
        return tokens
      }
      const stop = end + 3
      pushToken(tokens, line.slice(index, stop), 'string')
      state.tripleQuote = null
      index = stop
      continue
    }

    const ch = line[index]
    if (ch === ' ' || ch === '\t') {
      let end = index + 1
      while (end < line.length && (line[end] === ' ' || line[end] === '\t')) end++
      pushToken(tokens, line.slice(index, end), 'plain')
      index = end
      continue
    }
    if (spec.blockComment && line.startsWith(spec.blockComment[0], index)) {
      const start = index + spec.blockComment[0].length
      const end = line.indexOf(spec.blockComment[1], start)
      if (end === -1) {
        pushToken(tokens, line.slice(index), 'comment')
        state.blockComment = spec.blockComment[1]
        return tokens
      }
      const stop = end + spec.blockComment[1].length
      pushToken(tokens, line.slice(index, stop), 'comment')
      index = stop
      continue
    }
    const lineComment = spec.lineComments?.find((comment) =>
      matchesLineComment(line, index, comment, Boolean(spec.hashCommentNeedsSpace)),
    )
    if (lineComment) {
      pushToken(tokens, line.slice(index), 'comment')
      return tokens
    }
    if (language === 'python' && (line.startsWith('"""', index) || line.startsWith("'''", index))) {
      const delimiter = line.slice(index, index + 3)
      const end = line.indexOf(delimiter, index + 3)
      if (end === -1) {
        pushToken(tokens, line.slice(index), 'string')
        state.tripleQuote = delimiter
        return tokens
      }
      const stop = end + 3
      pushToken(tokens, line.slice(index, stop), 'string')
      index = stop
      continue
    }
    if (spec.quotes?.includes(ch)) {
      let end = index + 1
      while (end < line.length) {
        if (line[end] === '\\') {
          end += 2
          continue
        }
        if (line[end] === ch) {
          end += 1
          break
        }
        end += 1
      }
      const stop = Math.min(end, line.length)
      const value = line.slice(index, stop)
      const isProperty = propertyAfter(line.slice(stop), spec.keySeparators)
      pushToken(tokens, value, isProperty ? 'property' : 'string')
      index = stop
      continue
    }
    if (isDigit(ch)) {
      const match = /^(?:0[xX][0-9a-fA-F_]+|0[bB][01_]+|\d[\d_]*(?:\.\d[\d_]*)?(?:[eE][+-]?\d+)?)/.exec(
        line.slice(index),
      )
      if (match) {
        pushToken(tokens, match[0], 'number')
        index += match[0].length
        continue
      }
    }
    if (isWordStart(ch)) {
      let end = index + 1
      while (end < line.length && isWordPart(line[end])) end++
      const word = line.slice(index, end)
      const normalized = spec.caseInsensitive ? word.toLowerCase() : word
      let kind: SyntaxTokenKind = 'plain'
      if (spec.literals.has(normalized)) kind = 'literal'
      else if (spec.keywords.has(normalized)) kind = 'keyword'
      else if (spec.types?.has(normalized)) kind = 'type'
      else if (propertyAfter(line.slice(end), spec.keySeparators)) kind = 'property'
      pushToken(tokens, word, kind)
      index = end
      continue
    }
    if (ch === '@' && language === 'css') {
      const match = /^@[\w-]+/.exec(line.slice(index))
      if (match) {
        pushToken(tokens, match[0], 'tag')
        index += match[0].length
        continue
      }
    }
    pushToken(tokens, ch, 'plain')
    index++
  }
  return tokens
}

function highlightMarkupLine(line: string, state: HighlightState): SyntaxToken[] {
  const tokens: SyntaxToken[] = []
  let index = 0
  while (index < line.length) {
    if (state.blockComment === '-->') {
      const end = line.indexOf('-->', index)
      if (end === -1) {
        pushToken(tokens, line.slice(index), 'comment')
        return tokens
      }
      const stop = end + 3
      pushToken(tokens, line.slice(index, stop), 'comment')
      state.blockComment = null
      index = stop
      continue
    }
    if (line.startsWith('<!--', index)) {
      const end = line.indexOf('-->', index + 4)
      if (end === -1) {
        pushToken(tokens, line.slice(index), 'comment')
        state.blockComment = '-->'
        return tokens
      }
      const stop = end + 3
      pushToken(tokens, line.slice(index, stop), 'comment')
      index = stop
      continue
    }
    if (line[index] === '<') {
      if (line[index + 1] === '!' || line[index + 1] === '?') {
        const end = line.indexOf('>', index)
        const stop = end === -1 ? line.length : end + 1
        pushToken(tokens, line.slice(index, stop), 'meta')
        index = stop
        continue
      }
      let cursor = index + 1
      if (line[cursor] === '/') cursor++
      let nameEnd = cursor
      while (nameEnd < line.length && /[A-Za-z0-9:_-]/.test(line[nameEnd])) nameEnd++
      if (nameEnd === cursor) {
        pushToken(tokens, '<', 'plain')
        index++
        continue
      }
      pushToken(tokens, line.slice(index, cursor), 'plain')
      pushToken(tokens, line.slice(cursor, nameEnd), 'tag')
      index = nameEnd
      while (index < line.length) {
        const ch = line[index]
        if (ch === '>') {
          pushToken(tokens, '>', 'plain')
          index++
          break
        }
        if (ch === ' ' || ch === '\t') {
          let end = index + 1
          while (end < line.length && (line[end] === ' ' || line[end] === '\t')) end++
          pushToken(tokens, line.slice(index, end), 'plain')
          index = end
          continue
        }
        if (ch === '"' || ch === "'") {
          let end = index + 1
          while (end < line.length && line[end] !== ch) {
            end += line[end] === '\\' ? 2 : 1
          }
          end = Math.min(end + 1, line.length)
          pushToken(tokens, line.slice(index, end), 'string')
          index = end
          continue
        }
        const attr = /^[A-Za-z_:@][A-Za-z0-9_.:@-]*/.exec(line.slice(index))
        if (attr) {
          pushToken(tokens, attr[0], 'attr')
          index += attr[0].length
          continue
        }
        pushToken(tokens, ch, 'plain')
        index++
      }
      continue
    }
    const nextTag = line.indexOf('<', index)
    if (nextTag === -1) {
      pushToken(tokens, line.slice(index), 'plain')
      break
    }
    pushToken(tokens, line.slice(index, nextTag), 'plain')
    index = nextTag
  }
  return tokens
}

function highlightMarkdownLine(line: string, state: HighlightState): SyntaxToken[] {
  const tokens: SyntaxToken[] = []
  if (state.blockComment) {
    pushToken(tokens, line, 'string')
    if (line.trimStart().startsWith(state.blockComment)) state.blockComment = null
    return tokens
  }
  const fence = /^\s*(```|~~~)/.exec(line)
  if (fence) {
    state.blockComment = fence[1]
    pushToken(tokens, line, 'meta')
    return tokens
  }
  const heading = /^(#{1,6})(\s+.*)$/.exec(line)
  if (heading) {
    pushToken(tokens, heading[1], 'tag')
    pushToken(tokens, heading[2], 'keyword')
    return tokens
  }
  let index = 0
  while (index < line.length) {
    if (line[index] === '`') {
      const end = line.indexOf('`', index + 1)
      if (end > index) {
        pushToken(tokens, line.slice(index, end + 1), 'string')
        index = end + 1
        continue
      }
    }
    if (line[index] === '[') {
      const link = /^\[([^\]]+)\]\(([^)]+)\)/.exec(line.slice(index))
      if (link) {
        pushToken(tokens, '[', 'plain')
        pushToken(tokens, link[1], 'property')
        pushToken(tokens, '](', 'plain')
        pushToken(tokens, link[2], 'string')
        pushToken(tokens, ')', 'plain')
        index += link[0].length
        continue
      }
    }
    pushToken(tokens, line[index], 'plain')
    index++
  }
  return tokens
}

function highlightDiffLine(line: string): SyntaxToken[] {
  if (/^(diff --git|index |--- |\+\+\+ |@@ |new file |deleted file |similarity |rename )/.test(line)) {
    return [{ text: line, kind: 'meta' }]
  }
  if (line.startsWith('+')) return [{ text: line, kind: 'addition' }]
  if (line.startsWith('-')) return [{ text: line, kind: 'deletion' }]
  return [{ text: line || ' ', kind: 'plain' }]
}

/**
 * Tokenizes one line. When `state` is supplied the caller owns it and it is
 * updated for multi-line comments, Python triple-quoted strings and Markdown
 * fences; `highlightLines` manages this automatically.
 */
export function highlightLine(
  line: string,
  language: LanguageId,
  state?: HighlightState,
): SyntaxToken[] {
  if (!line) return []
  if (language === 'text' || line.length > MAX_HIGHLIGHT_LINE_LENGTH) {
    return [{ text: line, kind: 'plain' }]
  }
  const active = state ?? { blockComment: null, tripleQuote: null }
  if (language === 'html' || language === 'xml') return highlightMarkupLine(line, active)
  if (language === 'markdown') return highlightMarkdownLine(line, active)
  if (language === 'diff') return highlightDiffLine(line)
  return highlightCodeLine(line, SPECS[language], language, active)
}

export function highlightLines(lines: string[], language: LanguageId): SyntaxToken[][] {
  const state: HighlightState = { blockComment: null, tripleQuote: null }
  const limit = Math.min(lines.length, MAX_HIGHLIGHT_LINES)
  const result: SyntaxToken[][] = []
  for (let index = 0; index < limit; index++) {
    result.push(highlightLine(lines[index] ?? '', language, state))
  }
  return result
}

export function languageFromPath(filePath: string): LanguageId {
  const base = (filePath.split('/').pop() ?? '').toLowerCase()
  if (base === 'dockerfile' || base.startsWith('dockerfile.')) return 'dockerfile'
  if (base === 'makefile' || base === 'gnumakefile') return 'shell'
  if (base === '.env' || base.startsWith('.env.')) return 'shell'
  const dot = base.lastIndexOf('.')
  const extension = dot >= 0 ? base.slice(dot + 1) : ''
  switch (extension) {
    case 'ts':
    case 'tsx':
    case 'mts':
    case 'cts':
      return 'ts'
    case 'js':
    case 'jsx':
    case 'mjs':
    case 'cjs':
      return 'js'
    case 'go':
      return 'go'
    case 'py':
    case 'pyw':
      return 'python'
    case 'json':
    case 'jsonc':
      return 'json'
    case 'yaml':
    case 'yml':
      return 'yaml'
    case 'sql':
      return 'sql'
    case 'sh':
    case 'bash':
    case 'zsh':
      return 'shell'
    case 'css':
    case 'scss':
    case 'less':
      return 'css'
    case 'md':
    case 'mdx':
      return 'markdown'
    case 'html':
    case 'htm':
    case 'vue':
    case 'svelte':
      return 'html'
    case 'xml':
    case 'svg':
      return 'xml'
    case 'toml':
    case 'ini':
    case 'cfg':
      return 'toml'
    case 'diff':
    case 'patch':
      return 'diff'
    default:
      return 'text'
  }
}

export function languageLabel(language: LanguageId): string {
  switch (language) {
    case 'ts':
      return 'TypeScript'
    case 'js':
      return 'JavaScript'
    case 'go':
      return 'Go'
    case 'python':
      return 'Python'
    case 'json':
      return 'JSON'
    case 'yaml':
      return 'YAML'
    case 'sql':
      return 'SQL'
    case 'shell':
      return 'Shell'
    case 'css':
      return 'CSS'
    case 'markdown':
      return 'Markdown'
    case 'html':
      return 'HTML'
    case 'xml':
      return 'XML'
    case 'toml':
      return 'TOML'
    case 'dockerfile':
      return 'Dockerfile'
    case 'diff':
      return 'Diff'
    default:
      return 'Plain text'
  }
}
