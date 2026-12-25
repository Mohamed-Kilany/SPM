// Package reposync keeps the SPM repository inventory synchronized with Gitea.
//
// Gitea remains the source of truth for repositories, branches, tags, commits,
// default branch and branch protection. SPM stores a bounded cache plus explicit
// last-sync state so a deleted or renamed provider repository is surfaced rather
// than silently going stale. The sync is read-only against the provider.
package reposync

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"spm-platform/api/internal/events"
	"spm-platform/api/internal/gitengine"
	"spm-platform/api/internal/metrics"
	"spm-platform/api/internal/models"
)

const (
	defaultSyncInterval = 5 * time.Minute
	minSyncInterval     = 30 * time.Second
	maxSyncInterval     = time.Hour

	syncPageSize   = 50
	maxBranchPages = 10
	maxTagPages    = 5
	maxCommitPages = 2

	syncErrorLimit = 1000
	reposPerPass   = 500

	// Synchronized commit cache retention. Newest commits from the default
	// branch are refreshed on each pass; older cached rows are pruned so the
	// table cannot grow without bound across long-lived repositories.
	maxCachedCommits = 500
)

// ErrUnsupportedProvider is returned for repositories whose inventory cannot be
// synchronized from the Gitea API.
var ErrUnsupportedProvider = errors.New("reposync: provider does not support repository synchronization")

// RepositoryState is the synchronized projection returned after one pass.
type RepositoryState struct {
	RepositoryID           uuid.UUID  `json:"repository_id"`
	ProjectID              uuid.UUID  `json:"project_id"`
	Name                   string     `json:"name"`
	Provider               string     `json:"provider"`
	ProviderRepoID         *int64     `json:"provider_repo_id"`
	ProviderFullName       string     `json:"provider_full_name"`
	DefaultBranch          string     `json:"default_branch"`
	DefaultBranchSHA       string     `json:"default_branch_sha"`
	DefaultBranchProtected bool       `json:"default_branch_protected"`
	SyncStatus             string     `json:"sync_status"`
	LastSyncAttemptAt      *time.Time `json:"last_sync_attempt_at"`
	LastSyncedAt           *time.Time `json:"last_synced_at"`
	LastSyncError          string     `json:"last_sync_error"`
	BranchCount            int        `json:"branch_count"`
	TagCount               int        `json:"tag_count"`
	CommitCount            int        `json:"commit_count"`
}

// Syncer reconciles repository inventory from Gitea into PostgreSQL.
type Syncer struct {
	db       *pgxpool.Pool
	events   *events.Client
	git      *gitengine.Client
	interval time.Duration
}

// New creates a repository syncer. A nil git client makes Start a no-op; manual
// sync callers receive ErrUnsupportedProvider.
func New(db *pgxpool.Pool, eventsClient *events.Client, git *gitengine.Client) *Syncer {
	return &Syncer{
		db: db, events: eventsClient, git: git,
		interval: repositorySyncInterval(),
	}
}

// SetInterval overrides the periodic interval for tests and operators.
func (s *Syncer) SetInterval(interval time.Duration) {
	if s == nil {
		return
	}
	if interval < minSyncInterval {
		interval = minSyncInterval
	}
	if interval > maxSyncInterval {
		interval = maxSyncInterval
	}
	s.interval = interval
}

func repositorySyncInterval() time.Duration {
	raw := strings.TrimSpace(os.Getenv("SPM_REPO_SYNC_SECONDS"))
	if raw == "" {
		return defaultSyncInterval
	}
	seconds, err := strconv.Atoi(raw)
	if err != nil {
		return defaultSyncInterval
	}
	interval := time.Duration(seconds) * time.Second
	if interval < minSyncInterval || interval > maxSyncInterval {
		return defaultSyncInterval
	}
	return interval
}

// Start runs an initial scheduled pass and then repeats on the configured
// interval until the context is cancelled.
func (s *Syncer) Start(ctx context.Context) {
	if s == nil || s.db == nil || s.git == nil {
		return
	}
	go func() {
		s.SyncAll(ctx)
		ticker := time.NewTicker(s.interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				s.SyncAll(ctx)
			}
		}
	}()
}

