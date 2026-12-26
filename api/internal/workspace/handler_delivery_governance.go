package workspace

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"spm-platform/api/internal/audit"
	"spm-platform/api/internal/auth"
	"spm-platform/api/internal/metrics"
)

const deliveryDeploymentColumns = `id, project_id, environment_id, COALESCE(build_id::text, ''),
	COALESCE(release_id::text, ''), status, health_status, sync_status, COALESCE(version, ''),
	COALESCE(argo_app, ''), COALESCE(argo_revision, ''), COALESCE(target_revision, ''),
	COALESCE(images, '[]'::jsonb), COALESCE(previous_deployment_id::text, ''), last_observed_at, created_at`

func scanDeliveryDeployment(scanner rowScanner) (Deployment, error) {
	var d Deployment
	var build, release, previous string
	var images []byte
	if err := scanner.Scan(&d.ID, &d.ProjectID, &d.EnvironmentID, &build, &release, &d.Status,
		&d.HealthStatus, &d.SyncStatus, &d.Version, &d.ArgoApp, &d.ArgoRevision, &d.TargetRevision,
		&images, &previous, &d.LastObservedAt, &d.CreatedAt); err != nil {
		return Deployment{}, err
	}
	d.BuildID = parseUUIDPtr(build)
	d.ReleaseID = parseUUIDPtr(release)
	d.PreviousDeploymentID = parseUUIDPtr(previous)
	d.Images = []string{}
	if len(images) > 0 {
		_ = json.Unmarshal(images, &d.Images)
	}
	if d.Images == nil {
		d.Images = []string{}
	}
	return d, nil
}

func (h *Handler) loadEnvironmentForDelivery(ctx context.Context, projectID, envID uuid.UUID) (Environment, error) {
	var env Environment
	var roles []byte
	err := h.store.DB().QueryRow(ctx, `
		SELECT id, project_id, name, type, COALESCE(url, ''), COALESCE(health_check_url, ''),
		       deploy_strategy, requires_approval, required_approvals, approver_roles, allow_self_approval,
		       position, created_at, updated_at
		FROM environments WHERE id=$1 AND project_id=$2`, envID, projectID).
		Scan(&env.ID, &env.ProjectID, &env.Name, &env.Type, &env.URL, &env.HealthCheckURL,
			&env.DeployStrategy, &env.RequiresApproval, &env.RequiredApprovals, &roles,
			&env.AllowSelfApproval, &env.Position, &env.CreatedAt, &env.UpdatedAt)
	if err != nil {
		return Environment{}, err
	}
	env.ApproverRoles = []string{}
	if len(roles) > 0 {
		_ = json.Unmarshal(roles, &env.ApproverRoles)
	}
	if len(env.ApproverRoles) == 0 {
		env.ApproverRoles = append([]string{}, defaultDeliveryApproverRoles...)
	}
	return env, nil
}

func (h *Handler) latestEnvironmentDeployment(ctx context.Context, projectID, envID uuid.UUID) (*Deployment, error) {
	d, err := scanDeliveryDeployment(h.store.DB().QueryRow(ctx, `
		SELECT `+deliveryDeploymentColumns+`
		FROM deployments WHERE project_id=$1 AND environment_id=$2
		ORDER BY COALESCE(last_observed_at, created_at) DESC, created_at DESC, id DESC LIMIT 1`,
		projectID, envID))
	if err != nil {
		return nil, err
	}
	return &d, nil
}

func (h *Handler) loadDeploymentForDelivery(ctx context.Context, projectID, deploymentID uuid.UUID) (*Deployment, error) {
	d, err := scanDeliveryDeployment(h.store.DB().QueryRow(ctx, `
		SELECT `+deliveryDeploymentColumns+`
		FROM deployments WHERE id=$1 AND project_id=$2`, deploymentID, projectID))
	if err != nil {
		return nil, err
	}
	return &d, nil
}

func (h *Handler) loadBuildForDelivery(ctx context.Context, projectID, buildID uuid.UUID) (*Build, error) {
	var b Build
	err := h.store.DB().QueryRow(ctx, `
		SELECT id, project_id, COALESCE(commit_sha, ''), COALESCE(branch, ''), COALESCE(number, ''),
		       status, created_at
		FROM builds WHERE id=$1 AND project_id=$2`, buildID, projectID).
		Scan(&b.ID, &b.ProjectID, &b.CommitSHA, &b.Branch, &b.Number, &b.Status, &b.CreatedAt)
	if err != nil {
		return nil, err
	}
	return &b, nil
}

func (h *Handler) loadReleaseLabel(ctx context.Context, projectID, releaseID uuid.UUID) (string, error) {
	var label string
	err := h.store.DB().QueryRow(ctx, `
		SELECT COALESCE(NULLIF(version, ''), name) FROM releases WHERE id=$1 AND project_id=$2`,
		releaseID, projectID).Scan(&label)
	return label, err
}

