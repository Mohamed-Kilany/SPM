package webhook

import (
	"testing"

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
