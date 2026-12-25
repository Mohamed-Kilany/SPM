//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"spm-platform/api/internal/gitengine"
	"spm-platform/api/internal/reposync"
)

// mockGiteaInventory proves repository synchronization against a paginated
// provider double while using a real PostgreSQL database.
type mockGiteaInventory struct {
	mu              sync.Mutex
	metadataMissing bool
	byIDRenamed     bool
	failMetadata    bool
	branchCount     int
	tagCount        int
	commitCount     int
	renamedName     string
	fullName        string
	branchPageCalls map[int]bool
	tagPageCalls    map[int]bool
	commitPageCalls map[int]bool
}

func newMockGiteaInventory() *mockGiteaInventory {
	return &mockGiteaInventory{
		branchCount: 55, tagCount: 55, commitCount: 60,
		branchPageCalls: map[int]bool{}, tagPageCalls: map[int]bool{}, commitPageCalls: map[int]bool{},
	}
}

func (m *mockGiteaInventory) update(mutate func(*mockGiteaInventory)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	mutate(m)
}

type mockGiteaSnapshot struct {
	metadataMissing bool
	byIDRenamed     bool
	failMetadata    bool
	branchCount     int
	tagCount        int
	commitCount     int
	renamedName     string
	fullName        string
}

func (m *mockGiteaInventory) read() mockGiteaSnapshot {
	m.mu.Lock()
	defer m.mu.Unlock()
	return mockGiteaSnapshot{
		metadataMissing: m.metadataMissing,
		byIDRenamed:     m.byIDRenamed,
		failMetadata:    m.failMetadata,
		branchCount:     m.branchCount,
		tagCount:        m.tagCount,
		commitCount:     m.commitCount,
		renamedName:     m.renamedName,
		fullName:        m.fullName,
	}
}

func pageWindow(total, page, limit int) (int, int) {
	start := (page - 1) * limit
	if start > total {
		start = total
	}
	end := start + limit
	if end > total {
		end = total
	}
	return start, end
}

func queryInt(r *http.Request, key string, fallback int) int {
	raw := r.URL.Query().Get(key)
	if raw == "" {
		return fallback
	}
	value, err := strconv.Atoi(raw)
	if err != nil || value < 1 {
		return fallback
	}
	return value
}

