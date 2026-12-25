package gitengine

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"spm-platform/api/internal/metrics"
)

// Client is a Gitea HTTP API client that implements Provisioner and BranchCreator.
type Client struct {
	baseURL    string
	token      string
	org        string
	httpClient *http.Client
}

// New creates a Client reading GITEA_BASE_URL, GITEA_API_TOKEN, and GITEA_ORG
// from environment variables. GITEA_ORG defaults to "spm" if not set.
func New() *Client {
	baseURL := os.Getenv("GITEA_BASE_URL")
	token := os.Getenv("GITEA_API_TOKEN")
	org := os.Getenv("GITEA_ORG")
	if org == "" {
		org = "spm"
	}
	return NewWithConfig(baseURL, token, org)
}

// NewWithConfig creates a Client with explicit configuration (useful in tests).
func NewWithConfig(baseURL, token, org string) *Client {
	return &Client{
		baseURL: strings.TrimRight(baseURL, "/"),
		token:   token,
		org:     org,
		httpClient: &http.Client{
			Timeout:   5 * time.Second,
			Transport: metrics.InstrumentTransport("gitea", nil),
		},
	}
}

// slugify converts a human-readable name into a URL-safe repo slug:
// lowercase, spaces replaced with hyphens, non-alphanumeric/hyphen chars removed.
var nonSlugRe = regexp.MustCompile(`[^a-z0-9-]`)

func slugify(name string) string {
	s := strings.ToLower(name)
	s = strings.ReplaceAll(s, " ", "-")
	s = nonSlugRe.ReplaceAllString(s, "")
	return s
}

// ProvisionRepo creates a Git repository in the Gitea org for the given project.
// The repository is named after a slugified version of name.
// The call enforces a 5-second timeout via the embedded http.Client.
// Returns nil if the repository already exists (idempotent).
func (c *Client) ProvisionRepo(ctx context.Context, projectID, name string) error {
	type createRepoRequest struct {
		Name        string `json:"name"`
		Description string `json:"description"`
		Private     bool   `json:"private"`
		AutoInit    bool   `json:"auto_init"`
	}

	payload := createRepoRequest{
		Name:        slugify(name),
		Description: fmt.Sprintf("Repository for project %s", projectID),
		Private:     false,
		AutoInit:    true,
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("gitengine: marshal provision request: %w", err)
	}

	url := fmt.Sprintf("%s/api/v1/orgs/%s/repos", c.baseURL, c.org)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("gitengine: build provision request: %w", err)
	}
	req.Header.Set("Authorization", "token "+c.token)
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("gitengine: provision repo %q: %w", payload.Name, err)
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusCreated:
		return nil
	case http.StatusConflict: // 409 — repo already exists, treat as success
		return nil
	default:
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("gitengine: provision repo %q: unexpected status %d: %s",
			payload.Name, resp.StatusCode, strings.TrimSpace(string(respBody)))
	}
}

