import { describe, expect, it } from 'vitest'
import {
  highlightLine,
  highlightLines,
  languageFromPath,
  languageLabel,
  MAX_HIGHLIGHT_LINES,
  type LanguageId,
  type SyntaxToken,
} from './highlight'

function joined(tokens: SyntaxToken[]): string {
  return tokens.map((token) => token.text).join('')
}

function kinds(tokens: SyntaxToken[]): string[] {
  return tokens.map((token) => token.kind)
}

describe('highlight language detection', () => {
  it('detects common repository files without external dependencies', () => {
    expect(languageFromPath('src/app.tsx')).toBe('ts')
    expect(languageFromPath('scripts/run.sh')).toBe('shell')
    expect(languageFromPath('deploy/configmap.yaml')).toBe('yaml')
    expect(languageFromPath('Dockerfile')).toBe('dockerfile')
    expect(languageFromPath('.env.production')).toBe('shell')
    expect(languageFromPath('README.md')).toBe('markdown')
    expect(languageFromPath('Makefile')).toBe('shell')
    expect(languageFromPath('assets/logo.bin')).toBe('text')
    expect(languageLabel('ts')).toBe('TypeScript')
    expect(languageLabel('yaml')).toBe('YAML')
    expect(languageLabel('text')).toBe('Plain text')
  })
})

describe('offline syntax highlighting', () => {
  it('tokenizes TypeScript keywords, strings, comments and numbers', () => {
    const tokens = highlightLine('const answer = "42" // note', 'ts')
    expect(kinds(tokens)).toContain('keyword')
    expect(kinds(tokens)).toContain('string')
    expect(kinds(tokens)).toContain('comment')
    expect(joined(tokens)).toBe('const answer = "42" // note')
    expect(tokens.find((token) => token.text === 'const')?.kind).toBe('keyword')
    expect(tokens.find((token) => token.text === '"42"')?.kind).toBe('string')
  })

  it('carries block comments and Python triple quotes across lines', () => {
    const lines = [
      'fn main() { /* start',
      'still comment',
      'end */ return 1',
    ]
    const highlighted = highlightLines(lines, 'go')
    expect(highlighted[0][highlighted[0].length - 1]?.kind).toBe('comment')
    expect(highlighted[1][0]).toEqual({ text: 'still comment', kind: 'comment' })
    expect(highlighted[2][0]?.kind).toBe('comment')
    expect(highlighted[2].some((token) => token.text === 'return' && token.kind === 'keyword')).toBe(true)

    const python = highlightLines(['text = """first', 'second', 'third"""', '# comment'], 'python')
    expect(python[0][python[0].length - 1]?.kind).toBe('string')
    expect(python[1][0]).toEqual({ text: 'second', kind: 'string' })
    expect(python[2].some((token) => token.kind === 'string')).toBe(true)
    expect(python[3][0]?.kind).toBe('comment')
  })

  it('highlights YAML keys and only treats whitespace-prefixed hashes as comments', () => {
    const keyLine = highlightLine('  message: "SPM E2E delivery evidence"', 'yaml')
    expect(keyLine.find((token) => token.text === 'message')?.kind).toBe('property')
    expect(keyLine.find((token) => token.text.includes('SPM E2E'))?.kind).toBe('string')

    const comment = highlightLine('name: demo # trailing note', 'yaml')
    expect(comment[comment.length - 1]).toEqual({ text: '# trailing note', kind: 'comment' })

    const url = highlightLine('url: http://example.test/#anchor', 'yaml')
    expect(url.some((token) => token.kind === 'comment')).toBe(false)
  })

  it('tokenizes JSON keys and literals, HTML tags and Markdown headings', () => {
    const json = highlightLine('  "name": "spm",', 'json')
    expect(json.find((token) => token.text === '"name"')?.kind).toBe('property')
    expect(json.find((token) => token.text === '"spm"')?.kind).toBe('string')

    const html = highlightLine('<a class="link" href="/docs">Docs</a>', 'html')
    expect(html.some((token) => token.text === 'a' && token.kind === 'tag')).toBe(true)
    expect(html.some((token) => token.text === 'href' && token.kind === 'attr')).toBe(true)
    expect(html.some((token) => token.text === '"/docs"' && token.kind === 'string')).toBe(true)
    expect(joined(html)).toBe('<a class="link" href="/docs">Docs</a>')

    const markdown = highlightLine('## Code browser', 'markdown')
    expect(markdown[0]).toEqual({ text: '##', kind: 'tag' })
    expect(markdown[1]).toEqual({ text: ' Code browser', kind: 'keyword' })
    const fenced = highlightLines(['```go', 'func main() {}', '```'], 'markdown')
    expect(fenced[0][0]?.kind).toBe('meta')
    expect(fenced[1][0]?.kind).toBe('string')
    expect(fenced[2][0]?.kind).toBe('string')
  })

  it('preserves every character and never emits markup', () => {
    const samples: Array<[string, LanguageId]> = [
      ['const value = "<script>alert(1)</script>"', 'ts'],
      ['SELECT * FROM "users" WHERE id = 1 -- safe', 'sql'],
      ['<div data-x="<img src=x onerror=alert(1)>">&amp;</div>', 'html'],
      ['[link](https://example.test/?a=1&b=2) and `code`', 'markdown'],
      ['key = "value with # and \\"quotes\\""', 'toml'],
      ['FROM alpine:3.20 AS build', 'dockerfile'],
      ['+added line', 'diff'],
    ]
    for (const [line, language] of samples) {
      expect(joined(highlightLine(line, language))).toBe(line)
    }
    const tokens = highlightLine('<script>alert(1)</script>', 'html')
    expect(tokens.every((token) => typeof token.text === 'string')).toBe(true)
    expect('html' in (tokens[0] ?? {})).toBe(false)
  })

  it('falls back to plain text for very long lines and caps highlighted lines', () => {
    const long = 'a'.repeat(5000)
    expect(highlightLine(long, 'ts')).toEqual([{ text: long, kind: 'plain' }])
    const lines = Array.from({ length: MAX_HIGHLIGHT_LINES + 25 }, (_, index) => `const n${index} = ${index}`)
    const highlighted = highlightLines(lines, 'ts')
    expect(highlighted).toHaveLength(MAX_HIGHLIGHT_LINES)
  })

  it('highlights 2,000 lines within a bounded budget', () => {
    const lines = Array.from({ length: MAX_HIGHLIGHT_LINES }, (_, index) =>
      `func handler${index}(ctx *gin.Context) error { return handle(ctx, "value-${index}", ${index}) }`,
    )
    const started = performance.now()
    const highlighted = highlightLines(lines, 'go')
    const elapsed = performance.now() - started
    expect(highlighted).toHaveLength(MAX_HIGHLIGHT_LINES)
    expect(elapsed).toBeLessThan(1500)
  })
})
