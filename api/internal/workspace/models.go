// Package workspace implements the normalized SDLC/STLC domain: PRDs, epics,
// features, work items, test management, source-control links and delivery
// evidence. The legacy event-sourced board remains available for compatibility;
// new screens use the /workspace aggregate.
package workspace

import (
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
)

// Canonical work item types.
const (
	TypeStory   = "story"
	TypeTask    = "task"
	TypeSubtask = "subtask"
	TypeBug     = "bug"
	TypeSpike   = "spike"
	TypeChore   = "chore"
)

// Canonical work item statuses.
const (
	StatusBacklog    = "backlog"
	StatusReady      = "ready"
	StatusInProgress = "in_progress"
	StatusInReview   = "in_review"
	StatusInQA       = "in_qa"
	StatusDone       = "done"
	StatusBlocked    = "blocked"
	StatusCancelled  = "cancelled"
	StatusNew        = "new"
	StatusTriaged    = "triaged"
	StatusFixed      = "fixed"
	StatusVerified   = "verified"
	StatusClosed     = "closed"
	StatusReopened   = "reopened"
)

// Canonical priorities.
const (
	PriorityLow      = "low"
	PriorityMedium   = "medium"
	PriorityHigh     = "high"
	PriorityCritical = "critical"
)

// Canonical test statuses.
const (
	TestNotRun  = "not_run"
	TestPassed  = "passed"
	TestFailed  = "failed"
	TestBlocked = "blocked"
	TestSkipped = "skipped"
)

// Canonical merge strategies supported by the merge box and provider client.
// The order is stable so stored policy and API responses are deterministic.
const (
	MergeMethodMerge  = "merge"
	MergeMethodSquash = "squash"
	MergeMethodRebase = "rebase"
)

// CanonicalMergeMethods lists every supported merge method in canonical order.
var CanonicalMergeMethods = []string{MergeMethodMerge, MergeMethodSquash, MergeMethodRebase}

func canonicalMergeMethod(raw string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case MergeMethodMerge:
		return MergeMethodMerge, true
	case MergeMethodSquash:
		return MergeMethodSquash, true
	case MergeMethodRebase:
		return MergeMethodRebase, true
	default:
		return "", false
	}
}

// MergePolicy controls the evidence required before a pull request can be
// merged from the delivery console. Defaults are deliberately conservative but
// can be relaxed per project for early-stage repositories.
type MergePolicy struct {
	RequireLinkedWorkItem bool `json:"require_linked_work_item"`
	RequireApprovedReview bool `json:"require_approved_review"`
	RequirePassingChecks  bool `json:"require_passing_checks"`
	// RequiredApprovals is the minimum number of distinct non-author approvals
	// on the current head commit when RequireApprovedReview is enabled.
	RequiredApprovals int `json:"required_approvals"`
	// AllowSelfApproval opts a project out of the default anti-self-approval
	// rule. It is false by default so an author never approves their own PR.
	AllowSelfApproval bool `json:"allow_self_approval"`
	// RequireCodeOwners requires a current-head approval from an owner matched
	// by the repository's CODEOWNERS file for each changed path.
	RequireCodeOwners bool `json:"require_codeowners"`
	// AllowedMergeMethods is the canonical subset of merge, squash and rebase
	// the project permits. Empty/nil stored or zero-value policies preserve the
	// historical single "merge" method.
	AllowedMergeMethods []string `json:"allowed_merge_methods"`
	// DefaultMergeMethod is selected when a merge request omits a strategy. It
	// must be one of AllowedMergeMethods.
	DefaultMergeMethod string `json:"default_merge_method"`
	// RequireBranchUpToDate blocks merge until the source head contains every
	// commit on the target branch. Unknown comparison results fail closed.
	RequireBranchUpToDate bool `json:"require_branch_up_to_date"`
	// DeleteBranchOnMerge deletes the source branch after a successful merge
	// unless the request overrides it explicitly.
	DeleteBranchOnMerge bool `json:"delete_branch_on_merge"`
}

func normalizeMergePolicy(policy MergePolicy, strict bool) (MergePolicy, error) {
	allowedSet := map[string]bool{}
	switch {
	case policy.AllowedMergeMethods == nil && !strict:
		allowedSet[MergeMethodMerge] = true
	case policy.AllowedMergeMethods == nil:
		for _, method := range CanonicalMergeMethods {
			allowedSet[method] = true
		}
	default:
		if strict && len(policy.AllowedMergeMethods) == 0 {
			return MergePolicy{}, fmt.Errorf("At least one merge method must be allowed")
		}
		for _, raw := range policy.AllowedMergeMethods {
			if strings.TrimSpace(raw) == "" {
				continue
			}
			method, ok := canonicalMergeMethod(raw)
			if !ok {
				if strict {
					return MergePolicy{}, fmt.Errorf("Unsupported merge method %q; allowed methods are merge, squash and rebase", raw)
				}
				continue
			}
			allowedSet[method] = true
		}
		if len(allowedSet) == 0 {
			if strict {
				return MergePolicy{}, fmt.Errorf("At least one merge method must be allowed")
			}
			allowedSet[MergeMethodMerge] = true
		}
	}
	allowed := make([]string, 0, len(allowedSet))
	for _, method := range CanonicalMergeMethods {
		if allowedSet[method] {
			allowed = append(allowed, method)
		}
	}
	if len(allowed) == 0 {
		allowed = []string{MergeMethodMerge}
		allowedSet[MergeMethodMerge] = true
	}
	defaultMethod := strings.TrimSpace(policy.DefaultMergeMethod)
	if defaultMethod != "" {
		method, ok := canonicalMergeMethod(defaultMethod)
		if !ok {
			if strict {
				return MergePolicy{}, fmt.Errorf("Unsupported default merge method %q; expected merge, squash or rebase", policy.DefaultMergeMethod)
			}
			defaultMethod = ""
		} else if !allowedSet[method] {
			if strict {
				return MergePolicy{}, fmt.Errorf("Default merge method %q must be one of the allowed methods (%s)", policy.DefaultMergeMethod, strings.Join(allowed, ", "))
			}
			defaultMethod = ""
		} else {
			defaultMethod = method
		}
	}
	if defaultMethod == "" {
		if allowedSet[MergeMethodMerge] {
			defaultMethod = MergeMethodMerge
		} else {
			defaultMethod = allowed[0]
		}
	}
	policy.AllowedMergeMethods = allowed
	policy.DefaultMergeMethod = defaultMethod
	return policy, nil
}

// Normalized returns a tolerant, canonical form suitable for stored settings
// and zero-value policies passed directly to the merge evaluator.
func (p MergePolicy) Normalized() MergePolicy {
	normalized, _ := normalizeMergePolicy(p, false)
	return normalized
}

// EffectiveAllowedMergeMethods returns the canonical allowed methods for this
// policy, defaulting a zero-value policy to the historical single merge mode.
func (p MergePolicy) EffectiveAllowedMergeMethods() []string {
	return p.Normalized().AllowedMergeMethods
}

// EffectiveDefaultMergeMethod returns the strategy used when a merge request
// omits one.
func (p MergePolicy) EffectiveDefaultMergeMethod() string {
	return p.Normalized().DefaultMergeMethod
}

// BoardSettings carries the project board policy. WIP limits are keyed by the
// board column key shown in the board header; zero means "no limit". HardBlock
// is an explicit opt-in: when false the board only warns, and the API never
// rejects a move because of a limit.
type BoardSettings struct {
	WIPLimits    map[string]int `json:"wip_limits"`
	WIPHardBlock bool           `json:"wip_hard_block"`
}