func (h *Handler) loadFreezeWindows(ctx context.Context, projectID uuid.UUID) ([]FreezeWindow, error) {
	rows, err := h.store.DB().Query(ctx, `
		SELECT id, project_id, COALESCE(environment_id::text, ''), name, reason,
		       starts_at, ends_at, COALESCE(created_by::text, ''), created_at, updated_at
		FROM deployment_freeze_windows WHERE project_id=$1 ORDER BY starts_at DESC`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	windows := []FreezeWindow{}
	for rows.Next() {
		var window FreezeWindow
		var environment, creator string
		if err := rows.Scan(&window.ID, &window.ProjectID, &environment, &window.Name, &window.Reason,
			&window.StartsAt, &window.EndsAt, &creator, &window.CreatedAt, &window.UpdatedAt); err != nil {
			return nil, err
		}
		window.EnvironmentID = parseUUIDPtr(environment)
		window.CreatedBy = parseUUIDPtr(creator)
		windows = append(windows, window)
	}
	return windows, rows.Err()
}

const promotionSelect = `SELECT p.id, p.project_id, p.target_environment_id,
	COALESCE(p.source_environment_id::text, ''), COALESCE(p.source_deployment_id::text, ''),
	COALESCE(p.current_deployment_id::text, ''), COALESCE(p.release_id::text, ''),
	COALESCE(p.build_id::text, ''), COALESCE(p.requested_by::text, ''), p.requested_by_name,
	p.requested_by_role, p.reason, p.candidate_version, p.candidate_revision, p.current_version,
	p.current_revision, p.version_diff, p.policy_checks, p.status, p.required_approvals,
	p.approver_roles, p.allow_self_approval, p.freeze_blocked, p.freeze_window_ids, p.outcome,
	COALESCE(p.observed_deployment_id::text, ''), COALESCE(p.executed_by::text, ''),
	p.executed_at, p.completed_at, p.created_at, p.updated_at
	FROM delivery_promotions p`

func scanPromotion(scanner rowScanner) (Promotion, error) {
	var p Promotion
	var sourceEnv, sourceDeploy, currentDeploy, release, build, requester, observed, executor string
	var diffJSON, checksJSON, rolesJSON, windowIDsJSON []byte
	if err := scanner.Scan(&p.ID, &p.ProjectID, &p.TargetEnvironmentID, &sourceEnv,
		&sourceDeploy, &currentDeploy, &release, &build, &requester, &p.RequestedByName,
		&p.RequestedByRole, &p.Reason, &p.CandidateVersion, &p.CandidateRevision,
		&p.CurrentVersion, &p.CurrentRevision, &diffJSON, &checksJSON, &p.Status,
		&p.RequiredApprovals, &rolesJSON, &p.AllowSelfApproval, &p.FreezeBlocked,
		&windowIDsJSON, &p.Outcome, &observed, &executor, &p.ExecutedAt, &p.CompletedAt,
		&p.CreatedAt, &p.UpdatedAt); err != nil {
		return Promotion{}, err
	}
	p.SourceEnvironmentID = parseUUIDPtr(sourceEnv)
	p.SourceDeploymentID = parseUUIDPtr(sourceDeploy)
	p.CurrentDeploymentID = parseUUIDPtr(currentDeploy)
	p.ReleaseID = parseUUIDPtr(release)
	p.BuildID = parseUUIDPtr(build)
	p.RequestedBy = parseUUIDPtr(requester)
	p.ObservedDeploymentID = parseUUIDPtr(observed)
	p.ExecutedBy = parseUUIDPtr(executor)
	p.VersionDiff = PromotionVersionDiff{ImagesAdded: []string{}, ImagesRemoved: []string{}}
	if len(diffJSON) > 0 {
		_ = json.Unmarshal(diffJSON, &p.VersionDiff)
	}
	if p.VersionDiff.ImagesAdded == nil {
		p.VersionDiff.ImagesAdded = []string{}
	}
	if p.VersionDiff.ImagesRemoved == nil {
		p.VersionDiff.ImagesRemoved = []string{}
	}
	p.PolicyChecks = []PromotionPolicyCheck{}
	if len(checksJSON) > 0 {
		_ = json.Unmarshal(checksJSON, &p.PolicyChecks)
	}
	p.ApproverRoles = []string{}
	if len(rolesJSON) > 0 {
		_ = json.Unmarshal(rolesJSON, &p.ApproverRoles)
	}
	p.FreezeWindowIDs = []string{}
	if len(windowIDsJSON) > 0 {
		_ = json.Unmarshal(windowIDsJSON, &p.FreezeWindowIDs)
	}
	p.Approvals = []PromotionApproval{}
	return p, nil
}

func (h *Handler) loadPromotion(ctx context.Context, projectID, promotionID uuid.UUID) (Promotion, error) {
	p, err := scanPromotion(h.store.DB().QueryRow(ctx,
		promotionSelect+` WHERE p.id=$1 AND p.project_id=$2`, promotionID, projectID))
	if err != nil {
		return Promotion{}, err
	}
	approvalRows, err := h.store.DB().Query(ctx, `
		SELECT id, project_id, promotion_id, COALESCE(approver_id::text, ''), approver_name,
		       approver_role, decision, comment, created_at
		FROM delivery_promotion_approvals WHERE promotion_id=$1 ORDER BY created_at ASC`, promotionID)
	if err != nil {
		return Promotion{}, err
	}
	defer approvalRows.Close()
	for approvalRows.Next() {
		var a PromotionApproval
		var approver string
		if err := approvalRows.Scan(&a.ID, &a.ProjectID, &a.PromotionID, &approver,
			&a.ApproverName, &a.ApproverRole, &a.Decision, &a.Comment, &a.CreatedAt); err != nil {
			return Promotion{}, err
		}
		a.ApproverID = parseUUIDPtr(approver)
		p.Approvals = append(p.Approvals, a)
	}
	if err := approvalRows.Err(); err != nil {
		return Promotion{}, err
	}
	var exception PromotionFreezeException
	var windowIDs []byte
	var grantedBy string
	err = h.store.DB().QueryRow(ctx, `
		SELECT id, project_id, promotion_id, window_ids, reason, COALESCE(granted_by::text, ''),
		       granted_by_name, created_at
		FROM delivery_promotion_freeze_exceptions WHERE promotion_id=$1
		ORDER BY created_at DESC LIMIT 1`, promotionID).
		Scan(&exception.ID, &exception.ProjectID, &exception.PromotionID, &windowIDs,
			&exception.Reason, &grantedBy, &exception.GrantedByName, &exception.CreatedAt)
	if err == nil {
		exception.GrantedBy = parseUUIDPtr(grantedBy)
		exception.WindowIDs = []string{}
		if len(windowIDs) > 0 {
			_ = json.Unmarshal(windowIDs, &exception.WindowIDs)
		}
		p.FreezeException = &exception
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return Promotion{}, err
	}
	return p, nil
}

func policyCheckPassed(checks []PromotionPolicyCheck, key string) bool {
	for _, check := range checks {
		if check.Key == key {
			return check.Passed
		}
	}
	return false
}

func firstFailedBlockingCheck(checks []PromotionPolicyCheck) *PromotionPolicyCheck {
	for index := range checks {
		if checks[index].Blocking && !checks[index].Passed {
			return &checks[index]
		}
	}
	return nil
}

func deliveryPromotionStatus(current string, checks []PromotionPolicyCheck, freezeBlocked bool) string {
	switch current {
	case "blocked", "pending_approval", "approved":
		if freezeBlocked {
			return "blocked"
		}
		if policyCheckPassed(checks, "approval_quorum") {
			return "approved"
		}
		return "pending_approval"
	}
	return current
}

func promotionTransitionOutcome(previous, next string, p *Promotion) string {
	if next == "blocked" {
		return "Blocked by active freeze window; grant an audited exception to continue"
	}
	if previous == "blocked" && next != "blocked" {
		if next == "approved" {
			return "Freeze exception granted; ready to execute"
		}
		return "Freeze exception granted; awaiting required approvals"
	}
	if previous == "pending_approval" && next == "approved" {
		return fmt.Sprintf("Approval quorum satisfied (%d required); ready to execute", p.RequiredApprovals)
	}
	return ""
}

func (h *Handler) evaluatePromotionState(ctx context.Context, p *Promotion, env Environment, windows []FreezeWindow) ([]PromotionPolicyCheck, bool, []string, error) {
	var build *Build
	if p.BuildID != nil {
		loaded, err := h.loadBuildForDelivery(ctx, p.ProjectID, *p.BuildID)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, false, nil, err
		}
		if err == nil {
			build = loaded
		}
	}
	current, err := h.latestEnvironmentDeployment(ctx, p.ProjectID, p.TargetEnvironmentID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, false, nil, err
	}
	releaseLabel := ""
	if p.ReleaseID != nil {
		label, labelErr := h.loadReleaseLabel(ctx, p.ProjectID, *p.ReleaseID)
		if labelErr != nil && !errors.Is(labelErr, pgx.ErrNoRows) {
			return nil, false, nil, labelErr
		}
		releaseLabel = label
	}
	active := activeFreezeWindows(windows, env.ID, time.Now().UTC())
	checks, freezeBlocked, ids := evaluatePromotionChecks(promotionPolicyInput{
		TargetEnvironment: env, Current: current, Build: build, ReleaseID: p.ReleaseID,
		ReleaseLabel: releaseLabel, Diff: p.VersionDiff,
		RequiredApprovals: p.RequiredApprovals, ApproverRoles: p.ApproverRoles,
		AllowSelfApproval: p.AllowSelfApproval, RequestedBy: p.RequestedBy,
		Approvals: p.Approvals, ActiveFreeze: active, FreezeException: p.FreezeException,
	})
	return checks, freezeBlocked, ids, nil
}

func (h *Handler) savePromotionEvaluation(ctx context.Context, p *Promotion, checks []PromotionPolicyCheck, status string, freezeBlocked bool, ids []string, outcome string) error {
	if checks == nil {
		checks = []PromotionPolicyCheck{}
	}
	if ids == nil {
		ids = []string{}
	}
	checksJSON, _ := json.Marshal(checks)
	idsJSON, _ := json.Marshal(ids)
	_, err := h.store.DB().Exec(ctx, `
		UPDATE delivery_promotions
		SET policy_checks=$3::jsonb, status=$4, freeze_blocked=$5, freeze_window_ids=$6::jsonb,
		    outcome=CASE WHEN $7 <> '' THEN $7 ELSE outcome END, updated_at=NOW()
		WHERE id=$1 AND project_id=$2`,
		p.ID, p.ProjectID, checksJSON, status, freezeBlocked, idsJSON, outcome)
	if err != nil {
		return err
	}
	p.PolicyChecks = checks
	p.Status = status
	p.FreezeBlocked = freezeBlocked
	p.FreezeWindowIDs = ids
	if outcome != "" {
		p.Outcome = outcome
	}
	return nil
}

func (h *Handler) deliveryEnvironmentState(ctx context.Context, env Environment) (map[string]any, error) {
	state := map[string]any{
		"environment_id": env.ID, "environment_name": env.Name, "environment_type": env.Type,
		"current_deployment": nil,
	}
	current, err := h.latestEnvironmentDeployment(ctx, env.ProjectID, env.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return state, nil
	}
	if err != nil {
		return nil, err
	}
	state["current_deployment"] = map[string]any{
		"id": current.ID, "version": current.Version, "status": current.Status,
		"health_status": current.HealthStatus, "sync_status": current.SyncStatus,
		"argo_revision": current.ArgoRevision, "build_id": current.BuildID,
		"release_id": current.ReleaseID, "last_observed_at": current.LastObservedAt,
	}
	return state, nil
}

