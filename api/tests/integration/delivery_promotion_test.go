//go:build integration

package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"spm-platform/api/internal/audit"
	"spm-platform/api/internal/auth"
	"spm-platform/api/internal/cdengine"
	"spm-platform/api/internal/models"
	"spm-platform/api/internal/webhook"
	"spm-platform/api/internal/workspace"
)

func governanceRequest(t *testing.T, router http.Handler, method, path string, user uuid.UUID, body any) *httptest.ResponseRecorder {
	t.Helper()
	var reader *bytes.Reader
	if body == nil {
		reader = bytes.NewReader(nil)
	} else {
		raw, err := json.Marshal(body)
		require.NoError(t, err)
		reader = bytes.NewReader(raw)
	}
	request := httptest.NewRequest(method, path, reader)
	request.Header.Set("Content-Type", "application/json")
	if user != uuid.Nil {
		request.Header.Set("X-Test-User", user.String())
	}
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, request)
	return recorder
}

func governanceRouter(t *testing.T, pool *pgxpool.Pool) (*gin.Engine, *workspace.Handler) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	handler := workspace.NewHandler(pool, nil)
	auditLogger := audit.NewLogger(pool)
	require.NoError(t, auditLogger.EnsurePartitions(context.Background(), 3))
	handler.SetAuditLogger(auditLogger)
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
	router.GET("/api/v1/projects/:id/workspace",
		auth.RequireProjectCapabilityWithResolver(resolver, auth.CapProjectRead), handler.GetWorkspace)
	router.PUT("/api/v1/projects/:id/environments/:envId/approval-policy",
		auth.RequireProjectCapabilityWithResolver(resolver, auth.CapDeliveryDeploy), handler.UpdateEnvironmentApprovalPolicy)
	router.POST("/api/v1/projects/:id/freeze-windows",
		auth.RequireProjectCapabilityWithResolver(resolver, auth.CapDeliveryDeploy), handler.CreateFreezeWindow)
	router.DELETE("/api/v1/projects/:id/freeze-windows/:windowId",
		auth.RequireProjectCapabilityWithResolver(resolver, auth.CapDeliveryDeploy), handler.DeleteFreezeWindow)
	router.POST("/api/v1/projects/:id/promotions",
		auth.RequireProjectCapabilityWithResolver(resolver, auth.CapDeliveryDeploy), handler.CreatePromotion)
	router.POST("/api/v1/projects/:id/promotions/:promotionId/approvals",
		auth.RequireProjectCapabilityWithResolver(resolver, auth.CapDeliveryDeploy), handler.ApprovePromotion)
	router.POST("/api/v1/projects/:id/promotions/:promotionId/freeze-exception",
		auth.RequireProjectCapabilityWithResolver(resolver, auth.CapDeliveryDeploy), handler.CreatePromotionFreezeException)
	router.POST("/api/v1/projects/:id/promotions/:promotionId/execute",
		auth.RequireProjectCapabilityWithResolver(resolver, auth.CapDeliveryDeploy), handler.ExecutePromotion)
	router.POST("/api/v1/projects/:id/deployments/:deploymentId/rollback",
		auth.RequireProjectCapabilityWithResolver(resolver, auth.CapDeliveryRollback), handler.RollbackDeployment)
	return router, handler
}

func governanceAddMember(t *testing.T, pool *pgxpool.Pool, projectID, userID uuid.UUID, role string) {
	t.Helper()
	_, err := pool.Exec(context.Background(), `
		INSERT INTO project_members (project_id, user_id, role) VALUES ($1,$2,$3)
		ON CONFLICT (project_id, user_id) DO UPDATE SET role=EXCLUDED.role`, projectID, userID, role)
	require.NoError(t, err)
}

func governanceAuditCount(t *testing.T, pool *pgxpool.Pool, projectID uuid.UUID, action, result string) int {
	t.Helper()
	return countDeliveryRows(t, pool,
		`SELECT COUNT(*) FROM audit_events WHERE project_id=$1 AND action=$2 AND result=$3`,
		projectID, action, result)
}

