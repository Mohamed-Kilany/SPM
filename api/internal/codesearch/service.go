package codesearch

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"spm-platform/api/internal/gitengine"
	"spm-platform/api/internal/metrics"
)

// Service owns the local code search index lifecycle and queries.
type Service struct {
	db       *pgxpool.Pool
	git      GitProvider
	interval time.Duration
}

// New constructs a code search service. A nil git provider disables indexing
// and background refresh while search over existing indexes keeps working.
func New(db *pgxpool.Pool, git GitProvider) *Service {
	return &Service{db: db, git: git, interval: indexIntervalFromEnv()}
}

// SetInterval overrides the background refresh interval within safe bounds.
func (s *Service) SetInterval(interval time.Duration) {
	if s == nil {
		return
	}
	if interval < minIndexInterval {
		interval = minIndexInterval
	}
	if interval > maxIndexInterval {
		interval = maxIndexInterval
	}
	s.interval = interval
}

func indexIntervalFromEnv() time.Duration {
	raw := strings.TrimSpace(os.Getenv("SPM_CODE_SEARCH_INDEX_SECONDS"))
	if raw == "" {
		return defaultIndexInterval
	}
	seconds, err := strconv.Atoi(raw)
	if err != nil {
		return defaultIndexInterval
	}
	interval := time.Duration(seconds) * time.Second
	if interval < minIndexInterval || interval > maxIndexInterval {
		return defaultIndexInterval
	}
	return interval
}

// Start runs an initial scheduled pass and then repeats on the configured
// interval until the context is cancelled.
func (s *Service) Start(ctx context.Context) {
	if s == nil || s.db == nil || s.git == nil {
		return
	}
	go func() {
		s.RunAll(ctx)
		interval := s.interval
		if interval <= 0 {
			interval = defaultIndexInterval
		}
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				s.RunAll(ctx)
			}
		}
	}()
}

// RunAll refreshes the default branch index for a bounded batch of Gitea
// repositories. Individual failures are persisted on the index row and never
// stop the remaining repositories.
func (s *Service) RunAll(ctx context.Context) {
	if s == nil || s.db == nil || s.git == nil {
		return
	}
	rows, err := s.db.Query(ctx, `
		SELECT project_id, id FROM git_repositories
		WHERE provider = 'gitea'
		ORDER BY created_at, id LIMIT $1`, reposPerPass)
	if err != nil {
		return
	}
	type repoRef struct {
		projectID uuid.UUID
		repoID    uuid.UUID
	}
	refs := make([]repoRef, 0)
	for rows.Next() {
		var ref repoRef
		if err := rows.Scan(&ref.projectID, &ref.repoID); err != nil {
			rows.Close()
			return
		}
		refs = append(refs, ref)
	}
	rows.Close()

	for _, ref := range refs {
		if ctx.Err() != nil {
			return
		}
		status, err := s.IndexRepository(ctx, ref.projectID, ref.repoID, "", "scheduled", false)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			log.Printf("codesearch: repository %s branch %s index failed: %v", ref.repoID, status.Branch, err)
		}
	}
}

type repositoryRecord struct {
	ID            uuid.UUID
	ProjectID     uuid.UUID
	Name          string
	Provider      string
	DefaultBranch string
}

func (s *Service) loadRepository(ctx context.Context, projectID, repoID uuid.UUID) (repositoryRecord, error) {
	var repo repositoryRecord
	err := s.db.QueryRow(ctx, `
		SELECT id, project_id, name, provider, COALESCE(default_branch, '')
		FROM git_repositories
		WHERE id = $1 AND project_id = $2`, repoID, projectID).
		Scan(&repo.ID, &repo.ProjectID, &repo.Name, &repo.Provider, &repo.DefaultBranch)
	if errors.Is(err, pgx.ErrNoRows) {
		return repositoryRecord{}, ErrNotFound
	}
	if err != nil {
		return repositoryRecord{}, err
	}
	return repo, nil
}

