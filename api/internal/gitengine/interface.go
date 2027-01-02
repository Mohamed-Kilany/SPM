// Package gitengine defines the contract for Git repository provisioning.
package gitengine

import (
	"context"
	"errors"
)

// ErrBranchExists is returned by BranchCreator.CreateBranch when the
// requested branch already exists in the remote repository.
var ErrBranchExists = errors.New("gitengine: branch already exists")

// ErrSourceBranchNotFound is returned by BranchCreator.CreateBranch when the
// specified source branch does not exist in the remote repository.
var ErrSourceBranchNotFound = errors.New("gitengine: source branch not found")

// ErrRepositoryNotFound is returned when the provider does not contain the
// named repository. Inventory sync treats this as a deleted or renamed
// repository rather than silently keeping stale metadata.
var ErrRepositoryNotFound = errors.New("gitengine: repository not found")

// ErrMergeConflict is returned when the provider rejects a merge because the
// source cannot be merged cleanly into the target (conflicts or unrelated
// histories).
var ErrMergeConflict = errors.New("gitengine: merge conflict")

// ErrMergeNotAllowed is returned when the provider rejects a merge for a
// reason other than conflicts, such as head mismatch, WIP/draft state or
// branch protection rules.
var ErrMergeNotAllowed = errors.New("gitengine: merge not allowed")

// ErrMergeAlreadyMerged is returned when the provider reports the pull request
// is already merged. Callers treat this as an idempotent completion.
var ErrMergeAlreadyMerged = errors.New("gitengine: pull request already merged")

// Provisioner defines the Git repository provisioning contract.
// Implementations are responsible for creating a remote repository
// (e.g. on Gitea) for a newly created project.
type Provisioner interface {
	// ProvisionRepo creates a new repository for the given project.
	// projectID is the UUID of the project (used as a stable identifier),
	// and name is the human-readable project name used as the repo name.
	// Returns a non-nil error if provisioning fails.
	ProvisionRepo(ctx context.Context, projectID, name string) error
}

// WebhookRegistrar registers the SPM inbound webhook on a repository. It is
// optional so test doubles and alternative Git providers can omit it.
type WebhookRegistrar interface {
	EnsureRepoWebhook(ctx context.Context, repoName, webhookURL, secret string) error
}

// BranchCreator defines the contract for creating feature branches.
// Implementations are responsible for creating a branch on the remote
// Git repository (e.g. Gitea) when a ticket transitions to "In Progress".
type BranchCreator interface {
	// CreateBranch creates a new branch named branchName from sourceBranch
	// in the repository identified by repoName.
	// Returns ErrBranchExists if the branch already exists.
	// Returns a non-nil error for any other failure.
	CreateBranch(ctx context.Context, repoName, branchName, sourceBranch string) error
}
