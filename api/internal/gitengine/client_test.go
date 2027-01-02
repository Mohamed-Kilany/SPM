package gitengine

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// capturedRequest holds what the fake Gitea server received.
type capturedRequest struct {
	method string
	path   string
	body   map[string]interface{}
}

// newFakeGitea builds an httptest.Server that returns the given status code
// for every request and records the most recent request.
func newFakeGitea(statusCode int, responseBody string) (*httptest.Server, *capturedRequest) {
	captured := &capturedRequest{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		captured.method = r.Method
		captured.path = r.URL.Path

		var body map[string]interface{}
		if err := json.NewDecoder(r.Body).Decode(&body); err == nil {
			captured.body = body
		}

		w.WriteHeader(statusCode)
		if responseBody != "" {
			w.Write([]byte(responseBody))
		}
	}))
	return srv, captured
}

// ---------- slugify ----------

func TestSlugify(t *testing.T) {
	tests := []struct {
		input    string
		expected string
	}{
		{"My Project", "my-project"},
		{"hello world", "hello-world"},
		{"SPM  Platform!", "spm--platform"},
		{"already-slug", "already-slug"},
		{"Special @#$ Chars", "special--chars"},
		{"UPPER", "upper"},
		{"123 numbers", "123-numbers"},
	}
	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			assert.Equal(t, tt.expected, slugify(tt.input))
		})
	}
}

// ---------- New / NewWithConfig ----------

func TestNew_DefaultOrg(t *testing.T) {
	t.Setenv("GITEA_ORG", "")
	t.Setenv("GITEA_BASE_URL", "http://localhost:3000")
	t.Setenv("GITEA_API_TOKEN", "tok")

	c := New()
	assert.Equal(t, "spm", c.org)
	assert.Equal(t, "http://localhost:3000", c.baseURL)
	assert.Equal(t, "tok", c.token)
}

func TestNew_CustomOrg(t *testing.T) {
	t.Setenv("GITEA_ORG", "myorg")
	t.Setenv("GITEA_BASE_URL", "http://gitea.local")
	t.Setenv("GITEA_API_TOKEN", "secret")

	c := New()
	assert.Equal(t, "myorg", c.org)
}

func TestNewWithConfig_TrimsTrailingSlash(t *testing.T) {
	c := NewWithConfig("http://localhost:3000/", "tok", "spm")
	assert.Equal(t, "http://localhost:3000", c.baseURL)
}

// ---------- ProvisionRepo ----------

func TestProvisionRepo_Success201(t *testing.T) {
	srv, captured := newFakeGitea(http.StatusCreated, `{}`)
	defer srv.Close()

	c := NewWithConfig(srv.URL, "tok", "testorg")
	err := c.ProvisionRepo(context.Background(), "proj-uuid-1", "My Project")
	require.NoError(t, err)

	assert.Equal(t, http.MethodPost, captured.method)
	assert.Equal(t, "/api/v1/orgs/testorg/repos", captured.path)
	assert.Equal(t, "my-project", captured.body["name"])
	assert.Equal(t, "Repository for project proj-uuid-1", captured.body["description"])
	assert.Equal(t, false, captured.body["private"])
	assert.Equal(t, true, captured.body["auto_init"])
}

func TestProvisionRepo_Idempotent409(t *testing.T) {
	srv, _ := newFakeGitea(http.StatusConflict, `{"message":"repo already exists"}`)
	defer srv.Close()

	c := NewWithConfig(srv.URL, "tok", "testorg")
	err := c.ProvisionRepo(context.Background(), "proj-uuid-2", "Existing Repo")
	require.NoError(t, err, "409 should be treated as idempotent success")
}

func TestProvisionRepo_ErrorOnOtherStatus(t *testing.T) {
	srv, _ := newFakeGitea(http.StatusUnauthorized, `{"message":"bad token"}`)
	defer srv.Close()

	c := NewWithConfig(srv.URL, "tok", "testorg")
	err := c.ProvisionRepo(context.Background(), "proj-uuid-3", "Some Repo")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unexpected status 401")
}

func TestProvisionRepo_SetsAuthHeader(t *testing.T) {
	var receivedAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedAuth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusCreated)
	}))
	defer srv.Close()

	c := NewWithConfig(srv.URL, "mytoken", "org")
	require.NoError(t, c.ProvisionRepo(context.Background(), "id", "name"))
	assert.Equal(t, "token mytoken", receivedAuth)
}