// ProjectSettings stores configurable delivery and automation policy.
type ProjectSettings struct {
	MergePolicy        MergePolicy   `json:"merge_policy"`
	Board              BoardSettings `json:"board"`
	AutoRollback       bool          `json:"auto_rollback"`
	AutoDeployOnBuild  bool          `json:"auto_deploy_on_build"`
	AutoDeployEnv      string        `json:"auto_deploy_environment"`
	RequireHealthCheck bool          `json:"require_health_check"`
	FlakyWindowRuns    int           `json:"flaky_window_runs"`
}

// DefaultProjectSettings returns the policy used when a project has no explicit
// settings. Requiring a linked work item and passing checks keeps delivery
// traceable without forcing every small repository to use approvals.
func DefaultProjectSettings() ProjectSettings {
	return ProjectSettings{
		MergePolicy: MergePolicy{
			RequireLinkedWorkItem: true,
			RequireApprovedReview: false,
			RequirePassingChecks:  true,
			RequiredApprovals:     1,
			AllowSelfApproval:     false,
			AllowedMergeMethods:   []string{MergeMethodMerge, MergeMethodSquash, MergeMethodRebase},
			DefaultMergeMethod:    MergeMethodMerge,
		},
		Board: BoardSettings{
			WIPLimits:    map[string]int{},
			WIPHardBlock: false,
		},
		AutoRollback:       false,
		AutoDeployOnBuild:  false,
		AutoDeployEnv:      "staging",
		RequireHealthCheck: false,
		FlakyWindowRuns:    10,
	}
}

// FlakyWindowRunsFor returns a valid flaky detection window for the project.
// Older stored settings predate the field and decode as zero.
func (s ProjectSettings) FlakyWindowRunsFor() int {
	if s.FlakyWindowRuns < 2 || s.FlakyWindowRuns > 100 {
		return 10
	}
	return s.FlakyWindowRuns
}

// Project is the workspace-level project view.
type Project struct {
	ID            uuid.UUID       `json:"id"`
	Name          string          `json:"name"`
	Description   string          `json:"description"`
	KeyPrefix     string          `json:"key_prefix"`
	Status        string          `json:"status"`
	OwnerID       uuid.UUID       `json:"owner_id"`
	RepoName      string          `json:"repo_name"`
	DefaultBranch string          `json:"default_branch"`
	AppName       string          `json:"app_name"`
	Settings      ProjectSettings `json:"settings"`
	CreatedAt     time.Time       `json:"created_at"`
	UpdatedAt     time.Time       `json:"updated_at"`
}

// Member is a project member with a display name where available.
type Member struct {
	UserID   uuid.UUID `json:"user_id"`
	Username string    `json:"username"`
	Email    string    `json:"email"`
	Role     string    `json:"role"`
}

// PRD is a versioned product requirements document.
type PRD struct {
	ID         uuid.UUID  `json:"id"`
	ProjectID  uuid.UUID  `json:"project_id"`
	Title      string     `json:"title"`
	Version    string     `json:"version"`
	Status     string     `json:"status"`
	Summary    string     `json:"summary"`
	Content    string     `json:"content"`
	OwnerID    *uuid.UUID `json:"owner_id"`
	ApprovedBy *uuid.UUID `json:"approved_by"`
	ApprovedAt *time.Time `json:"approved_at"`
	CreatedAt  time.Time  `json:"created_at"`
	UpdatedAt  time.Time  `json:"updated_at"`
	Revision   int64      `json:"revision"`
}

// Epic groups features under a product outcome.
type Epic struct {
	ID              uuid.UUID  `json:"id"`
	ProjectID       uuid.UUID  `json:"project_id"`
	PRDID           *uuid.UUID `json:"prd_id"`
	Title           string     `json:"title"`
	Description     string     `json:"description"`
	Status          string     `json:"status"`
	Priority        string     `json:"priority"`
	OwnerID         *uuid.UUID `json:"owner_id"`
	TargetReleaseID *uuid.UUID `json:"target_release_id"`
	StartDate       *time.Time `json:"start_date"`
	DueDate         *time.Time `json:"due_date"`
	CreatedAt       time.Time  `json:"created_at"`
	UpdatedAt       time.Time  `json:"updated_at"`
	Revision        int64      `json:"revision"`
}

// Feature is a user-facing capability under an epic.
type Feature struct {
	ID                 uuid.UUID  `json:"id"`
	ProjectID          uuid.UUID  `json:"project_id"`
	EpicID             uuid.UUID  `json:"epic_id"`
	Title              string     `json:"title"`
	Description        string     `json:"description"`
	AcceptanceCriteria string     `json:"acceptance_criteria"`
	Status             string     `json:"status"`
	Priority           string     `json:"priority"`
	OwnerID            *uuid.UUID `json:"owner_id"`
	EstimatePoints     *float64   `json:"estimate_points"`
	TargetReleaseID    *uuid.UUID `json:"target_release_id"`
	CreatedAt          time.Time  `json:"created_at"`
	UpdatedAt          time.Time  `json:"updated_at"`
	Revision           int64      `json:"revision"`
}

// WorkItem is a story, task, subtask, bug, spike or chore.
type WorkItem struct {
	ID                 uuid.UUID  `json:"id"`
	ProjectID          uuid.UUID  `json:"project_id"`
	ItemNumber         int64      `json:"item_number"`
	Key                string     `json:"key"`
	FeatureID          *uuid.UUID `json:"feature_id"`
	ParentID           *uuid.UUID `json:"parent_id"`
	Type               string     `json:"type"`
	Title              string     `json:"title"`
	Description        string     `json:"description"`
	AcceptanceCriteria string     `json:"acceptance_criteria"`
	Status             string     `json:"status"`
	Priority           string     `json:"priority"`
	Severity           *string    `json:"severity"`
	AssigneeID         *uuid.UUID `json:"assignee_id"`
	ReporterID         *uuid.UUID `json:"reporter_id"`
	EstimatePoints     *float64   `json:"estimate_points"`
	SprintID           *uuid.UUID `json:"sprint_id"`
	ReleaseID          *uuid.UUID `json:"release_id"`
	EnvironmentID      *uuid.UUID `json:"environment_id"`
	DueDate            *time.Time `json:"due_date"`
	ReproductionSteps  string     `json:"reproduction_steps"`
	ExpectedResult     string     `json:"expected_result"`
	ActualResult       string     `json:"actual_result"`
	Labels             []string   `json:"labels"`
	CreatedAt          time.Time  `json:"created_at"`
	UpdatedAt          time.Time  `json:"updated_at"`
	ClosedAt           *time.Time `json:"closed_at"`
	Revision           int64      `json:"revision"`
}

// Sprint is a time-boxed planning interval.
type Sprint struct {
	ID             uuid.UUID  `json:"id"`
	ProjectID      uuid.UUID  `json:"project_id"`
	Name           string     `json:"name"`
	Goal           string     `json:"goal"`
	Status         string     `json:"status"`
	StartDate      *time.Time `json:"start_date"`
	EndDate        *time.Time `json:"end_date"`
	Capacity       *float64   `json:"capacity"`
	ActivatedAt    *time.Time `json:"activated_at"`
	CompletedAt    *time.Time `json:"completed_at"`
	CompletedBy    *uuid.UUID `json:"completed_by"`
	ClosePolicy    string     `json:"close_policy"`
	CarryOverCount int        `json:"carry_over_count"`
	CreatedAt      time.Time  `json:"created_at"`
	UpdatedAt      time.Time  `json:"updated_at"`
	Revision       int64      `json:"revision"`
}

// Release is a shippable version.
type Release struct {
	ID              uuid.UUID  `json:"id"`
	ProjectID       uuid.UUID  `json:"project_id"`
	Name            string     `json:"name"`
	Version         string     `json:"version"`
	Status          string     `json:"status"`
	PlannedAt       *time.Time `json:"planned_at"`
	ReleasedAt      *time.Time `json:"released_at"`
	MilestoneAt     *time.Time `json:"milestone_at"`
	FrozenAt        *time.Time `json:"frozen_at"`
	FrozenBy        *uuid.UUID `json:"frozen_by"`
	FreezeReason    string     `json:"freeze_reason"`
	SignOffEvidence string     `json:"sign_off_evidence"`
	SignedOffAt     *time.Time `json:"signed_off_at"`
	SignedOffBy     *uuid.UUID `json:"signed_off_by"`
	Notes           string     `json:"notes"`
	CreatedAt       time.Time  `json:"created_at"`
	UpdatedAt       time.Time  `json:"updated_at"`
	Revision        int64      `json:"revision"`
}

