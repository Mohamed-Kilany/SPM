package workspace

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestNormalizeApproverRoles(t *testing.T) {
	roles, err := normalizeApproverRoles(nil)
	if err != nil || strings.Join(roles, ",") != "owner,maintainer" {
		t.Fatalf("default roles = %v, err = %v", roles, err)
	}
	roles, err = normalizeApproverRoles([]string{" Maintainer ", "owner", "maintainer", "DEVELOPER"})
	if err != nil || strings.Join(roles, ",") != "maintainer,owner,developer" {
		t.Fatalf("normalized roles = %v, err = %v", roles, err)
	}
	if _, err := normalizeApproverRoles([]string{"owner", "intern"}); err == nil {
		t.Fatal("unknown role should be rejected")
	}
}

func TestRevisionMatches(t *testing.T) {
	full := "0123456789abcdef0123456789abcdef01234567"
	cases := []struct {
		candidate, observed string
		want                bool
	}{
		{full, full, true},
		{full, "0123456", true},
		{"0123456789ab", full, true},
		{full, "fedcba9", false},
		{"", full, false},
		{full, "", false},
	}
	for _, tc := range cases {
		if got := revisionMatches(tc.candidate, tc.observed); got != tc.want {
			t.Errorf("revisionMatches(%q, %q) = %v, want %v", tc.candidate, tc.observed, got, tc.want)
		}
	}
}

func TestActiveFreezeWindows(t *testing.T) {
	envID := uuid.New()
	otherEnv := uuid.New()
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	activeProjectWide := FreezeWindow{
		ID: uuid.New(), Name: "Code freeze", StartsAt: now.Add(-time.Hour), EndsAt: now.Add(time.Hour),
	}
	activeEnv := FreezeWindow{
		ID: uuid.New(), Name: "Prod freeze", EnvironmentID: &envID,
		StartsAt: now, EndsAt: now.Add(2 * time.Hour),
	}
	other := FreezeWindow{
		ID: uuid.New(), Name: "Staging freeze", EnvironmentID: &otherEnv,
		StartsAt: now.Add(-time.Hour), EndsAt: now.Add(time.Hour),
	}
	ended := FreezeWindow{
		ID: uuid.New(), Name: "Ended", StartsAt: now.Add(-2 * time.Hour), EndsAt: now,
	}
	future := FreezeWindow{
		ID: uuid.New(), Name: "Future", StartsAt: now.Add(time.Minute), EndsAt: now.Add(time.Hour),
	}
	active := activeFreezeWindows([]FreezeWindow{activeProjectWide, activeEnv, other, ended, future}, envID, now)
	if len(active) != 2 {
		t.Fatalf("active freeze windows = %d, want 2 (%+v)", len(active), active)
	}
	if active[0].ID != activeProjectWide.ID || active[1].ID != activeEnv.ID {
		t.Fatalf("unexpected active windows: %+v", active)
	}
}

func TestFreezeExceptionCovers(t *testing.T) {
	first := FreezeWindow{ID: uuid.New(), Name: "one"}
	second := FreezeWindow{ID: uuid.New(), Name: "two"}
	exception := &PromotionFreezeException{ID: uuid.New(), WindowIDs: []string{first.ID.String()}}
	if freezeExceptionCovers(nil, []FreezeWindow{first}) {
		t.Fatal("nil exception must not cover an active freeze")
	}
	if !freezeExceptionCovers(exception, []FreezeWindow{first}) {
		t.Fatal("exception should cover the window it names")
	}
	if freezeExceptionCovers(exception, []FreezeWindow{first, second}) {
		t.Fatal("exception must not cover a window it does not name")
	}
}

