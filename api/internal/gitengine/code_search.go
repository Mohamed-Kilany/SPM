package gitengine

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

const (
	// MaxRepositoryBlobBytes bounds one git blob fetched for the local code
	// search index. Larger files are skipped during indexing rather than
	// allowing a provider response to grow without bound.
	MaxRepositoryBlobBytes       = MaxRepositoryFileBytes
	maxRepositoryBlobResponse    = 2 * MaxRepositoryFileBytes
	maxRepositoryTreePageSize    = 1000
	defaultRepositoryTreePerPage = 500
)

// ErrRepositoryBlobTooLarge is returned when a provider blob would exceed the
// local indexing bound. Callers can skip that file without failing the index.
var ErrRepositoryBlobTooLarge = errors.New("gitengine: repository blob exceeds size limit")

// RepositoryTreeEntry is one blob or tree entry from the provider's git tree
// API. Code search only indexes entries whose Type is "blob".
type RepositoryTreeEntry struct {
	Path string `json:"path"`
	Mode string `json:"mode"`
	Type string `json:"type"`
	SHA  string `json:"sha"`
	Size int64  `json:"size"`
}

// RepositoryTreePage is one page of Gitea's recursive git tree response.
type RepositoryTreePage struct {
	SHA             string                `json:"sha"`
	Page            int                   `json:"page"`
	TotalCount      int64                 `json:"total_count"`
	TruncatedNotice string                `json:"truncate_notice"`
	Entries         []RepositoryTreeEntry `json:"tree"`
}

// RepositoryBlob is a decoded provider blob used by the code search indexer.
type RepositoryBlob struct {
	SHA     string
	Size    int64
	Content []byte
}

// ListRepositoryTreePage reads one bounded page of a recursive git tree. The
// caller resolves the branch or ref to a commit SHA first and caps the number
// of pages it walks.
func (c *Client) ListRepositoryTreePage(ctx context.Context, repoName, sha string, page, perPage int, recursive bool) (RepositoryTreePage, error) {
	var result RepositoryTreePage
	if strings.TrimSpace(repoName) == "" || strings.TrimSpace(sha) == "" {
		return result, fmt.Errorf("gitengine: repository and tree ref are required")
	}
	if page < 1 {
		page = 1
	}
	if perPage < 1 {
		perPage = defaultRepositoryTreePerPage
	}
	if perPage > maxRepositoryTreePageSize {
		perPage = maxRepositoryTreePageSize
	}
	query := url.Values{}
	query.Set("page", fmt.Sprintf("%d", page))
	query.Set("per_page", fmt.Sprintf("%d", perPage))
	if recursive {
		query.Set("recursive", "true")
	}
	suffix := "/git/trees/" + url.PathEscape(sha) + "?" + query.Encode()
	var payload struct {
		SHA             string                `json:"sha"`
		Page            int                   `json:"page"`
		TotalCount      int64                 `json:"total_count"`
		TruncatedNotice string                `json:"truncate_notice"`
		Tree            []RepositoryTreeEntry `json:"tree"`
	}
	if err := c.getJSON(ctx, c.repoAPIPath(repoName, suffix), &payload); err != nil {
		return result, err
	}
	if payload.Tree == nil {
		payload.Tree = []RepositoryTreeEntry{}
	}
	return RepositoryTreePage{
		SHA:             payload.SHA,
		Page:            page,
		TotalCount:      payload.TotalCount,
		TruncatedNotice: payload.TruncatedNotice,
		Entries:         payload.Tree,
	}, nil
}

// GetRepositoryBlob decodes one provider git blob. Both the raw JSON response
// and the decoded content are bounded; oversized blobs return
// ErrRepositoryBlobTooLarge so indexing can skip the file.
func (c *Client) GetRepositoryBlob(ctx context.Context, repoName, blobSHA string) (RepositoryBlob, error) {
	var result RepositoryBlob
	if strings.TrimSpace(repoName) == "" || strings.TrimSpace(blobSHA) == "" {
		return result, fmt.Errorf("gitengine: repository and blob SHA are required")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		c.repoAPIPath(repoName, "/git/blobs/"+url.PathEscape(blobSHA)), nil)
	if err != nil {
		return result, fmt.Errorf("gitengine: build blob request: %w", err)
	}
	req.Header.Set("Authorization", "token "+c.token)
	req.Header.Set("Accept", "application/json")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return result, fmt.Errorf("gitengine: request failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return result, fmt.Errorf("gitengine: Gitea rejected GITEA_API_TOKEN (status %d); re-run start-stack.ps1 to provision a valid service token", resp.StatusCode)
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return result, fmt.Errorf("gitengine: unexpected status %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxRepositoryBlobResponse+1))
	if err != nil {
		return result, fmt.Errorf("gitengine: read blob response: %w", err)
	}
	if len(raw) > maxRepositoryBlobResponse {
		return result, ErrRepositoryBlobTooLarge
	}
	var payload struct {
		SHA      string `json:"sha"`
		Size     int64  `json:"size"`
		Encoding string `json:"encoding"`
		Content  string `json:"content"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return result, fmt.Errorf("gitengine: decode blob response: %w", err)
	}
	var content []byte
	switch strings.ToLower(strings.TrimSpace(payload.Encoding)) {
	case "", "base64":
		cleaned := strings.Map(func(r rune) rune {
			switch r {
			case '\r', '\n', '\t', ' ':
				return -1
			default:
				return r
			}
		}, payload.Content)
		decoded, decodeErr := base64.StdEncoding.DecodeString(cleaned)
		if decodeErr != nil {
			return result, fmt.Errorf("gitengine: decode blob %q: %w", blobSHA, decodeErr)
		}
		content = decoded
	case "utf-8", "utf8", "plain":
		content = []byte(payload.Content)
	default:
		return result, fmt.Errorf("gitengine: unsupported blob encoding %q", payload.Encoding)
	}
	if len(content) > MaxRepositoryBlobBytes || payload.Size > MaxRepositoryBlobBytes {
		return result, ErrRepositoryBlobTooLarge
	}
	return RepositoryBlob{SHA: payload.SHA, Size: payload.Size, Content: content}, nil
}