// Environment is a deployment target with its approval policy.
type Environment struct {
	ID                uuid.UUID `json:"id"`
	ProjectID         uuid.UUID `json:"project_id"`
	Name              string    `json:"name"`
	Type              string    `json:"type"`
	URL               string    `json:"url"`
	HealthCheckURL    string    `json:"health_check_url"`
	DeployStrategy    string    `json:"deploy_strategy"`
	RequiresApproval  bool      `json:"requires_approval"`
	RequiredApprovals int       `json:"required_approvals"`
	ApproverRoles     []string  `json:"approver_roles"`
	AllowSelfApproval bool      `json:"allow_self_approval"`
	Position          int       `json:"position"`
	CreatedAt         time.Time `json:"created_at"`
	UpdatedAt         time.Time `json:"updated_at"`
}

// FreezeWindow blocks promotions into one environment (or every environment
// when EnvironmentID is nil) until EndsAt, unless an audited exception exists.
type FreezeWindow struct {
	ID            uuid.UUID  `json:"id"`
	ProjectID     uuid.UUID  `json:"project_id"`
	EnvironmentID *uuid.UUID `json:"environment_id"`
	Name          string     `json:"name"`
	Reason        string     `json:"reason"`
	StartsAt      time.Time  `json:"starts_at"`
	EndsAt        time.Time  `json:"ends_at"`
	CreatedBy     *uuid.UUID `json:"created_by"`
	CreatedAt     time.Time  `json:"created_at"`
	UpdatedAt     time.Time  `json:"updated_at"`
}

// PromotionPolicyCheck is one evaluated promotion gate stored with the
// promotion so the decision can be reviewed after the fact.
type PromotionPolicyCheck struct {
	Key      string `json:"key"`
	Label    string `json:"label"`
	Passed   bool   `json:"passed"`
	Blocking bool   `json:"blocking"`
	Detail   string `json:"detail"`
}

// PromotionVersionDiff compares the current target deployment with the
// candidate build before promotion.
type PromotionVersionDiff struct {
	FromVersion    string   `json:"from_version"`
	ToVersion      string   `json:"to_version"`
	FromRevision   string   `json:"from_revision"`
	ToRevision     string   `json:"to_revision"`
	Changed        bool     `json:"changed"`
	ReleaseChanged bool     `json:"release_changed"`
	ImagesAdded    []string `json:"images_added"`
	ImagesRemoved  []string `json:"images_removed"`
	Summary        string   `json:"summary"`
}

// PromotionApproval is one real-identity approval decision on a promotion.
type PromotionApproval struct {
	ID           uuid.UUID  `json:"id"`
	ProjectID    uuid.UUID  `json:"project_id"`
	PromotionID  uuid.UUID  `json:"promotion_id"`
	ApproverID   *uuid.UUID `json:"approver_id"`
	ApproverName string     `json:"approver_name"`
	ApproverRole string     `json:"approver_role"`
	Decision     string     `json:"decision"`
	Comment      string     `json:"comment"`
	CreatedAt    time.Time  `json:"created_at"`
}

// PromotionFreezeException is the audited waiver for active freeze windows
// that were blocking a promotion when it was granted.
type PromotionFreezeException struct {
	ID            uuid.UUID  `json:"id"`
	ProjectID     uuid.UUID  `json:"project_id"`
	PromotionID   uuid.UUID  `json:"promotion_id"`
	WindowIDs     []string   `json:"window_ids"`
	Reason        string     `json:"reason"`
	GrantedBy     *uuid.UUID `json:"granted_by"`
	GrantedByName string     `json:"granted_by_name"`
	CreatedAt     time.Time  `json:"created_at"`
}

// Promotion is a governed request to move a build/revision into an
// environment. Argo CD remains the only deployment writer; SPM records the
// decision, checks and observed outcome.
type Promotion struct {
	ID                   uuid.UUID                 `json:"id"`
	ProjectID            uuid.UUID                 `json:"project_id"`
	TargetEnvironmentID  uuid.UUID                 `json:"target_environment_id"`
	SourceEnvironmentID  *uuid.UUID                `json:"source_environment_id"`
	SourceDeploymentID   *uuid.UUID                `json:"source_deployment_id"`
	CurrentDeploymentID  *uuid.UUID                `json:"current_deployment_id"`
	ReleaseID            *uuid.UUID                `json:"release_id"`
	BuildID              *uuid.UUID                `json:"build_id"`
	RequestedBy          *uuid.UUID                `json:"requested_by"`
	RequestedByName      string                    `json:"requested_by_name"`
	RequestedByRole      string                    `json:"requested_by_role"`
	Reason               string                    `json:"reason"`
	CandidateVersion     string                    `json:"candidate_version"`
	CandidateRevision    string                    `json:"candidate_revision"`
	CurrentVersion       string                    `json:"current_version"`
	CurrentRevision      string                    `json:"current_revision"`
	VersionDiff          PromotionVersionDiff      `json:"version_diff"`
	PolicyChecks         []PromotionPolicyCheck    `json:"policy_checks"`
	Status               string                    `json:"status"`
	RequiredApprovals    int                       `json:"required_approvals"`
	ApproverRoles        []string                  `json:"approver_roles"`
	AllowSelfApproval    bool                      `json:"allow_self_approval"`
	FreezeBlocked        bool                      `json:"freeze_blocked"`
	FreezeWindowIDs      []string                  `json:"freeze_window_ids"`
	Outcome              string                    `json:"outcome"`
	ObservedDeploymentID *uuid.UUID                `json:"observed_deployment_id"`
	ExecutedBy           *uuid.UUID                `json:"executed_by"`
	ExecutedAt           *time.Time                `json:"executed_at"`
	CompletedAt          *time.Time                `json:"completed_at"`
	CreatedAt            time.Time                 `json:"created_at"`
	UpdatedAt            time.Time                 `json:"updated_at"`
	Approvals            []PromotionApproval       `json:"approvals"`
	FreezeException      *PromotionFreezeException `json:"freeze_exception"`
}

// RollbackImpact is the stored explanation of what a rollback changes.
type RollbackImpact struct {
	EnvironmentID       uuid.UUID  `json:"environment_id"`
	EnvironmentName     string     `json:"environment_name"`
	EnvironmentType     string     `json:"environment_type"`
	CurrentDeploymentID uuid.UUID  `json:"current_deployment_id"`
	CurrentVersion      string     `json:"current_version"`
	CurrentRevision     string     `json:"current_revision"`
	CurrentStatus       string     `json:"current_status"`
	CurrentHealth       string     `json:"current_health"`
	TargetDeploymentID  uuid.UUID  `json:"target_deployment_id"`
	TargetVersion       string     `json:"target_version"`
	TargetRevision      string     `json:"target_revision"`
	VersionChange       string     `json:"version_change"`
	ReleaseChanged      bool       `json:"release_changed"`
	CurrentReleaseID    *uuid.UUID `json:"current_release_id"`
	TargetReleaseID     *uuid.UUID `json:"target_release_id"`
	ImagesAdded         []string   `json:"images_added"`
	ImagesRemoved       []string   `json:"images_removed"`
	Summary             string     `json:"summary"`
}

