package workspace

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
)

// deliveryApproverRoles is the bounded role vocabulary an environment approval
// policy may require. It mirrors the project roles that can hold delivery
// approval responsibilities plus the break-glass global admin role.
var deliveryApproverRoles = []string{"owner", "maintainer", "developer", "admin"}

var defaultDeliveryApproverRoles = []string{"owner", "maintainer"}

func normalizeApproverRoles(roles []string) ([]string, error) {
	allowed := map[string]bool{}
	for _, role := range deliveryApproverRoles {
		allowed[role] = true
	}
	normalized := make([]string, 0, len(roles))
	seen := map[string]bool{}
	for _, raw := range roles {
		role := strings.ToLower(strings.TrimSpace(raw))
		if role == "" {
			continue
		}
		if !allowed[role] {
			return nil, fmt.Errorf("approver_roles must contain only owner, maintainer, developer or admin")
		}
		if seen[role] {
			continue
		}
		seen[role] = true
		normalized = append(normalized, role)
	}
	if len(normalized) == 0 {
		return append([]string{}, defaultDeliveryApproverRoles...), nil
	}
	return normalized, nil
}

func shortenRevision(revision string) string {
	trimmed := strings.TrimSpace(revision)
	if len(trimmed) > 12 {
		return trimmed[:12]
	}
	return trimmed
}

// revisionMatches compares a stored commit/revision with an observed Argo CD
// revision. Full SHAs match directly; abbreviated provider revisions match when
// they are at least seven characters.
func revisionMatches(candidate, observed string) bool {
	candidate = strings.TrimSpace(candidate)
	observed = strings.TrimSpace(observed)
	if candidate == "" || observed == "" {
		return false
	}
	if strings.EqualFold(candidate, observed) {
		return true
	}
	if len(observed) >= 7 && strings.HasPrefix(strings.ToLower(candidate), strings.ToLower(observed)) {
		return true
	}
	if len(candidate) >= 7 && strings.HasPrefix(strings.ToLower(observed), strings.ToLower(candidate)) {
		return true
	}
	return false
}

// activeFreezeWindows returns the windows that cover envID at the given time.
// A nil environment_id is a project-wide freeze. The interval is [starts, ends).
func activeFreezeWindows(windows []FreezeWindow, envID uuid.UUID, at time.Time) []FreezeWindow {
	active := []FreezeWindow{}
	for _, window := range windows {
		if window.StartsAt.After(at) || !window.EndsAt.After(at) {
			continue
		}
		if window.EnvironmentID != nil && *window.EnvironmentID != envID {
			continue
		}
		active = append(active, window)
	}
	return active
}

func freezeWindowIDs(windows []FreezeWindow) []string {
	ids := make([]string, 0, len(windows))
	for _, window := range windows {
		ids = append(ids, window.ID.String())
	}
	return ids
}

func freezeExceptionCovers(exception *PromotionFreezeException, active []FreezeWindow) bool {
	if exception == nil || len(active) == 0 {
		return false
	}
	covered := map[string]bool{}
	for _, id := range exception.WindowIDs {
		covered[id] = true
	}
	for _, window := range active {
		if !covered[window.ID.String()] {
			return false
		}
	}
	return true
}

// validApprovalCount counts distinct real-identity approvals from allowed roles,
// excluding the requester when self-approval is forbidden.
func validApprovalCount(requiredApprovals int, roles []string, allowSelf bool, requester *uuid.UUID, approvals []PromotionApproval) (int, []string) {
	allowed := map[string]bool{}
	for _, role := range roles {
		allowed[strings.ToLower(strings.TrimSpace(role))] = true
	}
	seen := map[string]bool{}
	names := []string{}
	for _, approval := range approvals {
		if strings.ToLower(strings.TrimSpace(approval.Decision)) != "approved" {
			continue
		}
		if !allowed[strings.ToLower(strings.TrimSpace(approval.ApproverRole))] {
			continue
		}
		if !allowSelf && requester != nil && approval.ApproverID != nil && *approval.ApproverID == *requester {
			continue
		}
		key := "name:" + strings.ToLower(strings.TrimSpace(approval.ApproverName))
		if approval.ApproverID != nil {
			key = "id:" + approval.ApproverID.String()
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		display := strings.TrimSpace(approval.ApproverName)
		if display == "" && approval.ApproverID != nil {
			display = approval.ApproverID.String()
		}
		names = append(names, display)
	}
	sort.Strings(names)
	return len(names), names
}

func diffStringSets(before, after []string) (added, removed []string) {
	beforeSet := map[string]bool{}
	for _, value := range before {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			beforeSet[trimmed] = true
		}
	}
	afterSet := map[string]bool{}
	for _, value := range after {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			afterSet[trimmed] = true
			if !beforeSet[trimmed] {
				added = append(added, trimmed)
			}
		}
	}
	for _, value := range before {
		if trimmed := strings.TrimSpace(value); trimmed != "" && !afterSet[trimmed] {
			removed = append(removed, trimmed)
		}
	}
	sort.Strings(added)
	sort.Strings(removed)
	if added == nil {
		added = []string{}
	}
	if removed == nil {
		removed = []string{}
	}
	return added, removed
}

