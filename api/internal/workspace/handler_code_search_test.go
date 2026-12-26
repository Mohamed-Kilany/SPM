package workspace

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"spm-platform/api/internal/codesearch"
)

type fakeCodeSearchService struct {
	searchResp  codesearch.SearchResponse
	searchErr   error
	status      codesearch.IndexStatus
	statusErr   error
	indexStatus codesearch.IndexStatus
	indexErr    error
	searchCalls int
	lastRequest codesearch.SearchRequest
}

func (f *fakeCodeSearchService) Search(_ context.Context, req codesearch.SearchRequest) (codesearch.SearchResponse, error) {
	f.searchCalls++
	f.lastRequest = req
	return f.searchResp, f.searchErr
}

func (f *fakeCodeSearchService) Status(_ context.Context, _, _ uuid.UUID, _ string) (codesearch.IndexStatus, error) {
	return f.status, f.statusErr
}

func (f *fakeCodeSearchService) IndexRepository(_ context.Context, _, _ uuid.UUID, _, _ string, _ bool) (codesearch.IndexStatus, error) {
	return f.indexStatus, f.indexErr
}

func codeSearchUnitRouter(handler *Handler) *gin.Engine {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.GET("/api/v1/projects/:id/code-search", handler.SearchProjectCode)
	return router
}

func TestSearchProjectCodeValidatesAndMapsServiceOutcomes(t *testing.T) {
	projectID := uuid.New()
	repoID := uuid.New()

	fake := &fakeCodeSearchService{searchResp: codesearch.SearchResponse{
		Query: "DeployManifest", Page: 2, Limit: 10,
		Results: []codesearch.SearchResult{{
			RepositoryID: repoID, RepositoryName: "atlas", Branch: "main",
			Path: "deploy/configmap.yaml", Line: 6, Language: "yaml",
			Snippet: "message: DeployManifest", CommitSHA: "abc", MatchKind: "content",
		}},
	}}
	router := codeSearchUnitRouter(&Handler{codeSearch: fake})
	target := "/api/v1/projects/" + projectID.String() + "/code-search?q=DeployManifest&repository_id=" +
		repoID.String() + "&branch=main&path=deploy/&language=yaml&page=2&limit=10"
	req := httptest.NewRequest(http.MethodGet, target, nil)
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, req)
	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	assert.Equal(t, 1, fake.searchCalls)
	assert.Equal(t, projectID, fake.lastRequest.ProjectID)
	require.NotNil(t, fake.lastRequest.RepositoryID)
	assert.Equal(t, repoID, *fake.lastRequest.RepositoryID)
	assert.Equal(t, "DeployManifest", fake.lastRequest.Query)
	assert.Equal(t, "main", fake.lastRequest.Branch)
	assert.Equal(t, "deploy/", fake.lastRequest.PathPrefix)
	assert.Equal(t, "yaml", fake.lastRequest.Language)
	assert.Equal(t, 2, fake.lastRequest.Page)
	assert.Equal(t, 10, fake.lastRequest.Limit)
	var payload codesearch.SearchResponse
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &payload))
	require.Len(t, payload.Results, 1)
	assert.Equal(t, "deploy/configmap.yaml", payload.Results[0].Path)

	// Defaults are applied when pagination parameters are omitted or malformed.
	fake.searchResp = codesearch.SearchResponse{Query: "go"}
	req = httptest.NewRequest(http.MethodGet, "/api/v1/projects/"+projectID.String()+"/code-search?q=go&page=bad&limit=bad", nil)
	recorder = httptest.NewRecorder()
	router.ServeHTTP(recorder, req)
	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	assert.Equal(t, 1, fake.lastRequest.Page)
	assert.Equal(t, codesearch.DefaultLimit, fake.lastRequest.Limit)

	// Invalid repository_id is rejected before hitting the service.
	before := fake.searchCalls
	req = httptest.NewRequest(http.MethodGet, "/api/v1/projects/"+projectID.String()+"/code-search?q=go&repository_id=not-a-uuid", nil)
	recorder = httptest.NewRecorder()
	router.ServeHTTP(recorder, req)
	require.Equal(t, http.StatusBadRequest, recorder.Code, recorder.Body.String())
	assert.Contains(t, recorder.Body.String(), "INVALID_ID")
	assert.Equal(t, before, fake.searchCalls)

	for name, tc := range map[string]struct {
		err        error
		wantStatus int
		wantCode   string
	}{
		"validation": {err: &codesearch.ValidationError{Message: "Search query must be at least 2 characters"}, wantStatus: http.StatusBadRequest, wantCode: "VALIDATION_ERROR"},
		"timeout":    {err: codesearch.ErrTimeout, wantStatus: http.StatusGatewayTimeout, wantCode: "CODE_SEARCH_TIMEOUT"},
		"not found":  {err: codesearch.ErrNotFound, wantStatus: http.StatusNotFound, wantCode: "NOT_FOUND"},
		"other":      {err: context.DeadlineExceeded, wantStatus: http.StatusGatewayTimeout, wantCode: "CODE_SEARCH_TIMEOUT"},
	} {
		t.Run(name, func(t *testing.T) {
			fake.searchErr = tc.err
			req = httptest.NewRequest(http.MethodGet, "/api/v1/projects/"+projectID.String()+"/code-search?q=go", nil)
			recorder = httptest.NewRecorder()
			router.ServeHTTP(recorder, req)
			require.Equal(t, tc.wantStatus, recorder.Code, recorder.Body.String())
			assert.Contains(t, recorder.Body.String(), tc.wantCode)
		})
	}

	// Missing service configuration fails closed with a clear unavailable code.
	router = codeSearchUnitRouter(&Handler{})
	req = httptest.NewRequest(http.MethodGet, "/api/v1/projects/"+projectID.String()+"/code-search?q=go", nil)
	recorder = httptest.NewRecorder()
	router.ServeHTTP(recorder, req)
	require.Equal(t, http.StatusServiceUnavailable, recorder.Code, recorder.Body.String())
	assert.Contains(t, recorder.Body.String(), "CODE_SEARCH_UNAVAILABLE")
}