// DeploymentRollback is one governed rollback request whose outcome is
// settled from Argo CD observations. It never creates a synthetic deployment.
type DeploymentRollback struct {
	ID                   uuid.UUID      `json:"id"`
	ProjectID            uuid.UUID      `json:"project_id"`
	EnvironmentID        uuid.UUID      `json:"environment_id"`
	DeploymentID         uuid.UUID      `json:"deployment_id"`
	TargetDeploymentID   uuid.UUID      `json:"target_deployment_id"`
	RequestedBy          *uuid.UUID     `json:"requested_by"`
	RequestedByName      string         `json:"requested_by_name"`
	Reason               string         `json:"reason"`
	Impact               RollbackImpact `json:"impact"`
	Status               string         `json:"status"`
	Outcome              string         `json:"outcome"`
	ObservedDeploymentID *uuid.UUID     `json:"observed_deployment_id"`
	ExecutedBy           *uuid.UUID     `json:"executed_by"`
	ExecutedAt           time.Time      `json:"executed_at"`
	CompletedAt          *time.Time     `json:"completed_at"`
	CreatedAt            time.Time      `json:"created_at"`
	UpdatedAt            time.Time      `json:"updated_at"`
}

// TestCase is a reusable test definition.
type TestCase struct {
	ID            uuid.UUID  `json:"id"`
	ProjectID     uuid.UUID  `json:"project_id"`
	FeatureID     *uuid.UUID `json:"feature_id"`
	Title         string     `json:"title"`
	Description   string     `json:"description"`
	Preconditions string     `json:"preconditions"`
	Type          string     `json:"type"`
	Priority      string     `json:"priority"`
	Status        string     `json:"status"`
	AutomationRef string     `json:"automation_ref"`
	OwnerID       *uuid.UUID `json:"owner_id"`
	Tags          []string   `json:"tags"`
	CreatedAt     time.Time  `json:"created_at"`
	UpdatedAt     time.Time  `json:"updated_at"`
	Revision      int64      `json:"revision"`
	Steps         []TestStep `json:"steps"`
}

// TestStep is one ordered action in a test case.
type TestStep struct {
	ID             uuid.UUID  `json:"id"`
	TestCaseID     uuid.UUID  `json:"test_case_id"`
	SharedStepID   *uuid.UUID `json:"shared_step_id"`
	Position       int        `json:"position"`
	Action         string     `json:"action"`
	ExpectedResult string     `json:"expected_result"`
	TestData       string     `json:"test_data"`
	CreatedAt      time.Time  `json:"created_at"`
	UpdatedAt      time.Time  `json:"updated_at"`
}

// TestCaseVersion is an immutable snapshot of a test case and its steps.
type TestCaseVersion struct {
	ID            uuid.UUID             `json:"id"`
	TestCaseID    uuid.UUID             `json:"test_case_id"`
	Revision      int64                 `json:"revision"`
	FeatureID     *uuid.UUID            `json:"feature_id"`
	FeatureTitle  string                `json:"feature_title"`
	Title         string                `json:"title"`
	Description   string                `json:"description"`
	Preconditions string                `json:"preconditions"`
	Type          string                `json:"type"`
	Priority      string                `json:"priority"`
	Status        string                `json:"status"`
	AutomationRef string                `json:"automation_ref"`
	OwnerID       *uuid.UUID            `json:"owner_id"`
	Tags          []string              `json:"tags"`
	ChangedBy     *uuid.UUID            `json:"changed_by"`
	ChangedByName string                `json:"changed_by_name"`
	CreatedAt     time.Time             `json:"created_at"`
	Steps         []TestCaseVersionStep `json:"steps"`
}

// TestCaseVersionStep is one ordered step inside an immutable version.
type TestCaseVersionStep struct {
	Position       int    `json:"position"`
	Action         string `json:"action"`
	ExpectedResult string `json:"expected_result"`
	TestData       string `json:"test_data"`
}

// TestSharedStep is a reusable step template copied into a case on use.
type TestSharedStep struct {
	ID             uuid.UUID  `json:"id"`
	ProjectID      uuid.UUID  `json:"project_id"`
	Name           string     `json:"name"`
	Action         string     `json:"action"`
	ExpectedResult string     `json:"expected_result"`
	TestData       string     `json:"test_data"`
	CreatedBy      *uuid.UUID `json:"created_by"`
	CreatedAt      time.Time  `json:"created_at"`
	UpdatedAt      time.Time  `json:"updated_at"`
	Revision       int64      `json:"revision"`
}

// TestPlan groups suites and test cases for a test cycle.
type TestPlan struct {
	ID          uuid.UUID  `json:"id"`
	ProjectID   uuid.UUID  `json:"project_id"`
	Name        string     `json:"name"`
	Description string     `json:"description"`
	Status      string     `json:"status"`
	OwnerID     *uuid.UUID `json:"owner_id"`
	StartDate   *time.Time `json:"start_date"`
	EndDate     *time.Time `json:"end_date"`
	CreatedBy   *uuid.UUID `json:"created_by"`
	CreatedAt   time.Time  `json:"created_at"`
	UpdatedAt   time.Time  `json:"updated_at"`
	Revision    int64      `json:"revision"`
}

// TestSuite is an ordered group of test cases inside a plan.
type TestSuite struct {
	ID          uuid.UUID  `json:"id"`
	PlanID      uuid.UUID  `json:"plan_id"`
	Name        string     `json:"name"`
	Description string     `json:"description"`
	AssigneeID  *uuid.UUID `json:"assignee_id"`
	Position    int        `json:"position"`
	ArchivedAt  *time.Time `json:"archived_at"`
	CreatedAt   time.Time  `json:"created_at"`
	UpdatedAt   time.Time  `json:"updated_at"`
	Revision    int64      `json:"revision"`
}

// TestSuiteCase links a test case to a suite in a stable order.
type TestSuiteCase struct {
	SuiteID    uuid.UUID  `json:"suite_id"`
	TestCaseID uuid.UUID  `json:"test_case_id"`
	Position   int        `json:"position"`
	AddedBy    *uuid.UUID `json:"added_by"`
	CreatedAt  time.Time  `json:"created_at"`
}

// TestRun is an execution of test cases against a build/environment.
type TestRun struct {
	ID            uuid.UUID              `json:"id"`
	ProjectID     uuid.UUID              `json:"project_id"`
	ReleaseID     *uuid.UUID             `json:"release_id"`
	SprintID      *uuid.UUID             `json:"sprint_id"`
	EnvironmentID *uuid.UUID             `json:"environment_id"`
	BuildID       *uuid.UUID             `json:"build_id"`
	PlanID        *uuid.UUID             `json:"plan_id"`
	SuiteID       *uuid.UUID             `json:"suite_id"`
	PlanName      string                 `json:"plan_name"`
	SuiteName     string                 `json:"suite_name"`
	Name          string                 `json:"name"`
	Status        string                 `json:"status"`
	ExecutedBy    *uuid.UUID             `json:"executed_by"`
	StartedAt     *time.Time             `json:"started_at"`
	CompletedAt   *time.Time             `json:"completed_at"`
	ImportSource  string                 `json:"import_source"`
	ImportRef     string                 `json:"import_ref"`
	ImportRunID   string                 `json:"import_run_id"`
	ImportCommit  string                 `json:"import_commit"`
	Metadata      map[string]interface{} `json:"metadata"`
	CreatedAt     time.Time              `json:"created_at"`
	UpdatedAt     time.Time              `json:"updated_at"`
	Revision      int64                  `json:"revision"`
	Results       []TestResult           `json:"results"`
}

