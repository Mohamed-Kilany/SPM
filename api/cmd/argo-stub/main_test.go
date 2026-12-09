package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
)

const testApplication = `{
  "apiVersion": "argoproj.io/v1alpha1",
  "kind": "Application",
  "metadata": {
    "name": "atlas",
    "namespace": "argocd",
    "labels": {"spm.io/environment": "production"}
  },
  "spec": {
    "project": "default",
    "source": {
      "repoURL": "http://gitea:3000/spm/atlas.git",
      "targetRevision": "main",
      "path": "deploy"
    },
    "destination": {"server": "https://kubernetes.default.svc", "namespace": "spm-atlas"}
  }
}`

var revisionPattern = regexp.MustCompile(`^[0-9a-f]{40}$`)

func do(t *testing.T, handler http.Handler, method, target, body string) *httptest.ResponseRecorder {
	t.Helper()
	var reader *strings.Reader
	if body == "" {
		reader = strings.NewReader("")
	} else {
		reader = strings.NewReader(body)
	}
	request := httptest.NewRequest(method, target, reader)
	request.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	return recorder
}

func decodeApplication(t *testing.T, recorder *httptest.ResponseRecorder) application {
	t.Helper()
	var app application
	if err := json.Unmarshal(recorder.Body.Bytes(), &app); err != nil {
		t.Fatalf("decode application: %v (body %s)", err, recorder.Body.String())
	}
	return app
}

func TestHealthz(t *testing.T) {
	recorder := do(t, newHandler(), http.MethodGet, "/healthz", "")
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", recorder.Code)
	}
	if strings.TrimSpace(recorder.Body.String()) != "ok" {
		t.Fatalf("body = %q, want ok", recorder.Body.String())
	}
}

func TestVersion(t *testing.T) {
	recorder := do(t, newHandler(), http.MethodGet, "/api/version", "")
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", recorder.Code)
	}
	var payload map[string]string
	if err := json.Unmarshal(recorder.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode version: %v", err)
	}
	if payload["Version"] == "" {
		t.Fatalf("version payload missing Version: %s", recorder.Body.String())
	}
}

func TestUpsertEnrichesApplication(t *testing.T) {
	handler := newHandler()
	recorder := do(t, handler, http.MethodPost, "/api/v1/applications?upsert=true", testApplication)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}
	app := decodeApplication(t, recorder)

	if app.Status.Sync.Status != "Synced" {
		t.Errorf("sync status = %q, want Synced", app.Status.Sync.Status)
	}
	if app.Status.Health.Status != "Healthy" {
		t.Errorf("health status = %q, want Healthy", app.Status.Health.Status)
	}
	if app.Status.OperationState.Phase != "Succeeded" {
		t.Errorf("operation phase = %q, want Succeeded", app.Status.OperationState.Phase)
	}
	if !revisionPattern.MatchString(app.Status.Sync.Revision) {
		t.Errorf("revision = %q, want 40 lowercase hex characters", app.Status.Sync.Revision)
	}
	if app.Status.OperationState.SyncResult.Revision != app.Status.Sync.Revision {
		t.Errorf("syncResult revision = %q, want %q", app.Status.OperationState.SyncResult.Revision, app.Status.Sync.Revision)
	}
	if app.Metadata.Labels["spm.io/environment"] != "production" {
		t.Errorf("labels were not preserved: %#v", app.Metadata.Labels)
	}
	if !strings.Contains(string(app.Spec), `"path":"deploy"`) {
		t.Errorf("spec was not preserved: %s", app.Spec)
	}
	if app.Status.Summary.Images == nil {
		t.Errorf("summary.images should be an empty array, not null")
	}
}

func TestUpsertResolvesPinnedRevision(t *testing.T) {
	const pinned = "e8a01e1ec7392185770a668e231a6b3dcbc07f2b"
	body := strings.Replace(testApplication, `"targetRevision": "main"`, `"targetRevision": "`+pinned+`"`, 1)
	app := decodeApplication(t, do(t, newHandler(), http.MethodPost, "/api/v1/applications?upsert=true", body))
	if app.Status.Sync.Revision != pinned {
		t.Fatalf("revision = %q, want the pinned commit %q", app.Status.Sync.Revision, pinned)
	}
	if app.Status.OperationState.SyncResult.Revision != pinned {
		t.Fatalf("syncResult revision = %q, want %q", app.Status.OperationState.SyncResult.Revision, pinned)
	}
}

func TestUpsertIsIdempotentAndDeterministic(t *testing.T) {
	handler := newHandler()
	first := decodeApplication(t, do(t, handler, http.MethodPost, "/api/v1/applications?upsert=true", testApplication))
	second := decodeApplication(t, do(t, handler, http.MethodPost, "/api/v1/applications?upsert=true", testApplication))
	if first.Status.Sync.Revision != second.Status.Sync.Revision {
		t.Fatalf("revision changed between upserts: %q != %q", first.Status.Sync.Revision, second.Status.Sync.Revision)
	}
	if first.Status.Sync.Revision != revisionFor("atlas") {
		t.Fatalf("revision = %q, want revisionFor(atlas)", first.Status.Sync.Revision)
	}

	recorder := do(t, handler, http.MethodGet, "/api/v1/applications/atlas", "")
	if recorder.Code != http.StatusOK {
		t.Fatalf("GET status = %d, want 200", recorder.Code)
	}
	stored := decodeApplication(t, recorder)
	if stored.Status.Sync.Revision != first.Status.Sync.Revision {
		t.Fatalf("stored revision = %q, want %q", stored.Status.Sync.Revision, first.Status.Sync.Revision)
	}
}

