//go:build integration

package integration

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"spm-platform/api/internal/audit"
	"spm-platform/api/internal/auth"
	"spm-platform/api/internal/codesearch"
	"spm-platform/api/internal/gitengine"
	"spm-platform/api/internal/models"
	"spm-platform/api/internal/workspace"
)

func createCodeSearchUser(t *testing.T, pool *pgxpool.Pool, projectID uuid.UUID, role, label string) uuid.UUID {
	t.Helper()
	ctx := context.Background()
	username := fmt.Sprintf("cod07-%s-%d", label, time.Now().UnixNano())
	var id uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `
		INSERT INTO users (username, email, password_hash, role, display_name)
		VALUES ($1, $2, 'integration-hash', 'member', $3)
		RETURNING id`, username, username+"@codesearch.test", strings.Title(label)).Scan(&id))
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id=$1`, id)
	})
	_, err := pool.Exec(ctx, `
		INSERT INTO project_members (project_id, user_id, role) VALUES ($1, $2, $3)`,
		projectID, id, role)
	require.NoError(t, err)
	return id
}

func codeSearchRequest(t *testing.T, router http.Handler, method, target string, userID uuid.UUID, body any) *httptest.ResponseRecorder {
	t.Helper()
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		require.NoError(t, err)
		reader = bytes.NewReader(raw)
	}
	req := httptest.NewRequest(method, target, reader)
	if userID != uuid.Nil {
		req.Header.Set("X-Test-User", userID.String())
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, req)
	return recorder
}

func TestCodeSearch_IndexFiltersPermissionsLifecycleAndAudit(t *testing.T) {
	skipIfNoStack(t)

	pool := deliveryPool(t)
	ctx := context.Background()
	suffix := time.Now().UnixNano()
	repoNameA := fmt.Sprintf("cod07-repo-a-%d", suffix)
	repoNameB := fmt.Sprintf("cod07-repo-b-%d", suffix)
	projectA, repoA := deliveryProjectAndRepo(t, pool, repoNameA)
	projectB, repoB := deliveryProjectAndRepo(t, pool, repoNameB)

	memberID := createCodeSearchUser(t, pool, projectA, "developer", "developer")
	testerID := createCodeSearchUser(t, pool, projectA, "tester", "tester")
	outsiderID := createCodeSearchUser(t, pool, projectB, "developer", "outsider")

	const (
		shaA1 = "sha-a-main-1"
		shaA2 = "sha-a-feature-2"
		shaB1 = "sha-b-main-1"
	)
	blobContent := map[string]string{
		"blob-configmap": "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: app\ndata:\n  message: \"DeployManifest \u202e<script>alert(1)</script>\"\n",
		"blob-deploy-go": "package deploy\n\n// DeployManifest describes the rollout target.\nconst deployManifest = \"prod\"\n",
		"blob-readme":    "# Readme\n\nNothing secret here.\n",
		"blob-logo":      string([]byte{0x89, 0x50, 0x4e, 0x47, 0x00, 0x01}),
		"blob-plans":     "package plans\n\n// DeployManifest secret branch copy.\nconst plan = \"blue\"\n",
		"blob-secret-b":  "package secret\n\nconst Token = \"DeployManifest forbidden-repo-secret\"\n",
	}
	trees := map[string][]map[string]any{
		shaA1: {
			{"path": "deploy/configmap.yaml", "mode": "100644", "type": "blob", "sha": "blob-configmap", "size": len(blobContent["blob-configmap"])},
			{"path": "docs/readme.md", "mode": "100644", "type": "blob", "sha": "blob-readme", "size": len(blobContent["blob-readme"])},
			{"path": "src/deploy.go", "mode": "100644", "type": "blob", "sha": "blob-deploy-go", "size": len(blobContent["blob-deploy-go"])},
			{"path": "bin/logo.bin", "mode": "100644", "type": "blob", "sha": "blob-logo", "size": len(blobContent["blob-logo"])},
			{"path": "assets/huge.log", "mode": "100644", "type": "blob", "sha": "blob-huge", "size": codesearch.MaxIndexFileBytes + 1},
			{"path": "src", "mode": "040000", "type": "tree", "sha": "tree-src", "size": 0},
		},
		shaA2: {
			{"path": "secret/plans.go", "mode": "100644", "type": "blob", "sha": "blob-plans", "size": len(blobContent["blob-plans"])},
		},
		shaB1: {
			{"path": "internal/secret.go", "mode": "100644", "type": "blob", "sha": "blob-secret-b", "size": len(blobContent["blob-secret-b"])},
		},
	}
	branches := map[string]map[string]string{
		repoNameA: {"main": shaA1, "feature/secret": shaA2},
		repoNameB: {"main": shaB1},
	}
	var failBlobs atomic.Bool
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "token test-token" {
			http.Error(w, "bad token", http.StatusUnauthorized)
			return
		}
		writeJSON := func(value any) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(value)
		}
		prefix := "/api/v1/repos/org/"
		if !strings.HasPrefix(r.URL.Path, prefix) {
			http.NotFound(w, r)
			return
		}
		rest := strings.TrimPrefix(r.URL.Path, prefix)
		parts := strings.SplitN(rest, "/", 2)
		if len(parts) != 2 {
			http.NotFound(w, r)
			return
		}
		repoName, endpoint := parts[0], "/"+parts[1]
		switch {
		case strings.HasPrefix(endpoint, "/branches/"):
			branch := strings.TrimPrefix(endpoint, "/branches/")
			sha, ok := branches[repoName][branch]
			if !ok {
				http.NotFound(w, r)
				return
			}
			writeJSON(map[string]any{"name": branch, "commit": map[string]any{"id": sha}})
		case strings.HasPrefix(endpoint, "/git/trees/"):
			sha := strings.TrimPrefix(endpoint, "/git/trees/")
			entries, ok := trees[sha]
			if !ok {
				http.NotFound(w, r)
				return
			}
			page, _ := strconv.Atoi(r.URL.Query().Get("page"))
			if page < 1 {
				page = 1
			}
			perPage, _ := strconv.Atoi(r.URL.Query().Get("per_page"))
			if perPage < 1 {
				perPage = 50
			}
			start := (page - 1) * perPage
			if start > len(entries) {
				start = len(entries)
			}
			end := start + perPage
			if end > len(entries) {
				end = len(entries)
			}
			writeJSON(map[string]any{
				"sha": sha, "page": page, "total_count": len(entries),
				"tree": entries[start:end],
			})
		case strings.HasPrefix(endpoint, "/git/blobs/"):
			if failBlobs.Load() {
				http.Error(w, "provider blob read failed", http.StatusInternalServerError)
				return
			}
			sha := strings.TrimPrefix(endpoint, "/git/blobs/")
			content, ok := blobContent[sha]
			if !ok {
				http.NotFound(w, r)
				return
			}
			writeJSON(map[string]any{
				"sha": sha, "size": len(content), "encoding": "base64",
				"content": base64.StdEncoding.EncodeToString([]byte(content)),
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(provider.Close)

	gitClient := gitengine.NewWithConfig(provider.URL, "test-token", "org")
	service := codesearch.New(pool, gitClient)
	handler := workspace.NewHandler(pool, nil)
	handler.SetGitClient(gitClient)
	handler.SetCodeSearch(service)
	auditLogger := audit.NewLogger(pool)
	require.NoError(t, auditLogger.EnsurePartitions(ctx, 3))
	handler.SetAuditLogger(auditLogger)

	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(func(c *gin.Context) {
		if raw := strings.TrimSpace(c.GetHeader("X-Test-User")); raw != "" {
			if id, err := uuid.Parse(raw); err == nil {
				c.Set(auth.ClaimsKey, &models.AuthClaims{UserID: id.String(), Role: "member"})
			}
		}
		c.Next()
	})
	router.GET("/api/v1/projects/:id/code-search",
		auth.RequireProjectCapability(pool, auth.CapCodeRead), handler.SearchProjectCode)
	router.GET("/api/v1/projects/:id/repositories/:repoId/code-search",
		auth.RequireProjectCapability(pool, auth.CapCodeRead), handler.SearchRepositoryCode)
	router.POST("/api/v1/projects/:id/repositories/:repoId/code-search/index",
		auth.RequireProjectCapability(pool, auth.CapCodeWrite), handler.IndexRepositoryCodeSearch)

	projectPrefixA := fmt.Sprintf("/api/v1/projects/%s", projectA)
	repoPrefixA := fmt.Sprintf("%s/repositories/%s", projectPrefixA, repoA)
	repoPrefixB := fmt.Sprintf("/api/v1/projects/%s/repositories/%s", projectB, repoB)

	// Before indexing, a repository search still returns index status.
	statusResp := codeSearchRequest(t, router, http.MethodGet, repoPrefixA+"/code-search", memberID, nil)
	require.Equal(t, http.StatusOK, statusResp.Code, statusResp.Body.String())
	var statusPayload codesearch.SearchResponse
	require.NoError(t, json.Unmarshal(statusResp.Body.Bytes(), &statusPayload))
	require.NotNil(t, statusPayload.Status)
	assert.Equal(t, "not_indexed", statusPayload.Status.Status)
	assert.Equal(t, "main", statusPayload.Status.Branch)
	assert.Empty(t, statusPayload.Results)

	// A user who is not a project member cannot read code or index status.
	denied := codeSearchRequest(t, router, http.MethodGet, repoPrefixA+"/code-search?q=DeployManifest", outsiderID, nil)
	require.Equal(t, http.StatusForbidden, denied.Code, denied.Body.String())
	assert.NotContains(t, denied.Body.String(), "DeployManifest")

	// A tester can read code but cannot mutate the index.
	testerIndex := codeSearchRequest(t, router, http.MethodPost, repoPrefixA+"/code-search/index", testerID, nil)
	require.Equal(t, http.StatusForbidden, testerIndex.Code, testerIndex.Body.String())
	var indexRows int
	require.NoError(t, pool.QueryRow(ctx, `
		SELECT count(*) FROM code_search_indexes WHERE repository_id=$1`, repoA).Scan(&indexRows))
	assert.Equal(t, 0, indexRows)

	// A developer builds the default-branch index.
	indexResp := codeSearchRequest(t, router, http.MethodPost, repoPrefixA+"/code-search/index", memberID, nil)
	require.Equal(t, http.StatusOK, indexResp.Code, indexResp.Body.String())
	var status codesearch.IndexStatus
	require.NoError(t, json.Unmarshal(indexResp.Body.Bytes(), &status))
	assert.Equal(t, "ready", status.Status)
	assert.Equal(t, "main", status.Branch)
	assert.Equal(t, shaA1, status.CommitSHA)
	assert.Equal(t, 3, status.FileCount)
	assert.Equal(t, 2, status.SkippedCount)
	assert.False(t, status.Truncated)
	assert.NotNil(t, status.IndexedAt)
	assert.Empty(t, status.LastError)

	// A non-default branch can be indexed separately for branch filtering.
	branchIndex := codeSearchRequest(t, router, http.MethodPost, repoPrefixA+"/code-search/index", memberID, map[string]any{"branch": "feature/secret"})
	require.Equal(t, http.StatusOK, branchIndex.Code, branchIndex.Body.String())
	var branchStatus codesearch.IndexStatus
	require.NoError(t, json.Unmarshal(branchIndex.Body.Bytes(), &branchStatus))
	assert.Equal(t, "ready", branchStatus.Status)
	assert.Equal(t, shaA2, branchStatus.CommitSHA)
	assert.Equal(t, 1, branchStatus.FileCount)

	// Content search is permission-scoped and returns path, line, branch and a
	// sanitized plain-text snippet.
	searchResp := codeSearchRequest(t, router, http.MethodGet, repoPrefixA+"/code-search?q=DeployManifest&limit=25", testerID, nil)
	require.Equal(t, http.StatusOK, searchResp.Code, searchResp.Body.String())
	var searchPayload codesearch.SearchResponse
	require.NoError(t, json.Unmarshal(searchResp.Body.Bytes(), &searchPayload))
	require.NotNil(t, searchPayload.Status)
	assert.Equal(t, "ready", searchPayload.Status.Status)
	assert.Equal(t, "main", searchPayload.Status.Branch)
	require.Len(t, searchPayload.Results, 2)
	var configResult, goResult codesearch.SearchResult
	for _, result := range searchPayload.Results {
		assert.Equal(t, repoA, result.RepositoryID)
		assert.Equal(t, repoNameA, result.RepositoryName)
		assert.Equal(t, "main", result.Branch)
		assert.Equal(t, shaA1, result.CommitSHA)
		assert.NotContains(t, result.Snippet, "\u202e")
		assert.LessOrEqual(t, len([]rune(result.Snippet)), codesearch.MaxSnippetRunes)
		switch result.Path {
		case "deploy/configmap.yaml":
			configResult = result
		case "src/deploy.go":
			goResult = result
		}
	}
	require.Equal(t, "deploy/configmap.yaml", configResult.Path)
	assert.Equal(t, 6, configResult.Line)
	assert.Equal(t, "yaml", configResult.Language)
	assert.Equal(t, "content", configResult.MatchKind)
	assert.Contains(t, configResult.Snippet, "DeployManifest")
	assert.Contains(t, configResult.Snippet, "<script>alert(1)</script>")
	require.Equal(t, "src/deploy.go", goResult.Path)
	assert.Equal(t, 3, goResult.Line)
	assert.Equal(t, "go", goResult.Language)
	assert.Contains(t, goResult.Snippet, "DeployManifest")

	// Filename/path-only search yields a line-1 snippet and path match kind.
	pathResp := codeSearchRequest(t, router, http.MethodGet, repoPrefixA+"/code-search?q=configmap.yaml&branch=main", testerID, nil)
	require.Equal(t, http.StatusOK, pathResp.Code, pathResp.Body.String())
	var pathPayload codesearch.SearchResponse
	require.NoError(t, json.Unmarshal(pathResp.Body.Bytes(), &pathPayload))
	require.Len(t, pathPayload.Results, 1)
	assert.Equal(t, "path", pathPayload.Results[0].MatchKind)
	assert.Equal(t, 1, pathPayload.Results[0].Line)
	assert.Equal(t, "apiVersion: v1", pathPayload.Results[0].Snippet)

	// A query present in both the path and the content reports both matches.
	bothResp := codeSearchRequest(t, router, http.MethodGet, repoPrefixA+"/code-search?q=configmap&branch=main", testerID, nil)
	require.Equal(t, http.StatusOK, bothResp.Code, bothResp.Body.String())
	var bothPayload codesearch.SearchResponse
	require.NoError(t, json.Unmarshal(bothResp.Body.Bytes(), &bothPayload))
	require.Len(t, bothPayload.Results, 1)
	assert.Equal(t, "both", bothPayload.Results[0].MatchKind)
	assert.Equal(t, 2, bothPayload.Results[0].Line)
	assert.Equal(t, "kind: ConfigMap", bothPayload.Results[0].Snippet)

	// Branch, path prefix and language filters compose.
	branchResp := codeSearchRequest(t, router, http.MethodGet, repoPrefixA+"/code-search?q=DeployManifest&branch=feature/secret", testerID, nil)
	require.Equal(t, http.StatusOK, branchResp.Code, branchResp.Body.String())
	var branchPayload codesearch.SearchResponse
	require.NoError(t, json.Unmarshal(branchResp.Body.Bytes(), &branchPayload))
	require.Len(t, branchPayload.Results, 1)
	assert.Equal(t, "secret/plans.go", branchPayload.Results[0].Path)
	assert.Equal(t, "feature/secret", branchPayload.Results[0].Branch)
	assert.Equal(t, 3, branchPayload.Results[0].Line)

	langResp := codeSearchRequest(t, router, http.MethodGet, repoPrefixA+"/code-search?q=DeployManifest&language=go&branch=main", testerID, nil)
	require.Equal(t, http.StatusOK, langResp.Code, langResp.Body.String())
	var langPayload codesearch.SearchResponse
	require.NoError(t, json.Unmarshal(langResp.Body.Bytes(), &langPayload))
	require.Len(t, langPayload.Results, 1)
	assert.Equal(t, "src/deploy.go", langPayload.Results[0].Path)

	pathFilterResp := codeSearchRequest(t, router, http.MethodGet, repoPrefixA+"/code-search?q=DeployManifest&path=deploy/&branch=main", testerID, nil)
	require.Equal(t, http.StatusOK, pathFilterResp.Code, pathFilterResp.Body.String())
	var pathFilterPayload codesearch.SearchResponse
	require.NoError(t, json.Unmarshal(pathFilterResp.Body.Bytes(), &pathFilterPayload))
	require.Len(t, pathFilterPayload.Results, 1)
	assert.Equal(t, "deploy/configmap.yaml", pathFilterPayload.Results[0].Path)

	// Pagination is server-bounded and reports has_more.
	page1 := codeSearchRequest(t, router, http.MethodGet, repoPrefixA+"/code-search?q=DeployManifest&branch=main&limit=1&page=1", testerID, nil)
	require.Equal(t, http.StatusOK, page1.Code, page1.Body.String())
	var pagePayload codesearch.SearchResponse
	require.NoError(t, json.Unmarshal(page1.Body.Bytes(), &pagePayload))
	require.Len(t, pagePayload.Results, 1)
	assert.True(t, pagePayload.HasMore)
	page2 := codeSearchRequest(t, router, http.MethodGet, repoPrefixA+"/code-search?q=DeployManifest&branch=main&limit=1&page=2", testerID, nil)
	require.Equal(t, http.StatusOK, page2.Code, page2.Body.String())
	require.NoError(t, json.Unmarshal(page2.Body.Bytes(), &pagePayload))
	require.Len(t, pagePayload.Results, 1)
	assert.False(t, pagePayload.HasMore)
	assert.NotEqual(t, "deploy/configmap.yaml", pagePayload.Results[0].Path)

	// Query and pagination bounds are enforced.
	shortQuery := codeSearchRequest(t, router, http.MethodGet, projectPrefixA+"/code-search?q=x", testerID, nil)
	require.Equal(t, http.StatusBadRequest, shortQuery.Code, shortQuery.Body.String())
	assert.Contains(t, shortQuery.Body.String(), "VALIDATION_ERROR")
	longQuery := codeSearchRequest(t, router, http.MethodGet, projectPrefixA+"/code-search?q="+strings.Repeat("a", 201), testerID, nil)
	require.Equal(t, http.StatusBadRequest, longQuery.Code, longQuery.Body.String())
	window := codeSearchRequest(t, router, http.MethodGet, projectPrefixA+"/code-search?q=DeployManifest&page=11&limit=100", testerID, nil)
	require.Equal(t, http.StatusBadRequest, window.Code, window.Body.String())
	badRepo := codeSearchRequest(t, router, http.MethodGet, projectPrefixA+"/code-search?q=DeployManifest&repository_id=not-a-uuid", testerID, nil)
	require.Equal(t, http.StatusBadRequest, badRepo.Code, badRepo.Body.String())

	// Project search only returns repositories in the authorized project.
	projectResp := codeSearchRequest(t, router, http.MethodGet, projectPrefixA+"/code-search?q=DeployManifest", testerID, nil)
	require.Equal(t, http.StatusOK, projectResp.Code, projectResp.Body.String())
	var projectPayload codesearch.SearchResponse
	require.NoError(t, json.Unmarshal(projectResp.Body.Bytes(), &projectPayload))
	require.Len(t, projectPayload.Results, 3)
	for _, result := range projectPayload.Results {
		assert.Equal(t, repoA, result.RepositoryID)
	}
	assert.NotContains(t, projectResp.Body.String(), "forbidden-repo-secret")

	// Referencing a repository from another project does not cross the scope.
	crossProject := codeSearchRequest(t, router, http.MethodGet,
		fmt.Sprintf("%s/code-search?q=DeployManifest&repository_id=%s", projectPrefixA, repoB), testerID, nil)
	require.Equal(t, http.StatusNotFound, crossProject.Code, crossProject.Body.String())
	assert.NotContains(t, crossProject.Body.String(), "forbidden-repo-secret")
	// A project A member is forbidden from project B's route before any
	// repository lookup, and a project B member cannot address repo A through
	// their own project path.
	crossRepo := codeSearchRequest(t, router, http.MethodGet, repoPrefixB+"/code-search?q=DeployManifest", memberID, nil)
	require.Equal(t, http.StatusForbidden, crossRepo.Code, crossRepo.Body.String())
	assert.NotContains(t, crossRepo.Body.String(), "forbidden-repo-secret")
	crossRepoRoute := codeSearchRequest(t, router, http.MethodGet,
		fmt.Sprintf("/api/v1/projects/%s/repositories/%s/code-search?q=DeployManifest", projectB, repoA), outsiderID, nil)
	require.Equal(t, http.StatusNotFound, crossRepoRoute.Code, crossRepoRoute.Body.String())
	assert.NotContains(t, crossRepoRoute.Body.String(), "src/deploy.go")

	// The other project's developer can index and search only its own repo.
	indexB := codeSearchRequest(t, router, http.MethodPost, repoPrefixB+"/code-search/index", outsiderID, nil)
	require.Equal(t, http.StatusOK, indexB.Code, indexB.Body.String())
	searchB := codeSearchRequest(t, router, http.MethodGet, repoPrefixB+"/code-search?q=DeployManifest", outsiderID, nil)
	require.Equal(t, http.StatusOK, searchB.Code, searchB.Body.String())
	var payloadB codesearch.SearchResponse
	require.NoError(t, json.Unmarshal(searchB.Body.Bytes(), &payloadB))
	require.Len(t, payloadB.Results, 1)
	assert.Equal(t, repoB, payloadB.Results[0].RepositoryID)
	assert.Equal(t, "internal/secret.go", payloadB.Results[0].Path)
	assert.Contains(t, payloadB.Results[0].Snippet, "forbidden-repo-secret")
	projectAStillScoped := codeSearchRequest(t, router, http.MethodGet, projectPrefixA+"/code-search?q=DeployManifest", testerID, nil)
	require.Equal(t, http.StatusOK, projectAStillScoped.Code, projectAStillScoped.Body.String())
	assert.NotContains(t, projectAStillScoped.Body.String(), "forbidden-repo-secret")

	// A failed rebuild preserves the previous successful documents and records
	// last_error; search continues serving the last good snapshot.
	failBlobs.Store(true)
	failedIndex := codeSearchRequest(t, router, http.MethodPost, repoPrefixA+"/code-search/index", memberID, nil)
	require.Equal(t, http.StatusBadGateway, failedIndex.Code, failedIndex.Body.String())
	afterFailure := codeSearchRequest(t, router, http.MethodGet, repoPrefixA+"/code-search", testerID, nil)
	require.Equal(t, http.StatusOK, afterFailure.Code, afterFailure.Body.String())
	var failurePayload codesearch.SearchResponse
	require.NoError(t, json.Unmarshal(afterFailure.Body.Bytes(), &failurePayload))
	require.NotNil(t, failurePayload.Status)
	assert.Equal(t, "ready", failurePayload.Status.Status)
	assert.Equal(t, shaA1, failurePayload.Status.CommitSHA)
	assert.Equal(t, 3, failurePayload.Status.FileCount)
	assert.True(t, failurePayload.Status.Stale)
	assert.NotEmpty(t, failurePayload.Status.LastError)

	stillIndexed := codeSearchRequest(t, router, http.MethodGet, repoPrefixA+"/code-search?q=DeployManifest&branch=main", testerID, nil)
	require.Equal(t, http.StatusOK, stillIndexed.Code, stillIndexed.Body.String())
	var stillPayload codesearch.SearchResponse
	require.NoError(t, json.Unmarshal(stillIndexed.Body.Bytes(), &stillPayload))
	require.Len(t, stillPayload.Results, 2)

	failBlobs.Store(false)
	rebuilt := codeSearchRequest(t, router, http.MethodPost, repoPrefixA+"/code-search/index", memberID, nil)
	require.Equal(t, http.StatusOK, rebuilt.Code, rebuilt.Body.String())
	var rebuiltStatus codesearch.IndexStatus
	require.NoError(t, json.Unmarshal(rebuilt.Body.Bytes(), &rebuiltStatus))
	assert.Equal(t, "ready", rebuiltStatus.Status)
	assert.Empty(t, rebuiltStatus.LastError)
	assert.False(t, rebuiltStatus.Stale)

	// Manual index operations are audited with success and failure outcomes.
	var successAudits, failureAudits int
	require.NoError(t, pool.QueryRow(ctx, `
		SELECT count(*) FILTER (WHERE result='success'), count(*) FILTER (WHERE result='failure')
		FROM audit_events WHERE project_id=$1 AND action='code_search.index' AND target_id=$2`,
		projectA, repoA.String()).Scan(&successAudits, &failureAudits))
	assert.GreaterOrEqual(t, successAudits, 3)
	assert.Equal(t, 1, failureAudits)

	var activityCount int
	require.NoError(t, pool.QueryRow(ctx, `
		SELECT count(*) FROM activity_events
		WHERE project_id=$1 AND entity_type='repository' AND action='code_search_indexed'`,
		projectA).Scan(&activityCount))
	assert.GreaterOrEqual(t, activityCount, 3)

	// Cancelled/timed-out searches fail closed with the timeout sentinel.
	expired, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	_, err := service.Search(expired, codesearch.SearchRequest{ProjectID: projectA, Query: "DeployManifest"})
	require.Error(t, err)
	assert.True(t, errors.Is(err, codesearch.ErrTimeout), "expected timeout sentinel, got %v", err)
}

func TestCodeSearch_ReferenceIndexP95Under500ms(t *testing.T) {
	skipIfNoStack(t)

	pool := deliveryPool(t)
	ctx := context.Background()
	repoName := fmt.Sprintf("cod07-perf-%d", time.Now().UnixNano())
	projectID, repoID := deliveryProjectAndRepo(t, pool, repoName)

	const fileCount = 1000
	const linesPerFile = 20
	tree := make([]map[string]any, 0, fileCount)
	blobs := make(map[string]string, fileCount)
	for i := 0; i < fileCount; i++ {
		sha := fmt.Sprintf("blob-%04d", i)
		var content strings.Builder
		content.WriteString("package pkg\n")
		for line := 2; line < linesPerFile; line++ {
			if line == 18 {
				fmt.Fprintf(&content, "// needle-%04d marker line\n", i)
			} else {
				fmt.Fprintf(&content, "// filler line %02d for reference index\n", line)
			}
		}
		content.WriteString("// end of file\n")
		text := content.String()
		blobs[sha] = text
		tree = append(tree, map[string]any{
			"path": fmt.Sprintf("pkg/file-%04d.go", i), "mode": "100644",
			"type": "blob", "sha": sha, "size": len(text),
		})
	}
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "token test-token" {
			http.Error(w, "bad token", http.StatusUnauthorized)
			return
		}
		writeJSON := func(value any) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(value)
		}
		base := "/api/v1/repos/org/" + repoName
		switch {
		case r.URL.Path == base+"/branches/main":
			writeJSON(map[string]any{"name": "main", "commit": map[string]any{"id": "perf-sha"}})
		case r.URL.Path == base+"/git/trees/perf-sha":
			page, _ := strconv.Atoi(r.URL.Query().Get("page"))
			if page < 1 {
				page = 1
			}
			perPage, _ := strconv.Atoi(r.URL.Query().Get("per_page"))
			if perPage < 1 {
				perPage = 500
			}
			start := (page - 1) * perPage
			if start > len(tree) {
				start = len(tree)
			}
			end := start + perPage
			if end > len(tree) {
				end = len(tree)
			}
			writeJSON(map[string]any{"sha": "perf-sha", "page": page, "total_count": len(tree), "tree": tree[start:end]})
		case strings.HasPrefix(r.URL.Path, base+"/git/blobs/"):
			sha := strings.TrimPrefix(r.URL.Path, base+"/git/blobs/")
			content, ok := blobs[sha]
			if !ok {
				http.NotFound(w, r)
				return
			}
			writeJSON(map[string]any{
				"sha": sha, "size": len(content), "encoding": "base64",
				"content": base64.StdEncoding.EncodeToString([]byte(content)),
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(provider.Close)

	service := codesearch.New(pool, gitengine.NewWithConfig(provider.URL, "test-token", "org"))
	status, err := service.IndexRepository(ctx, projectID, repoID, "main", "manual", true)
	require.NoError(t, err)
	require.Equal(t, "ready", status.Status)
	require.Equal(t, fileCount, status.FileCount)
	assert.Equal(t, fileCount*linesPerFile, status.LineCount)
	assert.False(t, status.Truncated)
	assert.Equal(t, 0, status.SkippedCount)

	handler := workspace.NewHandler(pool, nil)
	handler.SetCodeSearch(service)
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.GET("/api/v1/projects/:id/code-search", handler.SearchProjectCode)

	queryURL := func(index int) string {
		q := fmt.Sprintf("needle-%04d", (index*47)%fileCount)
		values := url.Values{}
		values.Set("q", q)
		values.Set("branch", "main")
		values.Set("language", "go")
		if index%2 == 0 {
			values.Set("path", "pkg/")
		}
		values.Set("limit", "25")
		return fmt.Sprintf("/api/v1/projects/%s/code-search?%s", projectID, values.Encode())
	}

	// Warm up the provider/connection path, then measure 25 bounded queries.
	for i := 0; i < 3; i++ {
		warm := httptest.NewRecorder()
		router.ServeHTTP(warm, httptest.NewRequest(http.MethodGet, queryURL(i), nil))
		require.Equal(t, http.StatusOK, warm.Code, warm.Body.String())
	}
	durations := make([]time.Duration, 0, 25)
	for i := 0; i < 25; i++ {
		started := time.Now()
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, queryURL(i), nil))
		elapsed := time.Since(started)
		require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
		var payload codesearch.SearchResponse
		require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &payload))
		require.Len(t, payload.Results, 1)
		assert.Equal(t, (i*47)%fileCount, mustFileIndex(t, payload.Results[0].Path))
		assert.Equal(t, 18, payload.Results[0].Line)
		assert.Contains(t, payload.Results[0].Snippet, fmt.Sprintf("needle-%04d", (i*47)%fileCount))
		durations = append(durations, elapsed)
	}
	sort.Slice(durations, func(i, j int) bool { return durations[i] < durations[j] })
	p95Index := int(math.Ceil(0.95*float64(len(durations)))) - 1
	p95 := durations[p95Index]
	t.Logf("code search reference index: files=%d p50=%s p95=%s max=%s",
		fileCount, durations[len(durations)/2], p95, durations[len(durations)-1])
	assert.Less(t, p95, 500*time.Millisecond, "reference index search p95 must stay under 500 ms")
}

func mustFileIndex(t *testing.T, path string) int {
	t.Helper()
	var index int
	_, err := fmt.Sscanf(path, "pkg/file-%04d.go", &index)
	require.NoError(t, err, "unexpected path %q", path)
	return index
}