type document struct {
	Path      string
	Language  string
	SizeBytes int
	LineCount int
	Content   string
}

type crawlResult struct {
	docs      []document
	skipped   int
	truncated bool
	bytes     int64
	lines     int
}

type treeBlob struct {
	Path string
	SHA  string
	Size int64
}

// IndexRepository resolves one branch to a commit SHA, crawls a bounded text
// snapshot and atomically swaps it into the local index. A failed crawl or
// transaction preserves the previous successful documents and records the
// failure reason on the index row.
func (s *Service) IndexRepository(ctx context.Context, projectID, repoID uuid.UUID, branch, trigger string, force bool) (IndexStatus, error) {
	started := time.Now()
	metricTrigger := "manual"
	if trigger == "scheduled" {
		metricTrigger = "scheduled"
	}
	metricResult := "error"
	defer func() {
		metrics.Default().ObserveCodeSearchIndex(metricTrigger, metricResult, time.Since(started))
	}()

	if s == nil || s.db == nil {
		return IndexStatus{}, ErrGitUnavailable
	}
	repo, err := s.loadRepository(ctx, projectID, repoID)
	if err != nil {
		return IndexStatus{}, err
	}
	if repo.Provider != "gitea" {
		return IndexStatus{}, ErrUnsupportedProvider
	}
	branch = strings.TrimSpace(branch)
	if branch == "" {
		branch = strings.TrimSpace(repo.DefaultBranch)
	}
	if branch == "" {
		branch = "main"
	}
	if len(branch) > 255 || hasUnsafeControl(branch) {
		return IndexStatus{}, validationf("Branch is not valid")
	}
	if s.git == nil {
		return IndexStatus{}, ErrGitUnavailable
	}

	commitSHA, err := s.git.GetRepositoryBranch(ctx, repo.Name, branch)
	commitSHA = strings.TrimSpace(commitSHA)
	if err == nil && commitSHA == "" {
		err = fmt.Errorf("gitengine: branch %q resolved to an empty commit SHA", branch)
	}
	if err != nil {
		status := s.recordIndexFailure(projectID, repoID, branch, "", err)
		if status.RepositoryID == uuid.Nil {
			status = IndexStatus{
				RepositoryID: repoID, Branch: branch, Status: "error",
				LastError: truncateErrorText(err),
			}
		}
		return status, err
	}

	var existingSHA, existingStatus string
	existingErr := s.db.QueryRow(ctx, `
		SELECT commit_sha, status FROM code_search_indexes
		WHERE project_id = $1 AND repository_id = $2 AND branch = $3`,
		projectID, repoID, branch).Scan(&existingSHA, &existingStatus)
	if existingErr != nil && !errors.Is(existingErr, pgx.ErrNoRows) {
		return IndexStatus{}, existingErr
	}
	if existingErr == nil && !force && existingSHA == commitSHA &&
		(existingStatus == "ready" || existingStatus == "empty") {
		if _, err := s.db.Exec(ctx, `
			UPDATE code_search_indexes
			SET last_attempt_at = NOW(), last_error = '', updated_at = NOW()
			WHERE project_id = $1 AND repository_id = $2 AND branch = $3`,
			projectID, repoID, branch); err != nil {
			return IndexStatus{}, err
		}
		status, statusErr := s.Status(ctx, projectID, repoID, branch)
		if statusErr != nil {
			return IndexStatus{}, statusErr
		}
		metricResult = "skipped"
		return status, nil
	}

	crawlCtx, cancel := context.WithTimeout(ctx, MaxIndexDuration)
	defer cancel()
	crawl, err := s.crawl(crawlCtx, repo.Name, commitSHA)
	if err != nil {
		if crawlCtx.Err() != nil {
			err = fmt.Errorf("index timed out after %s: %w", MaxIndexDuration, err)
		}
		status := s.recordIndexFailure(projectID, repoID, branch, commitSHA, err)
		if status.RepositoryID == uuid.Nil {
			status = IndexStatus{
				RepositoryID: repoID, Branch: branch, CommitSHA: commitSHA,
				Status: "error", LastError: truncateErrorText(err),
			}
		}
		return status, err
	}

	status, err := s.swapDocuments(crawlCtx, projectID, repoID, branch, commitSHA, crawl)
	if err != nil {
		failure := err
		if crawlCtx.Err() != nil {
			failure = fmt.Errorf("index commit timed out after %s: %w", MaxIndexDuration, err)
		}
		recorded := s.recordIndexFailure(projectID, repoID, branch, commitSHA, failure)
		if recorded.RepositoryID == uuid.Nil {
			recorded = IndexStatus{
				RepositoryID: repoID, Branch: branch, CommitSHA: commitSHA,
				Status: "error", LastError: truncateErrorText(failure),
			}
		}
		return recorded, failure
	}
	metricResult = "success"
	return status, nil
}

