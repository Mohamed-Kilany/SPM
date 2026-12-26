package workspace

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"spm-platform/api/internal/gitengine"
)

const (
	maxCodeOwnersFilePages = 10
	codeOwnersPageSize     = 100
)

// codeOwnersLocations is the documented GitHub CODEOWNERS lookup precedence.
var codeOwnersLocations = []string{".github/CODEOWNERS", "CODEOWNERS", "docs/CODEOWNERS"}

type codeOwnersRule struct {
	Pattern string
	Owners  []string
	matcher *regexp.Regexp
}

func compileCodeOwnersGlob(pattern string) *regexp.Regexp {
	raw := strings.TrimSpace(strings.ReplaceAll(pattern, "\\", "/"))
	if raw == "" {
		return nil
	}
	anchored := strings.HasPrefix(raw, "/")
	raw = strings.TrimLeft(raw, "/")
	dirOnly := strings.HasSuffix(raw, "/")
	raw = strings.Trim(raw, "/")
	if raw == "" {
		return nil
	}
	bare := !strings.Contains(raw, "/")
	if !anchored && bare {
		raw = "**/" + raw
	}
	if dirOnly {
		raw += "/**"
	}
	var b strings.Builder
	b.WriteString("^")
	for i := 0; i < len(raw); {
		switch raw[i] {
		case '*':
			if i+1 < len(raw) && raw[i+1] == '*' {
				i += 2
				if i < len(raw) && raw[i] == '/' {
					i++
					b.WriteString("(?:.*/)?")
				} else {
					b.WriteString(".*")
				}
				continue
			}
			b.WriteString("[^/]*")
			i++
		case '?':
			b.WriteString("[^/]")
			i++
		default:
			j := i
			for j < len(raw) && raw[j] != '*' && raw[j] != '?' {
				j++
			}
			b.WriteString(regexp.QuoteMeta(raw[i:j]))
			i = j
		}
	}
	b.WriteString("$")
	compiled, err := regexp.Compile(b.String())
	if err != nil {
		return nil
	}
	return compiled
}

// parseCodeOwners parses a CODEOWNERS file. Comments and blank lines are
// skipped; only @user and @org/team owner tokens are considered. Later matching
// rules win, matching GitHub semantics.
func parseCodeOwners(content string) []codeOwnersRule {
	rules := make([]codeOwnersRule, 0)
	for _, rawLine := range strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n") {
		line := rawLine
		if comment := strings.Index(line, "#"); comment >= 0 {
			line = line[:comment]
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		pattern := fields[0]
		if strings.HasPrefix(pattern, "!") {
			continue
		}
		matcher := compileCodeOwnersGlob(pattern)
		if matcher == nil {
			continue
		}
		owners := make([]string, 0, len(fields)-1)
		seen := map[string]bool{}
		for _, token := range fields[1:] {
			if !strings.HasPrefix(token, "@") || len(token) < 2 {
				continue
			}
			key := strings.ToLower(token)
			if seen[key] {
				continue
			}
			seen[key] = true
			owners = append(owners, token)
		}
		if len(owners) == 0 {
			continue
		}
		rules = append(rules, codeOwnersRule{Pattern: pattern, Owners: owners, matcher: matcher})
	}
	return rules
}

func cleanCodeOwnersPath(path string) string {
	cleaned := strings.TrimSpace(path)
	cleaned = strings.TrimPrefix(cleaned, "./")
	cleaned = strings.TrimLeft(cleaned, "/")
	return cleaned
}

func buildCodeOwnerRequirements(rules []codeOwnersRule, paths []string) []CodeOwnerRequirement {
	byRule := map[int][]string{}
	seenPaths := map[string]bool{}
	for _, rawPath := range paths {
		path := cleanCodeOwnersPath(rawPath)
		if path == "" || seenPaths[path] {
			continue
		}
		seenPaths[path] = true
		winner := -1
		for i := range rules {
			if rules[i].matcher != nil && rules[i].matcher.MatchString(path) {
				winner = i
			}
		}
		if winner >= 0 {
			byRule[winner] = append(byRule[winner], path)
		}
	}
	requirements := make([]CodeOwnerRequirement, 0, len(byRule))
	for i := range rules {
		matched := byRule[i]
		if len(matched) == 0 {
			continue
		}
		sort.Strings(matched)
		requirements = append(requirements, CodeOwnerRequirement{
			Pattern:    rules[i].Pattern,
			Paths:      matched,
			Owners:     append([]string(nil), rules[i].Owners...),
			ApprovedBy: []string{},
		})
	}
	return requirements
}

func codeOwnerTokensForTeam(team ReviewTeam) []string {
	keys := []string{strings.ToLower(strings.TrimSpace(team.Slug)), strings.ToLower(strings.TrimSpace(team.Name))}
	result := make([]string, 0, len(keys))
	seen := map[string]bool{}
	for _, key := range keys {
		if key == "" || seen[key] {
			continue
		}
		seen[key] = true
		result = append(result, key)
	}
	return result
}