func TestDeliveryGovernance_PromotionApprovalsFreezeAndCompletion(t *testing.T) {
	skipIfNoStack(t)
	pool := deliveryPool(t)
	ctx := context.Background()
	repoName := fmt.Sprintf("del03-promo-%d", time.Now().UnixNano())
	projectID, repoID := deliveryProjectAndRepo(t, pool, repoName)
	stagingID := insertDeliveryEnvironment(t, pool, projectID, "Staging", "staging")

	requesterID, _ := insertReviewUser(t, pool, "requester", "Rita Requester")
	approverID, _ := insertReviewUser(t, pool, "approver", "Mina Maintainer")
	ownerID, _ := insertReviewUser(t, pool, "owner", "Owen Owner")
	developerID, _ := insertReviewUser(t, pool, "developer", "Dev Developer")
	governanceAddMember(t, pool, projectID, requesterID, "maintainer")
	governanceAddMember(t, pool, projectID, approverID, "maintainer")
	governanceAddMember(t, pool, projectID, ownerID, "owner")
	governanceAddMember(t, pool, projectID, developerID, "developer")

	router, _ := governanceRouter(t, pool)
	base := "/api/v1/projects/" + projectID.String()

	// Approval policy: two distinct approvals from maintainer/owner, no self-approval.
	policyResp := governanceRequest(t, router, http.MethodPut,
		base+"/environments/"+stagingID.String()+"/approval-policy", ownerID, map[string]any{
			"requires_approval": true, "required_approvals": 2,
			"approver_roles": []string{"maintainer", "owner"}, "allow_self_approval": false,
		})
	require.Equal(t, http.StatusOK, policyResp.Code, policyResp.Body.String())

	sha := strings.Repeat("a", 40)
	buildID := insertDeliveryBuild(t, pool, projectID, repoID, sha)
	now := time.Now().UTC()
	freezeResp := governanceRequest(t, router, http.MethodPost, base+"/freeze-windows", ownerID, map[string]any{
		"name": "Holiday freeze", "reason": "change freeze",
		"environment_id": stagingID.String(),
		"starts_at":      now.Add(-time.Hour).Format(time.RFC3339),
		"ends_at":        now.Add(2 * time.Hour).Format(time.RFC3339),
	})
	require.Equal(t, http.StatusCreated, freezeResp.Code, freezeResp.Body.String())
	var window workspace.FreezeWindow
	require.NoError(t, json.Unmarshal(freezeResp.Body.Bytes(), &window))
	require.NotNil(t, window.EnvironmentID)

	promotionResp := governanceRequest(t, router, http.MethodPost, base+"/promotions", requesterID, map[string]any{
		"target_environment_id": stagingID.String(), "build_id": buildID.String(), "reason": "release train",
	})
	require.Equal(t, http.StatusCreated, promotionResp.Code, promotionResp.Body.String())
	var promotion workspace.Promotion
	require.NoError(t, json.Unmarshal(promotionResp.Body.Bytes(), &promotion))
	assert.Equal(t, "blocked", promotion.Status)
	assert.True(t, promotion.FreezeBlocked)
	assert.Len(t, promotion.FreezeWindowIDs, 1)
	assert.True(t, promotion.VersionDiff.Changed)
	assert.Equal(t, sha[:12], promotion.CandidateVersion)
	assert.NotEmpty(t, promotion.PolicyChecks)
	assert.False(t, policyCheck(t, promotion.PolicyChecks, "freeze_window"))
	assert.False(t, policyCheck(t, promotion.PolicyChecks, "approval_quorum"))
	assert.Equal(t, "Rita Requester", promotion.RequestedByName)

	approvalsPath := base + "/promotions/" + promotion.ID.String() + "/approvals"
	blockedApprove := governanceRequest(t, router, http.MethodPost, approvalsPath, approverID, map[string]any{"decision": "approved"})
	require.Equal(t, http.StatusConflict, blockedApprove.Code, blockedApprove.Body.String())
	assert.Contains(t, blockedApprove.Body.String(), "FREEZE_WINDOW_ACTIVE")
	assert.Equal(t, 1, governanceAuditCount(t, pool, projectID, "delivery.promotion.approval", "denied"))

	exceptionResp := governanceRequest(t, router, http.MethodPost,
		base+"/promotions/"+promotion.ID.String()+"/freeze-exception", requesterID,
		map[string]any{"reason": "critical checkout regression fix"})
	require.Equal(t, http.StatusOK, exceptionResp.Code, exceptionResp.Body.String())
	require.NoError(t, json.Unmarshal(exceptionResp.Body.Bytes(), &promotion))
	assert.Equal(t, "pending_approval", promotion.Status)
	assert.False(t, promotion.FreezeBlocked)
	assert.NotNil(t, promotion.FreezeException)
	assert.True(t, policyCheck(t, promotion.PolicyChecks, "freeze_window"))
	assert.Equal(t, 1, governanceAuditCount(t, pool, projectID, "delivery.promotion.freeze_exception", "success"))

	selfApprove := governanceRequest(t, router, http.MethodPost, approvalsPath, requesterID, map[string]any{"decision": "approved"})
	require.Equal(t, http.StatusForbidden, selfApprove.Code, selfApprove.Body.String())
	assert.Contains(t, selfApprove.Body.String(), "SELF_APPROVAL_FORBIDDEN")
	assert.Equal(t, 2, governanceAuditCount(t, pool, projectID, "delivery.promotion.approval", "denied"))

	wrongRole := governanceRequest(t, router, http.MethodPost, approvalsPath, developerID, map[string]any{"decision": "approved"})
	require.Equal(t, http.StatusForbidden, wrongRole.Code, wrongRole.Body.String())
	assert.Contains(t, wrongRole.Body.String(), "APPROVER_ROLE_NOT_ALLOWED")

	first := governanceRequest(t, router, http.MethodPost, approvalsPath, approverID, map[string]any{
		"decision": "approved", "comment": "looks good",
	})
	require.Equal(t, http.StatusCreated, first.Code, first.Body.String())
	require.NoError(t, json.Unmarshal(first.Body.Bytes(), &promotion))
	assert.Equal(t, "pending_approval", promotion.Status)
	assert.Len(t, promotion.Approvals, 1)
	assert.Equal(t, "Mina Maintainer", promotion.Approvals[0].ApproverName)
	assert.Equal(t, "maintainer", promotion.Approvals[0].ApproverRole)

	duplicate := governanceRequest(t, router, http.MethodPost, approvalsPath, approverID, map[string]any{"decision": "approved"})
	require.Equal(t, http.StatusConflict, duplicate.Code, duplicate.Body.String())
	assert.Contains(t, duplicate.Body.String(), "DUPLICATE_APPROVAL")

	execEarly := governanceRequest(t, router, http.MethodPost,
		base+"/promotions/"+promotion.ID.String()+"/execute", ownerID, map[string]any{})
	require.Equal(t, http.StatusConflict, execEarly.Code, execEarly.Body.String())
	assert.Contains(t, execEarly.Body.String(), "APPROVALS_REQUIRED")

	second := governanceRequest(t, router, http.MethodPost, approvalsPath, ownerID, map[string]any{"decision": "approved"})
	require.Equal(t, http.StatusCreated, second.Code, second.Body.String())
	require.NoError(t, json.Unmarshal(second.Body.Bytes(), &promotion))
	assert.Equal(t, "approved", promotion.Status)
	assert.Len(t, promotion.Approvals, 2)
	assert.True(t, policyCheck(t, promotion.PolicyChecks, "approval_quorum"))

	executeResp := governanceRequest(t, router, http.MethodPost,
		base+"/promotions/"+promotion.ID.String()+"/execute", ownerID, map[string]any{})
	require.Equal(t, http.StatusAccepted, executeResp.Code, executeResp.Body.String())
	var execution struct {
		Promotion        workspace.Promotion `json:"promotion"`
		EnvironmentState map[string]any      `json:"environment_state"`
	}
	require.NoError(t, json.Unmarshal(executeResp.Body.Bytes(), &execution))
	assert.Equal(t, "executing", execution.Promotion.Status)
	assert.NotNil(t, execution.Promotion.ExecutedAt)
	assert.Equal(t, stagingID.String(), execution.EnvironmentState["environment_id"])
	assert.Nil(t, execution.EnvironmentState["current_deployment"])
	assert.Equal(t, 0, countDeliveryRows(t, pool, `SELECT COUNT(*) FROM deployments WHERE project_id=$1`, projectID),
		"executing a promotion must not create a synthetic deployment")

	// Argo CD observes the candidate revision healthy in staging; the
	// reconciler settles the promotion and records audit + activity.
	fake := &fakeArgoAPI{}
	argoServer := httptest.NewServer(fake)
	t.Cleanup(argoServer.Close)
	t.Setenv("ARGOCD_BASE_URL", argoServer.URL)
	t.Setenv("ARGOCD_ENABLED", "true")
	syncer := webhook.NewDeliverySyncer(pool, nil, nil, cdengine.NewArgoClient())
	syncer.SetAuditLogger(audit.NewLogger(pool))
	fake.set(argoAppFixture(repoName, repoName, "staging", "Synced", "Healthy", sha, sha,
		"all resources healthy", []string{"spm/api:" + sha[:7]}, nil), http.StatusOK)
	syncer.ReconcileNow(ctx)

	var observedDeploymentID *uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `
		SELECT status, observed_deployment_id, outcome FROM delivery_promotions WHERE id=$1`, promotion.ID).
		Scan(&promotion.Status, &observedDeploymentID, &promotion.Outcome))
	assert.Equal(t, "completed", promotion.Status)
	require.NotNil(t, observedDeploymentID)
	assert.Contains(t, promotion.Outcome, "Promotion completed")
	assert.Equal(t, 1, countDeliveryRows(t, pool, `SELECT COUNT(*) FROM deployments WHERE project_id=$1`, projectID))
	assert.Equal(t, 1, governanceAuditCount(t, pool, projectID, "delivery.promotion.completed", "success"))
	assert.Equal(t, 1, countDeliveryRows(t, pool, `
		SELECT COUNT(*) FROM activity_events WHERE project_id=$1 AND entity_type='promotion' AND action='completed'`, projectID))

	workspaceResp := governanceRequest(t, router, http.MethodGet, base+"/workspace", ownerID, nil)
	require.Equal(t, http.StatusOK, workspaceResp.Code, workspaceResp.Body.String())
	var snapshot workspace.Workspace
	require.NoError(t, json.Unmarshal(workspaceResp.Body.Bytes(), &snapshot))
	require.Len(t, snapshot.Promotions, 1)
	assert.Equal(t, "completed", snapshot.Promotions[0].Status)
	require.Len(t, snapshot.FreezeWindows, 1)
	assert.Equal(t, "Holiday freeze", snapshot.FreezeWindows[0].Name)
	assert.NotNil(t, snapshot.Promotions[0].FreezeException)

	// Removing the freeze window is audited.
	deleteResp := governanceRequest(t, router, http.MethodDelete,
		base+"/freeze-windows/"+window.ID.String(), ownerID, nil)
	require.Equal(t, http.StatusOK, deleteResp.Code, deleteResp.Body.String())
	assert.Equal(t, 1, governanceAuditCount(t, pool, projectID, "delivery.freeze_window.deleted", "success"))
}