// TestResult is the outcome of one test case in a run.
type TestResult struct {
	ID             uuid.UUID              `json:"id"`
	TestRunID      uuid.UUID              `json:"test_run_id"`
	TestCaseID     uuid.UUID              `json:"test_case_id"`
	CaseRevision   int64                  `json:"case_revision"`
	Status         string                 `json:"status"`
	ExecutedBy     *uuid.UUID             `json:"executed_by"`
	DurationMS     *int                   `json:"duration_ms"`
	ActualResult   string                 `json:"actual_result"`
	EvidenceURL    string                 `json:"evidence_url"`
	ImportMetadata map[string]interface{} `json:"import_metadata"`
	BugWorkItemID  *uuid.UUID             `json:"bug_work_item_id"`
	StartedAt      *time.Time             `json:"started_at"`
	CompletedAt    *time.Time             `json:"completed_at"`
	CreatedAt      time.Time              `json:"created_at"`
	UpdatedAt      time.Time              `json:"updated_at"`
	StepResults    []TestStepResult       `json:"step_results"`
}

// TestStepResult is the outcome of one step in a result. The action, expected
// result and data are snapshots taken from the case version at run creation,
// so a later case edit cannot rewrite what the tester executed.
type TestStepResult struct {
	ID             uuid.UUID  `json:"id"`
	TestResultID   uuid.UUID  `json:"test_result_id"`
	TestStepID     *uuid.UUID `json:"test_step_id"`
	CaseRevision   int64      `json:"case_revision"`
	Position       int        `json:"position"`
	Action         string     `json:"action"`
	ExpectedResult string     `json:"expected_result"`
	TestData       string     `json:"test_data"`
	Status         string     `json:"status"`
	ActualResult   string     `json:"actual_result"`
	EvidenceURL    string     `json:"evidence_url"`
	BugWorkItemID  *uuid.UUID `json:"bug_work_item_id"`
	CreatedAt      time.Time  `json:"created_at"`
	UpdatedAt      time.Time  `json:"updated_at"`
}

// GitRepository is a linked source repository. Provider metadata and sync
// state are refreshed from Gitea; SPM never invents them.
type GitRepository struct {
	ID                     uuid.UUID  `json:"id"`
	ProjectID              uuid.UUID  `json:"project_id"`
	Provider               string     `json:"provider"`
	Name                   string     `json:"name"`
	URL                    string     `json:"url"`
	DefaultBranch          string     `json:"default_branch"`
	DefaultBranchSHA       string     `json:"default_branch_sha"`
	DefaultBranchProtected bool       `json:"default_branch_protected"`
	ExternalID             string     `json:"external_id"`
	ProviderRepoID         *int64     `json:"provider_repo_id"`
	ProviderFullName       string     `json:"provider_full_name"`
	SyncStatus             string     `json:"sync_status"`
	LastSyncAttemptAt      *time.Time `json:"last_sync_attempt_at"`
	LastSyncedAt           *time.Time `json:"last_synced_at"`
	LastSyncError          string     `json:"last_sync_error"`
	ProviderUpdatedAt      *time.Time `json:"provider_updated_at"`
	WebhookToken           string     `json:"webhook_token"`
	WebhookURL             string     `json:"webhook_url"`
	CreatedAt              time.Time  `json:"created_at"`
	UpdatedAt              time.Time  `json:"updated_at"`
}

// GitBranch is a branch linked to a work item.
type GitBranch struct {
	ID            uuid.UUID  `json:"id"`
	RepositoryID  uuid.UUID  `json:"repository_id"`
	WorkItemID    *uuid.UUID `json:"work_item_id"`
	Name          string     `json:"name"`
	HeadCommitSHA string     `json:"head_commit_sha"`
	CommitMessage string     `json:"commit_message"`
	Protected     bool       `json:"protected"`
	Status        string     `json:"status"`
	CreatedBy     *uuid.UUID `json:"created_by"`
	CreatedAt     time.Time  `json:"created_at"`
	UpdatedAt     time.Time  `json:"updated_at"`
	MergedAt      *time.Time `json:"merged_at"`
}

// GitCommit is a commit linked to a repository.
type GitCommit struct {
	ID           uuid.UUID `json:"id"`
	RepositoryID uuid.UUID `json:"repository_id"`
	SHA          string    `json:"sha"`
	BranchName   string    `json:"branch_name"`
	Message      string    `json:"message"`
	AuthorName   string    `json:"author_name"`
	AuthorEmail  string    `json:"author_email"`
	CommittedAt  time.Time `json:"committed_at"`
	CreatedAt    time.Time `json:"created_at"`
}

// GitTag is a provider tag cached by inventory synchronization.
type GitTag struct {
	ID           uuid.UUID  `json:"id"`
	RepositoryID uuid.UUID  `json:"repository_id"`
	Name         string     `json:"name"`
	CommitSHA    string     `json:"commit_sha"`
	Message      string     `json:"message"`
	TaggerName   string     `json:"tagger_name"`
	TaggerEmail  string     `json:"tagger_email"`
	TaggedAt     *time.Time `json:"tagged_at"`
	CreatedAt    time.Time  `json:"created_at"`
	UpdatedAt    time.Time  `json:"updated_at"`
}

// PullRequestLabel is a repository label projected from the provider.
type PullRequestLabel struct {
	ID          int64  `json:"id"`
	Name        string `json:"name"`
	Color       string `json:"color"`
	Description string `json:"description"`
}

// PullRequest is a reviewable code change. Provider projection fields are
// read-only snapshots; mutations remain create/update/merge flows.
type PullRequest struct {
	ID                     uuid.UUID          `json:"id"`
	RepositoryID           uuid.UUID          `json:"repository_id"`
	WorkItemID             *uuid.UUID         `json:"work_item_id"`
	Number                 int                `json:"number"`
	Title                  string             `json:"title"`
	Description            string             `json:"description"`
	SourceBranchID         *uuid.UUID         `json:"source_branch_id"`
	TargetBranch           string             `json:"target_branch"`
	Author                 string             `json:"author"`
	AuthorID               *uuid.UUID         `json:"author_id"`
	Status                 string             `json:"status"`
	ReviewStatus           string             `json:"review_status"`
	MergeCommitSHA         string             `json:"merge_commit_sha"`
	Labels                 []PullRequestLabel `json:"labels"`
	RequestedReviewers     []string           `json:"requested_reviewers"`
	RequestedReviewerTeams []string           `json:"requested_reviewer_teams"`
	HeadSHA                string             `json:"head_sha"`
	BaseSHA                string             `json:"base_sha"`
	SourceBranch           string             `json:"source_branch"`
	HTMLURL                string             `json:"html_url"`
	Additions              int                `json:"additions"`
	Deletions              int                `json:"deletions"`
	ChangedFiles           int                `json:"changed_files"`
	CommentsCount          int                `json:"comments_count"`
	Draft                  bool               `json:"draft"`
	Mergeable              bool               `json:"mergeable"`
	ClosedAt               *time.Time         `json:"closed_at"`
	MergedBy               string             `json:"merged_by"`
	CreatedAt              time.Time          `json:"created_at"`
	UpdatedAt              time.Time          `json:"updated_at"`
	MergedAt               *time.Time         `json:"merged_at"`
}

// PullRequestReview is a first-class review decision tied to a reviewer and the
// reviewed commit SHA. Provider reviews are synchronized into the same table.
type PullRequestReview struct {
	ID              uuid.UUID  `json:"id"`
	PullRequestID   uuid.UUID  `json:"pull_request_id"`
	ReviewerID      *uuid.UUID `json:"reviewer_id"`
	Reviewer        string     `json:"reviewer"`
	ReviewerName    string     `json:"reviewer_name"`
	Provider        string     `json:"provider"`
	ProviderID      *int64     `json:"provider_id"`
	State           string     `json:"state"`
	Body            string     `json:"body"`
	CommitSHA       string     `json:"commit_sha"`
	Stale           bool       `json:"stale"`
	DismissedBy     *uuid.UUID `json:"dismissed_by"`
	DismissedAt     *time.Time `json:"dismissed_at"`
	DismissalReason string     `json:"dismissal_reason"`
	SubmittedAt     time.Time  `json:"submitted_at"`
	CreatedAt       time.Time  `json:"created_at"`
	UpdatedAt       time.Time  `json:"updated_at"`
}