// SyncAll synchronizes a bounded batch of Gitea repositories. Individual
// failures are recorded on each repository row and summarized in the reconcile
// metrics; they never stop the remaining repositories.
func (s *Syncer) SyncAll(ctx context.Context) {
	if s == nil || s.db == nil || s.git == nil {
		return
	}
	started := time.Now()
	var firstErr error
	defer func() {
		metrics.Default().ObserveReconcile("gitea-repos", time.Since(started), firstErr)
	}()

	rows, err := s.db.Query(ctx, `
		SELECT project_id, id FROM git_repositories
		WHERE provider='gitea'
		ORDER BY created_at, id LIMIT $1`, reposPerPass)
	if err != nil {
		firstErr = err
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
			firstErr = err
			break
		}
		refs = append(refs, ref)
	}
	if err := rows.Err(); err != nil && firstErr == nil {
		firstErr = err
	}
	rows.Close()

	for _, ref := range refs {
		if ctx.Err() != nil {
			return
		}
		state, err := s.SyncRepository(ctx, ref.projectID, ref.repoID, "scheduled")
		if err != nil && firstErr == nil {
			firstErr = err
		}
		if state.RepositoryID != uuid.Nil && state.SyncStatus != "ok" {
			log.Printf("reposync: repository %s sync status %s: %s", state.Name, state.SyncStatus, state.LastSyncError)
		}
	}
}

type repositoryRow struct {
	ID                     uuid.UUID
	ProjectID              uuid.UUID
	Name                   string
	Provider               string
	ProviderRepoID         *int64
	ProviderFullName       string
	DefaultBranch          string
	DefaultBranchSHA       string
	DefaultBranchProtected bool
	SyncStatus             string
	LastSyncError          string
	URL                    string
}

func (s *Syncer) loadRepository(ctx context.Context, projectID, repoID uuid.UUID) (repositoryRow, error) {
	var row repositoryRow
	err := s.db.QueryRow(ctx, `
		SELECT id, project_id, name, provider, provider_repo_id, COALESCE(provider_full_name, ''),
		       default_branch, COALESCE(default_branch_sha, ''), default_branch_protected,
		       sync_status, COALESCE(last_sync_error, ''), COALESCE(url, '')
		FROM git_repositories
		WHERE id=$1 AND project_id=$2`, repoID, projectID).
		Scan(&row.ID, &row.ProjectID, &row.Name, &row.Provider, &row.ProviderRepoID,
			&row.ProviderFullName, &row.DefaultBranch, &row.DefaultBranchSHA,
			&row.DefaultBranchProtected, &row.SyncStatus, &row.LastSyncError, &row.URL)
	return row, err
}