func TestValidApprovalCountRolesQuorumAndSelfApproval(t *testing.T) {
	requester := uuid.New()
	alice := uuid.New()
	bob := uuid.New()
	carol := uuid.New()
	approvals := []PromotionApproval{
		{ApproverID: &requester, ApproverName: "Requester", ApproverRole: "owner", Decision: "approved"},
		{ApproverID: &alice, ApproverName: "Alice", ApproverRole: "maintainer", Decision: "approved"},
		{ApproverID: &alice, ApproverName: "Alice", ApproverRole: "maintainer", Decision: "approved"},
		{ApproverID: &bob, ApproverName: "Bob", ApproverRole: "developer", Decision: "approved"},
		{ApproverID: &carol, ApproverName: "Carol", ApproverRole: "owner", Decision: "rejected"},
	}
	roles := []string{"owner", "maintainer"}
	valid, names := validApprovalCount(2, roles, false, &requester, approvals)
	if valid != 1 || len(names) != 1 || names[0] != "Alice" {
		t.Fatalf("valid approvals = %d %v, want 1 [Alice] (self, duplicate, wrong role and rejection ignored)", valid, names)
	}
	valid, names = validApprovalCount(2, roles, true, &requester, approvals)
	if valid != 2 || len(names) != 2 || !strings.Contains(strings.Join(names, ","), "Requester") || !strings.Contains(strings.Join(names, ","), "Alice") {
		t.Fatalf("self-approval allowed approvals = %d %v", valid, names)
	}
	valid, _ = validApprovalCount(2, append(roles, "developer"), false, &requester, approvals)
	if valid != 2 {
		t.Fatalf("developer role approval should count when allowed, got %d", valid)
	}
}

func TestEvaluatePromotionChecksBlocksFreezeAndReportsPolicy(t *testing.T) {
	requester := uuid.New()
	approver := uuid.New()
	env := Environment{ID: uuid.New(), Name: "Production", Type: "production"}
	build := &Build{ID: uuid.New(), Number: "42", CommitSHA: strings.Repeat("a", 40), Status: "success"}
	releaseID := uuid.New()
	diff := PromotionVersionDiff{Changed: true, FromVersion: "old", ToVersion: "new", Summary: "old -> new"}
	freeze := FreezeWindow{ID: uuid.New(), Name: "Holiday freeze", Reason: "no changes", StartsAt: time.Now().Add(-time.Hour), EndsAt: time.Now().Add(time.Hour)}
	input := promotionPolicyInput{
		TargetEnvironment: env, Build: build, ReleaseID: &releaseID, ReleaseLabel: "Release 1.0",
		Diff: diff, RequiredApprovals: 1, ApproverRoles: []string{"maintainer"},
		RequestedBy: &requester, ActiveFreeze: []FreezeWindow{freeze},
	}
	checks, blocked, ids := evaluatePromotionChecks(input)
	if !blocked || len(ids) != 1 || ids[0] != freeze.ID.String() {
		t.Fatalf("freeze should block promotion: blocked=%v ids=%v", blocked, ids)
	}
	if policyCheckPassed(checks, "freeze_window") {
		t.Fatal("freeze check should fail without an exception")
	}
	if policyCheckPassed(checks, "approval_quorum") {
		t.Fatal("quorum check should fail with no approval")
	}
	if !policyCheckPassed(checks, "build_ready") || !policyCheckPassed(checks, "release_context") || !policyCheckPassed(checks, "version_change") {
		t.Fatalf("expected other checks to pass: %+v", checks)
	}

	input.Approvals = []PromotionApproval{{ApproverID: &approver, ApproverName: "Approver", ApproverRole: "maintainer", Decision: "approved"}}
	input.FreezeException = &PromotionFreezeException{
		ID: uuid.New(), GrantedByName: "Owner", Reason: "incident fix",
		WindowIDs: []string{freeze.ID.String()},
	}
	checks, blocked, _ = evaluatePromotionChecks(input)
	if blocked || !policyCheckPassed(checks, "freeze_window") {
		t.Fatalf("audited exception should clear freeze block: %+v", checks)
	}
	if !policyCheckPassed(checks, "approval_quorum") {
		t.Fatalf("approval quorum should pass: %+v", checks)
	}
	if got := deliveryPromotionStatus("blocked", checks, blocked); got != "approved" {
		t.Fatalf("status after exception and quorum = %q, want approved", got)
	}

	input.Build = &Build{ID: uuid.New(), Number: "43", CommitSHA: strings.Repeat("b", 40), Status: "failure"}
	input.RequiredApprovals = 2
	checks, blocked, _ = evaluatePromotionChecks(input)
	if blocked || policyCheckPassed(checks, "build_ready") {
		t.Fatal("failed build should fail candidate build check")
	}
	if policyCheckPassed(checks, "approval_quorum") {
		t.Fatal("one approval should not satisfy quorum of two")
	}
}

