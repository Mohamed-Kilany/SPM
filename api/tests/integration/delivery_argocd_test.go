//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"spm-platform/api/internal/cdengine"
	"spm-platform/api/internal/webhook"
)

// fakeArgoAPI is a mutable read-only Argo CD API double. It lets a test move
// an Application from Synced/Healthy to OutOfSync/Degraded and back without a
// Kubernetes control plane.
type fakeArgoAPI struct {
	mu     sync.Mutex
	body   []byte
	status int
}

func (f *fakeArgoAPI) set(body []byte, status int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.body = body
	f.status = status
}

func (f *fakeArgoAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/api/v1/applications" {
		http.NotFound(w, r)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	if f.status != 0 && f.status != http.StatusOK {
		w.WriteHeader(f.status)
		_, _ = w.Write([]byte(`{"error":"Argo CD unavailable"}`))
		return
	}
	_, _ = w.Write(f.body)
}

func insertDeliveryEnvironment(t *testing.T, pool *pgxpool.Pool, projectID uuid.UUID, name, kind string) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	require.NoError(t, pool.QueryRow(context.Background(), `
		INSERT INTO environments (project_id, name, type, position)
		VALUES ($1,$2,$3,1) RETURNING id`, projectID, name, kind).Scan(&id))
	return id
}

func insertDeliveryBuild(t *testing.T, pool *pgxpool.Pool, projectID, repoID uuid.UUID, sha string) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	require.NoError(t, pool.QueryRow(context.Background(), `
		INSERT INTO builds (project_id, repository_id, commit_sha, branch, provider, external_id, number,
			status, started_at, completed_at)
		VALUES ($1,$2,$3,'main','gitea-actions',$3,'1','success',NOW(),NOW()) RETURNING id`,
		projectID, repoID, sha).Scan(&id))
	return id
}

// argoAppFixture renders the read-only Argo CD list response SPM consumes.
func argoAppFixture(appName, repoName, environment, syncStatus, healthStatus, revision, targetRevision,
	healthMessage string, images []string, resources []map[string]any) []byte {
	if images == nil {
		images = []string{}
	}
	if resources == nil {
		resources = []map[string]any{}
	}
	app := map[string]any{
		"metadata": map[string]any{
			"name": appName, "namespace": "argocd",
			"labels": map[string]string{"spm.io/environment": environment},
		},
		"spec": map[string]any{
			"project": "default",
			"source": map[string]any{
				"repoURL": "http://gitea:3000/spm/" + repoName + ".git", "path": "deploy",
				"targetRevision": targetRevision,
			},
			"destination": map[string]any{
				"server": "https://kubernetes.default.svc", "namespace": "spm-" + repoName,
			},
		},
		"status": map[string]any{
			"sync":   map[string]any{"status": syncStatus, "revision": revision},
			"health": map[string]any{"status": healthStatus, "message": healthMessage},
			"operationState": map[string]any{
				"phase": "Succeeded", "message": "reconciled",
				"startedAt": "2026-12-09T10:00:00Z", "finishedAt": "2026-12-09T10:01:00Z",
				"syncResult": map[string]any{"revision": revision},
			},
			"summary":   map[string]any{"images": images},
			"resources": resources,
		},
	}
	body, _ := json.Marshal(map[string]any{"items": []any{app}})
	return body
}

func driftResource(kind, name, message string) map[string]any {
	return map[string]any{
		"group": "", "version": "v1", "kind": kind, "namespace": "prod", "name": name,
		"status": "OutOfSync", "health": map[string]any{"status": "Degraded", "message": message},
	}
}