// UpdateEnvironmentApprovalPolicy handles PUT
// /projects/:id/environments/:envId/approval-policy.
func (h *Handler) UpdateEnvironmentApprovalPolicy(c *gin.Context) {
	projectID, ok := parseProjectID(c)
	if !ok {
		return
	}
	envID, ok := parseParamID(c, "envId")
	if !ok {
		return
	}
	env, err := h.loadEnvironmentForDelivery(c.Request.Context(), projectID, envID)
	if errors.Is(err, pgx.ErrNoRows) {
		apiError(c, http.StatusNotFound, "NOT_FOUND", "Environment not found")
		return
	}
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to load environment")
		return
	}
	if !canModerate(c) {
		h.recordAudit(c, projectID, audit.Entry{
			Action: "environment.approval_policy.updated", TargetType: "environment", TargetID: envID.String(),
			Result: "denied", Reason: "only project owners or maintainers can change approval policy",
		})
		apiError(c, http.StatusForbidden, "FORBIDDEN", "Only a project owner or maintainer can change an environment approval policy")
		return
	}
	var req environmentPolicyRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		apiError(c, http.StatusBadRequest, "INVALID_REQUEST", "Request body is not valid JSON")
		return
	}
	required := 0
	if req.RequiredApprovals != nil {
		required = *req.RequiredApprovals
	} else if req.RequiresApproval {
		required = 1
	}
	if req.RequiresApproval && required == 0 {
		required = 1
	}
	if required < 0 || required > 20 {
		apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", "Required approvals must be between 0 and 20")
		return
	}
	roles, err := normalizeApproverRoles(req.ApproverRoles)
	if err != nil {
		apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", err.Error())
		return
	}
	rolesJSON, _ := json.Marshal(roles)
	requiresApproval := required > 0
	ctx := c.Request.Context()
	if _, err := h.store.DB().Exec(ctx, `
		UPDATE environments
		SET requires_approval=$3, required_approvals=$4, approver_roles=$5::jsonb,
		    allow_self_approval=$6, updated_at=NOW()
		WHERE id=$1 AND project_id=$2`,
		envID, projectID, requiresApproval, required, rolesJSON, req.AllowSelfApproval); err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to update approval policy")
		return
	}
	before := map[string]any{
		"requires_approval": env.RequiresApproval, "required_approvals": env.RequiredApprovals,
		"approver_roles": env.ApproverRoles, "allow_self_approval": env.AllowSelfApproval,
	}
	after := map[string]any{
		"environment_id": envID, "requires_approval": requiresApproval,
		"required_approvals": required, "approver_roles": roles,
		"allow_self_approval": req.AllowSelfApproval,
	}
	h.recordActivity(ctx, projectID, actorID(c), "environment", &envID, "approval_policy_updated",
		fmt.Sprintf("Approval policy for %s requires %d approval(s) from %s", env.Name, required, strings.Join(roles, ", ")),
		map[string]any{"required_approvals": required, "approver_roles": roles, "allow_self_approval": req.AllowSelfApproval})
	h.recordAudit(c, projectID, audit.Entry{
		Action: "environment.approval_policy.updated", TargetType: "environment", TargetID: envID.String(),
		Result: "success", Before: before, After: after,
	})
	c.JSON(http.StatusOK, after)
}

type environmentPolicyRequest struct {
	RequiresApproval  bool     `json:"requires_approval"`
	RequiredApprovals *int     `json:"required_approvals"`
	ApproverRoles     []string `json:"approver_roles"`
	AllowSelfApproval bool     `json:"allow_self_approval"`
}

type freezeWindowRequest struct {
	Name          string     `json:"name"`
	Reason        string     `json:"reason"`
	EnvironmentID *uuid.UUID `json:"environment_id"`
	StartsAt      string     `json:"starts_at"`
	EndsAt        string     `json:"ends_at"`
}

// CreateFreezeWindow handles POST /projects/:id/freeze-windows.
func (h *Handler) CreateFreezeWindow(c *gin.Context) {
	projectID, ok := parseProjectID(c)
	if !ok {
		return
	}
	if !canModerate(c) {
		h.recordAudit(c, projectID, audit.Entry{
			Action: "delivery.freeze_window.created", TargetType: "freeze_window", TargetID: projectID.String(),
			Result: "denied", Reason: "only project owners or maintainers can create freeze windows",
		})
		apiError(c, http.StatusForbidden, "FORBIDDEN", "Only a project owner or maintainer can create a freeze window")
		return
	}
	var req freezeWindowRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		apiError(c, http.StatusBadRequest, "INVALID_REQUEST", "Request body is not valid JSON")
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	if req.Name == "" || len(req.Name) > 255 {
		apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", "A freeze window name of at most 255 characters is required")
		return
	}
	req.Reason = strings.TrimSpace(req.Reason)
	if req.Reason == "" || len(req.Reason) > 2000 {
		apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", "A freeze reason of at most 2000 characters is required")
		return
	}
	startsAt, err := time.Parse(time.RFC3339, strings.TrimSpace(req.StartsAt))
	if err != nil {
		apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", "starts_at must be an RFC3339 timestamp")
		return
	}
	endsAt, err := time.Parse(time.RFC3339, strings.TrimSpace(req.EndsAt))
	if err != nil {
		apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", "ends_at must be an RFC3339 timestamp")
		return
	}
	if !endsAt.After(startsAt) {
		apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", "ends_at must be after starts_at")
		return
	}
	ctx := c.Request.Context()
	if req.EnvironmentID != nil {
		if _, err := h.loadEnvironmentForDelivery(ctx, projectID, *req.EnvironmentID); errors.Is(err, pgx.ErrNoRows) {
			apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", "Environment does not belong to this project")
			return
		} else if err != nil {
			apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to load environment")
			return
		}
	}
	var window FreezeWindow
	err = h.store.DB().QueryRow(ctx, `
		INSERT INTO deployment_freeze_windows (project_id, environment_id, name, reason, starts_at, ends_at, created_by)
		VALUES ($1,$2,$3,$4,$5,$6,$7)
		RETURNING id, project_id, environment_id, name, reason, starts_at, ends_at, created_by, created_at, updated_at`,
		projectID, req.EnvironmentID, req.Name, req.Reason, startsAt.UTC(), endsAt.UTC(), actorID(c)).
		Scan(&window.ID, &window.ProjectID, &window.EnvironmentID, &window.Name, &window.Reason,
			&window.StartsAt, &window.EndsAt, &window.CreatedBy, &window.CreatedAt, &window.UpdatedAt)
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to create freeze window")
		return
	}
	h.recordActivity(ctx, projectID, actorID(c), "freeze_window", &window.ID, "created",
		"Created freeze window "+window.Name, map[string]any{"starts_at": window.StartsAt, "ends_at": window.EndsAt, "environment_id": req.EnvironmentID, "reason": window.Reason})
	h.recordAudit(c, projectID, audit.Entry{
		Action: "delivery.freeze_window.created", TargetType: "freeze_window", TargetID: window.ID.String(),
		Result: "success", Reason: window.Reason, After: window,
	})
	c.JSON(http.StatusCreated, window)
}

// DeleteFreezeWindow handles DELETE /projects/:id/freeze-windows/:windowId.
func (h *Handler) DeleteFreezeWindow(c *gin.Context) {
	projectID, ok := parseProjectID(c)
	if !ok {
		return
	}
	windowID, ok := parseParamID(c, "windowId")
	if !ok {
		return
	}
	if !canModerate(c) {
		h.recordAudit(c, projectID, audit.Entry{
			Action: "delivery.freeze_window.deleted", TargetType: "freeze_window", TargetID: windowID.String(),
			Result: "denied", Reason: "only project owners or maintainers can remove freeze windows",
		})
		apiError(c, http.StatusForbidden, "FORBIDDEN", "Only a project owner or maintainer can remove a freeze window")
		return
	}
	ctx := c.Request.Context()
	var before FreezeWindow
	err := h.store.DB().QueryRow(ctx, `
		SELECT id, project_id, environment_id, name, reason, starts_at, ends_at, created_by, created_at, updated_at
		FROM deployment_freeze_windows WHERE id=$1 AND project_id=$2`, windowID, projectID).
		Scan(&before.ID, &before.ProjectID, &before.EnvironmentID, &before.Name, &before.Reason,
			&before.StartsAt, &before.EndsAt, &before.CreatedBy, &before.CreatedAt, &before.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		apiError(c, http.StatusNotFound, "NOT_FOUND", "Freeze window not found")
		return
	}
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to load freeze window")
		return
	}
	if _, err := h.store.DB().Exec(ctx, `DELETE FROM deployment_freeze_windows WHERE id=$1 AND project_id=$2`, windowID, projectID); err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to remove freeze window")
		return
	}
	h.recordActivity(ctx, projectID, actorID(c), "freeze_window", &windowID, "deleted",
		"Removed freeze window "+before.Name, nil)
	h.recordAudit(c, projectID, audit.Entry{
		Action: "delivery.freeze_window.deleted", TargetType: "freeze_window", TargetID: windowID.String(),
		Result: "success", Before: before,
	})
	c.JSON(http.StatusOK, gin.H{"id": windowID})
}

type promotionRequest struct {
	TargetEnvironmentID uuid.UUID  `json:"target_environment_id"`
	SourceEnvironmentID *uuid.UUID `json:"source_environment_id"`
	BuildID             *uuid.UUID `json:"build_id"`
	ReleaseID           *uuid.UUID `json:"release_id"`
	Reason              string     `json:"reason"`
}