func TestProvisionRepo_ContextCancellation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// deliberately hang — context should fire first
		select {}
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // cancel immediately

	c := NewWithConfig(srv.URL, "tok", "org")
	err := c.ProvisionRepo(ctx, "id", "name")
	require.Error(t, err)
}

// ---------- CreateBranch ----------

func TestCreateBranch_Success201(t *testing.T) {
	srv, captured := newFakeGitea(http.StatusCreated, `{}`)
	defer srv.Close()

	c := NewWithConfig(srv.URL, "tok", "myorg")
	err := c.CreateBranch(context.Background(), "my-repo", "feature/abc-123", "main")
	require.NoError(t, err)

	assert.Equal(t, http.MethodPost, captured.method)
	assert.Equal(t, "/api/v1/repos/myorg/my-repo/branches", captured.path)
	assert.Equal(t, "feature/abc-123", captured.body["new_branch_name"])
	assert.Equal(t, "main", captured.body["old_branch_name"])
}

func TestCreateBranch_404ReturnsErrSourceBranchNotFound(t *testing.T) {
	srv, _ := newFakeGitea(http.StatusNotFound, `{"message":"source branch not found"}`)
	defer srv.Close()

	c := NewWithConfig(srv.URL, "tok", "org")
	err := c.CreateBranch(context.Background(), "repo", "feature/x", "nonexistent")
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrSourceBranchNotFound),
		"expected ErrSourceBranchNotFound, got: %v", err)
}

func TestCreateBranch_409ReturnsErrBranchExists(t *testing.T) {
	srv, _ := newFakeGitea(http.StatusConflict, `{"message":"branch already exists"}`)
	defer srv.Close()

	c := NewWithConfig(srv.URL, "tok", "org")
	err := c.CreateBranch(context.Background(), "repo", "feature/x", "main")
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrBranchExists),
		"expected ErrBranchExists for 409, got: %v", err)
}

func TestCreateBranch_422ReturnsErrBranchExists(t *testing.T) {
	srv, _ := newFakeGitea(http.StatusUnprocessableEntity, `{"message":"branch name already exists"}`)
	defer srv.Close()

	c := NewWithConfig(srv.URL, "tok", "org")
	err := c.CreateBranch(context.Background(), "repo", "feature/x", "main")
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrBranchExists),
		"expected ErrBranchExists for 422, got: %v", err)
}

func TestCreateBranch_ErrorOnOtherStatus(t *testing.T) {
	srv, _ := newFakeGitea(http.StatusInternalServerError, `{"message":"server error"}`)
	defer srv.Close()

	c := NewWithConfig(srv.URL, "tok", "org")
	err := c.CreateBranch(context.Background(), "repo", "feature/x", "main")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unexpected status 500")
}

func TestCreateBranch_SetsAuthHeader(t *testing.T) {
	var receivedAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedAuth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusCreated)
	}))
	defer srv.Close()

	c := NewWithConfig(srv.URL, "branchtoken", "org")
	require.NoError(t, c.CreateBranch(context.Background(), "repo", "feature/x", "main"))
	assert.Equal(t, "token branchtoken", receivedAuth)
}

func TestCreateBranch_ContextCancellation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {}
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	c := NewWithConfig(srv.URL, "tok", "org")
	err := c.CreateBranch(ctx, "repo", "feature/x", "main")
	require.Error(t, err)
}

// ---------- Pull requests and merges ----------

func TestCreatePullRequest_PostsTraceablePayload(t *testing.T) {
	srv, captured := newFakeGitea(http.StatusCreated, `{"number":42,"title":"Retry checkout","state":"open","html_url":"http://gitea/spm/repo/pulls/42"}`)
	defer srv.Close()

	c := NewWithConfig(srv.URL, "tok", "myorg")
	result, err := c.CreatePullRequest(context.Background(), "my-repo", "Retry checkout", "feature/spm-1", "main", "Fixes SPM-1")
	require.NoError(t, err)
	assert.Equal(t, 42, result.Number)
	assert.Equal(t, "http://gitea/spm/repo/pulls/42", result.HTMLURL)
	assert.Equal(t, http.MethodPost, captured.method)
	assert.Equal(t, "/api/v1/repos/myorg/my-repo/pulls", captured.path)
	assert.Equal(t, "feature/spm-1", captured.body["head"])
	assert.Equal(t, "main", captured.body["base"])
	assert.Equal(t, "Retry checkout", captured.body["title"])
}