// EnsureRepoWebhook registers a Gitea webhook that posts push, pull request
// and workflow events to SPM. Duplicate registration is treated as success.
func (c *Client) EnsureRepoWebhook(ctx context.Context, repoName, webhookURL, secret string) error {
	if webhookURL == "" {
		return nil
	}
	type hookConfig struct {
		URL         string `json:"url"`
		ContentType string `json:"content_type"`
		Secret      string `json:"secret"`
	}
	type hookRequest struct {
		Type   string     `json:"type"`
		Active bool       `json:"active"`
		Events []string   `json:"events"`
		Config hookConfig `json:"config"`
	}
	payload := hookRequest{
		Type: "gitea", Active: true,
		Events: []string{"push", "pull_request", "pull_request_review", "workflow_run"},
		Config: hookConfig{URL: webhookURL, ContentType: "json", Secret: secret},
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("gitengine: marshal webhook request: %w", err)
	}
	endpoint := c.repoAPIPath(repoName, "/hooks")
	var hooks []struct {
		ID     int64  `json:"id"`
		Type   string `json:"type"`
		Config struct {
			URL string `json:"url"`
		} `json:"config"`
	}
	if err := c.getJSON(ctx, endpoint, &hooks); err != nil {
		return fmt.Errorf("gitengine: list webhooks for %q: %w", repoName, err)
	}
	var hookID int64
	for _, hook := range hooks {
		if hook.Type != "gitea" || !strings.Contains(hook.Config.URL, "/api/v1/webhooks/gitea") {
			continue
		}
		if hookID == 0 {
			hookID = hook.ID
			continue
		}
		// Remove duplicate SPM webhooks left by older provisioning runs.
		delReq, err := http.NewRequestWithContext(ctx, http.MethodDelete, c.repoAPIPath(repoName, fmt.Sprintf("/hooks/%d", hook.ID)), nil)
		if err != nil {
			return fmt.Errorf("gitengine: build webhook delete request: %w", err)
		}
		delReq.Header.Set("Authorization", "token "+c.token)
		delResp, err := c.httpClient.Do(delReq)
		if err != nil {
			return fmt.Errorf("gitengine: delete duplicate webhook for %q: %w", repoName, err)
		}
		delResp.Body.Close()
		if delResp.StatusCode != http.StatusNoContent && delResp.StatusCode != http.StatusOK && delResp.StatusCode != http.StatusNotFound {
			return fmt.Errorf("gitengine: delete duplicate webhook for %q: unexpected status %d", repoName, delResp.StatusCode)
		}
	}
	method := http.MethodPost
	if hookID != 0 {
		// Migrate existing hooks to the current internal receiver URL and
		// refresh their event list instead of creating a duplicate hook.
		method = http.MethodPatch
		endpoint = c.repoAPIPath(repoName, fmt.Sprintf("/hooks/%d", hookID))
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("gitengine: build webhook request: %w", err)
	}
	req.Header.Set("Authorization", "token "+c.token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("gitengine: register webhook for %q: %w", repoName, err)
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusCreated, http.StatusOK, http.StatusNoContent, http.StatusConflict, http.StatusUnprocessableEntity:
		return nil
	default:
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("gitengine: register webhook for %q: unexpected status %d: %s", repoName, resp.StatusCode, strings.TrimSpace(string(respBody)))
	}
}

// CreateBranch creates branchName from sourceBranch in the given repository.
// Returns ErrSourceBranchNotFound if the source branch does not exist (404).
// Returns ErrBranchExists if the branch already exists (409 or 422).
func (c *Client) CreateBranch(ctx context.Context, repoName, branchName, sourceBranch string) error {
	type createBranchRequest struct {
		NewBranchName string `json:"new_branch_name"`
		OldBranchName string `json:"old_branch_name"`
	}

	payload := createBranchRequest{
		NewBranchName: branchName,
		OldBranchName: sourceBranch,
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("gitengine: marshal create-branch request: %w", err)
	}

	url := c.repoAPIPath(repoName, "/branches")
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("gitengine: build create-branch request: %w", err)
	}
	req.Header.Set("Authorization", "token "+c.token)
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("gitengine: create branch %q in %q: %w", branchName, repoName, err)
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusCreated:
		return nil
	case http.StatusNotFound: // 404 - source branch does not exist
		return fmt.Errorf("gitengine: create branch %q: source branch %q not found: %w",
			branchName, sourceBranch, ErrSourceBranchNotFound)
	case http.StatusConflict, http.StatusUnprocessableEntity: // 409 / 422 - branch already exists
		return fmt.Errorf("gitengine: create branch %q in %q: %w", branchName, repoName, ErrBranchExists)
	default:
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("gitengine: create branch %q in %q: unexpected status %d: %s",
			branchName, repoName, resp.StatusCode, strings.TrimSpace(string(respBody)))
	}
}

// PullRequestResult is the subset of a Gitea pull request returned after create.
type PullRequestResult struct {
	Number  int    `json:"number"`
	Title   string `json:"title"`
	State   string `json:"state"`
	HTMLURL string `json:"html_url"`
}

