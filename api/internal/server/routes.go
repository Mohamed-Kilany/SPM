// Package server owns the HTTP route surface. Registration lives here so tests
// and the OpenAPI generator can enumerate the real router instead of relying on
// a second, drifting path list.
package server

import (
	"context"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nats-io/nats.go"

	"spm-platform/api/internal/audit"
	"spm-platform/api/internal/auth"
	"spm-platform/api/internal/events"
	"spm-platform/api/internal/observability"
	"spm-platform/api/internal/project"
	"spm-platform/api/internal/search"
	"spm-platform/api/internal/sse"
	"spm-platform/api/internal/ticket"
	"spm-platform/api/internal/webhook"
	"spm-platform/api/internal/workspace"
)

// BuildInfo is the release metadata embedded at link time.
type BuildInfo struct {
	Version string
	Commit  string
	BuiltAt string
}

func (b BuildInfo) fields() gin.H {
	version, commit, builtAt := b.Version, b.Commit, b.BuiltAt
	if version == "" {
		version = "dev"
	}
	if commit == "" {
		commit = "none"
	}
	if builtAt == "" {
		builtAt = "unknown"
	}
	return gin.H{"version": version, "commit": commit, "built_at": builtAt}
}

// Handlers carries the handler set needed to register the HTTP surface.
type Handlers struct {
	Events           *events.Client
	Auth             *auth.Handler
	Project          *project.Handler
	Ticket           *ticket.Handler
	Workspace        *workspace.Handler
	Search           *search.Handler
	GiteaWebhook     *webhook.GiteaHandler
	ArgoWebhook      *webhook.ArgoCDHandler
	GenericWebhook   *webhook.GenericHandler
	WebhookAdmin     *webhook.WebhookAdmin
	OutboxAdmin      *events.OutboxAdmin
	SSEManager       *sse.Manager
	TicketStore      *auth.TicketStore
	Sessions         *auth.SessionStore
	Audit            *audit.Handler
	Pool             *pgxpool.Pool
	UserInvalidation nats.KeyValue
	BuildInfo        BuildInfo
}

// Per-IP fixed-window limits. Login and refresh protect credential endpoints,
// search protects authenticated query work and webhooks protect signature and
// token verification. observability.RateLimit is in-process, so a multi-replica
// deployment must also enforce these limits at the edge.
const (
	refreshRateLimit = 60
	searchRateLimit  = 120
	webhookRateLimit = 300
)

// loginRateLimit is the per-IP login budget. The integration stack shares one
// client IP across the whole suite, so docker-compose.test.yml raises it
// through SPM_LOGIN_RATE_LIMIT. A missing or invalid value keeps the default.
var loginRateLimit = envPositiveInt("SPM_LOGIN_RATE_LIMIT", 30)

func envPositiveInt(name string, fallback int) int {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return fallback
	}
	value, err := strconv.Atoi(raw)
	if err != nil || value <= 0 {
		return fallback
	}
	return value
}