func TestMergePullRequest_UsesMergeEndpoint(t *testing.T) {
	srv, captured := newFakeGitea(http.StatusOK, `{}`)
	defer srv.Close()

	c := NewWithConfig(srv.URL, "tok", "myorg")
	require.NoError(t, c.MergePullRequest(context.Background(), "my-repo", 42))
	assert.Equal(t, http.MethodPost, captured.method)
	assert.Equal(t, "/api/v1/repos/myorg/my-repo/pulls/42/merge", captured.path)
}

func TestMergePullRequest_ReportsFailure(t *testing.T) {
	srv, _ := newFakeGitea(http.StatusUnprocessableEntity, `{"message":"merge conflict"}`)
	defer srv.Close()

	c := NewWithConfig(srv.URL, "tok", "myorg")
	err := c.MergePullRequest(context.Background(), "my-repo", 42)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unexpected status 422")
}

func TestMergePullRequest_ReportsConflict(t *testing.T) {
	srv, _ := newFakeGitea(http.StatusConflict, `{"message":"merge conflict"}`)
	defer srv.Close()

	c := NewWithConfig(srv.URL, "tok", "myorg")
	err := c.MergePullRequest(context.Background(), "my-repo", 42)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unexpected status 409")
	assert.ErrorIs(t, err, ErrMergeConflict)
}

func TestMergePullRequestWithOptions_SendsPolicyPayload(t *testing.T) {
	srv, captured := newFakeGitea(http.StatusOK, `{}`)
	defer srv.Close()

	c := NewWithConfig(srv.URL, "tok", "myorg")
	deleteBranch := true
	err := c.MergePullRequestWithOptions(context.Background(), "my-repo", 42, MergeRequestOptions{
		Method: "SQUASH", Title: "Squash PR", Message: "Squash message",
		HeadSHA: "head123", DeleteBranch: &deleteBranch,
	})
	require.NoError(t, err)
	assert.Equal(t, http.MethodPost, captured.method)
	assert.Equal(t, "/api/v1/repos/myorg/my-repo/pulls/42/merge", captured.path)
	assert.Equal(t, "squash", captured.body["do"])
	assert.Equal(t, "Squash PR", captured.body["merge_title_field"])
	assert.Equal(t, "Squash message", captured.body["merge_message_field"])
	assert.Equal(t, "head123", captured.body["head_commit_id"])
	assert.Equal(t, true, captured.body["delete_branch_after_merge"])
	for key := range captured.body {
		assert.Equal(t, strings.ToLower(key), key, "provider fields must use lowercase JSON keys")
	}
}