func TestEvaluatePromotionChecksRequiresReleaseForProduction(t *testing.T) {
	env := Environment{ID: uuid.New(), Name: "Production", Type: "production"}
	build := &Build{ID: uuid.New(), Number: "1", CommitSHA: "abc1234", Status: "success"}
	checks, _, _ := evaluatePromotionChecks(promotionPolicyInput{
		TargetEnvironment: env, Build: build,
		Diff: PromotionVersionDiff{Changed: true, Summary: "none -> abc1234"},
	})
	if policyCheckPassed(checks, "release_context") {
		t.Fatal("production promotion without a release must fail release_context")
	}
	staging := Environment{ID: uuid.New(), Name: "Staging", Type: "staging"}
	checks, _, _ = evaluatePromotionChecks(promotionPolicyInput{
		TargetEnvironment: staging, Build: build,
		Diff: PromotionVersionDiff{Changed: true, Summary: "none -> abc1234"},
	})
	if !policyCheckPassed(checks, "release_context") {
		t.Fatal("non-production promotion does not require a release")
	}
}

func TestComputePromotionVersionDiff(t *testing.T) {
	releaseA, releaseB := uuid.New(), uuid.New()
	current := &Deployment{
		Version: "aaaaaaaaaaaa", ArgoRevision: strings.Repeat("a", 40),
		ReleaseID: &releaseA, Images: []string{"api:old", "worker:1"},
	}
	diff := computePromotionVersionDiff(current, "bbbbbbbbbbbb", strings.Repeat("b", 40), &releaseB,
		[]string{"api:new", "worker:1"})
	if !diff.Changed || !diff.ReleaseChanged {
		t.Fatalf("expected changed diff with release change: %+v", diff)
	}
	if got := strings.Join(diff.ImagesAdded, ","); got != "api:new" {
		t.Fatalf("images added = %q", got)
	}
	if got := strings.Join(diff.ImagesRemoved, ","); got != "api:old" {
		t.Fatalf("images removed = %q", got)
	}
	same := computePromotionVersionDiff(current, "aaaaaaaaaaaa", strings.Repeat("a", 40), &releaseA,
		[]string{"api:old", "worker:1"})
	if same.Changed {
		t.Fatalf("same revision should not be a change: %+v", same)
	}
	fresh := computePromotionVersionDiff(nil, "cccccccccccc", strings.Repeat("c", 40), nil, nil)
	if !fresh.Changed || fresh.FromVersion != "none" || fresh.ToVersion != "cccccccccccc" {
		t.Fatalf("fresh environment diff = %+v", fresh)
	}
}

func TestComputeRollbackImpact(t *testing.T) {
	env := Environment{ID: uuid.New(), Name: "Production", Type: "production"}
	releaseA, releaseB := uuid.New(), uuid.New()
	current := Deployment{
		ID: uuid.New(), Version: "bbbbbbbbbbbb", ArgoRevision: strings.Repeat("b", 40),
		Status: "degraded", HealthStatus: "degraded", ReleaseID: &releaseB,
		Images: []string{"api:v2", "web:v2"},
	}
	target := Deployment{
		ID: uuid.New(), Version: "aaaaaaaaaaaa", ArgoRevision: strings.Repeat("a", 40),
		Status: "healthy", HealthStatus: "healthy", ReleaseID: &releaseA,
		Images: []string{"api:v1", "web:v2"},
	}
	impact := computeRollbackImpact(current, target, env)
	if impact.EnvironmentName != "Production" || impact.VersionChange != "bbbbbbbbbbbb -> aaaaaaaaaaaa" {
		t.Fatalf("unexpected impact: %+v", impact)
	}
	if !impact.ReleaseChanged || strings.Join(impact.ImagesAdded, ",") != "api:v1" || strings.Join(impact.ImagesRemoved, ",") != "api:v2" {
		t.Fatalf("unexpected impact diff: %+v", impact)
	}
	if !strings.Contains(impact.Summary, "Argo CD") {
		t.Fatalf("summary should state the provider outcome dependency: %q", impact.Summary)
	}
}