func TestDeliveryArgo_ReconcilesEvidenceIdempotently(t *testing.T) {
	skipIfNoStack(t)

	pool := deliveryPool(t)
	ctx := context.Background()
	repoName := fmt.Sprintf("del02-poll-%d", time.Now().UnixNano())
	projectID, repoID := deliveryProjectAndRepo(t, pool, repoName)
	insertDeliveryEnvironment(t, pool, projectID, "Production", "production")
	firstSHA := strings.Repeat("1", 40)
	firstBuild := insertDeliveryBuild(t, pool, projectID, repoID, firstSHA)

	fake := &fakeArgoAPI{}
	server := httptest.NewServer(fake)
	t.Cleanup(server.Close)
	t.Setenv("ARGOCD_BASE_URL", server.URL)
	t.Setenv("ARGOCD_ENABLED", "true")
	syncer := webhook.NewDeliverySyncer(pool, nil, nil, cdengine.NewArgoClient())

	fake.set(argoAppFixture(repoName, repoName, "production", "Synced", "Healthy",
		firstSHA, "main", "all resources healthy", []string{"spm/api:" + firstSHA[:7]}, nil), http.StatusOK)
	syncer.ReconcileNow(ctx)

	var deploymentID uuid.UUID
	var buildID *uuid.UUID
	var syncStatus, healthStatus, status, appName, revision, targetRevision string
	var repoURL, sourcePath, observedVia string
	var imagesJSON, metadataJSON []byte
	var lastObserved *time.Time
	require.NoError(t, pool.QueryRow(ctx, `
		SELECT id, build_id, sync_status, health_status, status, argo_app, argo_revision,
		       target_revision, source_repo_url, source_path, images, metadata,
		       last_observed_at, observed_via
		FROM deployments WHERE project_id=$1`, projectID).
		Scan(&deploymentID, &buildID, &syncStatus, &healthStatus, &status, &appName, &revision,
			&targetRevision, &repoURL, &sourcePath, &imagesJSON, &metadataJSON,
			&lastObserved, &observedVia))
	assert.Equal(t, "synced", syncStatus)
	assert.Equal(t, "healthy", healthStatus)
	assert.Equal(t, "healthy", status)
	assert.Equal(t, repoName, appName)
	assert.Equal(t, firstSHA, revision)
	assert.Equal(t, "main", targetRevision)
	assert.Equal(t, "http://gitea:3000/spm/"+repoName+".git", repoURL)
	assert.Equal(t, "deploy", sourcePath)
	assert.Equal(t, "argocd-api", observedVia)
	require.NotNil(t, lastObserved)
	require.NotNil(t, buildID)
	assert.Equal(t, firstBuild, *buildID)
	var images []string
	require.NoError(t, json.Unmarshal(imagesJSON, &images))
	assert.Equal(t, []string{"spm/api:" + firstSHA[:7]}, images)
	var metadata map[string]any
	require.NoError(t, json.Unmarshal(metadataJSON, &metadata))
	assert.Equal(t, "argocd-api", metadata["observed_via"])

	assert.Equal(t, 1, countDeliveryRows(t, pool, `SELECT COUNT(*) FROM deployment_syncs WHERE deployment_id=$1`, deploymentID))
	assert.Equal(t, 1, countDeliveryRows(t, pool, `SELECT COUNT(*) FROM activity_events WHERE project_id=$1 AND entity_type='deployment'`, projectID))

	// A second identical pass only advances freshness. It must not create a
	// deployment, sync-history row or activity event.
	firstObserved := *lastObserved
	time.Sleep(15 * time.Millisecond)
	syncer.ReconcileNow(ctx)
	require.NoError(t, pool.QueryRow(ctx, `SELECT last_observed_at FROM deployments WHERE id=$1`, deploymentID).Scan(&lastObserved))
	require.NotNil(t, lastObserved)
	assert.True(t, lastObserved.After(firstObserved), "a successful pass advances last_observed_at")
	assert.Equal(t, 1, countDeliveryRows(t, pool, `SELECT COUNT(*) FROM deployments WHERE project_id=$1`, projectID))
	assert.Equal(t, 1, countDeliveryRows(t, pool, `SELECT COUNT(*) FROM deployment_syncs WHERE deployment_id=$1`, deploymentID))
	assert.Equal(t, 1, countDeliveryRows(t, pool, `SELECT COUNT(*) FROM activity_events WHERE project_id=$1 AND entity_type='deployment'`, projectID))

	// Drift and degraded health are stored with the provider evidence, and
	// the transition is appended to the immutable sync history.
	fake.set(argoAppFixture(repoName, repoName, "production", "OutOfSync", "Degraded",
		firstSHA, "main", "ConfigMap checksum mismatch", []string{"spm/api:" + firstSHA[:7]},
		[]map[string]any{driftResource("ConfigMap", "checkout-config", "checksum mismatch")}), http.StatusOK)
	syncer.ReconcileNow(ctx)

	require.NoError(t, pool.QueryRow(ctx, `
		SELECT sync_status, health_status, status, metadata FROM deployments WHERE id=$1`, deploymentID).
		Scan(&syncStatus, &healthStatus, &status, &metadataJSON))
	assert.Equal(t, "out_of_sync", syncStatus)
	assert.Equal(t, "degraded", healthStatus)
	assert.Equal(t, "degraded", status)
	require.NoError(t, json.Unmarshal(metadataJSON, &metadata))
	drift, ok := metadata["drift_resources"].([]any)
	require.True(t, ok)
	require.Len(t, drift, 1)
	assert.Equal(t, "ConfigMap", drift[0].(map[string]any)["kind"])
	assert.Equal(t, 2, countDeliveryRows(t, pool, `SELECT COUNT(*) FROM deployment_syncs WHERE deployment_id=$1`, deploymentID))
	assert.Equal(t, 2, countDeliveryRows(t, pool, `SELECT COUNT(*) FROM activity_events WHERE project_id=$1 AND entity_type='deployment'`, projectID))
	assert.Equal(t, 2, countDeliveryRows(t, pool, `SELECT COUNT(*) FROM health_checks WHERE deployment_id=$1`, deploymentID))

	// Provider downtime leaves the last known state and evidence untouched.
	require.NoError(t, pool.QueryRow(ctx, `SELECT last_observed_at FROM deployments WHERE id=$1`, deploymentID).Scan(&lastObserved))
	require.NotNil(t, lastObserved)
	observedBeforeOutage := *lastObserved
	fake.set([]byte(`{"error":"unavailable"}`), http.StatusInternalServerError)
	time.Sleep(15 * time.Millisecond)
	syncer.ReconcileNow(ctx)
	require.NoError(t, pool.QueryRow(ctx, `SELECT last_observed_at FROM deployments WHERE id=$1`, deploymentID).Scan(&lastObserved))
	require.NotNil(t, lastObserved)
	assert.Equal(t, observedBeforeOutage, *lastObserved)
	assert.Equal(t, "out_of_sync", syncStatus)
	assert.Equal(t, 2, countDeliveryRows(t, pool, `SELECT COUNT(*) FROM deployment_syncs WHERE deployment_id=$1`, deploymentID))

	// Recovery with a new revision creates a second history row and links it
	// to the exact build and manifest source.
	secondSHA := strings.Repeat("2", 40)
	secondBuild := insertDeliveryBuild(t, pool, projectID, repoID, secondSHA)
	fake.set(argoAppFixture(repoName, repoName, "production", "Synced", "Healthy",
		secondSHA, secondSHA, "recovered", []string{"spm/api:" + secondSHA[:7]}, nil), http.StatusOK)
	syncer.ReconcileNow(ctx)

	assert.Equal(t, 2, countDeliveryRows(t, pool, `SELECT COUNT(*) FROM deployments WHERE project_id=$1`, projectID))
	var latestBuild *uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `
		SELECT build_id FROM deployments WHERE project_id=$1 AND argo_revision=$2`, projectID, secondSHA).
		Scan(&latestBuild))
	require.NotNil(t, latestBuild)
	assert.Equal(t, secondBuild, *latestBuild)
	assert.Equal(t, 1, countDeliveryRows(t, pool, `
		SELECT COUNT(*) FROM deployment_syncs s JOIN deployments d ON d.id=s.deployment_id
		WHERE d.project_id=$1 AND d.argo_revision=$2`, projectID, secondSHA))
	assert.Equal(t, 3, countDeliveryRows(t, pool, `SELECT COUNT(*) FROM activity_events WHERE project_id=$1 AND entity_type='deployment'`, projectID))
}