// SyncRepository synchronizes one repository from Gitea. A provider 404 is
// classified as missing or renamed; other provider failures become the recorded
// error state while the cached branches, tags and commits remain untouched.
//
// The returned state is populated for provider outcomes even when the returned
// error is non-nil. A zero state with an error means SPM itself failed before
// observing the provider (for example an unknown repository UUID).
func (s *Syncer) SyncRepository(ctx context.Context, projectID, repoID uuid.UUID, trigger string) (RepositoryState, error) {
	if s == nil || s.db == nil || s.git == nil {
		return RepositoryState{}, ErrUnsupportedProvider
	}
	repo, err := s.loadRepository(ctx, projectID, repoID)
	if err != nil {
		return RepositoryState{}, err
	}
	if repo.Provider != "gitea" {
		return RepositoryState{}, fmt.Errorf("%w: %s", ErrUnsupportedProvider, repo.Provider)
	}
	attemptAt := time.Now().UTC()

	info, err := s.git.GetRepository(ctx, repo.Name)
	if errors.Is(err, gitengine.ErrRepositoryNotFound) {
		if repo.ProviderRepoID != nil && *repo.ProviderRepoID > 0 {
			resolved, lookupErr := s.git.GetRepositoryByID(ctx, *repo.ProviderRepoID)
			switch {
			case lookupErr == nil:
				if resolved.Name == repo.Name &&
					(repo.ProviderFullName == "" || resolved.FullName == "" || resolved.FullName == repo.ProviderFullName) {
					info = resolved
					err = nil
				} else {
					fullName := firstNonEmpty(resolved.FullName, resolved.Name)
					message := fmt.Sprintf("Repository was renamed in Gitea to %q; relink the repository with its new name to resume synchronization.", fullName)
					return s.recordUnavailable(ctx, repo, attemptAt, trigger, "renamed", message, fullName)
				}
			case errors.Is(lookupErr, gitengine.ErrRepositoryNotFound):
				message := fmt.Sprintf("Repository %q was not found in Gitea; it may have been deleted or renamed.", repo.Name)
				return s.recordUnavailable(ctx, repo, attemptAt, trigger, "missing", message, repo.ProviderFullName)
			default:
				return s.recordUnavailable(ctx, repo, attemptAt, trigger, "error", lookupErr.Error(), repo.ProviderFullName)
			}
		} else {
			message := fmt.Sprintf("Repository %q was not found in Gitea; it may have been deleted or renamed.", repo.Name)
			return s.recordUnavailable(ctx, repo, attemptAt, trigger, "missing", message, repo.ProviderFullName)
		}
	}
	if err != nil {
		return s.recordUnavailable(ctx, repo, attemptAt, trigger, "error", err.Error(), repo.ProviderFullName)
	}

	// A provider metadata response is not enough to update the cache: all
	// inventory pages must be fetched first. A failure here keeps the previous
	// successful cache and records the error on the repository row.
	inv, err := s.fetchInventory(ctx, repo, info)
	if err != nil {
		return s.recordUnavailable(ctx, repo, attemptAt, trigger, "error", err.Error(), repo.ProviderFullName)
	}
	return s.applyInventory(ctx, repo, attemptAt, trigger, inv)
}

type fetchedInventory struct {
	info             gitengine.RepositoryInfo
	branches         []gitengine.RepositoryBranch
	tags             []gitengine.RepositoryTag
	commits          []gitengine.RepositoryCommit
	branchesComplete bool
	tagsComplete     bool
}

func (s *Syncer) fetchInventory(ctx context.Context, repo repositoryRow, info gitengine.RepositoryInfo) (fetchedInventory, error) {
	inv := fetchedInventory{info: info, branchesComplete: true, tagsComplete: true}
	if info.Empty {
		return inv, nil
	}
	defaultBranch := firstNonEmpty(info.DefaultBranch, repo.DefaultBranch)

	seenBranches := map[string]bool{}
	for page := 1; page <= maxBranchPages; page++ {
		branches, hasMore, err := s.git.ListRepositoryBranchesPage(ctx, repo.Name, page, syncPageSize)
		if err != nil {
			return inv, fmt.Errorf("list branches: %w", err)
		}
		for _, branch := range branches {
			if seenBranches[branch.Name] {
				continue
			}
			seenBranches[branch.Name] = true
			inv.branches = append(inv.branches, branch)
		}
		if !hasMore {
			break
		}
		if page == maxBranchPages {
			inv.branchesComplete = false
		}
	}

	seenTags := map[string]bool{}
	for page := 1; page <= maxTagPages; page++ {
		tags, hasMore, err := s.git.ListRepositoryTagsPage(ctx, repo.Name, page, syncPageSize)
		if err != nil {
			return inv, fmt.Errorf("list tags: %w", err)
		}
		for _, tag := range tags {
			if seenTags[tag.Name] {
				continue
			}
			seenTags[tag.Name] = true
			inv.tags = append(inv.tags, tag)
		}
		if !hasMore {
			break
		}
		if page == maxTagPages {
			inv.tagsComplete = false
		}
	}

	seenCommits := map[string]bool{}
	for page := 1; page <= maxCommitPages; page++ {
		commits, hasMore, err := s.git.ListRepositoryCommitsPage(ctx, repo.Name, defaultBranch, page, syncPageSize)
		if err != nil {
			return inv, fmt.Errorf("list commits: %w", err)
		}
		for _, commit := range commits {
			if commit.SHA == "" || seenCommits[commit.SHA] {
				continue
			}
			seenCommits[commit.SHA] = true
			inv.commits = append(inv.commits, commit)
		}
		if !hasMore {
			break
		}
	}
	return inv, nil
}