// PullRequestReviewComment is one plain-text message inside a review thread.
type PullRequestReviewComment struct {
	ID            uuid.UUID  `json:"id"`
	ThreadID      uuid.UUID  `json:"thread_id"`
	PullRequestID uuid.UUID  `json:"pull_request_id"`
	ReviewID      *uuid.UUID `json:"review_id"`
	AuthorID      *uuid.UUID `json:"author_id"`
	Author        string     `json:"author"`
	AuthorName    string     `json:"author_name"`
	Body          string     `json:"body"`
	Suggestion    string     `json:"suggestion"`
	CreatedAt     time.Time  `json:"created_at"`
	UpdatedAt     time.Time  `json:"updated_at"`
}

// PullRequestReviewThread is a resolvable inline discussion anchored to a file.
type PullRequestReviewThread struct {
	ID            uuid.UUID                  `json:"id"`
	PullRequestID uuid.UUID                  `json:"pull_request_id"`
	Path          string                     `json:"path"`
	Line          int                        `json:"line"`
	CommitSHA     string                     `json:"commit_sha"`
	Resolved      bool                       `json:"resolved"`
	Stale         bool                       `json:"stale"`
	ResolvedBy    *uuid.UUID                 `json:"resolved_by"`
	ResolvedAt    *time.Time                 `json:"resolved_at"`
	CreatedBy     *uuid.UUID                 `json:"created_by"`
	CreatedAt     time.Time                  `json:"created_at"`
	UpdatedAt     time.Time                  `json:"updated_at"`
	Comments      []PullRequestReviewComment `json:"comments"`
}

// ReviewTeam is a project-scoped group of reviewers that can be requested as
// a unit. Members are stored as usernames in API responses.
type ReviewTeam struct {
	ID          uuid.UUID  `json:"id"`
	ProjectID   uuid.UUID  `json:"project_id"`
	Name        string     `json:"name"`
	Slug        string     `json:"slug"`
	Description string     `json:"description"`
	Members     []string   `json:"members"`
	CreatedBy   *uuid.UUID `json:"created_by"`
	CreatedAt   time.Time  `json:"created_at"`
	UpdatedAt   time.Time  `json:"updated_at"`
}

// PullRequestReviewAssignment is one requested reviewer, either an individual
// login or a project review team.
type PullRequestReviewAssignment struct {
	ID            uuid.UUID  `json:"id"`
	PullRequestID uuid.UUID  `json:"pull_request_id"`
	ReviewerID    *uuid.UUID `json:"reviewer_id"`
	Reviewer      string     `json:"reviewer"`
	ReviewerName  string     `json:"reviewer_name"`
	TeamID        *uuid.UUID `json:"team_id"`
	TeamName      string     `json:"team_name"`
	AssignedBy    *uuid.UUID `json:"assigned_by"`
	CreatedAt     time.Time  `json:"created_at"`
}

// ReviewQueueItem is an open pull request assigned to the authenticated
// reviewer directly or through a review team.
type ReviewQueueItem struct {
	PullRequest
	MyReviewState string `json:"my_review_state"`
	MyReviewStale bool   `json:"my_review_stale"`
}

// CodeOwnerRequirement is one applicable CODEOWNERS rule and the approval
// evidence for the changed paths it matches.
type CodeOwnerRequirement struct {
	Pattern    string   `json:"pattern"`
	Paths      []string `json:"paths"`
	Owners     []string `json:"owners"`
	ApprovedBy []string `json:"approved_by"`
	Satisfied  bool     `json:"satisfied"`
}

// PullRequestMergeBox is the server-side merge policy evaluation. Reasons
// lists every blocking condition so the UI can explain all of them.
type PullRequestMergeBox struct {
	Blocked                bool                   `json:"blocked"`
	Reasons                []string               `json:"reasons"`
	RequiredApprovals      int                    `json:"required_approvals"`
	AllowSelfApproval      bool                   `json:"allow_self_approval"`
	ApprovalCount          int                    `json:"approval_count"`
	Approvals              []string               `json:"approvals"`
	StaleApprovals         []string               `json:"stale_approvals"`
	ChangesRequestedBy     []string               `json:"changes_requested_by"`
	LinkedWorkItem         bool                   `json:"linked_work_item"`
	RequiredChecksKnown    bool                   `json:"required_checks_known"`
	RequiredChecks         []string               `json:"required_checks"`
	FailingChecks          []string               `json:"failing_checks"`
	PendingChecks          []string               `json:"pending_checks"`
	RequireCodeOwners      bool                   `json:"require_codeowners"`
	CodeOwnersLoaded       bool                   `json:"codeowners_loaded"`
	CodeOwnersSource       string                 `json:"codeowners_source"`
	CodeOwnersRequirements []CodeOwnerRequirement `json:"codeowners_requirements"`
	AllowedMergeMethods    []string               `json:"allowed_merge_methods"`
	DefaultMergeMethod     string                 `json:"default_merge_method"`
	RequireBranchUpToDate  bool                   `json:"require_branch_up_to_date"`
	DeleteBranchOnMerge    bool                   `json:"delete_branch_on_merge"`
	TargetBranch           string                 `json:"target_branch"`
	MergeableKnown         bool                   `json:"mergeable_known"`
	Mergeable              bool                   `json:"mergeable"`
	HasConflicts           bool                   `json:"has_conflicts"`
	BranchUpToDateKnown    bool                   `json:"branch_up_to_date_known"`
	BranchUpToDate         bool                   `json:"branch_up_to_date"`
	BranchBehindBy         int                    `json:"branch_behind_by"`
}

// Build is a CI execution. Every field is projected from provider evidence;
// there is no manual build-result endpoint.
type Build struct {
	ID               uuid.UUID              `json:"id"`
	ProjectID        uuid.UUID              `json:"project_id"`
	RepositoryID     *uuid.UUID             `json:"repository_id"`
	CommitSHA        string                 `json:"commit_sha"`
	Branch           string                 `json:"branch"`
	Provider         string                 `json:"provider"`
	ExternalID       string                 `json:"external_id"`
	Number           string                 `json:"number"`
	Status           string                 `json:"status"`
	LogsURL          string                 `json:"logs_url"`
	TriggeredBy      *uuid.UUID             `json:"triggered_by"`
	Metadata         map[string]interface{} `json:"metadata"`
	StartedAt        *time.Time             `json:"started_at"`
	CompletedAt      *time.Time             `json:"completed_at"`
	CreatedAt        time.Time              `json:"created_at"`
	UpdatedAt        time.Time              `json:"updated_at"`
	PullRequestID    *uuid.UUID             `json:"pull_request_id"`
	WorkItemID       *uuid.UUID             `json:"work_item_id"`
	Attempt          int                    `json:"attempt"`
	TriggerEvent     string                 `json:"trigger_event"`
	TriggerActor     string                 `json:"trigger_actor"`
	DurationMS       int64                  `json:"duration_ms"`
	LastSeenAt       *time.Time             `json:"last_seen_at"`
	EvidenceSyncedAt *time.Time             `json:"evidence_synced_at"`
	Jobs             []BuildJob             `json:"jobs"`
	Artifacts        []BuildArtifact        `json:"artifacts"`
}

// BuildJob is one job of a provider workflow run.
type BuildJob struct {
	ID          uuid.UUID   `json:"id"`
	BuildID     uuid.UUID   `json:"build_id"`
	ExternalID  string      `json:"external_id"`
	Name        string      `json:"name"`
	Status      string      `json:"status"`
	Conclusion  string      `json:"conclusion"`
	RunnerName  string      `json:"runner_name"`
	HeadSHA     string      `json:"head_sha"`
	LogsURL     string      `json:"logs_url"`
	StartedAt   *time.Time  `json:"started_at"`
	CompletedAt *time.Time  `json:"completed_at"`
	DurationMS  int64       `json:"duration_ms"`
	Steps       []BuildStep `json:"steps"`
}

