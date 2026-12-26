package webhook

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"spm-platform/api/internal/audit"
	"spm-platform/api/internal/cdengine"
	"spm-platform/api/internal/events"
	"spm-platform/api/internal/metrics"
	"spm-platform/api/internal/models"
)

// workspaceRepo is the normalized repository/project pair resolved from an
// inbound delivery. Legacy project snapshots are not used by these updates.
type workspaceRepo struct {
	RepositoryID                uuid.UUID
	ProjectID                   uuid.UUID
	Name                        string
	Provider                    string
	DefaultBranch               string
	AppName                     string
	KeyPrefix                   string
	WebhookToken                string
	WebhookTokenPrevious        string
	WebhookTokenPreviousExpires time.Time
}

var workItemKeyRe = regexp.MustCompile(`(?i)([a-z][a-z0-9]{1,11})-(\d+)`)

func resolveWorkspaceRepo(ctx context.Context, db *pgxpool.Pool, provider string, names []string, token string) (workspaceRepo, error) {
	var repo workspaceRepo
	if token != "" {
		err := db.QueryRow(ctx, `
			SELECT r.id, r.project_id, r.name, r.provider, r.default_branch, p.app_name, p.key_prefix,
			       COALESCE(r.webhook_token, ''), COALESCE(r.webhook_token_previous, ''),
			       COALESCE(r.webhook_token_previous_expires_at, to_timestamp(0))
			FROM git_repositories r JOIN projects p ON p.id=r.project_id
			WHERE r.webhook_token=$1
			   OR (r.webhook_token_previous=$1 AND r.webhook_token_previous_expires_at > NOW())
			LIMIT 1`, token).
			Scan(&repo.RepositoryID, &repo.ProjectID, &repo.Name, &repo.Provider, &repo.DefaultBranch, &repo.AppName, &repo.KeyPrefix, &repo.WebhookToken, &repo.WebhookTokenPrevious, &repo.WebhookTokenPreviousExpires)
		if err == nil {
			return repo, nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return workspaceRepo{}, err
		}
		return workspaceRepo{}, ErrProjectNotFound
	}
	clean := make([]string, 0, len(names)*2)
	for _, name := range names {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		clean = append(clean, name)
		if slash := strings.LastIndex(name, "/"); slash >= 0 && slash < len(name)-1 {
			clean = append(clean, name[slash+1:])
		}
	}
	if len(clean) == 0 {
		return workspaceRepo{}, ErrProjectNotFound
	}
	err := db.QueryRow(ctx, `
		SELECT r.id, r.project_id, r.name, r.provider, r.default_branch, p.app_name, p.key_prefix,
		       COALESCE(r.webhook_token, ''), COALESCE(r.webhook_token_previous, ''),
		       COALESCE(r.webhook_token_previous_expires_at, to_timestamp(0))
		FROM git_repositories r JOIN projects p ON p.id=r.project_id
		WHERE (r.provider=$1 OR $1='') AND (r.name = ANY($2::text[]) OR r.external_id = ANY($2::text[]))
		ORDER BY (r.provider=$1) DESC, r.created_at ASC LIMIT 1`, provider, clean).
		Scan(&repo.RepositoryID, &repo.ProjectID, &repo.Name, &repo.Provider, &repo.DefaultBranch, &repo.AppName, &repo.KeyPrefix, &repo.WebhookToken, &repo.WebhookTokenPrevious, &repo.WebhookTokenPreviousExpires)
	if errors.Is(err, pgx.ErrNoRows) {
		return workspaceRepo{}, ErrProjectNotFound
	}
	if err != nil {
		return workspaceRepo{}, err
	}
	return repo, nil
}