func (s *Service) crawl(ctx context.Context, repoName, commitSHA string) (crawlResult, error) {
	result := crawlResult{docs: make([]document, 0)}
	blobs := make([]treeBlob, 0, 128)
	perPage := MaxIndexTreePerPage
	treeDone := false
	stoppedAtLimit := false

	for page := 1; page <= MaxIndexTreePages && !treeDone && !stoppedAtLimit; page++ {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		tree, err := s.git.ListRepositoryTreePage(ctx, repoName, commitSHA, page, perPage, true)
		if err != nil {
			return result, err
		}
		if strings.TrimSpace(tree.TruncatedNotice) != "" {
			result.truncated = true
		}
		for _, entry := range tree.Entries {
			if entry.Type != "blob" {
				continue
			}
			if entry.Mode == "120000" || entry.Mode == "160000" {
				result.skipped++
				continue
			}
			cleanPath := strings.TrimSpace(entry.Path)
			if cleanPath == "" || strings.HasPrefix(cleanPath, "/") || len(cleanPath) > 1024 ||
				strings.Contains(cleanPath, "\x00") || strings.Contains(cleanPath, "..") {
				result.skipped++
				continue
			}
			if entry.Size > MaxIndexFileBytes {
				result.skipped++
				continue
			}
			if len(blobs) >= MaxIndexFiles {
				result.truncated = true
				stoppedAtLimit = true
				break
			}
			blobs = append(blobs, treeBlob{Path: cleanPath, SHA: entry.SHA, Size: entry.Size})
		}
		if stoppedAtLimit {
			break
		}
		if len(tree.Entries) == 0 {
			treeDone = true
			break
		}
		if len(tree.Entries) < perPage {
			treeDone = true
		}
		if tree.TotalCount > 0 && int64(page*perPage) >= tree.TotalCount {
			treeDone = true
		}
	}
	if !treeDone {
		result.truncated = true
	}

	for _, blob := range blobs {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		if blob.SHA == "" {
			result.skipped++
			continue
		}
		data, err := s.git.GetRepositoryBlob(ctx, repoName, blob.SHA)
		if err != nil {
			if errors.Is(err, gitengine.ErrRepositoryBlobTooLarge) {
				result.skipped++
				continue
			}
			if ctxErr := ctx.Err(); ctxErr != nil {
				return result, ctxErr
			}
			return result, fmt.Errorf("fetch blob %s: %w", blob.Path, err)
		}
		if isBinaryContent(data.Content) {
			result.skipped++
			continue
		}
		text := normalizeText(data.Content)
		if len(text) > MaxIndexFileBytes {
			result.skipped++
			continue
		}
		if result.bytes+int64(len(text)) > MaxIndexBytes {
			result.truncated = true
			break
		}
		lines := countTextLines(text)
		result.docs = append(result.docs, document{
			Path: blob.Path, Language: DetectLanguage(blob.Path),
			SizeBytes: len(text), LineCount: lines, Content: text,
		})
		result.bytes += int64(len(text))
		result.lines += lines
	}
	return result, nil
}

