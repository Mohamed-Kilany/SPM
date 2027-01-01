package workspace

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"spm-platform/api/internal/audit"
)

// GetTestCoverage handles GET /projects/:id/test-coverage. It returns the
// feature coverage matrix, actionable gap register and windowed flaky-test
// details. `flaky_window_runs` may override the project setting for this read.
func (h *Handler) GetTestCoverage(c *gin.Context) {
	projectID, ok := parseProjectID(c)
	if !ok {
		return
	}
	w, err := h.store.Load(c.Request.Context(), projectID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			apiError(c, http.StatusNotFound, "NOT_FOUND", "Project not found")
			return
		}
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to load test coverage")
		return
	}
	window := w.Project.Settings.FlakyWindowRunsFor()
	if raw := strings.TrimSpace(c.Query("flaky_window_runs")); raw != "" {
		parsed, parseErr := strconv.Atoi(raw)
		if parseErr != nil || parsed < 2 || parsed > 100 {
			apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", "flaky_window_runs must be an integer between 2 and 100")
			return
		}
		window = parsed
	}
	c.JSON(http.StatusOK, buildTestCoverage(w, window))
}

type coverageExceptionRequest struct {
	Reason string `json:"reason"`
}

// PutTestCoverageException handles PUT
// /projects/:id/features/:featureId/test-coverage-exception. Setting a reason
// marks the feature `not_applicable`; it never deletes test cases or results.
func (h *Handler) PutTestCoverageException(c *gin.Context) {
	projectID, ok := parseProjectID(c)
	if !ok {
		return
	}
	featureID, ok := parseParamID(c, "featureId")
	if !ok {
		return
	}
	var req coverageExceptionRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		apiError(c, http.StatusBadRequest, "INVALID_REQUEST", "Request body is not valid JSON")
		return
	}
	req.Reason = strings.TrimSpace(req.Reason)
	if utf8.RuneCountInString(req.Reason) < 3 || utf8.RuneCountInString(req.Reason) > 500 {
		apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", "A coverage exception reason between 3 and 500 characters is required")
		return
	}
	ctx := c.Request.Context()
	featureTitle, err := h.loadFeatureForCoverage(ctx, projectID, featureID)
	if errors.Is(err, pgx.ErrNoRows) {
		apiError(c, http.StatusNotFound, "NOT_FOUND", "Feature not found")
		return
	}
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to load feature")
		return
	}
	var before *TestCoverageException
	if existing, loadErr := h.loadCoverageException(ctx, projectID, featureID); loadErr == nil {
		before = &existing
	} else if !errors.Is(loadErr, pgx.ErrNoRows) {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to load coverage exception")
		return
	}
	var exception TestCoverageException
	var creator string
	err = h.store.DB().QueryRow(ctx, `
		INSERT INTO test_coverage_exceptions (project_id, feature_id, reason, created_by)
		VALUES ($1,$2,$3,$4)
		ON CONFLICT (feature_id) DO UPDATE
		SET reason=EXCLUDED.reason, created_by=EXCLUDED.created_by, updated_at=NOW()
		RETURNING id, project_id, feature_id, reason, COALESCE(created_by::text, ''), created_at, updated_at`,
		projectID, featureID, req.Reason, actorID(c)).
		Scan(&exception.ID, &exception.ProjectID, &exception.FeatureID, &exception.Reason,
			&creator, &exception.CreatedAt, &exception.UpdatedAt)
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to save coverage exception")
		return
	}
	exception.CreatedBy = parseUUIDPtr(creator)
	action := "coverage_exception_set"
	if before != nil {
		action = "coverage_exception_updated"
	}
	h.recordActivity(ctx, projectID, actorID(c), "feature", &featureID, action,
		fmt.Sprintf("%s marked not applicable for test coverage: %s", featureTitle, req.Reason),
		map[string]any{"feature_id": featureID, "exception_id": exception.ID, "reason": req.Reason})
	var beforePayload any
	if before != nil {
		beforePayload = map[string]any{"exception_id": before.ID, "reason": before.Reason}
	}
	h.recordAudit(c, projectID, audit.Entry{
		Action: "test.coverage_exception.set", TargetType: "feature", TargetID: featureID.String(),
		Result: "success", Reason: req.Reason, Before: beforePayload,
		After: map[string]any{
			"exception_id": exception.ID, "feature_id": featureID, "feature_title": featureTitle,
			"reason": exception.Reason,
		},
	})
	c.JSON(http.StatusOK, exception)
}

// DeleteTestCoverageException handles DELETE
// /projects/:id/features/:featureId/test-coverage-exception and restores the
// computed coverage status.
func (h *Handler) DeleteTestCoverageException(c *gin.Context) {
	projectID, ok := parseProjectID(c)
	if !ok {
		return
	}
	featureID, ok := parseParamID(c, "featureId")
	if !ok {
		return
	}
	ctx := c.Request.Context()
	featureTitle, err := h.loadFeatureForCoverage(ctx, projectID, featureID)
	if errors.Is(err, pgx.ErrNoRows) {
		apiError(c, http.StatusNotFound, "NOT_FOUND", "Feature not found")
		return
	}
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to load feature")
		return
	}
	existing, err := h.loadCoverageException(ctx, projectID, featureID)
	if errors.Is(err, pgx.ErrNoRows) {
		apiError(c, http.StatusNotFound, "NOT_FOUND", "Coverage exception not found")
		return
	}
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to load coverage exception")
		return
	}
	if _, err := h.store.DB().Exec(ctx,
		`DELETE FROM test_coverage_exceptions WHERE id=$1 AND project_id=$2`, existing.ID, projectID); err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to delete coverage exception")
		return
	}
	h.recordActivity(ctx, projectID, actorID(c), "feature", &featureID, "coverage_exception_removed",
		fmt.Sprintf("%s coverage exception removed: %s", featureTitle, existing.Reason),
		map[string]any{"feature_id": featureID, "exception_id": existing.ID, "reason": existing.Reason})
	h.recordAudit(c, projectID, audit.Entry{
		Action: "test.coverage_exception.remove", TargetType: "feature", TargetID: featureID.String(),
		Result: "success", Reason: existing.Reason,
		Before: map[string]any{
			"exception_id": existing.ID, "feature_id": featureID,
			"feature_title": featureTitle, "reason": existing.Reason,
		},
	})
	c.Status(http.StatusNoContent)
}

func (h *Handler) loadFeatureForCoverage(ctx context.Context, projectID, featureID uuid.UUID) (string, error) {
	var title string
	err := h.store.DB().QueryRow(ctx,
		`SELECT title FROM features WHERE id=$1 AND project_id=$2`, featureID, projectID).Scan(&title)
	return title, err
}

func (h *Handler) loadCoverageException(ctx context.Context, projectID, featureID uuid.UUID) (TestCoverageException, error) {
	var exception TestCoverageException
	var creator string
	err := h.store.DB().QueryRow(ctx, `
		SELECT id, project_id, feature_id, reason, COALESCE(created_by::text, ''), created_at, updated_at
		FROM test_coverage_exceptions
		WHERE project_id=$1 AND feature_id=$2`, projectID, featureID).
		Scan(&exception.ID, &exception.ProjectID, &exception.FeatureID, &exception.Reason,
			&creator, &exception.CreatedAt, &exception.UpdatedAt)
	if err != nil {
		return TestCoverageException{}, err
	}
	exception.CreatedBy = parseUUIDPtr(creator)
	return exception, nil
}