func inferWorkItem(ctx context.Context, db *pgxpool.Pool, projectID uuid.UUID, text string) *uuid.UUID {
	text = strings.TrimPrefix(text, "refs/heads/")
	if text == "" {
		return nil
	}
	// UUID branch convention: feature/<work-item-uuid>.
	for _, part := range strings.FieldsFunc(text, func(r rune) bool { return r == '/' || r == ' ' || r == ':' || r == '#' }) {
		if id, err := uuid.Parse(part); err == nil {
			var exists bool
			if db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM work_items WHERE id=$1 AND project_id=$2)`, id, projectID).Scan(&exists) == nil && exists {
				return &id
			}
		}
	}
	// Human key convention: feature/ATL-12-checkout or PR title "ATL-12".
	for _, match := range workItemKeyRe.FindAllStringSubmatch(text, -1) {
		if len(match) < 3 {
			continue
		}
		number, err := strconv.ParseInt(match[2], 10, 64)
		if err != nil {
			continue
		}
		var id uuid.UUID
		err = db.QueryRow(ctx, `SELECT id FROM work_items WHERE project_id=$1 AND item_number=$2 LIMIT 1`, projectID, number).Scan(&id)
		if err == nil {
			return &id
		}
	}
	return nil
}

func syncPush(ctx context.Context, db *pgxpool.Pool, eventsClient *events.Client, repo workspaceRepo, branch, sha, message, authorName, authorEmail string, committedAt time.Time) error {
	branch = strings.TrimPrefix(branch, "refs/heads/")
	if branch == "" {
		return nil
	}
	itemID := inferWorkItem(ctx, db, repo.ProjectID, branch+" "+message)
	var branchID uuid.UUID
	var linked *uuid.UUID
	err := db.QueryRow(ctx, `
		INSERT INTO git_branches (repository_id, work_item_id, name, head_commit_sha)
		VALUES ($1,$2,$3,$4)
		ON CONFLICT (repository_id, name) DO UPDATE SET
			head_commit_sha=CASE WHEN EXCLUDED.head_commit_sha<>'' THEN EXCLUDED.head_commit_sha ELSE git_branches.head_commit_sha END,
			work_item_id=COALESCE(EXCLUDED.work_item_id, git_branches.work_item_id),
			updated_at=NOW()
		RETURNING id, work_item_id`, repo.RepositoryID, itemID, branch, sha).Scan(&branchID, &linked)
	if err != nil {
		return err
	}
	if linked != nil {
		_, _ = db.Exec(ctx, `UPDATE work_items SET status='in_progress', updated_at=NOW()
			WHERE id=$1 AND status IN ('backlog','ready')`, *linked)
	}
	if sha != "" {
		_, _ = db.Exec(ctx, `
			INSERT INTO git_commits (repository_id, sha, branch_name, message, author_name, author_email, committed_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7)
			ON CONFLICT (repository_id, sha) DO UPDATE SET message=EXCLUDED.message,
				branch_name=EXCLUDED.branch_name, committed_at=EXCLUDED.committed_at`,
			repo.RepositoryID, sha, branch, message, authorName, authorEmail, committedAt)
	}
	workspaceNotify(ctx, db, eventsClient, repo.ProjectID, "branch", &branchID, "code_pushed",
		"Code pushed to "+branch, map[string]interface{}{"branch": branch, "commit_sha": sha, "work_item_id": linked})
	return nil
}

type prSyncLabel struct {
	ID          int64  `json:"id"`
	Name        string `json:"name"`
	Color       string `json:"color"`
	Description string `json:"description"`
}

type prSyncInput struct {
	Number                     int
	Title                      string
	Description                string
	Branch                     string
	TargetBranch               string
	Author                     string
	State                      string
	Merged                     bool
	MergeSHA                   string
	HeadSHA                    string
	BaseSHA                    string
	HTMLURL                    string
	ReviewStatus               string
	LabelsJSON                 []byte
	RequestedReviewersJSON     []byte
	RequestedReviewerTeamsJSON []byte
	Additions                  *int
	Deletions                  *int
	ChangedFiles               *int
	Comments                   *int
	Draft                      *bool
	Mergeable                  *bool
	ClosedAt                   *time.Time
	MergedAt                   *time.Time
	MergedBy                   string
	CreatedAt                  time.Time
	UpdatedAt                  time.Time
}

func pullRequestProjectionStatus(state string, merged bool, draft *bool) string {
	switch {
	case merged:
		return "merged"
	case strings.EqualFold(state, "closed"):
		return "closed"
	case draft != nil && *draft, strings.EqualFold(state, "draft"):
		return "draft"
	case strings.TrimSpace(state) == "":
		return ""
	default:
		return "open"
	}
}

func syncPullRequest(ctx context.Context, db *pgxpool.Pool, eventsClient *events.Client, repo workspaceRepo, in prSyncInput) (uuid.UUID, error) {
	if in.Number <= 0 {
		return uuid.Nil, nil
	}
	if in.TargetBranch == "" {
		in.TargetBranch = repo.DefaultBranch
	}
	itemID := inferWorkItem(ctx, db, repo.ProjectID, in.Branch+" "+in.Title)
	branchID, linked := uuid.Nil, itemID
	if in.Branch != "" {
		var linkedPtr *uuid.UUID
		if err := db.QueryRow(ctx, `
			INSERT INTO git_branches (repository_id, work_item_id, name, head_commit_sha)
			VALUES ($1,$2,$3,$4)
			ON CONFLICT (repository_id, name) DO UPDATE SET
				head_commit_sha=CASE WHEN EXCLUDED.head_commit_sha<>'' THEN EXCLUDED.head_commit_sha ELSE git_branches.head_commit_sha END,
				work_item_id=COALESCE(EXCLUDED.work_item_id, git_branches.work_item_id), updated_at=NOW()
			RETURNING id, work_item_id`, repo.RepositoryID, itemID, in.Branch, in.HeadSHA).Scan(&branchID, &linkedPtr); err != nil {
			return uuid.Nil, err
		}
		linked = linkedPtr
	}
	status := pullRequestProjectionStatus(in.State, in.Merged, in.Draft)
	review := strings.ToLower(strings.TrimSpace(in.ReviewStatus))
	if review != "approved" && review != "changes_requested" {
		review = "pending"
	}
	var prID uuid.UUID
	var mergedAt interface{}
	if in.MergedAt != nil && !in.MergedAt.IsZero() {
		mergedAt = in.MergedAt.UTC()
	} else if in.Merged {
		if !in.UpdatedAt.IsZero() {
			mergedAt = in.UpdatedAt.UTC()
		} else {
			mergedAt = time.Now().UTC()
		}
	}
	createdAt := in.CreatedAt
	if createdAt.IsZero() {
		createdAt = time.Now().UTC()
	}
	updatedAt := in.UpdatedAt
	if updatedAt.IsZero() {
		updatedAt = createdAt
	}
	var labelsArg interface{}
	if in.LabelsJSON != nil {
		labelsArg = in.LabelsJSON
	}
	var reviewersArg interface{}
	if in.RequestedReviewersJSON != nil {
		reviewersArg = in.RequestedReviewersJSON
	}
	var reviewerTeamsArg interface{}
	if in.RequestedReviewerTeamsJSON != nil {
		reviewerTeamsArg = in.RequestedReviewerTeamsJSON
	}
	err := db.QueryRow(ctx, `
		INSERT INTO pull_requests (repository_id, work_item_id, number, title, description, source_branch_id,
			target_branch, author, author_id, status, review_status, merge_commit_sha, merged_at,
			labels, requested_reviewers, requested_reviewer_teams, head_sha, base_sha, source_branch, html_url,
			additions, deletions, changed_files, comments_count, draft, mergeable,
			closed_at, merged_by, created_at, updated_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,
			(SELECT id FROM users WHERE lower(username)=lower($8::varchar) LIMIT 1),
			$9,$10,$11,$12,
			COALESCE($13::jsonb, '[]'::jsonb), COALESCE($14::jsonb, '[]'::jsonb),
			COALESCE($15::jsonb, '[]'::jsonb),
			$16,$17,$18,$19,
			COALESCE($20::int, 0), COALESCE($21::int, 0), COALESCE($22::int, 0), COALESCE($23::int, 0),
			COALESCE($24::bool, FALSE), COALESCE($25::bool, FALSE),
			$26, COALESCE($27, ''), $28, $29)
		ON CONFLICT (repository_id, number) DO UPDATE SET
			work_item_id=COALESCE(EXCLUDED.work_item_id, pull_requests.work_item_id),
			title=CASE WHEN EXCLUDED.title<>'' THEN EXCLUDED.title ELSE pull_requests.title END,
			description=CASE WHEN EXCLUDED.description<>'' THEN EXCLUDED.description ELSE pull_requests.description END,
			source_branch_id=COALESCE(EXCLUDED.source_branch_id, pull_requests.source_branch_id),
			target_branch=CASE WHEN EXCLUDED.target_branch<>'' THEN EXCLUDED.target_branch ELSE pull_requests.target_branch END,
			author=CASE WHEN EXCLUDED.author<>'' THEN EXCLUDED.author ELSE pull_requests.author END,
			author_id=COALESCE(pull_requests.author_id, EXCLUDED.author_id),
			status=CASE WHEN EXCLUDED.status<>'' THEN EXCLUDED.status ELSE pull_requests.status END,
			review_status=CASE WHEN EXCLUDED.review_status<>'pending' THEN EXCLUDED.review_status ELSE pull_requests.review_status END,
			merge_commit_sha=CASE WHEN EXCLUDED.merge_commit_sha<>'' THEN EXCLUDED.merge_commit_sha ELSE pull_requests.merge_commit_sha END,
			merged_at=COALESCE(EXCLUDED.merged_at, pull_requests.merged_at),
			labels=CASE WHEN $13::jsonb IS NULL THEN pull_requests.labels ELSE $13::jsonb END,
			requested_reviewers=CASE WHEN pull_requests.requested_reviewers IS NULL OR pull_requests.requested_reviewers='[]'::jsonb THEN COALESCE($14::jsonb, pull_requests.requested_reviewers) ELSE pull_requests.requested_reviewers END,
			requested_reviewer_teams=CASE WHEN pull_requests.requested_reviewer_teams IS NULL OR pull_requests.requested_reviewer_teams='[]'::jsonb THEN COALESCE($15::jsonb, pull_requests.requested_reviewer_teams) ELSE pull_requests.requested_reviewer_teams END,
			head_sha=CASE WHEN EXCLUDED.head_sha<>'' THEN EXCLUDED.head_sha ELSE pull_requests.head_sha END,
			base_sha=CASE WHEN EXCLUDED.base_sha<>'' THEN EXCLUDED.base_sha ELSE pull_requests.base_sha END,
			source_branch=CASE WHEN EXCLUDED.source_branch<>'' THEN EXCLUDED.source_branch ELSE pull_requests.source_branch END,
			html_url=CASE WHEN EXCLUDED.html_url<>'' THEN EXCLUDED.html_url ELSE pull_requests.html_url END,
			additions=COALESCE($20::int, pull_requests.additions),
			deletions=COALESCE($21::int, pull_requests.deletions),
			changed_files=COALESCE($22::int, pull_requests.changed_files),
			comments_count=COALESCE($23::int, pull_requests.comments_count),
			draft=COALESCE($24::bool, pull_requests.draft),
			mergeable=COALESCE($25::bool, pull_requests.mergeable),
			closed_at=COALESCE(EXCLUDED.closed_at, pull_requests.closed_at),
			merged_by=CASE WHEN EXCLUDED.merged_by<>'' THEN EXCLUDED.merged_by ELSE pull_requests.merged_by END,
			updated_at=GREATEST(pull_requests.updated_at, EXCLUDED.updated_at)
		RETURNING id`,
		repo.RepositoryID, linked, in.Number, in.Title, in.Description, nullUUID(branchID),
		in.TargetBranch, in.Author, status, review, in.MergeSHA, mergedAt,
		labelsArg, reviewersArg, reviewerTeamsArg, in.HeadSHA, in.BaseSHA, in.Branch, in.HTMLURL,
		in.Additions, in.Deletions, in.ChangedFiles, in.Comments,
		in.Draft, in.Mergeable, in.ClosedAt, in.MergedBy, createdAt.UTC(), updatedAt.UTC()).Scan(&prID)
	if err != nil {
		return uuid.Nil, err
	}
	if err := seedWebhookPullRequestAssignments(ctx, db, prID); err != nil {
		return uuid.Nil, err
	}
	_, _ = db.Exec(ctx, `
		UPDATE pr_reviews r SET stale=TRUE, updated_at=NOW()
		FROM pull_requests p
		WHERE r.pull_request_id=p.id AND p.id=$1 AND r.state='approved'
		  AND r.dismissed_at IS NULL AND r.stale=FALSE
		  AND p.head_sha<>'' AND r.commit_sha<>p.head_sha`, prID)
	if refreshed, refreshErr := refreshPullRequestReviewStatus(ctx, db, prID); refreshErr == nil {
		review = refreshed
	}
	if in.Merged {
		if branchID != uuid.Nil {
			_, _ = db.Exec(ctx, `UPDATE git_branches SET status='merged', merged_at=COALESCE(merged_at,NOW()), updated_at=NOW() WHERE id=$1`, branchID)
		}
		if linked != nil {
			_, _ = db.Exec(ctx, `UPDATE work_items SET status=CASE WHEN type='bug' THEN 'fixed' ELSE 'in_review' END,
				updated_at=NOW() WHERE id=$1 AND status NOT IN ('done','closed','cancelled','verified','fixed')`, *linked)
		}
		// CI results are created only by the Gitea Actions reconciliation
		// path. A merge is not a build and must not fabricate a queued status.
	}
	workspaceNotify(ctx, db, eventsClient, repo.ProjectID, "pull_request", &prID, "synced",
		fmt.Sprintf("PR #%d is %s", in.Number, status), map[string]interface{}{
			"number": in.Number, "status": status, "review_status": review,
			"work_item_id": linked, "merge_commit_sha": in.MergeSHA,
		})
	return prID, nil
}

func seedWebhookPullRequestAssignments(ctx context.Context, db *pgxpool.Pool, prID uuid.UUID) error {
	if _, err := db.Exec(ctx, `
		INSERT INTO pr_review_assignments
			(pull_request_id, reviewer_id, reviewer, reviewer_name, assigned_by)
		SELECT DISTINCT ON (lower(TRIM(item.login)))
			p.id, u.id, TRIM(item.login),
			COALESCE(NULLIF(u.display_name, ''), TRIM(item.login)), NULL::uuid
		FROM pull_requests p
		CROSS JOIN LATERAL jsonb_array_elements_text(
			CASE WHEN jsonb_typeof(p.requested_reviewers) = 'array'
			     THEN p.requested_reviewers ELSE '[]'::jsonb END
		) AS item(login)
		LEFT JOIN users u ON lower(u.username) = lower(TRIM(item.login))
		WHERE p.id = $1 AND TRIM(item.login) <> ''
		ORDER BY lower(TRIM(item.login))
		ON CONFLICT DO NOTHING`, prID); err != nil {
		return err
	}
	if _, err := db.Exec(ctx, `
		INSERT INTO pr_review_assignments
			(pull_request_id, team_id, team_name, assigned_by)
		SELECT DISTINCT
			p.id, t.id, COALESCE(t.name, TRIM(item.team)), NULL::uuid
		FROM pull_requests p
		JOIN git_repositories r ON r.id = p.repository_id
		CROSS JOIN LATERAL jsonb_array_elements_text(
			CASE WHEN jsonb_typeof(p.requested_reviewer_teams) = 'array'
			     THEN p.requested_reviewer_teams ELSE '[]'::jsonb END
		) AS item(team)
		LEFT JOIN review_teams t
			ON t.project_id = r.project_id
			AND (
				lower(t.slug) = lower(TRIM(item.team))
				OR lower(t.name) = lower(TRIM(item.team))
				OR lower(t.slug) = lower(regexp_replace(TRIM(item.team), '^.*/', ''))
				OR lower(t.name) = lower(regexp_replace(TRIM(item.team), '^.*/', ''))
			)
		WHERE p.id = $1 AND TRIM(item.team) <> ''
		ON CONFLICT DO NOTHING`, prID); err != nil {
		return err
	}
	return nil
}

type providerReviewInput struct {
	ProviderID   int64
	Reviewer     string
	ReviewerName string
	State        string
	Body         string
	CommitSHA    string
	SubmittedAt  time.Time
	UpdatedAt    time.Time
	Dismissed    bool
}

func mapWebhookReviewState(state string, dismissed bool) string {
	if dismissed {
		return "dismissed"
	}
	switch strings.ToLower(strings.TrimSpace(state)) {
	case "approved":
		return "approved"
	case "rejected", "request_changes", "requested_changes", "changes_requested":
		return "changes_requested"
	case "commented", "comment", "comments":
		return "commented"
	case "dismissed":
		return "dismissed"
	default:
		return ""
	}
}

// upsertProviderReview writes a Gitea review into the first-class review table
// and recomputes the pull request review status from server-side identities.
func upsertProviderReview(ctx context.Context, db *pgxpool.Pool, prID uuid.UUID, in providerReviewInput) error {
	if in.ProviderID <= 0 {
		return nil
	}
	state := mapWebhookReviewState(in.State, in.Dismissed)
	if state == "" {
		return nil
	}
	submittedAt := in.SubmittedAt
	if submittedAt.IsZero() {
		submittedAt = in.UpdatedAt
	}
	if submittedAt.IsZero() {
		submittedAt = time.Now().UTC()
	}
	updatedAt := in.UpdatedAt
	if updatedAt.IsZero() {
		updatedAt = submittedAt
	}
	var headSHA string
	err := db.QueryRow(ctx, `SELECT COALESCE(head_sha, '') FROM pull_requests WHERE id=$1`, prID).Scan(&headSHA)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	stale := state == "approved" && strings.TrimSpace(headSHA) != "" &&
		strings.TrimSpace(in.CommitSHA) != strings.TrimSpace(headSHA)
	var dismissedAt any
	if state == "dismissed" {
		dismissedAt = updatedAt.UTC()
	}
	if _, err := db.Exec(ctx, `
		INSERT INTO pr_reviews (
			pull_request_id, reviewer_id, reviewer, reviewer_name, provider, provider_id,
			state, body, commit_sha, stale, dismissed_at, submitted_at, created_at, updated_at
		)
		VALUES ($1, (SELECT id FROM users WHERE lower(username)=lower($2::varchar) LIMIT 1), $2, $3,
			'gitea', $4, $5, $6, $7, $8, $9, $10, NOW(), $11)
		ON CONFLICT (pull_request_id, provider, provider_id) WHERE provider_id IS NOT NULL
		DO UPDATE SET
			reviewer_id = COALESCE(pr_reviews.reviewer_id, EXCLUDED.reviewer_id),
			reviewer = EXCLUDED.reviewer,
			reviewer_name = EXCLUDED.reviewer_name,
			state = EXCLUDED.state,
			body = EXCLUDED.body,
			commit_sha = EXCLUDED.commit_sha,
			stale = EXCLUDED.stale,
			dismissed_at = COALESCE(pr_reviews.dismissed_at, EXCLUDED.dismissed_at),
			updated_at = EXCLUDED.updated_at`,
		prID, in.Reviewer, in.ReviewerName, in.ProviderID, state, in.Body,
		in.CommitSHA, stale, dismissedAt, submittedAt.UTC(), updatedAt.UTC()); err != nil {
		return err
	}
	_, _ = db.Exec(ctx, `
		UPDATE pr_reviews r SET stale=TRUE, updated_at=NOW()
		FROM pull_requests p
		WHERE r.pull_request_id=p.id AND p.id=$1 AND r.state='approved'
		  AND r.dismissed_at IS NULL AND r.stale=FALSE
		  AND p.head_sha<>'' AND r.commit_sha<>p.head_sha`, prID)
	_, err = refreshPullRequestReviewStatus(ctx, db, prID)
	return err
}

// refreshPullRequestReviewStatus derives pull_requests.review_status from the
// latest decisive review per reviewer, excluding stale and self approvals.
func refreshPullRequestReviewStatus(ctx context.Context, db *pgxpool.Pool, prID uuid.UUID) (string, error) {
	var author, authorID, headSHA string
	var rawSettings []byte
	err := db.QueryRow(ctx, `
		SELECT COALESCE(p.author, ''), COALESCE(p.author_id::text, ''), COALESCE(p.head_sha, ''),
		       COALESCE(pr.settings, '{}'::jsonb)
		FROM pull_requests p
		JOIN git_repositories r ON r.id=p.repository_id
		JOIN projects pr ON pr.id=r.project_id
		WHERE p.id=$1`, prID).Scan(&author, &authorID, &headSHA, &rawSettings)
	if errors.Is(err, pgx.ErrNoRows) {
		return "pending", nil
	}
	if err != nil {
		return "", err
	}
	var settings struct {
		MergePolicy struct {
			AllowSelfApproval bool `json:"allow_self_approval"`
		} `json:"merge_policy"`
	}
	_ = json.Unmarshal(rawSettings, &settings)
	rows, err := db.Query(ctx, `
		SELECT COALESCE(reviewer_id::text, ''), reviewer, reviewer_name, state, commit_sha, stale
		FROM pr_reviews
		WHERE pull_request_id=$1 AND state <> 'commented'
		ORDER BY submitted_at ASC, created_at ASC, id ASC`, prID)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	type decision struct {
		reviewerID, reviewer, reviewerName, state, commitSHA string
		stale                                                bool
	}
	latest := map[string]decision{}
	for rows.Next() {
		var d decision
		if err := rows.Scan(&d.reviewerID, &d.reviewer, &d.reviewerName, &d.state, &d.commitSHA, &d.stale); err != nil {
			return "", err
		}
		key := strings.ToLower(strings.TrimSpace(d.reviewer))
		if d.reviewerID != "" {
			key = "id:" + d.reviewerID
		}
		latest[key] = d
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	changesRequested, approved := false, false
	for _, d := range latest {
		switch strings.ToLower(strings.TrimSpace(d.state)) {
		case "changes_requested":
			changesRequested = true
		case "approved":
			if d.stale {
				continue
			}
			if strings.TrimSpace(headSHA) != "" && strings.TrimSpace(d.commitSHA) != strings.TrimSpace(headSHA) {
				continue
			}
			self := (authorID != "" && d.reviewerID == authorID) ||
				(strings.TrimSpace(author) != "" && (strings.EqualFold(author, d.reviewer) || strings.EqualFold(author, d.reviewerName)))
			if self && !settings.MergePolicy.AllowSelfApproval {
				continue
			}
			approved = true
		}
	}
	status := "pending"
	if changesRequested {
		status = "changes_requested"
	} else if approved {
		status = "approved"
	}
	if _, err := db.Exec(ctx, `UPDATE pull_requests SET review_status=$2 WHERE id=$1 AND review_status<>$2`, prID, status); err != nil {
		return "", err
	}
	return status, nil
}

func syncBuild(ctx context.Context, db *pgxpool.Pool, eventsClient *events.Client, repo workspaceRepo, in ciSyncInput) (uuid.UUID, error) {
	status := normalizeBuildStatus(in.Status, in.Conclusion)
	if status == "" {
		status = "queued"
	}
	var buildID uuid.UUID
	var currentStatus string
	var currentAttempt int
	var found bool
	if in.ExternalID != "" {
		err := db.QueryRow(ctx, `SELECT id, status, attempt FROM builds
			WHERE repository_id=$1 AND external_id=$2 ORDER BY created_at DESC LIMIT 1`,
			repo.RepositoryID, in.ExternalID).Scan(&buildID, &currentStatus, &currentAttempt)
		found = err == nil
	}
	if !found && in.CommitSHA != "" {
		err := db.QueryRow(ctx, `SELECT id, status, attempt FROM builds
			WHERE project_id=$1 AND commit_sha=$2 AND COALESCE(external_id,'')=''
			ORDER BY created_at DESC LIMIT 1`, repo.ProjectID, in.CommitSHA).Scan(&buildID, &currentStatus, &currentAttempt)
		found = err == nil
	}
	attempt := in.Attempt
	if attempt <= 0 {
		attempt = 1
	}
	// Provider events can arrive out of order. A terminal result wins over a
	// late queued/running observation of the same attempt, while a new attempt
	// starts a fresh lifecycle.
	if found && attempt < currentAttempt {
		return buildID, nil
	}
	if found && attempt == currentAttempt && isTerminalBuildStatus(currentStatus) && !isTerminalBuildStatus(status) {
		status = currentStatus
	}
	metadata := []byte("{}")
	if len(in.Metadata) > 0 {
		metadata, _ = json.Marshal(in.Metadata)
	}
	startedAt := in.StartedAt
	completedAt := in.CompletedAt
	if completedAt == nil && isTerminalBuildStatus(status) && (!found || !isTerminalBuildStatus(currentStatus)) {
		// Only the transition into a terminal state gets the observation time.
		// A repeated terminal observation keeps the first completion timestamp.
		now := time.Now().UTC()
		completedAt = &now
	}
	if startedAt == nil && (status == "running" || isTerminalBuildStatus(status)) && !found {
		// The provider did not expose a start time; the first observation is
		// the only honest timestamp available.
		now := time.Now().UTC()
		startedAt = &now
	}
	durationMS := int64(0)
	if startedAt != nil && completedAt != nil && completedAt.After(*startedAt) {
		durationMS = completedAt.Sub(*startedAt).Milliseconds()
	} else if in.DurationMS > 0 {
		durationMS = in.DurationMS
	}
	statusChanged := !found || status != currentStatus || attempt != currentAttempt
	if found {
		_, err := db.Exec(ctx, `
			UPDATE builds SET status=$2::varchar, logs_url=COALESCE(NULLIF($3,''), logs_url),
				external_id=COALESCE(NULLIF($4,''), external_id), number=COALESCE(NULLIF($5,''), number),
				provider=COALESCE(NULLIF($6,''), provider),
				metadata=builds.metadata || $7::jsonb,
				attempt=$8,
				trigger_event=CASE WHEN $8 > attempt THEN $9::varchar ELSE COALESCE(NULLIF($9,''), trigger_event) END,
				trigger_actor=CASE WHEN $8 > attempt THEN $10::varchar ELSE COALESCE(NULLIF($10,''), trigger_actor) END,
				pull_request_id=COALESCE($11, pull_request_id),
				work_item_id=COALESCE($12, work_item_id),
				started_at=CASE WHEN $8 > attempt THEN $13 ELSE COALESCE($13, started_at,
					CASE WHEN $2::varchar IN ('running','success','failure','cancelled','timed_out') THEN NOW() END) END,
				completed_at=CASE WHEN $8 > attempt THEN $14 ELSE COALESCE($14, completed_at,
					CASE WHEN $2::varchar IN ('success','failure','cancelled','timed_out') THEN NOW() END) END,
				duration_ms=CASE WHEN $8 > attempt THEN NULLIF($15::bigint,0)
					ELSE COALESCE(NULLIF($15::bigint,0), duration_ms) END,
				evidence_synced_at=CASE WHEN $8 > attempt THEN NULL ELSE evidence_synced_at END,
				evidence_status=CASE WHEN $8 > attempt THEN '' ELSE evidence_status END,
				last_seen_at=NOW(), updated_at=NOW()
			WHERE id=$1`, buildID, status, in.LogsURL, in.ExternalID, in.Number, in.Provider, metadata,
			attempt, in.TriggerEvent, in.TriggerActor, in.PullRequestID, in.WorkItemID,
			startedAt, completedAt, durationMS)
		if err != nil {
			return uuid.Nil, err
		}
	} else {
		provider := in.Provider
		if provider == "" {
			provider = "generic-ci"
		}
		err := db.QueryRow(ctx, `
			INSERT INTO builds (project_id, repository_id, commit_sha, branch, provider, external_id, number,
				status, logs_url, metadata, started_at, completed_at, attempt, trigger_event, trigger_actor,
				pull_request_id, work_item_id, duration_ms, last_seen_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8::varchar,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,NOW())
			RETURNING id`, repo.ProjectID, repo.RepositoryID, in.CommitSHA, in.Branch, provider,
			in.ExternalID, in.Number, status, in.LogsURL, metadata, startedAt, completedAt, attempt,
			in.TriggerEvent, in.TriggerActor, in.PullRequestID, in.WorkItemID, durationMS).Scan(&buildID)
		if err != nil {
			return uuid.Nil, err
		}
	}
	if statusChanged {
		workspaceNotify(ctx, db, eventsClient, repo.ProjectID, "build", &buildID, "status_changed",
			"Build "+status, map[string]interface{}{"status": status, "commit_sha": in.CommitSHA, "branch": in.Branch, "attempt": attempt})
	}
	// Deployment records are written only by the Argo CD reconciliation path.
	return buildID, nil
}

func isTerminalBuildStatus(status string) bool {
	switch status {
	case "success", "failure", "cancelled", "timed_out":
		return true
	}
	return false
}

type ciSyncInput struct {
	CommitSHA     string
	Branch        string
	Status        string
	Conclusion    string
	ExternalID    string
	Number        string
	LogsURL       string
	Provider      string
	Metadata      map[string]interface{}
	Attempt       int
	TriggerEvent  string
	TriggerActor  string
	PullRequestID *uuid.UUID
	WorkItemID    *uuid.UUID
	StartedAt     *time.Time
	CompletedAt   *time.Time
	DurationMS    int64
}

type argoSyncInput struct {
	ProjectID        uuid.UUID
	AppName          string
	Environment      string
	SyncStatus       string
	HealthStatus     string
	Revision         string
	TargetRevision   string
	CommitSHA        string
	RepoURL          string
	Path             string
	Chart            string
	Images           []string
	HealthMessage    string
	OperationPhase   string
	OperationMessage string
	Message          string
	Resources        []cdengine.ArgoResource
	Details          map[string]interface{}
	ObservedVia      string
	ObservedAt       time.Time
	StartedAt        *time.Time
	CompletedAt      *time.Time
}

// syncArgo records one observation of an Argo CD Application. It is the only
// writer of deployment state: callers pass provider values, never a user edit.
//
// The write is idempotent. A per-application advisory lock serializes webhook
// and polling observations, last_observed_at advances on every successful
// pass, and activity events plus the append-only deployment_syncs history are
// written only when the provider state actually changed.
func syncArgo(ctx context.Context, db *pgxpool.Pool, eventsClient *events.Client, auditLogger *audit.Logger, in argoSyncInput) (uuid.UUID, bool, error) {
	var projectID uuid.UUID
	if in.ProjectID != uuid.Nil {
		projectID = in.ProjectID
	} else if in.AppName != "" {
		_ = db.QueryRow(ctx, `SELECT id FROM projects WHERE app_name=$1 LIMIT 1`, in.AppName).Scan(&projectID)
	}
	if projectID == uuid.Nil {
		return uuid.Nil, false, ErrProjectNotFound
	}
	appName := strings.TrimSpace(in.AppName)
	if appName == "" {
		_ = db.QueryRow(ctx, `SELECT app_name FROM projects WHERE id=$1`, projectID).Scan(&appName)
	}
	envName := strings.TrimSpace(in.Environment)
	var envID uuid.UUID
	if envName != "" {
		_ = db.QueryRow(ctx, `SELECT id FROM environments WHERE project_id=$1 AND (lower(name)=lower($2) OR type=lower($2)) ORDER BY position DESC LIMIT 1`, projectID, envName).Scan(&envID)
	}
	if envID == uuid.Nil {
		_ = db.QueryRow(ctx, `SELECT id FROM environments WHERE project_id=$1 ORDER BY position DESC LIMIT 1`, projectID).Scan(&envID)
	}
	if envID == uuid.Nil {
		return uuid.Nil, false, fmt.Errorf("no environment configured for project %s", projectID)
	}

	liveRevision := strings.TrimSpace(in.Revision)
	if liveRevision == "" {
		liveRevision = strings.TrimSpace(in.CommitSHA)
	}
	targetRevision := strings.TrimSpace(in.TargetRevision)
	if targetRevision == "" {
		targetRevision = liveRevision
	}
	commitSHA := firstNonEmpty(in.CommitSHA, commitSHAFromRevision(liveRevision), commitSHAFromRevision(targetRevision))
	var buildID *uuid.UUID
	if commitSHA != "" {
		var id uuid.UUID
		if err := db.QueryRow(ctx, `SELECT id FROM builds WHERE project_id=$1 AND commit_sha=$2 ORDER BY created_at DESC LIMIT 1`, projectID, commitSHA).Scan(&id); err == nil {
			buildID = &id
		}
	}

	status, health := mapArgoStatus(in.SyncStatus, in.HealthStatus)
	syncStatus := normalizeArgoSyncStatus(in.SyncStatus)
	observedAt := in.ObservedAt
	if observedAt.IsZero() {
		observedAt = time.Now().UTC()
	}
	version := liveRevision
	if len(version) > 12 {
		version = version[:12]
	}
	if version == "" {
		version = truncateText(targetRevision, 12)
	}
	details := argoEvidenceDetails(in, commitSHA)
	detailsJSON, _ := json.Marshal(details)
	imagesJSON, _ := json.Marshal(normalizeArgoImages(in.Images))

	tx, err := db.Begin(ctx)
	if err != nil {
		return uuid.Nil, false, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	// Serialize observations of the same application revision across replicas.
	// A webhook and a poll can arrive at the same time; without this lock both
	// would see no row and create duplicate deployment history.
	lockKey := projectID.String() + "|" + envID.String() + "|" + appName + "|" + liveRevision
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1))`, lockKey); err != nil {
		return uuid.Nil, false, err
	}

	var deploymentID uuid.UUID
	var prevStatus, prevHealth, prevSync, prevRevision, prevTarget string
	baseQuery := `SELECT id, status, health_status, sync_status, COALESCE(argo_revision,''), COALESCE(target_revision,'')
		FROM deployments WHERE project_id=$1 AND environment_id=$2`
	var scanErr error
	switch {
	case liveRevision != "":
		scanErr = tx.QueryRow(ctx, baseQuery+` AND argo_app=$3 AND argo_revision=$4
			ORDER BY created_at DESC LIMIT 1 FOR UPDATE`, projectID, envID, appName, liveRevision).
			Scan(&deploymentID, &prevStatus, &prevHealth, &prevSync, &prevRevision, &prevTarget)
	case buildID != nil:
		scanErr = tx.QueryRow(ctx, baseQuery+` AND (argo_app=$3 OR build_id=$4)
			ORDER BY created_at DESC LIMIT 1 FOR UPDATE`, projectID, envID, appName, *buildID).
			Scan(&deploymentID, &prevStatus, &prevHealth, &prevSync, &prevRevision, &prevTarget)
	default:
		scanErr = tx.QueryRow(ctx, baseQuery+` AND argo_app=$3
			ORDER BY created_at DESC LIMIT 1 FOR UPDATE`, projectID, envID, appName).
			Scan(&deploymentID, &prevStatus, &prevHealth, &prevSync, &prevRevision, &prevTarget)
	}

	isNew := errors.Is(scanErr, pgx.ErrNoRows)
	if scanErr != nil && !isNew {
		return uuid.Nil, false, scanErr
	}
	changed := isNew
	if isNew {
		var previousDeploymentID *uuid.UUID
		var previousID uuid.UUID
		if prevErr := tx.QueryRow(ctx, `
			SELECT id FROM deployments WHERE project_id=$1 AND environment_id=$2
			ORDER BY COALESCE(last_observed_at, created_at) DESC, created_at DESC LIMIT 1`,
			projectID, envID).Scan(&previousID); prevErr == nil {
			previousDeploymentID = &previousID
		} else if !errors.Is(prevErr, pgx.ErrNoRows) {
			return uuid.Nil, false, prevErr
		}
		err = tx.QueryRow(ctx, `
			INSERT INTO deployments (project_id, environment_id, build_id, status, health_status, sync_status,
				version, argo_app, argo_revision, target_revision, source_repo_url, source_path, images,
				metadata, previous_deployment_id, started_at, completed_at, last_observed_at, observed_via)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13::jsonb,$14::jsonb,$15,$16,$17,$18,$19)
			RETURNING id`,
			projectID, envID, buildID, status, health, syncStatus, version, appName, liveRevision,
			targetRevision, in.RepoURL, in.Path, imagesJSON, detailsJSON, previousDeploymentID,
			in.StartedAt, in.CompletedAt, observedAt, in.ObservedVia).Scan(&deploymentID)
	} else {
		changed = prevStatus != status || prevHealth != health || prevSync != syncStatus ||
			prevRevision != liveRevision || prevTarget != targetRevision
		_, err = tx.Exec(ctx, `
			UPDATE deployments SET status=$2::varchar, health_status=$3::varchar, sync_status=$4::varchar,
				version=CASE WHEN $5::text <> '' THEN $5::text ELSE version END,
				argo_app=CASE WHEN $6::text <> '' THEN $6::text ELSE argo_app END,
				argo_revision=CASE WHEN $7::text <> '' THEN $7::text ELSE argo_revision END,
				target_revision=CASE WHEN $8::text <> '' THEN $8::text ELSE target_revision END,
				source_repo_url=CASE WHEN $9::text <> '' THEN $9::text ELSE source_repo_url END,
				source_path=CASE WHEN $10::text <> '' THEN $10::text ELSE source_path END,
				images=$11::jsonb,
				metadata=metadata || $12::jsonb,
				build_id=COALESCE($13::uuid, build_id),
				started_at=COALESCE($14, started_at),
				completed_at=CASE WHEN $2::varchar IN ('healthy','degraded','failed','rolled_back','cancelled')
					THEN COALESCE($15, completed_at, NOW()) ELSE COALESCE($15, completed_at) END,
				last_observed_at=$16,
				observed_via=CASE WHEN $17::text <> '' THEN $17::text ELSE observed_via END,
				updated_at=NOW()
			WHERE id=$1`, deploymentID, status, health, syncStatus, version, appName, liveRevision,
			targetRevision, in.RepoURL, in.Path, imagesJSON, detailsJSON, buildID,
			in.StartedAt, in.CompletedAt, observedAt, in.ObservedVia)
	}
	if err != nil {
		return uuid.Nil, false, err
	}

	// Append an immutable sync observation only when the provider state
	// changed. Repeated polling of a stable application adds no history rows.
	var lastSync, lastHealth, lastRevision, lastTarget string
	historyErr := tx.QueryRow(ctx, `
		SELECT sync_status, health_status, revision, target_revision
		FROM deployment_syncs WHERE deployment_id=$1
		ORDER BY observed_at DESC, created_at DESC LIMIT 1`, deploymentID).
		Scan(&lastSync, &lastHealth, &lastRevision, &lastTarget)
	if errors.Is(historyErr, pgx.ErrNoRows) ||
		(historyErr == nil && (lastSync != syncStatus || lastHealth != health ||
			lastRevision != liveRevision || lastTarget != targetRevision)) {
		_, err = tx.Exec(ctx, `
			INSERT INTO deployment_syncs (deployment_id, app_name, sync_status, health_status, revision,
				target_revision, source_repo_url, source_path, images, details, observed_via, observed_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9::jsonb,$10::jsonb,$11,$12)`,
			deploymentID, appName, syncStatus, health, liveRevision, targetRevision, in.RepoURL,
			in.Path, imagesJSON, detailsJSON, in.ObservedVia, observedAt)
	} else if historyErr != nil {
		return uuid.Nil, false, historyErr
	}
	if err != nil {
		return uuid.Nil, false, err
	}

	if in.HealthStatus != "" {
		var latestStatus string
		_ = tx.QueryRow(ctx, `
			SELECT status FROM health_checks WHERE deployment_id=$1
			ORDER BY checked_at DESC LIMIT 1`, deploymentID).Scan(&latestStatus)
		if latestStatus != health {
			httpStatus := 200
			if strings.EqualFold(in.HealthStatus, "Degraded") || strings.EqualFold(in.HealthStatus, "Missing") ||
				syncStatus == "out_of_sync" {
				httpStatus = 503
			}
			if _, err := tx.Exec(ctx, `
				INSERT INTO health_checks (deployment_id, url, status, http_status, details, checked_at)
				VALUES ($1,$2,$3,$4,$5::jsonb,$6)`, deploymentID, "", health, httpStatus, detailsJSON, observedAt); err != nil {
				return uuid.Nil, false, err
			}
		}
	}

	settlements, err := settleDeliveryOperations(ctx, tx, projectID, envID, deploymentID,
		liveRevision, commitSHA, status, health, in.HealthMessage, observedAt)
	if err != nil {
		return uuid.Nil, false, err
	}

	if err := tx.Commit(ctx); err != nil {
		return uuid.Nil, false, err
	}
	for _, settlement := range settlements {
		switch settlement.entityType {
		case "promotion":
			metrics.Default().ObserveDeliveryPromotion(settlement.status)
		case "deployment_rollback":
			metrics.Default().ObserveDeliveryRollback(settlement.status)
		}
		workspaceNotify(ctx, db, eventsClient, projectID, settlement.entityType, &settlement.id,
			settlement.status, settlement.summary, map[string]interface{}{
				"status": settlement.status, "environment_id": envID, "observed_deployment_id": deploymentID,
				"revision": liveRevision, "target_revision": targetRevision, "outcome": settlement.outcome,
			})
		if auditLogger != nil && auditLogger.Enabled() {
			action := "delivery.promotion." + settlement.status
			targetType := "promotion"
			if settlement.entityType == "deployment_rollback" {
				action = "deployment.rollback." + settlement.status
				targetType = "deployment_rollback"
			}
			result := "success"
			if settlement.status == "failed" {
				result = "failure"
			}
			if auditErr := auditLogger.Record(ctx, audit.Entry{
				ActorRole: "system", Action: action, TargetType: targetType,
				TargetID: settlement.id.String(), ProjectID: projectID.String(), Result: result,
				Reason: settlement.outcome, After: map[string]any{
					"status": settlement.status, "environment_id": envID.String(),
					"observed_deployment_id": deploymentID.String(), "revision": liveRevision,
					"target_revision": targetRevision, "outcome": settlement.outcome,
				},
			}); auditErr != nil {
				log.Printf("delivery sync: audit %s failed: %v", action, auditErr)
			}
		}
	}
	if changed {
		workspaceNotify(ctx, db, eventsClient, projectID, "deployment", &deploymentID, "argo_synced",
			"Argo CD "+appName+": "+in.SyncStatus+"/"+in.HealthStatus, map[string]interface{}{
				"app_name": appName, "sync_status": syncStatus, "health_status": in.HealthStatus,
				"revision": liveRevision, "target_revision": targetRevision, "commit_sha": commitSHA,
				"observed_via": in.ObservedVia,
			})
		if eventsClient != nil {
			payload, _ := json.Marshal(map[string]interface{}{
				"app_name": appName, "sync_status": syncStatus, "health_status": in.HealthStatus,
				"environment": in.Environment, "revision": liveRevision,
				"target_revision": targetRevision, "commit_sha": commitSHA,
				"project_id": projectID.String(), "updated_at": observedAt,
			})
			_, _ = eventsClient.Publish(ctx, models.EventEnvelope{
				EventType: "deployment.status_changed", AggregateID: projectID,
				Payload: payload, CreatedAt: observedAt,
			}, 0)
			if strings.EqualFold(in.HealthStatus, "Degraded") {
				_, _ = eventsClient.Publish(ctx, models.EventEnvelope{
					EventType: "deployment.health_degraded", AggregateID: projectID,
					Payload: payload, CreatedAt: observedAt,
				}, 0)
			}
		}
	}
	// Argo CD owns rollback decisions and execution. SPM only records the
	// observed health and never creates a synthetic rollback deployment.
	return deploymentID, changed, nil
}

