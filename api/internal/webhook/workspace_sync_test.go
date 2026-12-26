package webhook

import (
	"encoding/json"
	"testing"
	"time"

	"spm-platform/api/internal/cdengine"
)

func TestNormalizeBuildStatus(t *testing.T) {
	tests := []struct {
		status     string
		conclusion string
		want       string
	}{
		{"queued", "", "queued"},
		{"in_progress", "", "running"},
		{"completed", "success", "success"},
		{"completed", "failure", "failure"},
		{"completed", "timed_out", "timed_out"},
		{"completed", "cancelled", "cancelled"},
		{"FAILED", "", "failure"},
		{"completed", "", ""},
		{"unknown", "", ""},
	}
	for _, test := range tests {
		if got := normalizeBuildStatus(test.status, test.conclusion); got != test.want {
			t.Errorf("normalizeBuildStatus(%q, %q) = %q, want %q", test.status, test.conclusion, got, test.want)
		}
	}
}

func TestMapArgoStatus(t *testing.T) {
	tests := []struct {
		sync, health           string
		wantStatus, wantHealth string
	}{
		{"Synced", "Healthy", "healthy", "healthy"},
		{"Synced", "Degraded", "degraded", "degraded"},
		{"Synced", "Progressing", "deploying", "unknown"},
		{"OutOfSync", "Healthy", "degraded", "degraded"},
		{"OutOfSync", "Unknown", "degraded", "degraded"},
		{"Synced", "Unknown", "verifying", "unknown"},
		{"Synced", "Missing", "degraded", "unhealthy"},
		{"OutOfSync", "Missing", "degraded", "unhealthy"},
		{"", "Missing", "degraded", "unhealthy"},
	}
	for _, test := range tests {
		status, health := mapArgoStatus(test.sync, test.health)
		if status != test.wantStatus || health != test.wantHealth {
			t.Errorf("mapArgoStatus(%q, %q) = (%q, %q), want (%q, %q)",
				test.sync, test.health, status, health, test.wantStatus, test.wantHealth)
		}
	}
}

func TestNormalizeArgoSyncStatus(t *testing.T) {
	tests := map[string]string{
		"Synced":      "synced",
		" synced ":    "synced",
		"OutOfSync":   "out_of_sync",
		"out_of_sync": "out_of_sync",
		"Unknown":     "unknown",
		"":            "unknown",
		"Progressing": "unknown",
	}
	for raw, want := range tests {
		if got := normalizeArgoSyncStatus(raw); got != want {
			t.Errorf("normalizeArgoSyncStatus(%q) = %q, want %q", raw, got, want)
		}
	}
}

func TestArgoDriftResourcesKeepsOnlyDriftAndDegraded(t *testing.T) {
	resource := func(kind, syncState, healthState string) cdengine.ArgoResource {
		r := cdengine.ArgoResource{Kind: kind, Status: syncState}
		r.Health.Status = healthState
		return r
	}
	resources := []cdengine.ArgoResource{
		resource("ConfigMap", "Synced", "Healthy"),
		resource("Deployment", "OutOfSync", "Healthy"),
		resource("Service", "Synced", "Degraded"),
		resource("Secret", "Synced", ""),
	}
	drift := argoDriftResources(resources)
	if len(drift) != 2 {
		t.Fatalf("argoDriftResources() returned %d resources, want 2", len(drift))
	}
	if drift[0].Kind != "Deployment" || drift[1].Kind != "Service" {
		t.Fatalf("argoDriftResources() = %#v", drift)
	}
}

func TestArgoDriftResourcesIsBounded(t *testing.T) {
	resources := make([]cdengine.ArgoResource, 0, 60)
	for i := 0; i < 60; i++ {
		resource := cdengine.ArgoResource{Kind: "ConfigMap", Status: "OutOfSync"}
		resource.Health.Status = "Degraded"
		resources = append(resources, resource)
	}
	if got := len(argoDriftResources(resources)); got != 50 {
		t.Fatalf("argoDriftResources() kept %d resources, want 50", got)
	}
}