func (s *Service) swapDocuments(ctx context.Context, projectID, repoID uuid.UUID, branch, commitSHA string, crawl crawlResult) (IndexStatus, error) {
	tx, err := s.db.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return IndexStatus{}, err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()

	statusValue := "ready"
	if len(crawl.docs) == 0 {
		statusValue = "empty"
	}
	var indexID uuid.UUID
	err = tx.QueryRow(ctx, `
		INSERT INTO code_search_indexes (
			project_id, repository_id, branch, commit_sha, status,
			file_count, line_count, byte_count, skipped_count, truncated,
			indexed_at, last_attempt_at, last_error, updated_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,NOW(),NOW(),'',NOW())
		ON CONFLICT (repository_id, branch) DO UPDATE SET
			project_id = EXCLUDED.project_id,
			commit_sha = EXCLUDED.commit_sha,
			status = EXCLUDED.status,
			file_count = EXCLUDED.file_count,
			line_count = EXCLUDED.line_count,
			byte_count = EXCLUDED.byte_count,
			skipped_count = EXCLUDED.skipped_count,
			truncated = EXCLUDED.truncated,
			indexed_at = NOW(),
			last_attempt_at = NOW(),
			last_error = '',
			updated_at = NOW()
		RETURNING id`,
		projectID, repoID, branch, commitSHA, statusValue,
		len(crawl.docs), crawl.lines, crawl.bytes, crawl.skipped, crawl.truncated).Scan(&indexID)
	if err != nil {
		return IndexStatus{}, err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM code_search_documents WHERE index_id = $1`, indexID); err != nil {
		return IndexStatus{}, err
	}
	if len(crawl.docs) > 0 {
		rows := make([][]any, len(crawl.docs))
		for i, doc := range crawl.docs {
			rows[i] = []any{indexID, doc.Path, doc.Language, doc.SizeBytes, doc.LineCount, doc.Content}
		}
		if _, err := tx.CopyFrom(ctx,
			pgx.Identifier{"code_search_documents"},
			[]string{"index_id", "path", "language", "size_bytes", "line_count", "content"},
			pgx.CopyFromRows(rows)); err != nil {
			return IndexStatus{}, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return IndexStatus{}, err
	}
	status, statusErr := s.Status(ctx, projectID, repoID, branch)
	if statusErr != nil {
		return IndexStatus{
			RepositoryID: repoID, Branch: branch, CommitSHA: commitSHA,
			Status: statusValue, FileCount: len(crawl.docs), LineCount: crawl.lines,
			ByteCount: crawl.bytes, SkippedCount: crawl.skipped, Truncated: crawl.truncated,
		}, nil
	}
	return status, nil
}

func (s *Service) recordIndexFailure(projectID, repoID uuid.UUID, branch, commitSHA string, cause error) IndexStatus {
	if s == nil || s.db == nil {
		return IndexStatus{}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	message := truncateErrorText(cause)
	if _, err := s.db.Exec(ctx, `
		INSERT INTO code_search_indexes (
			project_id, repository_id, branch, commit_sha, status,
			last_attempt_at, last_error, updated_at)
		VALUES ($1,$2,$3,$4,'error',NOW(),$5,NOW())
		ON CONFLICT (repository_id, branch) DO UPDATE SET
			last_attempt_at = NOW(),
			last_error = EXCLUDED.last_error,
			updated_at = NOW()`,
		projectID, repoID, branch, commitSHA, message); err != nil {
		return IndexStatus{}
	}
	status, err := s.Status(ctx, projectID, repoID, branch)
	if err != nil {
		return IndexStatus{}
	}
	return status
}

// Status returns the index state for one repository branch. A repository
// without an index row for the branch returns status not_indexed.
func (s *Service) Status(ctx context.Context, projectID, repoID uuid.UUID, branch string) (IndexStatus, error) {
	if s == nil || s.db == nil {
		return IndexStatus{}, ErrGitUnavailable
	}
	var defaultBranch, defaultSHA string
	err := s.db.QueryRow(ctx, `
		SELECT COALESCE(default_branch, ''), COALESCE(default_branch_sha, '')
		FROM git_repositories
		WHERE id = $1 AND project_id = $2`, repoID, projectID).
		Scan(&defaultBranch, &defaultSHA)
	if errors.Is(err, pgx.ErrNoRows) {
		return IndexStatus{}, ErrNotFound
	}
	if err != nil {
		return IndexStatus{}, err
	}
	if defaultBranch == "" {
		defaultBranch = "main"
	}
	branch = strings.TrimSpace(branch)
	if branch == "" {
		branch = defaultBranch
	}
	if len(branch) > 255 || hasUnsafeControl(branch) {
		return IndexStatus{}, validationf("Branch is not valid")
	}
	var status IndexStatus
	err = s.db.QueryRow(ctx, `
		SELECT repository_id, branch, commit_sha, status, file_count, line_count,
		       byte_count, skipped_count, truncated, indexed_at, last_attempt_at, last_error
		FROM code_search_indexes
		WHERE project_id = $1 AND repository_id = $2 AND branch = $3`,
		projectID, repoID, branch).
		Scan(&status.RepositoryID, &status.Branch, &status.CommitSHA, &status.Status,
			&status.FileCount, &status.LineCount, &status.ByteCount, &status.SkippedCount,
			&status.Truncated, &status.IndexedAt, &status.LastAttempt, &status.LastError)
	if errors.Is(err, pgx.ErrNoRows) {
		return IndexStatus{
			RepositoryID: repoID, Branch: branch, Status: "not_indexed",
		}, nil
	}
	if err != nil {
		return IndexStatus{}, err
	}
	switch status.Status {
	case "error":
		status.Stale = true
	case "ready", "empty":
		status.Stale = status.LastError != "" ||
			(status.Branch == defaultBranch && defaultSHA != "" &&
				status.CommitSHA != "" && status.CommitSHA != defaultSHA)
	}
	return status, nil
}

// Search executes one bounded, permission-scoped code search within
// ProjectID. The SQL transaction sets statement_timeout and the service wraps
// the request in SearchTimeout; both return ErrTimeout when exceeded.
func (s *Service) Search(ctx context.Context, req SearchRequest) (SearchResponse, error) {
	if s == nil || s.db == nil {
		return SearchResponse{}, ErrGitUnavailable
	}
	normalized, err := NormalizeSearchRequest(req)
	if err != nil {
		return SearchResponse{}, err
	}
	req = normalized

	searchCtx, cancel := context.WithTimeout(ctx, SearchTimeout)
	defer cancel()
	tx, err := s.db.BeginTx(searchCtx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		if isSearchTimeout(searchCtx, err) {
			return SearchResponse{}, ErrTimeout
		}
		return SearchResponse{}, err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(searchCtx, "SET LOCAL statement_timeout = '1500ms'"); err != nil {
		if isSearchTimeout(searchCtx, err) {
			return SearchResponse{}, ErrTimeout
		}
		return SearchResponse{}, err
	}

	if req.RepositoryID != nil {
		var exists int
		err := tx.QueryRow(searchCtx, `
			SELECT 1 FROM git_repositories WHERE id = $1 AND project_id = $2`,
			*req.RepositoryID, req.ProjectID).Scan(&exists)
		if errors.Is(err, pgx.ErrNoRows) {
			return SearchResponse{}, ErrNotFound
		}
		if err != nil {
			if isSearchTimeout(searchCtx, err) {
				return SearchResponse{}, ErrTimeout
			}
			return SearchResponse{}, err
		}
	}

	args := make([]any, 0, 8)
	args = append(args, req.ProjectID)
	where := []string{"i.project_id = $1", "i.status = 'ready'"}
	addArg := func(value any) string {
		args = append(args, value)
		return fmt.Sprintf("$%d", len(args))
	}
	if req.RepositoryID != nil {
		where = append(where, "i.repository_id = "+addArg(*req.RepositoryID))
	}
	if req.Branch != "" {
		where = append(where, "i.branch = "+addArg(req.Branch))
	}
	if req.PathPrefix != "" {
		where = append(where, fmt.Sprintf("d.path ILIKE %s ESCAPE '\\'", addArg(escapeLike(req.PathPrefix)+"%")))
	}
	if req.Language != "" {
		where = append(where, "d.language = "+addArg(req.Language))
	}
	patternArg := addArg("%" + escapeLike(req.Query) + "%")
	where = append(where, fmt.Sprintf("(d.path ILIKE %s ESCAPE '\\' OR d.content ILIKE %s ESCAPE '\\')", patternArg, patternArg))
	limitArg := addArg(req.Limit + 1)
	offsetArg := addArg((req.Page - 1) * req.Limit)

	sql := fmt.Sprintf(`
		WITH matched AS (
			SELECT d.id, i.repository_id, i.branch, d.path, d.language, i.commit_sha,
			       r.name AS repository_name,
			       (d.path ILIKE %[1]s ESCAPE '\') AS path_match
			FROM code_search_documents d
			JOIN code_search_indexes i ON i.id = d.index_id
			JOIN git_repositories r ON r.id = i.repository_id
			WHERE %[2]s
			ORDER BY (d.path ILIKE %[1]s ESCAPE '\') DESC,
			         r.name ASC, d.path ASC, i.branch ASC, i.repository_id ASC
			LIMIT %[3]s OFFSET %[4]s
		)
		SELECT m.repository_id, m.repository_name, m.branch, m.path, m.language, m.commit_sha,
		       d.content, m.path_match,
		       (d.content ILIKE %[1]s ESCAPE '\') AS content_match
		FROM matched m
		JOIN code_search_documents d ON d.id = m.id
		ORDER BY m.path_match DESC, m.repository_name ASC, m.path ASC,
		         m.branch ASC, m.repository_id ASC`,
		patternArg, strings.Join(where, " AND "), limitArg, offsetArg)

	rows, err := tx.Query(searchCtx, sql, args...)
	if err != nil {
		if isSearchTimeout(searchCtx, err) {
			return SearchResponse{}, ErrTimeout
		}
		return SearchResponse{}, err
	}
	results := make([]SearchResult, 0, req.Limit+1)
	for rows.Next() {
		var (
			item                      SearchResult
			content                   string
			pathMatch, contentMatched bool
		)
		if err := rows.Scan(&item.RepositoryID, &item.RepositoryName, &item.Branch,
			&item.Path, &item.Language, &item.CommitSHA, &content, &pathMatch, &contentMatched); err != nil {
			rows.Close()
			if isSearchTimeout(searchCtx, err) {
				return SearchResponse{}, ErrTimeout
			}
			return SearchResponse{}, err
		}
		item.Line, item.Snippet = buildSnippet(content, req.Query, contentMatched)
		switch {
		case pathMatch && contentMatched:
			item.MatchKind = "both"
		case pathMatch:
			item.MatchKind = "path"
		default:
			item.MatchKind = "content"
		}
		results = append(results, item)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		if isSearchTimeout(searchCtx, err) {
			return SearchResponse{}, ErrTimeout
		}
		return SearchResponse{}, err
	}
	rows.Close()

	hasMore := len(results) > req.Limit
	if hasMore {
		results = results[:req.Limit]
	}
	if err := tx.Commit(searchCtx); err != nil {
		if isSearchTimeout(searchCtx, err) {
			return SearchResponse{}, ErrTimeout
		}
		return SearchResponse{}, err
	}
	return SearchResponse{
		Query: req.Query, Results: results, Page: req.Page, Limit: req.Limit, HasMore: hasMore,
	}, nil
}

func isSearchTimeout(ctx context.Context, err error) bool {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return true
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "57014" {
		return true
	}
	return false
}
