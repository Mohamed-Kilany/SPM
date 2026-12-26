package webhook

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"spm-platform/api/internal/audit"
	"spm-platform/api/internal/cdengine"
	"spm-platform/api/internal/events"
	"spm-platform/api/internal/gitengine"
	"spm-platform/api/internal/metrics"
)

// DeliverySyncer reconciles the SPM delivery read model from the systems that
// actually execute CI and CD. It is intentionally read-only: SPM does not
// accept manually-entered build or deployment results.
type DeliverySyncer struct {
	db         *pgxpool.Pool
	events     *events.Client
	git        *gitengine.Client
	argo       *cdengine.ArgoClient
	audit      *audit.Logger
	interval   time.Duration
	staleAfter time.Duration
	mu         sync.Mutex
}

// NewDeliverySyncer creates a reconciler. A nil git or argo client disables the
// corresponding source while leaving the other source active.
func NewDeliverySyncer(db *pgxpool.Pool, eventsClient *events.Client, git *gitengine.Client, argo *cdengine.ArgoClient) *DeliverySyncer {
	interval := 30 * time.Second
	staleAfter := 60 * time.Minute
	if raw := strings.TrimSpace(os.Getenv("SPM_DELIVERY_RECONCILE_SECONDS")); raw != "" {
		if seconds, err := strconv.Atoi(raw); err == nil && seconds >= 5 && seconds <= 3600 {
			interval = time.Duration(seconds) * time.Second
		}
	}
	if raw := strings.TrimSpace(os.Getenv("SPM_BUILD_STALE_MINUTES")); raw != "" {
		if minutes, err := strconv.Atoi(raw); err == nil && minutes >= 5 && minutes <= 10080 {
			staleAfter = time.Duration(minutes) * time.Minute
		}
	}
	return &DeliverySyncer{
		db: db, events: eventsClient, git: git, argo: argo,
		interval: interval, staleAfter: staleAfter,
	}
}

// SetAuditLogger attaches the audit log used when executing promotions and
// rollbacks are settled from observed Argo CD state.
func (s *DeliverySyncer) SetAuditLogger(logger *audit.Logger) {
	s.audit = logger
}

// SetStaleAfter overrides the in-flight build timeout. It exists for tests and
// for operators who need a tighter reconciliation window.
func (s *DeliverySyncer) SetStaleAfter(after time.Duration) {
	if after > 0 {
		s.staleAfter = after
	}
}

// Start runs an immediate reconciliation followed by a periodic loop.
func (s *DeliverySyncer) Start(ctx context.Context) {
	go func() {
		s.reconcile(ctx)
		ticker := time.NewTicker(s.interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				s.reconcile(ctx)
			}
		}
	}()
}

// ReconcileNow is used by tests and by the health/readiness surface. It never
// accepts status input from an HTTP caller.
func (s *DeliverySyncer) ReconcileNow(ctx context.Context) {
	s.reconcile(ctx)
}

func (s *DeliverySyncer) reconcile(ctx context.Context) {
	if !s.mu.TryLock() {
		return
	}
	defer s.mu.Unlock()

	if s.git != nil {
		s.reconcileActions(ctx)
	}
	if s.argo != nil && s.argo.Enabled() {
		s.reconcileArgo(ctx)
	}
}

