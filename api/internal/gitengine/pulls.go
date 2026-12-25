package gitengine

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	// MaxPullRequestDiffBytes bounds provider diff parsing for files changed.
	MaxPullRequestDiffBytes = 2 << 20
	// MaxWorkflowJobLogBytes bounds a provider job log returned through SPM.
	MaxWorkflowJobLogBytes = 1 << 20
	maxPullRequestScanPage = 50
	maxPullRequestSubPages = 10
)

// PullRequestLabel is one repository label attached to a pull request.
type PullRequestLabel struct {
	ID          int64  `json:"id"`
	Name        string `json:"name"`
	Color       string `json:"color"`
	Description string `json:"description"`
}

// PullRequestInfo is the normalized Gitea pull request projection returned by
// SPM. Gitea remains the source of truth; this struct is read-only.
type PullRequestInfo struct {
	ProviderID             int64              `json:"provider_id"`
	Number                 int                `json:"number"`
	Title                  string             `json:"title"`
	Body                   string             `json:"body"`
	State                  string             `json:"state"`
	Draft                  bool               `json:"draft"`
	Merged                 bool               `json:"merged"`
	Mergeable              bool               `json:"mergeable"`
	MergeCommitSHA         string             `json:"merge_commit_sha"`
	HTMLURL                string             `json:"html_url"`
	Author                 string             `json:"author"`
	AuthorName             string             `json:"author_name"`
	Labels                 []PullRequestLabel `json:"labels"`
	RequestedReviewers     []string           `json:"requested_reviewers"`
	RequestedReviewerTeams []string           `json:"requested_reviewer_teams"`
	HeadRef                string             `json:"head_ref"`
	HeadSHA                string             `json:"head_sha"`
	BaseRef                string             `json:"base_ref"`
	BaseSHA                string             `json:"base_sha"`
	Additions              int                `json:"additions"`
	Deletions              int                `json:"deletions"`
	ChangedFiles           int                `json:"changed_files"`
	Comments               int                `json:"comments"`
	ReviewComments         int                `json:"review_comments"`
	MergedBy               string             `json:"merged_by"`
	CreatedAt              time.Time          `json:"created_at"`
	UpdatedAt              time.Time          `json:"updated_at"`
	ClosedAt               *time.Time         `json:"closed_at"`
	MergedAt               *time.Time         `json:"merged_at"`
}

// ListPullRequestsOptions carries provider-safe pull request list filters.
// Reviewer and exact derived-state filtering happens in the API layer because
// Gitea does not expose a reviewer query parameter.
type ListPullRequestsOptions struct {
	State    string
	Author   string
	LabelIDs []int64
	Page     int
	Limit    int
}

type giteaUser struct {
	Login     string `json:"login"`
	FullName  string `json:"full_name"`
	AvatarURL string `json:"avatar_url"`
}

type giteaLabel struct {
	ID          int64  `json:"id"`
	Name        string `json:"name"`
	Color       string `json:"color"`
	Description string `json:"description"`
}

type giteaPRBranch struct {
	Label string `json:"label"`
	Ref   string `json:"ref"`
	SHA   string `json:"sha"`
}

type giteaTeam struct {
	Name string `json:"name"`
}

type giteaPullRequest struct {
	ID                 int64          `json:"id"`
	Number             int            `json:"number"`
	Title              string         `json:"title"`
	Body               string         `json:"body"`
	State              string         `json:"state"`
	Draft              bool           `json:"draft"`
	Merged             bool           `json:"merged"`
	Mergeable          bool           `json:"mergeable"`
	MergeCommitSHA     string         `json:"merge_commit_sha"`
	HTMLURL            string         `json:"html_url"`
	User               *giteaUser     `json:"user"`
	Labels             []giteaLabel   `json:"labels"`
	RequestedReviewers []*giteaUser   `json:"requested_reviewers"`
	RequestedTeams     []*giteaTeam   `json:"requested_reviewers_teams"`
	Head               *giteaPRBranch `json:"head"`
	Base               *giteaPRBranch `json:"base"`
	Additions          int            `json:"additions"`
	Deletions          int            `json:"deletions"`
	ChangedFiles       int            `json:"changed_files"`
	Comments           int            `json:"comments"`
	ReviewComments     int            `json:"review_comments"`
	MergedBy           *giteaUser     `json:"merged_by"`
	CreatedAt          time.Time      `json:"created_at"`
	UpdatedAt          time.Time      `json:"updated_at"`
	ClosedAt           *time.Time     `json:"closed_at"`
	MergedAt           *time.Time     `json:"merged_at"`
}