// BuildStep is one step of a provider workflow job.
type BuildStep struct {
	ID          uuid.UUID  `json:"id"`
	JobID       uuid.UUID  `json:"job_id"`
	Number      int        `json:"number"`
	Name        string     `json:"name"`
	Status      string     `json:"status"`
	Conclusion  string     `json:"conclusion"`
	StartedAt   *time.Time `json:"started_at"`
	CompletedAt *time.Time `json:"completed_at"`
	DurationMS  int64      `json:"duration_ms"`
}

// BuildArtifact is an artifact uploaded by a provider workflow run.
type BuildArtifact struct {
	ID          uuid.UUID  `json:"id"`
	BuildID     uuid.UUID  `json:"build_id"`
	ExternalID  string     `json:"external_id"`
	Name        string     `json:"name"`
	SizeBytes   int64      `json:"size_bytes"`
	DownloadURL string     `json:"download_url"`
	Expired     bool       `json:"expired"`
	ExpiresAt   *time.Time `json:"expires_at"`
	CreatedAt   time.Time  `json:"created_at"`
	UpdatedAt   time.Time  `json:"updated_at"`
}

// Deployment is a CD execution against an environment. Every field is a
// read-only projection of the Argo CD Application state.
type Deployment struct {
	ID                   uuid.UUID              `json:"id"`
	ProjectID            uuid.UUID              `json:"project_id"`
	EnvironmentID        uuid.UUID              `json:"environment_id"`
	BuildID              *uuid.UUID             `json:"build_id"`
	ReleaseID            *uuid.UUID             `json:"release_id"`
	Status               string                 `json:"status"`
	HealthStatus         string                 `json:"health_status"`
	SyncStatus           string                 `json:"sync_status"`
	Version              string                 `json:"version"`
	ArgoApp              string                 `json:"argo_app"`
	ArgoRevision         string                 `json:"argo_revision"`
	TargetRevision       string                 `json:"target_revision"`
	SourceRepoURL        string                 `json:"source_repo_url"`
	SourcePath           string                 `json:"source_path"`
	Images               []string               `json:"images"`
	Metadata             map[string]interface{} `json:"metadata"`
	DeployedBy           *uuid.UUID             `json:"deployed_by"`
	PreviousDeploymentID *uuid.UUID             `json:"previous_deployment_id"`
	RollbackOfID         *uuid.UUID             `json:"rollback_of_id"`
	LastObservedAt       *time.Time             `json:"last_observed_at"`
	ObservedVia          string                 `json:"observed_via"`
	StartedAt            *time.Time             `json:"started_at"`
	CompletedAt          *time.Time             `json:"completed_at"`
	CreatedAt            time.Time              `json:"created_at"`
	UpdatedAt            time.Time              `json:"updated_at"`
	Syncs                []DeploymentSync       `json:"syncs"`
}

// DeploymentSync is one immutable Argo CD sync/health observation. History is
// appended only when the provider state changes, so a stable application does
// not grow a row every reconciliation interval.
type DeploymentSync struct {
	ID             uuid.UUID              `json:"id"`
	DeploymentID   uuid.UUID              `json:"deployment_id"`
	AppName        string                 `json:"app_name"`
	SyncStatus     string                 `json:"sync_status"`
	HealthStatus   string                 `json:"health_status"`
	Revision       string                 `json:"revision"`
	TargetRevision string                 `json:"target_revision"`
	SourceRepoURL  string                 `json:"source_repo_url"`
	SourcePath     string                 `json:"source_path"`
	Images         []string               `json:"images"`
	Details        map[string]interface{} `json:"details"`
	ObservedVia    string                 `json:"observed_via"`
	ObservedAt     time.Time              `json:"observed_at"`
	CreatedAt      time.Time              `json:"created_at"`
}

// HealthCheck is a point-in-time health observation for a deployment.
type HealthCheck struct {
	ID           uuid.UUID              `json:"id"`
	DeploymentID uuid.UUID              `json:"deployment_id"`
	URL          string                 `json:"url"`
	Status       string                 `json:"status"`
	HTTPStatus   *int                   `json:"http_status"`
	LatencyMS    *int                   `json:"latency_ms"`
	Details      map[string]interface{} `json:"details"`
	CheckedAt    time.Time              `json:"checked_at"`
	CreatedAt    time.Time              `json:"created_at"`
}

// ActivityEvent is the append-only audit timeline entry.
type ActivityEvent struct {
	ID         uuid.UUID              `json:"id"`
	ProjectID  uuid.UUID              `json:"project_id"`
	ActorID    *uuid.UUID             `json:"actor_id"`
	EntityType string                 `json:"entity_type"`
	EntityID   *uuid.UUID             `json:"entity_id"`
	Action     string                 `json:"action"`
	Summary    string                 `json:"summary"`
	Metadata   map[string]interface{} `json:"metadata"`
	CreatedAt  time.Time              `json:"created_at"`
}

// ArtifactLink is a typed many-to-many traceability link.
type ArtifactLink struct {
	ID         uuid.UUID  `json:"id"`
	ProjectID  uuid.UUID  `json:"project_id"`
	SourceType string     `json:"source_type"`
	SourceID   uuid.UUID  `json:"source_id"`
	TargetType string     `json:"target_type"`
	TargetID   uuid.UUID  `json:"target_id"`
	LinkType   string     `json:"link_type"`
	CreatedBy  *uuid.UUID `json:"created_by"`
	CreatedAt  time.Time  `json:"created_at"`
}

// Mention is a project member referenced from a comment body.
type Mention struct {
	UserID      uuid.UUID `json:"user_id"`
	Username    string    `json:"username"`
	DisplayName string    `json:"display_name"`
}

// Comment is one sanitized, plain-text discussion entry on an artifact.
type Comment struct {
	ID         uuid.UUID  `json:"id"`
	ProjectID  uuid.UUID  `json:"project_id"`
	EntityType string     `json:"entity_type"`
	EntityID   uuid.UUID  `json:"entity_id"`
	AuthorID   *uuid.UUID `json:"author_id"`
	AuthorName string     `json:"author_name"`
	Body       string     `json:"body"`
	Mentions   []Mention  `json:"mentions"`
	CreatedAt  time.Time  `json:"created_at"`
	UpdatedAt  time.Time  `json:"updated_at"`
	EditedAt   *time.Time `json:"edited_at"`
}

// Attachment is uploaded evidence. ScanStatus must be clean before download.
type Attachment struct {
	ID             uuid.UUID  `json:"id"`
	ProjectID      uuid.UUID  `json:"project_id"`
	EntityType     string     `json:"entity_type"`
	EntityID       uuid.UUID  `json:"entity_id"`
	Filename       string     `json:"filename"`
	MIMEType       string     `json:"mime_type"`
	SizeBytes      int64      `json:"size_bytes"`
	ChecksumSHA256 string     `json:"checksum_sha256"`
	ScanStatus     string     `json:"scan_status"`
	ScanEngine     string     `json:"scan_engine"`
	ScanDetail     string     `json:"scan_detail,omitempty"`
	UploadedBy     *uuid.UUID `json:"uploaded_by"`
	UploaderName   string     `json:"uploader_name"`
	CreatedAt      time.Time  `json:"created_at"`
	DownloadURL    string     `json:"download_url"`
}

// Watcher is a project member subscribed to a work item.
type Watcher struct {
	UserID      uuid.UUID `json:"user_id"`
	Username    string    `json:"username"`
	DisplayName string    `json:"display_name"`
	CreatedAt   time.Time `json:"created_at"`
}