// Register binds every HTTP route to the supplied handlers.
func Register(r *gin.Engine, h Handlers) {
	build := h.BuildInfo.fields()
	health := func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"status": "ok", "build": build})
	}
	ready := func(c *gin.Context) {
		checkCtx, cancel := context.WithTimeout(c.Request.Context(), 3*time.Second)
		defer cancel()
		if err := h.Pool.Ping(checkCtx); err != nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"status": "degraded", "postgres": err.Error(), "build": build})
			return
		}
		if !h.Events.Conn().IsConnected() {
			c.JSON(http.StatusServiceUnavailable, gin.H{"status": "degraded", "nats": "disconnected", "build": build})
			return
		}
		c.JSON(http.StatusOK, gin.H{"status": "ready", "build": build})
	}
	r.GET("/health", ready)
	r.GET("/health/live", health)
	r.GET("/health/ready", ready)

	r.POST("/api/v1/auth/login", observability.RateLimit(loginRateLimit, time.Minute), h.Auth.Login)
	r.POST("/api/v1/auth/refresh", observability.RateLimit(refreshRateLimit, time.Minute), h.Auth.Refresh)

	// One limiter is shared by every webhook route so a delivery flood cannot
	// rotate through providers to evade the per-IP budget.
	webhookLimit := observability.RateLimit(webhookRateLimit, time.Minute)
	r.POST("/api/v1/webhooks/gitea", webhookLimit, h.GiteaWebhook.Handle)
	r.POST("/api/v1/webhooks/argocd", webhookLimit, h.ArgoWebhook.Handle)
	r.POST("/api/v1/webhooks/git/:provider", webhookLimit, h.GenericWebhook.HandleGit)
	r.POST("/api/v1/webhooks/ci/:provider", webhookLimit, h.GenericWebhook.HandleCI)
	r.POST("/api/v1/webhooks/cd/:provider", webhookLimit, h.GenericWebhook.HandleCD)

	var sessionValidator auth.SessionValidator
	if h.Sessions != nil {
		sessionValidator = h.Sessions
	}
	jwt := auth.Middleware(h.UserInvalidation, sessionValidator)
	v1 := r.Group("/api/v1", jwt)
	{
		v1.GET("/auth/me", h.Auth.Me)
		v1.PATCH("/auth/me", h.Auth.UpdateMe)
		v1.POST("/auth/password", h.Auth.ChangePassword)
		v1.POST("/auth/logout", h.Auth.Logout)
		v1.GET("/auth/sessions", h.Auth.ListSessions)
		v1.DELETE("/auth/sessions/:sessionId", h.Auth.RevokeSession)
		v1.POST("/auth/sessions/revoke-others", h.Auth.RevokeOtherSessions)
		v1.POST("/auth/stream-ticket", h.Auth.StreamTicket)
		v1.GET("/auth/ownership-transfers", h.Workspace.ListMyOwnershipTransfers)
		v1.GET("/users", h.Auth.Directory)
		v1.GET("/search", observability.RateLimit(searchRateLimit, time.Minute), h.Search.Search)

		admin := v1.Group("/admin", auth.RequireRole(auth.RoleAdmin))
		{
			admin.GET("/users", h.Auth.AdminListUsers)
			admin.POST("/users", h.Auth.AdminCreateUser)
			admin.PATCH("/users/:userId", h.Auth.AdminUpdateUser)
			admin.GET("/users/:userId/offboarding", h.Auth.OffboardingImpact)
			admin.POST("/users/:userId/offboarding", h.Auth.OffboardUser)
			admin.GET("/audit/events", h.Audit.List)
			admin.GET("/audit/events/:auditId", h.Audit.Get)
			admin.GET("/audit/export", h.Audit.Export)
			admin.GET("/audit/verify", h.Audit.Verify)
			admin.GET("/webhook-deliveries", h.WebhookAdmin.List)
			admin.POST("/webhook-deliveries/:source/:deliveryId/requeue", h.WebhookAdmin.Requeue)
			admin.GET("/event-outbox", h.OutboxAdmin.List)
			admin.POST("/event-outbox/:outboxId/retry", h.OutboxAdmin.Retry)
		}

		v1.GET("/projects", h.Project.List)
		v1.POST("/projects", auth.RequireRole(auth.RoleAdmin, auth.RoleMember), h.Project.Create)

		// Project routes declare one capability each. RequireProjectCapability
		// resolves the membership from PostgreSQL on every request, so a role
		// change or removal is effective immediately.
		project := func(method, suffix string, capability auth.Capability, handler gin.HandlerFunc) {
			v1.Handle(method, "/projects/:id"+suffix, auth.RequireProjectCapability(h.Pool, capability), handler)
		}

		// Reads.
		project(http.MethodGet, "", auth.CapProjectRead, h.Project.Get)
		project(http.MethodGet, "/workspace", auth.CapProjectRead, h.Workspace.GetWorkspace)
		project(http.MethodGet, "/activity", auth.CapProjectRead, h.Workspace.GetActivity)
		project(http.MethodGet, "/traceability", auth.CapProjectRead, h.Workspace.GetTraceability)
		project(http.MethodGet, "/test-coverage", auth.CapProjectRead, h.Workspace.GetTestCoverage)
		project(http.MethodPut, "/features/:featureId/test-coverage-exception", auth.CapTestWrite, h.Workspace.PutTestCoverageException)
		project(http.MethodDelete, "/features/:featureId/test-coverage-exception", auth.CapTestWrite, h.Workspace.DeleteTestCoverageException)
		project(http.MethodGet, "/reports", auth.CapProjectRead, h.Workspace.GetReports)
		project(http.MethodGet, "/reports/export", auth.CapProjectRead, h.Workspace.ExportReport)
		project(http.MethodGet, "/release-readiness", auth.CapDeliveryRead, h.Workspace.GetReleaseReadiness)
		project(http.MethodGet, "/dora", auth.CapDeliveryRead, h.Workspace.GetDORAMetrics)
		project(http.MethodGet, "/ai/search", auth.CapProjectRead, h.Workspace.AISearch)
		project(http.MethodPost, "/ai/ask", auth.CapProjectRead, h.Workspace.AIAsk)
		project(http.MethodGet, "/ai/insights", auth.CapProjectRead, h.Workspace.AIInsights)
		project(http.MethodGet, "/settings", auth.CapProjectRead, h.Workspace.GetSettings)
		project(http.MethodGet, "/members", auth.CapProjectRead, h.Workspace.ListMembers)
		project(http.MethodGet, "/repositories", auth.CapCodeRead, h.Workspace.ListRepositories)
		project(http.MethodGet, "/repositories/:repoId/tree", auth.CapCodeRead, h.Workspace.GetRepositoryTree)
		project(http.MethodGet, "/repositories/:repoId/blob", auth.CapCodeRead, h.Workspace.GetRepositoryFile)
		project(http.MethodGet, "/repositories/:repoId/blame", auth.CapCodeRead, h.Workspace.GetRepositoryBlame)
		project(http.MethodGet, "/repositories/:repoId/raw", auth.CapCodeRead, h.Workspace.GetRepositoryRaw)
		project(http.MethodGet, "/repositories/:repoId/commits", auth.CapCodeRead, h.Workspace.GetRepositoryCommits)
		project(http.MethodGet, "/repositories/:repoId/branches", auth.CapCodeRead, h.Workspace.GetRepositoryBranches)
		project(http.MethodGet, "/repositories/:repoId/tags", auth.CapCodeRead, h.Workspace.GetRepositoryTags)
		v1.GET("/projects/:id/code-search",
			auth.RequireProjectCapability(h.Pool, auth.CapCodeRead),
			observability.RateLimit(searchRateLimit, time.Minute),
			h.Workspace.SearchProjectCode)
		v1.GET("/projects/:id/repositories/:repoId/code-search",
			auth.RequireProjectCapability(h.Pool, auth.CapCodeRead),
			observability.RateLimit(searchRateLimit, time.Minute),
			h.Workspace.SearchRepositoryCode)
		project(http.MethodGet, "/pull-requests", auth.CapCodeRead, h.Workspace.ListPullRequests)
		project(http.MethodGet, "/pull-requests/:prId", auth.CapCodeRead, h.Workspace.GetPullRequest)
		project(http.MethodGet, "/pull-requests/:prId/commits", auth.CapCodeRead, h.Workspace.GetPullRequestCommits)
		project(http.MethodGet, "/pull-requests/:prId/checks", auth.CapCodeRead, h.Workspace.GetPullRequestChecks)
		project(http.MethodGet, "/pull-requests/:prId/checks/:jobId/logs", auth.CapCodeRead, h.Workspace.GetPullRequestJobLogs)
		project(http.MethodGet, "/pull-requests/:prId/files", auth.CapCodeRead, h.Workspace.GetPullRequestFiles)
		project(http.MethodGet, "/review-teams", auth.CapCodeRead, h.Workspace.ListReviewTeams)
		project(http.MethodPost, "/review-teams", auth.CapMemberWrite, h.Workspace.CreateReviewTeam)
		project(http.MethodPut, "/review-teams/:teamId", auth.CapMemberWrite, h.Workspace.UpdateReviewTeam)
		project(http.MethodDelete, "/review-teams/:teamId", auth.CapMemberWrite, h.Workspace.DeleteReviewTeam)
		project(http.MethodGet, "/review-queue", auth.CapCodeRead, h.Workspace.GetReviewQueue)

		// Project settings and membership.
		project(http.MethodPatch, "", auth.CapSettingsWrite, h.Workspace.UpdateProject)
		project(http.MethodPut, "/settings", auth.CapSettingsWrite, h.Workspace.UpdateSettings)
		project(http.MethodPost, "/members", auth.CapMemberWrite, h.Workspace.AddMember)
		project(http.MethodPatch, "/members/:userId", auth.CapMemberWrite, h.Workspace.UpdateMember)
		project(http.MethodDelete, "/members/:userId", auth.CapMemberWrite, h.Workspace.RemoveMember)
		project(http.MethodGet, "/ownership-transfers", auth.CapProjectRead, h.Workspace.ListOwnershipTransfers)
		project(http.MethodPost, "/ownership-transfers", auth.CapMemberWrite, h.Workspace.RequestOwnershipTransfer)
		project(http.MethodPost, "/ownership-transfers/:transferId/accept", auth.CapProjectRead, h.Workspace.AcceptOwnershipTransfer)
		project(http.MethodPost, "/ownership-transfers/:transferId/decline", auth.CapProjectRead, h.Workspace.DeclineOwnershipTransfer)
		project(http.MethodPost, "/ownership-transfers/:transferId/confirm", auth.CapMemberWrite, h.Workspace.ConfirmOwnershipTransfer)
		project(http.MethodDelete, "/ownership-transfers/:transferId", auth.CapMemberWrite, h.Workspace.CancelOwnershipTransfer)

		// Work items. Testers hold work_item.write for defects and status
		// changes; the ticket and work-item handlers enforce that restriction.
		project(http.MethodPost, "/tickets", auth.CapWorkItemWrite, h.Ticket.Create)
		project(http.MethodPut, "/tickets/:tid", auth.CapWorkItemWrite, h.Ticket.Update)
		project(http.MethodPatch, "/tickets/:tid/state", auth.CapWorkItemWrite, h.Ticket.ChangeState)
		project(http.MethodDelete, "/tickets/:tid", auth.CapWorkItemWrite, h.Ticket.Delete)
		project(http.MethodPost, "/work-items", auth.CapWorkItemWrite, h.Workspace.CreateWorkItem)
		project(http.MethodGet, "/work-items/:itemId", auth.CapProjectRead, h.Workspace.GetWorkItemDetail)
		project(http.MethodPut, "/work-items/:itemId", auth.CapWorkItemWrite, h.Workspace.UpdateWorkItem)
		project(http.MethodPatch, "/work-items/:itemId/status", auth.CapWorkItemWrite, h.Workspace.ChangeWorkItemStatus)
		project(http.MethodDelete, "/work-items/:itemId", auth.CapWorkItemWrite, h.Workspace.DeleteWorkItem)

		// Work item collaboration: comments, watchers, attachments and links.
		project(http.MethodPost, "/work-items/:itemId/comments", auth.CapWorkItemWrite, h.Workspace.CreateComment)
		project(http.MethodPatch, "/comments/:commentId", auth.CapWorkItemWrite, h.Workspace.UpdateComment)
		project(http.MethodDelete, "/comments/:commentId", auth.CapWorkItemWrite, h.Workspace.DeleteComment)
		project(http.MethodPost, "/work-items/:itemId/watch", auth.CapProjectRead, h.Workspace.WatchWorkItem)
		project(http.MethodDelete, "/work-items/:itemId/watch", auth.CapProjectRead, h.Workspace.UnwatchWorkItem)
		project(http.MethodPost, "/work-items/:itemId/attachments", auth.CapWorkItemWrite, h.Workspace.UploadAttachment)
		project(http.MethodGet, "/attachments/:attachmentId/download", auth.CapProjectRead, h.Workspace.DownloadAttachment)
		project(http.MethodDelete, "/attachments/:attachmentId", auth.CapWorkItemWrite, h.Workspace.DeleteAttachment)
		project(http.MethodPost, "/work-items/:itemId/links", auth.CapWorkItemWrite, h.Workspace.CreateWorkItemLink)
		project(http.MethodDelete, "/work-items/:itemId/links/:linkId", auth.CapWorkItemWrite, h.Workspace.DeleteWorkItemLink)
		project(http.MethodGet, "/work-items/:itemId/custom-fields", auth.CapProjectRead, h.Workspace.GetWorkItemCustomFields)
		project(http.MethodPut, "/work-items/:itemId/custom-fields", auth.CapWorkItemWrite, h.Workspace.PutWorkItemCustomFields)

		// Reusable labels, typed custom fields and saved views.
		project(http.MethodGet, "/labels", auth.CapProjectRead, h.Workspace.ListLabels)
		project(http.MethodPost, "/labels", auth.CapPlanningWrite, h.Workspace.CreateLabel)
		project(http.MethodPut, "/labels/:labelId", auth.CapPlanningWrite, h.Workspace.UpdateLabel)
		project(http.MethodDelete, "/labels/:labelId", auth.CapPlanningWrite, h.Workspace.DeleteLabel)
		project(http.MethodGet, "/custom-fields", auth.CapProjectRead, h.Workspace.ListCustomFields)
		project(http.MethodPost, "/custom-fields", auth.CapPlanningWrite, h.Workspace.CreateCustomField)
		project(http.MethodPut, "/custom-fields/:fieldId", auth.CapPlanningWrite, h.Workspace.UpdateCustomField)
		project(http.MethodDelete, "/custom-fields/:fieldId", auth.CapPlanningWrite, h.Workspace.DeleteCustomField)
		project(http.MethodGet, "/saved-filters", auth.CapProjectRead, h.Workspace.ListSavedFilters)
		project(http.MethodPost, "/saved-filters", auth.CapProjectRead, h.Workspace.CreateSavedFilter)
		project(http.MethodPut, "/saved-filters/:filterId", auth.CapProjectRead, h.Workspace.UpdateSavedFilter)
		project(http.MethodDelete, "/saved-filters/:filterId", auth.CapProjectRead, h.Workspace.DeleteSavedFilter)

		// Planning.
		project(http.MethodPost, "/prds", auth.CapPlanningWrite, h.Workspace.CreatePRD)
		project(http.MethodPut, "/prds/:prdId", auth.CapPlanningWrite, h.Workspace.UpdatePRD)
		project(http.MethodDelete, "/prds/:prdId", auth.CapPlanningWrite, h.Workspace.DeletePRD)
		project(http.MethodPost, "/epics", auth.CapPlanningWrite, h.Workspace.CreateEpic)
		project(http.MethodPut, "/epics/:epicId", auth.CapPlanningWrite, h.Workspace.UpdateEpic)
		project(http.MethodDelete, "/epics/:epicId", auth.CapPlanningWrite, h.Workspace.DeleteEpic)
		project(http.MethodPost, "/features", auth.CapPlanningWrite, h.Workspace.CreateFeature)
		project(http.MethodPut, "/features/:featureId", auth.CapPlanningWrite, h.Workspace.UpdateFeature)
		project(http.MethodDelete, "/features/:featureId", auth.CapPlanningWrite, h.Workspace.DeleteFeature)
		project(http.MethodPost, "/sprints", auth.CapPlanningWrite, h.Workspace.CreateSprint)
		project(http.MethodPut, "/sprints/:sprintId", auth.CapPlanningWrite, h.Workspace.UpdateSprint)
		project(http.MethodPost, "/sprints/:sprintId/start", auth.CapPlanningWrite, h.Workspace.StartSprint)
		project(http.MethodGet, "/sprints/:sprintId/metrics", auth.CapProjectRead, h.Workspace.GetSprintMetrics)
		project(http.MethodGet, "/sprints/:sprintId/close-preview", auth.CapProjectRead, h.Workspace.PreviewSprintClose)
		project(http.MethodPost, "/sprints/:sprintId/close", auth.CapPlanningWrite, h.Workspace.CloseSprint)
		project(http.MethodPost, "/releases", auth.CapPlanningWrite, h.Workspace.CreateRelease)
		project(http.MethodPut, "/releases/:releaseId", auth.CapPlanningWrite, h.Workspace.UpdateRelease)
		project(http.MethodPost, "/releases/:releaseId/freeze", auth.CapPlanningWrite, h.Workspace.FreezeRelease)
		project(http.MethodDelete, "/releases/:releaseId/freeze", auth.CapPlanningWrite, h.Workspace.UnfreezeRelease)
		project(http.MethodGet, "/releases/:releaseId/exceptions", auth.CapProjectRead, h.Workspace.ListReleaseExceptions)
		project(http.MethodPost, "/releases/:releaseId/exceptions", auth.CapPlanningWrite, h.Workspace.CreateReleaseException)
		project(http.MethodPost, "/releases/:releaseId/sign-off", auth.CapPlanningWrite, h.Workspace.SignOffRelease)
		project(http.MethodPost, "/links", auth.CapPlanningWrite, h.Workspace.CreateLink)
		project(http.MethodDelete, "/links/:linkId", auth.CapPlanningWrite, h.Workspace.DeleteLink)

		// Test management.
		project(http.MethodPost, "/test-plans", auth.CapTestWrite, h.Workspace.CreateTestPlan)
		project(http.MethodPut, "/test-plans/:planId", auth.CapTestWrite, h.Workspace.UpdateTestPlan)
		project(http.MethodPut, "/test-plans/:planId/suite-order", auth.CapTestWrite, h.Workspace.ReorderTestSuites)
		project(http.MethodPost, "/test-plans/:planId/suites", auth.CapTestWrite, h.Workspace.CreateTestSuite)
		project(http.MethodPut, "/test-plans/:planId/suites/:suiteId", auth.CapTestWrite, h.Workspace.UpdateTestSuite)
		project(http.MethodPost, "/test-plans/:planId/suites/:suiteId/cases", auth.CapTestWrite, h.Workspace.AddSuiteCases)
		project(http.MethodDelete, "/test-plans/:planId/suites/:suiteId/cases/:caseId", auth.CapTestWrite, h.Workspace.RemoveSuiteCase)
		project(http.MethodPost, "/test-cases", auth.CapTestWrite, h.Workspace.CreateTestCase)
		project(http.MethodGet, "/test-cases/export", auth.CapProjectRead, h.Workspace.ExportTestCases)
		project(http.MethodPost, "/test-cases/import", auth.CapTestWrite, h.Workspace.ImportTestCases)
		project(http.MethodGet, "/test-cases/:caseId/versions", auth.CapProjectRead, h.Workspace.ListTestCaseVersions)
		project(http.MethodPut, "/test-cases/:caseId", auth.CapTestWrite, h.Workspace.UpdateTestCase)
		project(http.MethodDelete, "/test-cases/:caseId", auth.CapTestWrite, h.Workspace.DeleteTestCase)
		project(http.MethodPost, "/test-shared-steps", auth.CapTestWrite, h.Workspace.CreateSharedStep)
		project(http.MethodPut, "/test-shared-steps/:sharedStepId", auth.CapTestWrite, h.Workspace.UpdateSharedStep)
		project(http.MethodDelete, "/test-shared-steps/:sharedStepId", auth.CapTestWrite, h.Workspace.DeleteSharedStep)
		project(http.MethodPost, "/test-runs", auth.CapTestWrite, h.Workspace.CreateTestRun)
		project(http.MethodPost, "/test-runs/import", auth.CapTestWrite, h.Workspace.ImportTestRun)
		project(http.MethodPost, "/test-runs/:runId/finish", auth.CapTestWrite, h.Workspace.FinishTestRun)
		project(http.MethodPatch, "/test-runs/:runId/results/:resultId", auth.CapTestWrite, h.Workspace.PatchTestResult)
		project(http.MethodPatch, "/test-runs/:runId/results/:resultId/steps/:stepResultId", auth.CapTestWrite, h.Workspace.PatchTestStepResult)
		project(http.MethodPost, "/test-runs/:runId/results/:resultId/steps/:stepResultId/evidence", auth.CapTestWrite, h.Workspace.UploadTestStepEvidence)
		project(http.MethodPost, "/test-runs/:runId/results/:resultId/bug", auth.CapTestWrite, h.Workspace.CreateBugFromResult)
		project(http.MethodPost, "/test-runs/:runId/bugs", auth.CapTestWrite, h.Workspace.BulkCreateBugsFromRun)

		// Git and delivery. Builds, deployments, health checks and rollbacks
		// are read-only projections of Gitea Actions and Argo CD; they are
		// never edited through the SPM API.
		project(http.MethodPost, "/repositories", auth.CapCodeWrite, h.Workspace.CreateRepository)
		project(http.MethodPost, "/repositories/:repoId/provision", auth.CapCodeWrite, h.Workspace.ProvisionRepository)
		project(http.MethodPost, "/repositories/:repoId/sync", auth.CapCodeWrite, h.Workspace.SyncRepository)
		project(http.MethodPost, "/repositories/:repoId/code-search/index", auth.CapCodeWrite, h.Workspace.IndexRepositoryCodeSearch)
		project(http.MethodPost, "/repositories/:repoId/webhook-token/rotate", auth.CapCodeWrite, h.Workspace.RotateRepositoryWebhookToken)
		project(http.MethodPost, "/branches", auth.CapCodeWrite, h.Workspace.CreateBranch)
		project(http.MethodPost, "/pull-requests", auth.CapCodeWrite, h.Workspace.CreatePullRequest)
		project(http.MethodPut, "/pull-requests/:prId", auth.CapCodeWrite, h.Workspace.UpdatePullRequest)
		project(http.MethodPost, "/pull-requests/:prId/merge", auth.CapPRMerge, h.Workspace.MergePullRequest)
		project(http.MethodPost, "/pull-requests/:prId/reviews", auth.CapPRReview, h.Workspace.SubmitPullRequestReview)
		project(http.MethodPost, "/pull-requests/:prId/reviews/:reviewId/dismiss", auth.CapPRReview, h.Workspace.DismissPullRequestReview)
		project(http.MethodPost, "/pull-requests/:prId/threads", auth.CapPRReview, h.Workspace.CreatePullRequestReviewThread)
		project(http.MethodPost, "/pull-requests/:prId/threads/:threadId/comments", auth.CapPRReview, h.Workspace.AddPullRequestReviewComment)
		project(http.MethodPatch, "/pull-requests/:prId/threads/:threadId", auth.CapPRReview, h.Workspace.UpdatePullRequestReviewThread)
		project(http.MethodPost, "/pull-requests/:prId/reviewers", auth.CapPRReview, h.Workspace.AddPullRequestReviewers)
		project(http.MethodDelete, "/pull-requests/:prId/reviewers/:login", auth.CapPRReview, h.Workspace.RemovePullRequestReviewer)
		project(http.MethodDelete, "/pull-requests/:prId/reviewer-teams/:team", auth.CapPRReview, h.Workspace.RemovePullRequestReviewerTeam)
		project(http.MethodPost, "/environments", auth.CapDeliveryDeploy, h.Workspace.CreateEnvironment)
		project(http.MethodPut, "/environments/:envId/approval-policy", auth.CapDeliveryDeploy, h.Workspace.UpdateEnvironmentApprovalPolicy)
		project(http.MethodPost, "/freeze-windows", auth.CapDeliveryDeploy, h.Workspace.CreateFreezeWindow)
		project(http.MethodDelete, "/freeze-windows/:windowId", auth.CapDeliveryDeploy, h.Workspace.DeleteFreezeWindow)
		project(http.MethodPost, "/promotions", auth.CapDeliveryDeploy, h.Workspace.CreatePromotion)
		project(http.MethodPost, "/promotions/:promotionId/approvals", auth.CapDeliveryDeploy, h.Workspace.ApprovePromotion)
		project(http.MethodPost, "/promotions/:promotionId/freeze-exception", auth.CapDeliveryDeploy, h.Workspace.CreatePromotionFreezeException)
		project(http.MethodPost, "/promotions/:promotionId/execute", auth.CapDeliveryDeploy, h.Workspace.ExecutePromotion)
		project(http.MethodPost, "/deployments/:deploymentId/rollback", auth.CapDeliveryRollback, h.Workspace.RollbackDeployment)
	}

	streamAuth := sse.StreamAuthMiddleware(h.TicketStore, h.UserInvalidation, sessionValidator)
	stream := r.Group("/api/v1", streamAuth, auth.RequireProjectCapability(h.Pool, auth.CapProjectRead))
	{
		stream.GET("/projects/:id/stream", h.SSEManager.Stream)
	}
}