// CreatePromotion handles POST /projects/:id/promotions.
func (h *Handler) CreatePromotion(c *gin.Context) {
	projectID, ok := parseProjectID(c)
	if !ok {
		return
	}
	var req promotionRequest
	if err := c.ShouldBindJSON(&req); err != nil || req.TargetEnvironmentID == uuid.Nil {
		apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", "target_environment_id is required")
		return
	}
	req.Reason = strings.TrimSpace(req.Reason)
	if len(req.Reason) > 1000 {
		apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", "Promotion reason must be at most 1000 characters")
		return
	}
	if req.SourceEnvironmentID == nil && req.BuildID == nil {
		apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", "Select a source environment or a candidate build")
		return
	}
	if req.SourceEnvironmentID != nil && *req.SourceEnvironmentID == req.TargetEnvironmentID {
		apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", "Source and target environments must be different")
		return
	}
	ctx := c.Request.Context()
	targetEnv, err := h.loadEnvironmentForDelivery(ctx, projectID, req.TargetEnvironmentID)
	if errors.Is(err, pgx.ErrNoRows) {
		apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", "Target environment does not belong to this project")
		return
	}
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to load target environment")
		return
	}
	if targetEnv.Type == "production" && !canModerate(c) {
		h.recordAudit(c, projectID, audit.Entry{
			Action: "delivery.promotion.requested", TargetType: "promotion", TargetID: req.TargetEnvironmentID.String(),
			Result: "denied", Reason: "developers cannot promote to production",
		})
		metrics.Default().ObserveDeliveryPromotion("denied")
		apiError(c, http.StatusForbidden, "FORBIDDEN", "Only a project owner or maintainer can promote to production")
		return
	}
	actor, err := h.resolveActorProfile(ctx, c)
	if errors.Is(err, errNoActorIdentity) {
		apiError(c, http.StatusUnauthorized, "UNAUTHORIZED", "Requester identity could not be resolved")
		return
	}
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to resolve requester identity")
		return
	}

	var sourceEnv *Environment
	var sourceDeployment *Deployment
	if req.SourceEnvironmentID != nil {
		loaded, loadErr := h.loadEnvironmentForDelivery(ctx, projectID, *req.SourceEnvironmentID)
		if errors.Is(loadErr, pgx.ErrNoRows) {
			apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", "Source environment does not belong to this project")
			return
		}
		if loadErr != nil {
			apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to load source environment")
			return
		}
		sourceEnv = &loaded
		deployment, depErr := h.latestEnvironmentDeployment(ctx, projectID, *req.SourceEnvironmentID)
		if depErr != nil && !errors.Is(depErr, pgx.ErrNoRows) {
			apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to load source deployment")
			return
		}
		if depErr == nil {
			sourceDeployment = deployment
		}
	}
	var candidateBuild *Build
	candidateBuildID := req.BuildID
	if candidateBuildID == nil && sourceDeployment != nil {
		candidateBuildID = sourceDeployment.BuildID
	}
	if candidateBuildID != nil {
		build, buildErr := h.loadBuildForDelivery(ctx, projectID, *candidateBuildID)
		if buildErr != nil && !errors.Is(buildErr, pgx.ErrNoRows) {
			apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to load candidate build")
			return
		}
		if buildErr == nil {
			candidateBuild = build
		}
	}
	if sourceDeployment == nil && candidateBuild == nil {
		apiError(c, http.StatusUnprocessableEntity, "NO_SOURCE_DEPLOYMENT", "The source environment has no deployment with a candidate build")
		return
	}
	releaseID := req.ReleaseID
	if releaseID == nil && sourceDeployment != nil {
		releaseID = sourceDeployment.ReleaseID
	}
	releaseLabel := ""
	if releaseID != nil {
		label, labelErr := h.loadReleaseLabel(ctx, projectID, *releaseID)
		if errors.Is(labelErr, pgx.ErrNoRows) {
			apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", "Release does not belong to this project")
			return
		}
		if labelErr != nil {
			apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to load release")
			return
		}
		releaseLabel = label
	}
	current, err := h.latestEnvironmentDeployment(ctx, projectID, targetEnv.ID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to load current deployment")
		return
	}
	candidateVersion := ""
	candidateRevision := ""
	if candidateBuild != nil {
		candidateRevision = strings.TrimSpace(candidateBuild.CommitSHA)
		candidateVersion = shortenRevision(candidateRevision)
		if candidateVersion == "" {
			candidateVersion = firstNonEmptyText(strings.TrimSpace(candidateBuild.Number), "build-"+candidateBuild.ID.String()[:8])
		}
	}
	candidateImages := []string{}
	if sourceDeployment != nil && (req.BuildID == nil ||
		(sourceDeployment.BuildID != nil && candidateBuild != nil && *sourceDeployment.BuildID == candidateBuild.ID)) {
		candidateImages = sourceDeployment.Images
	}
	diff := computePromotionVersionDiff(current, candidateVersion, candidateRevision, releaseID, candidateImages)
	windows, err := h.loadFreezeWindows(ctx, projectID)
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to load freeze windows")
		return
	}
	active := activeFreezeWindows(windows, targetEnv.ID, time.Now().UTC())
	checks, freezeBlocked, freezeIDs := evaluatePromotionChecks(promotionPolicyInput{
		TargetEnvironment: targetEnv, Current: current, Build: candidateBuild,
		ReleaseID: releaseID, ReleaseLabel: releaseLabel, Diff: diff,
		RequiredApprovals: targetEnv.RequiredApprovals, ApproverRoles: targetEnv.ApproverRoles,
		AllowSelfApproval: targetEnv.AllowSelfApproval, RequestedBy: &actor.ID,
		ActiveFreeze: active,
	})
	for _, code := range []struct{ check, code, message string }{
		{"build_ready", "BUILD_NOT_READY", "The candidate build is not successful"},
		{"version_change", "NO_VERSION_CHANGE", "The candidate is already deployed in the target environment"},
		{"release_context", "RELEASE_REQUIRED", "A production promotion requires an attached release"},
	} {
		if !policyCheckPassed(checks, code.check) {
			detail := code.message
			for _, check := range checks {
				if check.Key == code.check {
					detail = check.Detail
				}
			}
			h.recordAudit(c, projectID, audit.Entry{
				Action: "delivery.promotion.requested", TargetType: "promotion", TargetID: targetEnv.ID.String(),
				Result: "denied", Reason: detail, After: map[string]any{
					"target_environment_id": targetEnv.ID, "policy_checks": checks, "version_diff": diff,
				},
			})
			metrics.Default().ObserveDeliveryPromotion("denied")
			c.JSON(http.StatusUnprocessableEntity, gin.H{
				"error": errorBody{Code: code.code, Message: detail}, "details": []string{detail},
				"version_diff": diff, "policy_checks": checks,
			})
			return
		}
	}
	status := "pending_approval"
	outcome := fmt.Sprintf("Awaiting %d approval(s) from %s", targetEnv.RequiredApprovals, strings.Join(targetEnv.ApproverRoles, ", "))
	if freezeBlocked {
		status = "blocked"
		outcome = "Blocked by active freeze window; grant an audited exception to continue"
	} else if policyCheckPassed(checks, "approval_quorum") {
		status = "approved"
		outcome = "All policy checks passed; ready to execute"
	}
	role := auth.ProjectRoleFrom(c)
	var buildIDValue *uuid.UUID
	if candidateBuild != nil {
		buildIDValue = &candidateBuild.ID
	}
	var sourceEnvValue, sourceDeployValue, currentDeployValue *uuid.UUID
	if sourceEnv != nil {
		sourceEnvValue = &sourceEnv.ID
	}
	if sourceDeployment != nil {
		sourceDeployValue = &sourceDeployment.ID
	}
	if current != nil {
		currentDeployValue = &current.ID
	}
	diffJSON, _ := json.Marshal(diff)
	checksJSON, _ := json.Marshal(checks)
	rolesJSON, _ := json.Marshal(targetEnv.ApproverRoles)
	windowIDsJSON, _ := json.Marshal(freezeIDs)
	currentVersion, currentRevision := "", ""
	if current != nil {
		currentVersion = current.Version
		currentRevision = current.ArgoRevision
	}
	var promotionID uuid.UUID
	err = h.store.DB().QueryRow(ctx, `
		INSERT INTO delivery_promotions (
			project_id, target_environment_id, source_environment_id, source_deployment_id,
			current_deployment_id, release_id, build_id, requested_by, requested_by_name,
			requested_by_role, reason, candidate_version, candidate_revision, current_version,
			current_revision, version_diff, policy_checks, status, required_approvals,
			approver_roles, allow_self_approval, freeze_blocked, freeze_window_ids, outcome
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16::jsonb,$17::jsonb,
			$18,$19,$20::jsonb,$21,$22,$23::jsonb,$24)
		RETURNING id`,
		projectID, targetEnv.ID, sourceEnvValue, sourceDeployValue, currentDeployValue,
		releaseID, buildIDValue, actor.ID, displayActor(actor), role, req.Reason,
		candidateVersion, candidateRevision, currentVersion, currentRevision, diffJSON,
		checksJSON, status, targetEnv.RequiredApprovals, rolesJSON, targetEnv.AllowSelfApproval,
		freezeBlocked, windowIDsJSON, outcome).Scan(&promotionID)
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to create promotion")
		return
	}
	promotion, err := h.loadPromotion(ctx, projectID, promotionID)
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to load promotion")
		return
	}
	h.recordActivity(ctx, projectID, &actor.ID, "promotion", &promotion.ID, "requested",
		fmt.Sprintf("Requested promotion of %s to %s (%s)", candidateVersion, targetEnv.Name, status),
		map[string]any{"status": status, "target_environment_id": targetEnv.ID, "build_id": buildIDValue, "freeze_blocked": freezeBlocked})
	h.recordAudit(c, projectID, audit.Entry{
		Action: "delivery.promotion.requested", TargetType: "promotion", TargetID: promotion.ID.String(),
		Result: "success", Reason: req.Reason, After: map[string]any{
			"promotion_id": promotion.ID, "target_environment_id": targetEnv.ID,
			"source_environment_id": sourceEnvValue, "build_id": buildIDValue,
			"candidate_version": candidateVersion, "candidate_revision": candidateRevision,
			"status": status, "freeze_blocked": freezeBlocked, "freeze_window_ids": freezeIDs,
			"version_diff": diff, "policy_checks": checks, "requested_by": actor.Username,
			"requested_by_role": role,
		},
	})
	metrics.Default().ObserveDeliveryPromotion("requested")
	c.JSON(http.StatusCreated, promotion)
}

