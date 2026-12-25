package gitengine

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGetRepositoryFileUsesMetadataAndGuardsLargeAndBinaryFiles(t *testing.T) {
	var contentCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "token test-token", r.Header.Get("Authorization"))
		require.Equal(t, "main", r.URL.Query().Get("ref"))
		switch r.URL.Path {
		case "/api/v1/repos/org/atlas/contents-ext/large.log":
			require.Contains(t, r.URL.Query().Get("includes"), "commit_metadata")
			require.Contains(t, r.URL.Query().Get("includes"), "commit_message")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"file_contents": map[string]any{
					"type": "file", "name": "large.log", "path": "large.log", "sha": "bigsha",
					"size": MaxRepositoryFileBytes + 1, "last_commit_sha": "headsha",
					"last_commit_message": "grow log", "last_author_date": "2026-12-25T10:00:00Z",
				},
			})
		case "/api/v1/repos/org/atlas/contents-ext/binary.bin":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"file_contents": map[string]any{
					"type": "file", "name": "binary.bin", "path": "binary.bin", "sha": "binsha", "size": 4,
				},
			})
		case "/api/v1/repos/org/atlas/contents-ext/notes.txt":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"file_contents": map[string]any{
					"type": "file", "name": "notes.txt", "path": "notes.txt", "sha": "txtsha", "size": 12,
					"last_commit_sha": "headsah", "last_commit_message": "add notes",
				},
			})
		case "/api/v1/repos/org/atlas/contents-ext/link":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"file_contents": map[string]any{"type": "symlink", "name": "link", "path": "link", "sha": "link"},
			})
		case "/api/v1/repos/org/atlas/contents/large.log":
			contentCalls.Add(1)
			http.Error(w, "large content must not be downloaded", http.StatusInternalServerError)
		case "/api/v1/repos/org/atlas/contents/binary.bin":
			contentCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"type": "file", "name": "binary.bin", "path": "binary.bin", "sha": "binsha", "size": 4,
				"encoding": "base64", "content": base64.StdEncoding.EncodeToString([]byte{0x01, 0x00, 0xff, 0x02}),
			})
		case "/api/v1/repos/org/atlas/contents/notes.txt":
			contentCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"type": "file", "name": "notes.txt", "path": "notes.txt", "sha": "txtsha", "size": 12,
				"encoding": "base64", "content": base64.StdEncoding.EncodeToString([]byte("hello\nworld\n")),
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := NewWithConfig(srv.URL, "test-token", "org")
	large, err := c.GetRepositoryFile(context.Background(), "atlas", "main", "large.log")
	require.NoError(t, err)
	assert.True(t, large.TooLarge)
	assert.False(t, large.Binary)
	assert.Empty(t, large.Content)
	assert.Equal(t, int64(MaxRepositoryFileBytes+1), large.Size)
	assert.Equal(t, "headsha", large.LastCommitSHA)
	require.NotNil(t, large.LastAuthorDate)
	assert.Equal(t, time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC), large.LastAuthorDate.UTC())
	assert.Equal(t, int32(0), contentCalls.Load(), "large files must never fetch content")

	binaryFile, err := c.GetRepositoryFile(context.Background(), "atlas", "main", "binary.bin")
	require.NoError(t, err)
	assert.True(t, binaryFile.Binary)
	assert.Empty(t, binaryFile.Content)
	assert.False(t, binaryFile.TooLarge)

	textFile, err := c.GetRepositoryFile(context.Background(), "atlas", "main", "notes.txt")
	require.NoError(t, err)
	assert.False(t, textFile.Binary)
	assert.False(t, textFile.TooLarge)
	assert.Equal(t, "hello\nworld\n", textFile.Content)
	assert.Equal(t, "headsah", textFile.LastCommitSHA)

	link, err := c.GetRepositoryFile(context.Background(), "atlas", "main", "link")
	require.NoError(t, err)
	assert.Equal(t, "symlink", link.Type)
	assert.Equal(t, int32(2), contentCalls.Load(), "only small files and binaries fetch content")
}

func TestGetRepositoryRawStreamsProviderMedia(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "dev", r.URL.Query().Get("ref"))
		require.Equal(t, "token test-token", r.Header.Get("Authorization"))
		if r.URL.Path != "/api/v1/repos/org/atlas/media/dir/logo.bin" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Length", "4")
		_, _ = w.Write([]byte{0x89, 0x50, 0x4e, 0x47})
	}))
	defer srv.Close()

	c := NewWithConfig(srv.URL, "test-token", "org")
	raw, err := c.GetRepositoryRaw(context.Background(), "atlas", "dev", "dir/logo.bin")
	require.NoError(t, err)
	defer raw.Body.Close()
	assert.Equal(t, "logo.bin", raw.Name)
	assert.Equal(t, "application/octet-stream", raw.ContentType)
	assert.Equal(t, int64(4), raw.ContentLength)
	body, err := io.ReadAll(raw.Body)
	require.NoError(t, err)
	assert.Equal(t, []byte{0x89, 0x50, 0x4e, 0x47}, body)

	_, err = c.GetRepositoryRaw(context.Background(), "atlas", "dev", "missing.bin")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "status 404")
}

