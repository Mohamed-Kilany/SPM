//go:build integration

package integration

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"spm-platform/api/internal/gitengine"
	"spm-platform/api/internal/workspace"
)

type codeBrowserTreePage struct {
	Ref     string                             `json:"ref"`
	Path    string                             `json:"path"`
	Entries []gitengine.RepositoryContentEntry `json:"entries"`
	Total   int                                `json:"total"`
	Offset  int                                `json:"offset"`
	Limit   int                                `json:"limit"`
	HasMore bool                               `json:"has_more"`
}

type codeBrowserCommitPage struct {
	Ref     string                       `json:"ref"`
	Path    string                       `json:"path"`
	Commits []gitengine.RepositoryCommit `json:"commits"`
	Page    int                          `json:"page"`
	Limit   int                          `json:"limit"`
	HasMore bool                         `json:"has_more"`
	Source  string                       `json:"source"`
}

type codeBrowserBlameResponse struct {
	Ref     string                          `json:"ref"`
	Path    string                          `json:"path"`
	SHA     string                          `json:"sha"`
	Lines   []gitengine.RepositoryBlameLine `json:"lines"`
	Partial bool                            `json:"partial"`
}

func codeBrowserGET(t *testing.T, router http.Handler, target string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, target, nil)
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, req)
	return recorder
}