func TestArgoEvidenceDetailsCarriesRevisionAndManifest(t *testing.T) {
	resource := cdengine.ArgoResource{Kind: "Deployment", Namespace: "prod", Name: "api", Status: "OutOfSync"}
	resource.Health.Status = "Degraded"
	details := argoEvidenceDetails(argoSyncInput{
		SyncStatus:     "OutOfSync",
		HealthStatus:   "Degraded",
		TargetRevision: "main",
		RepoURL:        "http://gitea/spm/api.git",
		Path:           "deploy",
		Images:         []string{"api:abc123", "api:abc123", ""},
		HealthMessage:  "deployment has 0/2 replicas",
		Resources:      []cdengine.ArgoResource{resource},
		ObservedVia:    "argocd-api",
		Details:        map[string]interface{}{"source": "argocd-api"},
	}, "abcdef123456")

	if details["provider_sync_status"] != "OutOfSync" {
		t.Fatalf("provider sync evidence = %v", details["provider_sync_status"])
	}
	if details["target_revision"] != "main" || details["source_path"] != "deploy" {
		t.Fatalf("manifest evidence = %#v", details)
	}
	images, ok := details["images"].([]string)
	if !ok || len(images) != 1 || images[0] != "api:abc123" {
		t.Fatalf("images = %#v, want deduplicated list", details["images"])
	}
	if details["commit_sha"] != "abcdef123456" {
		t.Fatalf("commit evidence = %v", details["commit_sha"])
	}
	drift, ok := details["drift_resources"].([]cdengine.ArgoResource)
	if !ok || len(drift) != 1 {
		t.Fatalf("drift evidence = %#v", details["drift_resources"])
	}
}

func TestPayloadHelpers(t *testing.T) {
	payload := map[string]interface{}{
		"repository": map[string]interface{}{"full_name": "spm/atlas"},
		"pull_request": map[string]interface{}{
			"number": float64(42),
			"head":   map[string]interface{}{"ref": "feature/ATL-7-checkout"},
		},
	}
	if got := getString(payload, "repository", "full_name"); got != "spm/atlas" {
		t.Fatalf("getString() = %q", got)
	}
	pullRequest, _ := payload["pull_request"].(map[string]interface{})
	if got := firstInt(pullRequest, "number"); got != 42 {
		t.Fatalf("firstInt() = %d", got)
	}
	if got := getString(payload, "pull_request", "head", "ref"); got != "feature/ATL-7-checkout" {
		t.Fatalf("nested getString() = %q", got)
	}
	if got := getString(payload, "missing", "value"); got != "" {
		t.Fatalf("missing getString() = %q", got)
	}
}

func TestPullRequestSyncInputCarriesProjection(t *testing.T) {
	body := `{
		"action":"closed",
		"pull_request":{
			"number":7,"title":"Ship checks","body":"details","state":"closed",
			"draft":false,"merged":true,"mergeable":false,"merge_commit_sha":"merge123",
			"html_url":"https://gitea.example/spm/atlas/pulls/7",
			"labels":[{"id":3,"name":"bug","color":"ff0000","description":"defect"}],
			"requested_reviewers":[{"login":"grace"},{"login":" "},{"login":"linus"}],
			"requested_reviewers_teams":[{"name":"platform"},{"name":" "},{"name":"Platform"}],
			"head":{"ref":"feature/ATL-7-checks","sha":"head123"},
			"base":{"ref":"main","sha":"base123"},
			"created_at":"2026-12-01T10:00:00Z","closed_at":"2026-12-02T11:30:00Z",
			"merged_at":"2026-12-02T12:00:00Z","merged_by":{"login":"maintainer"},
			"additions":42,"deletions":7,"changed_files":5,"comments":3,
			"user":{"login":"ada"}
		}
	}`
	var payload PullRequestPayload
	if err := json.Unmarshal([]byte(body), &payload); err != nil {
		t.Fatalf("unmarshal pull_request payload: %v", err)
	}
	updatedAt := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	in := pullRequestSyncInput(payload, updatedAt)
	if in.Number != 7 || in.Title != "Ship checks" || in.Author != "ada" || in.State != "closed" {
		t.Fatalf("basic mapping = %#v", in)
	}
	if !in.Merged || in.MergeSHA != "merge123" || in.HeadSHA != "head123" || in.BaseSHA != "base123" {
		t.Fatalf("revision mapping = %#v", in)
	}
	if in.HTMLURL != "https://gitea.example/spm/atlas/pulls/7" || in.MergedBy != "maintainer" {
		t.Fatalf("provider metadata mapping = %#v", in)
	}
	if in.CreatedAt.IsZero() || in.ClosedAt == nil || in.MergedAt == nil || !in.MergedAt.Equal(updatedAt) {
		t.Fatalf("timestamp mapping = %#v", in)
	}
	if in.Additions == nil || *in.Additions != 42 || in.Deletions == nil || *in.Deletions != 7 ||
		in.ChangedFiles == nil || *in.ChangedFiles != 5 || in.Comments == nil || *in.Comments != 3 {
		t.Fatalf("stats mapping = %#v", in)
	}
	if in.Draft == nil || *in.Draft || in.Mergeable == nil || *in.Mergeable {
		t.Fatalf("boolean mapping = %#v", in)
	}
	var labels []prSyncLabel
	if err := json.Unmarshal(in.LabelsJSON, &labels); err != nil || len(labels) != 1 || labels[0].Name != "bug" {
		t.Fatalf("labels = %s (%v)", in.LabelsJSON, err)
	}
	var reviewers []string
	if err := json.Unmarshal(in.RequestedReviewersJSON, &reviewers); err != nil ||
		len(reviewers) != 2 || reviewers[0] != "grace" || reviewers[1] != "linus" {
		t.Fatalf("reviewers = %s (%v)", in.RequestedReviewersJSON, err)
	}
	var teams []string
	if err := json.Unmarshal(in.RequestedReviewerTeamsJSON, &teams); err != nil ||
		len(teams) != 1 || teams[0] != "platform" {
		t.Fatalf("reviewer teams = %s (%v)", in.RequestedReviewerTeamsJSON, err)
	}
}

