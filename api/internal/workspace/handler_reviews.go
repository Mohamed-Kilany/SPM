package workspace

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"spm-platform/api/internal/audit"
	"spm-platform/api/internal/auth"
	"spm-platform/api/internal/gitengine"
	"spm-platform/api/internal/metrics"
)

const (
	reviewStateApproved         = "approved"
	reviewStateChangesRequested = "changes_requested"
	reviewStateCommented        = "commented"
	reviewStateDismissed        = "dismissed"
	maxRequestedReviewers       = 20
	maxReviewThreadPathRunes    = 1024
)

var errNoActorIdentity = errors.New("reviewer identity is not available")

type actorProfile struct {
	ID          uuid.UUID
	Username    string
	DisplayName string
}

func displayActor(profile actorProfile) string {
	if name := strings.TrimSpace(profile.DisplayName); name != "" {
		return name
	}
	if login := strings.TrimSpace(profile.Username); login != "" {
		return login
	}
	return "unknown"
}

func (h *Handler) resolveActorProfile(ctx context.Context, c *gin.Context) (actorProfile, error) {
	claims, ok := auth.ClaimsFrom(c)
	if !ok || claims == nil {
		return actorProfile{}, errNoActorIdentity
	}
	id, err := uuid.Parse(claims.CanonicalUserID())
	if err != nil {
		return actorProfile{}, errNoActorIdentity
	}
	var profile actorProfile
	err = h.store.DB().QueryRow(ctx, `
		SELECT id, username, COALESCE(display_name, '') FROM users WHERE id=$1`, id).
		Scan(&profile.ID, &profile.Username, &profile.DisplayName)
	if errors.Is(err, pgx.ErrNoRows) {
		return actorProfile{ID: id, Username: id.String(), DisplayName: id.String()}, nil
	}
	if err != nil {
		return actorProfile{}, err
	}
	if strings.TrimSpace(profile.Username) == "" {
		profile.Username = profile.ID.String()
	}
	if strings.TrimSpace(profile.DisplayName) == "" {
		profile.DisplayName = profile.Username
	}
	return profile, nil
}

func canonicalReviewState(raw string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "approved", "approve":
		return reviewStateApproved, true
	case "changes_requested", "request_changes", "requested_changes", "changes-requested", "rejected":
		return reviewStateChangesRequested, true
	case "commented", "comment":
		return reviewStateCommented, true
	default:
		return "", false
	}
}

func mapProviderReviewState(state string, dismissed bool) string {
	if dismissed {
		return reviewStateDismissed
	}
	switch strings.ToLower(strings.TrimSpace(state)) {
	case "approved":
		return reviewStateApproved
	case "rejected", "request_changes", "requested_changes", "changes_requested":
		return reviewStateChangesRequested
	case "commented", "comment", "comments":
		return reviewStateCommented
	case "dismissed":
		return reviewStateDismissed
	default:
		return ""
	}
}

func effectiveRequiredApprovals(policy MergePolicy) int {
	required := policy.RequiredApprovals
	if required < 1 {
		required = 1
	}
	return required
}

func isPullRequestAuthor(authorID *uuid.UUID, author string, reviewerID *uuid.UUID, reviewer, reviewerName string) bool {
	if authorID != nil && reviewerID != nil && *authorID == *reviewerID {
		return true
	}
	login := strings.TrimSpace(author)
	if login == "" {
		return false
	}
	if strings.EqualFold(login, strings.TrimSpace(reviewer)) {
		return true
	}
	return strings.EqualFold(login, strings.TrimSpace(reviewerName))
}

func reviewActorKey(review PullRequestReview) string {
	if review.ReviewerID != nil {
		return "id:" + review.ReviewerID.String()
	}
	if login := strings.ToLower(strings.TrimSpace(review.Reviewer)); login != "" {
		return "login:" + login
	}
	if review.ProviderID != nil {
		return fmt.Sprintf("provider:%s:%d", review.Provider, *review.ProviderID)
	}
	return "review:" + review.ID.String()
}

func reviewDisplayName(review PullRequestReview) string {
	if name := strings.TrimSpace(review.ReviewerName); name != "" {
		return name
	}
	if login := strings.TrimSpace(review.Reviewer); login != "" {
		return login
	}
	return "unknown"
}