func revisionMatches(candidate, observed string) bool {
	candidate = strings.TrimSpace(candidate)
	observed = strings.TrimSpace(observed)
	if candidate == "" || observed == "" {
		return false
	}
	if strings.EqualFold(candidate, observed) {
		return true
	}
	if len(observed) >= 7 && strings.HasPrefix(strings.ToLower(candidate), strings.ToLower(observed)) {
		return true
	}
	if len(candidate) >= 7 && strings.HasPrefix(strings.ToLower(observed), strings.ToLower(candidate)) {
		return true
	}
	return false
}

type deliverySettlement struct {
	entityType string
	id         uuid.UUID
	status     string
	outcome    string
	summary    string
}

func argoOperationTerminalStatus(status, health string) string {
	if status == "healthy" && health == "healthy" {
		return "completed"
	}
	switch status {
	case "failed", "degraded", "rolled_back", "cancelled":
		return "failed"
	}
	return ""
}

func settlementOutcome(kind, target, envName, terminal, status, health, message string, observedAt time.Time) string {
	when := observedAt.UTC().Format(time.RFC3339)
	switch kind {
	case "promotion":
		if terminal == "completed" {
			return fmt.Sprintf("Promotion completed: Argo CD observed %s healthy/synced in %s at %s", target, envName, when)
		}
		if terminal == "failed" {
			detail := firstNonEmpty(message, status+"/"+health)
			return fmt.Sprintf("Promotion failed: Argo CD observed %s as %s/%s in %s at %s: %s",
				target, status, health, envName, when, truncateText(detail, 300))
		}
		return fmt.Sprintf("Promotion executing: Argo CD observed %s as %s/%s in %s", target, status, health, envName)
	default:
		if terminal == "completed" {
			return fmt.Sprintf("Rollback completed: Argo CD observed %s healthy/synced in %s at %s", target, envName, when)
		}
		if terminal == "failed" {
			detail := firstNonEmpty(message, status+"/"+health)
			return fmt.Sprintf("Rollback failed: Argo CD observed %s as %s/%s in %s at %s: %s; environment projection records the observed provider state",
				target, status, health, envName, when, truncateText(detail, 300))
		}
		return fmt.Sprintf("Rollback executing: Argo CD observed %s as %s/%s in %s", target, status, health, envName)
	}
}