func TestListRepositoryCommitsForPathPageHonorsProviderHeaders(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/api/v1/repos/org/atlas/commits", r.URL.Path)
		require.Equal(t, "app/main.go", r.URL.Query().Get("path"))
		require.Equal(t, "main", r.URL.Query().Get("sha"))
		require.Equal(t, "2", r.URL.Query().Get("page"))
		w.Header().Set("X-Total-Count", "75")
		w.Header().Set("X-PerPage", "30")
		w.Header().Set("X-HasMore", "true")
		_ = json.NewEncoder(w).Encode([]map[string]any{
			{"sha": "c2", "commit": map[string]any{
				"message": "update file", "author": map[string]any{"name": "Ada", "email": "ada@example.com", "date": "2026-12-25T10:00:00Z"},
			}},
		})
	}))
	defer srv.Close()

	c := NewWithConfig(srv.URL, "test-token", "org")
	commits, hasMore, err := c.ListRepositoryCommitsForPathPage(context.Background(), "atlas", "main", "/app/main.go", 2, 50)
	require.NoError(t, err)
	assert.True(t, hasMore)
	require.Len(t, commits, 1)
	assert.Equal(t, "c2", commits[0].SHA)
	assert.Equal(t, "Ada", commits[0].AuthorName)
}

func TestGetRepositoryBlameAttributesLinesAcrossInsertions(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/repos/org/atlas/commits":
			require.Equal(t, "app/main.go", r.URL.Query().Get("path"))
			w.Header().Set("X-Total-Count", "2")
			w.Header().Set("X-HasMore", "false")
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"sha": "c2", "commit": map[string]any{
					"message": "update line two", "author": map[string]any{"name": "Ada", "email": "ada@example.com", "date": "2026-12-25T10:00:00Z"},
				}},
				{"sha": "c1", "commit": map[string]any{
					"message": "initial commit", "author": map[string]any{"name": "Ben", "email": "ben@example.com", "date": "2026-12-24T10:00:00Z"},
				}},
			})
		case "/api/v1/repos/org/atlas/git/commits/c2.diff":
			_, _ = w.Write([]byte(`diff --git a/app/main.go b/app/main.go
--- a/app/main.go
+++ b/app/main.go
@@ -1,3 +1,4 @@
+inserted
 line1
-line2
+line2 updated
 line3
`))
		case "/api/v1/repos/org/atlas/git/commits/c1.diff":
			_, _ = w.Write([]byte(`diff --git a/app/main.go b/app/main.go
--- /dev/null
+++ b/app/main.go
@@ -0,0 +1,3 @@
+line1
+line2
+line3
`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := NewWithConfig(srv.URL, "test-token", "org")
	blame, err := c.GetRepositoryBlame(
		context.Background(), "atlas", "main", "app/main.go",
		"inserted\nline1\nline2 updated\nline3\n",
	)
	require.NoError(t, err)
	assert.False(t, blame.Partial)
	require.Len(t, blame.Lines, 4)
	assert.Equal(t, 1, blame.Lines[0].Line)
	assert.Equal(t, "c2", blame.Lines[0].SHA)
	assert.Equal(t, "Ada", blame.Lines[0].AuthorName)
	assert.Equal(t, "ada@example.com", blame.Lines[0].AuthorEmail)
	assert.Equal(t, "update line two", blame.Lines[0].Message)
	assert.Equal(t, time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC), blame.Lines[0].CommittedAt.UTC())
	assert.Equal(t, "c1", blame.Lines[1].SHA)
	assert.Equal(t, "Ben", blame.Lines[1].AuthorName)
	assert.Equal(t, "c2", blame.Lines[2].SHA)
	assert.Equal(t, "c1", blame.Lines[3].SHA)
}

func TestExtractFileDiffSelectsTargetSectionAndOldPath(t *testing.T) {
	diff := []byte(strings.Join([]string{
		"diff --git a/other.txt b/other.txt",
		"--- a/other.txt",
		"+++ b/other.txt",
		"@@ -1 +1 @@",
		"-old",
		"+new",
		"diff --git a/old/name.go b/app/main.go",
		"similarity index 80%",
		"rename from old/name.go",
		"rename to app/main.go",
		"--- a/old/name.go",
		"+++ b/app/main.go",
		"@@ -2,2 +2,2 @@",
		" keep",
		"-before",
		"+after",
	}, "\n"))
	section, ok := extractFileDiff(diff, "app/main.go")
	require.True(t, ok)
	assert.Equal(t, "old/name.go", section.oldPath)
	assert.Equal(t, "app/main.go", section.newPath)
	require.Len(t, section.hunks, 1)
	assert.Equal(t, 2, section.hunks[0].newStart)
	require.Len(t, section.hunks[0].lines, 3)
	assert.Equal(t, byte('-'), section.hunks[0].lines[1].kind)
	assert.Equal(t, "before", section.hunks[0].lines[1].text)
}

func TestExtractFileDiffKeepsHunkLinesThatLookLikeHeaders(t *testing.T) {
	diff := []byte(strings.Join([]string{
		"diff --git a/doc.md b/doc.md",
		"--- a/doc.md",
		"+++ b/doc.md",
		"@@ -1,2 +1,2 @@",
		"--- removed markdown rule",
		"+++ added markdown rule",
		" context",
	}, "\n"))
	section, ok := extractFileDiff(diff, "doc.md")
	require.True(t, ok)
	assert.Equal(t, "doc.md", section.oldPath)
	assert.Equal(t, "doc.md", section.newPath)
	require.Len(t, section.hunks, 1)
	require.Len(t, section.hunks[0].lines, 3)
	assert.Equal(t, byte('-'), section.hunks[0].lines[0].kind)
	assert.Equal(t, "-- removed markdown rule", section.hunks[0].lines[0].text)
	assert.Equal(t, byte('+'), section.hunks[0].lines[1].kind)
	assert.Equal(t, "++ added markdown rule", section.hunks[0].lines[1].text)
}
