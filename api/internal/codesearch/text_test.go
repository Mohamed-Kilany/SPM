package codesearch

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNormalizeSearchRequestBoundsAndValidation(t *testing.T) {
	projectID := uuid.New()
	valid := SearchRequest{
		ProjectID:  projectID,
		Query:      "  DeployManifest  ",
		Branch:     " main ",
		PathPrefix: "/deploy/",
		Language:   " YAML ",
		Page:       2,
		Limit:      500,
	}
	got, err := NormalizeSearchRequest(valid)
	require.NoError(t, err)
	assert.Equal(t, "DeployManifest", got.Query)
	assert.Equal(t, "main", got.Branch)
	assert.Equal(t, "deploy/", got.PathPrefix)
	assert.Equal(t, "yaml", got.Language)
	assert.Equal(t, 2, got.Page)
	assert.Equal(t, MaxLimit, got.Limit)

	defaults, err := NormalizeSearchRequest(SearchRequest{ProjectID: projectID, Query: "go"})
	require.NoError(t, err)
	assert.Equal(t, 1, defaults.Page)
	assert.Equal(t, DefaultLimit, defaults.Limit)

	for name, req := range map[string]SearchRequest{
		"missing project":  {Query: "go"},
		"missing query":    {ProjectID: projectID, Query: "   "},
		"short query":      {ProjectID: projectID, Query: "x"},
		"long query":       {ProjectID: projectID, Query: strings.Repeat("x", MaxQueryRunes+1)},
		"control query":    {ProjectID: projectID, Query: "go\nnext"},
		"invalid utf8":     {ProjectID: projectID, Query: string([]byte{0xff, 0xfe})},
		"long branch":      {ProjectID: projectID, Query: "go", Branch: strings.Repeat("b", 256)},
		"control branch":   {ProjectID: projectID, Query: "go", Branch: "main\nnext"},
		"long path":        {ProjectID: projectID, Query: "go", PathPrefix: strings.Repeat("p", 513)},
		"parent path":      {ProjectID: projectID, Query: "go", PathPrefix: "../secrets"},
		"invalid language": {ProjectID: projectID, Query: "go", Language: "go lang!"},
		"window":           {ProjectID: projectID, Query: "go", Page: 11, Limit: 100},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := NormalizeSearchRequest(req)
			var validationErr *ValidationError
			require.ErrorAs(t, err, &validationErr)
		})
	}

	windowEdge, err := NormalizeSearchRequest(SearchRequest{ProjectID: projectID, Query: "go", Page: 10, Limit: 100})
	require.NoError(t, err)
	assert.Equal(t, 10, windowEdge.Page)
}

func TestDetectLanguage(t *testing.T) {
	for filePath, want := range map[string]string{
		"api/internal/workspace/handler.go": "go",
		"ui/src/App.vue":                    "vue",
		"ui/src/api/client.ts":              "typescript",
		"ui/src/main.js":                    "javascript",
		"deploy/configmap.yaml":             "yaml",
		"docs/CODE-SEARCH.md":               "markdown",
		"api/Dockerfile":                    "dockerfile",
		"Makefile":                          "makefile",
		"scripts/verify.ps1":                "powershell",
		"infra/main.tf":                     "terraform",
		"unknown.zzz":                       "text",
	} {
		assert.Equal(t, want, DetectLanguage(filePath), filePath)
	}
}

func TestNormalizeTextAndBinaryDetection(t *testing.T) {
	assert.True(t, isBinaryContent([]byte{0x89, 'P', 'N', 'G'}))
	assert.False(t, isBinaryContent([]byte("plain text\n")))
	assert.Equal(t, "line1\nline2\n", normalizeText([]byte("\xef\xbb\xbfline1\r\nline2\r")))
	assert.Equal(t, 0, countTextLines(""))
	assert.Equal(t, 1, countTextLines("one"))
	assert.Equal(t, 1, countTextLines("one\n"))
	assert.Equal(t, 2, countTextLines("one\ntwo"))
	assert.Equal(t, 2, countTextLines("one\ntwo\n"))

	line, snippet := buildSnippet("package main\n\nconst DeployManifest = \"x\"\n", "deploymanifest", true)
	assert.Equal(t, 3, line)
	assert.Equal(t, `const DeployManifest = "x"`, snippet)

	line, snippet = buildSnippet("first line\nsecond line\n", "missing", false)
	assert.Equal(t, 1, line)
	assert.Equal(t, "first line", snippet)

	// Control, format/bidi and line-separator characters are removed; HTML
	// characters stay plain text for UI text interpolation.
	line, snippet = buildSnippet("safe <script>alert(1)</script>\u202e\u2028tail\n", "script", true)
	assert.Equal(t, 1, line)
	assert.NotContains(t, snippet, "\u202e")
	assert.NotContains(t, snippet, "\u2028")
	assert.Contains(t, snippet, "<script>")

	longLine := "prefix " + strings.Repeat("a", 400) + " NEEDLE " + strings.Repeat("b", 400)
	line, snippet = buildSnippet(longLine, "needle", true)
	assert.Equal(t, 1, line)
	assert.LessOrEqual(t, utf8.RuneCountInString(snippet), MaxSnippetRunes)
	assert.Contains(t, strings.ToLower(snippet), "needle")
	assert.True(t, strings.HasPrefix(snippet, "..."))
	assert.True(t, strings.HasSuffix(snippet, "..."))

	// Very long line with match at the start clips at the rune budget.
	atStart := "NEEDLE " + strings.Repeat("c", 500)
	_, snippet = buildSnippet(atStart, "needle", true)
	assert.LessOrEqual(t, utf8.RuneCountInString(snippet), MaxSnippetRunes)
	assert.True(t, strings.HasPrefix(snippet, "NEEDLE"))
	assert.True(t, strings.HasSuffix(snippet, "..."))
}

func TestEscapeLikeAndErrorBound(t *testing.T) {
	assert.Equal(t, `100\%\_\\done`, escapeLike(`100%_\done`))
	errorText := truncateErrorText(assert.AnError)
	assert.NotEmpty(t, errorText)
	assert.LessOrEqual(t, len([]rune(errorText)), indexErrorLimit)
}