// LinkedArtifact is one bidirectional link rendered from the perspective of
// the artifact being viewed.
type LinkedArtifact struct {
	LinkID       uuid.UUID `json:"link_id"`
	LinkType     string    `json:"link_type"`
	Direction    string    `json:"direction"`
	ArtifactType string    `json:"artifact_type"`
	ArtifactID   uuid.UUID `json:"artifact_id"`
	ArtifactKey  string    `json:"artifact_key,omitempty"`
	Title        string    `json:"title,omitempty"`
	Status       string    `json:"status,omitempty"`
}

// WorkItemDetail is the drawer aggregate: the item, its children, and the
// collaboration surfaces that are too large for the workspace snapshot.
type WorkItemDetail struct {
	WorkItem
	Children        []WorkItem       `json:"children"`
	Comments        []Comment        `json:"comments"`
	Attachments     []Attachment     `json:"attachments"`
	Watchers        []Watcher        `json:"watchers"`
	Watching        bool             `json:"watching"`
	Links           []LinkedArtifact `json:"links"`
	Activity        []ActivityEvent  `json:"activity"`
	Branches        []GitBranch      `json:"branches"`
	PullRequests    []PullRequest    `json:"pull_requests"`
	ChildCount      int              `json:"child_count"`
	CommentCount    int              `json:"comment_count"`
	AttachmentCount int              `json:"attachment_count"`
	WatcherCount    int              `json:"watcher_count"`
}

// TestTrendPoint is one completed test run's pass/fail summary.
type TestTrendPoint struct {
	RunID    uuid.UUID `json:"run_id"`
	Name     string    `json:"name"`
	Date     string    `json:"date"`
	Total    int       `json:"total"`
	Passed   int       `json:"passed"`
	Failed   int       `json:"failed"`
	PassRate float64   `json:"pass_rate"`
}

// Metrics are derived workspace health indicators.
type Metrics struct {
	PRDCount            int              `json:"prd_count"`
	EpicCount           int              `json:"epic_count"`
	FeatureCount        int              `json:"feature_count"`
	WorkItemCount       int              `json:"work_item_count"`
	OpenBugCount        int              `json:"open_bug_count"`
	TestCaseCount       int              `json:"test_case_count"`
	TestRunCount        int              `json:"test_run_count"`
	PassRate            float64          `json:"pass_rate"`
	CoveragePercent     float64          `json:"coverage_percent"`
	DeploymentCount     int              `json:"deployment_count"`
	HealthyDeployments  int              `json:"healthy_deployments"`
	DegradedDeployments int              `json:"degraded_deployments"`
	DriftedDeployments  int              `json:"drifted_deployments"`
	UnlinkedFeatures    int              `json:"unlinked_features"`
	UntestedFeatures    int              `json:"untested_features"`
	FlakyTestCount      int              `json:"flaky_test_count"`
	CycleTimeHours      float64          `json:"cycle_time_hours"`
	DeliveryConfidence  float64          `json:"delivery_confidence"`
	TestTrend           []TestTrendPoint `json:"test_trend"`
}

// ProjectLabel is a reusable, colored label for a project.
type ProjectLabel struct {
	ID        uuid.UUID  `json:"id"`
	ProjectID uuid.UUID  `json:"project_id"`
	Name      string     `json:"name"`
	Color     string     `json:"color"`
	CreatedBy *uuid.UUID `json:"created_by"`
	CreatedAt time.Time  `json:"created_at"`
	UpdatedAt time.Time  `json:"updated_at"`
}

// CustomFieldOption is one allowed value of a select field.
type CustomFieldOption struct {
	Value string `json:"value"`
	Label string `json:"label"`
	Color string `json:"color,omitempty"`
}

// CustomField is a typed, project-scoped attribute definition.
type CustomField struct {
	ID          uuid.UUID           `json:"id"`
	ProjectID   uuid.UUID           `json:"project_id"`
	Key         string              `json:"key"`
	Name        string              `json:"name"`
	Type        string              `json:"type"`
	Description string              `json:"description"`
	Options     []CustomFieldOption `json:"options"`
	Config      map[string]any      `json:"config"`
	Required    bool                `json:"required"`
	Position    int                 `json:"position"`
	ArchivedAt  *time.Time          `json:"archived_at"`
	CreatedBy   *uuid.UUID          `json:"created_by"`
	CreatedAt   time.Time           `json:"created_at"`
	UpdatedAt   time.Time           `json:"updated_at"`
}

// CustomFieldValue is one populated value for a work item or test case.
type CustomFieldValue struct {
	ID         uuid.UUID `json:"id"`
	ProjectID  uuid.UUID `json:"project_id"`
	FieldID    uuid.UUID `json:"field_id"`
	EntityType string    `json:"entity_type"`
	EntityID   uuid.UUID `json:"entity_id"`
	Value      any       `json:"value"`
	UpdatedAt  time.Time `json:"updated_at"`
}

// SavedFilter is a named, URL-backed combination of filters and layout.
type SavedFilter struct {
	ID         uuid.UUID      `json:"id"`
	ProjectID  uuid.UUID      `json:"project_id"`
	Name       string         `json:"name"`
	Scope      string         `json:"scope"`
	Visibility string         `json:"visibility"`
	OwnerID    uuid.UUID      `json:"owner_id"`
	Filters    map[string]any `json:"filters"`
	Sort       map[string]any `json:"sort"`
	Columns    []string       `json:"columns"`
	Swimlane   string         `json:"swimlane"`
	Pinned     bool           `json:"pinned"`
	IsDefault  bool           `json:"is_default"`
	CreatedAt  time.Time      `json:"created_at"`
	UpdatedAt  time.Time      `json:"updated_at"`
	Revision   int64          `json:"revision"`
}

// Workspace is the aggregated read model for the new UI.
type Workspace struct {
	Project                Project                 `json:"project"`
	Members                []Member                `json:"members"`
	PRDs                   []PRD                   `json:"prds"`
	Epics                  []Epic                  `json:"epics"`
	Features               []Feature               `json:"features"`
	WorkItems              []WorkItem              `json:"work_items"`
	Labels                 []ProjectLabel          `json:"labels"`
	CustomFields           []CustomField           `json:"custom_fields"`
	FieldValues            []CustomFieldValue      `json:"custom_field_values"`
	SavedFilters           []SavedFilter           `json:"saved_filters"`
	Sprints                []Sprint                `json:"sprints"`
	Releases               []Release               `json:"releases"`
	Environments           []Environment           `json:"environments"`
	FreezeWindows          []FreezeWindow          `json:"freeze_windows"`
	Promotions             []Promotion             `json:"promotions"`
	DeploymentRollbacks    []DeploymentRollback    `json:"deployment_rollbacks"`
	TestCases              []TestCase              `json:"test_cases"`
	TestPlans              []TestPlan              `json:"test_plans"`
	TestSuites             []TestSuite             `json:"test_suites"`
	SuiteCases             []TestSuiteCase         `json:"test_suite_cases"`
	SharedSteps            []TestSharedStep        `json:"test_shared_steps"`
	TestRuns               []TestRun               `json:"test_runs"`
	TestResults            []TestResult            `json:"test_results"`
	StepResults            []TestStepResult        `json:"test_step_results"`
	TestCoverageExceptions []TestCoverageException `json:"test_coverage_exceptions"`
	Repositories           []GitRepository         `json:"repositories"`
	Branches               []GitBranch             `json:"branches"`
	Commits                []GitCommit             `json:"commits"`
	Tags                   []GitTag                `json:"tags"`
	PullRequests           []PullRequest           `json:"pull_requests"`
	Builds                 []Build                 `json:"builds"`
	Deployments            []Deployment            `json:"deployments"`
	HealthChecks           []HealthCheck           `json:"health_checks"`
	Links                  []ArtifactLink          `json:"links"`
	Activity               []ActivityEvent         `json:"activity"`
	Metrics                Metrics                 `json:"metrics"`
	Revision               int64                   `json:"revision"`
}
