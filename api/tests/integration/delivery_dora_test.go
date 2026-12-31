//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"spm-platform/api/internal/auth"
	"spm-platform/api/internal/models"
	"spm-platform/api/internal/workspace"
)

func doraRouter(t *testing.T, pool *pgxpool.Pool) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	handler := workspace.NewHandler(pool, nil)
	resolver := auth.PoolMembershipResolver{Pool: pool}
	router := gin.New()
	router.Use(func(c *gin.Context) {
		if raw := strings.TrimSpace(c.GetHeader("X-Test-User")); raw != "" {
			if id, parseErr := uuid.Parse(raw); parseErr == nil {
				c.Set(auth.ClaimsKey, &models.AuthClaims{UserID: id.String(), Role: "member"})
			}
		}
		c.Next()
	})
	router.GET("/api/v1/projects/:id/dora",
		auth.RequireProjectCapabilityWithResolver(resolver, auth.CapDeliveryRead), handler.GetDORAMetrics)
	return router
}

func insertDoraBuild(t *testing.T, pool *pgxpool.Pool, projectID, repoID uuid.UUID, sha string, startedAt time.Time) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	require.NoError(t, pool.QueryRow(context.Background(), `
		INSERT INTO builds (project_id, repository_id, commit_sha, branch, provider, external_id, number,
			status, started_at, completed_at)
		VALUES ($1,$2,$3,'main','gitea-actions',$3,'1','success',$4,$4) RETURNING id`,
		projectID, repoID, sha, startedAt).Scan(&id))
	return id
}

func insertDoraCommit(t *testing.T, pool *pgxpool.Pool, repoID uuid.UUID, sha string, committedAt time.Time) {
	t.Helper()
	_, err := pool.Exec(context.Background(), `
		INSERT INTO git_commits (repository_id, sha, committed_at) VALUES ($1,$2,$3)`,
		repoID, sha, committedAt)
	require.NoError(t, err)
}

func insertDoraDeployment(
	t *testing.T, pool *pgxpool.Pool, projectID, envID uuid.UUID, buildID *uuid.UUID,
	status string, completedAt *time.Time, rollbackOf *uuid.UUID,
) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	require.NoError(t, pool.QueryRow(context.Background(), `
		INSERT INTO deployments (project_id, environment_id, build_id, status, completed_at, rollback_of_id)
		VALUES ($1,$2,$3,$4,$5,$6) RETURNING id`,
		projectID, envID, buildID, status, completedAt, rollbackOf).Scan(&id))
	return id
}