// latestDecisiveReviews keeps the newest approved/changes_requested/dismissed
// review per reviewer. Comment-only reviews never clear or replace a decision.
func latestDecisiveReviews(reviews []PullRequestReview) []PullRequestReview {
	latest := map[string]PullRequestReview{}
	for _, review := range reviews {
		if strings.EqualFold(strings.TrimSpace(review.State), reviewStateCommented) {
			continue
		}
		key := reviewActorKey(review)
		existing, ok := latest[key]
		if !ok || reviewIsNewer(review, existing) {
			latest[key] = review
		}
	}
	keys := make([]string, 0, len(latest))
	for key := range latest {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	result := make([]PullRequestReview, 0, len(keys))
	for _, key := range keys {
		result = append(result, latest[key])
	}
	return result
}

func reviewIsNewer(candidate, existing PullRequestReview) bool {
	if !candidate.SubmittedAt.Equal(existing.SubmittedAt) {
		return candidate.SubmittedAt.After(existing.SubmittedAt)
	}
	if !candidate.CreatedAt.Equal(existing.CreatedAt) {
		return candidate.CreatedAt.After(existing.CreatedAt)
	}
	return true
}

func reviewApprovalValid(review PullRequestReview, authorID *uuid.UUID, author, headSHA string, policy MergePolicy) bool {
	if review.Stale {
		return false
	}
	if headSHA != "" && strings.TrimSpace(review.CommitSHA) != headSHA {
		return false
	}
	if !policy.AllowSelfApproval && isPullRequestAuthor(authorID, author, review.ReviewerID, review.Reviewer, review.ReviewerName) {
		return false
	}
	return true
}

func deriveReviewStatusFromReviews(reviews []PullRequestReview, authorID *uuid.UUID, author, headSHA string, policy MergePolicy) string {
	changesRequested := false
	approved := 0
	for _, review := range latestDecisiveReviews(reviews) {
		switch strings.ToLower(strings.TrimSpace(review.State)) {
		case reviewStateChangesRequested:
			changesRequested = true
		case reviewStateApproved:
			if reviewApprovalValid(review, authorID, author, headSHA, policy) {
				approved++
			}
		}
	}
	if changesRequested {
		return "changes_requested"
	}
	if approved > 0 {
		return "approved"
	}
	return "pending"
}

type mergePolicyInput struct {
	Policy                MergePolicy
	AuthorID              *uuid.UUID
	Author                string
	HeadSHA               string
	LinkedWorkItem        bool
	Reviews               []PullRequestReview
	RequiredChecksKnown   bool
	RequiredContexts      []string
	Checks                []PullRequestCheck
	FallbackChecksPassed  bool
	CodeOwnersLoaded      bool
	CodeOwnersSource      string
	CodeOwnersError       string
	CodeOwnerRequirements []CodeOwnerRequirement
	CodeOwnerTeams        map[string][]string
	TargetBranch          string
	MergeableKnown        bool
	Mergeable             bool
	ConflictCheckError    string
	BranchUpToDateKnown   bool
	BranchUpToDate        bool
	BranchBehindBy        int
	FreshnessError        string
}

func evaluatePullRequestMergeBox(input mergePolicyInput) PullRequestMergeBox {
	policy := input.Policy
	normalizedPolicy := policy.Normalized()
	behindBy := input.BranchBehindBy
	if behindBy < 0 {
		behindBy = 0
	}
	hasConflicts := strings.TrimSpace(input.ConflictCheckError) == "" && input.MergeableKnown && !input.Mergeable
	box := PullRequestMergeBox{
		Reasons:                []string{},
		RequiredApprovals:      effectiveRequiredApprovals(policy),
		AllowSelfApproval:      policy.AllowSelfApproval,
		Approvals:              []string{},
		StaleApprovals:         []string{},
		ChangesRequestedBy:     []string{},
		LinkedWorkItem:         input.LinkedWorkItem,
		RequiredChecks:         []string{},
		FailingChecks:          []string{},
		PendingChecks:          []string{},
		RequireCodeOwners:      policy.RequireCodeOwners,
		CodeOwnersLoaded:       input.CodeOwnersLoaded,
		CodeOwnersSource:       input.CodeOwnersSource,
		CodeOwnersRequirements: []CodeOwnerRequirement{},
		AllowedMergeMethods:    normalizedPolicy.AllowedMergeMethods,
		DefaultMergeMethod:     normalizedPolicy.DefaultMergeMethod,
		RequireBranchUpToDate:  policy.RequireBranchUpToDate,
		DeleteBranchOnMerge:    policy.DeleteBranchOnMerge,
		TargetBranch:           input.TargetBranch,
		MergeableKnown:         input.MergeableKnown,
		Mergeable:              input.Mergeable,
		HasConflicts:           hasConflicts,
		BranchUpToDateKnown:    input.BranchUpToDateKnown,
		BranchUpToDate:         input.BranchUpToDate,
		BranchBehindBy:         behindBy,
	}
	reasons := []string{}
	if policy.RequireLinkedWorkItem && !input.LinkedWorkItem {
		reasons = append(reasons, "A linked work item is required")
	}
	selfApproved := []string{}
	validApprovals := make([]PullRequestReview, 0)
	for _, review := range latestDecisiveReviews(input.Reviews) {
		state := strings.ToLower(strings.TrimSpace(review.State))
		if state == reviewStateDismissed {
			continue
		}
		if state == reviewStateChangesRequested {
			box.ChangesRequestedBy = append(box.ChangesRequestedBy, reviewDisplayName(review))
			continue
		}
		if state != reviewStateApproved {
			continue
		}
		self := isPullRequestAuthor(input.AuthorID, input.Author, review.ReviewerID, review.Reviewer, review.ReviewerName)
		if review.Stale || (input.HeadSHA != "" && strings.TrimSpace(review.CommitSHA) != input.HeadSHA) {
			box.StaleApprovals = append(box.StaleApprovals, reviewDisplayName(review))
			continue
		}
		if self && !policy.AllowSelfApproval {
			selfApproved = append(selfApproved, reviewDisplayName(review))
			continue
		}
		box.Approvals = append(box.Approvals, reviewDisplayName(review))
		validApprovals = append(validApprovals, review)
	}
	box.ApprovalCount = len(box.Approvals)
	if len(box.ChangesRequestedBy) > 0 {
		reasons = append(reasons, "Changes requested by "+strings.Join(box.ChangesRequestedBy, ", ")+" must be resolved or dismissed before merge")
	}
	if policy.RequireApprovedReview && box.ApprovalCount < box.RequiredApprovals {
		reasons = append(reasons, fmt.Sprintf(
			"Merge requires %d distinct non-author approval(s) on the current head; %d valid approval(s) found",
			box.RequiredApprovals, box.ApprovalCount))
		if len(box.StaleApprovals) > 0 {
			reasons = append(reasons, "Stale approvals from "+strings.Join(box.StaleApprovals, ", ")+" must be renewed on the current commit")
		}
		if len(selfApproved) > 0 && !policy.AllowSelfApproval {
			reasons = append(reasons, "Self-approval by "+strings.Join(selfApproved, ", ")+" does not count")
		}
	}
	if policy.RequireCodeOwners {
		switch {
		case !input.CodeOwnersLoaded:
			reason := "CODEOWNERS could not be loaded to verify required code owner approvals"
			if trimmed := strings.TrimSpace(input.CodeOwnersError); trimmed != "" {
				reason += ": " + trimmed
			}
			reasons = append(reasons, reason)
		case strings.TrimSpace(input.CodeOwnersError) != "":
			reasons = append(reasons, "CODEOWNERS evaluation failed: "+strings.TrimSpace(input.CodeOwnersError))
		default:
			for _, requirement := range input.CodeOwnerRequirements {
				computed := CodeOwnerRequirement{
					Pattern:    requirement.Pattern,
					Paths:      append([]string{}, requirement.Paths...),
					Owners:     append([]string{}, requirement.Owners...),
					ApprovedBy: []string{},
				}
				for _, review := range validApprovals {
					if reviewMatchesCodeOwners(review, requirement.Owners, input.CodeOwnerTeams) {
						computed.ApprovedBy = append(computed.ApprovedBy, reviewDisplayName(review))
					}
				}
				computed.Satisfied = len(computed.ApprovedBy) > 0
				box.CodeOwnersRequirements = append(box.CodeOwnersRequirements, computed)
				if !computed.Satisfied {
					reasons = append(reasons, fmt.Sprintf(
						"Code owner approval from %s is required for %s",
						strings.Join(computed.Owners, ", "), strings.Join(computed.Paths, ", ")))
				}
			}
		}
	}
	if policy.RequirePassingChecks {
		box.RequiredChecksKnown = input.RequiredChecksKnown
		box.RequiredChecks = append(box.RequiredChecks, input.RequiredContexts...)
		if input.RequiredChecksKnown && len(input.RequiredContexts) > 0 {
			seen := map[string]bool{}
			for _, check := range input.Checks {
				if !check.Required {
					continue
				}
				for _, pattern := range input.RequiredContexts {
					if matchRequiredContext(pattern, check.Context) {
						seen[pattern] = true
					}
				}
				status := strings.ToLower(strings.TrimSpace(check.Status))
				switch status {
				case "success", "skipped", "neutral":
				case "failure", "error", "timed_out", "cancelled", "missing":
					box.FailingChecks = append(box.FailingChecks, check.Context)
					reason := fmt.Sprintf("Required check %q did not pass (%s)", check.Context, status)
					if strings.TrimSpace(check.FailureReason) != "" {
						reason += ": " + strings.TrimSpace(check.FailureReason)
					}
					reasons = append(reasons, reason)
				default:
					box.PendingChecks = append(box.PendingChecks, check.Context)
					if status == "" {
						status = "pending"
					}
					reasons = append(reasons, fmt.Sprintf("Required check %q is still %s", check.Context, status))
				}
			}
			for _, pattern := range input.RequiredContexts {
				if seen[pattern] {
					continue
				}
				box.FailingChecks = append(box.FailingChecks, pattern)
				reasons = append(reasons, fmt.Sprintf("Required check %q has not reported for this commit", pattern))
			}
		} else if !input.FallbackChecksPassed {
			reasons = append(reasons, "A successful CI build for the source branch or merge commit is required")
		}
	}
	if trimmed := strings.TrimSpace(input.ConflictCheckError); trimmed != "" {
		reasons = append(reasons, "Merge conflicts could not be verified: "+trimmed)
	} else if hasConflicts {
		targetBranch := strings.TrimSpace(input.TargetBranch)
		if targetBranch != "" {
			reasons = append(reasons, fmt.Sprintf("Merge conflict: the pull request cannot be merged cleanly into %s; resolve conflicts before merging", targetBranch))
		} else {
			reasons = append(reasons, "Merge conflict: the pull request cannot be merged cleanly; resolve conflicts before merging")
		}
	}
	if policy.RequireBranchUpToDate {
		switch {
		case !input.BranchUpToDateKnown:
			reason := "The source branch is not confirmed up to date with the target branch"
			if trimmed := strings.TrimSpace(input.FreshnessError); trimmed != "" {
				reason += ": " + trimmed
			}
			reasons = append(reasons, reason)
		case !input.BranchUpToDate:
			behind := behindBy
			if behind < 1 {
				behind = 1
			}
			reasons = append(reasons, fmt.Sprintf("The source branch is %d commit(s) behind the target branch; update the branch before merging", behind))
		}
	}
	box.Reasons = append(box.Reasons, reasons...)
	box.Blocked = len(box.Reasons) > 0
	return box
}

func (h *Handler) projectMergePolicy(ctx context.Context, projectID uuid.UUID) (MergePolicy, error) {
	var raw []byte
	if err := h.store.DB().QueryRow(ctx, `SELECT COALESCE(settings,'{}'::jsonb) FROM projects WHERE id=$1`, projectID).Scan(&raw); err != nil {
		return MergePolicy{}, err
	}
	return decodeSettings(raw).MergePolicy, nil
}

// buildPullRequestMergeBox evaluates the project merge policy from first-class
// review rows, provider/build checks and identities resolved server-side.
func (h *Handler) buildPullRequestMergeBox(ctx context.Context, projectID uuid.UUID, target pullRequestTarget, candidateSHA string) (PullRequestMergeBox, error) {
	policy, err := h.projectMergePolicy(ctx, projectID)
	if err != nil {
		return PullRequestMergeBox{}, err
	}
	reviews, err := loadPullRequestReviews(ctx, h.store.DB(), target.PullRequest.ID)
	if err != nil {
		return PullRequestMergeBox{}, err
	}
	pr := target.PullRequest
	providerInfo := target.ProviderInfo
	var providerErr error
	mergeableState := pr.Status == "open" || pr.Status == "draft"
	if providerInfo == nil && mergeableState && target.Provider == "gitea" && h.git != nil {
		info, infoErr := h.git.GetPullRequest(ctx, target.RepositoryName, pr.Number)
		if infoErr != nil {
			providerErr = infoErr
		} else {
			providerInfo = &info
		}
	}
	headSHA := firstNonEmptyText(pr.HeadSHA, candidateSHA)
	if providerInfo != nil {
		headSHA = firstNonEmptyText(pr.HeadSHA, candidateSHA, providerInfo.HeadSHA)
	}
	targetBranch := firstNonEmptyText(pr.TargetBranch, providerBaseRef(providerInfo), target.DefaultBranch)
	input := mergePolicyInput{
		Policy:         policy,
		AuthorID:       pr.AuthorID,
		Author:         pr.Author,
		HeadSHA:        headSHA,
		LinkedWorkItem: pr.WorkItemID != nil,
		Reviews:        reviews,
		TargetBranch:   targetBranch,
	}
	if mergeableState {
		switch {
		case providerErr != nil:
			input.ConflictCheckError = providerErr.Error()
		case providerInfo != nil:
			input.MergeableKnown = true
			// Gitea reports mergeable=false for merged/closed pull requests;
			// those are not conflicts and must not block historical detail.
			input.Mergeable = providerInfo.Mergeable || providerInfo.Merged || providerInfo.State == "closed"
		}
	}
	if policy.RequireBranchUpToDate && mergeableState {
		comparisonHead := firstNonEmptyText(headSHA, providerHeadSHA(providerInfo))
		switch {
		case target.Provider != "gitea" || h.git == nil:
			input.BranchUpToDateKnown = false
		case target.RepositoryName == "" || targetBranch == "" || comparisonHead == "":
			input.BranchUpToDateKnown = false
			input.FreshnessError = "source or target branch revision is unavailable"
		default:
			comparison, compareErr := h.git.CompareRefs(ctx, target.RepositoryName, comparisonHead, targetBranch)
			if compareErr != nil {
				input.BranchUpToDateKnown = false
				input.FreshnessError = compareErr.Error()
			} else {
				input.BranchUpToDateKnown = true
				input.BranchBehindBy = comparison.TotalCommits
				input.BranchUpToDate = comparison.TotalCommits == 0
			}
		}
	}
	if policy.RequireCodeOwners {
		evaluation := h.loadCodeOwnersEvaluation(ctx, projectID, target, headSHA)
		input.CodeOwnersLoaded = evaluation.Loaded
		input.CodeOwnersSource = evaluation.Source
		input.CodeOwnersError = evaluation.Error
		input.CodeOwnerRequirements = evaluation.Requirements
		input.CodeOwnerTeams = evaluation.Teams
	}
	if policy.RequirePassingChecks {
		builds, err := h.loadPullRequestBuilds(ctx, projectID, target.RepositoryID, pr.ID, headSHA)
		if err != nil {
			return PullRequestMergeBox{}, err
		}
		statuses := []gitengine.CommitStatus{}
		requiredContexts := []string{}
		requiredKnown := false
		if target.Provider == "gitea" && h.git != nil {
			if headSHA != "" {
				if combined, statusErr := h.git.GetCombinedCommitStatus(ctx, target.RepositoryName, headSHA); statusErr == nil {
					statuses = combined.Statuses
				}
			}
			if rules, rulesErr := h.git.ListBranchProtections(ctx, target.RepositoryName); rulesErr == nil {
				requiredKnown = true
				branch := firstNonEmptyText(pr.TargetBranch, target.DefaultBranch)
				requiredContexts = requiredContextsForBranch(rules, branch)
			}
		}
		input.RequiredChecksKnown = requiredKnown
		input.RequiredContexts = requiredContexts
		input.Checks = buildPullRequestChecks(pr, builds, requiredContexts, requiredKnown, statuses, nil)
		branch := strings.TrimSpace(pr.SourceBranch)
		if branch == "" && pr.SourceBranchID != nil {
			_ = h.store.DB().QueryRow(ctx, `SELECT COALESCE(name,'') FROM git_branches WHERE id=$1`, *pr.SourceBranchID).Scan(&branch)
		}
		var status string
		lookupErr := h.store.DB().QueryRow(ctx, `
			SELECT status FROM builds
			WHERE project_id=$1 AND repository_id=$2
			  AND (branch=$3 OR commit_sha=$4)
			ORDER BY created_at DESC LIMIT 1`, projectID, target.RepositoryID, branch, headSHA).Scan(&status)
		input.FallbackChecksPassed = lookupErr == nil && status == "success"
	}
	return evaluatePullRequestMergeBox(input), nil
}

func providerHeadSHA(info *gitengine.PullRequestInfo) string {
	if info == nil {
		return ""
	}
	return strings.TrimSpace(info.HeadSHA)
}

func providerBaseRef(info *gitengine.PullRequestInfo) string {
	if info == nil {
		return ""
	}
	return strings.TrimSpace(info.BaseRef)
}

const pullRequestReviewSelectColumns = `
	r.id, r.pull_request_id, COALESCE(r.reviewer_id::text, ''), r.reviewer, r.reviewer_name,
	r.provider, COALESCE(r.provider_id, 0), r.state, r.body, r.commit_sha, r.stale,
	COALESCE(r.dismissed_by::text, ''), r.dismissed_at, r.dismissal_reason,
	r.submitted_at, r.created_at, r.updated_at`

func scanPullRequestReview(row rowScanner) (PullRequestReview, error) {
	var review PullRequestReview
	var reviewerID, dismissedBy string
	var providerID int64
	if err := row.Scan(&review.ID, &review.PullRequestID, &reviewerID, &review.Reviewer,
		&review.ReviewerName, &review.Provider, &providerID, &review.State, &review.Body,
		&review.CommitSHA, &review.Stale, &dismissedBy, &review.DismissedAt,
		&review.DismissalReason, &review.SubmittedAt, &review.CreatedAt, &review.UpdatedAt); err != nil {
		return review, err
	}
	review.ReviewerID = parseUUIDPtr(reviewerID)
	review.DismissedBy = parseUUIDPtr(dismissedBy)
	if providerID > 0 {
		value := providerID
		review.ProviderID = &value
	}
	return review, nil
}

func loadPullRequestReviews(ctx context.Context, db *pgxpool.Pool, prID uuid.UUID) ([]PullRequestReview, error) {
	rows, err := db.Query(ctx, `
		SELECT `+pullRequestReviewSelectColumns+`
		FROM pr_reviews r
		WHERE r.pull_request_id = $1
		ORDER BY r.submitted_at ASC, r.created_at ASC, r.id ASC
		LIMIT 1000`, prID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	reviews := []PullRequestReview{}
	for rows.Next() {
		review, err := scanPullRequestReview(rows)
		if err != nil {
			return nil, err
		}
		reviews = append(reviews, review)
	}
	return reviews, rows.Err()
}

func loadPullRequestReviewByID(ctx context.Context, db *pgxpool.Pool, prID, reviewID uuid.UUID) (PullRequestReview, error) {
	return scanPullRequestReview(db.QueryRow(ctx, `
		SELECT `+pullRequestReviewSelectColumns+`
		FROM pr_reviews r WHERE r.pull_request_id=$1 AND r.id=$2`, prID, reviewID))
}

func markStaleApprovals(ctx context.Context, db *pgxpool.Pool, prID uuid.UUID, headSHA string) (int64, error) {
	headSHA = strings.TrimSpace(headSHA)
	if headSHA == "" {
		return 0, nil
	}
	tag, err := db.Exec(ctx, `
		UPDATE pr_reviews
		SET stale = TRUE, updated_at = NOW()
		WHERE pull_request_id = $1 AND state = 'approved'
		  AND dismissed_at IS NULL AND stale = FALSE AND commit_sha <> $2`, prID, headSHA)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

func recomputePullRequestReviewStatus(ctx context.Context, db *pgxpool.Pool, prID uuid.UUID) (string, error) {
	var author, authorIDText, headSHA string
	var rawSettings []byte
	err := db.QueryRow(ctx, `
		SELECT COALESCE(p.author, ''), COALESCE(p.author_id::text, ''), COALESCE(p.head_sha, ''),
		       COALESCE(pr.settings, '{}'::jsonb)
		FROM pull_requests p
		JOIN git_repositories r ON r.id = p.repository_id
		JOIN projects pr ON pr.id = r.project_id
		WHERE p.id = $1`, prID).
		Scan(&author, &authorIDText, &headSHA, &rawSettings)
	if err != nil {
		return "", err
	}
	reviews, err := loadPullRequestReviews(ctx, db, prID)
	if err != nil {
		return "", err
	}
	settings := decodeSettings(rawSettings)
	status := deriveReviewStatusFromReviews(reviews, parseUUIDPtr(authorIDText), author, headSHA, settings.MergePolicy)
	if _, err := db.Exec(ctx, `UPDATE pull_requests SET review_status=$2 WHERE id=$1 AND review_status<>$2`, prID, status); err != nil {
		return "", err
	}
	return status, nil
}

func (h *Handler) markStaleAndRefresh(ctx context.Context, prID uuid.UUID, headSHA string) error {
	if strings.TrimSpace(headSHA) == "" {
		return nil
	}
	if _, err := markStaleApprovals(ctx, h.store.DB(), prID, headSHA); err != nil {
		return err
	}
	_, err := recomputePullRequestReviewStatus(ctx, h.store.DB(), prID)
	return err
}

func syncProviderReviews(ctx context.Context, db *pgxpool.Pool, prID uuid.UUID, headSHA string, reviews []gitengine.PullRequestReview) error {
	for _, review := range reviews {
		if review.ID <= 0 {
			continue
		}
		state := mapProviderReviewState(review.State, review.Dismissed)
		if state == "" {
			continue
		}
		submittedAt := review.SubmittedAt
		if submittedAt.IsZero() {
			submittedAt = review.UpdatedAt
		}
		if submittedAt.IsZero() {
			submittedAt = time.Now().UTC()
		}
		updatedAt := review.UpdatedAt
		if updatedAt.IsZero() {
			updatedAt = submittedAt
		}
		stale := false
		if state == reviewStateApproved {
			stale = review.Stale || (strings.TrimSpace(headSHA) != "" && strings.TrimSpace(review.CommitID) != strings.TrimSpace(headSHA))
		}
		var dismissedAt any
		if state == reviewStateDismissed {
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
			prID, review.Reviewer, review.ReviewerName, review.ID, state, review.Body,
			review.CommitID, stale, dismissedAt, submittedAt.UTC(), updatedAt.UTC()); err != nil {
			return err
		}
	}
	if strings.TrimSpace(headSHA) != "" {
		if _, err := markStaleApprovals(ctx, db, prID, headSHA); err != nil {
			return err
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// Review threads
// ---------------------------------------------------------------------------

func threadAnchorStale(commitSHA, headSHA string, resolved bool) bool {
	if resolved {
		return false
	}
	commitSHA = strings.TrimSpace(commitSHA)
	headSHA = strings.TrimSpace(headSHA)
	return commitSHA != "" && headSHA != "" && commitSHA != headSHA
}

func normalizeThreadSuggestion(raw string) (string, error) {
	if strings.TrimSpace(raw) == "" {
		return "", nil
	}
	return sanitizeCommentBody(raw)
}

func loadPullRequestReviewThreads(ctx context.Context, db *pgxpool.Pool, prID uuid.UUID, headSHA string) ([]PullRequestReviewThread, error) {
	rows, err := db.Query(ctx, `
		SELECT t.id, t.pull_request_id, t.path, t.line, t.commit_sha, t.resolved,
		       COALESCE(t.resolved_by::text, ''), t.resolved_at, COALESCE(t.created_by::text, ''),
		       t.created_at, t.updated_at
		FROM pr_review_threads t
		WHERE t.pull_request_id = $1
		ORDER BY t.created_at ASC, t.id ASC
		LIMIT 500`, prID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	threads := []PullRequestReviewThread{}
	index := map[uuid.UUID]int{}
	for rows.Next() {
		var thread PullRequestReviewThread
		var resolvedBy, createdBy string
		if err := rows.Scan(&thread.ID, &thread.PullRequestID, &thread.Path, &thread.Line,
			&thread.CommitSHA, &thread.Resolved, &resolvedBy, &thread.ResolvedAt,
			&createdBy, &thread.CreatedAt, &thread.UpdatedAt); err != nil {
			return nil, err
		}
		thread.ResolvedBy = parseUUIDPtr(resolvedBy)
		thread.CreatedBy = parseUUIDPtr(createdBy)
		thread.Stale = threadAnchorStale(thread.CommitSHA, headSHA, thread.Resolved)
		thread.Comments = []PullRequestReviewComment{}
		index[thread.ID] = len(threads)
		threads = append(threads, thread)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	comments, err := loadPullRequestReviewComments(ctx, db, prID)
	if err != nil {
		return nil, err
	}
	for _, comment := range comments {
		if i, ok := index[comment.ThreadID]; ok {
			threads[i].Comments = append(threads[i].Comments, comment)
		}
	}
	return threads, nil
}

func loadPullRequestReviewComments(ctx context.Context, db *pgxpool.Pool, prID uuid.UUID) ([]PullRequestReviewComment, error) {
	rows, err := db.Query(ctx, `
		SELECT c.id, c.thread_id, c.pull_request_id, COALESCE(c.review_id::text, ''),
		       COALESCE(c.author_id::text, ''), c.author, c.author_name, c.body, c.suggestion,
		       c.created_at, c.updated_at
		FROM pr_review_comments c
		WHERE c.pull_request_id = $1
		ORDER BY c.created_at ASC, c.id ASC
		LIMIT 5000`, prID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	comments := []PullRequestReviewComment{}
	for rows.Next() {
		comment, err := scanPullRequestReviewComment(rows)
		if err != nil {
			return nil, err
		}
		comments = append(comments, comment)
	}
	return comments, rows.Err()
}

func scanPullRequestReviewComment(row rowScanner) (PullRequestReviewComment, error) {
	var comment PullRequestReviewComment
	var reviewID, authorID string
	if err := row.Scan(&comment.ID, &comment.ThreadID, &comment.PullRequestID, &reviewID,
		&authorID, &comment.Author, &comment.AuthorName, &comment.Body, &comment.Suggestion,
		&comment.CreatedAt, &comment.UpdatedAt); err != nil {
		return comment, err
	}
	comment.ReviewID = parseUUIDPtr(reviewID)
	comment.AuthorID = parseUUIDPtr(authorID)
	return comment, nil
}

func loadSingleReviewThread(ctx context.Context, db *pgxpool.Pool, prID, threadID uuid.UUID, headSHA string) (PullRequestReviewThread, error) {
	var thread PullRequestReviewThread
	var resolvedBy, createdBy string
	err := db.QueryRow(ctx, `
		SELECT t.id, t.pull_request_id, t.path, t.line, t.commit_sha, t.resolved,
		       COALESCE(t.resolved_by::text, ''), t.resolved_at, COALESCE(t.created_by::text, ''),
		       t.created_at, t.updated_at
		FROM pr_review_threads t
		WHERE t.pull_request_id=$1 AND t.id=$2`, prID, threadID).
		Scan(&thread.ID, &thread.PullRequestID, &thread.Path, &thread.Line, &thread.CommitSHA,
			&thread.Resolved, &resolvedBy, &thread.ResolvedAt, &createdBy,
			&thread.CreatedAt, &thread.UpdatedAt)
	if err != nil {
		return thread, err
	}
	thread.ResolvedBy = parseUUIDPtr(resolvedBy)
	thread.CreatedBy = parseUUIDPtr(createdBy)
	thread.Stale = threadAnchorStale(thread.CommitSHA, headSHA, thread.Resolved)
	thread.Comments = []PullRequestReviewComment{}
	rows, err := db.Query(ctx, `
		SELECT c.id, c.thread_id, c.pull_request_id, COALESCE(c.review_id::text, ''),
		       COALESCE(c.author_id::text, ''), c.author, c.author_name, c.body, c.suggestion,
		       c.created_at, c.updated_at
		FROM pr_review_comments c
		WHERE c.thread_id=$1 AND c.pull_request_id=$2
		ORDER BY c.created_at ASC, c.id ASC`, thread.ID, prID)
	if err != nil {
		return thread, err
	}
	defer rows.Close()
	for rows.Next() {
		comment, err := scanPullRequestReviewComment(rows)
		if err != nil {
			return thread, err
		}
		thread.Comments = append(thread.Comments, comment)
	}
	return thread, rows.Err()
}

func (h *Handler) resolvePullRequestHeadSHA(ctx context.Context, target pullRequestTarget) string {
	if head := strings.TrimSpace(target.PullRequest.HeadSHA); head != "" {
		return head
	}
	var head string
	if target.PullRequest.SourceBranchID != nil {
		_ = h.store.DB().QueryRow(ctx, `SELECT COALESCE(head_commit_sha,'') FROM git_branches WHERE id=$1`, *target.PullRequest.SourceBranchID).Scan(&head)
	}
	if strings.TrimSpace(head) == "" && strings.TrimSpace(target.PullRequest.SourceBranch) != "" {
		_ = h.store.DB().QueryRow(ctx, `
			SELECT COALESCE(head_commit_sha,'') FROM git_branches
			WHERE repository_id=$1 AND name=$2`, target.RepositoryID, target.PullRequest.SourceBranch).Scan(&head)
	}
	if strings.TrimSpace(head) == "" && target.Provider == "gitea" && h.git != nil {
		if info, err := h.git.GetPullRequest(ctx, target.RepositoryName, target.PullRequest.Number); err == nil {
			head = info.HeadSHA
		}
	}
	return strings.TrimSpace(head)
}

func normalizeRequestedReviewers(values []string) ([]string, error) {
	seen := map[string]bool{}
	result := make([]string, 0, len(values))
	for _, value := range values {
		login := strings.TrimSpace(value)
		if login == "" {
			continue
		}
		key := strings.ToLower(login)
		if seen[key] {
			continue
		}
		seen[key] = true
		result = append(result, login)
		if len(result) > maxRequestedReviewers {
			return nil, fmt.Errorf("A pull request may request at most %d reviewers", maxRequestedReviewers)
		}
	}
	return result, nil
}

// ---------------------------------------------------------------------------
// Handlers
// ---------------------------------------------------------------------------

type pullRequestReviewRequest struct {
	State string `json:"state"`
	Body  string `json:"body"`
}

// SubmitPullRequestReview handles POST /projects/:id/pull-requests/:prId/reviews.
func (h *Handler) SubmitPullRequestReview(c *gin.Context) {
	projectID, ok := parseProjectID(c)
	if !ok {
		return
	}
	prID, ok := parseParamID(c, "prId")
	if !ok {
		return
	}
	var req pullRequestReviewRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		apiError(c, http.StatusBadRequest, "INVALID_REQUEST", "Request body is not valid JSON")
		return
	}
	state, valid := canonicalReviewState(req.State)
	if !valid {
		apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", "Review state must be approved, changes_requested or commented")
		return
	}
	body := ""
	if strings.TrimSpace(req.Body) != "" {
		sanitized, err := sanitizeCommentBody(req.Body)
		if err != nil {
			apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", err.Error())
			return
		}
		body = sanitized
	}
	if body == "" && (state == reviewStateChangesRequested || state == reviewStateCommented) {
		apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", "A review body is required for changes requested and comment reviews")
		return
	}
	ctx := c.Request.Context()
	target, err := h.loadPullRequestTarget(ctx, projectID, prID)
	if errors.Is(err, pgx.ErrNoRows) {
		apiError(c, http.StatusNotFound, "NOT_FOUND", "Pull request not found")
		return
	}
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to load pull request")
		return
	}
	actor, err := h.resolveActorProfile(ctx, c)
	if errors.Is(err, errNoActorIdentity) {
		apiError(c, http.StatusUnauthorized, "UNAUTHORIZED", "Reviewer identity could not be resolved")
		return
	}
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to resolve reviewer identity")
		return
	}
	policy, err := h.projectMergePolicy(ctx, projectID)
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to load merge policy")
		return
	}
	if state == reviewStateApproved && !policy.AllowSelfApproval &&
		isPullRequestAuthor(target.PullRequest.AuthorID, target.PullRequest.Author, &actor.ID, actor.Username, actor.DisplayName) {
		metrics.Default().ObservePullRequestReview(state, "rejected", 0)
		h.recordAudit(c, projectID, audit.Entry{
			Action: "pull_request.review.rejected", TargetType: "pull_request", TargetID: prID.String(),
			Result: "denied", Reason: "self approval is forbidden",
			After: map[string]any{"reviewer": actor.Username, "state": state, "commit_sha": target.PullRequest.HeadSHA},
		})
		apiError(c, http.StatusForbidden, "SELF_APPROVAL_FORBIDDEN", "Pull request authors cannot approve their own pull request")
		return
	}
	headSHA := h.resolvePullRequestHeadSHA(ctx, target)
	if state == reviewStateApproved && headSHA == "" {
		metrics.Default().ObservePullRequestReview(state, "rejected", 0)
		apiError(c, http.StatusUnprocessableEntity, "HEAD_SHA_REQUIRED", "An approval requires the pull request head commit")
		return
	}
	if headSHA != "" {
		if _, err := markStaleApprovals(ctx, h.store.DB(), prID, headSHA); err != nil {
			apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to refresh stale approvals")
			return
		}
	}
	reviews, err := loadPullRequestReviews(ctx, h.store.DB(), prID)
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to load pull request reviews")
		return
	}
	if state == reviewStateApproved {
		duplicate := false
		for _, existing := range latestDecisiveReviews(reviews) {
			if !strings.EqualFold(existing.State, reviewStateApproved) || existing.Stale {
				continue
			}
			sameReviewer := (existing.ReviewerID != nil && *existing.ReviewerID == actor.ID) ||
				strings.EqualFold(strings.TrimSpace(existing.Reviewer), strings.TrimSpace(actor.Username))
			if sameReviewer && strings.TrimSpace(existing.CommitSHA) == headSHA {
				duplicate = true
				break
			}
		}
		if duplicate {
			metrics.Default().ObservePullRequestReview(state, "rejected", 0)
			h.recordAudit(c, projectID, audit.Entry{
				Action: "pull_request.review.rejected", TargetType: "pull_request", TargetID: prID.String(),
				Result: "denied", Reason: "duplicate approval for the current head",
				After: map[string]any{"reviewer": actor.Username, "state": state, "commit_sha": headSHA},
			})
			apiError(c, http.StatusConflict, "DUPLICATE_REVIEW", "You already approved this commit")
			return
		}
	}
	review := PullRequestReview{
		PullRequestID: prID, ReviewerID: &actor.ID, Reviewer: actor.Username,
		ReviewerName: displayActor(actor), Provider: "spm", State: state, Body: body, CommitSHA: headSHA,
	}
	err = h.store.DB().QueryRow(ctx, `
		INSERT INTO pr_reviews (
			pull_request_id, reviewer_id, reviewer, reviewer_name, provider, state, body,
			commit_sha, stale, submitted_at, created_at, updated_at
		) VALUES ($1,$2,$3,$4,'spm',$5,$6,$7,FALSE,NOW(),NOW(),NOW())
		RETURNING id, submitted_at, created_at, updated_at`,
		prID, actor.ID, actor.Username, review.ReviewerName, state, body, headSHA).
		Scan(&review.ID, &review.SubmittedAt, &review.CreatedAt, &review.UpdatedAt)
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to submit review")
		return
	}
	if _, err := recomputePullRequestReviewStatus(ctx, h.store.DB(), prID); err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to update review status")
		return
	}
	h.recordActivity(ctx, projectID, actorID(c), "pull_request", &prID, "reviewed",
		fmt.Sprintf("%s submitted %s on PR #%d", displayActor(actor), strings.ReplaceAll(state, "_", " "), target.PullRequest.Number),
		map[string]any{"review_id": review.ID, "state": state, "commit_sha": headSHA})
	h.recordAudit(c, projectID, audit.Entry{
		Action: "pull_request.review.submitted", TargetType: "pull_request_review", TargetID: review.ID.String(),
		Result: "success", After: map[string]any{
			"pull_request_id": prID.String(), "state": state, "reviewer": review.Reviewer,
			"reviewer_name": review.ReviewerName, "commit_sha": headSHA, "stale": false,
		},
	})
	metrics.Default().ObservePullRequestReview(state, "submitted", time.Since(target.PullRequest.CreatedAt))
	c.JSON(http.StatusCreated, review)
}

type pullRequestReviewDismissRequest struct {
	Reason string `json:"reason"`
}

// DismissPullRequestReview handles POST /projects/:id/pull-requests/:prId/reviews/:reviewId/dismiss.
func (h *Handler) DismissPullRequestReview(c *gin.Context) {
	projectID, ok := parseProjectID(c)
	if !ok {
		return
	}
	prID, ok := parseParamID(c, "prId")
	if !ok {
		return
	}
	reviewID, ok := parseParamID(c, "reviewId")
	if !ok {
		return
	}
	var req pullRequestReviewDismissRequest
	_ = c.ShouldBindJSON(&req)
	reason := strings.TrimSpace(req.Reason)
	if reason != "" {
		sanitized, err := sanitizeCommentBody(reason)
		if err != nil {
			apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", err.Error())
			return
		}
		reason = sanitized
	}
	if reason == "" {
		reason = "Dismissed by reviewer"
	}
	ctx := c.Request.Context()
	target, err := h.loadPullRequestTarget(ctx, projectID, prID)
	if errors.Is(err, pgx.ErrNoRows) {
		apiError(c, http.StatusNotFound, "NOT_FOUND", "Pull request not found")
		return
	}
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to load pull request")
		return
	}
	review, err := loadPullRequestReviewByID(ctx, h.store.DB(), prID, reviewID)
	if errors.Is(err, pgx.ErrNoRows) {
		apiError(c, http.StatusNotFound, "NOT_FOUND", "Review not found")
		return
	}
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to load review")
		return
	}
	if review.State == reviewStateDismissed || review.DismissedAt != nil {
		apiError(c, http.StatusConflict, "REVIEW_ALREADY_DISMISSED", "Review is already dismissed")
		return
	}
	actor, err := h.resolveActorProfile(ctx, c)
	if errors.Is(err, errNoActorIdentity) {
		apiError(c, http.StatusUnauthorized, "UNAUTHORIZED", "Reviewer identity could not be resolved")
		return
	}
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to resolve reviewer identity")
		return
	}
	policy, err := h.projectMergePolicy(ctx, projectID)
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to load merge policy")
		return
	}
	if !policy.AllowSelfApproval && isPullRequestAuthor(target.PullRequest.AuthorID, target.PullRequest.Author, &actor.ID, actor.Username, actor.DisplayName) {
		metrics.Default().ObservePullRequestReview(review.State, "rejected", 0)
		h.recordAudit(c, projectID, audit.Entry{
			Action: "pull_request.review.rejected", TargetType: "pull_request_review", TargetID: reviewID.String(),
			Result: "denied", Reason: "authors cannot dismiss reviews while self approval is forbidden",
			After: map[string]any{"review_id": reviewID.String(), "state": review.State, "actor": actor.Username},
		})
		apiError(c, http.StatusForbidden, "SELF_APPROVAL_FORBIDDEN", "Pull request authors cannot dismiss reviews while self-approval is forbidden")
		return
	}
	previousState := review.State
	err = h.store.DB().QueryRow(ctx, `
		UPDATE pr_reviews
		SET state='dismissed', dismissed_by=$2, dismissed_at=NOW(), dismissal_reason=$3, updated_at=NOW()
		WHERE id=$1 AND pull_request_id=$4
		RETURNING dismissed_at, updated_at`, reviewID, actor.ID, reason, prID).
		Scan(&review.DismissedAt, &review.UpdatedAt)
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to dismiss review")
		return
	}
	review.State = reviewStateDismissed
	review.DismissedBy = &actor.ID
	review.DismissalReason = reason
	if _, err := recomputePullRequestReviewStatus(ctx, h.store.DB(), prID); err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to update review status")
		return
	}
	h.recordActivity(ctx, projectID, actorID(c), "pull_request", &prID, "review_dismissed",
		fmt.Sprintf("%s dismissed a review on PR #%d", displayActor(actor), target.PullRequest.Number),
		map[string]any{"review_id": reviewID, "previous_state": previousState, "reason": reason})
	h.recordAudit(c, projectID, audit.Entry{
		Action: "pull_request.review.dismissed", TargetType: "pull_request_review", TargetID: reviewID.String(),
		Result: "success", After: map[string]any{
			"pull_request_id": prID.String(), "previous_state": previousState, "state": reviewStateDismissed,
			"reason": reason, "dismissed_by": actor.Username,
		},
	})
	metrics.Default().ObservePullRequestReview(previousState, "dismissed", 0)
	c.JSON(http.StatusOK, review)
}