func normalizePullRequest(raw giteaPullRequest) PullRequestInfo {
	info := PullRequestInfo{
		ProviderID: raw.ID, Number: raw.Number, Title: raw.Title, Body: raw.Body,
		State: strings.ToLower(strings.TrimSpace(raw.State)), Draft: raw.Draft,
		Merged: raw.Merged, Mergeable: raw.Mergeable, MergeCommitSHA: raw.MergeCommitSHA,
		HTMLURL: raw.HTMLURL, Additions: raw.Additions, Deletions: raw.Deletions,
		ChangedFiles: raw.ChangedFiles, Comments: raw.Comments, ReviewComments: raw.ReviewComments,
		CreatedAt: raw.CreatedAt, UpdatedAt: raw.UpdatedAt, ClosedAt: raw.ClosedAt, MergedAt: raw.MergedAt,
		Labels:                 make([]PullRequestLabel, 0, len(raw.Labels)),
		RequestedReviewers:     make([]string, 0, len(raw.RequestedReviewers)),
		RequestedReviewerTeams: make([]string, 0, len(raw.RequestedTeams)),
	}
	if raw.User != nil {
		info.Author = raw.User.Login
		info.AuthorName = firstNonEmptyString(raw.User.FullName, raw.User.Login)
	}
	for _, label := range raw.Labels {
		info.Labels = append(info.Labels, PullRequestLabel{
			ID: label.ID, Name: label.Name, Color: label.Color, Description: label.Description,
		})
	}
	for _, reviewer := range raw.RequestedReviewers {
		if reviewer != nil && strings.TrimSpace(reviewer.Login) != "" {
			info.RequestedReviewers = append(info.RequestedReviewers, reviewer.Login)
		}
	}
	for _, team := range raw.RequestedTeams {
		if team != nil && strings.TrimSpace(team.Name) != "" {
			info.RequestedReviewerTeams = append(info.RequestedReviewerTeams, team.Name)
		}
	}
	if raw.Head != nil {
		info.HeadRef = raw.Head.Ref
		info.HeadSHA = raw.Head.SHA
	}
	if raw.Base != nil {
		info.BaseRef = raw.Base.Ref
		info.BaseSHA = raw.Base.SHA
	}
	if raw.MergedBy != nil {
		info.MergedBy = raw.MergedBy.Login
	}
	return info
}