// settleDeliveryOperations reconciles executing promotions and rollbacks
// against the Argo CD deployment observation written in the same transaction.
// It never changes deployment state; the provider observation is authoritative
// and the control record records the reported outcome.
func settleDeliveryOperations(ctx context.Context, tx pgx.Tx, projectID, envID, deploymentID uuid.UUID, liveRevision, commitSHA, status, health, message string, observedAt time.Time) ([]deliverySettlement, error) {
	var deploymentBuild string
	if err := tx.QueryRow(ctx, `SELECT COALESCE(build_id::text, '') FROM deployments WHERE id=$1`, deploymentID).
		Scan(&deploymentBuild); err != nil {
		return nil, err
	}
	settlements := []deliverySettlement{}

	type executingPromotion struct {
		id                                  uuid.UUID
		buildID, revision, version, envName string
	}
	promotionRows, err := tx.Query(ctx, `
		SELECT p.id, COALESCE(p.build_id::text, ''), p.candidate_revision, p.candidate_version, e.name
		FROM delivery_promotions p JOIN environments e ON e.id = p.target_environment_id
		WHERE p.project_id=$1 AND p.target_environment_id=$2 AND p.status='executing'
		ORDER BY p.created_at FOR UPDATE OF p`, projectID, envID)
	if err != nil {
		return nil, err
	}
	var promotions []executingPromotion
	for promotionRows.Next() {
		var item executingPromotion
		if err := promotionRows.Scan(&item.id, &item.buildID, &item.revision, &item.version, &item.envName); err != nil {
			promotionRows.Close()
			return nil, err
		}
		promotions = append(promotions, item)
	}
	if err := promotionRows.Err(); err != nil {
		promotionRows.Close()
		return nil, err
	}
	promotionRows.Close()
	for _, item := range promotions {
		matched := (item.buildID != "" && deploymentBuild != "" && item.buildID == deploymentBuild) ||
			revisionMatches(item.revision, liveRevision) || revisionMatches(item.revision, commitSHA)
		if !matched {
			continue
		}
		terminal := argoOperationTerminalStatus(status, health)
		target := firstNonEmpty(item.version, truncateText(item.revision, 12), "candidate")
		if terminal == "" {
			outcome := settlementOutcome("promotion", target, item.envName, terminal, status, health, message, observedAt)
			if _, err := tx.Exec(ctx, `
				UPDATE delivery_promotions
				SET observed_deployment_id=$2,
				    outcome=CASE WHEN observed_deployment_id IS DISTINCT FROM $2 OR outcome <> $3 THEN $3 ELSE outcome END,
				    updated_at=CASE WHEN observed_deployment_id IS DISTINCT FROM $2 OR outcome <> $3 THEN NOW() ELSE updated_at END
				WHERE id=$1 AND status='executing'`, item.id, deploymentID, outcome); err != nil {
				return nil, err
			}
			continue
		}
		outcome := settlementOutcome("promotion", target, item.envName, terminal, status, health, message, observedAt)
		tag, err := tx.Exec(ctx, `
			UPDATE delivery_promotions
			SET status=$2, outcome=$3, observed_deployment_id=$4,
			    completed_at=COALESCE(completed_at, $5), updated_at=NOW()
			WHERE id=$1 AND status='executing'`, item.id, terminal, outcome, deploymentID, observedAt)
		if err != nil {
			return nil, err
		}
		if tag.RowsAffected() > 0 {
			settlements = append(settlements, deliverySettlement{
				entityType: "promotion", id: item.id, status: terminal,
				outcome: outcome, summary: outcome,
			})
		}
	}

	type executingRollback struct {
		id                                                                      uuid.UUID
		targetDeploymentID, targetBuild, targetRevision, targetVersion, envName string
	}
	rollbackRows, err := tx.Query(ctx, `
		SELECT r.id, r.target_deployment_id::text, COALESCE(t.build_id::text, ''),
		       COALESCE(t.argo_revision, ''), COALESCE(t.version, ''), e.name
		FROM deployment_rollbacks r
		JOIN deployments t ON t.id = r.target_deployment_id
		JOIN environments e ON e.id = r.environment_id
		WHERE r.project_id=$1 AND r.environment_id=$2 AND r.status='executing'
		ORDER BY r.created_at FOR UPDATE OF r`, projectID, envID)
	if err != nil {
		return nil, err
	}
	var rollbacks []executingRollback
	for rollbackRows.Next() {
		var item executingRollback
		if err := rollbackRows.Scan(&item.id, &item.targetDeploymentID, &item.targetBuild,
			&item.targetRevision, &item.targetVersion, &item.envName); err != nil {
			rollbackRows.Close()
			return nil, err
		}
		rollbacks = append(rollbacks, item)
	}
	if err := rollbackRows.Err(); err != nil {
		rollbackRows.Close()
		return nil, err
	}
	rollbackRows.Close()
	for _, item := range rollbacks {
		matched := deploymentID.String() == item.targetDeploymentID ||
			(item.targetBuild != "" && deploymentBuild != "" && item.targetBuild == deploymentBuild) ||
			revisionMatches(item.targetRevision, liveRevision) || revisionMatches(item.targetRevision, commitSHA)
		if !matched {
			continue
		}
		terminal := argoOperationTerminalStatus(status, health)
		target := firstNonEmpty(item.targetVersion, truncateText(item.targetRevision, 12), "target revision")
		if terminal == "" {
			outcome := settlementOutcome("rollback", target, item.envName, terminal, status, health, message, observedAt)
			if _, err := tx.Exec(ctx, `
				UPDATE deployment_rollbacks
				SET observed_deployment_id=$2,
				    outcome=CASE WHEN observed_deployment_id IS DISTINCT FROM $2 OR outcome <> $3 THEN $3 ELSE outcome END,
				    updated_at=CASE WHEN observed_deployment_id IS DISTINCT FROM $2 OR outcome <> $3 THEN NOW() ELSE updated_at END
				WHERE id=$1 AND status='executing'`, item.id, deploymentID, outcome); err != nil {
				return nil, err
			}
			continue
		}
		outcome := settlementOutcome("rollback", target, item.envName, terminal, status, health, message, observedAt)
		tag, err := tx.Exec(ctx, `
			UPDATE deployment_rollbacks
			SET status=$2, outcome=$3, observed_deployment_id=$4,
			    completed_at=COALESCE(completed_at, $5), updated_at=NOW()
			WHERE id=$1 AND status='executing'`, item.id, terminal, outcome, deploymentID, observedAt)
		if err != nil {
			return nil, err
		}
		if tag.RowsAffected() > 0 {
			settlements = append(settlements, deliverySettlement{
				entityType: "deployment_rollback", id: item.id, status: terminal,
				outcome: outcome, summary: outcome,
			})
		}
	}
	return settlements, nil
}