type createReviewThreadRequest struct {
	Path       string `json:"path"`
	Line       int    `json:"line"`
	CommitSHA  string `json:"commit_sha"`
	Body       string `json:"body"`
	Suggestion string `json:"suggestion"`
}

// CreatePullRequestReviewThread handles POST /projects/:id/pull-requests/:prId/threads.
func (h *Handler) CreatePullRequestReviewThread(c *gin.Context) {
	projectID, ok := parseProjectID(c)
	if !ok {
		return
	}
	prID, ok := parseParamID(c, "prId")
	if !ok {
		return
	}
	var req createReviewThreadRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		apiError(c, http.StatusBadRequest, "INVALID_REQUEST", "Request body is not valid JSON")
		return
	}
	path := strings.TrimSpace(req.Path)
	if path == "" || len([]rune(path)) > maxReviewThreadPathRunes {
		apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", "A review thread path is required and must be at most 1024 characters")
		return
	}
	if req.Line < 0 {
		apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", "Review thread line must not be negative")
		return
	}
	body, err := sanitizeCommentBody(req.Body)
	if err != nil {
		apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", err.Error())
		return
	}
	suggestion, err := normalizeThreadSuggestion(req.Suggestion)
	if err != nil {
		apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", err.Error())
		return
	}
	ctx := c.Request.Context()
	target, err := h.loadPullRequestTarget(ctx, projectID, prID)
	if errors.Is(err, pgx.ErrNoRows) {
		apiError(c, http.StatusNotFound, "NOT_FOUND", "Pull request not found")
		return
	}
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to load pull request")
		return
	}
	actor, err := h.resolveActorProfile(ctx, c)
	if errors.Is(err, errNoActorIdentity) {
		apiError(c, http.StatusUnauthorized, "UNAUTHORIZED", "Reviewer identity could not be resolved")
		return
	}
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to resolve reviewer identity")
		return
	}
	headSHA := h.resolvePullRequestHeadSHA(ctx, target)
	commit := strings.TrimSpace(req.CommitSHA)
	if commit == "" {
		commit = headSHA
	}
	tx, err := h.store.DB().Begin(ctx)
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to start review thread transaction")
		return
	}
	defer tx.Rollback(ctx)
	thread := PullRequestReviewThread{
		PullRequestID: prID, Path: path, Line: req.Line, CommitSHA: commit,
		Stale:     threadAnchorStale(commit, headSHA, false),
		CreatedBy: &actor.ID,
		Comments:  []PullRequestReviewComment{},
	}
	if err := tx.QueryRow(ctx, `
		INSERT INTO pr_review_threads (pull_request_id, path, line, commit_sha, created_by)
		VALUES ($1,$2,$3,$4,$5) RETURNING id, created_at, updated_at`,
		prID, path, req.Line, commit, actor.ID).Scan(&thread.ID, &thread.CreatedAt, &thread.UpdatedAt); err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to create review thread")
		return
	}
	comment := PullRequestReviewComment{
		ThreadID: thread.ID, PullRequestID: prID, AuthorID: &actor.ID,
		Author: actor.Username, AuthorName: displayActor(actor), Body: body, Suggestion: suggestion,
	}
	if err := tx.QueryRow(ctx, `
		INSERT INTO pr_review_comments (thread_id, pull_request_id, author_id, author, author_name, body, suggestion)
		VALUES ($1,$2,$3,$4,$5,$6,$7) RETURNING id, created_at, updated_at`,
		thread.ID, prID, actor.ID, actor.Username, comment.AuthorName, body, suggestion).
		Scan(&comment.ID, &comment.CreatedAt, &comment.UpdatedAt); err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to create review comment")
		return
	}
	if err := tx.Commit(ctx); err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to commit review thread")
		return
	}
	thread.Comments = append(thread.Comments, comment)
	h.recordActivity(ctx, projectID, actorID(c), "pull_request", &prID, "review_thread",
		fmt.Sprintf("%s started a review thread on PR #%d", displayActor(actor), target.PullRequest.Number),
		map[string]any{"thread_id": thread.ID, "path": path, "line": req.Line})
	h.recordAudit(c, projectID, audit.Entry{
		Action: "pull_request.review_thread.created", TargetType: "pull_request_review_thread",
		TargetID: thread.ID.String(), Result: "success",
		After: map[string]any{
			"pull_request_id": prID.String(), "path": path, "line": req.Line,
			"commit_sha": commit, "comment_id": comment.ID.String(), "author": actor.Username,
			"has_suggestion": suggestion != "",
		},
	})
	c.JSON(http.StatusCreated, thread)
}