func firstNonEmptyString(values ...string) string {
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

// ListPullRequestsPage reads one bounded provider page. Coarse provider filters
// (state, poster, label IDs) are pushed down to Gitea; callers apply reviewer
// and exact derived-state filters without trusting the provider to know SPM's
// status vocabulary.
func (c *Client) ListPullRequestsPage(ctx context.Context, repoName string, opts ListPullRequestsOptions) ([]PullRequestInfo, bool, error) {
	page := opts.Page
	if page < 1 {
		page = 1
	}
	limit := opts.Limit
	if limit < 1 || limit > maxPullRequestScanPage {
		limit = 20
	}
	query := url.Values{}
	query.Set("state", firstNonEmptyString(strings.ToLower(strings.TrimSpace(opts.State)), "open"))
	query.Set("sort", "recentupdate")
	query.Set("page", strconv.Itoa(page))
	query.Set("limit", strconv.Itoa(limit))
	if author := strings.TrimSpace(opts.Author); author != "" {
		query.Set("poster", author)
	}
	if len(opts.LabelIDs) > 0 {
		ids := make([]string, 0, len(opts.LabelIDs))
		for _, id := range opts.LabelIDs {
			ids = append(ids, strconv.FormatInt(id, 10))
		}
		query.Set("labels", strings.Join(ids, ","))
	}
	var raw []giteaPullRequest
	_, headers, err := c.fetchJSON(ctx, c.repoAPIPath(repoName, "/pulls?"+query.Encode()), &raw)
	if err != nil {
		return nil, false, err
	}
	items := make([]PullRequestInfo, 0, len(raw))
	for _, pr := range raw {
		items = append(items, normalizePullRequest(pr))
	}
	return items, pageHasMore(headers, page, limit, len(items)), nil
}

// ListRepositoryLabels returns all repository labels bounded to a handful of
// provider pages. Label names are resolved to IDs before pushing label filters
// down to Gitea's pulls API.
func (c *Client) ListRepositoryLabels(ctx context.Context, repoName string) ([]PullRequestLabel, error) {
	const pageSize = 50
	labels := make([]PullRequestLabel, 0)
	seen := map[int64]bool{}
	for page := 1; page <= 5; page++ {
		var raw []giteaLabel
		_, headers, err := c.fetchJSON(ctx, c.repoAPIPath(repoName, fmt.Sprintf("/labels?page=%d&limit=%d", page, pageSize)), &raw)
		if err != nil {
			return nil, err
		}
		for _, label := range raw {
			if seen[label.ID] {
				continue
			}
			seen[label.ID] = true
			labels = append(labels, PullRequestLabel{
				ID: label.ID, Name: label.Name, Color: label.Color, Description: label.Description,
			})
		}
		if !pageHasMore(headers, page, pageSize, len(raw)) {
			break
		}
	}
	sort.SliceStable(labels, func(i, j int) bool {
		return strings.ToLower(labels[i].Name) < strings.ToLower(labels[j].Name)
	})
	return labels, nil
}

// GetPullRequest reads the detailed provider projection for one pull request.
func (c *Client) GetPullRequest(ctx context.Context, repoName string, number int) (PullRequestInfo, error) {
	if number <= 0 {
		return PullRequestInfo{}, fmt.Errorf("gitengine: invalid pull request number %d", number)
	}
	var raw giteaPullRequest
	status, _, err := c.fetchJSON(ctx, c.repoAPIPath(repoName, fmt.Sprintf("/pulls/%d", number)), &raw)
	if status == http.StatusNotFound {
		return PullRequestInfo{}, fmt.Errorf("gitengine: pull request #%d not found: %w", number, ErrRepositoryNotFound)
	}
	if err != nil {
		return PullRequestInfo{}, err
	}
	return normalizePullRequest(raw), nil
}

// PullRequestCommit is one commit in a pull request.
type PullRequestCommit struct {
	SHA         string    `json:"sha"`
	Message     string    `json:"message"`
	AuthorName  string    `json:"author_name"`
	AuthorEmail string    `json:"author_email"`
	AuthorLogin string    `json:"author_login"`
	CommittedAt time.Time `json:"committed_at"`
	HTMLURL     string    `json:"html_url"`
	FilesCount  int       `json:"files_count"`
	Additions   int       `json:"additions"`
	Deletions   int       `json:"deletions"`
}

// ListPullRequestCommits reads one bounded page of PR commits.
func (c *Client) ListPullRequestCommits(ctx context.Context, repoName string, number, page, limit int) ([]PullRequestCommit, bool, error) {
	if number <= 0 {
		return nil, false, fmt.Errorf("gitengine: invalid pull request number %d", number)
	}
	if page < 1 {
		page = 1
	}
	if limit < 1 || limit > 100 {
		limit = 30
	}
	var raw []struct {
		SHA     string `json:"sha"`
		HTMLURL string `json:"html_url"`
		Commit  struct {
			Message string `json:"message"`
			Author  struct {
				Name  string    `json:"name"`
				Email string    `json:"email"`
				Date  time.Time `json:"date"`
			} `json:"author"`
		} `json:"commit"`
		Author *giteaUser `json:"author"`
		Stats  *struct {
			Additions int `json:"additions"`
			Deletions int `json:"deletions"`
		} `json:"stats"`
		Files []struct {
			Filename string `json:"filename"`
		} `json:"files"`
	}
	_, headers, err := c.fetchJSON(ctx, c.repoAPIPath(repoName, fmt.Sprintf("/pulls/%d/commits?page=%d&limit=%d&verification=false&files=true", number, page, limit)), &raw)
	if err != nil {
		return nil, false, err
	}
	commits := make([]PullRequestCommit, 0, len(raw))
	for _, entry := range raw {
		commit := PullRequestCommit{
			SHA: entry.SHA, Message: entry.Commit.Message, HTMLURL: entry.HTMLURL,
			AuthorName: entry.Commit.Author.Name, AuthorEmail: entry.Commit.Author.Email,
			CommittedAt: entry.Commit.Author.Date, FilesCount: len(entry.Files),
		}
		if entry.Author != nil {
			commit.AuthorLogin = entry.Author.Login
		}
		if entry.Stats != nil {
			commit.Additions = entry.Stats.Additions
			commit.Deletions = entry.Stats.Deletions
		}
		commits = append(commits, commit)
	}
	return commits, pageHasMore(headers, page, limit, len(commits)), nil
}

// PullRequestComment is an issue-style conversation comment on a PR.
type PullRequestComment struct {
	ID         int64     `json:"id"`
	Body       string    `json:"body"`
	Author     string    `json:"author"`
	AuthorName string    `json:"author_name"`
	CreatedAt  time.Time `json:"created_at"`
	UpdatedAt  time.Time `json:"updated_at"`
	HTMLURL    string    `json:"html_url"`
}

// ListIssueComments reads all bounded issue comments on a PR.
func (c *Client) ListIssueComments(ctx context.Context, repoName string, number int) ([]PullRequestComment, error) {
	if number <= 0 {
		return nil, fmt.Errorf("gitengine: invalid pull request number %d", number)
	}
	return collectPages(func(page int) ([]PullRequestComment, bool, error) {
		const pageSize = 50
		var raw []struct {
			ID      int64      `json:"id"`
			Body    string     `json:"body"`
			User    *giteaUser `json:"user"`
			Created time.Time  `json:"created_at"`
			Updated time.Time  `json:"updated_at"`
			HTMLURL string     `json:"html_url"`
		}
		_, headers, err := c.fetchJSON(ctx, c.repoAPIPath(repoName, fmt.Sprintf("/issues/%d/comments?page=%d&limit=%d", number, page, pageSize)), &raw)
		if err != nil {
			return nil, false, err
		}
		items := make([]PullRequestComment, 0, len(raw))
		for _, entry := range raw {
			comment := PullRequestComment{
				ID: entry.ID, Body: entry.Body, CreatedAt: entry.Created, UpdatedAt: entry.Updated, HTMLURL: entry.HTMLURL,
			}
			if entry.User != nil {
				comment.Author = entry.User.Login
				comment.AuthorName = firstNonEmptyString(entry.User.FullName, entry.User.Login)
			}
			items = append(items, comment)
		}
		return items, pageHasMore(headers, page, pageSize, len(items)), nil
	})
}

// PullRequestReview is one submitted pull request review.
type PullRequestReview struct {
	ID            int64     `json:"id"`
	State         string    `json:"state"`
	Body          string    `json:"body"`
	Reviewer      string    `json:"reviewer"`
	ReviewerName  string    `json:"reviewer_name"`
	CommitID      string    `json:"commit_id"`
	Stale         bool      `json:"stale"`
	Dismissed     bool      `json:"dismissed"`
	Official      bool      `json:"official"`
	CommentsCount int       `json:"comments_count"`
	SubmittedAt   time.Time `json:"submitted_at"`
	UpdatedAt     time.Time `json:"updated_at"`
	HTMLURL       string    `json:"html_url"`
}

// ListPullRequestReviews reads all bounded reviews for a PR.
func (c *Client) ListPullRequestReviews(ctx context.Context, repoName string, number int) ([]PullRequestReview, error) {
	if number <= 0 {
		return nil, fmt.Errorf("gitengine: invalid pull request number %d", number)
	}
	return collectPages(func(page int) ([]PullRequestReview, bool, error) {
		const pageSize = 50
		var raw []struct {
			ID        int64      `json:"id"`
			State     string     `json:"state"`
			Body      string     `json:"body"`
			User      *giteaUser `json:"user"`
			CommitID  string     `json:"commit_id"`
			Stale     bool       `json:"stale"`
			Dismissed bool       `json:"dismissed"`
			Official  bool       `json:"official"`
			Comments  int        `json:"comments_count"`
			Submitted time.Time  `json:"submitted_at"`
			Updated   time.Time  `json:"updated_at"`
			HTMLURL   string     `json:"html_url"`
		}
		_, headers, err := c.fetchJSON(ctx, c.repoAPIPath(repoName, fmt.Sprintf("/pulls/%d/reviews?page=%d&limit=%d", number, page, pageSize)), &raw)
		if err != nil {
			return nil, false, err
		}
		items := make([]PullRequestReview, 0, len(raw))
		for _, entry := range raw {
			review := PullRequestReview{
				ID: entry.ID, State: strings.ToUpper(strings.TrimSpace(entry.State)), Body: entry.Body,
				CommitID: entry.CommitID, Stale: entry.Stale, Dismissed: entry.Dismissed,
				Official: entry.Official, CommentsCount: entry.Comments, SubmittedAt: entry.Submitted,
				UpdatedAt: entry.Updated, HTMLURL: entry.HTMLURL,
			}
			if entry.User != nil {
				review.Reviewer = entry.User.Login
				review.ReviewerName = firstNonEmptyString(entry.User.FullName, entry.User.Login)
			}
			items = append(items, review)
		}
		return items, pageHasMore(headers, page, pageSize, len(items)), nil
	})
}

// PullRequestReviewComment is one inline review comment on a PR diff.
type PullRequestReviewComment struct {
	ID               int64     `json:"id"`
	ReviewID         int64     `json:"review_id"`
	Body             string    `json:"body"`
	Author           string    `json:"author"`
	AuthorName       string    `json:"author_name"`
	Path             string    `json:"path"`
	CommitID         string    `json:"commit_id"`
	OriginalCommitID string    `json:"original_commit_id"`
	DiffHunk         string    `json:"diff_hunk"`
	Line             int       `json:"line"`
	OriginalLine     int       `json:"original_line"`
	CreatedAt        time.Time `json:"created_at"`
	UpdatedAt        time.Time `json:"updated_at"`
	HTMLURL          string    `json:"html_url"`
}

// ListPullRequestReviewComments reads inline comments for one review.
func (c *Client) ListPullRequestReviewComments(ctx context.Context, repoName string, number int, reviewID int64) ([]PullRequestReviewComment, error) {
	if number <= 0 || reviewID <= 0 {
		return nil, fmt.Errorf("gitengine: invalid pull request review %d/%d", number, reviewID)
	}
	return collectPages(func(page int) ([]PullRequestReviewComment, bool, error) {
		const pageSize = 50
		var raw []struct {
			ID       int64      `json:"id"`
			Body     string     `json:"body"`
			User     *giteaUser `json:"user"`
			ReviewID int64      `json:"pull_request_review_id"`
			Path     string     `json:"path"`
			CommitID string     `json:"commit_id"`
			OrigID   string     `json:"original_commit_id"`
			DiffHunk string     `json:"diff_hunk"`
			Position uint64     `json:"position"`
			OldPos   uint64     `json:"original_position"`
			Created  time.Time  `json:"created_at"`
			Updated  time.Time  `json:"updated_at"`
			HTMLURL  string     `json:"html_url"`
		}
		_, headers, err := c.fetchJSON(ctx, c.repoAPIPath(repoName, fmt.Sprintf("/pulls/%d/reviews/%d/comments?page=%d&limit=%d", number, reviewID, page, pageSize)), &raw)
		if err != nil {
			return nil, false, err
		}
		items := make([]PullRequestReviewComment, 0, len(raw))
		for _, entry := range raw {
			comment := PullRequestReviewComment{
				ID: entry.ID, ReviewID: entry.ReviewID, Body: entry.Body, Path: entry.Path,
				CommitID: entry.CommitID, OriginalCommitID: entry.OrigID, DiffHunk: entry.DiffHunk,
				Line: int(entry.Position), OriginalLine: int(entry.OldPos), CreatedAt: entry.Created,
				UpdatedAt: entry.Updated, HTMLURL: entry.HTMLURL,
			}
			if entry.User != nil {
				comment.Author = entry.User.Login
				comment.AuthorName = firstNonEmptyString(entry.User.FullName, entry.User.Login)
			}
			items = append(items, comment)
		}
		return items, pageHasMore(headers, page, pageSize, len(items)), nil
	})
}

// PullRequestTimelineItem is one issue timeline event. Gitea omits code review
// comments (type=code) from this endpoint; callers merge review comments
// separately so the conversation timeline is complete.
type PullRequestTimelineItem struct {
	ID                int64     `json:"id"`
	Type              string    `json:"type"`
	Body              string    `json:"body"`
	Author            string    `json:"author"`
	AuthorName        string    `json:"author_name"`
	CreatedAt         time.Time `json:"created_at"`
	UpdatedAt         time.Time `json:"updated_at"`
	HTMLURL           string    `json:"html_url"`
	RefCommitSHA      string    `json:"ref_commit_sha"`
	ReviewID          int64     `json:"review_id"`
	Label             string    `json:"label"`
	LabelColor        string    `json:"label_color"`
	OldTitle          string    `json:"old_title"`
	NewTitle          string    `json:"new_title"`
	OldRef            string    `json:"old_ref"`
	NewRef            string    `json:"new_ref"`
	Assignee          string    `json:"assignee"`
	AssigneeTeam      string    `json:"assignee_team"`
	RemovedAssignee   bool      `json:"removed_assignee"`
	RefIssueNumber    int       `json:"ref_issue_number"`
	RefIssueTitle     string    `json:"ref_issue_title"`
	RefAction         string    `json:"ref_action"`
	DependentIssueNum int       `json:"dependent_issue_number"`
}

// ListIssueTimeline reads all bounded timeline events for a PR.
func (c *Client) ListIssueTimeline(ctx context.Context, repoName string, number int) ([]PullRequestTimelineItem, error) {
	if number <= 0 {
		return nil, fmt.Errorf("gitengine: invalid pull request number %d", number)
	}
	return collectPages(func(page int) ([]PullRequestTimelineItem, bool, error) {
		const pageSize = 50
		var raw []struct {
			ID       int64       `json:"id"`
			Type     string      `json:"type"`
			Body     string      `json:"body"`
			User     *giteaUser  `json:"user"`
			Created  time.Time   `json:"created_at"`
			Updated  time.Time   `json:"updated_at"`
			HTMLURL  string      `json:"html_url"`
			Commit   string      `json:"ref_commit_sha"`
			ReviewID int64       `json:"review_id"`
			Label    *giteaLabel `json:"label"`
			OldTitle string      `json:"old_title"`
			NewTitle string      `json:"new_title"`
			OldRef   string      `json:"old_ref"`
			NewRef   string      `json:"new_ref"`
			Assignee *giteaUser  `json:"assignee"`
			Team     *giteaTeam  `json:"assignee_team"`
			Removed  bool        `json:"removed_assignee"`
			RefIssue *struct {
				Number int    `json:"number"`
				Title  string `json:"title"`
			} `json:"ref_issue"`
			RefAction      string `json:"ref_action"`
			DependentIssue *struct {
				Number int `json:"number"`
			} `json:"dependent_issue"`
		}
		_, headers, err := c.fetchJSON(ctx, c.repoAPIPath(repoName, fmt.Sprintf("/issues/%d/timeline?page=%d&limit=%d", number, page, pageSize)), &raw)
		if err != nil {
			return nil, false, err
		}
		items := make([]PullRequestTimelineItem, 0, len(raw))
		for _, entry := range raw {
			item := PullRequestTimelineItem{
				ID: entry.ID, Type: entry.Type, Body: entry.Body, CreatedAt: entry.Created,
				UpdatedAt: entry.Updated, HTMLURL: entry.HTMLURL, RefCommitSHA: entry.Commit,
				ReviewID: entry.ReviewID, OldTitle: entry.OldTitle, NewTitle: entry.NewTitle,
				OldRef: entry.OldRef, NewRef: entry.NewRef, RemovedAssignee: entry.Removed,
				RefAction: entry.RefAction,
			}
			if entry.User != nil {
				item.Author = entry.User.Login
				item.AuthorName = firstNonEmptyString(entry.User.FullName, entry.User.Login)
			}
			if entry.Label != nil {
				item.Label = entry.Label.Name
				item.LabelColor = entry.Label.Color
			}
			if entry.Assignee != nil {
				item.Assignee = entry.Assignee.Login
			}
			if entry.Team != nil {
				item.AssigneeTeam = entry.Team.Name
			}
			if entry.RefIssue != nil {
				item.RefIssueNumber = entry.RefIssue.Number
				item.RefIssueTitle = entry.RefIssue.Title
			}
			if entry.DependentIssue != nil {
				item.DependentIssueNum = entry.DependentIssue.Number
			}
			items = append(items, item)
		}
		return items, pageHasMore(headers, page, pageSize, len(items)), nil
	})
}

// CommitStatus is one provider commit status entry.
type CommitStatus struct {
	ID          int64     `json:"id"`
	Context     string    `json:"context"`
	Status      string    `json:"status"`
	Description string    `json:"description"`
	TargetURL   string    `json:"target_url"`
	Creator     string    `json:"creator"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

// CombinedCommitStatus is the latest provider status per context for a commit.
type CombinedCommitStatus struct {
	SHA        string         `json:"sha"`
	State      string         `json:"state"`
	TotalCount int            `json:"total_count"`
	Statuses   []CommitStatus `json:"statuses"`
}

// GetCombinedCommitStatus reads the latest statuses for a commit ref.
func (c *Client) GetCombinedCommitStatus(ctx context.Context, repoName, ref string) (CombinedCommitStatus, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return CombinedCommitStatus{}, fmt.Errorf("gitengine: commit ref is required")
	}
	const pageSize = 50
	merged := CombinedCommitStatus{Statuses: []CommitStatus{}}
	byContext := map[string]int{}
	for page := 1; page <= 5; page++ {
		var raw struct {
			SHA        string `json:"sha"`
			State      string `json:"state"`
			TotalCount int    `json:"total_count"`
			Statuses   []struct {
				ID          int64      `json:"id"`
				Context     string     `json:"context"`
				Status      string     `json:"status"`
				Description string     `json:"description"`
				TargetURL   string     `json:"target_url"`
				Creator     *giteaUser `json:"creator"`
				CreatedAt   time.Time  `json:"created_at"`
				UpdatedAt   time.Time  `json:"updated_at"`
			} `json:"statuses"`
		}
		_, headers, err := c.fetchJSON(ctx, c.repoAPIPath(repoName, fmt.Sprintf("/commits/%s/status?page=%d&limit=%d", url.PathEscape(ref), page, pageSize)), &raw)
		if err != nil {
			return CombinedCommitStatus{}, err
		}
		merged.SHA = firstNonEmptyString(raw.SHA, ref)
		merged.State = strings.ToLower(strings.TrimSpace(raw.State))
		if raw.TotalCount > merged.TotalCount {
			merged.TotalCount = raw.TotalCount
		}
		for _, entry := range raw.Statuses {
			status := CommitStatus{
				ID: entry.ID, Context: entry.Context, Status: strings.ToLower(strings.TrimSpace(entry.Status)),
				Description: entry.Description, TargetURL: entry.TargetURL,
				CreatedAt: entry.CreatedAt, UpdatedAt: entry.UpdatedAt,
			}
			if entry.Creator != nil {
				status.Creator = entry.Creator.Login
			}
			if existing, ok := byContext[status.Context]; ok {
				if status.CreatedAt.After(merged.Statuses[existing].CreatedAt) {
					merged.Statuses[existing] = status
				}
				continue
			}
			byContext[status.Context] = len(merged.Statuses)
			merged.Statuses = append(merged.Statuses, status)
		}
		if !pageHasMore(headers, page, pageSize, len(raw.Statuses)) {
			break
		}
	}
	return merged, nil
}

// BranchProtection is the subset of a Gitea branch protection rule used for
// required status check mapping.
type BranchProtection struct {
	RuleName            string   `json:"rule_name"`
	EnableStatusCheck   bool     `json:"enable_status_check"`
	StatusCheckContexts []string `json:"status_check_contexts"`
}

// ListBranchProtections reads repository branch protection rules.
func (c *Client) ListBranchProtections(ctx context.Context, repoName string) ([]BranchProtection, error) {
	var raw []struct {
		RuleName            string   `json:"rule_name"`
		BranchName          string   `json:"branch_name"`
		EnableStatusCheck   bool     `json:"enable_status_check"`
		StatusCheckContexts []string `json:"status_check_contexts"`
	}
	if err := c.getJSON(ctx, c.repoAPIPath(repoName, "/branch_protections"), &raw); err != nil {
		return nil, err
	}
	rules := make([]BranchProtection, 0, len(raw))
	for _, entry := range raw {
		rule := BranchProtection{
			RuleName:            firstNonEmptyString(entry.RuleName, entry.BranchName),
			EnableStatusCheck:   entry.EnableStatusCheck,
			StatusCheckContexts: entry.StatusCheckContexts,
		}
		if rule.StatusCheckContexts == nil {
			rule.StatusCheckContexts = []string{}
		}
		rules = append(rules, rule)
	}
	return rules, nil
}

// PullRequestFile is one changed file in a pull request review.
type PullRequestFile struct {
	Filename         string `json:"filename"`
	PreviousFilename string `json:"previous_filename,omitempty"`
	Status           string `json:"status"`
	Additions        int    `json:"additions"`
	Deletions        int    `json:"deletions"`
	Changes          int    `json:"changes"`
	Patch            string `json:"patch"`
	Binary           bool   `json:"binary"`
}

// ListPullRequestFilesPage reads one bounded page of changed files and
// backfills patches from the provider's bounded raw diff because Gitea 1.27's
// ChangedFile schema omits patch content.
func (c *Client) ListPullRequestFilesPage(ctx context.Context, repoName string, number, page, limit int) ([]PullRequestFile, bool, bool, error) {
	if number <= 0 {
		return nil, false, false, fmt.Errorf("gitengine: invalid pull request number %d", number)
	}
	if page < 1 {
		page = 1
	}
	if limit < 1 || limit > 100 {
		limit = 50
	}
	var raw []struct {
		Filename         string `json:"filename"`
		PreviousFilename string `json:"previous_filename"`
		Status           string `json:"status"`
		Additions        int    `json:"additions"`
		Deletions        int    `json:"deletions"`
		Changes          int    `json:"changes"`
	}
	_, headers, err := c.fetchJSON(ctx, c.repoAPIPath(repoName, fmt.Sprintf("/pulls/%d/files?page=%d&limit=%d", number, page, limit)), &raw)
	if err != nil {
		return nil, false, false, err
	}
	files := make([]PullRequestFile, 0, len(raw))
	for _, entry := range raw {
		files = append(files, PullRequestFile{
			Filename: entry.Filename, PreviousFilename: entry.PreviousFilename, Status: entry.Status,
			Additions: entry.Additions, Deletions: entry.Deletions, Changes: entry.Changes,
		})
	}
	diffBytes, truncated, diffErr := c.GetPullRequestDiff(ctx, repoName, number)
	if diffErr == nil {
		patches := parsePullRequestDiff(diffBytes)
		for index := range files {
			if patch, ok := patches[files[index].Filename]; ok {
				files[index].Patch = patch.Patch
				files[index].Binary = patch.Binary
			} else if files[index].PreviousFilename != "" {
				if patch, ok := patches[files[index].PreviousFilename]; ok {
					files[index].Patch = patch.Patch
					files[index].Binary = patch.Binary
				}
			}
		}
	}
	return files, pageHasMore(headers, page, limit, len(files)), truncated, nil
}

// GetPullRequestDiff downloads the raw unified diff for a PR, bounded by
// MaxPullRequestDiffBytes. The truncated flag is true when the provider diff
// exceeded the bound.
func (c *Client) GetPullRequestDiff(ctx context.Context, repoName string, number int) ([]byte, bool, error) {
	if number <= 0 {
		return nil, false, fmt.Errorf("gitengine: invalid pull request number %d", number)
	}
	body, truncated, err := c.fetchRaw(ctx, c.repoAPIPath(repoName, fmt.Sprintf("/pulls/%d.diff", number)), MaxPullRequestDiffBytes)
	if err != nil {
		return nil, false, err
	}
	return body, truncated, nil
}

// GetPullRequestFiles returns changed files and patches for an internal review
// using the first bounded page.
func (c *Client) GetPullRequestFiles(ctx context.Context, repoName string, number int) ([]PullRequestFile, error) {
	files, _, _, err := c.ListPullRequestFilesPage(ctx, repoName, number, 1, 100)
	return files, err
}

// GetWorkflowJobLogs downloads a bounded job log from Gitea Actions.
func (c *Client) GetWorkflowJobLogs(ctx context.Context, repoName string, jobID int64) ([]byte, bool, error) {
	if jobID <= 0 {
		return nil, false, fmt.Errorf("gitengine: invalid workflow job id %d", jobID)
	}
	return c.fetchRaw(ctx, c.repoAPIPath(repoName, fmt.Sprintf("/actions/jobs/%d/logs", jobID)), MaxWorkflowJobLogBytes)
}

func (c *Client) fetchRaw(ctx context.Context, endpoint string, maxBytes int64) ([]byte, bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, false, fmt.Errorf("gitengine: build request: %w", err)
	}
	req.Header.Set("Authorization", "token "+c.token)
	req.Header.Set("Accept", "*/*")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, false, fmt.Errorf("gitengine: request failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, false, fmt.Errorf("gitengine: Gitea rejected GITEA_API_TOKEN (status %d); re-run start-stack.ps1 to provision a valid service token", resp.StatusCode)
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, false, fmt.Errorf("gitengine: unexpected status %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	limited := io.LimitReader(resp.Body, maxBytes+1)
	body, err := io.ReadAll(limited)
	if err != nil {
		return nil, false, fmt.Errorf("gitengine: read response: %w", err)
	}
	if int64(len(body)) > maxBytes {
		return body[:maxBytes], true, nil
	}
	return body, false, nil
}

func collectPages[T any](fetch func(page int) ([]T, bool, error)) ([]T, error) {
	all := make([]T, 0)
	for page := 1; page <= maxPullRequestSubPages; page++ {
		items, hasMore, err := fetch(page)
		if err != nil {
			return nil, err
		}
		all = append(all, items...)
		if !hasMore {
			break
		}
	}
	return all, nil
}

// parsePullRequestDiff maps normalized file paths to their unified patch body.
// The parser follows git's diff headers, including renames, deletions,
// quoted paths and binary sections, so provider metadata and diff patches are
// joined without guessing line positions.
type parsedDiffPatch struct {
	Patch  string
	Binary bool
}

func parsePullRequestDiff(diff []byte) map[string]parsedDiffPatch {
	result := map[string]parsedDiffPatch{}
	text := strings.ReplaceAll(string(diff), "\r\n", "\n")
	lines := strings.Split(text, "\n")
	start := -1
	sections := make([][]string, 0)
	for i, line := range lines {
		if strings.HasPrefix(line, "diff --git ") {
			if start >= 0 {
				sections = append(sections, lines[start:i])
			}
			start = i
		}
	}
	if start >= 0 {
		sections = append(sections, lines[start:])
	}
	if len(sections) == 0 && strings.Contains(text, "@@ ") {
		sections = append(sections, lines)
	}
	for _, section := range sections {
		oldPath, newPath, renameFrom, renameTo := "", "", "", ""
		binary := false
		hunkStart := -1
		for i, line := range section {
			switch {
			case strings.HasPrefix(line, "--- "):
				oldPath = cleanDiffPath(strings.TrimPrefix(line, "--- "))
			case strings.HasPrefix(line, "+++ "):
				newPath = cleanDiffPath(strings.TrimPrefix(line, "+++ "))
			case strings.HasPrefix(line, "rename from "):
				renameFrom = unquoteGitPath(strings.TrimPrefix(line, "rename from "))
			case strings.HasPrefix(line, "rename to "):
				renameTo = unquoteGitPath(strings.TrimPrefix(line, "rename to "))
			case strings.HasPrefix(line, "Binary files ") || strings.HasPrefix(line, "GIT binary patch"):
				binary = true
				if strings.HasPrefix(line, "Binary files ") && strings.HasSuffix(line, " differ") {
					inner := strings.TrimSuffix(strings.TrimPrefix(line, "Binary files "), " differ")
					if split := strings.Index(inner, " and "); split >= 0 {
						oldPath = cleanDiffPath(inner[:split])
						newPath = cleanDiffPath(inner[split+len(" and "):])
					}
				}
			case strings.HasPrefix(line, "@@ "):
				if hunkStart < 0 {
					hunkStart = i
				}
			}
		}
		if hunkStart < 0 && !binary && renameFrom == "" && renameTo == "" {
			continue
		}
		patchText := ""
		if hunkStart >= 0 {
			patchLines := append([]string(nil), section[hunkStart:]...)
			for len(patchLines) > 0 && patchLines[len(patchLines)-1] == "" {
				patchLines = patchLines[:len(patchLines)-1]
			}
			patchText = strings.Join(patchLines, "\n")
		}
		current := firstNonEmptyString(newPath, renameTo, oldPath, renameFrom)
		if current == "" || current == "/dev/null" {
			current = firstNonEmptyString(oldPath, renameFrom)
		}
		if current == "" || current == "/dev/null" {
			continue
		}
		parsed := parsedDiffPatch{Patch: patchText, Binary: binary}
		result[current] = parsed
		for _, alias := range []string{oldPath, newPath, renameFrom, renameTo} {
			if alias != "" && alias != "/dev/null" {
				result[alias] = parsed
			}
		}
	}
	return result
}

func cleanDiffPath(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "/dev/null" {
		return raw
	}
	// Git may append a tab + timestamp in diffs generated by older tools.
	if idx := strings.IndexByte(raw, '\t'); idx >= 0 {
		raw = raw[:idx]
	}
	raw = unquoteGitPath(strings.TrimSpace(raw))
	raw = strings.TrimPrefix(raw, "a/")
	raw = strings.TrimPrefix(raw, "b/")
	return raw
}

func unquoteGitPath(value string) string {
	value = strings.TrimSpace(value)
	if !strings.HasPrefix(value, `"`) || !strings.HasSuffix(value, `"`) {
		return value
	}
	if unquoted, err := strconv.Unquote(value); err == nil {
		return unquoted
	}
	return strings.Trim(value, `"`)
}