func TestDeliveryArgo_WebhookDriftIsIdempotent(t *testing.T) {
	skipIfNoStack(t)

	pool := deliveryPool(t)
	ctx := context.Background()
	repoName := fmt.Sprintf("del02-hook-%d", time.Now().UnixNano())
	projectID, _ := deliveryProjectAndRepo(t, pool, repoName)
	insertDeliveryEnvironment(t, pool, projectID, "Production", "production")
	revision := strings.Repeat("a", 40)

	payload := map[string]any{
		"app": map[string]any{
			"metadata": map[string]any{
				"name": repoName, "namespace": "argocd",
				"labels": map[string]string{"spm.io/environment": "production"},
			},
			"spec": map[string]any{
				"project": "default",
				"source": map[string]any{
					"repoURL": "http://gitea:3000/spm/" + repoName + ".git", "path": "deploy",
					"targetRevision": "main",
				},
				"destination": map[string]any{"namespace": "prod"},
			},
			"status": map[string]any{
				"sync":   map[string]any{"status": "OutOfSync", "revision": revision},
				"health": map[string]any{"status": "Degraded", "message": "one resource is degraded"},
				"operationState": map[string]any{
					"phase": "Failed", "message": "one resource is out of sync",
				},
				"summary":   map[string]any{"images": []string{"spm/api:abc1234"}},
				"resources": []any{driftResource("Deployment", "api", "0/2 replicas available")},
			},
		},
		"project_id": projectID.String(),
	}
	body, err := json.Marshal(payload)
	require.NoError(t, err)

	for index := 0; index < 2; index++ {
		resp := postRaw(t, "/api/v1/webhooks/argocd", body, map[string]string{
			"Authorization":     "Bearer " + argoCDWebhookToken(),
			"X-ArgoCD-Delivery": fmt.Sprintf("del02-%d-%d", time.Now().UnixNano(), index),
		})
		ignoredBody(resp)
		require.Equal(t, http.StatusOK, resp.StatusCode)
	}

	var deploymentID uuid.UUID
	var syncStatus, healthStatus, targetRevision, sourcePath, observedVia string
	var metadataJSON []byte
	require.NoError(t, pool.QueryRow(ctx, `
		SELECT id, sync_status, health_status, target_revision, source_path, metadata, observed_via
		FROM deployments WHERE project_id=$1 AND argo_app=$2`, projectID, repoName).
		Scan(&deploymentID, &syncStatus, &healthStatus, &targetRevision, &sourcePath, &metadataJSON, &observedVia))
	assert.Equal(t, "out_of_sync", syncStatus)
	assert.Equal(t, "degraded", healthStatus)
	assert.Equal(t, "main", targetRevision)
	assert.Equal(t, "deploy", sourcePath)
	assert.Equal(t, "argocd-webhook", observedVia)
	var metadata map[string]any
	require.NoError(t, json.Unmarshal(metadataJSON, &metadata))
	drift, ok := metadata["drift_resources"].([]any)
	require.True(t, ok)
	require.Len(t, drift, 1)

	assert.Equal(t, 1, countDeliveryRows(t, pool, `SELECT COUNT(*) FROM deployments WHERE project_id=$1`, projectID))
	assert.Equal(t, 1, countDeliveryRows(t, pool, `SELECT COUNT(*) FROM deployment_syncs WHERE deployment_id=$1`, deploymentID))
	assert.Equal(t, 1, countDeliveryRows(t, pool, `SELECT COUNT(*) FROM activity_events WHERE project_id=$1 AND entity_type='deployment'`, projectID))
}

func countDeliveryRows(t *testing.T, pool *pgxpool.Pool, query string, args ...any) int {
	t.Helper()
	var count int
	require.NoError(t, pool.QueryRow(context.Background(), query, args...).Scan(&count))
	return count
}
