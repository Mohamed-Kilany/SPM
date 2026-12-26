// Package codesearch implements SPM's provider-local, permission-scoped code
// search. It indexes bounded plain-text repository snapshots into PostgreSQL
// with trigram GIN indexes and serves time-limited queries from the local
// database; no external search service or network call is required.
package codesearch

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"

	"spm-platform/api/internal/gitengine"
)

const (
	// MinQueryRunes and MaxQueryRunes bound the query string. Whitespace is
	// trimmed before validation so blank searches are rejected.
	MinQueryRunes = 2
	MaxQueryRunes = 200

	// DefaultLimit and MaxLimit bound page size; MaxSearchWindow bounds how
	// far a caller may page so a single query can never walk an entire index.
	DefaultLimit    = 25
	MaxLimit        = 100
	MaxSearchWindow = 1000

	// SearchTimeout is the wall-clock limit for one search request. The SQL
	// transaction also sets a shorter PostgreSQL statement_timeout so both the
	// client and the database stop before this budget expires.
	SearchTimeout          = 2 * time.Second
	SearchStatementTimeout = 1500 * time.Millisecond

	// Index crawl bounds. A repository index run is capped by files, tree
	// pages, bytes, and wall-clock time; hitting any bound marks the index
	// truncated instead of letting work grow without limit.
	MaxIndexFiles       = 2000
	MaxIndexBytes       = 8 << 20
	MaxIndexTreePages   = 20
	MaxIndexTreePerPage = 500
	MaxIndexDuration    = 30 * time.Second
	MaxIndexFileBytes   = 1 << 20
	MaxSnippetRunes     = 240

	indexErrorLimit = 1000
	reposPerPass    = 100

	defaultIndexInterval = 15 * time.Minute
	minIndexInterval     = 60 * time.Second
	maxIndexInterval     = 24 * time.Hour
)

// Sentinel errors mapped to HTTP responses by the workspace handler.
var (
	ErrTimeout             = errors.New("codesearch: query exceeded its time limit")
	ErrNotFound            = errors.New("codesearch: repository not found")
	ErrUnsupportedProvider = errors.New("codesearch: repository provider is not supported")
	ErrGitUnavailable      = errors.New("codesearch: git provider is unavailable")
)

// ValidationError is a caller-fixable query or filter error.
type ValidationError struct {
	Message string
}

func (e *ValidationError) Error() string { return e.Message }

func validationf(format string, args ...any) error {
	return &ValidationError{Message: fmt.Sprintf(format, args...)}
}

// IndexStatus describes the last index attempt and last successful snapshot
// for one repository branch. Status is ready, empty, error or not_indexed.
type IndexStatus struct {
	RepositoryID uuid.UUID  `json:"repository_id"`
	Branch       string     `json:"branch"`
	CommitSHA    string     `json:"commit_sha"`
	Status       string     `json:"status"`
	FileCount    int        `json:"file_count"`
	LineCount    int        `json:"line_count"`
	ByteCount    int64      `json:"byte_count"`
	SkippedCount int        `json:"skipped_count"`
	Truncated    bool       `json:"truncated"`
	Stale        bool       `json:"stale"`
	IndexedAt    *time.Time `json:"indexed_at"`
	LastAttempt  *time.Time `json:"last_attempt_at"`
	LastError    string     `json:"last_error"`
}

// SearchRequest is a normalized, bounded code search query. RepositoryID is
// optional for project-wide searches and always validated within ProjectID.
type SearchRequest struct {
	ProjectID    uuid.UUID
	RepositoryID *uuid.UUID
	Query        string
	Branch       string
	PathPrefix   string
	Language     string
	Page         int
	Limit        int
}

// SearchResult is one matching file. Snippet is plain text (control and bidi
// characters removed) rendered by the UI through text interpolation only.
type SearchResult struct {
	RepositoryID   uuid.UUID `json:"repository_id"`
	RepositoryName string    `json:"repository_name"`
	Branch         string    `json:"branch"`
	Path           string    `json:"path"`
	Line           int       `json:"line"`
	Language       string    `json:"language"`
	Snippet        string    `json:"snippet"`
	CommitSHA      string    `json:"commit_sha"`
	MatchKind      string    `json:"match_kind"`
}

// SearchResponse is the bounded result page returned to the caller.
type SearchResponse struct {
	Query        string         `json:"query"`
	Results      []SearchResult `json:"results"`
	Page         int            `json:"page"`
	Limit        int            `json:"limit"`
	HasMore      bool           `json:"has_more"`
	RepositoryID *uuid.UUID     `json:"repository_id,omitempty"`
	Status       *IndexStatus   `json:"status,omitempty"`
}

// GitProvider is the subset of the git engine used by the local indexer.
type GitProvider interface {
	GetRepositoryBranch(ctx context.Context, repoName, branchName string) (string, error)
	ListRepositoryTreePage(ctx context.Context, repoName, sha string, page, perPage int, recursive bool) (gitengine.RepositoryTreePage, error)
	GetRepositoryBlob(ctx context.Context, repoName, blobSHA string) (gitengine.RepositoryBlob, error)
}