// CreatePullRequest opens a pull request in Gitea and returns its number.
func (c *Client) CreatePullRequest(ctx context.Context, repoName, title, head, base, description string) (PullRequestResult, error) {
	var result PullRequestResult
	payload := map[string]interface{}{
		"title": title,
		"head":  head,
		"base":  base,
		"body":  description,
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return result, fmt.Errorf("gitengine: marshal pull request: %w", err)
	}
	url := c.repoAPIPath(repoName, "/pulls")
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return result, fmt.Errorf("gitengine: build pull request: %w", err)
	}
	req.Header.Set("Authorization", "token "+c.token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return result, fmt.Errorf("gitengine: create pull request in %q: %w", repoName, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return result, fmt.Errorf("gitengine: create pull request in %q: unexpected status %d: %s",
			repoName, resp.StatusCode, strings.TrimSpace(string(respBody)))
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return result, fmt.Errorf("gitengine: decode pull request: %w", err)
	}
	return result, nil
}

// MergePullRequest merges an open pull request in Gitea.
func (c *Client) MergePullRequest(ctx context.Context, repoName string, number int) error {
	url := c.repoAPIPath(repoName, fmt.Sprintf("/pulls/%d/merge", number))
	body, _ := json.Marshal(map[string]string{"Do": "merge", "MergeTitleField": ""})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("gitengine: build merge request: %w", err)
	}
	req.Header.Set("Authorization", "token "+c.token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("gitengine: merge pull request #%d in %q: %w", number, repoName, err)
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK, http.StatusCreated, http.StatusNoContent:
		return nil
	default:
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("gitengine: merge pull request #%d in %q: unexpected status %d: %s",
			number, repoName, resp.StatusCode, strings.TrimSpace(string(respBody)))
	}
}