func TestDeliveryDora_MetricsReconcileWithProductionDeployments(t *testing.T) {
	skipIfNoStack(t)
	pool := deliveryPool(t)
	now := time.Now().UTC()
	before := time.Now().UTC()
	repoName := fmt.Sprintf("del04-dora-%d", time.Now().UnixNano())
	projectID, repoID := deliveryProjectAndRepo(t, pool, repoName)
	productionID := insertDeliveryEnvironment(t, pool, projectID, "Production", "production")
	stagingID := insertDeliveryEnvironment(t, pool, projectID, "Staging", "staging")
	viewerID, _ := insertReviewUser(t, pool, "dora_viewer", "Vera Viewer")
	governanceAddMember(t, pool, projectID, viewerID, "viewer")

	at := func(d time.Duration) time.Time { return now.Add(-d) }
	ptrTime := func(value time.Time) *time.Time { return &value }
	ptrID := func(value uuid.UUID) *uuid.UUID { return &value }

	sha1 := strings.Repeat("1", 40)
	sha2 := strings.Repeat("2", 40)
	sha3 := strings.Repeat("3", 40)
	sha4 := strings.Repeat("4", 40)

	build1 := insertDoraBuild(t, pool, projectID, repoID, sha1, at(8*time.Hour))
	insertDoraCommit(t, pool, repoID, sha1, at(7*time.Hour))
	build2 := insertDoraBuild(t, pool, projectID, repoID, sha2, at(7*time.Hour))
	insertDoraCommit(t, pool, repoID, sha2, at(6*time.Hour))
	build3 := insertDoraBuild(t, pool, projectID, repoID, sha3, at(3*time.Hour))
	build4 := insertDoraBuild(t, pool, projectID, repoID, sha4, at(4*time.Hour))
	insertDoraCommit(t, pool, repoID, sha4, at(3*time.Hour))

	dep1 := insertDoraDeployment(t, pool, projectID, productionID, &build1, "healthy", ptrTime(at(5*time.Hour)), nil)
	dep2 := insertDoraDeployment(t, pool, projectID, productionID, &build2, "failed", ptrTime(at(4*time.Hour)), nil)
	dep3 := insertDoraDeployment(t, pool, projectID, productionID, &build3, "healthy", ptrTime(at(2*time.Hour)), nil)
	dep4 := insertDoraDeployment(t, pool, projectID, productionID, &build4, "rolled_back", ptrTime(at(1*time.Hour)), ptrID(dep3))
	// Healthy deployment without a build: counted as a successful deployment but
	// excluded from lead time.
	dep5 := insertDoraDeployment(t, pool, projectID, productionID, nil, "healthy", ptrTime(at(6*time.Hour)), nil)
	// Non-production and non-terminal states never enter the metric.
	insertDoraDeployment(t, pool, projectID, stagingID, &build1, "healthy", ptrTime(at(1*time.Hour)), nil)
	insertDoraDeployment(t, pool, projectID, productionID, &build1, "cancelled", ptrTime(at(30*time.Minute)), nil)
	insertDoraDeployment(t, pool, projectID, productionID, &build1, "queued", nil, nil)
	insertDoraDeployment(t, pool, projectID, productionID, &build1, "deploying", nil, nil)

	router := doraRouter(t, pool)
	resp := governanceRequest(t, router, http.MethodGet,
		"/api/v1/projects/"+projectID.String()+"/dora?days=30", viewerID, nil)
	require.Equal(t, http.StatusOK, resp.Code, resp.Body.String())

	var result workspace.DoraMetricsResponse
	require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &result))

	assert.Equal(t, 30, result.Window.Days)
	assert.Equal(t, "UTC", result.Window.Timezone)
	assert.Equal(t, time.UTC, result.Window.From.Location())
	assert.WithinDuration(t, before.Add(-30*24*time.Hour), result.Window.From, 5*time.Second)
	assert.WithinDuration(t, before, result.Window.To, 5*time.Second)

	assert.Equal(t, 3, result.DeploymentFrequency.SuccessfulDeployments)
	assert.InDelta(t, 3.0/30.0, result.DeploymentFrequency.PerDay, 1e-9)
	assert.InDelta(t, 3.0/30.0*7, result.DeploymentFrequency.PerWeek, 1e-9)

	assert.Equal(t, 2, result.LeadTime.Samples)
	assert.Equal(t, 1, result.LeadTime.Excluded)
	require.NotNil(t, result.LeadTime.MedianSeconds)
	assert.InDelta(t, 5400, *result.LeadTime.MedianSeconds, 1e-9)
	require.NotNil(t, result.LeadTime.MedianHours)
	assert.InDelta(t, 1.5, *result.LeadTime.MedianHours, 1e-9)

	assert.Equal(t, 5, result.ChangeFailureRate.TotalDeployments)
	assert.Equal(t, 2, result.ChangeFailureRate.FailedDeployments)
	require.NotNil(t, result.ChangeFailureRate.Rate)
	assert.InDelta(t, 2.0/5.0, *result.ChangeFailureRate.Rate, 1e-9)
	assert.Equal(t, 1, result.ChangeFailureRate.UnresolvedFailures)

	assert.Equal(t, 2, result.MTTR.Incidents)
	assert.Equal(t, 1, result.MTTR.ResolvedIncidents)
	assert.Equal(t, 1, result.MTTR.UnresolvedIncidents)
	require.NotNil(t, result.MTTR.MedianSeconds)
	assert.InDelta(t, 2*3600, *result.MTTR.MedianSeconds, 1e-9)

	require.Len(t, result.Deployments, 5)
	ids := make(map[uuid.UUID]workspace.DoraDeploymentEvidence, len(result.Deployments))
	for _, evidence := range result.Deployments {
		ids[evidence.ID] = evidence
		assert.Equal(t, "Production", evidence.EnvironmentName)
		assert.Equal(t, productionID, evidence.EnvironmentID)
	}
	require.Contains(t, ids, dep1)
	require.Contains(t, ids, dep2)
	require.Contains(t, ids, dep3)
	require.Contains(t, ids, dep4)
	require.Contains(t, ids, dep5)
	assert.False(t, ids[dep1].Failed)
	require.NotNil(t, ids[dep1].ChangeStart)
	assert.InDelta(t, 2*3600, *ids[dep1].LeadTimeSeconds, 1e-9)
	assert.True(t, ids[dep2].Failed)
	assert.Nil(t, ids[dep2].LeadTimeSeconds)
	assert.False(t, ids[dep3].Failed)
	require.NotNil(t, ids[dep3].ChangeStart)
	assert.InDelta(t, 3600, *ids[dep3].LeadTimeSeconds, 1e-9)
	assert.True(t, ids[dep4].Failed)
	assert.True(t, ids[dep4].Rollback)
	assert.False(t, ids[dep5].Failed)
	assert.Nil(t, ids[dep5].LeadTimeSeconds)

	// The window selector is validated before querying.
	badDays := governanceRequest(t, router, http.MethodGet,
		"/api/v1/projects/"+projectID.String()+"/dora?days=0", viewerID, nil)
	assert.Equal(t, http.StatusBadRequest, badDays.Code)

	// A user without project membership cannot read DORA metrics.
	outsiderID, _ := insertReviewUser(t, pool, "dora_outsider", "Omar Outsider")
	denied := governanceRequest(t, router, http.MethodGet,
		"/api/v1/projects/"+projectID.String()+"/dora", outsiderID, nil)
	assert.Equal(t, http.StatusForbidden, denied.Code)
}

func TestDeliveryDora_EmptyProjectReturnsZeroedMetrics(t *testing.T) {
	skipIfNoStack(t)
	pool := deliveryPool(t)
	repoName := fmt.Sprintf("del04-dora-empty-%d", time.Now().UnixNano())
	projectID, _ := deliveryProjectAndRepo(t, pool, repoName)
	viewerID, _ := insertReviewUser(t, pool, "dora_empty", "Emmy Empty")
	governanceAddMember(t, pool, projectID, viewerID, "viewer")

	router := doraRouter(t, pool)
	resp := governanceRequest(t, router, http.MethodGet,
		"/api/v1/projects/"+projectID.String()+"/dora?days=7", viewerID, nil)
	require.Equal(t, http.StatusOK, resp.Code, resp.Body.String())
	var result workspace.DoraMetricsResponse
	require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &result))
	assert.Equal(t, 7, result.Window.Days)
	assert.Empty(t, result.Deployments)
	assert.Zero(t, result.DeploymentFrequency.SuccessfulDeployments)
	assert.Nil(t, result.ChangeFailureRate.Rate)
	assert.Nil(t, result.MTTR.MedianSeconds)
}
