package codesearch

import (
	"bytes"
	"path"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
)

var languagePattern = regexp.MustCompile(`^[a-z0-9+#._-]+$`)

// NormalizeSearchRequest trims, clamps and validates a search request. Query
// length and pagination window are hard limits so one request can never scan
// an unbounded part of the index.
func NormalizeSearchRequest(req SearchRequest) (SearchRequest, error) {
	if req.ProjectID == uuid.Nil {
		return req, validationf("Project ID is required")
	}
	if !utf8.ValidString(req.Query) {
		return req, validationf("Search query must be valid UTF-8")
	}
	req.Query = strings.TrimSpace(req.Query)
	runes := utf8.RuneCountInString(req.Query)
	if runes < MinQueryRunes {
		return req, validationf("Search query must be at least %d characters", MinQueryRunes)
	}
	if runes > MaxQueryRunes {
		return req, validationf("Search query must be at most %d characters", MaxQueryRunes)
	}
	if hasUnsafeControl(req.Query) {
		return req, validationf("Search query contains unsupported control characters")
	}

	req.Branch = strings.TrimSpace(req.Branch)
	if len(req.Branch) > 255 {
		return req, validationf("Branch filter must be at most 255 characters")
	}
	if hasUnsafeControl(req.Branch) {
		return req, validationf("Branch filter contains unsupported control characters")
	}

	req.PathPrefix = strings.TrimSpace(req.PathPrefix)
	req.PathPrefix = strings.TrimLeft(req.PathPrefix, "/")
	if len(req.PathPrefix) > 512 {
		return req, validationf("Path filter must be at most 512 characters")
	}
	if hasUnsafeControl(req.PathPrefix) || strings.Contains(req.PathPrefix, "..") {
		return req, validationf("Path filter is not valid")
	}

	req.Language = strings.ToLower(strings.TrimSpace(req.Language))
	if len(req.Language) > 64 || (req.Language != "" && !languagePattern.MatchString(req.Language)) {
		return req, validationf("Language filter is not valid")
	}

	if req.Page < 1 {
		req.Page = 1
	}
	if req.Limit < 1 {
		req.Limit = DefaultLimit
	}
	if req.Limit > MaxLimit {
		req.Limit = MaxLimit
	}
	if (req.Page-1)*req.Limit >= MaxSearchWindow {
		return req, validationf("Pagination window exceeds %d results; refine the search", MaxSearchWindow)
	}
	return req, nil
}

func hasUnsafeControl(value string) bool {
	for _, r := range value {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == '\u2028' || r == '\u2029' {
			return true
		}
	}
	return false
}

// escapeLike escapes LIKE/ILIKE wildcards using the backslash escape
// character used by the search queries.
func escapeLike(value string) string {
	replacer := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return replacer.Replace(value)
}

