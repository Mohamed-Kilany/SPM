package gitengine

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestListRepositoryTreePageUsesRecursivePagination(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "token test-token", r.Header.Get("Authorization"))
		require.Equal(t, "/api/v1/repos/org/atlas/git/trees/commitsha", r.URL.Path)
		require.Equal(t, "true", r.URL.Query().Get("recursive"))
		require.Equal(t, "2", r.URL.Query().Get("page"))
		require.Equal(t, "500", r.URL.Query().Get("per_page"))
		require.NoError(t, json.NewEncoder(w).Encode(map[string]any{
			"sha": "treesha", "page": 2, "total_count": 1001,
			"truncate_notice": "tree was cut",
			"tree": []map[string]any{
				{"path": "src/app.go", "mode": "100644", "type": "blob", "sha": "blob1", "size": 42},
				{"path": "src", "mode": "040000", "type": "tree", "sha": "tree1", "size": 0},
			},
		}))
	}))
	defer server.Close()

	client := NewWithConfig(server.URL, "test-token", "org")
	page, err := client.ListRepositoryTreePage(context.Background(), "atlas", "commitsha", 2, 500, true)
	require.NoError(t, err)
	assert.Equal(t, "treesha", page.SHA)
	assert.Equal(t, int64(1001), page.TotalCount)
	assert.Equal(t, "tree was cut", page.TruncatedNotice)
	require.Len(t, page.Entries, 2)
	assert.Equal(t, "src/app.go", page.Entries[0].Path)
	assert.Equal(t, int64(42), page.Entries[0].Size)
}

func TestGetRepositoryBlobDecodesAndBoundsProviderResponses(t *testing.T) {
	content := "package main\n\nfunc main() {}\n"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "token test-token", r.Header.Get("Authorization"))
		switch r.URL.Path {
		case "/api/v1/repos/org/atlas/git/blobs/small":
			encoded := base64.StdEncoding.EncodeToString([]byte(content))
			// Gitea wraps base64 content across lines.
			wrapped := encoded[:8] + "\n" + encoded[8:]
			require.NoError(t, json.NewEncoder(w).Encode(map[string]any{
				"sha": "small", "size": len(content), "encoding": "base64", "content": wrapped,
			}))
		case "/api/v1/repos/org/atlas/git/blobs/large":
			require.NoError(t, json.NewEncoder(w).Encode(map[string]any{
				"sha": "large", "size": MaxRepositoryBlobBytes + 1, "encoding": "base64",
				"content": base64.StdEncoding.EncodeToString([]byte(strings.Repeat("x", MaxRepositoryBlobBytes+1))),
			}))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	client := NewWithConfig(server.URL, "test-token", "org")
	blob, err := client.GetRepositoryBlob(context.Background(), "atlas", "small")
	require.NoError(t, err)
	assert.Equal(t, "small", blob.SHA)
	assert.Equal(t, int64(len(content)), blob.Size)
	assert.Equal(t, content, string(blob.Content))

	_, err = client.GetRepositoryBlob(context.Background(), "atlas", "large")
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrRepositoryBlobTooLarge))
}