func (s *Syncer) applyInventory(ctx context.Context, repo repositoryRow, attemptAt time.Time, trigger string, inv fetchedInventory) (RepositoryState, error) {
	info := inv.info
	defaultBranch := firstNonEmpty(info.DefaultBranch, repo.DefaultBranch)
	if defaultBranch == "" {
		defaultBranch = "main"
	}
	fullName := firstNonEmpty(info.FullName, info.Name, repo.ProviderFullName)
	repoURL := firstNonEmpty(info.HTMLURL, info.CloneURL)
	providerID := info.ID
	if providerID <= 0 && repo.ProviderRepoID != nil {
		providerID = *repo.ProviderRepoID
	}
	var providerRepoID *int64
	if providerID > 0 {
		id := providerID
		providerRepoID = &id
	}
	defaultSHA := ""
	defaultProtected := false
	defaultFound := false
	for _, branch := range inv.branches {
		if branch.Name == defaultBranch {
			defaultSHA = branch.CommitSHA
			defaultProtected = branch.Protected
			defaultFound = true
			break
		}
	}
	if !defaultFound && !inv.branchesComplete {
		// The branch list hit its bounded page limit. Keep the last known
		// default-branch evidence instead of overwriting it with blanks.
		defaultSHA = repo.DefaultBranchSHA
		defaultProtected = repo.DefaultBranchProtected
	}

	tx, err := s.db.Begin(ctx)
	if err != nil {
		return RepositoryState{}, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1))`, "repo-sync|"+repo.ID.String()); err != nil {
		return RepositoryState{}, err
	}

	_, err = tx.Exec(ctx, `
		UPDATE git_repositories SET
			provider_repo_id=$2,
			provider_full_name=$3::text,
			url=CASE WHEN $4::text <> '' THEN $4::text ELSE url::text END,
			default_branch=$5::text,
			default_branch_sha=$6::text,
			default_branch_protected=$7,
			provider_updated_at=$8,
			sync_status='ok',
			last_sync_attempt_at=$9,
			last_synced_at=$9,
			last_sync_error='',
			updated_at=CASE WHEN sync_status <> 'ok' OR last_sync_error <> '' OR default_branch::text <> $5::text
				OR COALESCE(default_branch_sha, '')::text <> $6::text OR default_branch_protected <> $7
				OR COALESCE(provider_full_name, '')::text <> $3::text OR provider_repo_id IS DISTINCT FROM $2
				OR ($4::text <> '' AND COALESCE(url, '')::text <> $4::text)
				THEN NOW() ELSE updated_at END
		WHERE id=$1 AND project_id=$10`,
		repo.ID, providerRepoID, fullName, repoURL, defaultBranch, defaultSHA, defaultProtected,
		info.UpdatedAt, attemptAt, repo.ProjectID)
	if err != nil {
		return RepositoryState{}, err
	}

	for _, branch := range inv.branches {
		if branch.Name == "" {
			continue
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO git_branches (repository_id, name, head_commit_sha, commit_message, protected, status)
			VALUES ($1,$2,$3,$4,$5,'active')
			ON CONFLICT (repository_id, name) DO UPDATE SET
				head_commit_sha=EXCLUDED.head_commit_sha,
				commit_message=EXCLUDED.commit_message,
				protected=EXCLUDED.protected,
				status=CASE WHEN git_branches.status='merged' THEN 'merged' ELSE 'active' END,
				updated_at=CASE WHEN git_branches.head_commit_sha IS DISTINCT FROM EXCLUDED.head_commit_sha
					OR git_branches.commit_message IS DISTINCT FROM EXCLUDED.commit_message
					OR git_branches.protected IS DISTINCT FROM EXCLUDED.protected
					OR git_branches.status='deleted'
					THEN NOW() ELSE git_branches.updated_at END`,
			repo.ID, branch.Name, branch.CommitSHA, branch.CommitMessage, branch.Protected); err != nil {
			return RepositoryState{}, err
		}
	}
	if inv.branchesComplete {
		names := make([]string, 0, len(inv.branches))
		for _, branch := range inv.branches {
			if branch.Name != "" {
				names = append(names, branch.Name)
			}
		}
		if _, err := tx.Exec(ctx, `
			UPDATE git_branches SET status='deleted', updated_at=NOW()
			WHERE repository_id=$1 AND status='active' AND NOT (name = ANY($2::text[]))`,
			repo.ID, names); err != nil {
			return RepositoryState{}, err
		}
	}

	for _, commit := range inv.commits {
		if commit.SHA == "" {
			continue
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO git_commits (repository_id, sha, branch_name, message, author_name, author_email, committed_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7)
			ON CONFLICT (repository_id, sha) DO UPDATE SET
				message=EXCLUDED.message,
				author_name=EXCLUDED.author_name,
				author_email=EXCLUDED.author_email,
				committed_at=EXCLUDED.committed_at,
				branch_name=CASE WHEN EXCLUDED.branch_name <> '' THEN EXCLUDED.branch_name ELSE git_commits.branch_name END`,
			repo.ID, commit.SHA, defaultBranch, commit.Message, commit.AuthorName,
			commit.AuthorEmail, commit.CommittedAt); err != nil {
			return RepositoryState{}, err
		}
	}

	if _, err := tx.Exec(ctx, `
		DELETE FROM git_commits
		WHERE repository_id=$1 AND id IN (
			SELECT id FROM git_commits WHERE repository_id=$1
			ORDER BY committed_at DESC, sha OFFSET $2
		)`, repo.ID, maxCachedCommits); err != nil {
		return RepositoryState{}, err
	}

	for _, tag := range inv.tags {
		if tag.Name == "" {
			continue
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO git_tags (repository_id, name, commit_sha, message, tagger_name, tagger_email, tagged_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7)
			ON CONFLICT (repository_id, name) DO UPDATE SET
				commit_sha=EXCLUDED.commit_sha,
				message=EXCLUDED.message,
				tagger_name=EXCLUDED.tagger_name,
				tagger_email=EXCLUDED.tagger_email,
				tagged_at=EXCLUDED.tagged_at,
				updated_at=NOW()`,
			repo.ID, tag.Name, tag.CommitSHA, tag.Message, tag.TaggerName, tag.TaggerEmail, tag.TaggedAt); err != nil {
			return RepositoryState{}, err
		}
	}
	if inv.tagsComplete {
		names := make([]string, 0, len(inv.tags))
		for _, tag := range inv.tags {
			if tag.Name != "" {
				names = append(names, tag.Name)
			}
		}
		if _, err := tx.Exec(ctx, `
			DELETE FROM git_tags WHERE repository_id=$1 AND NOT (name = ANY($2::text[]))`,
			repo.ID, names); err != nil {
			return RepositoryState{}, err
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return RepositoryState{}, err
	}

	changed := repo.SyncStatus != "ok" || repo.LastSyncError != "" ||
		repo.DefaultBranch != defaultBranch || repo.DefaultBranchSHA != defaultSHA ||
		repo.DefaultBranchProtected != defaultProtected || repo.ProviderFullName != fullName ||
		!int64PtrEqual(repo.ProviderRepoID, providerRepoID) ||
		(repoURL != "" && repo.URL != repoURL)
	if changed && trigger != "manual" {
		s.notifyScheduled(ctx, repo.ProjectID, repo.ID, "synced",
			fmt.Sprintf("Repository %s synchronized from Gitea", repo.Name),
			map[string]interface{}{
				"sync_status": "ok", "default_branch": defaultBranch,
				"default_branch_protected": defaultProtected,
				"branches":                 len(inv.branches), "tags": len(inv.tags), "commits": len(inv.commits),
			})
	}
	state, loadErr := s.loadState(ctx, repo.ProjectID, repo.ID)
	return state, loadErr
}