func reviewMatchesCodeOwners(review PullRequestReview, owners []string, teams map[string][]string) bool {
	reviewer := strings.ToLower(strings.TrimSpace(review.Reviewer))
	if reviewer == "" {
		reviewer = strings.ToLower(strings.TrimSpace(review.ReviewerName))
	}
	if reviewer == "" {
		return false
	}
	for _, owner := range owners {
		token := strings.ToLower(strings.Trim(strings.TrimSpace(owner), "@"))
		if token == "" {
			continue
		}
		if !strings.Contains(token, "/") && token == reviewer {
			return true
		}
		candidates := []string{token}
		if slash := strings.LastIndex(token, "/"); slash >= 0 && slash+1 < len(token) {
			candidates = append(candidates, token[slash+1:])
		}
		for _, key := range candidates {
			if members, ok := teams[key]; ok {
				for _, member := range members {
					if strings.EqualFold(strings.TrimSpace(member), reviewer) {
						return true
					}
				}
			}
		}
	}
	return false
}

func isGitNotFoundError(err error) bool {
	if err == nil {
		return false
	}
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "status 404") ||
		strings.Contains(message, "not found") ||
		strings.Contains(message, "is not a file")
}

type codeOwnersEvaluation struct {
	Loaded       bool
	Source       string
	Error        string
	Requirements []CodeOwnerRequirement
	Teams        map[string][]string
}

func loadRepositoryCodeOwners(ctx context.Context, reader interface {
	GetRepositoryFile(context.Context, string, string, string) (gitengine.RepositoryFile, error)
}, repoName, ref string) (string, []codeOwnersRule, error) {
	for _, location := range codeOwnersLocations {
		file, err := reader.GetRepositoryFile(ctx, repoName, ref, location)
		if err != nil {
			if isGitNotFoundError(err) {
				continue
			}
			return "", nil, fmt.Errorf("load %s: %w", location, err)
		}
		if file.Type != "" && file.Type != "file" {
			continue
		}
		if file.TooLarge || file.Binary {
			return "", nil, fmt.Errorf("%s is too large or binary to evaluate", location)
		}
		return location, parseCodeOwners(file.Content), nil
	}
	return "", nil, nil
}

func loadProjectCodeOwnerTeams(ctx context.Context, db *pgxpool.Pool, projectID uuid.UUID) (map[string][]string, error) {
	rows, err := db.Query(ctx, `
		SELECT t.slug, t.name,
		       COALESCE(array_agg(u.username ORDER BY u.username) FILTER (WHERE u.username IS NOT NULL), '{}')
		FROM review_teams t
		LEFT JOIN review_team_members m ON m.team_id = t.id
		LEFT JOIN users u ON u.id = m.user_id
		WHERE t.project_id = $1
		GROUP BY t.id, t.slug, t.name`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	teams := map[string][]string{}
	for rows.Next() {
		var slug, name string
		var members []string
		if err := rows.Scan(&slug, &name, &members); err != nil {
			return nil, err
		}
		if members == nil {
			members = []string{}
		}
		for _, key := range codeOwnerTokensForTeam(ReviewTeam{Slug: slug, Name: name}) {
			teams[key] = append([]string(nil), members...)
		}
	}
	return teams, rows.Err()
}

// loadCodeOwnersEvaluation reads the project's local review teams, the
// repository CODEOWNERS file from the target branch and the PR's changed files
// within fixed bounds. Errors are returned in Result.Error so the merge box can
// fail closed with an explicit reason when the policy requires CODEOWNERS.
func (h *Handler) loadCodeOwnersEvaluation(ctx context.Context, projectID uuid.UUID, target pullRequestTarget, headSHA string) codeOwnersEvaluation {
	result := codeOwnersEvaluation{
		Requirements: []CodeOwnerRequirement{},
		Teams:        map[string][]string{},
	}
	teams, err := loadProjectCodeOwnerTeams(ctx, h.store.DB(), projectID)
	if err != nil {
		result.Error = "Failed to load review teams: " + err.Error()
		return result
	}
	result.Teams = teams
	if target.Provider != "gitea" || h.git == nil {
		result.Error = "Git provider is not configured to read CODEOWNERS"
		return result
	}
	ref := firstNonEmptyText(target.PullRequest.TargetBranch, target.DefaultBranch, "main")
	source, rules, err := loadRepositoryCodeOwners(ctx, h.git, target.RepositoryName, ref)
	if err != nil {
		result.Error = err.Error()
		return result
	}
	result.Loaded = true
	result.Source = source
	if len(rules) == 0 {
		return result
	}
	paths := []string{}
	truncated := false
	for page := 1; page <= maxCodeOwnersFilePages; page++ {
		files, hasMore, _, listErr := h.git.ListPullRequestFilesPage(ctx, target.RepositoryName, target.PullRequest.Number, page, codeOwnersPageSize)
		if listErr != nil {
			result.Error = "Failed to load changed files: " + listErr.Error()
			return result
		}
		for _, file := range files {
			if name := strings.TrimSpace(file.Filename); name != "" {
				paths = append(paths, name)
			}
		}
		if !hasMore {
			break
		}
		if page == maxCodeOwnersFilePages {
			truncated = true
		}
	}
	if truncated {
		result.Error = fmt.Sprintf("Changed files exceed the %d-file CODEOWNERS evaluation bound", maxCodeOwnersFilePages*codeOwnersPageSize)
		return result
	}
	result.Requirements = buildCodeOwnerRequirements(rules, paths)
	return result
}
