package workspace

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"spm-platform/api/internal/audit"
)

const (
	maxReviewTeams                = 20
	maxReviewTeamMembers          = 100
	maxReviewTeamNameRunes        = 100
	maxReviewTeamDescriptionRunes = 500
)

var reviewTeamSlugPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,99}$`)

// reviewDB is the subset of pgx shared by pools and transactions.
type reviewDB interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

func sanitizeReviewerList(values []string) []string {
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
	}
	return result
}

func normalizeReviewTeamTokens(values []string) ([]string, error) {
	seen := map[string]bool{}
	result := make([]string, 0, len(values))
	for _, raw := range values {
		token := strings.TrimSpace(raw)
		token = strings.TrimPrefix(token, "team:")
		token = strings.TrimSpace(token)
		token = strings.TrimPrefix(token, "@")
		token = strings.TrimSpace(token)
		if token == "" {
			continue
		}
		key := strings.ToLower(token)
		if seen[key] {
			continue
		}
		seen[key] = true
		result = append(result, token)
		if len(result) > maxReviewTeams {
			return nil, fmt.Errorf("A pull request may request at most %d review teams", maxReviewTeams)
		}
	}
	return result, nil
}

func slugifyReviewTeam(value string) string {
	var b strings.Builder
	lastDash := false
	for _, r := range strings.ToLower(strings.TrimSpace(value)) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
			lastDash = false
		case !lastDash:
			b.WriteByte('-')
			lastDash = true
		}
	}
	slug := strings.Trim(b.String(), "-")
	if len(slug) > 100 {
		slug = strings.TrimRight(slug[:100], "-")
	}
	return slug
}

func normalizeReviewTeamMemberNames(values []string) ([]string, error) {
	seen := map[string]bool{}
	result := make([]string, 0, len(values))
	for _, raw := range values {
		name := strings.TrimSpace(raw)
		if name == "" {
			continue
		}
		key := strings.ToLower(name)
		if seen[key] {
			continue
		}
		seen[key] = true
		result = append(result, name)
		if len(result) > maxReviewTeamMembers {
			return nil, fmt.Errorf("A review team may have at most %d members", maxReviewTeamMembers)
		}
	}
	return result, nil
}

type reviewTeamRequest struct {
	Name        string   `json:"name"`
	Slug        string   `json:"slug"`
	Description string   `json:"description"`
	Members     []string `json:"members"`
}

type normalizedReviewTeamInput struct {
	Name        string
	Slug        string
	Description string
	Members     []string
}

func normalizeReviewTeamInput(req reviewTeamRequest) (normalizedReviewTeamInput, error) {
	name := strings.TrimSpace(req.Name)
	if name == "" || len([]rune(name)) > maxReviewTeamNameRunes {
		return normalizedReviewTeamInput{}, fmt.Errorf("Review team name is required and must be at most %d characters", maxReviewTeamNameRunes)
	}
	description := strings.TrimSpace(req.Description)
	if len([]rune(description)) > maxReviewTeamDescriptionRunes {
		return normalizedReviewTeamInput{}, fmt.Errorf("Review team description must be at most %d characters", maxReviewTeamDescriptionRunes)
	}
	slug := strings.ToLower(strings.TrimSpace(req.Slug))
	if slug == "" {
		slug = slugifyReviewTeam(name)
	}
	if slug == "" || !reviewTeamSlugPattern.MatchString(slug) {
		return normalizedReviewTeamInput{}, fmt.Errorf("Review team slug must start with a letter or digit and use lowercase letters, digits, dots, underscores or hyphens")
	}
	members, err := normalizeReviewTeamMemberNames(req.Members)
	if err != nil {
		return normalizedReviewTeamInput{}, err
	}
	return normalizedReviewTeamInput{Name: name, Slug: slug, Description: description, Members: members}, nil
}

func loadReviewTeams(ctx context.Context, q reviewDB, projectID uuid.UUID) ([]ReviewTeam, error) {
	rows, err := q.Query(ctx, `
		SELECT t.id, t.project_id, t.name, t.slug, t.description,
		       COALESCE(t.created_by::text, ''), t.created_at, t.updated_at,
		       COALESCE(array_agg(u.username ORDER BY u.username) FILTER (WHERE u.username IS NOT NULL), '{}')
		FROM review_teams t
		LEFT JOIN review_team_members m ON m.team_id = t.id
		LEFT JOIN users u ON u.id = m.user_id
		WHERE t.project_id = $1
		GROUP BY t.id
		ORDER BY lower(t.name), t.id`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	teams := []ReviewTeam{}
	for rows.Next() {
		var team ReviewTeam
		var createdBy string
		var members []string
		if err := rows.Scan(&team.ID, &team.ProjectID, &team.Name, &team.Slug, &team.Description,
			&createdBy, &team.CreatedAt, &team.UpdatedAt, &members); err != nil {
			return nil, err
		}
		team.CreatedBy = parseUUIDPtr(createdBy)
		if members == nil {
			members = []string{}
		}
		team.Members = members
		teams = append(teams, team)
	}
	return teams, rows.Err()
}

func findReviewTeamByID(teams []ReviewTeam, teamID uuid.UUID) (ReviewTeam, bool) {
	for _, team := range teams {
		if team.ID == teamID {
			return team, true
		}
	}
	return ReviewTeam{}, false
}

// findReviewTeam matches a local team by slug, name or the last segment of an
// org-qualified provider token such as @org/platform.
func findReviewTeam(teams []ReviewTeam, token string) (ReviewTeam, bool) {
	normalized := strings.ToLower(strings.TrimSpace(token))
	normalized = strings.TrimPrefix(normalized, "@")
	if normalized == "" {
		return ReviewTeam{}, false
	}
	last := normalized
	if slash := strings.LastIndex(normalized, "/"); slash >= 0 && slash+1 < len(normalized) {
		last = normalized[slash+1:]
	}
	for _, team := range teams {
		slug := strings.ToLower(strings.TrimSpace(team.Slug))
		name := strings.ToLower(strings.TrimSpace(team.Name))
		if normalized == slug || normalized == name || last == slug || last == name {
			return team, true
		}
	}
	return ReviewTeam{}, false
}

// canonicalizeReviewTeamTokens converts matched team tokens to their canonical
// local slug. In strict mode an unknown team is rejected; non-strict mode is
// used for provider/legacy projections where tokens may not exist locally.
func canonicalizeReviewTeamTokens(teams []ReviewTeam, tokens []string, strict bool) ([]string, error) {
	normalized, err := normalizeReviewTeamTokens(tokens)
	if err != nil {
		return nil, err
	}
	result := make([]string, 0, len(normalized))
	seen := map[string]bool{}
	for _, token := range normalized {
		if team, ok := findReviewTeam(teams, token); ok {
			key := "slug:" + strings.ToLower(team.Slug)
			if !seen[key] {
				seen[key] = true
				result = append(result, team.Slug)
			}
			continue
		}
		if strict {
			return nil, fmt.Errorf("Unknown review team %q", token)
		}
		key := "token:" + strings.ToLower(token)
		if !seen[key] {
			seen[key] = true
			result = append(result, token)
		}
	}
	return result, nil
}

func matchedReviewTeams(teams []ReviewTeam, tokens []string) []ReviewTeam {
	seen := map[uuid.UUID]bool{}
	result := []ReviewTeam{}
	for _, token := range tokens {
		if team, ok := findReviewTeam(teams, token); ok && !seen[team.ID] {
			seen[team.ID] = true
			result = append(result, team)
		}
	}
	return result
}

func mergeReviewTeamTokens(teams []ReviewTeam, existing, additions []string) []string {
	result := sanitizeReviewerList(existing)
	if result == nil {
		result = []string{}
	}
	presentTokens := map[string]bool{}
	for _, token := range result {
		presentTokens[strings.ToLower(token)] = true
	}
	presentTeams := map[uuid.UUID]bool{}
	for _, token := range result {
		if team, ok := findReviewTeam(teams, token); ok {
			presentTeams[team.ID] = true
		}
	}
	for _, token := range sanitizeReviewerList(additions) {
		key := strings.ToLower(token)
		if presentTokens[key] {
			continue
		}
		if team, ok := findReviewTeam(teams, token); ok {
			if presentTeams[team.ID] {
				presentTokens[key] = true
				continue
			}
			presentTeams[team.ID] = true
		}
		presentTokens[key] = true
		result = append(result, token)
	}
	return result
}

type validatedReviewTeamMember struct {
	ID       uuid.UUID
	Username string
}

func validateReviewTeamMembers(ctx context.Context, q reviewDB, projectID uuid.UUID, requested []string) ([]validatedReviewTeamMember, error) {
	if len(requested) == 0 {
		return []validatedReviewTeamMember{}, nil
	}
	keys := make([]string, 0, len(requested))
	for _, name := range requested {
		keys = append(keys, strings.ToLower(name))
	}
	rows, err := q.Query(ctx, `
		SELECT lower(u.username), u.id, u.username
		FROM users u
		JOIN project_members pm ON pm.user_id = u.id
		WHERE pm.project_id = $1
		  AND lower(u.username) = ANY($2::text[])
		  AND u.is_active = TRUE`, projectID, keys)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	found := map[string]validatedReviewTeamMember{}
	for rows.Next() {
		var key string
		var member validatedReviewTeamMember
		if err := rows.Scan(&key, &member.ID, &member.Username); err != nil {
			return nil, err
		}
		found[key] = member
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	missing := []string{}
	result := make([]validatedReviewTeamMember, 0, len(requested))
	seen := map[string]bool{}
	for _, name := range requested {
		key := strings.ToLower(name)
		if seen[key] {
			continue
		}
		seen[key] = true
		member, ok := found[key]
		if !ok {
			missing = append(missing, name)
			continue
		}
		result = append(result, member)
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("Review team members must be active project members: %s", strings.Join(missing, ", "))
	}
	return result, nil
}

// ListReviewTeams handles GET /projects/:id/review-teams.
func (h *Handler) ListReviewTeams(c *gin.Context) {
	projectID, ok := parseProjectID(c)
	if !ok {
		return
	}
	teams, err := loadReviewTeams(c.Request.Context(), h.store.DB(), projectID)
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to load review teams")
		return
	}
	c.JSON(http.StatusOK, gin.H{"teams": teams, "count": len(teams)})
}

// CreateReviewTeam handles POST /projects/:id/review-teams.
func (h *Handler) CreateReviewTeam(c *gin.Context) {
	projectID, ok := parseProjectID(c)
	if !ok {
		return
	}
	var req reviewTeamRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		apiError(c, http.StatusBadRequest, "INVALID_REQUEST", "Request body is not valid JSON")
		return
	}
	input, err := normalizeReviewTeamInput(req)
	if err != nil {
		apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", err.Error())
		return
	}
	ctx := c.Request.Context()
	tx, err := h.store.DB().Begin(ctx)
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to create review team")
		return
	}
	defer tx.Rollback(ctx)
	members, err := validateReviewTeamMembers(ctx, tx, projectID, input.Members)
	if err != nil {
		apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", err.Error())
		return
	}
	actor := actorID(c)
	var team ReviewTeam
	var createdBy string
	err = tx.QueryRow(ctx, `
		INSERT INTO review_teams (project_id, name, slug, description, created_by)
		VALUES ($1,$2,$3,$4,$5)
		RETURNING id, project_id, name, slug, description, COALESCE(created_by::text, ''),
		          created_at, updated_at`,
		projectID, input.Name, input.Slug, input.Description, actor).Scan(
		&team.ID, &team.ProjectID, &team.Name, &team.Slug, &team.Description,
		&createdBy, &team.CreatedAt, &team.UpdatedAt)
	if err != nil {
		if isUniqueViolation(err) {
			apiError(c, http.StatusConflict, "TEAM_EXISTS", "A review team with that slug already exists")
			return
		}
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to create review team")
		return
	}
	team.CreatedBy = parseUUIDPtr(createdBy)
	team.Members = make([]string, 0, len(members))
	for _, member := range members {
		if _, err := tx.Exec(ctx, `
			INSERT INTO review_team_members (team_id, user_id, added_by)
			VALUES ($1,$2,$3)
			ON CONFLICT DO NOTHING`, team.ID, member.ID, actor); err != nil {
			apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to add review team members")
			return
		}
		team.Members = append(team.Members, member.Username)
	}
	if err := tx.Commit(ctx); err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to create review team")
		return
	}
	h.recordActivity(ctx, projectID, actor, "review_team", &team.ID, "created",
		"Created review team "+team.Name, map[string]any{"slug": team.Slug, "members": len(team.Members)})
	h.recordAudit(c, projectID, audit.Entry{
		Action: "review_team.created", TargetType: "review_team", TargetID: team.ID.String(),
		Result: "success", After: team,
	})
	c.JSON(http.StatusCreated, team)
}

// UpdateReviewTeam handles PUT /projects/:id/review-teams/:teamId.
func (h *Handler) UpdateReviewTeam(c *gin.Context) {
	projectID, ok := parseProjectID(c)
	if !ok {
		return
	}
	teamID, ok := parseParamID(c, "teamId")
	if !ok {
		return
	}
	var req reviewTeamRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		apiError(c, http.StatusBadRequest, "INVALID_REQUEST", "Request body is not valid JSON")
		return
	}
	input, err := normalizeReviewTeamInput(req)
	if err != nil {
		apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", err.Error())
		return
	}
	ctx := c.Request.Context()
	tx, err := h.store.DB().Begin(ctx)
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to update review team")
		return
	}
	defer tx.Rollback(ctx)
	var oldName, oldSlug, oldDescription string
	var oldCreatedBy string
	if err := tx.QueryRow(ctx, `
		SELECT name, slug, description, COALESCE(created_by::text, '')
		FROM review_teams WHERE id=$1 AND project_id=$2 FOR UPDATE`, teamID, projectID).
		Scan(&oldName, &oldSlug, &oldDescription, &oldCreatedBy); errors.Is(err, pgx.ErrNoRows) {
		apiError(c, http.StatusNotFound, "NOT_FOUND", "Review team not found")
		return
	} else if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to load review team")
		return
	}
	members, err := validateReviewTeamMembers(ctx, tx, projectID, input.Members)
	if err != nil {
		apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", err.Error())
		return
	}
	tag, err := tx.Exec(ctx, `
		UPDATE review_teams
		SET name=$3, slug=$4, description=$5, updated_at=NOW()
		WHERE id=$1 AND project_id=$2`, teamID, projectID, input.Name, input.Slug, input.Description)
	if err != nil {
		if isUniqueViolation(err) {
			apiError(c, http.StatusConflict, "TEAM_EXISTS", "A review team with that slug already exists")
			return
		}
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to update review team")
		return
	}
	if tag.RowsAffected() == 0 {
		apiError(c, http.StatusNotFound, "NOT_FOUND", "Review team not found")
		return
	}
	if _, err := tx.Exec(ctx, `DELETE FROM review_team_members WHERE team_id=$1`, teamID); err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to update review team members")
		return
	}
	for _, member := range members {
		if _, err := tx.Exec(ctx, `
			INSERT INTO review_team_members (team_id, user_id, added_by)
			VALUES ($1,$2,$3)
			ON CONFLICT DO NOTHING`, teamID, member.ID, actorID(c)); err != nil {
			apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to update review team members")
			return
		}
	}
	if _, err := tx.Exec(ctx, `
		UPDATE pr_review_assignments SET team_name=$2
		WHERE team_id=$1`, teamID, input.Name); err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to update review team assignments")
		return
	}
	if !strings.EqualFold(oldName, input.Name) || !strings.EqualFold(oldSlug, input.Slug) {
		if _, err := tx.Exec(ctx, `
			UPDATE pull_requests p
			SET requested_reviewer_teams = COALESCE((
				SELECT jsonb_agg(DISTINCT CASE
					WHEN lower(item.tok) IN (lower($2), lower($3)) THEN $4
					ELSE item.tok END)
				FROM jsonb_array_elements_text(
					CASE WHEN jsonb_typeof(p.requested_reviewer_teams)='array'
					     THEN p.requested_reviewer_teams ELSE '[]'::jsonb END
				) AS item(tok)
			), '[]'::jsonb),
			updated_at = NOW()
			WHERE p.repository_id IN (SELECT id FROM git_repositories WHERE project_id=$1)
			  AND EXISTS (
				SELECT 1 FROM jsonb_array_elements_text(
					CASE WHEN jsonb_typeof(p.requested_reviewer_teams)='array'
					     THEN p.requested_reviewer_teams ELSE '[]'::jsonb END
				) AS item(tok)
				WHERE lower(item.tok) IN (lower($2), lower($3))
			  )`, projectID, oldSlug, oldName, input.Slug); err != nil {
			apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to update pull request team reviewers")
			return
		}
	}
	if err := tx.Commit(ctx); err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to update review team")
		return
	}
	team := ReviewTeam{
		ID: teamID, ProjectID: projectID, Name: input.Name, Slug: input.Slug,
		Description: input.Description, CreatedBy: parseUUIDPtr(oldCreatedBy),
		Members: make([]string, 0, len(members)),
	}
	for _, member := range members {
		team.Members = append(team.Members, member.Username)
	}
	if loaded, loadErr := loadReviewTeams(ctx, h.store.DB(), projectID); loadErr == nil {
		if fresh, found := findReviewTeamByID(loaded, teamID); found {
			team = fresh
		}
	}
	h.recordActivity(ctx, projectID, actorID(c), "review_team", &teamID, "updated",
		"Updated review team "+input.Name, map[string]any{"slug": input.Slug, "members": len(team.Members)})
	h.recordAudit(c, projectID, audit.Entry{
		Action: "review_team.updated", TargetType: "review_team", TargetID: teamID.String(),
		Result: "success",
		Before: map[string]any{"name": oldName, "slug": oldSlug, "description": oldDescription},
		After:  map[string]any{"name": input.Name, "slug": input.Slug, "description": input.Description, "members": team.Members},
	})
	c.JSON(http.StatusOK, team)
}

// DeleteReviewTeam handles DELETE /projects/:id/review-teams/:teamId. Removing a
// team also removes its assignments and strips its token from pull requests.
func (h *Handler) DeleteReviewTeam(c *gin.Context) {
	projectID, ok := parseProjectID(c)
	if !ok {
		return
	}
	teamID, ok := parseParamID(c, "teamId")
	if !ok {
		return
	}
	ctx := c.Request.Context()
	tx, err := h.store.DB().Begin(ctx)
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to delete review team")
		return
	}
	defer tx.Rollback(ctx)
	var name, slug string
	if err := tx.QueryRow(ctx, `
		SELECT name, slug FROM review_teams WHERE id=$1 AND project_id=$2 FOR UPDATE`,
		teamID, projectID).Scan(&name, &slug); errors.Is(err, pgx.ErrNoRows) {
		apiError(c, http.StatusNotFound, "NOT_FOUND", "Review team not found")
		return
	} else if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to load review team")
		return
	}
	if _, err := tx.Exec(ctx, `
		UPDATE pull_requests p
		SET requested_reviewer_teams = COALESCE((
			SELECT jsonb_agg(item.tok)
			FROM jsonb_array_elements_text(
				CASE WHEN jsonb_typeof(p.requested_reviewer_teams)='array'
				     THEN p.requested_reviewer_teams ELSE '[]'::jsonb END
			) AS item(tok)
			WHERE lower(item.tok) NOT IN (lower($2), lower($3))
		), '[]'::jsonb),
		updated_at = NOW()
		WHERE p.repository_id IN (SELECT id FROM git_repositories WHERE project_id=$1)
		  AND EXISTS (
			SELECT 1 FROM jsonb_array_elements_text(
				CASE WHEN jsonb_typeof(p.requested_reviewer_teams)='array'
				     THEN p.requested_reviewer_teams ELSE '[]'::jsonb END
			) AS item(tok)
			WHERE lower(item.tok) IN (lower($2), lower($3))
		  )`, projectID, slug, name); err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to remove review team from pull requests")
		return
	}
	if _, err := tx.Exec(ctx, `
		DELETE FROM pr_review_assignments
		WHERE pull_request_id IN (
			SELECT p.id FROM pull_requests p
			JOIN git_repositories r ON r.id = p.repository_id
			WHERE r.project_id = $1
		)
		  AND (team_id = $2 OR (team_name <> '' AND lower(team_name) IN (lower($3), lower($4))))`,
		projectID, teamID, slug, name); err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to remove review team assignments")
		return
	}
	if _, err := tx.Exec(ctx, `DELETE FROM review_teams WHERE id=$1 AND project_id=$2`, teamID, projectID); err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to delete review team")
		return
	}
	if err := tx.Commit(ctx); err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to delete review team")
		return
	}
	h.recordActivity(ctx, projectID, actorID(c), "review_team", &teamID, "deleted",
		"Deleted review team "+name, nil)
	h.recordAudit(c, projectID, audit.Entry{
		Action: "review_team.deleted", TargetType: "review_team", TargetID: teamID.String(),
		Result: "success", Before: map[string]any{"name": name, "slug": slug},
	})
	c.Status(http.StatusNoContent)
}

type existingReviewAssignment struct {
	ID         uuid.UUID
	ReviewerID *uuid.UUID
	Reviewer   string
	TeamID     *uuid.UUID
	TeamName   string
}

// reconcilePullRequestAssignments makes the assignment rows match the supplied
// reviewer/team arrays while preserving rows already present.
func reconcilePullRequestAssignments(ctx context.Context, q reviewDB, projectID, prID uuid.UUID, teams []ReviewTeam, reviewers, teamTokens []string, actor *uuid.UUID) error {
	reviewerList := sanitizeReviewerList(reviewers)
	teamTokenList := sanitizeReviewerList(teamTokens)
	matchedTeams := matchedReviewTeams(teams, teamTokenList)
	desiredTeams := map[uuid.UUID]ReviewTeam{}
	for _, team := range matchedTeams {
		desiredTeams[team.ID] = team
	}
	desiredTeamTokens := map[string]bool{}
	for _, token := range teamTokenList {
		desiredTeamTokens[strings.ToLower(token)] = true
	}
	desiredUsers := map[string]string{}
	for _, login := range reviewerList {
		desiredUsers[strings.ToLower(login)] = login
	}

	rows, err := q.Query(ctx, `
		SELECT id, COALESCE(reviewer_id::text, ''), reviewer,
		       COALESCE(team_id::text, ''), team_name
		FROM pr_review_assignments
		WHERE pull_request_id = $1`, prID)
	if err != nil {
		return err
	}
	existing := []existingReviewAssignment{}
	for rows.Next() {
		var row existingReviewAssignment
		var reviewerID, teamID string
		if err := rows.Scan(&row.ID, &reviewerID, &row.Reviewer, &teamID, &row.TeamName); err != nil {
			rows.Close()
			return err
		}
		row.ReviewerID = parseUUIDPtr(reviewerID)
		row.TeamID = parseUUIDPtr(teamID)
		existing = append(existing, row)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	existingUsers := map[string]existingReviewAssignment{}
	presentTeams := map[uuid.UUID]uuid.UUID{}
	for _, row := range existing {
		isTeam := strings.TrimSpace(row.TeamName) != "" || row.TeamID != nil
		if !isTeam {
			key := strings.ToLower(strings.TrimSpace(row.Reviewer))
			if _, wanted := desiredUsers[key]; !wanted {
				if _, err := q.Exec(ctx, `DELETE FROM pr_review_assignments WHERE id=$1 AND pull_request_id=$2`, row.ID, prID); err != nil {
					return err
				}
				continue
			}
			if _, seen := existingUsers[key]; !seen {
				existingUsers[key] = row
			}
			continue
		}
		var candidate ReviewTeam
		found := false
		if row.TeamID != nil {
			candidate, found = desiredTeams[*row.TeamID]
		}
		if !found {
			if team, ok := findReviewTeam(teams, row.TeamName); ok {
				if desired, wanted := desiredTeams[team.ID]; wanted {
					candidate, found = desired, true
				}
			}
		}
		if found {
			if _, seen := presentTeams[candidate.ID]; !seen {
				presentTeams[candidate.ID] = row.ID
			}
			if row.TeamID == nil {
				if _, err := q.Exec(ctx, `UPDATE pr_review_assignments SET team_id=$2 WHERE id=$1`, row.ID, candidate.ID); err != nil {
					return err
				}
			}
			continue
		}
		if desiredTeamTokens[strings.ToLower(strings.TrimSpace(row.TeamName))] {
			continue
		}
		if _, err := q.Exec(ctx, `DELETE FROM pr_review_assignments WHERE id=$1 AND pull_request_id=$2`, row.ID, prID); err != nil {
			return err
		}
	}

	var assignedBy any
	if actor != nil {
		assignedBy = *actor
	}

	type userInfo struct {
		ID   uuid.UUID
		Name string
	}
	usersByKey := map[string]userInfo{}
	if len(reviewerList) > 0 {
		keys := make([]string, 0, len(reviewerList))
		for _, login := range reviewerList {
			keys = append(keys, strings.ToLower(login))
		}
		userRows, err := q.Query(ctx, `
			SELECT lower(username), id, COALESCE(NULLIF(display_name, ''), username)
			FROM users WHERE lower(username) = ANY($1::text[])`, keys)
		if err != nil {
			return err
		}
		for userRows.Next() {
			var key string
			var info userInfo
			if err := userRows.Scan(&key, &info.ID, &info.Name); err != nil {
				userRows.Close()
				return err
			}
			usersByKey[key] = info
		}
		userRows.Close()
		if err := userRows.Err(); err != nil {
			return err
		}
	}
	for _, login := range reviewerList {
		key := strings.ToLower(login)
		info, hasUser := usersByKey[key]
		if row, ok := existingUsers[key]; ok {
			if row.ReviewerID == nil && hasUser {
				if _, err := q.Exec(ctx, `
					UPDATE pr_review_assignments SET reviewer_id=$2, reviewer_name=$3
					WHERE id=$1 AND reviewer_id IS NULL`, row.ID, info.ID, info.Name); err != nil {
					return err
				}
			}
			continue
		}
		var reviewerID any
		reviewerName := login
		if hasUser {
			reviewerID = info.ID
			reviewerName = info.Name
		}
		if _, err := q.Exec(ctx, `
			INSERT INTO pr_review_assignments
				(pull_request_id, reviewer_id, reviewer, reviewer_name, assigned_by)
			VALUES ($1,$2,$3,$4,$5)
			ON CONFLICT DO NOTHING`, prID, reviewerID, login, reviewerName, assignedBy); err != nil {
			return err
		}
	}
	for _, team := range matchedTeams {
		if _, ok := presentTeams[team.ID]; ok {
			continue
		}
		if _, err := q.Exec(ctx, `
			INSERT INTO pr_review_assignments
				(pull_request_id, team_id, team_name, assigned_by)
			VALUES ($1,$2,$3,$4)
			ON CONFLICT DO NOTHING`, prID, team.ID, team.Name, assignedBy); err != nil {
			return err
		}
	}
	return nil
}

// seedPullRequestAssignmentsFromStored adds missing assignment rows from the
// pull request's stored reviewer arrays without removing locally removed rows.
func (h *Handler) seedPullRequestAssignmentsFromStored(ctx context.Context, projectID, prID uuid.UUID, tx pgx.Tx) error {
	var q reviewDB = h.store.DB()
	if tx != nil {
		q = tx
	}
	if _, err := q.Exec(ctx, `
		INSERT INTO pr_review_assignments
			(pull_request_id, reviewer_id, reviewer, reviewer_name, assigned_by)
		SELECT DISTINCT ON (lower(TRIM(item.login)))
			p.id, u.id, TRIM(item.login),
			COALESCE(NULLIF(u.display_name, ''), TRIM(item.login)), NULL::uuid
		FROM pull_requests p
		JOIN git_repositories r ON r.id = p.repository_id AND r.project_id = $2
		CROSS JOIN LATERAL jsonb_array_elements_text(
			CASE WHEN jsonb_typeof(p.requested_reviewers) = 'array'
			     THEN p.requested_reviewers ELSE '[]'::jsonb END
		) AS item(login)
		LEFT JOIN users u ON lower(u.username) = lower(TRIM(item.login))
		WHERE p.id = $1 AND TRIM(item.login) <> ''
		ORDER BY lower(TRIM(item.login))
		ON CONFLICT DO NOTHING`, prID, projectID); err != nil {
		return err
	}
	if _, err := q.Exec(ctx, `
		INSERT INTO pr_review_assignments
			(pull_request_id, team_id, team_name, assigned_by)
		SELECT DISTINCT
			p.id, t.id, COALESCE(t.name, TRIM(item.team)), NULL::uuid
		FROM pull_requests p
		JOIN git_repositories r ON r.id = p.repository_id AND r.project_id = $2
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
		ON CONFLICT DO NOTHING`, prID, projectID); err != nil {
		return err
	}
	return nil
}

func loadPullRequestAssignments(ctx context.Context, q reviewDB, prID uuid.UUID) ([]PullRequestReviewAssignment, error) {
	rows, err := q.Query(ctx, `
		SELECT id, pull_request_id, COALESCE(reviewer_id::text, ''), reviewer, reviewer_name,
		       COALESCE(team_id::text, ''), team_name, COALESCE(assigned_by::text, ''), created_at
		FROM pr_review_assignments
		WHERE pull_request_id = $1
		ORDER BY created_at ASC, id ASC`, prID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	assignments := []PullRequestReviewAssignment{}
	for rows.Next() {
		var assignment PullRequestReviewAssignment
		var reviewerID, teamID, assignedBy string
		if err := rows.Scan(&assignment.ID, &assignment.PullRequestID, &reviewerID,
			&assignment.Reviewer, &assignment.ReviewerName, &teamID, &assignment.TeamName,
			&assignedBy, &assignment.CreatedAt); err != nil {
			return nil, err
		}
		assignment.ReviewerID = parseUUIDPtr(reviewerID)
		assignment.TeamID = parseUUIDPtr(teamID)
		assignment.AssignedBy = parseUUIDPtr(assignedBy)
		assignments = append(assignments, assignment)
	}
	return assignments, rows.Err()
}

func (h *Handler) loadPullRequestForProject(ctx context.Context, q reviewDB, projectID, prID uuid.UUID) (PullRequest, error) {
	return scanPullRequestRow(q.QueryRow(ctx, `
		SELECT `+pullRequestSelectColumns+`
		FROM pull_requests p
		JOIN git_repositories r ON r.id = p.repository_id
		WHERE p.id = $1 AND r.project_id = $2`, prID, projectID))
}

// GetReviewQueue handles GET /projects/:id/review-queue. It lists open pull
// requests assigned to the authenticated reviewer directly or via a team.
func (h *Handler) GetReviewQueue(c *gin.Context) {
	projectID, ok := parseProjectID(c)
	if !ok {
		return
	}
	ctx := c.Request.Context()
	actor, err := h.resolveActorProfile(ctx, c)
	if errors.Is(err, errNoActorIdentity) {
		apiError(c, http.StatusUnauthorized, "UNAUTHORIZED", "Reviewer identity could not be resolved")
		return
	}
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to resolve reviewer identity")
		return
	}
	rows, err := h.store.DB().Query(ctx, `
		SELECT `+pullRequestSelectColumns+`
		FROM pull_requests p
		JOIN git_repositories r ON r.id = p.repository_id
		WHERE r.project_id = $1
		  AND p.status IN ('open', 'draft')
		  AND EXISTS (
			SELECT 1 FROM pr_review_assignments a
			WHERE a.pull_request_id = p.id
			  AND (
				(a.team_name = '' AND (
					a.reviewer_id = $2 OR lower(a.reviewer) = lower($3)
				))
				OR (a.team_name <> '' AND EXISTS (
					SELECT 1
					FROM review_team_members m
					JOIN review_teams t ON t.id = m.team_id
					WHERE m.user_id = $2
					  AND t.project_id = r.project_id
					  AND (
						t.id = a.team_id
						OR lower(t.name) = lower(a.team_name)
						OR lower(t.slug) = lower(a.team_name)
						OR lower(t.name) = lower(regexp_replace(a.team_name, '^.*/', ''))
						OR lower(t.slug) = lower(regexp_replace(a.team_name, '^.*/', ''))
					  )
				))
			  )
		  )
		ORDER BY p.updated_at DESC, p.number DESC
		LIMIT 200`, projectID, actor.ID, actor.Username)
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to load review queue")
		return
	}
	pullRequests := []PullRequest{}
	for rows.Next() {
		pr, err := scanPullRequestRow(rows)
		if err != nil {
			rows.Close()
			apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to load review queue")
			return
		}
		pullRequests = append(pullRequests, pr)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to load review queue")
		return
	}
	prIDs := make([]uuid.UUID, 0, len(pullRequests))
	for _, pr := range pullRequests {
		prIDs = append(prIDs, pr.ID)
	}
	latestReviews := map[uuid.UUID]PullRequestReview{}
	if len(prIDs) > 0 {
		reviewRows, err := h.store.DB().Query(ctx, `
			SELECT DISTINCT ON (r.pull_request_id) `+pullRequestReviewSelectColumns+`
			FROM pr_reviews r
			WHERE r.pull_request_id = ANY($1::uuid[])
			  AND (r.reviewer_id = $2 OR lower(r.reviewer) = lower($3))
			ORDER BY r.pull_request_id, r.submitted_at DESC, r.created_at DESC, r.id DESC`,
			prIDs, actor.ID, actor.Username)
		if err != nil {
			apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to load review queue")
			return
		}
		for reviewRows.Next() {
			review, err := scanPullRequestReview(reviewRows)
			if err != nil {
				reviewRows.Close()
				apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to load review queue")
				return
			}
			latestReviews[review.PullRequestID] = review
		}
		reviewRows.Close()
		if err := reviewRows.Err(); err != nil {
			apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to load review queue")
			return
		}
	}
	items := make([]ReviewQueueItem, 0, len(pullRequests))
	for _, pr := range pullRequests {
		item := ReviewQueueItem{PullRequest: pr, MyReviewState: "pending"}
		if review, ok := latestReviews[pr.ID]; ok {
			state := strings.ToLower(strings.TrimSpace(review.State))
			if state != "" {
				item.MyReviewState = state
			}
			if state == reviewStateApproved {
				headSHA := strings.TrimSpace(pr.HeadSHA)
				item.MyReviewStale = review.Stale ||
					(headSHA != "" && strings.TrimSpace(review.CommitSHA) != headSHA)
			}
		}
		items = append(items, item)
	}
	c.JSON(http.StatusOK, gin.H{"items": items, "count": len(items)})
}

type reviewerAssignmentRequest struct {
	Reviewers []string `json:"reviewers"`
	Teams     []string `json:"teams"`
}

func writePullRequestReviewerArrays(ctx context.Context, q reviewDB, prID uuid.UUID, reviewers, teams []string) error {
	reviewersJSON, _ := json.Marshal(reviewers)
	teamsJSON, _ := json.Marshal(teams)
	_, err := q.Exec(ctx, `
		UPDATE pull_requests
		SET requested_reviewers=$2::jsonb, requested_reviewer_teams=$3::jsonb, updated_at=NOW()
		WHERE id=$1`, prID, reviewersJSON, teamsJSON)
	return err
}

// AddPullRequestReviewers handles POST /projects/:id/pull-requests/:prId/reviewers.
func (h *Handler) AddPullRequestReviewers(c *gin.Context) {
	projectID, ok := parseProjectID(c)
	if !ok {
		return
	}
	prID, ok := parseParamID(c, "prId")
	if !ok {
		return
	}
	var req reviewerAssignmentRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		apiError(c, http.StatusBadRequest, "INVALID_REQUEST", "Request body is not valid JSON")
		return
	}
	if len(req.Reviewers) == 0 && len(req.Teams) == 0 {
		apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", "At least one reviewer or review team is required")
		return
	}
	requestedReviewers, err := normalizeRequestedReviewers(req.Reviewers)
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
	teams, err := loadReviewTeams(ctx, h.store.DB(), projectID)
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to load review teams")
		return
	}
	requestedTeams, err := canonicalizeReviewTeamTokens(teams, req.Teams, true)
	if err != nil {
		apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", err.Error())
		return
	}
	reviewers, err := normalizeRequestedReviewers(append(append([]string{}, target.PullRequest.RequestedReviewers...), requestedReviewers...))
	if err != nil {
		apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", err.Error())
		return
	}
	teamTokens := mergeReviewTeamTokens(teams, target.PullRequest.RequestedReviewerTeams, requestedTeams)
	if len(teamTokens) > maxReviewTeams {
		apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", fmt.Sprintf("A pull request may request at most %d review teams", maxReviewTeams))
		return
	}
	reviewersChanged := !sameStringSlices(target.PullRequest.RequestedReviewers, reviewers)
	teamsChanged := !sameStringSlices(target.PullRequest.RequestedReviewerTeams, teamTokens)
	tx, err := h.store.DB().Begin(ctx)
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to assign reviewers")
		return
	}
	defer tx.Rollback(ctx)
	if err := writePullRequestReviewerArrays(ctx, tx, prID, reviewers, teamTokens); err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to assign reviewers")
		return
	}
	if err := reconcilePullRequestAssignments(ctx, tx, projectID, prID, teams, reviewers, teamTokens, &actor.ID); err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to assign reviewers")
		return
	}
	if err := tx.Commit(ctx); err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to assign reviewers")
		return
	}
	if reviewersChanged || teamsChanged {
		h.recordActivity(ctx, projectID, actorID(c), "pull_request", &prID, "reviewers_assigned",
			fmt.Sprintf("%s requested reviewers on PR #%d", displayActor(actor), target.PullRequest.Number),
			map[string]any{"reviewers": reviewers, "teams": teamTokens})
		h.recordAudit(c, projectID, audit.Entry{
			Action: "pull_request.reviewers.assigned", TargetType: "pull_request", TargetID: prID.String(),
			Result: "success", After: map[string]any{
				"requested_reviewers": reviewers, "requested_reviewer_teams": teamTokens,
				"added_reviewers": requestedReviewers, "added_teams": requestedTeams,
			},
		})
	}
	updated, err := h.loadPullRequestForProject(ctx, h.store.DB(), projectID, prID)
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to load pull request")
		return
	}
	assignments, err := loadPullRequestAssignments(ctx, h.store.DB(), prID)
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to load reviewer assignments")
		return
	}
	c.JSON(http.StatusOK, gin.H{"pull_request": updated, "assignments": assignments})
}

// RemovePullRequestReviewer handles DELETE /projects/:id/pull-requests/:prId/reviewers/:login.
func (h *Handler) RemovePullRequestReviewer(c *gin.Context) {
	projectID, ok := parseProjectID(c)
	if !ok {
		return
	}
	prID, ok := parseParamID(c, "prId")
	if !ok {
		return
	}
	login := strings.TrimSpace(c.Param("login"))
	if login == "" {
		apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", "Reviewer login is required")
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
	found := false
	reviewers := make([]string, 0, len(target.PullRequest.RequestedReviewers))
	for _, existing := range target.PullRequest.RequestedReviewers {
		if strings.EqualFold(strings.TrimSpace(existing), login) {
			found = true
			continue
		}
		reviewers = append(reviewers, existing)
	}
	if !found {
		apiError(c, http.StatusNotFound, "NOT_FOUND", "Reviewer is not requested on this pull request")
		return
	}
	teams, err := loadReviewTeams(ctx, h.store.DB(), projectID)
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to load review teams")
		return
	}
	teamTokens := append([]string{}, target.PullRequest.RequestedReviewerTeams...)
	tx, err := h.store.DB().Begin(ctx)
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to remove reviewer")
		return
	}
	defer tx.Rollback(ctx)
	if err := writePullRequestReviewerArrays(ctx, tx, prID, reviewers, teamTokens); err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to remove reviewer")
		return
	}
	if err := reconcilePullRequestAssignments(ctx, tx, projectID, prID, teams, reviewers, teamTokens, &actor.ID); err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to remove reviewer")
		return
	}
	if err := tx.Commit(ctx); err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to remove reviewer")
		return
	}
	h.recordActivity(ctx, projectID, actorID(c), "pull_request", &prID, "reviewers_removed",
		fmt.Sprintf("%s removed reviewer %s from PR #%d", displayActor(actor), login, target.PullRequest.Number),
		map[string]any{"removed_reviewer": login, "reviewers": reviewers})
	h.recordAudit(c, projectID, audit.Entry{
		Action: "pull_request.reviewers.removed", TargetType: "pull_request", TargetID: prID.String(),
		Result: "success", After: map[string]any{
			"requested_reviewers": reviewers, "requested_reviewer_teams": teamTokens,
			"removed_reviewer": login,
		},
	})
	c.Status(http.StatusNoContent)
}

// RemovePullRequestReviewerTeam handles DELETE /projects/:id/pull-requests/:prId/reviewer-teams/:team.
func (h *Handler) RemovePullRequestReviewerTeam(c *gin.Context) {
	projectID, ok := parseProjectID(c)
	if !ok {
		return
	}
	prID, ok := parseParamID(c, "prId")
	if !ok {
		return
	}
	teamToken := strings.TrimSpace(c.Param("team"))
	if teamToken == "" {
		apiError(c, http.StatusBadRequest, "VALIDATION_ERROR", "Review team is required")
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
	teams, err := loadReviewTeams(ctx, h.store.DB(), projectID)
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to load review teams")
		return
	}
	var targetTeam *ReviewTeam
	if team, found := findReviewTeam(teams, teamToken); found {
		targetTeam = &team
	}
	found := false
	teamTokens := make([]string, 0, len(target.PullRequest.RequestedReviewerTeams))
	for _, existing := range target.PullRequest.RequestedReviewerTeams {
		match := strings.EqualFold(strings.TrimSpace(existing), strings.TrimPrefix(teamToken, "@"))
		if !match && targetTeam != nil {
			if team, ok := findReviewTeam(teams, existing); ok && team.ID == targetTeam.ID {
				match = true
			}
		}
		if match {
			found = true
			continue
		}
		teamTokens = append(teamTokens, existing)
	}
	if !found {
		apiError(c, http.StatusNotFound, "NOT_FOUND", "Review team is not requested on this pull request")
		return
	}
	reviewers := append([]string{}, target.PullRequest.RequestedReviewers...)
	tx, err := h.store.DB().Begin(ctx)
	if err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to remove review team")
		return
	}
	defer tx.Rollback(ctx)
	if err := writePullRequestReviewerArrays(ctx, tx, prID, reviewers, teamTokens); err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to remove review team")
		return
	}
	if err := reconcilePullRequestAssignments(ctx, tx, projectID, prID, teams, reviewers, teamTokens, &actor.ID); err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to remove review team")
		return
	}
	if err := tx.Commit(ctx); err != nil {
		apiError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "Failed to remove review team")
		return
	}
	h.recordActivity(ctx, projectID, actorID(c), "pull_request", &prID, "reviewers_removed",
		fmt.Sprintf("%s removed review team %s from PR #%d", displayActor(actor), teamToken, target.PullRequest.Number),
		map[string]any{"removed_team": teamToken, "teams": teamTokens})
	h.recordAudit(c, projectID, audit.Entry{
		Action: "pull_request.reviewers.removed", TargetType: "pull_request", TargetID: prID.String(),
		Result: "success", After: map[string]any{
			"requested_reviewers": reviewers, "requested_reviewer_teams": teamTokens,
			"removed_team": teamToken,
		},
	})
	c.Status(http.StatusNoContent)
}
