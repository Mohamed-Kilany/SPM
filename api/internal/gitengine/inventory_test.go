package gitengine

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGetRepositoryParsesMetadataAnd404(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/missing") {
			http.NotFound(w, r)
			return
		}
		require.Equal(t, "/api/v1/repos/org/atlas", r.URL.Path)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":             42,
			"name":           "atlas",
			"full_name":      "org/atlas",
			"html_url":       "http://gitea/org/atlas",
			"clone_url":      "http://gitea/org/atlas.git",
			"default_branch": "trunk",
			"empty":          false,
			"protected":      false,
			"updated_at":     "2026-12-09T10:00:00Z",
		})
	}))
	defer srv.Close()

	c := NewWithConfig(srv.URL, "tok", "org")
	info, err := c.GetRepository(context.Background(), "atlas")
	require.NoError(t, err)
	assert.Equal(t, int64(42), info.ID)
	assert.Equal(t, "org/atlas", info.FullName)
	assert.Equal(t, "trunk", info.DefaultBranch)
	assert.Equal(t, "http://gitea/org/atlas", info.HTMLURL)
	require.NotNil(t, info.UpdatedAt)

	_, err = c.GetRepository(context.Background(), "missing")
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrRepositoryNotFound))
}

func TestGetRepositoryByIDParsesRenamedRepository(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/repositories/42" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": 42, "name": "atlas-renamed", "full_name": "org/atlas-renamed", "default_branch": "main",
		})
	}))
	defer srv.Close()

	c := NewWithConfig(srv.URL, "tok", "org")
	info, err := c.GetRepositoryByID(context.Background(), 42)
	require.NoError(t, err)
	assert.Equal(t, "org/atlas-renamed", info.FullName)

	_, err = c.GetRepositoryByID(context.Background(), 99)
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrRepositoryNotFound))
}

func TestListRepositoryCommitsPagePaginates(t *testing.T) {
	requests := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		assert.Equal(t, "/api/v1/repos/org/atlas/commits", r.URL.Path)
		assert.Equal(t, "2", r.URL.Query().Get("page"))
		assert.Equal(t, "2", r.URL.Query().Get("limit"))
		assert.Equal(t, "main", r.URL.Query().Get("sha"))
		w.Header().Set("X-Total-Count", "5")
		entries := []map[string]any{
			{"sha": "aaaa", "commit": map[string]any{
				"message": "second page",
				"author":  map[string]any{"name": "Ada", "email": "ada@example.com", "date": "2026-12-09T10:00:00Z"},
			}},
			{"sha": "bbbb", "commit": map[string]any{
				"message": "older",
				"author":  map[string]any{"name": "Ben", "email": "ben@example.com", "date": "2026-12-08T10:00:00Z"},
			}},
		}
		_ = json.NewEncoder(w).Encode(entries)
	}))
	defer srv.Close()

	c := NewWithConfig(srv.URL, "tok", "org")
	commits, hasMore, err := c.ListRepositoryCommitsPage(context.Background(), "atlas", "main", 2, 2)
	require.NoError(t, err)
	assert.Equal(t, 1, requests)
	require.Len(t, commits, 2)
	assert.Equal(t, "aaaa", commits[0].SHA)
	assert.Equal(t, "ada@example.com", commits[0].AuthorEmail)
	assert.True(t, hasMore, "page 2 of 5 rows with limit 2 still has a third page")

	// Without X-Total-Count a full page is treated as possibly having more.
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode([]map[string]any{
			{"sha": "cccc", "commit": map[string]any{"message": "only", "author": map[string]any{"name": "Ada"}}},
		})
	}))
	defer srv2.Close()
	c2 := NewWithConfig(srv2.URL, "tok", "org")
	page, more, err := c2.ListRepositoryCommitsPage(context.Background(), "atlas", "main", 1, 1)
	require.NoError(t, err)
	require.Len(t, page, 1)
	assert.True(t, more)
}

func TestListRepositoryBranchesPageUsesHeadersAndProtection(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v1/repos/org/atlas/branches", r.URL.Path)
		assert.Equal(t, "1", r.URL.Query().Get("page"))
		assert.Equal(t, "2", r.URL.Query().Get("limit"))
		w.Header().Set("X-Total-Count", "2")
		_ = json.NewEncoder(w).Encode([]map[string]any{
			{
				"name": "main", "protected": true,
				"commit": map[string]any{"id": "abc123", "message": "init", "timestamp": "2026-12-09T10:00:00Z"},
			},
			{
				"name": "feature/x", "protected": false,
				"commit": map[string]any{"id": "def456", "message": "work", "timestamp": "2026-12-09T11:00:00Z"},
			},
		})
	}))
	defer srv.Close()

	c := NewWithConfig(srv.URL, "tok", "org")
	branches, hasMore, err := c.ListRepositoryBranchesPage(context.Background(), "atlas", 1, 2)
	require.NoError(t, err)
	assert.False(t, hasMore)
	require.Len(t, branches, 2)
	assert.True(t, branches[0].Protected)
	assert.Equal(t, "abc123", branches[0].CommitSHA)
	assert.Equal(t, "work", branches[1].CommitMessage)
}

func TestListRepositoryTagsPageParsesAnnotation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v1/repos/org/atlas/tags", r.URL.Path)
		assert.Equal(t, "1", r.URL.Query().Get("page"))
		assert.Equal(t, "2", r.URL.Query().Get("limit"))
		w.Header().Set("X-Total-Count", "2")
		_ = json.NewEncoder(w).Encode([]map[string]any{
			{
				"name": "v1.0.0", "message": "release one",
				"tagger": map[string]any{"name": "Release Bot", "email": "bot@example.com", "date": "2026-12-09T12:00:00Z"},
				"commit": map[string]any{"sha": "abc123", "message": "commit message"},
			},
			{
				"name": "v0.9.0",
				"commit": map[string]any{
					"sha": "def456", "message": "fallback message",
					"author": map[string]any{"name": "Ada", "email": "ada@example.com", "date": "2026-11-01T08:00:00Z"},
				},
			},
		})
	}))
	defer srv.Close()

	c := NewWithConfig(srv.URL, "tok", "org")
	tags, hasMore, err := c.ListRepositoryTagsPage(context.Background(), "atlas", 1, 2)
	require.NoError(t, err)
	assert.False(t, hasMore)
	require.Len(t, tags, 2)
	assert.Equal(t, "v1.0.0", tags[0].Name)
	assert.Equal(t, "abc123", tags[0].CommitSHA)
	assert.Equal(t, "release one", tags[0].Message)
	assert.Equal(t, "Release Bot", tags[0].TaggerName)
	assert.Equal(t, time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC), tags[0].TaggedAt.UTC())
	assert.Equal(t, "fallback message", tags[1].Message)
	assert.Equal(t, "Ada", tags[1].TaggerName)
}