type addReviewCommentRequest struct {
	Body       string `json:"body"`
	Suggestion string `json:"suggestion"`
}

// AddPullRequestReviewComment handles POST /projects/:id/pull-requests/:prId/threads/:threadId/comments.
func (h *Handler) AddPullRequestReviewComment(c *gin.Context) {
	projectID, ok := parseProjectID(c)
	if !ok {
		return
	}
	prID, ok := parseParamID(c, "prId")
	if !ok {
		return
	}
	threadID, ok := parseParamID(c, "threadId")
	if !ok {
		return
	}
	var req addReviewCommentRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		apiError(c, http.StatusBadRequest, "INVALID_REQUEST", "Request body is not valid JSON")
		return
	}
	body, err := sanitizeCommentBody(req.Body)
	if err != nil {
		apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", err.Error())
		return
	}
	suggestion, err := normalizeThreadSuggestion(req.Suggestion)
	if err != nil {
		apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", err.Error())
		return
	}
	ctx := c.Request.Context()
	var prNumber int
	if err := h.store.DB().QueryRow(ctx, `
		SELECT p.number FROM pr_review_threads t
		JOIN pull_requests p ON p.id=t.pull_request_id
		JOIN git_repositories r ON r.id=p.repository_id
		WHERE t.id=$1 AND t.pull_request_id=$2 AND r.project_id=$3`,
		threadID, prID, projectID).Scan(&prNumber); errors.Is(err, pgx.ErrNoRows) {
		apiError(c, http.StatusNotFound, "NOT_FOUND", "Review thread not found")
		return
	} else if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to verify review thread")
		return
	}
	actor, err := h.resolveActorProfile(ctx, c)
	if errors.Is(err, errNoActorIdentity) {
		apiError(c, http.StatusUnauthorized, "UNAUTHORIZED", "Reviewer identity could not be resolved")
		return
	}
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to resolve reviewer identity")
		return
	}
	comment := PullRequestReviewComment{
		ThreadID: threadID, PullRequestID: prID, AuthorID: &actor.ID,
		Author: actor.Username, AuthorName: displayActor(actor), Body: body, Suggestion: suggestion,
	}
	if err := h.store.DB().QueryRow(ctx, `
		INSERT INTO pr_review_comments (thread_id, pull_request_id, author_id, author, author_name, body, suggestion)
		VALUES ($1,$2,$3,$4,$5,$6,$7) RETURNING id, created_at, updated_at`,
		threadID, prID, actor.ID, actor.Username, comment.AuthorName, body, suggestion).
		Scan(&comment.ID, &comment.CreatedAt, &comment.UpdatedAt); err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to add review comment")
		return
	}
	_, _ = h.store.DB().Exec(ctx, `UPDATE pr_review_threads SET updated_at=NOW() WHERE id=$1`, threadID)
	h.recordActivity(ctx, projectID, actorID(c), "pull_request", &prID, "review_comment",
		fmt.Sprintf("%s replied to a review thread on PR #%d", displayActor(actor), prNumber),
		map[string]any{"thread_id": threadID, "comment_id": comment.ID})
	h.recordAudit(c, projectID, audit.Entry{
		Action: "pull_request.review_comment.created", TargetType: "pull_request_review_comment",
		TargetID: comment.ID.String(), Result: "success",
		After: map[string]any{
			"pull_request_id": prID.String(), "thread_id": threadID.String(), "author": actor.Username,
			"has_suggestion": suggestion != "",
		},
	})
	c.JSON(http.StatusCreated, comment)
}