// reconcileActions projects Gitea Actions into SPM builds. The provider is the
// only writer: every field below comes from the run, job or artifact API.
func (s *DeliverySyncer) reconcileActions(ctx context.Context) {
	started := time.Now()
	var firstErr error
	defer func() {
		metrics.Default().ObserveReconcile("gitea-actions", time.Since(started), firstErr)
	}()

	rows, err := s.db.Query(ctx, `
		SELECT r.id, r.project_id, r.name, r.provider, r.default_branch, p.app_name, p.key_prefix
		FROM git_repositories r JOIN projects p ON p.id=r.project_id
		WHERE r.provider='gitea'
		ORDER BY r.created_at`)
	if err != nil {
		firstErr = err
		log.Printf("delivery sync: list gitea repositories: %v", err)
		return
	}
	defer rows.Close()

	repos := []workspaceRepo{}
	for rows.Next() {
		var repo workspaceRepo
		if err := rows.Scan(&repo.RepositoryID, &repo.ProjectID, &repo.Name, &repo.Provider,
			&repo.DefaultBranch, &repo.AppName, &repo.KeyPrefix); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			log.Printf("delivery sync: scan repository: %v", err)
			continue
		}
		repos = append(repos, repo)
	}
	if err := rows.Err(); err != nil {
		if firstErr == nil {
			firstErr = err
		}
		log.Printf("delivery sync: repositories: %v", err)
		return
	}

	for _, repo := range repos {
		if ctx.Err() != nil {
			return
		}
		if err := s.reconcileRepositoryActions(ctx, repo); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			log.Printf("delivery sync: Gitea Actions for %s: %v", repo.Name, err)
		}
	}
}

func (s *DeliverySyncer) reconcileRepositoryActions(ctx context.Context, repo workspaceRepo) error {
	runCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	runs, err := s.git.ListWorkflowRuns(runCtx, repo.Name, 50)
	cancel()
	if err != nil {
		return fmt.Errorf("list runs: %w", err)
	}

	var firstErr error
	for _, run := range runs {
		if ctx.Err() != nil {
			return firstErr
		}
		if err := s.reconcileRun(ctx, repo, run); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			log.Printf("delivery sync: build run %d for %s: %v", run.ID, repo.Name, err)
		}
	}
	if err := s.markStaleBuilds(ctx, repo); err != nil && firstErr == nil {
		firstErr = err
	}
	return firstErr
}

func (s *DeliverySyncer) reconcileRun(ctx context.Context, repo workspaceRepo, run gitengine.WorkflowRun) error {
	status := normalizeBuildStatus(run.Status, run.Conclusion)
	externalID := strconv.FormatInt(run.ID, 10)
	number := ""
	if run.RunNumber > 0 {
		number = strconv.Itoa(run.RunNumber)
	}

	detailCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	detail, detailErr := s.git.GetWorkflowRun(detailCtx, repo.Name, run.ID)
	cancel()
	if detailErr != nil {
		// Older Gitea instances may not expose run detail. The task list still
		// gives honest run status, so keep reconciling instead of failing.
		log.Printf("delivery sync: run %d detail for %s: %v", run.ID, repo.Name, detailErr)
	}

	attempt := detail.RunAttempt
	if attempt <= 0 {
		attempt = 1
	}
	triggerEvent := firstNonEmpty(detail.Event, run.Event)
	logsURL := firstNonEmpty(detail.HTMLURL, run.URL)
	startedAt := nonZeroTime(run.StartedAt)
	completedAt := nonZeroTime(run.CompletedAt)
	var pullRequestID, workItemID *uuid.UUID
	if detailErr == nil {
		// The task list does not expose a conclusion; the run detail is the
		// authoritative status once the richer Actions API is available.
		if detailStatus := normalizeBuildStatus(detail.Status, detail.Conclusion); detailStatus != "" {
			status = detailStatus
		}
		if detail.StartedAt != nil && !detail.StartedAt.IsZero() {
			startedAt = detail.StartedAt
		}
		if detail.CompletedAt != nil && !detail.CompletedAt.IsZero() {
			completedAt = detail.CompletedAt
		}
		pullRequestID, workItemID = s.resolveRunLinks(ctx, repo, detail)
	}
	if status == "" {
		status = "queued"
	}
	metadata := map[string]interface{}{
		"source":       "gitea-actions",
		"workflow":     firstNonEmpty(detail.Name, run.Name, run.DisplayTitle),
		"event":        triggerEvent,
		"run_id":       run.ID,
		"run_number":   run.RunNumber,
		"head_branch":  firstNonEmpty(detail.HeadBranch, run.HeadBranch),
		"observed_via": "gitea-actions-api",
	}
	if logsURL != "" {
		metadata["html_url"] = logsURL
	}

	buildID, err := syncBuild(ctx, s.db, s.events, repo, ciSyncInput{
		CommitSHA: firstNonEmpty(detail.HeadSHA, run.HeadSHA), Branch: firstNonEmpty(detail.HeadBranch, run.HeadBranch),
		Status: status, Conclusion: run.Conclusion,
		ExternalID: externalID, Number: number, LogsURL: logsURL,
		Provider: "gitea-actions", Metadata: metadata,
		Attempt: attempt, TriggerEvent: triggerEvent, TriggerActor: detail.TriggerActor.Login,
		PullRequestID: pullRequestID, WorkItemID: workItemID,
		StartedAt: startedAt, CompletedAt: completedAt,
	})
	if err != nil {
		return err
	}
	if detailErr != nil {
		return nil
	}
	if err := s.syncBuildEvidence(ctx, repo, buildID, run.ID, attempt, status); err != nil {
		return err
	}
	return nil
}