type promotionApprovalRequest struct {
	Decision string `json:"decision"`
	Comment  string `json:"comment"`
}

// ApprovePromotion handles POST /projects/:id/promotions/:promotionId/approvals.
func (h *Handler) ApprovePromotion(c *gin.Context) {
	projectID, ok := parseProjectID(c)
	if !ok {
		return
	}
	promotionID, ok := parseParamID(c, "promotionId")
	if !ok {
		return
	}
	ctx := c.Request.Context()
	promotion, err := h.loadPromotion(ctx, projectID, promotionID)
	if errors.Is(err, pgx.ErrNoRows) {
		apiError(c, http.StatusNotFound, "NOT_FOUND", "Promotion not found")
		return
	}
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to load promotion")
		return
	}
	var req promotionApprovalRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		apiError(c, http.StatusBadRequest, "INVALID_REQUEST", "Request body is not valid JSON")
		return
	}
	req.Decision = strings.ToLower(strings.TrimSpace(req.Decision))
	if req.Decision == "" {
		req.Decision = "approved"
	}
	if req.Decision != "approved" && req.Decision != "rejected" {
		apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", "decision must be approved or rejected")
		return
	}
	req.Comment = strings.TrimSpace(req.Comment)
	if len(req.Comment) > 2000 {
		apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", "Approval comment must be at most 2000 characters")
		return
	}
	targetEnv, err := h.loadEnvironmentForDelivery(ctx, projectID, promotion.TargetEnvironmentID)
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to load target environment")
		return
	}
	windows, err := h.loadFreezeWindows(ctx, projectID)
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to load freeze windows")
		return
	}
	checks, freezeBlocked, ids, err := h.evaluatePromotionState(ctx, &promotion, targetEnv, windows)
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to evaluate promotion policy")
		return
	}
	previousStatus := promotion.Status
	nextStatus := deliveryPromotionStatus(promotion.Status, checks, freezeBlocked)
	outcome := promotionTransitionOutcome(previousStatus, nextStatus, &promotion)
	if nextStatus != previousStatus || outcome != "" || freezeBlocked || len(ids) > 0 {
		if err := h.savePromotionEvaluation(ctx, &promotion, checks, nextStatus, freezeBlocked, ids, outcome); err != nil {
			apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to refresh promotion policy")
			return
		}
	}
	actor, err := h.resolveActorProfile(ctx, c)
	if errors.Is(err, errNoActorIdentity) {
		apiError(c, http.StatusUnauthorized, "UNAUTHORIZED", "Approver identity could not be resolved")
		return
	}
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to resolve approver identity")
		return
	}
	role := strings.ToLower(strings.TrimSpace(auth.ProjectRoleFrom(c)))
	allowedRole := false
	for _, allowed := range promotion.ApproverRoles {
		if strings.EqualFold(allowed, role) {
			allowedRole = true
			break
		}
	}
	if !allowedRole {
		h.recordAudit(c, projectID, audit.Entry{
			Action: "delivery.promotion.approval", TargetType: "promotion", TargetID: promotionID.String(),
			Result: "denied", Reason: "approver role is not allowed by the promotion policy",
			After: map[string]any{"actor": actor.Username, "role": role, "allowed_roles": promotion.ApproverRoles},
		})
		metrics.Default().ObserveDeliveryPromotion("denied")
		apiError(c, http.StatusForbidden, "APPROVER_ROLE_NOT_ALLOWED", "Your project role cannot approve this promotion")
		return
	}
	if req.Decision == "approved" && !promotion.AllowSelfApproval &&
		promotion.RequestedBy != nil && *promotion.RequestedBy == actor.ID {
		h.recordAudit(c, projectID, audit.Entry{
			Action: "delivery.promotion.approval", TargetType: "promotion", TargetID: promotionID.String(),
			Result: "denied", Reason: "self approval is forbidden",
			After: map[string]any{"actor": actor.Username, "role": role, "decision": req.Decision},
		})
		metrics.Default().ObserveDeliveryPromotion("denied")
		apiError(c, http.StatusForbidden, "SELF_APPROVAL_FORBIDDEN", "Promotion requesters cannot approve their own promotion when self-approval is disabled")
		return
	}
	if nextStatus == "blocked" {
		h.recordAudit(c, projectID, audit.Entry{
			Action: "delivery.promotion.approval", TargetType: "promotion", TargetID: promotionID.String(),
			Result: "denied", Reason: "promotion is blocked by an active freeze window",
			After: map[string]any{"status": nextStatus, "freeze_window_ids": ids},
		})
		metrics.Default().ObserveDeliveryPromotion("denied")
		c.JSON(http.StatusConflict, gin.H{
			"error":     errorBody{Code: "FREEZE_WINDOW_ACTIVE", Message: "Promotion is blocked by an active freeze window"},
			"promotion": promotion,
		})
		return
	}
	if nextStatus != "pending_approval" {
		code := "INVALID_PROMOTION_STATE"
		message := "Promotion is not awaiting approvals"
		if nextStatus == "approved" {
			code = "PROMOTION_ALREADY_APPROVED"
			message = "Promotion already has the required approvals"
		}
		h.recordAudit(c, projectID, audit.Entry{
			Action: "delivery.promotion.approval", TargetType: "promotion", TargetID: promotionID.String(),
			Result: "denied", Reason: message, After: map[string]any{"status": nextStatus, "decision": req.Decision},
		})
		metrics.Default().ObserveDeliveryPromotion("denied")
		c.JSON(http.StatusConflict, gin.H{
			"error": errorBody{Code: code, Message: message}, "promotion": promotion,
		})
		return
	}
	var duplicate bool
	if err := h.store.DB().QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM delivery_promotion_approvals WHERE promotion_id=$1 AND approver_id=$2)`,
		promotionID, actor.ID).Scan(&duplicate); err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to check existing approvals")
		return
	}
	if duplicate {
		h.recordAudit(c, projectID, audit.Entry{
			Action: "delivery.promotion.approval", TargetType: "promotion", TargetID: promotionID.String(),
			Result: "denied", Reason: "duplicate approval by the same identity",
			After: map[string]any{"actor": actor.Username, "role": role},
		})
		metrics.Default().ObserveDeliveryPromotion("denied")
		apiError(c, http.StatusConflict, "DUPLICATE_APPROVAL", "You already recorded a decision on this promotion")
		return
	}
	approval := PromotionApproval{
		ProjectID: projectID, PromotionID: promotionID, ApproverID: &actor.ID,
		ApproverName: displayActor(actor), ApproverRole: role, Decision: req.Decision, Comment: req.Comment,
	}
	err = h.store.DB().QueryRow(ctx, `
		INSERT INTO delivery_promotion_approvals (project_id, promotion_id, approver_id, approver_name, approver_role, decision, comment)
		VALUES ($1,$2,$3,$4,$5,$6,$7)
		RETURNING id, created_at`,
		projectID, promotionID, actor.ID, approval.ApproverName, role, req.Decision, req.Comment).
		Scan(&approval.ID, &approval.CreatedAt)
	if err != nil {
		if pgErrCode(err) == "23505" {
			apiError(c, http.StatusConflict, "DUPLICATE_APPROVAL", "You already recorded a decision on this promotion")
			return
		}
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to record approval")
		return
	}
	promotion.Approvals = append(promotion.Approvals, approval)
	if req.Decision == "rejected" {
		reason := req.Comment
		if reason == "" {
			reason = "Rejected by " + displayActor(actor)
		} else {
			reason = "Rejected by " + displayActor(actor) + ": " + reason
		}
		if _, err := h.store.DB().Exec(ctx, `
			UPDATE delivery_promotions SET status='rejected', outcome=$3, updated_at=NOW()
			WHERE id=$1 AND project_id=$2`, promotionID, projectID, reason); err != nil {
			apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to reject promotion")
			return
		}
		h.recordActivity(ctx, projectID, &actor.ID, "promotion", &promotionID, "rejected",
			"Rejected promotion: "+reason, map[string]any{"approval_id": approval.ID, "role": role})
		h.recordAudit(c, projectID, audit.Entry{
			Action: "delivery.promotion.rejected", TargetType: "promotion", TargetID: promotionID.String(),
			Result: "success", Reason: req.Comment, After: map[string]any{
				"approval_id": approval.ID, "approver": actor.Username, "approver_name": approval.ApproverName,
				"approver_role": role, "decision": "rejected", "comment": req.Comment,
			},
		})
		metrics.Default().ObserveDeliveryPromotion("rejected")
	} else {
		checks, freezeBlocked, ids, err = h.evaluatePromotionState(ctx, &promotion, targetEnv, windows)
		if err != nil {
			apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to evaluate promotion policy")
			return
		}
		valid, _ := validApprovalCount(promotion.RequiredApprovals, promotion.ApproverRoles,
			promotion.AllowSelfApproval, promotion.RequestedBy, promotion.Approvals)
		newStatus := deliveryPromotionStatus("pending_approval", checks, freezeBlocked)
		newOutcome := fmt.Sprintf("%d of %d required approvals recorded", valid, promotion.RequiredApprovals)
		if newStatus == "approved" {
			newOutcome = fmt.Sprintf("Approval quorum satisfied (%d of %d required approvals)", valid, promotion.RequiredApprovals)
		}
		if err := h.savePromotionEvaluation(ctx, &promotion, checks, newStatus, freezeBlocked, ids, newOutcome); err != nil {
			apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to update promotion approvals")
			return
		}
		h.recordActivity(ctx, projectID, &actor.ID, "promotion", &promotionID, "approved",
			fmt.Sprintf("%s approved promotion (%d/%d required)", approval.ApproverName, valid, promotion.RequiredApprovals),
			map[string]any{"approval_id": approval.ID, "role": role, "status": newStatus,
				"approval_count": valid, "required_approvals": promotion.RequiredApprovals})
		h.recordAudit(c, projectID, audit.Entry{
			Action: "delivery.promotion.approved", TargetType: "promotion", TargetID: promotionID.String(),
			Result: "success", After: map[string]any{
				"approval_id": approval.ID, "approver": actor.Username, "approver_name": approval.ApproverName,
				"approver_role": role, "decision": "approved", "comment": req.Comment,
				"approval_count": valid, "required_approvals": promotion.RequiredApprovals, "status": newStatus,
			},
		})
		metrics.Default().ObserveDeliveryPromotion("approved")
	}
	updated, err := h.loadPromotion(ctx, projectID, promotionID)
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to load promotion")
		return
	}
	c.JSON(http.StatusCreated, updated)
}

type promotionFreezeExceptionRequest struct {
	Reason string `json:"reason"`
}

// CreatePromotionFreezeException handles POST
// /projects/:id/promotions/:promotionId/freeze-exception.
func (h *Handler) CreatePromotionFreezeException(c *gin.Context) {
	projectID, ok := parseProjectID(c)
	if !ok {
		return
	}
	promotionID, ok := parseParamID(c, "promotionId")
	if !ok {
		return
	}
	ctx := c.Request.Context()
	promotion, err := h.loadPromotion(ctx, projectID, promotionID)
	if errors.Is(err, pgx.ErrNoRows) {
		apiError(c, http.StatusNotFound, "NOT_FOUND", "Promotion not found")
		return
	}
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to load promotion")
		return
	}
	if !canModerate(c) {
		h.recordAudit(c, projectID, audit.Entry{
			Action: "delivery.promotion.freeze_exception", TargetType: "promotion", TargetID: promotionID.String(),
			Result: "denied", Reason: "only project owners or maintainers can grant freeze exceptions",
		})
		metrics.Default().ObserveDeliveryPromotion("denied")
		apiError(c, http.StatusForbidden, "FORBIDDEN", "Only a project owner or maintainer can grant a freeze exception")
		return
	}
	switch promotion.Status {
	case "completed", "failed", "rejected", "executing":
		apiError(c, http.StatusConflict, "INVALID_PROMOTION_STATE", "Freeze exceptions apply only to promotions that are not executing or finished")
		return
	}
	var req promotionFreezeExceptionRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		apiError(c, http.StatusBadRequest, "INVALID_REQUEST", "Request body is not valid JSON")
		return
	}
	req.Reason = strings.TrimSpace(req.Reason)
	if req.Reason == "" || len(req.Reason) > 2000 {
		apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", "A freeze exception reason of at most 2000 characters is required")
		return
	}
	actor, err := h.resolveActorProfile(ctx, c)
	if errors.Is(err, errNoActorIdentity) {
		apiError(c, http.StatusUnauthorized, "UNAUTHORIZED", "Approver identity could not be resolved")
		return
	}
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to resolve approver identity")
		return
	}
	targetEnv, err := h.loadEnvironmentForDelivery(ctx, projectID, promotion.TargetEnvironmentID)
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to load target environment")
		return
	}
	windows, err := h.loadFreezeWindows(ctx, projectID)
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to load freeze windows")
		return
	}
	active := activeFreezeWindows(windows, targetEnv.ID, time.Now().UTC())
	if len(active) == 0 {
		checks, freezeBlocked, ids, evalErr := h.evaluatePromotionState(ctx, &promotion, targetEnv, windows)
		if evalErr == nil {
			next := deliveryPromotionStatus(promotion.Status, checks, freezeBlocked)
			_ = h.savePromotionEvaluation(ctx, &promotion, checks, next, freezeBlocked, ids, promotionTransitionOutcome(promotion.Status, next, &promotion))
		}
		h.recordAudit(c, projectID, audit.Entry{
			Action: "delivery.promotion.freeze_exception", TargetType: "promotion", TargetID: promotionID.String(),
			Result: "denied", Reason: "no active freeze window covers the target environment",
		})
		metrics.Default().ObserveDeliveryPromotion("denied")
		c.JSON(http.StatusConflict, gin.H{
			"error":     errorBody{Code: "FREEZE_WINDOW_NOT_ACTIVE", Message: "No active freeze window covers the target environment"},
			"promotion": promotion,
		})
		return
	}
	windowIDs := freezeWindowIDs(active)
	windowIDsJSON, _ := json.Marshal(windowIDs)
	exception := PromotionFreezeException{
		ProjectID: projectID, PromotionID: promotionID, Reason: req.Reason,
		GrantedBy: &actor.ID, GrantedByName: displayActor(actor),
	}
	err = h.store.DB().QueryRow(ctx, `
		INSERT INTO delivery_promotion_freeze_exceptions (project_id, promotion_id, window_ids, reason, granted_by, granted_by_name)
		VALUES ($1,$2,$3::jsonb,$4,$5,$6)
		RETURNING id, created_at`,
		projectID, promotionID, windowIDsJSON, req.Reason, actor.ID, exception.GrantedByName).
		Scan(&exception.ID, &exception.CreatedAt)
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to record freeze exception")
		return
	}
	exception.WindowIDs = windowIDs
	promotion.FreezeException = &exception
	checks, freezeBlocked, ids, err := h.evaluatePromotionState(ctx, &promotion, targetEnv, windows)
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to evaluate promotion policy")
		return
	}
	previousStatus := promotion.Status
	nextStatus := deliveryPromotionStatus(promotion.Status, checks, freezeBlocked)
	outcome := "Freeze exception granted; awaiting required approvals"
	if nextStatus == "approved" {
		outcome = "Freeze exception granted; ready to execute"
	}
	if err := h.savePromotionEvaluation(ctx, &promotion, checks, nextStatus, freezeBlocked, ids, outcome); err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to update promotion")
		return
	}
	h.recordActivity(ctx, projectID, &actor.ID, "promotion", &promotionID, "freeze_exception",
		fmt.Sprintf("%s granted a freeze exception for promotion: %s", exception.GrantedByName, req.Reason),
		map[string]any{"exception_id": exception.ID, "window_ids": windowIDs, "reason": req.Reason, "status": nextStatus})
	h.recordAudit(c, projectID, audit.Entry{
		Action: "delivery.promotion.freeze_exception", TargetType: "promotion", TargetID: promotionID.String(),
		Result: "success", Reason: req.Reason, Before: map[string]any{
			"status": previousStatus, "freeze_blocked": true, "freeze_window_ids": windowIDs,
		}, After: map[string]any{
			"exception_id": exception.ID, "window_ids": windowIDs, "status": nextStatus,
			"granted_by": actor.Username, "granted_by_name": exception.GrantedByName,
		},
	})
	metrics.Default().ObserveDeliveryPromotion("freeze_exception")
	updated, err := h.loadPromotion(ctx, projectID, promotionID)
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to load promotion")
		return
	}
	c.JSON(http.StatusOK, updated)
}

// ExecutePromotion handles POST /projects/:id/promotions/:promotionId/execute.
// It records the start of the operation; Argo CD remains the deployment writer
// and the reconciler settles the outcome from the observed Application state.
func (h *Handler) ExecutePromotion(c *gin.Context) {
	projectID, ok := parseProjectID(c)
	if !ok {
		return
	}
	promotionID, ok := parseParamID(c, "promotionId")
	if !ok {
		return
	}
	ctx := c.Request.Context()
	promotion, err := h.loadPromotion(ctx, projectID, promotionID)
	if errors.Is(err, pgx.ErrNoRows) {
		apiError(c, http.StatusNotFound, "NOT_FOUND", "Promotion not found")
		return
	}
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to load promotion")
		return
	}
	targetEnv, err := h.loadEnvironmentForDelivery(ctx, projectID, promotion.TargetEnvironmentID)
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to load target environment")
		return
	}
	if targetEnv.Type == "production" && !canModerate(c) {
		h.recordAudit(c, projectID, audit.Entry{
			Action: "delivery.promotion.executed", TargetType: "promotion", TargetID: promotionID.String(),
			Result: "denied", Reason: "developers cannot execute promotions to production",
		})
		metrics.Default().ObserveDeliveryPromotion("denied")
		apiError(c, http.StatusForbidden, "FORBIDDEN", "Only a project owner or maintainer can promote to production")
		return
	}
	actor, err := h.resolveActorProfile(ctx, c)
	if errors.Is(err, errNoActorIdentity) {
		apiError(c, http.StatusUnauthorized, "UNAUTHORIZED", "Requester identity could not be resolved")
		return
	}
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to resolve requester identity")
		return
	}
	environmentState, err := h.deliveryEnvironmentState(ctx, targetEnv)
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to load environment state")
		return
	}
	switch promotion.Status {
	case "executing", "completed", "failed", "rejected":
		h.recordAudit(c, projectID, audit.Entry{
			Action: "delivery.promotion.executed", TargetType: "promotion", TargetID: promotionID.String(),
			Result: "denied", Reason: "promotion is not in an executable state",
			After: map[string]any{"status": promotion.Status},
		})
		metrics.Default().ObserveDeliveryPromotion("denied")
		c.JSON(http.StatusConflict, gin.H{
			"error":     errorBody{Code: "INVALID_PROMOTION_STATE", Message: "Promotion is not in an executable state"},
			"promotion": promotion, "environment_state": environmentState,
		})
		return
	}
	windows, err := h.loadFreezeWindows(ctx, projectID)
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to load freeze windows")
		return
	}
	checks, freezeBlocked, ids, err := h.evaluatePromotionState(ctx, &promotion, targetEnv, windows)
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to evaluate promotion policy")
		return
	}
	previousStatus := promotion.Status
	nextStatus := deliveryPromotionStatus(promotion.Status, checks, freezeBlocked)
	outcome := promotionTransitionOutcome(previousStatus, nextStatus, &promotion)
	if err := h.savePromotionEvaluation(ctx, &promotion, checks, nextStatus, freezeBlocked, ids, outcome); err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to refresh promotion policy")
		return
	}
	if nextStatus == "blocked" {
		h.recordAudit(c, projectID, audit.Entry{
			Action: "delivery.promotion.executed", TargetType: "promotion", TargetID: promotionID.String(),
			Result: "denied", Reason: "promotion is blocked by an active freeze window",
			After: map[string]any{"status": nextStatus, "freeze_window_ids": ids, "policy_checks": checks},
		})
		metrics.Default().ObserveDeliveryPromotion("denied")
		c.JSON(http.StatusConflict, gin.H{
			"error":     errorBody{Code: "FREEZE_WINDOW_ACTIVE", Message: "Promotion is blocked by an active freeze window; grant an audited exception first"},
			"promotion": promotion, "environment_state": environmentState,
		})
		return
	}
	if nextStatus == "pending_approval" {
		h.recordAudit(c, projectID, audit.Entry{
			Action: "delivery.promotion.executed", TargetType: "promotion", TargetID: promotionID.String(),
			Result: "denied", Reason: "required approvals are not satisfied",
			After: map[string]any{"status": nextStatus, "required_approvals": promotion.RequiredApprovals},
		})
		metrics.Default().ObserveDeliveryPromotion("denied")
		c.JSON(http.StatusConflict, gin.H{
			"error":     errorBody{Code: "APPROVALS_REQUIRED", Message: "Promotion requires additional approvals before execution"},
			"promotion": promotion, "environment_state": environmentState,
		})
		return
	}
	if failedCheck := firstFailedBlockingCheck(checks); failedCheck != nil {
		failure := fmt.Sprintf("Policy check failed: %s: %s", failedCheck.Label, failedCheck.Detail)
		if err := h.savePromotionEvaluation(ctx, &promotion, checks, "failed", freezeBlocked, ids, failure); err != nil {
			apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to record promotion failure")
			return
		}
		h.recordActivity(ctx, projectID, &actor.ID, "promotion", &promotionID, "failed", failure, map[string]any{"checks": checks})
		h.recordAudit(c, projectID, audit.Entry{
			Action: "delivery.promotion.failed", TargetType: "promotion", TargetID: promotionID.String(),
			Result: "failure", Reason: failure, After: map[string]any{"status": "failed", "policy_checks": checks},
		})
		metrics.Default().ObserveDeliveryPromotion("failed")
		updated, _ := h.loadPromotion(ctx, projectID, promotionID)
		c.JSON(http.StatusUnprocessableEntity, gin.H{
			"error":     errorBody{Code: "PROMOTION_POLICY_FAILED", Message: failure},
			"promotion": updated, "environment_state": environmentState,
		})
		return
	}
	var anotherExecuting bool
	if err := h.store.DB().QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM delivery_promotions
		WHERE project_id=$1 AND target_environment_id=$2 AND status='executing' AND id<>$3)`,
		projectID, targetEnv.ID, promotionID).Scan(&anotherExecuting); err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to check executing promotions")
		return
	}
	if anotherExecuting {
		h.recordAudit(c, projectID, audit.Entry{
			Action: "delivery.promotion.executed", TargetType: "promotion", TargetID: promotionID.String(),
			Result: "denied", Reason: "another promotion is already executing for the target environment",
		})
		metrics.Default().ObserveDeliveryPromotion("denied")
		c.JSON(http.StatusConflict, gin.H{
			"error":     errorBody{Code: "PROMOTION_IN_PROGRESS", Message: "Another promotion is already executing for this environment"},
			"promotion": promotion, "environment_state": environmentState,
		})
		return
	}
	checksJSON, _ := json.Marshal(checks)
	idsJSON, _ := json.Marshal(ids)
	executingOutcome := fmt.Sprintf("Waiting for Argo CD to observe %s (%s) in %s",
		firstNonEmptyText(promotion.CandidateVersion, "candidate"),
		firstNonEmptyText(shortRevisionOrNone(promotion.CandidateRevision), "unknown revision"), targetEnv.Name)
	if _, err := h.store.DB().Exec(ctx, `
		UPDATE delivery_promotions
		SET status='executing', policy_checks=$3::jsonb, freeze_blocked=$4, freeze_window_ids=$5::jsonb,
		    outcome=$6, executed_by=$7, executed_at=COALESCE(executed_at, NOW()), updated_at=NOW()
		WHERE id=$1 AND project_id=$2`,
		promotionID, projectID, checksJSON, freezeBlocked, idsJSON, executingOutcome, actor.ID); err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to start promotion")
		return
	}
	h.recordActivity(ctx, projectID, &actor.ID, "promotion", &promotionID, "executing",
		fmt.Sprintf("Started promotion of %s to %s; waiting for Argo CD", promotion.CandidateVersion, targetEnv.Name),
		map[string]any{"status": "executing", "target_environment_id": targetEnv.ID,
			"candidate_revision": promotion.CandidateRevision, "build_id": promotion.BuildID,
			"environment_state": environmentState})
	h.recordAudit(c, projectID, audit.Entry{
		Action: "delivery.promotion.executed", TargetType: "promotion", TargetID: promotionID.String(),
		Result: "success", Before: map[string]any{"status": previousStatus}, After: map[string]any{
			"status": "executing", "target_environment_id": targetEnv.ID,
			"candidate_version": promotion.CandidateVersion, "candidate_revision": promotion.CandidateRevision,
			"build_id": promotion.BuildID, "executed_by": actor.Username, "policy_checks": checks,
			"environment_state": environmentState,
		},
	})
	metrics.Default().ObserveDeliveryPromotion("executed")
	updated, err := h.loadPromotion(ctx, projectID, promotionID)
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to load promotion")
		return
	}
	c.JSON(http.StatusAccepted, gin.H{"promotion": updated, "environment_state": environmentState})
}