func TestMapWebhookReviewState(t *testing.T) {
	tests := []struct {
		state     string
		dismissed bool
		want      string
	}{
		{"approved", false, "approved"},
		{"APPROVED", false, "approved"},
		{"rejected", false, "changes_requested"},
		{"REQUEST_CHANGES", false, "changes_requested"},
		{"requested_changes", false, "changes_requested"},
		{"commented", false, "commented"},
		{"COMMENT", false, "commented"},
		{"dismissed", false, "dismissed"},
		{"approved", true, "dismissed"},
		{"pending", false, ""},
		{"unknown", false, ""},
	}
	for _, test := range tests {
		if got := mapWebhookReviewState(test.state, test.dismissed); got != test.want {
			t.Errorf("mapWebhookReviewState(%q, %v) = %q, want %q",
				test.state, test.dismissed, got, test.want)
		}
	}
}

func TestPullRequestProjectionStatus(t *testing.T) {
	draft := true
	notDraft := false
	cases := []struct {
		state  string
		merged bool
		draft  *bool
		want   string
	}{
		{"open", false, nil, "open"},
		{"open", false, &draft, "draft"},
		{"draft", false, nil, "draft"},
		{"closed", true, &notDraft, "merged"},
		{"closed", false, &draft, "closed"},
		{"", false, nil, ""},
	}
	for _, tc := range cases {
		if got := pullRequestProjectionStatus(tc.state, tc.merged, tc.draft); got != tc.want {
			t.Errorf("pullRequestProjectionStatus(%q, %v, %v) = %q, want %q",
				tc.state, tc.merged, tc.draft, got, tc.want)
		}
	}
}

func TestSettlementOutcomeReportsTerminalState(t *testing.T) {
	observedAt := time.Date(2026, 12, 26, 20, 0, 0, 0, time.UTC)
	if got := argoOperationTerminalStatus("healthy", "healthy"); got != "completed" {
		t.Fatalf("argoOperationTerminalStatus(healthy, healthy) = %q, want completed", got)
	}
	if got := argoOperationTerminalStatus("degraded", "degraded"); got != "failed" {
		t.Fatalf("argoOperationTerminalStatus(degraded, degraded) = %q, want failed", got)
	}
	if got := argoOperationTerminalStatus("deploying", "unknown"); got != "" {
		t.Fatalf("argoOperationTerminalStatus(deploying, unknown) = %q, want empty", got)
	}
	cases := []struct {
		kind, terminal, status, health, message, want string
	}{
		{"promotion", "completed", "healthy", "healthy", "", "Promotion completed: Argo CD observed v1 healthy/synced in Staging"},
		{"promotion", "", "deploying", "unknown", "", "Promotion executing: Argo CD observed v1 as deploying/unknown in Staging"},
		{"promotion", "failed", "degraded", "degraded", "crash", "Promotion failed: Argo CD observed v1 as degraded/degraded in Staging"},
		{"deployment_rollback", "completed", "healthy", "healthy", "", "Rollback completed: Argo CD observed v1 healthy/synced in Staging"},
		{"deployment_rollback", "failed", "degraded", "degraded", "crash", "Rollback failed: Argo CD observed v1 as degraded/degraded in Staging"},
	}
	for _, tc := range cases {
		got := settlementOutcome(tc.kind, "v1", "Staging", tc.terminal, tc.status, tc.health, tc.message, observedAt)
		if len(got) < len(tc.want) || got[:len(tc.want)] != tc.want {
			t.Errorf("settlementOutcome(%q, %q) = %q, want prefix %q", tc.kind, tc.terminal, got, tc.want)
		}
	}
}