// resolveRunLinks maps the provider's pull-request numbers to SPM rows. A work
// item is taken from the PR when linked, otherwise inferred from the branch or
// run title using the same conventions as push and PR sync.
func (s *DeliverySyncer) resolveRunLinks(ctx context.Context, repo workspaceRepo, detail gitengine.WorkflowRunDetail) (*uuid.UUID, *uuid.UUID) {
	var pullRequestID, workItemID *uuid.UUID
	for _, pr := range detail.PullRequests {
		var id uuid.UUID
		var item *uuid.UUID
		err := s.db.QueryRow(ctx, `SELECT id, work_item_id FROM pull_requests
			WHERE repository_id=$1 AND number=$2`, repo.RepositoryID, pr.Number).Scan(&id, &item)
		if err != nil {
			continue
		}
		pullRequestID = &id
		workItemID = item
		break
	}
	if workItemID == nil {
		workItemID = inferWorkItem(ctx, s.db, repo.ProjectID, detail.HeadBranch+" "+detail.DisplayTitle)
	}
	return pullRequestID, workItemID
}

// syncBuildEvidence replaces the job/step/artifact evidence for one attempt.
// Terminal evidence is fetched once; running builds refresh on every pass so
// the delivery room shows live jobs and steps.
func (s *DeliverySyncer) syncBuildEvidence(ctx context.Context, repo workspaceRepo, buildID uuid.UUID, runID int64, attempt int, status string) error {
	var storedAttempt int
	var syncedAt *time.Time
	var evidenceStatus string
	if err := s.db.QueryRow(ctx, `SELECT attempt, evidence_synced_at, evidence_status FROM builds WHERE id=$1`, buildID).
		Scan(&storedAttempt, &syncedAt, &evidenceStatus); err != nil {
		return err
	}
	if storedAttempt == attempt && isTerminalBuildStatus(status) && syncedAt != nil && evidenceStatus == status {
		return nil
	}

	jobsCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	jobs, err := s.git.ListWorkflowJobs(jobsCtx, repo.Name, runID)
	cancel()
	if err != nil {
		return fmt.Errorf("list jobs: %w", err)
	}
	artifactsCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	artifacts, err := s.git.ListWorkflowArtifacts(artifactsCtx, repo.Name, runID)
	cancel()
	if err != nil {
		return fmt.Errorf("list artifacts: %w", err)
	}

	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	jobExternalIDs := make([]string, 0, len(jobs))
	for _, job := range jobs {
		if attempt > 0 && job.RunAttempt > 0 && job.RunAttempt != attempt {
			continue
		}
		externalID := strconv.FormatInt(job.ID, 10)
		jobExternalIDs = append(jobExternalIDs, externalID)
		jobStatus := normalizeBuildStatus(job.Status, job.Conclusion)
		if jobStatus == "" {
			jobStatus = "queued"
		}
		jobStarted := nonZeroTime(job.StartedAt)
		jobCompleted := nonZeroTime(job.CompletedAt)
		var jobID uuid.UUID
		if err := tx.QueryRow(ctx, `
			INSERT INTO build_jobs (build_id, external_id, name, status, conclusion, runner_name, head_sha,
				logs_url, started_at, completed_at, duration_ms)
			VALUES ($1,$2,$3,$4::varchar,$5,$6,$7,$8,$9,$10,$11)
			ON CONFLICT (build_id, external_id) DO UPDATE SET
				name=EXCLUDED.name, status=EXCLUDED.status, conclusion=EXCLUDED.conclusion,
				runner_name=EXCLUDED.runner_name, head_sha=EXCLUDED.head_sha, logs_url=EXCLUDED.logs_url,
				started_at=COALESCE(EXCLUDED.started_at, build_jobs.started_at),
				completed_at=COALESCE(EXCLUDED.completed_at, build_jobs.completed_at),
				duration_ms=COALESCE(EXCLUDED.duration_ms, build_jobs.duration_ms),
				updated_at=NOW()
			RETURNING id`, buildID, externalID, job.Name, jobStatus, job.Conclusion, job.RunnerName,
			job.HeadSHA, firstNonEmpty(job.HTMLURL, job.URL), jobStarted, jobCompleted,
			buildDurationMS(jobStarted, jobCompleted)).Scan(&jobID); err != nil {
			return err
		}

		stepNumbers := make([]int32, 0, len(job.Steps))
		for index, step := range job.Steps {
			number := step.Number
			if number <= 0 {
				number = index + 1
			}
			stepNumbers = append(stepNumbers, int32(number))
			stepStatus := normalizeBuildStatus(step.Status, step.Conclusion)
			if stepStatus == "" {
				stepStatus = "queued"
			}
			stepStarted := nonZeroTime(step.StartedAt)
			stepCompleted := nonZeroTime(step.CompletedAt)
			if _, err := tx.Exec(ctx, `
				INSERT INTO build_steps (job_id, number, name, status, conclusion, started_at, completed_at, duration_ms)
				VALUES ($1,$2,$3,$4::varchar,$5,$6,$7,$8)
				ON CONFLICT (job_id, number) DO UPDATE SET
					name=EXCLUDED.name, status=EXCLUDED.status, conclusion=EXCLUDED.conclusion,
					started_at=COALESCE(EXCLUDED.started_at, build_steps.started_at),
					completed_at=COALESCE(EXCLUDED.completed_at, build_steps.completed_at),
					duration_ms=COALESCE(EXCLUDED.duration_ms, build_steps.duration_ms),
					updated_at=NOW()`, jobID, number, step.Name, stepStatus, step.Conclusion,
				stepStarted, stepCompleted, buildDurationMS(stepStarted, stepCompleted)); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `DELETE FROM build_steps WHERE job_id=$1 AND NOT (number = ANY($2::int[]))`,
			jobID, stepNumbers); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(ctx, `DELETE FROM build_jobs WHERE build_id=$1 AND NOT (external_id = ANY($2::text[]))`,
		buildID, jobExternalIDs); err != nil {
		return err
	}

	artifactExternalIDs := make([]string, 0, len(artifacts))
	for _, artifact := range artifacts {
		externalID := strconv.FormatInt(artifact.ID, 10)
		artifactExternalIDs = append(artifactExternalIDs, externalID)
		if _, err := tx.Exec(ctx, `
			INSERT INTO build_artifacts (build_id, external_id, name, size_bytes, download_url, expired, expires_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7)
			ON CONFLICT (build_id, external_id) DO UPDATE SET
				name=EXCLUDED.name, size_bytes=EXCLUDED.size_bytes, download_url=EXCLUDED.download_url,
				expired=EXCLUDED.expired, expires_at=EXCLUDED.expires_at, updated_at=NOW()`,
			buildID, externalID, artifact.Name, artifact.SizeInBytes, artifact.ArchiveDownloadURL,
			artifact.Expired, nonZeroTime(artifact.ExpiresAt)); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(ctx, `DELETE FROM build_artifacts WHERE build_id=$1 AND NOT (external_id = ANY($2::text[]))`,
		buildID, artifactExternalIDs); err != nil {
		return err
	}

	counts, _ := json.Marshal(map[string]int{"jobs_count": len(jobExternalIDs), "artifacts_count": len(artifactExternalIDs)})
	if _, err := tx.Exec(ctx, `UPDATE builds SET evidence_synced_at=NOW(), evidence_status=$2::varchar,
		last_seen_at=NOW(), updated_at=NOW(), metadata=builds.metadata || $3::jsonb WHERE id=$1`,
		buildID, status, counts); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// markStaleBuilds closes runs that stopped being observed. A build that is
// still in the provider's run list has just had last_seen_at refreshed, so only
// genuinely abandoned in-flight rows cross the cutoff.
func (s *DeliverySyncer) markStaleBuilds(ctx context.Context, repo workspaceRepo) error {
	if s.staleAfter <= 0 {
		return nil
	}
	cutoff := time.Now().UTC().Add(-s.staleAfter)
	rows, err := s.db.Query(ctx, `
		UPDATE builds SET status='timed_out',
			completed_at=COALESCE(completed_at, NOW()),
			duration_ms=COALESCE(duration_ms,
				(GREATEST(0, EXTRACT(EPOCH FROM (
					COALESCE(last_seen_at, updated_at, created_at) - COALESCE(started_at, created_at)
				))*1000))::bigint),
			metadata=builds.metadata || jsonb_build_object('stale_reason', 'not observed in Gitea Actions runs'),
			updated_at=NOW()
		WHERE repository_id=$1 AND provider='gitea-actions' AND status IN ('queued','running')
			AND COALESCE(last_seen_at, updated_at, created_at) < $2
		RETURNING id`, repo.RepositoryID, cutoff)
	if err != nil {
		return err
	}
	defer rows.Close()
	staleIDs := []uuid.UUID{}
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			return err
		}
		staleIDs = append(staleIDs, id)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, id := range staleIDs {
		buildID := id
		workspaceNotify(ctx, s.db, s.events, repo.ProjectID, "build", &buildID, "status_changed",
			"Build timed_out after provider silence", map[string]interface{}{
				"status": "timed_out", "stale_after": s.staleAfter.String(),
			})
	}
	return nil
}

func buildDurationMS(startedAt, completedAt *time.Time) int64 {
	if startedAt == nil || completedAt == nil || completedAt.Before(*startedAt) {
		return 0
	}
	return completedAt.Sub(*startedAt).Milliseconds()
}

// nonZeroTime converts a provider timestamp to UTC and treats Go's zero value
// as absent. Gitea serializes time.Time fields unconditionally, so a queued job
// or step can otherwise arrive as year 1 instead of a real observation.
func nonZeroTime(value *time.Time) *time.Time {
	if value == nil || value.IsZero() {
		return nil
	}
	utc := value.UTC()
	return &utc
}

func (s *DeliverySyncer) reconcileArgo(ctx context.Context) {
	started := time.Now()
	var firstErr error
	defer func() {
		metrics.Default().ObserveReconcile("argocd", time.Since(started), firstErr)
	}()

	argoCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	apps, err := s.argo.ListApplications(argoCtx)
	cancel()
	if err != nil {
		firstErr = err
		log.Printf("delivery sync: Argo CD applications: %v", err)
		return
	}
	total, drifted, degraded := argoApplicationCounts(apps)
	metrics.Default().ObserveArgoApplications(total, drifted, degraded)

	projectRows, err := s.db.Query(ctx, `SELECT id, app_name FROM projects WHERE COALESCE(app_name,'') <> ''`)
	if err != nil {
		firstErr = err
		log.Printf("delivery sync: list projects: %v", err)
		return
	}
	defer projectRows.Close()
	projects := map[string]string{}
	for projectRows.Next() {
		var id, appName string
		if err := projectRows.Scan(&id, &appName); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		projects[appName] = id
	}
	if err := projectRows.Err(); err != nil {
		firstErr = err
		log.Printf("delivery sync: project rows: %v", err)
		return
	}

	for _, app := range apps {
		projectID := projects[app.Metadata.Name]
		if projectID == "" {
			// Support explicit labels without guessing across projects.
			projectID = firstNonEmpty(app.Metadata.Labels["spm.io/project-id"], app.Metadata.Labels["spm.project/id"])
		}
		if projectID == "" {
			continue
		}
		projectUUID, parseErr := uuid.Parse(projectID)
		if parseErr != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("Argo application %s has an invalid project id %q", app.Metadata.Name, projectID)
			}
			continue
		}
		revision := firstNonEmpty(app.Status.Sync.Revision, app.Status.OperationState.SyncResult.Revision)
		environment := firstNonEmpty(
			app.Metadata.Labels["spm.io/environment"],
			app.Metadata.Labels["environment"],
			app.Spec.Destination.Namespace,
		)
		details := map[string]interface{}{
			"source":      "argocd-api",
			"namespace":   app.Spec.Destination.Namespace,
			"project":     app.Spec.Project,
			"destination": app.Spec.Destination.Name,
		}
		if _, _, err := syncArgo(ctx, s.db, s.events, s.audit, argoSyncInput{
			ProjectID: projectUUID, AppName: app.Metadata.Name, Environment: environment,
			SyncStatus: app.Status.Sync.Status, HealthStatus: app.Status.Health.Status,
			Revision: revision, TargetRevision: app.Spec.Source.TargetRevision,
			CommitSHA: commitSHAFromRevision(revision),
			RepoURL:   app.Spec.Source.RepoURL, Path: app.Spec.Source.Path, Chart: app.Spec.Source.Chart,
			Images:        app.Status.Summary.Images,
			HealthMessage: app.Status.Health.Message, OperationPhase: app.Status.OperationState.Phase,
			OperationMessage: app.Status.OperationState.Message,
			Resources:        app.Status.Resources, Details: details, ObservedVia: "argocd-api",
			ObservedAt:  time.Now().UTC(),
			StartedAt:   parseArgoTime(app.Status.OperationState.StartedAt),
			CompletedAt: parseArgoTime(app.Status.OperationState.FinishedAt),
		}); err != nil && !strings.Contains(err.Error(), "no environment configured") {
			if firstErr == nil {
				firstErr = err
			}
			log.Printf("delivery sync: Argo application %s: %v", app.Metadata.Name, err)
		}
	}
}

// argoApplicationCounts summarizes the provider state for the sync/health
// gauges. Labels stay bounded because the source vocabulary is normalized.
func argoApplicationCounts(apps []cdengine.ArgoApplication) (total, drifted, degraded int) {
	for _, app := range apps {
		total++
		if normalizeArgoSyncStatus(app.Status.Sync.Status) == "out_of_sync" {
			drifted++
		}
		switch strings.ToLower(strings.TrimSpace(app.Status.Health.Status)) {
		case "degraded", "missing":
			degraded++
		}
	}
	return total, drifted, degraded
}

// parseArgoTime accepts the RFC3339 timestamps Argo CD emits. Invalid or empty
// values are treated as not observed rather than corrupting deployment timing.
func parseArgoTime(raw string) *time.Time {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	parsed, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return nil
	}
	utc := parsed.UTC()
	return &utc
}

func commitSHAFromRevision(revision string) string {
	revision = strings.TrimSpace(revision)
	if len(revision) == 40 || len(revision) == 64 {
		for _, r := range revision {
			if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F')) {
				return ""
			}
		}
		return revision
	}
	return ""
}