func (s *Syncer) recordUnavailable(ctx context.Context, repo repositoryRow, attemptAt time.Time, trigger, status, message, fullName string) (RepositoryState, error) {
	message = boundedMessage(message)
	stateChanged := repo.SyncStatus != status || repo.LastSyncError != message ||
		(fullName != "" && repo.ProviderFullName != fullName)
	if _, err := s.db.Exec(ctx, `
		UPDATE git_repositories SET
			sync_status=$3::text,
			last_sync_attempt_at=$4,
			last_sync_error=$5::text,
			provider_full_name=CASE WHEN $6::text <> '' THEN $6::text ELSE provider_full_name::text END,
			updated_at=CASE WHEN $7 THEN NOW() ELSE updated_at END
		WHERE id=$1 AND project_id=$2`,
		repo.ID, repo.ProjectID, status, attemptAt, message, fullName, stateChanged); err != nil {
		return RepositoryState{}, err
	}
	if stateChanged && trigger != "manual" {
		s.notifyScheduled(ctx, repo.ProjectID, repo.ID, "sync_failed",
			fmt.Sprintf("Repository %s sync %s", repo.Name, status),
			map[string]interface{}{"sync_status": status, "error": message, "provider_full_name": fullName})
	}
	state, loadErr := s.loadState(ctx, repo.ProjectID, repo.ID)
	if loadErr != nil {
		return state, loadErr
	}
	return state, fmt.Errorf("repository sync %s: %s", status, message)
}