type updateReviewThreadRequest struct {
	Resolved *bool `json:"resolved"`
}

// UpdatePullRequestReviewThread handles PATCH /projects/:id/pull-requests/:prId/threads/:threadId.
func (h *Handler) UpdatePullRequestReviewThread(c *gin.Context) {
	projectID, ok := parseProjectID(c)
	if !ok {
		return
	}
	prID, ok := parseParamID(c, "prId")
	if !ok {
		return
	}
	threadID, ok := parseParamID(c, "threadId")
	if !ok {
		return
	}
	var req updateReviewThreadRequest
	if err := c.ShouldBindJSON(&req); err != nil || req.Resolved == nil {
		apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", "resolved is required")
		return
	}
	ctx := c.Request.Context()
	target, err := h.loadPullRequestTarget(ctx, projectID, prID)
	if errors.Is(err, pgx.ErrNoRows) {
		apiError(c, http.StatusNotFound, "NOT_FOUND", "Pull request not found")
		return
	}
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to load pull request")
		return
	}
	var threadExists bool
	if err := h.store.DB().QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM pr_review_threads WHERE id=$1 AND pull_request_id=$2)`,
		threadID, prID).Scan(&threadExists); err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to verify review thread")
		return
	}
	if !threadExists {
		apiError(c, http.StatusNotFound, "NOT_FOUND", "Review thread not found")
		return
	}
	actor, err := h.resolveActorProfile(ctx, c)
	if errors.Is(err, errNoActorIdentity) {
		apiError(c, http.StatusUnauthorized, "UNAUTHORIZED", "Reviewer identity could not be resolved")
		return
	}
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to resolve reviewer identity")
		return
	}
	var resolvedBy any
	var resolvedAt any
	if *req.Resolved {
		resolvedBy = actor.ID
		resolvedAt = time.Now().UTC()
	}
	if _, err := h.store.DB().Exec(ctx, `
		UPDATE pr_review_threads
		SET resolved=$3, resolved_by=$4, resolved_at=$5, updated_at=NOW()
		WHERE id=$1 AND pull_request_id=$2`, threadID, prID, *req.Resolved, resolvedBy, resolvedAt); err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to update review thread")
		return
	}
	thread, err := loadSingleReviewThread(ctx, h.store.DB(), prID, threadID, h.resolvePullRequestHeadSHA(ctx, target))
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to load review thread")
		return
	}
	action := "pull_request.review_thread.reopened"
	activityAction := "review_thread_reopened"
	summary := fmt.Sprintf("%s reopened a review thread on PR #%d", displayActor(actor), target.PullRequest.Number)
	if *req.Resolved {
		action = "pull_request.review_thread.resolved"
		activityAction = "review_thread_resolved"
		summary = fmt.Sprintf("%s resolved a review thread on PR #%d", displayActor(actor), target.PullRequest.Number)
	}
	h.recordActivity(ctx, projectID, actorID(c), "pull_request", &prID, activityAction, summary,
		map[string]any{"thread_id": threadID, "resolved": *req.Resolved})
	h.recordAudit(c, projectID, audit.Entry{
		Action: action, TargetType: "pull_request_review_thread", TargetID: threadID.String(),
		Result: "success", After: map[string]any{
			"pull_request_id": prID.String(), "resolved": *req.Resolved, "actor": actor.Username,
		},
	})
	c.JSON(http.StatusOK, thread)
}