// normalizeArgoSyncStatus maps the provider vocabulary onto the bounded set the
// database accepts. Drift is a first-class state, not a health guess.
func normalizeArgoSyncStatus(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "synced":
		return "synced"
	case "outofsync", "out_of_sync":
		return "out_of_sync"
	default:
		return "unknown"
	}
}

// argoEvidenceDetails keeps the provider evidence attached to both the current
// deployment and its sync history. Only drift/degraded resources are retained
// so an application with hundreds of resources cannot bloat the snapshot.
func argoEvidenceDetails(in argoSyncInput, commitSHA string) map[string]interface{} {
	details := map[string]interface{}{}
	for key, value := range in.Details {
		if value != nil {
			details[key] = value
		}
	}
	details["observed_via"] = in.ObservedVia
	details["provider_sync_status"] = strings.TrimSpace(in.SyncStatus)
	details["provider_health_status"] = strings.TrimSpace(in.HealthStatus)
	if in.TargetRevision != "" {
		details["target_revision"] = in.TargetRevision
	}
	if in.RepoURL != "" {
		details["source_repo_url"] = in.RepoURL
	}
	if in.Path != "" {
		details["source_path"] = in.Path
	}
	if in.Chart != "" {
		details["source_chart"] = in.Chart
	}
	if in.HealthMessage != "" {
		details["health_message"] = in.HealthMessage
	}
	if in.OperationPhase != "" {
		details["operation_phase"] = in.OperationPhase
	}
	if in.OperationMessage != "" {
		details["operation_message"] = in.OperationMessage
	}
	if in.Message != "" {
		details["message"] = in.Message
	}
	if commitSHA != "" {
		details["commit_sha"] = commitSHA
	}
	if images := normalizeArgoImages(in.Images); len(images) > 0 {
		details["images"] = images
	}
	if drift := argoDriftResources(in.Resources); len(drift) > 0 {
		details["drift_resources"] = drift
	}
	return details
}