type deploymentRollbackRequest struct {
	Reason             string     `json:"reason"`
	TargetDeploymentID *uuid.UUID `json:"target_deployment_id"`
}

func sameDeploymentRevision(left, right Deployment) bool {
	if left.ArgoRevision != "" && right.ArgoRevision != "" && revisionMatches(left.ArgoRevision, right.ArgoRevision) {
		return true
	}
	if left.BuildID != nil && right.BuildID != nil && *left.BuildID == *right.BuildID {
		return true
	}
	return left.ArgoRevision == "" && right.ArgoRevision == "" && left.Version != "" && left.Version == right.Version
}

func (h *Handler) findRollbackTarget(ctx context.Context, current Deployment) (*Deployment, error) {
	rows, err := h.store.DB().Query(ctx, `
		SELECT `+deliveryDeploymentColumns+`
		FROM deployments WHERE project_id=$1 AND environment_id=$2 AND id<>$3 AND created_at < $4
		ORDER BY created_at DESC, id DESC`, current.ProjectID, current.EnvironmentID, current.ID, current.CreatedAt)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var fallback *Deployment
	for rows.Next() {
		candidate, err := scanDeliveryDeployment(rows)
		if err != nil {
			return nil, err
		}
		if sameDeploymentRevision(current, candidate) {
			continue
		}
		if current.PreviousDeploymentID != nil && candidate.ID == *current.PreviousDeploymentID {
			copy := candidate
			return &copy, nil
		}
		if fallback == nil {
			copy := candidate
			fallback = &copy
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return fallback, nil
}

// RollbackDeployment handles POST /projects/:id/deployments/:deploymentId/rollback.
// It records the governed rollback request with its impact and waits for Argo
// CD to observe the target revision; it never creates a synthetic deployment.
func (h *Handler) RollbackDeployment(c *gin.Context) {
	projectID, ok := parseProjectID(c)
	if !ok {
		return
	}
	deploymentID, ok := parseParamID(c, "deploymentId")
	if !ok {
		return
	}
	var req deploymentRollbackRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		apiError(c, http.StatusBadRequest, "INVALID_REQUEST", "Request body is not valid JSON")
		return
	}
	req.Reason = strings.TrimSpace(req.Reason)
	if req.Reason == "" || len(req.Reason) > 2000 {
		apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", "A rollback reason of at most 2000 characters is required")
		return
	}
	ctx := c.Request.Context()
	current, err := h.loadDeploymentForDelivery(ctx, projectID, deploymentID)
	if errors.Is(err, pgx.ErrNoRows) {
		apiError(c, http.StatusNotFound, "NOT_FOUND", "Deployment not found")
		return
	}
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to load deployment")
		return
	}
	env, err := h.loadEnvironmentForDelivery(ctx, projectID, current.EnvironmentID)
	if errors.Is(err, pgx.ErrNoRows) {
		apiError(c, http.StatusNotFound, "NOT_FOUND", "Environment not found")
		return
	}
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to load environment")
		return
	}
	actor, err := h.resolveActorProfile(ctx, c)
	if errors.Is(err, errNoActorIdentity) {
		apiError(c, http.StatusUnauthorized, "UNAUTHORIZED", "Requester identity could not be resolved")
		return
	}
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to resolve requester identity")
		return
	}
	environmentState, err := h.deliveryEnvironmentState(ctx, env)
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to load environment state")
		return
	}
	var target *Deployment
	if req.TargetDeploymentID != nil {
		loaded, targetErr := h.loadDeploymentForDelivery(ctx, projectID, *req.TargetDeploymentID)
		if errors.Is(targetErr, pgx.ErrNoRows) || (targetErr == nil && loaded.EnvironmentID != current.EnvironmentID) {
			apiError(c, http.StatusUnprocessableEntity, "INVALID_ROLLBACK_TARGET", "Rollback target must be a deployment in the same environment")
			return
		}
		if targetErr != nil {
			apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to load rollback target")
			return
		}
		if loaded.ID == current.ID || !loaded.CreatedAt.Before(current.CreatedAt) {
			h.recordAudit(c, projectID, audit.Entry{
				Action: "deployment.rollback.requested", TargetType: "deployment_rollback", TargetID: deploymentID.String(),
				Result: "denied", Reason: "rollback target is not an earlier deployment",
			})
			metrics.Default().ObserveDeliveryRollback("denied")
			apiError(c, http.StatusUnprocessableEntity, "INVALID_ROLLBACK_TARGET", "Rollback target must be an earlier deployment in the same environment")
			return
		}
		if sameDeploymentRevision(*current, *loaded) {
			h.recordAudit(c, projectID, audit.Entry{
				Action: "deployment.rollback.requested", TargetType: "deployment_rollback", TargetID: deploymentID.String(),
				Result: "denied", Reason: "rollback target already matches the current revision",
			})
			metrics.Default().ObserveDeliveryRollback("denied")
			apiError(c, http.StatusUnprocessableEntity, "NO_ROLLBACK_TARGET", "Rollback target already matches the current deployment revision")
			return
		}
		target = loaded
	} else {
		target, err = h.findRollbackTarget(ctx, *current)
		if err != nil {
			apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to resolve rollback target")
			return
		}
		if target == nil {
			h.recordAudit(c, projectID, audit.Entry{
				Action: "deployment.rollback.requested", TargetType: "deployment_rollback", TargetID: deploymentID.String(),
				Result: "denied", Reason: "no earlier deployment with a different revision is available",
			})
			metrics.Default().ObserveDeliveryRollback("denied")
			apiError(c, http.StatusUnprocessableEntity, "NO_ROLLBACK_TARGET", "No earlier deployment with a different revision is available")
			return
		}
	}
	var rollbackExecuting bool
	if err := h.store.DB().QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM deployment_rollbacks
		WHERE project_id=$1 AND environment_id=$2 AND status='executing')`,
		projectID, current.EnvironmentID).Scan(&rollbackExecuting); err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to check executing rollbacks")
		return
	}
	if rollbackExecuting {
		h.recordAudit(c, projectID, audit.Entry{
			Action: "deployment.rollback.requested", TargetType: "deployment_rollback", TargetID: current.ID.String(),
			Result: "denied", Reason: "another rollback is already executing for this environment",
		})
		metrics.Default().ObserveDeliveryRollback("denied")
		apiError(c, http.StatusConflict, "ROLLBACK_IN_PROGRESS", "Another rollback is already executing for this environment")
		return
	}
	impact := computeRollbackImpact(*current, *target, env)
	impactJSON, _ := json.Marshal(impact)
	outcome := fmt.Sprintf("Waiting for Argo CD to observe %s (%s) in %s",
		firstNonEmptyText(target.Version, "target deployment"),
		firstNonEmptyText(shortRevisionOrNone(target.ArgoRevision), "unknown revision"), env.Name)
	rollback := DeploymentRollback{
		ProjectID: projectID, EnvironmentID: current.EnvironmentID, DeploymentID: current.ID,
		TargetDeploymentID: target.ID, RequestedBy: &actor.ID, RequestedByName: displayActor(actor),
		Reason: req.Reason, Impact: impact, Status: "executing", Outcome: outcome,
		ExecutedBy: &actor.ID,
	}
	err = h.store.DB().QueryRow(ctx, `
		INSERT INTO deployment_rollbacks (project_id, environment_id, deployment_id, target_deployment_id,
			requested_by, requested_by_name, reason, impact, status, outcome, executed_by, executed_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8::jsonb,'executing',$9,$10,NOW())
		RETURNING id, executed_at, created_at, updated_at`,
		projectID, current.EnvironmentID, current.ID, target.ID, actor.ID, rollback.RequestedByName,
		req.Reason, impactJSON, outcome, actor.ID).
		Scan(&rollback.ID, &rollback.ExecutedAt, &rollback.CreatedAt, &rollback.UpdatedAt)
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to request rollback")
		return
	}
	h.recordActivity(ctx, projectID, &actor.ID, "deployment_rollback", &rollback.ID, "executing",
		fmt.Sprintf("Rollback requested for %s: %s", env.Name, impact.VersionChange),
		map[string]any{"deployment_id": current.ID, "target_deployment_id": target.ID,
			"environment_id": env.ID, "impact": impact, "status": "executing"})
	h.recordAudit(c, projectID, audit.Entry{
		Action: "deployment.rollback.requested", TargetType: "deployment_rollback", TargetID: rollback.ID.String(),
		Result: "success", Reason: req.Reason, Before: map[string]any{
			"deployment_id": current.ID, "environment_id": env.ID, "status": current.Status,
			"health_status": current.HealthStatus, "version": current.Version,
			"argo_revision": current.ArgoRevision,
		}, After: map[string]any{
			"rollback_id": rollback.ID, "target_deployment_id": target.ID,
			"target_version": target.Version, "target_revision": target.ArgoRevision,
			"status": "executing", "impact": impact, "requested_by": actor.Username,
			"environment_state": environmentState,
		},
	})
	metrics.Default().ObserveDeliveryRollback("requested")
	c.JSON(http.StatusAccepted, gin.H{
		"rollback": rollback, "impact": impact, "environment_state": environmentState,
	})
}