func newMockGiteaServer(t *testing.T, repoName string, state *mockGiteaInventory) *httptest.Server {
	t.Helper()
	providerID := int64(4242)
	base := "/api/v1/repos/org/" + repoName
	headSHA := strings.Repeat("a", 40)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		snapshot := state.read()
		w.Header().Set("Content-Type", "application/json")
		writeJSON := func(value any) {
			_ = json.NewEncoder(w).Encode(value)
		}
		switch {
		case r.URL.Path == base:
			if snapshot.failMetadata {
				http.Error(w, "provider unavailable", http.StatusInternalServerError)
				return
			}
			if snapshot.metadataMissing {
				http.NotFound(w, r)
				return
			}
			writeJSON(map[string]any{
				"id": providerID, "name": repoName, "full_name": "org/" + repoName,
				"html_url":       "http://gitea/org/" + repoName,
				"clone_url":      "http://gitea/org/" + repoName + ".git",
				"default_branch": "main", "empty": false,
				"updated_at": "2026-12-09T10:00:00Z",
			})
		case r.URL.Path == fmt.Sprintf("/api/v1/repositories/%d", providerID):
			if snapshot.byIDRenamed {
				writeJSON(map[string]any{
					"id": providerID, "name": snapshot.renamedName,
					"full_name": snapshot.fullName, "default_branch": "main",
				})
				return
			}
			if snapshot.metadataMissing {
				http.NotFound(w, r)
				return
			}
			writeJSON(map[string]any{
				"id": providerID, "name": repoName, "full_name": "org/" + repoName,
				"default_branch": "main",
			})
		case r.URL.Path == base+"/branches":
			page := queryInt(r, "page", 1)
			limit := queryInt(r, "limit", 50)
			state.mu.Lock()
			state.branchPageCalls[page] = true
			state.mu.Unlock()
			branches := make([]map[string]any, 0)
			for i := 0; i < snapshot.branchCount; i++ {
				name := fmt.Sprintf("feature/%03d", i)
				protected := false
				sha := fmt.Sprintf("%040x", i+2)
				if i == 0 {
					name, protected, sha = "main", true, headSHA
				}
				branches = append(branches, map[string]any{
					"name": name, "protected": protected,
					"commit": map[string]any{
						"id": sha, "message": fmt.Sprintf("branch work %d", i),
						"timestamp": "2026-12-09T11:00:00Z",
					},
				})
			}
			start, end := pageWindow(len(branches), page, limit)
			w.Header().Set("X-Total-Count", strconv.Itoa(len(branches)))
			writeJSON(branches[start:end])
		case r.URL.Path == base+"/tags":
			page := queryInt(r, "page", 1)
			limit := queryInt(r, "limit", 50)
			state.mu.Lock()
			state.tagPageCalls[page] = true
			state.mu.Unlock()
			tags := make([]map[string]any, 0)
			for i := 0; i < snapshot.tagCount; i++ {
				tags = append(tags, map[string]any{
					"name": fmt.Sprintf("v1.0.%03d", i), "message": fmt.Sprintf("release %d", i),
					"tagger": map[string]any{
						"name": "Release Bot", "email": "release@example.com",
						"date": "2026-12-09T12:00:00Z",
					},
					"commit": map[string]any{
						"sha": fmt.Sprintf("%040x", i+2), "message": "commit",
					},
				})
			}
			start, end := pageWindow(len(tags), page, limit)
			w.Header().Set("X-Total-Count", strconv.Itoa(len(tags)))
			writeJSON(tags[start:end])
		case r.URL.Path == base+"/commits":
			page := queryInt(r, "page", 1)
			limit := queryInt(r, "limit", 50)
			state.mu.Lock()
			state.commitPageCalls[page] = true
			state.mu.Unlock()
			commits := make([]map[string]any, 0)
			for i := 0; i < snapshot.commitCount; i++ {
				sha := headSHA
				if i > 0 {
					sha = fmt.Sprintf("%040x", i+2)
				}
				commits = append(commits, map[string]any{
					"sha": sha,
					"commit": map[string]any{
						"message": fmt.Sprintf("commit message %d", i),
						"author": map[string]any{
							"name": "Ada Lovelace", "email": "ada@example.com",
							"date": "2026-12-09T10:00:00Z",
						},
					},
				})
			}
			start, end := pageWindow(len(commits), page, limit)
			w.Header().Set("X-Total-Count", strconv.Itoa(len(commits)))
			writeJSON(commits[start:end])
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestRepositorySync_PaginatesIdempotentlyAndSurfacesProviderState(t *testing.T) {
	skipIfNoStack(t)

	pool := deliveryPool(t)
	ctx := context.Background()
	repoName := fmt.Sprintf("cod01-repo-%d", time.Now().UnixNano())
	projectID, repoID := deliveryProjectAndRepo(t, pool, repoName)

	state := newMockGiteaInventory()
	srv := newMockGiteaServer(t, repoName, state)
	client := gitengine.NewWithConfig(srv.URL, "test-token", "org")
	syncer := reposync.New(pool, nil, client)

	// First sync collects every provider page and records authoritative
	// default-branch, protection and tag metadata.
	first, err := syncer.SyncRepository(ctx, projectID, repoID, "scheduled")
	require.NoError(t, err)
	assert.Equal(t, "ok", first.SyncStatus)
	assert.Equal(t, "main", first.DefaultBranch)
	assert.Equal(t, strings.Repeat("a", 40), first.DefaultBranchSHA)
	assert.True(t, first.DefaultBranchProtected)
	assert.Equal(t, "org/"+repoName, first.ProviderFullName)
	require.NotNil(t, first.ProviderRepoID)
	assert.EqualValues(t, 4242, *first.ProviderRepoID)
	require.NotNil(t, first.LastSyncedAt)
	assert.Empty(t, first.LastSyncError)
	assert.Equal(t, 55, first.BranchCount)
	assert.Equal(t, 55, first.TagCount)
	assert.Equal(t, 60, first.CommitCount)

	state.mu.Lock()
	assert.True(t, state.branchPageCalls[1] && state.branchPageCalls[2], "branches must be paged")
	assert.True(t, state.tagPageCalls[1] && state.tagPageCalls[2], "tags must be paged")
	assert.True(t, state.commitPageCalls[1] && state.commitPageCalls[2], "commits must be paged")
	state.mu.Unlock()

	var storedBranch, storedTag, storedCommit int
	require.NoError(t, pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM git_branches WHERE repository_id=$1 AND status='active'`, repoID).Scan(&storedBranch))
	require.NoError(t, pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM git_tags WHERE repository_id=$1`, repoID).Scan(&storedTag))
	require.NoError(t, pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM git_commits WHERE repository_id=$1`, repoID).Scan(&storedCommit))
	assert.Equal(t, 55, storedBranch)
	assert.Equal(t, 55, storedTag)
	assert.Equal(t, 60, storedCommit)

	var protected bool
	var branchMessage string
	require.NoError(t, pool.QueryRow(ctx, `
		SELECT protected, commit_message FROM git_branches WHERE repository_id=$1 AND name='main'`, repoID).
		Scan(&protected, &branchMessage))
	assert.True(t, protected)
	assert.Equal(t, "branch work 0", branchMessage)
	var tagger, tagMessage string
	require.NoError(t, pool.QueryRow(ctx, `
		SELECT tagger_name, message FROM git_tags WHERE repository_id=$1 AND name='v1.0.000'`, repoID).
		Scan(&tagger, &tagMessage))
	assert.Equal(t, "Release Bot", tagger)
	assert.Equal(t, "release 0", tagMessage)

	// Re-running is idempotent: same row identity, no duplicates.
	var firstTagID string
	require.NoError(t, pool.QueryRow(ctx, `
		SELECT id::text FROM git_tags WHERE repository_id=$1 AND name='v1.0.000'`, repoID).Scan(&firstTagID))
	idle, err := syncer.SyncRepository(ctx, projectID, repoID, "scheduled")
	require.NoError(t, err)
	assert.Equal(t, "ok", idle.SyncStatus)
	assert.Equal(t, 55, idle.BranchCount)
	assert.Equal(t, 55, idle.TagCount)
	assert.Equal(t, 60, idle.CommitCount)
	require.NotNil(t, idle.LastSyncedAt)
	previousSynced := *idle.LastSyncedAt
	var secondTagID string
	require.NoError(t, pool.QueryRow(ctx, `
		SELECT id::text FROM git_tags WHERE repository_id=$1 AND name='v1.0.000'`, repoID).Scan(&secondTagID))
	assert.Equal(t, firstTagID, secondTagID, "idempotent sync must keep row identity")
	require.NoError(t, pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM git_tags WHERE repository_id=$1`, repoID).Scan(&storedTag))
	assert.Equal(t, 55, storedTag)

	// Provider downtime records an error while preserving cached inventory and
	// the previous successful sync timestamp.
	state.update(func(s *mockGiteaInventory) { s.failMetadata = true })
	failed, err := syncer.SyncRepository(ctx, projectID, repoID, "scheduled")
	require.Error(t, err)
	assert.Equal(t, "error", failed.SyncStatus)
	assert.NotEmpty(t, failed.LastSyncError)
	require.NotNil(t, failed.LastSyncedAt)
	assert.Equal(t, previousSynced.UTC(), failed.LastSyncedAt.UTC())
	assert.Equal(t, 55, failed.BranchCount)
	assert.Equal(t, 55, failed.TagCount)
	assert.Equal(t, 60, failed.CommitCount)

	// A 404 that resolves to a different provider name is surfaced as renamed.
	state.update(func(s *mockGiteaInventory) {
		s.failMetadata = false
		s.metadataMissing = true
		s.byIDRenamed = true
		s.renamedName = repoName + "-renamed"
		s.fullName = "org/" + repoName + "-renamed"
	})
	renamed, err := syncer.SyncRepository(ctx, projectID, repoID, "scheduled")
	require.Error(t, err)
	assert.Equal(t, "renamed", renamed.SyncStatus)
	assert.Equal(t, "org/"+repoName+"-renamed", renamed.ProviderFullName)
	assert.Contains(t, renamed.LastSyncError, "renamed")
	assert.Equal(t, 55, renamed.BranchCount)

	var activities int
	require.NoError(t, pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM activity_events
		WHERE project_id=$1 AND entity_id=$2 AND entity_type='repository' AND action='sync_failed'`,
		projectID, repoID).Scan(&activities))
	assert.GreaterOrEqual(t, activities, 1)

	// An unresolved 404 is surfaced as missing and keeps cached history.
	state.update(func(s *mockGiteaInventory) {
		s.byIDRenamed = false
		s.fullName = ""
	})
	missing, err := syncer.SyncRepository(ctx, projectID, repoID, "scheduled")
	require.Error(t, err)
	assert.Equal(t, "missing", missing.SyncStatus)
	assert.NotEmpty(t, missing.LastSyncError)
	assert.Equal(t, 55, missing.BranchCount)
	require.NotNil(t, missing.LastSyncedAt)

	// Recovery to a smaller provider inventory marks removed branches deleted
	// and deletes removed tags while retaining already-cached commit history.
	state.update(func(s *mockGiteaInventory) {
		s.metadataMissing = false
		s.branchCount = 1
		s.tagCount = 1
		s.commitCount = 1
	})
	recovered, err := syncer.SyncRepository(ctx, projectID, repoID, "scheduled")
	require.NoError(t, err)
	assert.Equal(t, "ok", recovered.SyncStatus)
	assert.Equal(t, 1, recovered.BranchCount)
	assert.Equal(t, 1, recovered.TagCount)
	assert.Equal(t, 60, recovered.CommitCount)
	require.NoError(t, pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM git_branches WHERE repository_id=$1 AND status='deleted'`, repoID).Scan(&storedBranch))
	assert.Equal(t, 54, storedBranch)
	require.NoError(t, pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM git_tags WHERE repository_id=$1`, repoID).Scan(&storedTag))
	assert.Equal(t, 1, storedTag)

	// Manual trigger returns the same state without duplicating scheduled
	// activity; the HTTP handler owns the actor-attributed manual activity.
	manual, err := syncer.SyncRepository(ctx, projectID, repoID, "manual")
	require.NoError(t, err)
	assert.Equal(t, "ok", manual.SyncStatus)
	assert.Equal(t, 1, manual.BranchCount)
}