func normalizeArgoImages(images []string) []string {
	normalized := make([]string, 0, len(images))
	seen := map[string]bool{}
	for _, image := range images {
		image = strings.TrimSpace(image)
		if image == "" || seen[image] {
			continue
		}
		seen[image] = true
		normalized = append(normalized, image)
		if len(normalized) == 50 {
			break
		}
	}
	return normalized
}

func argoDriftResources(resources []cdengine.ArgoResource) []cdengine.ArgoResource {
	drift := make([]cdengine.ArgoResource, 0)
	for _, resource := range resources {
		syncState := strings.ToLower(strings.TrimSpace(resource.Status))
		healthState := strings.ToLower(strings.TrimSpace(resource.Health.Status))
		if syncState == "synced" && (healthState == "" || healthState == "healthy") {
			continue
		}
		drift = append(drift, resource)
		if len(drift) == 50 {
			break
		}
	}
	return drift
}

func truncateText(value string, limit int) string {
	if limit <= 0 || len(value) <= limit {
		return value
	}
	return value[:limit]
}

func normalizeBuildStatus(status, conclusion string) string {
	status = strings.ToLower(strings.TrimSpace(status))
	conclusion = strings.ToLower(strings.TrimSpace(conclusion))
	switch status {
	case "queued", "pending", "requested", "waiting":
		return "queued"
	case "in_progress", "running", "started":
		return "running"
	case "success", "succeeded", "passed":
		return "success"
	case "failure", "failed", "error", "errored":
		return "failure"
	case "cancelled", "canceled", "aborted":
		return "cancelled"
	case "timed_out", "timeout":
		return "timed_out"
	}
	switch conclusion {
	case "success":
		return "success"
	case "failure", "timed_out":
		if conclusion == "timed_out" {
			return "timed_out"
		}
		return "failure"
	case "cancelled":
		return "cancelled"
	}
	// Never leak an unmapped provider vocabulary into the builds table: its
	// status check only accepts the normalized lifecycle values. Callers treat
	// an empty result as "not observed yet" and apply their own default.
	return ""
}