func sameOptionalUUID(left, right *uuid.UUID) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return *left == *right
}

func computePromotionVersionDiff(current *Deployment, candidateVersion, candidateRevision string, candidateReleaseID *uuid.UUID, candidateImages []string) PromotionVersionDiff {
	diff := PromotionVersionDiff{
		FromVersion: "none", ToVersion: candidateVersion,
		FromRevision: "", ToRevision: candidateRevision,
		ImagesAdded: []string{}, ImagesRemoved: []string{},
	}
	currentImages := []string{}
	if current != nil {
		if strings.TrimSpace(current.Version) != "" {
			diff.FromVersion = current.Version
		}
		diff.FromRevision = current.ArgoRevision
		if diff.FromRevision == "" {
			diff.FromRevision = current.TargetRevision
		}
		currentImages = current.Images
		diff.ReleaseChanged = !sameOptionalUUID(current.ReleaseID, candidateReleaseID)
	} else {
		diff.ReleaseChanged = candidateReleaseID != nil
	}
	diff.ImagesAdded, diff.ImagesRemoved = diffStringSets(currentImages, candidateImages)
	switch {
	case current == nil:
		diff.Changed = true
	case candidateRevision != "" && current.ArgoRevision != "":
		diff.Changed = !revisionMatches(candidateRevision, current.ArgoRevision)
	case candidateVersion != "" && current.Version != "":
		diff.Changed = candidateVersion != current.Version
	default:
		diff.Changed = true
	}
	if diff.Changed {
		diff.Summary = fmt.Sprintf("%s (%s) -> %s (%s)",
			diff.FromVersion, shortRevisionOrNone(diff.FromRevision), diff.ToVersion, shortRevisionOrNone(diff.ToRevision))
	} else {
		diff.Summary = fmt.Sprintf("No change: %s is already deployed", diff.ToVersion)
	}
	return diff
}

func shortRevisionOrNone(revision string) string {
	if strings.TrimSpace(revision) == "" {
		return "none"
	}
	return shortenRevision(revision)
}

func buildLabel(build *Build) string {
	if build == nil {
		return "none"
	}
	if strings.TrimSpace(build.Number) != "" {
		return "build #" + strings.TrimSpace(build.Number)
	}
	if revision := shortenRevision(build.CommitSHA); revision != "" {
		return "build " + revision
	}
	return "build " + build.ID.String()[:8]
}

type promotionPolicyInput struct {
	TargetEnvironment Environment
	Current           *Deployment
	Build             *Build
	ReleaseID         *uuid.UUID
	ReleaseLabel      string
	Diff              PromotionVersionDiff
	RequiredApprovals int
	ApproverRoles     []string
	AllowSelfApproval bool
	RequestedBy       *uuid.UUID
	Approvals         []PromotionApproval
	ActiveFreeze      []FreezeWindow
	FreezeException   *PromotionFreezeException
}