func (s *Syncer) loadState(ctx context.Context, projectID, repoID uuid.UUID) (RepositoryState, error) {
	var state RepositoryState
	err := s.db.QueryRow(ctx, `
		SELECT id, project_id, name, provider, provider_repo_id, COALESCE(provider_full_name, ''),
		       default_branch, COALESCE(default_branch_sha, ''), default_branch_protected,
		       sync_status, last_sync_attempt_at, last_synced_at, COALESCE(last_sync_error, ''),
		       (SELECT COUNT(*) FROM git_branches b WHERE b.repository_id=r.id AND b.status <> 'deleted'),
		       (SELECT COUNT(*) FROM git_tags t WHERE t.repository_id=r.id),
		       (SELECT COUNT(*) FROM git_commits c WHERE c.repository_id=r.id)
		FROM git_repositories r
		WHERE id=$1 AND project_id=$2`, repoID, projectID).
		Scan(&state.RepositoryID, &state.ProjectID, &state.Name, &state.Provider,
			&state.ProviderRepoID, &state.ProviderFullName, &state.DefaultBranch,
			&state.DefaultBranchSHA, &state.DefaultBranchProtected, &state.SyncStatus,
			&state.LastSyncAttemptAt, &state.LastSyncedAt, &state.LastSyncError,
			&state.BranchCount, &state.TagCount, &state.CommitCount)
	return state, err
}

func (s *Syncer) notifyScheduled(ctx context.Context, projectID, repoID uuid.UUID, action, summary string, metadata map[string]interface{}) {
	if metadata == nil {
		metadata = map[string]interface{}{}
	}
	body, _ := json.Marshal(metadata)
	var id uuid.UUID
	if err := s.db.QueryRow(ctx, `
		INSERT INTO activity_events (project_id, actor_id, entity_type, entity_id, action, summary, metadata)
		VALUES ($1, NULL, 'repository', $2, $3, $4, $5) RETURNING id`,
		projectID, repoID, action, summary, body).Scan(&id); err != nil {
		return
	}
	if s.events == nil {
		return
	}
	payload, _ := json.Marshal(map[string]interface{}{
		"entity_type": "repository", "entity_id": repoID, "action": action, "summary": summary,
	})
	_, _ = s.events.Publish(ctx, models.EventEnvelope{
		EventType: "workspace.changed", AggregateID: projectID,
		Payload: payload, CreatedAt: time.Now().UTC(),
	}, 0)
}

func boundedMessage(message string) string {
	message = strings.Join(strings.Fields(message), " ")
	if len(message) > syncErrorLimit {
		return message[:syncErrorLimit]
	}
	return message
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func int64PtrEqual(left, right *int64) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return *left == *right
}