func TestCodeBrowser_TreePaginationBlameHistoryAndGuards(t *testing.T) {
	skipIfNoStack(t)

	pool := deliveryPool(t)
	repoName := fmt.Sprintf("cod02-repo-%d", time.Now().UnixNano())
	projectID, repoID := deliveryProjectAndRepo(t, pool, repoName)

	const (
		smallContent = "line1\nline2 updated\nline3\n"
		smallSHA     = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		bigSize      = int64(gitengine.MaxRepositoryFileBytes) + 1
		binContent   = "\x89PNG"
	)
	var bigContentCalls atomic.Int32
	entries := make([]map[string]any, 0, 10000)
	for i := 0; i < 9999; i++ {
		name := fmt.Sprintf("file-%05d.txt", i)
		entries = append(entries, map[string]any{
			"type": "file", "name": name, "path": name,
			"sha": fmt.Sprintf("%040x", i), "size": 12,
		})
	}
	entries = append(entries, map[string]any{
		"type": "file", "name": "needle.go", "path": "needle.go",
		"sha": strings.Repeat("b", 40), "size": 20,
	})
	treeJSON, err := json.Marshal(entries)
	require.NoError(t, err)

	base := "/api/v1/repos/org/" + repoName
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "token test-token" {
			http.Error(w, "bad token", http.StatusUnauthorized)
			return
		}
		writeJSON := func(value any) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(value)
		}
		switch r.URL.Path {
		case base + "/contents":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(treeJSON)
		case base + "/contents-ext/src/app.go":
			writeJSON(map[string]any{"file_contents": map[string]any{
				"type": "file", "name": "app.go", "path": "src/app.go", "sha": smallSHA,
				"size": len(smallContent), "last_commit_sha": "c2",
				"last_commit_message": "update line two", "last_author_date": "2026-12-25T10:00:00Z",
			}})
		case base + "/contents-ext/big.log":
			writeJSON(map[string]any{"file_contents": map[string]any{
				"type": "file", "name": "big.log", "path": "big.log", "sha": "bigsha",
				"size": bigSize, "last_commit_sha": "c2",
				"last_commit_message": "grow log", "last_author_date": "2026-12-25T10:00:00Z",
			}})
		case base + "/contents-ext/bin/logo.bin":
			writeJSON(map[string]any{"file_contents": map[string]any{
				"type": "file", "name": "logo.bin", "path": "bin/logo.bin", "sha": "binsha",
				"size": len(binContent),
			}})
		case base + "/contents/src/app.go":
			writeJSON(map[string]any{
				"type": "file", "name": "app.go", "path": "src/app.go", "sha": smallSHA,
				"size": len(smallContent), "encoding": "base64",
				"content": base64.StdEncoding.EncodeToString([]byte(smallContent)),
			})
		case base + "/contents/big.log":
			bigContentCalls.Add(1)
			http.Error(w, "large file content must not be requested", http.StatusInternalServerError)
		case base + "/contents/bin/logo.bin":
			writeJSON(map[string]any{
				"type": "file", "name": "logo.bin", "path": "bin/logo.bin", "sha": "binsha",
				"size": len(binContent), "encoding": "base64",
				"content": base64.StdEncoding.EncodeToString([]byte(binContent)),
			})
		case base + "/commits":
			switch r.URL.Query().Get("path") {
			case "src/app.go":
				w.Header().Set("X-Total-Count", "2")
				w.Header().Set("X-HasMore", "false")
				writeJSON([]map[string]any{
					{"sha": "c2", "commit": map[string]any{
						"message": "update line two",
						"author":  map[string]any{"name": "Ada", "email": "ada@example.com", "date": "2026-12-25T10:00:00Z"},
					}},
					{"sha": "c1", "commit": map[string]any{
						"message": "initial commit",
						"author":  map[string]any{"name": "Ben", "email": "ben@example.com", "date": "2026-12-24T10:00:00Z"},
					}},
				})
			default:
				writeJSON([]map[string]any{})
			}
		case base + "/git/commits/c2.diff":
			_, _ = w.Write([]byte("diff --git a/src/app.go b/src/app.go\n--- a/src/app.go\n+++ b/src/app.go\n@@ -1,3 +1,3 @@\n line1\n-line2\n+line2 updated\n line3\n"))
		case base + "/git/commits/c1.diff":
			_, _ = w.Write([]byte("diff --git a/src/app.go b/src/app.go\n--- /dev/null\n+++ b/src/app.go\n@@ -0,0 +1,3 @@\n+line1\n+line2\n+line3\n"))
		case base + "/media/big.log":
			w.Header().Set("Content-Type", "text/plain")
			body := strings.Repeat("x", int(bigSize))
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(body)))
			_, _ = io.WriteString(w, body)
		case base + "/media/bin/logo.bin":
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(binContent)))
			_, _ = w.Write([]byte(binContent))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(provider.Close)

	gin.SetMode(gin.TestMode)
	handler := workspace.NewHandler(pool, nil)
	handler.SetGitClient(gitengine.NewWithConfig(provider.URL, "test-token", "org"))
	router := gin.New()
	router.GET("/api/v1/projects/:id/repositories/:repoId/tree", handler.GetRepositoryTree)
	router.GET("/api/v1/projects/:id/repositories/:repoId/blob", handler.GetRepositoryFile)
	router.GET("/api/v1/projects/:id/repositories/:repoId/blame", handler.GetRepositoryBlame)
	router.GET("/api/v1/projects/:id/repositories/:repoId/raw", handler.GetRepositoryRaw)
	router.GET("/api/v1/projects/:id/repositories/:repoId/commits", handler.GetRepositoryCommits)
	prefix := fmt.Sprintf("/api/v1/projects/%s/repositories/%s", projectID, repoID)

	// 10,000-file directory: bounded pages and server-side filtering.
	started := time.Now()
	first := codeBrowserGET(t, router, prefix+"/tree?ref=main&offset=0&limit=200")
	require.Equal(t, http.StatusOK, first.Code, first.Body.String())
	var firstPage codeBrowserTreePage
	require.NoError(t, json.Unmarshal(first.Body.Bytes(), &firstPage))
	assert.Equal(t, 10000, firstPage.Total)
	assert.Len(t, firstPage.Entries, 200)
	assert.True(t, firstPage.HasMore)
	assert.Less(t, time.Since(started), 5*time.Second)

	second := codeBrowserGET(t, router, prefix+"/tree?ref=main&offset=200&limit=200")
	require.Equal(t, http.StatusOK, second.Code, second.Body.String())
	var secondPage codeBrowserTreePage
	require.NoError(t, json.Unmarshal(second.Body.Bytes(), &secondPage))
	assert.Len(t, secondPage.Entries, 200)
	assert.NotEqual(t, firstPage.Entries[0].Path, secondPage.Entries[0].Path)
	assert.True(t, secondPage.HasMore)

	filtered := codeBrowserGET(t, router, prefix+"/tree?ref=main&q=NEEDLE")
	require.Equal(t, http.StatusOK, filtered.Code, filtered.Body.String())
	var filteredPage codeBrowserTreePage
	require.NoError(t, json.Unmarshal(filtered.Body.Bytes(), &filteredPage))
	assert.Equal(t, 1, filteredPage.Total)
	require.Len(t, filteredPage.Entries, 1)
	assert.Equal(t, "needle.go", filteredPage.Entries[0].Name)
	assert.False(t, filteredPage.HasMore)

	// Small text file metadata/content and commit provenance.
	blob := codeBrowserGET(t, router, prefix+"/blob?ref=main&path=src/app.go")
	require.Equal(t, http.StatusOK, blob.Code, blob.Body.String())
	var file gitengine.RepositoryFile
	require.NoError(t, json.Unmarshal(blob.Body.Bytes(), &file))
	assert.Equal(t, smallContent, file.Content)
	assert.False(t, file.Binary)
	assert.False(t, file.TooLarge)
	assert.Equal(t, "c2", file.LastCommitSHA)
	assert.Equal(t, "update line two", file.LastCommitMessage)
	require.NotNil(t, file.LastAuthorDate)
	assert.Equal(t, time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC), file.LastAuthorDate.UTC())

	// >1 MB file returns metadata only and never downloads content.
	large := codeBrowserGET(t, router, prefix+"/blob?ref=main&path=big.log")
	require.Equal(t, http.StatusOK, large.Code, large.Body.String())
	var largeFile gitengine.RepositoryFile
	require.NoError(t, json.Unmarshal(large.Body.Bytes(), &largeFile))
	assert.True(t, largeFile.TooLarge)
	assert.False(t, largeFile.Binary)
	assert.Empty(t, largeFile.Content)
	assert.Equal(t, bigSize, largeFile.Size)
	assert.Equal(t, int32(0), bigContentCalls.Load())

	// Binary file returns metadata only.
	binaryResp := codeBrowserGET(t, router, prefix+"/blob?ref=main&path=bin/logo.bin")
	require.Equal(t, http.StatusOK, binaryResp.Code, binaryResp.Body.String())
	var binaryFile gitengine.RepositoryFile
	require.NoError(t, json.Unmarshal(binaryResp.Body.Bytes(), &binaryFile))
	assert.True(t, binaryFile.Binary)
	assert.False(t, binaryFile.TooLarge)
	assert.Empty(t, binaryFile.Content)

	// Raw download proxies attachment headers and bytes through SPM.
	raw := codeBrowserGET(t, router, prefix+"/raw?ref=main&path=bin/logo.bin")
	require.Equal(t, http.StatusOK, raw.Code, raw.Body.String())
	assert.Contains(t, raw.Header().Get("Content-Disposition"), "attachment")
	assert.Contains(t, raw.Header().Get("Content-Disposition"), "logo.bin")
	assert.Equal(t, binContent, raw.Body.String())

	largeRaw := codeBrowserGET(t, router, prefix+"/raw?ref=main&path=big.log")
	require.Equal(t, http.StatusOK, largeRaw.Code, largeRaw.Body.String())
	assert.Equal(t, int(bigSize), largeRaw.Body.Len())

	// Path-filtered history returns provider commits for the file.
	history := codeBrowserGET(t, router, prefix+"/commits?ref=main&path=src/app.go")
	require.Equal(t, http.StatusOK, history.Code, history.Body.String())
	var commits codeBrowserCommitPage
	require.NoError(t, json.Unmarshal(history.Body.Bytes(), &commits))
	assert.Equal(t, "src/app.go", commits.Path)
	assert.Equal(t, "provider", commits.Source)
	require.Len(t, commits.Commits, 2)
	assert.Equal(t, "c2", commits.Commits[0].SHA)
	assert.False(t, commits.HasMore)

	// Blame attribution is derived from provider history/diffs.
	blameResp := codeBrowserGET(t, router, prefix+"/blame?ref=main&path=src/app.go")
	require.Equal(t, http.StatusOK, blameResp.Code, blameResp.Body.String())
	var blame codeBrowserBlameResponse
	require.NoError(t, json.Unmarshal(blameResp.Body.Bytes(), &blame))
	assert.False(t, blame.Partial)
	require.Len(t, blame.Lines, 3)
	assert.Equal(t, "c1", blame.Lines[0].SHA)
	assert.Equal(t, "Ben", blame.Lines[0].AuthorName)
	assert.Equal(t, time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC), blame.Lines[0].CommittedAt.UTC())
	assert.Equal(t, "c2", blame.Lines[1].SHA)
	assert.Equal(t, "Ada", blame.Lines[1].AuthorName)
	assert.Equal(t, "update line two", blame.Lines[1].Message)
	assert.Equal(t, "c1", blame.Lines[2].SHA)

	// Blame refuses guarded files instead of downloading/attributing them.
	blameBinary := codeBrowserGET(t, router, prefix+"/blame?ref=main&path=bin/logo.bin")
	assert.Equal(t, http.StatusUnprocessableEntity, blameBinary.Code)
	assert.Contains(t, blameBinary.Body.String(), "FILE_UNVIEWABLE")
	blameLarge := codeBrowserGET(t, router, prefix+"/blame?ref=main&path=big.log")
	assert.Equal(t, http.StatusUnprocessableEntity, blameLarge.Code)
	assert.Contains(t, blameLarge.Body.String(), "FILE_UNVIEWABLE")
}