func TestMergePullRequestWithOptions_ClassifiesProviderErrors(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		want   error
	}{
		{"conflict 409", http.StatusConflict, `{"message":"merge conflict"}`, ErrMergeConflict},
		{"unrelated histories 422", http.StatusUnprocessableEntity, `{"message":"Unrelated histories"}`, ErrMergeConflict},
		{"already merged 405", http.StatusMethodNotAllowed, `{"message":"This pull request is already merged"}`, ErrMergeAlreadyMerged},
		{"conflict 405", http.StatusMethodNotAllowed, `{"message":"Merge conflict between branches"}`, ErrMergeConflict},
		{"not ready 405", http.StatusMethodNotAllowed, `{"message":"Not ready to merge"}`, ErrMergeNotAllowed},
		{"head mismatch 409", http.StatusConflict, `{"message":"head commit mismatch"}`, ErrMergeNotAllowed},
		{"unprocessable 422", http.StatusUnprocessableEntity, `{"message":"WIP pull request"}`, ErrMergeNotAllowed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, _ := newFakeGitea(tc.status, tc.body)
			defer srv.Close()
			c := NewWithConfig(srv.URL, "tok", "myorg")
			err := c.MergePullRequestWithOptions(context.Background(), "my-repo", 42, MergeRequestOptions{Method: "rebase"})
			require.Error(t, err)
			assert.ErrorIs(t, err, tc.want)
			assert.Contains(t, err.Error(), "unexpected status")
		})
	}

	srv, _ := newFakeGitea(http.StatusInternalServerError, `{"message":"server error"}`)
	defer srv.Close()
	err := NewWithConfig(srv.URL, "tok", "myorg").MergePullRequestWithOptions(context.Background(), "my-repo", 42, MergeRequestOptions{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unexpected status 500")
	assert.NotErrorIs(t, err, ErrMergeConflict)
	assert.NotErrorIs(t, err, ErrMergeNotAllowed)
}

func TestCompareRefsReturnsTargetCommitCountAndEscapesRefs(t *testing.T) {
	var capturedPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedPath = r.URL.EscapedPath()
		require.Equal(t, "token tok", r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"total_commits":2,"commits":[{"sha":"a"},{"sha":"b"}]}`))
	}))
	defer srv.Close()

	c := NewWithConfig(srv.URL, "tok", "myorg")
	result, err := c.CompareRefs(context.Background(), "my-repo", "sourcehead", "feature/code")
	require.NoError(t, err)
	assert.Equal(t, 2, result.TotalCommits)
	assert.Equal(t, "/api/v1/repos/myorg/my-repo/compare/sourcehead...feature/code", capturedPath)

	_, err = c.CompareRefs(context.Background(), "my-repo", "", "feature/code")
	assert.Error(t, err)
}

func TestGetRepositoryBranch_ReturnsHeadSHA(t *testing.T) {
	srv, captured := newFakeGitea(http.StatusOK, `{"name":"feature/spm-1","commit":{"id":"abc123def456"}}`)
	defer srv.Close()

	c := NewWithConfig(srv.URL, "tok", "myorg")
	sha, err := c.GetRepositoryBranch(context.Background(), "my-repo", "feature/spm-1")
	require.NoError(t, err)
	assert.Equal(t, "abc123def456", sha)
	assert.Equal(t, http.MethodGet, captured.method)
	assert.Equal(t, "/api/v1/repos/myorg/my-repo/branches/feature/spm-1", captured.path)
}

// TestOutboundPathsStayOnConfiguredHost proves repository and branch names can
// never change the outbound Gitea host or inject an unescaped path separator.
// This is the SSRF/path boundary for every Git operation.
func TestOutboundPathsStayOnConfiguredHost(t *testing.T) {
	var hosts, paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hosts = append(hosts, r.Host)
		paths = append(paths, r.URL.EscapedPath())
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/branches"):
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/pulls"):
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"number":1}`))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/merge"):
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"commit":{"id":"abc"}}`))
		}
	}))
	defer srv.Close()

	client := NewWithConfig(srv.URL, "tok", "org")
	ctx := context.Background()
	require.NoError(t, client.CreateBranch(ctx, "https://evil.example/repo", "feature/x", "main"))
	_, err := client.CreatePullRequest(ctx, "//evil.example/repo", "title", "head", "base", "")
	require.NoError(t, err)
	require.NoError(t, client.MergePullRequest(ctx, "org/repo", 1))
	sha, err := client.GetRepositoryBranch(ctx, "org/repo", "feature/x?y=1")
	require.NoError(t, err)
	assert.Equal(t, "abc", sha)

	require.Len(t, hosts, 4)
	serverHost := strings.TrimPrefix(srv.URL, "http://")
	for i, host := range hosts {
		assert.Equal(t, serverHost, host, "request %d", i)
	}
	for i, path := range paths {
		assert.True(t, strings.HasPrefix(path, "/api/v1/repos/org/"), "request %d path %q", i, path)
		assert.NotContains(t, path, "//", "request %d path %q must not contain an unescaped separator", i, path)
	}

	// A repository name is one escaped segment, so a URL-shaped name cannot
	// add a host or extra path segments.
	assert.Contains(t, paths[0], "%2F%2Fevil.example%2Frepo")
	assert.Contains(t, paths[1], "%2F%2Fevil.example%2Frepo")
	assert.Contains(t, paths[2], "org%2Frepo")

	// A branch name is escaped per segment; the query marker never becomes a
	// query string.
	assert.Contains(t, paths[3], "/branches/feature/")
	assert.NotContains(t, paths[3], "?")
}

// ---------- interface compliance ----------

func TestClientImplementsInterfaces(t *testing.T) {
	c := NewWithConfig("http://localhost", "tok", "org")
	var _ Provisioner = c
	var _ BranchCreator = c
}