func TestListApplicationsIsSorted(t *testing.T) {
	handler := newHandler()
	do(t, handler, http.MethodPost, "/api/v1/applications?upsert=true", testApplication)
	do(t, handler, http.MethodPost, "/api/v1/applications?upsert=true",
		strings.Replace(testApplication, `"atlas"`, `"bravo"`, 1))

	recorder := do(t, handler, http.MethodGet, "/api/v1/applications", "")
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", recorder.Code)
	}
	var payload struct {
		Items []application `json:"items"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if len(payload.Items) != 2 {
		t.Fatalf("items = %d, want 2", len(payload.Items))
	}
	if payload.Items[0].Metadata.Name != "atlas" || payload.Items[1].Metadata.Name != "bravo" {
		t.Fatalf("items not sorted: %q, %q", payload.Items[0].Metadata.Name, payload.Items[1].Metadata.Name)
	}
}

func TestListApplicationsEmptyIsArray(t *testing.T) {
	recorder := do(t, newHandler(), http.MethodGet, "/api/v1/applications", "")
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", recorder.Code)
	}
	if strings.TrimSpace(recorder.Body.String()) != `{"items":[]}` {
		t.Fatalf("body = %s, want an empty items array", recorder.Body.String())
	}
}

func TestGetUnknownApplication(t *testing.T) {
	recorder := do(t, newHandler(), http.MethodGet, "/api/v1/applications/missing", "")
	if recorder.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", recorder.Code)
	}
}

func TestStatusOverrideSimulatesDriftAndRecovery(t *testing.T) {
	handler := newHandler()
	created := decodeApplication(t, do(t, handler, http.MethodPost, "/api/v1/applications?upsert=true", testApplication))

	drift := `{
	  "sync": {"status": "OutOfSync"},
	  "health": {"status": "Degraded", "message": "ConfigMap checksum mismatch"},
	  "operationState": {"phase": "Failed", "message": "one resource is out of sync"},
	  "summary": {"images": ["spm/api:abc1234"]},
	  "resources": [{"kind": "ConfigMap", "namespace": "spm-atlas", "name": "checkout-config",
	    "status": "OutOfSync", "health": {"status": "Degraded", "message": "checksum mismatch"}}]
	}`
	recorder := do(t, handler, http.MethodPost, "/api/v1/applications/atlas/status", drift)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status override = %d, want 200 (body %s)", recorder.Code, recorder.Body.String())
	}
	app := decodeApplication(t, recorder)
	if app.Status.Sync.Status != "OutOfSync" || app.Status.Health.Status != "Degraded" {
		t.Fatalf("status = %s/%s, want OutOfSync/Degraded", app.Status.Sync.Status, app.Status.Health.Status)
	}
	if app.Status.Sync.Revision != created.Status.Sync.Revision {
		t.Fatalf("revision = %q, want the stored revision %q", app.Status.Sync.Revision, created.Status.Sync.Revision)
	}
	if len(app.Status.Resources) != 1 || app.Status.Resources[0].Kind != "ConfigMap" {
		t.Fatalf("resources = %#v, want one ConfigMap drift resource", app.Status.Resources)
	}

	recovered := `{
	  "sync": {"status": "Synced"},
	  "health": {"status": "Healthy", "message": "all resources healthy"},
	  "operationState": {"phase": "Succeeded", "message": "synced"},
	  "resources": []
	}`
	app = decodeApplication(t, do(t, handler, http.MethodPost, "/api/v1/applications/atlas/status", recovered))
	if app.Status.Sync.Status != "Synced" || app.Status.Health.Status != "Healthy" {
		t.Fatalf("recovered status = %s/%s, want Synced/Healthy", app.Status.Sync.Status, app.Status.Health.Status)
	}
	if len(app.Status.Resources) != 0 {
		t.Fatalf("recovered resources = %#v, want none", app.Status.Resources)
	}
}

func TestStatusOverrideUnknownApplication(t *testing.T) {
	recorder := do(t, newHandler(), http.MethodPost, "/api/v1/applications/missing/status", `{"sync":{"status":"OutOfSync"}}`)
	if recorder.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", recorder.Code)
	}
}

func TestStatusOverrideRejectsInvalidJSON(t *testing.T) {
	handler := newHandler()
	do(t, handler, http.MethodPost, "/api/v1/applications?upsert=true", testApplication)
	recorder := do(t, handler, http.MethodPost, "/api/v1/applications/atlas/status", `{"sync":`)
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", recorder.Code)
	}
}

func TestUpsertRequiresName(t *testing.T) {
	recorder := do(t, newHandler(), http.MethodPost, "/api/v1/applications?upsert=true", `{"metadata":{}}`)
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", recorder.Code)
	}
}

func TestUpsertRejectsInvalidJSON(t *testing.T) {
	recorder := do(t, newHandler(), http.MethodPost, "/api/v1/applications?upsert=true", `{"metadata":`)
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", recorder.Code)
	}
}
