package workspace

import (
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// DORA metric definitions are documented in docs/DORA.md. All timestamps are
// UTC; the data window is a rolling [from, to) interval of `days` * 24h.

type DoraWindow struct {
	From     time.Time `json:"from"`
	To       time.Time `json:"to"`
	Days     int       `json:"days"`
	Timezone string    `json:"timezone"`
}

type DoraDeploymentFrequency struct {
	SuccessfulDeployments int     `json:"successful_deployments"`
	PerDay                float64 `json:"per_day"`
	PerWeek               float64 `json:"per_week"`
}

type DoraLeadTime struct {
	Samples       int      `json:"samples"`
	Excluded      int      `json:"excluded"`
	MedianSeconds *float64 `json:"median_seconds"`
	MedianHours   *float64 `json:"median_hours"`
}

type DoraChangeFailureRate struct {
	TotalDeployments   int      `json:"total_deployments"`
	FailedDeployments  int      `json:"failed_deployments"`
	Rate               *float64 `json:"rate"`
	UnresolvedFailures int      `json:"unresolved_failures"`
}

type DoraMTTR struct {
	Incidents           int      `json:"incidents"`
	ResolvedIncidents   int      `json:"resolved_incidents"`
	UnresolvedIncidents int      `json:"unresolved_incidents"`
	MedianSeconds       *float64 `json:"median_seconds"`
	MedianHours         *float64 `json:"median_hours"`
}

type DoraDeploymentEvidence struct {
	ID              uuid.UUID  `json:"id"`
	EnvironmentID   uuid.UUID  `json:"environment_id"`
	EnvironmentName string     `json:"environment_name"`
	BuildID         *uuid.UUID `json:"build_id"`
	CommitSHA       string     `json:"commit_sha,omitempty"`
	Status          string     `json:"status"`
	CompletedAt     time.Time  `json:"completed_at"`
	Failed          bool       `json:"failed"`
	Rollback        bool       `json:"rollback"`
	ChangeStart     *time.Time `json:"change_start,omitempty"`
	LeadTimeSeconds *float64   `json:"lead_time_seconds"`
}

type DoraMetricsResponse struct {
	GeneratedAt         time.Time                `json:"generated_at"`
	Window              DoraWindow               `json:"window"`
	DeploymentFrequency DoraDeploymentFrequency  `json:"deployment_frequency"`
	LeadTime            DoraLeadTime             `json:"lead_time"`
	ChangeFailureRate   DoraChangeFailureRate    `json:"change_failure_rate"`
	MTTR                DoraMTTR                 `json:"mttr"`
	Deployments         []DoraDeploymentEvidence `json:"deployments"`
}

type doraDeployment struct {
	ID              uuid.UUID
	EnvironmentID   uuid.UUID
	EnvironmentName string
	BuildID         *uuid.UUID
	CommitSHA       string
	Status          string
	CompletedAt     time.Time
	RollbackOfID    *uuid.UUID
	ChangeStart     *time.Time
}

func doraTerminal(status string) bool {
	switch status {
	case "healthy", "degraded", "failed", "rolled_back":
		return true
	default:
		return false
	}
}

func doraFailure(status string) bool {
	switch status {
	case "degraded", "failed", "rolled_back":
		return true
	default:
		return false
	}
}

func medianSeconds(samples []float64) *float64 {
	if len(samples) == 0 {
		return nil
	}
	sorted := append([]float64(nil), samples...)
	sort.Float64s(sorted)
	mid := len(sorted) / 2
	var value float64
	if len(sorted)%2 == 1 {
		value = sorted[mid]
	} else {
		value = (sorted[mid-1] + sorted[mid]) / 2
	}
	return &value
}

func secondsToHours(value *float64) *float64 {
	if value == nil {
		return nil
	}
	hours := *value / 3600
	return &hours
}

func computeDoraMetrics(rows []doraDeployment, from, to time.Time, days int, generatedAt time.Time) DoraMetricsResponse {
	from = from.UTC()
	to = to.UTC()
	resp := DoraMetricsResponse{
		GeneratedAt: generatedAt.UTC(),
		Window: DoraWindow{
			From:     from,
			To:       to,
			Days:     days,
			Timezone: "UTC",
		},
		Deployments: []DoraDeploymentEvidence{},
	}
	inWindow := make([]doraDeployment, 0, len(rows))
	for _, row := range rows {
		row.CompletedAt = row.CompletedAt.UTC()
		if row.ChangeStart != nil {
			start := row.ChangeStart.UTC()
			row.ChangeStart = &start
		}
		if row.CompletedAt.Before(from) || !row.CompletedAt.Before(to) {
			continue
		}
		if !doraTerminal(row.Status) {
			continue
		}
		inWindow = append(inWindow, row)
	}
	sort.SliceStable(inWindow, func(i, j int) bool {
		if inWindow[i].CompletedAt.Equal(inWindow[j].CompletedAt) {
			return inWindow[i].ID.String() < inWindow[j].ID.String()
		}
		return inWindow[i].CompletedAt.Before(inWindow[j].CompletedAt)
	})

	var leadSamples []float64
	leadExcluded := 0
	failures := 0
	successful := 0
	for _, row := range inWindow {
		failed := doraFailure(row.Status)
		if failed {
			failures++
		} else {
			successful++
		}
		evidence := DoraDeploymentEvidence{
			ID:              row.ID,
			EnvironmentID:   row.EnvironmentID,
			EnvironmentName: row.EnvironmentName,
			BuildID:         row.BuildID,
			CommitSHA:       row.CommitSHA,
			Status:          row.Status,
			CompletedAt:     row.CompletedAt,
			Failed:          failed,
			Rollback:        row.Status == "rolled_back" || row.RollbackOfID != nil,
			ChangeStart:     row.ChangeStart,
		}
		if !failed {
			if row.ChangeStart != nil && !row.ChangeStart.After(row.CompletedAt) {
				seconds := row.CompletedAt.Sub(*row.ChangeStart).Seconds()
				leadSamples = append(leadSamples, seconds)
				evidence.LeadTimeSeconds = &seconds
			} else {
				leadExcluded++
			}
		}
		resp.Deployments = append(resp.Deployments, evidence)
	}

	if days < 1 {
		days = 1
	}
	resp.DeploymentFrequency = DoraDeploymentFrequency{
		SuccessfulDeployments: successful,
		PerDay:                float64(successful) / float64(days),
		PerWeek:               float64(successful) / float64(days) * 7,
	}
	leadMedian := medianSeconds(leadSamples)
	resp.LeadTime = DoraLeadTime{
		Samples:       len(leadSamples),
		Excluded:      leadExcluded,
		MedianSeconds: leadMedian,
		MedianHours:   secondsToHours(leadMedian),
	}
	var cfr *float64
	if len(inWindow) > 0 {
		value := float64(failures) / float64(len(inWindow))
		cfr = &value
	}
	resp.ChangeFailureRate = DoraChangeFailureRate{
		TotalDeployments:  len(inWindow),
		FailedDeployments: failures,
		Rate:              cfr,
	}

	// MTTR incidents are maximal consecutive failure runs per environment,
	// starting at the first failed deployment and ending at the next healthy
	// deployment in the same environment.
	byEnv := map[uuid.UUID][]doraDeployment{}
	for _, row := range inWindow {
		byEnv[row.EnvironmentID] = append(byEnv[row.EnvironmentID], row)
	}
	var mttrSamples []float64
	unresolvedIncidents := 0
	resp.ChangeFailureRate.UnresolvedFailures = 0
	for _, envRows := range byEnv {
		sort.SliceStable(envRows, func(i, j int) bool {
			if envRows[i].CompletedAt.Equal(envRows[j].CompletedAt) {
				return envRows[i].ID.String() < envRows[j].ID.String()
			}
			return envRows[i].CompletedAt.Before(envRows[j].CompletedAt)
		})
		var incidentStart *time.Time
		trailingFailures := 0
		for _, row := range envRows {
			if doraFailure(row.Status) {
				trailingFailures++
				if incidentStart == nil {
					at := row.CompletedAt
					incidentStart = &at
				}
				continue
			}
			trailingFailures = 0
			if incidentStart != nil {
				mttrSamples = append(mttrSamples, row.CompletedAt.Sub(*incidentStart).Seconds())
				incidentStart = nil
			}
		}
		resp.ChangeFailureRate.UnresolvedFailures += trailingFailures
		if incidentStart != nil {
			unresolvedIncidents++
		}
	}
	mttrMedian := medianSeconds(mttrSamples)
	resp.MTTR = DoraMTTR{
		Incidents:           len(mttrSamples) + unresolvedIncidents,
		ResolvedIncidents:   len(mttrSamples),
		UnresolvedIncidents: unresolvedIncidents,
		MedianSeconds:       mttrMedian,
		MedianHours:         secondsToHours(mttrMedian),
	}
	return resp
}

// GetDORAMetrics handles GET /projects/:id/dora?days=30.
func (h *Handler) GetDORAMetrics(c *gin.Context) {
	projectID, ok := parseProjectID(c)
	if !ok {
		return
	}
	days := 30
	if raw := strings.TrimSpace(c.Query("days")); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 1 || parsed > 365 {
			apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", "days must be between 1 and 365")
			return
		}
		days = parsed
	}
	ctx := c.Request.Context()
	var exists bool
	if err := h.store.DB().QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM projects WHERE id = $1)`, projectID).Scan(&exists); err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to load the project")
		return
	}
	if !exists {
		apiError(c, http.StatusNotFound, "NOT_FOUND", "Project not found")
		return
	}
	now := time.Now().UTC()
	from := now.Add(-time.Duration(days) * 24 * time.Hour)
	rows, err := h.store.DB().Query(ctx, `
		SELECT p.id, p.environment_id, p.env_name, COALESCE(p.build_id::text, ''),
		       p.status, p.completed_at, COALESCE(p.rollback_of_id::text, ''),
		       COALESCE(b.commit_sha, ''), b.started_at, b.created_at, gc.committed_at
		FROM (
			SELECT d.id, d.environment_id, e.name AS env_name, d.build_id, d.status,
			       COALESCE(d.completed_at, d.updated_at, d.created_at) AS completed_at,
			       d.rollback_of_id
			FROM deployments d
			JOIN environments e ON e.id = d.environment_id AND e.project_id = d.project_id
			WHERE d.project_id = $1 AND e.type = 'production'
			  AND d.status IN ('healthy', 'degraded', 'failed', 'rolled_back')
			  AND COALESCE(d.completed_at, d.updated_at, d.created_at) >= $2
			  AND COALESCE(d.completed_at, d.updated_at, d.created_at) < $3
		) p
		LEFT JOIN builds b ON b.id = p.build_id AND b.project_id = $1
		LEFT JOIN LATERAL (
			SELECT c.committed_at
			FROM git_commits c
			WHERE b.repository_id IS NOT NULL
			  AND c.repository_id = b.repository_id
			  AND c.sha = b.commit_sha
			ORDER BY c.committed_at ASC
			LIMIT 1
		) gc ON TRUE
		ORDER BY p.completed_at ASC, p.id ASC`, projectID, from, now)
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to compute DORA metrics")
		return
	}
	defer rows.Close()
	deployments := make([]doraDeployment, 0)
	for rows.Next() {
		var row doraDeployment
		var buildText, rollbackText string
		var startedAt, buildCreatedAt, commitAt *time.Time
		if err := rows.Scan(&row.ID, &row.EnvironmentID, &row.EnvironmentName, &buildText,
			&row.Status, &row.CompletedAt, &rollbackText, &row.CommitSHA,
			&startedAt, &buildCreatedAt, &commitAt); err != nil {
			apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to scan DORA deployment evidence")
			return
		}
		if buildText != "" {
			if id, err := uuid.Parse(buildText); err == nil {
				row.BuildID = &id
			}
		}
		if rollbackText != "" {
			if id, err := uuid.Parse(rollbackText); err == nil {
				row.RollbackOfID = &id
			}
		}
		switch {
		case commitAt != nil && !commitAt.IsZero():
			at := commitAt.UTC()
			row.ChangeStart = &at
		case startedAt != nil && !startedAt.IsZero():
			at := startedAt.UTC()
			row.ChangeStart = &at
		case buildCreatedAt != nil && !buildCreatedAt.IsZero():
			at := buildCreatedAt.UTC()
			row.ChangeStart = &at
		}
		deployments = append(deployments, row)
	}
	if err := rows.Err(); err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to read DORA deployment evidence")
		return
	}
	c.JSON(http.StatusOK, computeDoraMetrics(deployments, from, now, days, now))
}