func policyCheck(t *testing.T, checks []workspace.PromotionPolicyCheck, key string) bool {
	t.Helper()
	for _, check := range checks {
		if check.Key == key {
			return check.Passed
		}
	}
	t.Fatalf("policy check %q not found in %+v", key, checks)
	return false
}

func TestDeliveryGovernance_RollbackRequiresCapabilityImpactAndOutcome(t *testing.T) {
	skipIfNoStack(t)
	pool := deliveryPool(t)
	ctx := context.Background()
	repoName := fmt.Sprintf("del03-rollback-%d", time.Now().UnixNano())
	projectID, repoID := deliveryProjectAndRepo(t, pool, repoName)
	envID := insertDeliveryEnvironment(t, pool, projectID, "Staging", "staging")

	maintainerID, _ := insertReviewUser(t, pool, "maintainer", "Mina Maintainer")
	developerID, _ := insertReviewUser(t, pool, "developer", "Dev Developer")
	governanceAddMember(t, pool, projectID, maintainerID, "maintainer")
	governanceAddMember(t, pool, projectID, developerID, "developer")

	shaA := strings.Repeat("1", 40)
	shaB := strings.Repeat("2", 40)
	shaC := strings.Repeat("3", 40)
	insertDeliveryBuild(t, pool, projectID, repoID, shaA)
	insertDeliveryBuild(t, pool, projectID, repoID, shaB)
	insertDeliveryBuild(t, pool, projectID, repoID, shaC)

	fake := &fakeArgoAPI{}
	argoServer := httptest.NewServer(fake)
	t.Cleanup(argoServer.Close)
	t.Setenv("ARGOCD_BASE_URL", argoServer.URL)
	t.Setenv("ARGOCD_ENABLED", "true")
	syncer := webhook.NewDeliverySyncer(pool, nil, nil, cdengine.NewArgoClient())
	syncer.SetAuditLogger(audit.NewLogger(pool))

	fake.set(argoAppFixture(repoName, repoName, "staging", "Synced", "Healthy", shaA, shaA,
		"healthy", []string{"spm/api:a"}, nil), http.StatusOK)
	syncer.ReconcileNow(ctx)
	fake.set(argoAppFixture(repoName, repoName, "staging", "OutOfSync", "Degraded", shaB, shaB,
		"new revision failed health checks", []string{"spm/api:b"},
		[]map[string]any{driftResource("Deployment", "api", "CrashLoopBackOff")}), http.StatusOK)
	syncer.ReconcileNow(ctx)

	var deployA, deployB uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT id FROM deployments WHERE project_id=$1 AND argo_revision=$2`,
		projectID, shaA).Scan(&deployA))
	require.NoError(t, pool.QueryRow(ctx, `SELECT id FROM deployments WHERE project_id=$1 AND argo_revision=$2`,
		projectID, shaB).Scan(&deployB))
	var previousForB *uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT previous_deployment_id FROM deployments WHERE id=$1`, deployB).Scan(&previousForB))
	require.NotNil(t, previousForB)
	assert.Equal(t, deployA, *previousForB)

	router, _ := governanceRouter(t, pool)
	base := "/api/v1/projects/" + projectID.String()
	rollbackPath := base + "/deployments/" + deployB.String() + "/rollback"

	// Developers do not hold delivery.rollback; the route capability denies them.
	denied := governanceRequest(t, router, http.MethodPost, rollbackPath, developerID, map[string]any{"reason": "needs rollback"})
	require.Equal(t, http.StatusForbidden, denied.Code, denied.Body.String())

	requestResp := governanceRequest(t, router, http.MethodPost, rollbackPath, maintainerID,
		map[string]any{"reason": "bad deployment health"})
	require.Equal(t, http.StatusAccepted, requestResp.Code, requestResp.Body.String())
	var result struct {
		Rollback         workspace.DeploymentRollback `json:"rollback"`
		Impact           workspace.RollbackImpact     `json:"impact"`
		EnvironmentState map[string]any               `json:"environment_state"`
	}
	require.NoError(t, json.Unmarshal(requestResp.Body.Bytes(), &result))
	assert.Equal(t, "executing", result.Rollback.Status)
	assert.Equal(t, deployB, result.Rollback.DeploymentID)
	assert.Equal(t, deployA, result.Rollback.TargetDeploymentID)
	assert.Equal(t, deployA, result.Impact.TargetDeploymentID)
	assert.Equal(t, shaB[:12]+" -> "+shaA[:12], result.Impact.VersionChange)
	assert.Contains(t, result.Impact.Summary, "Argo CD")
	assert.Equal(t, envID.String(), result.Impact.EnvironmentID.String())
	assert.NotNil(t, result.EnvironmentState["current_deployment"])
	assert.Equal(t, 2, countDeliveryRows(t, pool, `SELECT COUNT(*) FROM deployments WHERE project_id=$1`, projectID),
		"rollback request must not create a synthetic deployment")

	// The provider observes the rollback target but degraded: the operation is
	// reported failed and the environment projection keeps the observed state.
	fake.set(argoAppFixture(repoName, repoName, "staging", "Synced", "Degraded", shaA, shaA,
		"rollback target degraded", []string{"spm/api:a"}, nil), http.StatusOK)
	syncer.ReconcileNow(ctx)

	var rollbackStatus, rollbackOutcome string
	var observedID *uuid.UUID
	var completedAt *time.Time
	require.NoError(t, pool.QueryRow(ctx, `
		SELECT status, outcome, observed_deployment_id, completed_at
		FROM deployment_rollbacks WHERE id=$1`, result.Rollback.ID).
		Scan(&rollbackStatus, &rollbackOutcome, &observedID, &completedAt))
	assert.Equal(t, "failed", rollbackStatus)
	assert.Contains(t, rollbackOutcome, "Rollback failed")
	assert.Contains(t, rollbackOutcome, "environment projection records the observed provider state")
	require.NotNil(t, observedID)
	assert.Equal(t, deployA, *observedID)
	require.NotNil(t, completedAt)
	assert.Equal(t, "degraded", rolloutDeploymentStatus(t, pool, deployA))
	assert.Equal(t, 1, governanceAuditCount(t, pool, projectID, "deployment.rollback.failed", "failure"))
	assert.Equal(t, 2, countDeliveryRows(t, pool, `SELECT COUNT(*) FROM deployments WHERE project_id=$1`, projectID))

	// A healthy rollback target completes the next operation and the observed
	// environment projection is the healthy previous revision.
	fake.set(argoAppFixture(repoName, repoName, "staging", "Synced", "Healthy", shaC, shaC,
		"new healthy revision", []string{"spm/api:c"}, nil), http.StatusOK)
	syncer.ReconcileNow(ctx)
	var deployC uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `SELECT id FROM deployments WHERE project_id=$1 AND argo_revision=$2`,
		projectID, shaC).Scan(&deployC))
	nextResp := governanceRequest(t, router, http.MethodPost,
		base+"/deployments/"+deployC.String()+"/rollback", maintainerID,
		map[string]any{"reason": "return to last good revision"})
	require.Equal(t, http.StatusAccepted, nextResp.Code, nextResp.Body.String())
	var nextResult struct {
		Rollback workspace.DeploymentRollback `json:"rollback"`
	}
	require.NoError(t, json.Unmarshal(nextResp.Body.Bytes(), &nextResult))
	assert.Equal(t, "executing", nextResult.Rollback.Status)

	fake.set(argoAppFixture(repoName, repoName, "staging", "Synced", "Healthy", shaA, shaA,
		"healthy again", []string{"spm/api:a"}, nil), http.StatusOK)
	syncer.ReconcileNow(ctx)
	require.NoError(t, pool.QueryRow(ctx, `
		SELECT status, outcome, observed_deployment_id FROM deployment_rollbacks WHERE id=$1`, nextResult.Rollback.ID).
		Scan(&rollbackStatus, &rollbackOutcome, &observedID))
	assert.Equal(t, "completed", rollbackStatus)
	assert.Contains(t, rollbackOutcome, "Rollback completed")
	require.NotNil(t, observedID)
	assert.Contains(t, []uuid.UUID{deployA, deployB}, *observedID)
	assert.Equal(t, "healthy", rolloutDeploymentStatus(t, pool, *observedID))
	assert.Equal(t, 1, governanceAuditCount(t, pool, projectID, "deployment.rollback.completed", "success"))

	workspaceResp := governanceRequest(t, router, http.MethodGet, base+"/workspace", maintainerID, nil)
	require.Equal(t, http.StatusOK, workspaceResp.Code, workspaceResp.Body.String())
	var snapshot workspace.Workspace
	require.NoError(t, json.Unmarshal(workspaceResp.Body.Bytes(), &snapshot))
	require.Len(t, snapshot.DeploymentRollbacks, 2)
}

func rolloutDeploymentStatus(t *testing.T, pool *pgxpool.Pool, deploymentID uuid.UUID) string {
	t.Helper()
	var status string
	require.NoError(t, pool.QueryRow(context.Background(), `SELECT status FROM deployments WHERE id=$1`, deploymentID).Scan(&status))
	return status
}