// GetRepositoryBranch returns a branch's latest commit SHA from Gitea.
func (c *Client) GetRepositoryBranch(ctx context.Context, repoName, branchName string) (string, error) {
	url := c.repoAPIPath(repoName, "/branches/"+escapeContentPath(branchName))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", fmt.Errorf("gitengine: build branch lookup: %w", err)
	}
	req.Header.Set("Authorization", "token "+c.token)
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("gitengine: lookup branch %q in %q: %w", branchName, repoName, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return "", fmt.Errorf("gitengine: lookup branch %q in %q: status %d: %s",
			branchName, repoName, resp.StatusCode, strings.TrimSpace(string(respBody)))
	}
	var payload struct {
		Commit struct {
			ID string `json:"id"`
		} `json:"commit"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return "", fmt.Errorf("gitengine: decode branch: %w", err)
	}
	return payload.Commit.ID, nil
}

// RepositoryContentEntry describes one directory entry returned by Gitea's
// contents API. SPM renders this in its own repository browser; users never
// need to open the Gitea UI.
type RepositoryContentEntry struct {
	Type string `json:"type"`
	Name string `json:"name"`
	Path string `json:"path"`
	SHA  string `json:"sha"`
	Size int64  `json:"size"`
}

// RepositoryFile is a text-safe representation of a repository file.
type RepositoryFile struct {
	Type      string `json:"type"`
	Name      string `json:"name"`
	Path      string `json:"path"`
	SHA       string `json:"sha"`
	Size      int64  `json:"size"`
	Content   string `json:"content"`
	Encoding  string `json:"encoding"`
	Binary    bool   `json:"binary"`
	Truncated bool   `json:"truncated"`
}

// RepositoryCommit is the commit summary shown in the SPM commit history.
type RepositoryCommit struct {
	SHA         string    `json:"sha"`
	Message     string    `json:"message"`
	AuthorName  string    `json:"author_name"`
	AuthorEmail string    `json:"author_email"`
	CommittedAt time.Time `json:"committed_at"`
}

// RepositoryBranch is a remote branch summary from Gitea.
type RepositoryBranch struct {
	Name          string    `json:"name"`
	CommitSHA     string    `json:"commit_sha"`
	CommitMessage string    `json:"commit_message"`
	Protected     bool      `json:"protected"`
	UpdatedAt     time.Time `json:"updated_at"`
}

// RepositoryTag is a provider tag summary stored in the inventory cache.
type RepositoryTag struct {
	Name        string    `json:"name"`
	CommitSHA   string    `json:"commit_sha"`
	Message     string    `json:"message"`
	TaggerName  string    `json:"tagger_name"`
	TaggerEmail string    `json:"tagger_email"`
	TaggedAt    time.Time `json:"tagged_at"`
}

// RepositoryInfo is the provider metadata refreshed by inventory sync. It is
// read-only: SPM never creates or renames repositories from this model.
type RepositoryInfo struct {
	ID            int64      `json:"id"`
	Name          string     `json:"name"`
	FullName      string     `json:"full_name"`
	HTMLURL       string     `json:"html_url"`
	CloneURL      string     `json:"clone_url"`
	SSHURL        string     `json:"ssh_url"`
	DefaultBranch string     `json:"default_branch"`
	Description   string     `json:"description"`
	Empty         bool       `json:"empty"`
	Archived      bool       `json:"archived"`
	Private       bool       `json:"private"`
	UpdatedAt     *time.Time `json:"updated_at"`
	CreatedAt     *time.Time `json:"created_at"`
}

// GetRepository reads one repository by name. A 404 is wrapped as
// ErrRepositoryNotFound so the syncer can classify deleted or renamed repos.
func (c *Client) GetRepository(ctx context.Context, repoName string) (RepositoryInfo, error) {
	var info RepositoryInfo
	status, _, err := c.fetchJSON(ctx, c.repoAPIPath(repoName, ""), &info)
	if status == http.StatusNotFound {
		return info, fmt.Errorf("gitengine: repository %q not found: %w", repoName, ErrRepositoryNotFound)
	}
	if err != nil {
		return info, err
	}
	return info, nil
}

// GetRepositoryByID resolves a repository by its stable provider ID. The
// syncer uses it to detect a rename after the linked name starts returning 404.
func (c *Client) GetRepositoryByID(ctx context.Context, repoID int64) (RepositoryInfo, error) {
	var info RepositoryInfo
	if repoID <= 0 {
		return info, fmt.Errorf("gitengine: invalid repository id %d", repoID)
	}
	endpoint := fmt.Sprintf("%s/api/v1/repositories/%d", c.baseURL, repoID)
	status, _, err := c.fetchJSON(ctx, endpoint, &info)
	if status == http.StatusNotFound {
		return info, fmt.Errorf("gitengine: repository id %d not found: %w", repoID, ErrRepositoryNotFound)
	}
	if err != nil {
		return info, err
	}
	return info, nil
}

// PullRequestFile is one changed file in a pull request review.
type PullRequestFile struct {
	Filename  string `json:"filename"`
	Status    string `json:"status"`
	Additions int    `json:"additions"`
	Deletions int    `json:"deletions"`
	Changes   int    `json:"changes"`
	Patch     string `json:"patch"`
}

func (c *Client) repoAPIPath(repoName string, suffix string) string {
	return fmt.Sprintf("%s/api/v1/repos/%s/%s%s", c.baseURL, c.org, url.PathEscape(repoName), suffix)
}

func (c *Client) getJSON(ctx context.Context, endpoint string, out interface{}) error {
	_, _, err := c.fetchJSON(ctx, endpoint, out)
	return err
}

// fetchJSON returns the HTTP status and headers alongside the decoded body so
// inventory sync can distinguish provider 404s and read pagination headers.
func (c *Client) fetchJSON(ctx context.Context, endpoint string, out interface{}) (int, http.Header, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return 0, nil, fmt.Errorf("gitengine: build request: %w", err)
	}
	req.Header.Set("Authorization", "token "+c.token)
	req.Header.Set("Accept", "application/json")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("gitengine: request failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return resp.StatusCode, resp.Header, fmt.Errorf("gitengine: Gitea rejected GITEA_API_TOKEN (status %d); re-run start-stack.ps1 to provision a valid service token", resp.StatusCode)
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return resp.StatusCode, resp.Header, fmt.Errorf("gitengine: unexpected status %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return resp.StatusCode, resp.Header, fmt.Errorf("gitengine: decode response: %w", err)
	}
	return resp.StatusCode, resp.Header, nil
}

// pageHasMore uses the provider total when Gitea returns X-Total-Count and
// otherwise treats a full page as evidence that another page may exist.
func pageHasMore(headers http.Header, page, limit, count int) bool {
	if raw := strings.TrimSpace(headers.Get("X-Total-Count")); raw != "" {
		if total, err := strconv.ParseInt(raw, 10, 64); err == nil && total >= 0 {
			return int64(page*limit) < total
		}
	}
	return limit > 0 && count >= limit
}

func escapeContentPath(value string) string {
	value = strings.Trim(value, "/")
	if value == "" {
		return ""
	}
	parts := strings.Split(value, "/")
	for i := range parts {
		parts[i] = url.PathEscape(parts[i])
	}
	return strings.Join(parts, "/")
}

// ListRepositoryContents lists a directory at the given ref. The returned
// entries are sorted directories-first for a stable browser experience.
func (c *Client) ListRepositoryContents(ctx context.Context, repoName, ref, dirPath string) ([]RepositoryContentEntry, error) {
	suffix := "/contents"
	if escaped := escapeContentPath(dirPath); escaped != "" {
		suffix += "/" + escaped
	}
	if ref != "" {
		suffix += "?ref=" + url.QueryEscape(ref)
	}
	var entries []RepositoryContentEntry
	if err := c.getJSON(ctx, c.repoAPIPath(repoName, suffix), &entries); err != nil {
		return nil, err
	}
	sortRepositoryEntries(entries)
	return entries, nil
}

// GetRepositoryFile reads one file from Gitea and decodes its contents. Binary
// files are returned without content so the browser can render a safe notice.
func (c *Client) GetRepositoryFile(ctx context.Context, repoName, ref, filePath string) (RepositoryFile, error) {
	var file RepositoryFile
	suffix := "/contents/" + escapeContentPath(filePath)
	if ref != "" {
		suffix += "?ref=" + url.QueryEscape(ref)
	}
	if err := c.getJSON(ctx, c.repoAPIPath(repoName, suffix), &file); err != nil {
		return file, err
	}
	if file.Encoding == "base64" && file.Content != "" {
		raw, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(file.Content, "\n", ""))
		if err != nil {
			return file, fmt.Errorf("gitengine: decode file %q: %w", filePath, err)
		}
		if len(raw) > 512*1024 {
			raw = raw[:512*1024]
			file.Truncated = true
		}
		if bytes.IndexByte(raw, 0) >= 0 || !utf8.Valid(raw) {
			file.Binary = true
			file.Content = ""
		} else {
			file.Content = string(raw)
		}
	}
	return file, nil
}

// ListRepositoryCommits returns one page of commits for a ref and whether the
// provider reports more pages.
func (c *Client) ListRepositoryCommitsPage(ctx context.Context, repoName, ref string, page, limit int) ([]RepositoryCommit, bool, error) {
	if page < 1 {
		page = 1
	}
	if limit < 1 || limit > 100 {
		limit = 30
	}
	suffix := fmt.Sprintf("/commits?page=%d&limit=%d&stat=false", page, limit)
	if ref != "" {
		suffix += "&sha=" + url.QueryEscape(ref)
	}
	var payload []struct {
		SHA    string `json:"sha"`
		Commit struct {
			Message string `json:"message"`
			Author  struct {
				Name  string    `json:"name"`
				Email string    `json:"email"`
				Date  time.Time `json:"date"`
			} `json:"author"`
		} `json:"commit"`
	}
	_, headers, err := c.fetchJSON(ctx, c.repoAPIPath(repoName, suffix), &payload)
	if err != nil {
		return nil, false, err
	}
	commits := make([]RepositoryCommit, 0, len(payload))
	for _, entry := range payload {
		commits = append(commits, RepositoryCommit{
			SHA: entry.SHA, Message: entry.Commit.Message,
			AuthorName: entry.Commit.Author.Name, AuthorEmail: entry.Commit.Author.Email,
			CommittedAt: entry.Commit.Author.Date,
		})
	}
	return commits, pageHasMore(headers, page, limit, len(commits)), nil
}

// ListRepositoryCommits returns the newest commits for a ref. Callers that
// expose history use ListRepositoryCommitsPage so the UI can paginate.
func (c *Client) ListRepositoryCommits(ctx context.Context, repoName, ref string, page, limit int) ([]RepositoryCommit, error) {
	commits, _, err := c.ListRepositoryCommitsPage(ctx, repoName, ref, page, limit)
	return commits, err
}

// ListRepositoryBranchesPage returns one page of remote branches. Gitea's
// branch endpoint is paginated so large repositories never produce unbounded
// responses.
func (c *Client) ListRepositoryBranchesPage(ctx context.Context, repoName string, page, limit int) ([]RepositoryBranch, bool, error) {
	if page < 1 {
		page = 1
	}
	if limit < 1 || limit > 100 {
		limit = 50
	}
	suffix := fmt.Sprintf("/branches?page=%d&limit=%d", page, limit)
	var payload []struct {
		Name      string `json:"name"`
		Protected bool   `json:"protected"`
		Commit    struct {
			ID        string    `json:"id"`
			Message   string    `json:"message"`
			Timestamp time.Time `json:"timestamp"`
		} `json:"commit"`
	}
	_, headers, err := c.fetchJSON(ctx, c.repoAPIPath(repoName, suffix), &payload)
	if err != nil {
		return nil, false, err
	}
	branches := make([]RepositoryBranch, 0, len(payload))
	for _, entry := range payload {
		branches = append(branches, RepositoryBranch{
			Name: entry.Name, CommitSHA: entry.Commit.ID, CommitMessage: entry.Commit.Message,
			Protected: entry.Protected, UpdatedAt: entry.Commit.Timestamp,
		})
	}
	return branches, pageHasMore(headers, page, limit, len(branches)), nil
}

// ListRepositoryBranches returns the first page of remote branches.
func (c *Client) ListRepositoryBranches(ctx context.Context, repoName string) ([]RepositoryBranch, error) {
	branches, _, err := c.ListRepositoryBranchesPage(ctx, repoName, 1, 100)
	return branches, err
}

// ListRepositoryTagsPage returns one page of tags with their target commit and
// annotation metadata.
func (c *Client) ListRepositoryTagsPage(ctx context.Context, repoName string, page, limit int) ([]RepositoryTag, bool, error) {
	if page < 1 {
		page = 1
	}
	if limit < 1 || limit > 100 {
		limit = 50
	}
	suffix := fmt.Sprintf("/tags?page=%d&limit=%d", page, limit)
	var payload []struct {
		Name    string `json:"name"`
		Message string `json:"message"`
		Tagger  *struct {
			Name  string    `json:"name"`
			Email string    `json:"email"`
			Date  time.Time `json:"date"`
		} `json:"tagger"`
		Commit struct {
			SHA     string `json:"sha"`
			Message string `json:"message"`
			Author  struct {
				Name  string    `json:"name"`
				Email string    `json:"email"`
				Date  time.Time `json:"date"`
			} `json:"author"`
		} `json:"commit"`
	}
	_, headers, err := c.fetchJSON(ctx, c.repoAPIPath(repoName, suffix), &payload)
	if err != nil {
		return nil, false, err
	}
	tags := make([]RepositoryTag, 0, len(payload))
	for _, entry := range payload {
		tag := RepositoryTag{
			Name: entry.Name, CommitSHA: entry.Commit.SHA,
			Message: entry.Message, TaggerName: entry.Commit.Author.Name,
			TaggerEmail: entry.Commit.Author.Email, TaggedAt: entry.Commit.Author.Date,
		}
		if entry.Tagger != nil {
			if entry.Tagger.Name != "" {
				tag.TaggerName = entry.Tagger.Name
			}
			if entry.Tagger.Email != "" {
				tag.TaggerEmail = entry.Tagger.Email
			}
			if !entry.Tagger.Date.IsZero() {
				tag.TaggedAt = entry.Tagger.Date
			}
		}
		if tag.Message == "" {
			tag.Message = entry.Commit.Message
		}
		tags = append(tags, tag)
	}
	return tags, pageHasMore(headers, page, limit, len(tags)), nil
}

// GetPullRequestFiles returns changed files and patches for an internal review.
func (c *Client) GetPullRequestFiles(ctx context.Context, repoName string, number int) ([]PullRequestFile, error) {
	var files []PullRequestFile
	if err := c.getJSON(ctx, c.repoAPIPath(repoName, fmt.Sprintf("/pulls/%d/files", number)), &files); err != nil {
		return nil, err
	}
	return files, nil
}

// WorkflowRun is a Gitea Actions run. It is the authoritative source for CI
// status; SPM never lets a user type a build result.
type WorkflowRun struct {
	ID           int64      `json:"id"`
	RunNumber    int        `json:"run_number"`
	Name         string     `json:"name"`
	DisplayTitle string     `json:"display_title"`
	Status       string     `json:"status"`
	Conclusion   string     `json:"conclusion"`
	HeadSHA      string     `json:"head_sha"`
	HeadBranch   string     `json:"head_branch"`
	Event        string     `json:"event"`
	URL          string     `json:"url"`
	StartedAt    *time.Time `json:"run_started_at"`
	CompletedAt  *time.Time `json:"completed_at"`
	UpdatedAt    time.Time  `json:"updated_at"`
	CreatedAt    time.Time  `json:"created_at"`
}

// ListWorkflowRuns reads the Gitea Actions task API (Gitea 1.24+). The
// returned runs are newest-first and are reconciled into SPM builds. Gitea
// exposes workflow runs through /actions/tasks; richer evidence (attempt,
// jobs, steps) requires the 1.25+ run detail and jobs routes.
func (c *Client) ListWorkflowRuns(ctx context.Context, repoName string, limit int) ([]WorkflowRun, error) {
	if limit < 1 || limit > 100 {
		limit = 50
	}
	var payload struct {
		WorkflowRuns []WorkflowRun `json:"workflow_runs"`
	}
	endpoint := c.repoAPIPath(repoName, fmt.Sprintf("/actions/tasks?page=1&limit=%d", limit))
	if err := c.getJSON(ctx, endpoint, &payload); err != nil {
		return nil, err
	}
	runs := payload.WorkflowRuns
	for i := 1; i < len(runs); i++ {
		for j := i; j > 0; j-- {
			left, right := runs[j-1], runs[j]
			if workflowRunTime(left).After(workflowRunTime(right)) || workflowRunTime(left).Equal(workflowRunTime(right)) {
				break
			}
			runs[j-1], runs[j] = runs[j], runs[j-1]
		}
	}
	return runs, nil
}

func workflowRunTime(run WorkflowRun) time.Time {
	if run.StartedAt != nil && !run.StartedAt.IsZero() {
		return *run.StartedAt
	}
	if run.CompletedAt != nil && !run.CompletedAt.IsZero() {
		return *run.CompletedAt
	}
	if !run.UpdatedAt.IsZero() {
		return run.UpdatedAt
	}
	return run.CreatedAt
}

// WorkflowRunDetail is the authoritative run record used for attempt, PR and
// trigger traceability. The Gitea Actions API exposes it separately from the
// task list so SPM never invents attempt or pull-request data.
type WorkflowRunDetail struct {
	ID           int64      `json:"id"`
	RunNumber    int        `json:"run_number"`
	RunAttempt   int        `json:"run_attempt"`
	Name         string     `json:"name"`
	DisplayTitle string     `json:"display_title"`
	Status       string     `json:"status"`
	Conclusion   string     `json:"conclusion"`
	HeadSHA      string     `json:"head_sha"`
	HeadBranch   string     `json:"head_branch"`
	Event        string     `json:"event"`
	HTMLURL      string     `json:"html_url"`
	URL          string     `json:"url"`
	Path         string     `json:"path"`
	StartedAt    *time.Time `json:"started_at"`
	CompletedAt  *time.Time `json:"completed_at"`
	CreatedAt    *time.Time `json:"created_at"`
	UpdatedAt    *time.Time `json:"updated_at"`
	TriggerActor struct {
		Login string `json:"login"`
	} `json:"trigger_actor"`
	PullRequests []struct {
		Number int64  `json:"number"`
		URL    string `json:"url"`
	} `json:"pull_requests"`
}

// WorkflowJob is one job in a workflow run. Gitea returns the ordered steps
// inline, so a single request covers job and step evidence.
type WorkflowJob struct {
	ID          int64          `json:"id"`
	RunID       int64          `json:"run_id"`
	RunAttempt  int            `json:"run_attempt"`
	Name        string         `json:"name"`
	Status      string         `json:"status"`
	Conclusion  string         `json:"conclusion"`
	RunnerName  string         `json:"runner_name"`
	HeadSHA     string         `json:"head_sha"`
	HeadBranch  string         `json:"head_branch"`
	HTMLURL     string         `json:"html_url"`
	URL         string         `json:"url"`
	StartedAt   *time.Time     `json:"started_at"`
	CompletedAt *time.Time     `json:"completed_at"`
	CreatedAt   *time.Time     `json:"created_at"`
	Steps       []WorkflowStep `json:"steps"`
}

// WorkflowStep is one step of a workflow job.
type WorkflowStep struct {
	Number      int        `json:"number"`
	Name        string     `json:"name"`
	Status      string     `json:"status"`
	Conclusion  string     `json:"conclusion"`
	StartedAt   *time.Time `json:"started_at"`
	CompletedAt *time.Time `json:"completed_at"`
}

// WorkflowArtifact is one artifact uploaded by a workflow run.
type WorkflowArtifact struct {
	ID                 int64      `json:"id"`
	Name               string     `json:"name"`
	SizeInBytes        int64      `json:"size_in_bytes"`
	ArchiveDownloadURL string     `json:"archive_download_url"`
	Expired            bool       `json:"expired"`
	ExpiresAt          *time.Time `json:"expires_at"`
	CreatedAt          *time.Time `json:"created_at"`
	UpdatedAt          *time.Time `json:"updated_at"`
}

// GetWorkflowRun reads one run's attempt, trigger and pull-request links. A 404
// means the provider build predates the richer Actions API; callers keep the
// task-list evidence instead of failing the whole reconciliation.
func (c *Client) GetWorkflowRun(ctx context.Context, repoName string, runID int64) (WorkflowRunDetail, error) {
	var run WorkflowRunDetail
	if runID <= 0 {
		return run, fmt.Errorf("gitengine: invalid workflow run id %d", runID)
	}
	err := c.getJSON(ctx, c.repoAPIPath(repoName, fmt.Sprintf("/actions/runs/%d", runID)), &run)
	return run, err
}

// ListWorkflowJobs reads jobs and their inline steps for one run.
func (c *Client) ListWorkflowJobs(ctx context.Context, repoName string, runID int64) ([]WorkflowJob, error) {
	if runID <= 0 {
		return nil, fmt.Errorf("gitengine: invalid workflow run id %d", runID)
	}
	var payload struct {
		Jobs  []WorkflowJob `json:"jobs"`
		Total int64         `json:"total_count"`
	}
	if err := c.getJSON(ctx, c.repoAPIPath(repoName, fmt.Sprintf("/actions/runs/%d/jobs?limit=100", runID)), &payload); err != nil {
		return nil, err
	}
	return payload.Jobs, nil
}

// ListWorkflowArtifacts reads uploaded artifacts for one run.
func (c *Client) ListWorkflowArtifacts(ctx context.Context, repoName string, runID int64) ([]WorkflowArtifact, error) {
	if runID <= 0 {
		return nil, fmt.Errorf("gitengine: invalid workflow run id %d", runID)
	}
	var payload struct {
		Artifacts []WorkflowArtifact `json:"artifacts"`
		Total     int64              `json:"total_count"`
	}
	if err := c.getJSON(ctx, c.repoAPIPath(repoName, fmt.Sprintf("/actions/runs/%d/artifacts", runID)), &payload); err != nil {
		return nil, err
	}
	return payload.Artifacts, nil
}

func sortRepositoryEntries(entries []RepositoryContentEntry) {
	for i := 1; i < len(entries); i++ {
		for j := i; j > 0; j-- {
			left, right := entries[j-1], entries[j]
			if (left.Type == "dir" && right.Type != "dir") ||
				(left.Type == right.Type && strings.ToLower(left.Name) <= strings.ToLower(right.Name)) {
				break
			}
			entries[j-1], entries[j] = entries[j], entries[j-1]
		}
	}
}