// DetectLanguage maps a repository path to a small, stable language slug used
// by the language filter and result metadata.
func DetectLanguage(filePath string) string {
	base := strings.ToLower(path.Base(strings.ReplaceAll(filePath, `\`, "/")))
	switch {
	case base == "dockerfile" || strings.HasPrefix(base, "dockerfile."):
		return "dockerfile"
	case base == "makefile" || base == "gnumakefile":
		return "makefile"
	case base == "go.mod" || base == "go.sum":
		return "go"
	case base == ".gitignore" || base == ".gitattributes" || base == ".dockerignore" || base == ".editorconfig":
		return "config"
	}
	switch strings.ToLower(path.Ext(base)) {
	case ".go":
		return "go"
	case ".ts", ".mts", ".cts":
		return "typescript"
	case ".tsx", ".jsx":
		return "javascript"
	case ".vue":
		return "vue"
	case ".js", ".mjs", ".cjs":
		return "javascript"
	case ".py", ".pyi":
		return "python"
	case ".java":
		return "java"
	case ".kt", ".kts":
		return "kotlin"
	case ".rs":
		return "rust"
	case ".rb":
		return "ruby"
	case ".php":
		return "php"
	case ".cs":
		return "csharp"
	case ".c", ".h":
		return "c"
	case ".cc", ".cpp", ".cxx", ".hpp", ".hh":
		return "cpp"
	case ".sh", ".bash", ".zsh":
		return "shell"
	case ".ps1", ".psm1", ".psd1":
		return "powershell"
	case ".sql":
		return "sql"
	case ".yaml", ".yml":
		return "yaml"
	case ".json", ".jsonc":
		return "json"
	case ".md", ".markdown":
		return "markdown"
	case ".css", ".scss", ".sass", ".less":
		return "css"
	case ".html", ".htm":
		return "html"
	case ".xml":
		return "xml"
	case ".toml":
		return "toml"
	case ".ini", ".cfg", ".conf", ".env", ".properties":
		return "config"
	case ".tf", ".tfvars", ".hcl":
		return "terraform"
	case ".proto":
		return "protobuf"
	case ".txt", ".log", ".rst", ".adoc":
		return "text"
	}
	return "text"
}

// isBinaryContent reports whether bytes should be skipped by the text index.
// It checks UTF-8 validity and NUL bytes in the leading window, mirroring the
// code browser guard.
func isBinaryContent(content []byte) bool {
	if !utf8.Valid(content) {
		return true
	}
	limit := len(content)
	if limit > 8000 {
		limit = 8000
	}
	return bytes.IndexByte(content[:limit], 0) >= 0
}

// normalizeText strips a UTF-8 BOM and standardizes line endings so line
// numbers match the code browser regardless of provider representation.
func normalizeText(raw []byte) string {
	raw = bytes.TrimPrefix(raw, []byte{0xEF, 0xBB, 0xBF})
	text := string(raw)
	if strings.ContainsRune(text, '\r') {
		text = strings.ReplaceAll(text, "\r\n", "\n")
		text = strings.ReplaceAll(text, "\r", "\n")
	}
	return text
}

func countTextLines(content string) int {
	if content == "" {
		return 0
	}
	lines := strings.Count(content, "\n")
	if !strings.HasSuffix(content, "\n") {
		lines++
	}
	return lines
}

// locateMatchLine walks lines without splitting the whole document, returning
// the first 1-based line containing query case-insensitively.
func locateMatchLine(content, query string) (int, string, bool) {
	lowerQuery := strings.ToLower(query)
	if lowerQuery == "" {
		line, _ := firstLine(content)
		return 1, line, false
	}
	lineNumber := 1
	start := 0
	for start <= len(content) {
		rest := content[start:]
		newline := strings.IndexByte(rest, '\n')
		line := rest
		if newline >= 0 {
			line = rest[:newline]
		}
		if strings.Contains(strings.ToLower(line), lowerQuery) {
			return lineNumber, line, true
		}
		if newline < 0 {
			break
		}
		start += newline + 1
		lineNumber++
	}
	line, _ := firstLine(content)
	return 1, line, false
}

func firstLine(content string) (string, int) {
	if content == "" {
		return "", 1
	}
	if newline := strings.IndexByte(content, '\n'); newline >= 0 {
		return content[:newline], 1
	}
	return content, 1
}

// sanitizeSnippet turns a source line into safe, single-line plain text:
// whitespace is collapsed and control, format/bidi and line/paragraph
// separators are removed. Characters such as < and > are preserved as text;
// the API never emits HTML and the UI renders snippets with text interpolation.
func sanitizeSnippet(line string) string {
	var b strings.Builder
	b.Grow(len(line))
	lastSpace := false
	for _, r := range line {
		if r == '\uFEFF' || unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == '\u2028' || r == '\u2029' {
			if !lastSpace && b.Len() > 0 {
				b.WriteByte(' ')
				lastSpace = true
			}
			continue
		}
		if unicode.IsSpace(r) {
			if !lastSpace && b.Len() > 0 {
				b.WriteByte(' ')
				lastSpace = true
			}
			continue
		}
		b.WriteRune(r)
		lastSpace = false
	}
	return strings.TrimSpace(b.String())
}

// buildSnippet produces the bounded plain-text snippet and 1-based line
// number for one matched document. Content matches show a window around the
// match; path-only matches show the first line.
func buildSnippet(content, query string, contentMatched bool) (int, string) {
	if !contentMatched {
		line, _ := firstLine(content)
		return 1, clipSnippet(sanitizeSnippet(line), query)
	}
	lineNumber, line, found := locateMatchLine(content, query)
	snippet := sanitizeSnippet(line)
	if !found {
		return 1, clipSnippet(snippet, query)
	}
	return lineNumber, clipSnippet(snippet, query)
}

// clipSnippet bounds a sanitized snippet to MaxSnippetRunes, keeping the
// query occurrence visible when the line is longer than the budget.
func clipSnippet(snippet, query string) string {
	runes := []rune(snippet)
	if len(runes) <= MaxSnippetRunes {
		return snippet
	}
	matchIndex := 0
	if query != "" {
		lowerSnippet := strings.ToLower(snippet)
		lowerQuery := strings.ToLower(query)
		if byteIndex := strings.Index(lowerSnippet, lowerQuery); byteIndex >= 0 {
			if byteIndex <= len(snippet) {
				matchIndex = utf8.RuneCountInString(snippet[:byteIndex])
			}
		}
	}
	start := matchIndex - MaxSnippetRunes/3
	if start < 0 {
		start = 0
	}
	end := start + MaxSnippetRunes
	if end > len(runes) {
		end = len(runes)
		start = end - MaxSnippetRunes
		if start < 0 {
			start = 0
		}
	}
	prefix := start > 0
	suffix := end < len(runes)
	width := MaxSnippetRunes
	if prefix {
		width -= 3
	}
	if suffix {
		width -= 3
	}
	// Re-center the content window so ellipses do not push the output over
	// the rune budget.
	if end-start > width {
		start = matchIndex - width/3
		if start < 0 {
			start = 0
		}
		end = start + width
		if end > len(runes) {
			end = len(runes)
			start = end - width
			if start < 0 {
				start = 0
			}
		}
		prefix = start > 0
		suffix = end < len(runes)
		width = MaxSnippetRunes
		if prefix {
			width -= 3
		}
		if suffix {
			width -= 3
		}
		if end-start > width {
			end = start + width
		}
	}
	out := string(runes[start:end])
	if prefix {
		out = "..." + out
	}
	if suffix {
		out += "..."
	}
	return out
}

// ErrorSummary returns a bounded, single-line error string safe for audit and
// index status persistence.
func ErrorSummary(err error) string {
	return truncateErrorText(err)
}

func truncateErrorText(err error) string {
	if err == nil {
		return ""
	}
	message := sanitizeSnippet(err.Error())
	runes := []rune(message)
	if len(runes) > indexErrorLimit {
		message = string(runes[:indexErrorLimit])
	}
	return message
}