// evaluatePromotionChecks builds the stored policy-check snapshot. It returns
// the checks, whether a freeze window currently blocks the promotion, and the
// ids of the active freeze windows.
func evaluatePromotionChecks(in promotionPolicyInput) ([]PromotionPolicyCheck, bool, []string) {
	checks := make([]PromotionPolicyCheck, 0, 5)
	buildReady := in.Build != nil && strings.EqualFold(strings.TrimSpace(in.Build.Status), "success")
	buildDetail := "No candidate build is selected"
	if in.Build != nil {
		buildDetail = fmt.Sprintf("%s is %s", buildLabel(in.Build), firstNonEmptyText(in.Build.Status, "unknown"))
	}
	checks = append(checks, PromotionPolicyCheck{
		Key: "build_ready", Label: "Candidate build", Passed: buildReady, Blocking: true, Detail: buildDetail,
	})
	checks = append(checks, PromotionPolicyCheck{
		Key: "version_change", Label: "Version change", Passed: in.Diff.Changed, Blocking: true, Detail: in.Diff.Summary,
	})

	releasePassed := in.TargetEnvironment.Type != "production" || in.ReleaseID != nil
	releaseDetail := "No release attached (optional for non-production)"
	if in.ReleaseID != nil {
		releaseDetail = firstNonEmptyText(in.ReleaseLabel, "Release attached")
	} else if in.TargetEnvironment.Type == "production" {
		releaseDetail = "A production promotion requires an attached release"
	}
	checks = append(checks, PromotionPolicyCheck{
		Key: "release_context", Label: "Release context", Passed: releasePassed,
		Blocking: in.TargetEnvironment.Type == "production", Detail: releaseDetail,
	})

	freezeIDs := freezeWindowIDs(in.ActiveFreeze)
	freezePassed := true
	freezeDetail := "No active freeze window"
	if len(in.ActiveFreeze) > 0 {
		freezePassed = freezeExceptionCovers(in.FreezeException, in.ActiveFreeze)
		if freezePassed {
			freezeDetail = fmt.Sprintf("Audited freeze exception granted by %s covers %d active window(s)",
				firstNonEmptyText(in.FreezeException.GrantedByName, "an approver"), len(in.ActiveFreeze))
		} else {
			names := make([]string, 0, len(in.ActiveFreeze))
			for _, window := range in.ActiveFreeze {
				label := window.Name
				if strings.TrimSpace(window.Reason) != "" {
					label += " (" + window.Reason + ")"
				}
				names = append(names, label)
			}
			freezeDetail = "Blocked by freeze window: " + strings.Join(names, ", ")
		}
	}
	checks = append(checks, PromotionPolicyCheck{
		Key: "freeze_window", Label: "Freeze windows", Passed: freezePassed, Blocking: true, Detail: freezeDetail,
	})

	valid, names := validApprovalCount(in.RequiredApprovals, in.ApproverRoles, in.AllowSelfApproval, in.RequestedBy, in.Approvals)
	approvalPassed := valid >= in.RequiredApprovals
	approvalDetail := "No approvals required"
	if in.RequiredApprovals > 0 {
		if approvalPassed {
			approvalDetail = fmt.Sprintf("%d of %d required approvals satisfied (%s)",
				valid, in.RequiredApprovals, strings.Join(names, ", "))
		} else {
			approvalDetail = fmt.Sprintf("%d of %d required approvals from %s",
				valid, in.RequiredApprovals, strings.Join(in.ApproverRoles, ", "))
			if !in.AllowSelfApproval && in.RequestedBy != nil {
				approvalDetail += "; self-approval is not counted"
			}
		}
	}
	checks = append(checks, PromotionPolicyCheck{
		Key: "approval_quorum", Label: "Approval quorum", Passed: approvalPassed, Blocking: true, Detail: approvalDetail,
	})

	freezeBlocked := !freezePassed && len(in.ActiveFreeze) > 0
	return checks, freezeBlocked, freezeIDs
}

// computeRollbackImpact describes exactly what changes when the environment
// moves from the current deployment back to the target revision.
func computeRollbackImpact(current, target Deployment, env Environment) RollbackImpact {
	imagesAdded, imagesRemoved := diffStringSets(current.Images, target.Images)
	impact := RollbackImpact{
		EnvironmentID: env.ID, EnvironmentName: env.Name, EnvironmentType: env.Type,
		CurrentDeploymentID: current.ID, CurrentVersion: current.Version,
		CurrentRevision: current.ArgoRevision, CurrentStatus: current.Status,
		CurrentHealth:      current.HealthStatus,
		TargetDeploymentID: target.ID, TargetVersion: target.Version,
		TargetRevision:   target.ArgoRevision,
		VersionChange:    fmt.Sprintf("%s -> %s", firstNonEmptyText(current.Version, "unknown"), firstNonEmptyText(target.Version, "unknown")),
		ReleaseChanged:   !sameOptionalUUID(current.ReleaseID, target.ReleaseID),
		CurrentReleaseID: current.ReleaseID, TargetReleaseID: target.ReleaseID,
		ImagesAdded: imagesAdded, ImagesRemoved: imagesRemoved,
	}
	impact.Summary = fmt.Sprintf("Roll back %s from %s (%s) to %s (%s); Argo CD must reconcile revision %s",
		env.Name, firstNonEmptyText(current.Version, "unknown"), shortRevisionOrNone(current.ArgoRevision),
		firstNonEmptyText(target.Version, "unknown"), shortRevisionOrNone(target.ArgoRevision),
		firstNonEmptyText(shortRevisionOrNone(target.ArgoRevision), "unknown"))
	return impact
}