func mapArgoStatus(syncStatus, healthStatus string) (string, string) {
	health := strings.ToLower(strings.TrimSpace(healthStatus))
	sync := strings.ToLower(strings.TrimSpace(syncStatus))
	if health == "missing" {
		// Missing resources are unhealthy regardless of the sync flag; do not
		// hide them behind a generic "deploying" state.
		return "degraded", "unhealthy"
	}
	if sync == "outofsync" || sync == "out_of_sync" {
		return "degraded", "degraded"
	}
	switch health {
	case "healthy":
		return "healthy", "healthy"
	case "degraded":
		return "degraded", "degraded"
	case "unknown":
		if sync == "synced" {
			return "verifying", "unknown"
		}
		return "deploying", "unknown"
	case "progressing", "suspended":
		return "deploying", "unknown"
	}
	if sync == "synced" {
		return "verifying", "unknown"
	}
	return "deploying", "unknown"
}

func workspaceNotify(ctx context.Context, db *pgxpool.Pool, eventsClient *events.Client, projectID uuid.UUID, entityType string, entityID *uuid.UUID, action, summary string, metadata map[string]interface{}) {
	if metadata == nil {
		metadata = map[string]interface{}{}
	}
	body, _ := json.Marshal(metadata)
	var id uuid.UUID
	if err := db.QueryRow(ctx, `
		INSERT INTO activity_events (project_id, actor_id, entity_type, entity_id, action, summary, metadata)
		VALUES ($1,NULL,$2,$3,$4,$5,$6) RETURNING id`,
		projectID, entityType, entityID, action, summary, body).Scan(&id); err != nil {
		return
	}
	if eventsClient == nil {
		return
	}
	payload, _ := json.Marshal(map[string]interface{}{
		"entity_type": entityType, "entity_id": entityID, "action": action, "summary": summary,
	})
	_, _ = eventsClient.Publish(ctx, models.EventEnvelope{
		EventType: "workspace.changed", AggregateID: projectID, Payload: payload, CreatedAt: time.Now().UTC(),
	}, 0)
}

func nullUUID(id uuid.UUID) interface{} {
	if id == uuid.Nil {
		return nil
	}
	return id
}
