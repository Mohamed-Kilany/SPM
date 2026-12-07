//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ---------------------------------------------------------------------------
// COD-08: timestamp replay window
// ---------------------------------------------------------------------------

func TestWebhookHardening_StaleTimestampIsRejected(t *testing.T) {
	skipIfNoStack(t)

	body := minimalPushPayload(featureBranchForUUID("22000000-0000-0000-0000-000000000001"))
	sig := computeHMACSHA256(body, giteaWebhookSecret())

	stale := postRaw(t, "/api/v1/webhooks/gitea", body, map[string]string{
		"X-Gitea-Event":       "push",
		"X-Gitea-Delivery":    fmt.Sprintf("cod08-stale-%d", time.Now().UnixNano()),
		"X-Hub-Signature-256": sig,
		"X-SPM-Timestamp":     time.Now().Add(-10 * time.Minute).UTC().Format(time.RFC3339),
	})
	payload := securityReadJSON(t, stale, http.StatusUnauthorized)
	errorBody, _ := payload["error"].(map[string]any)
	assert.Equal(t, "STALE_WEBHOOK", errorBody["code"])

	fresh := postRaw(t, "/api/v1/webhooks/gitea", body, map[string]string{
		"X-Gitea-Event":       "push",
		"X-Gitea-Delivery":    fmt.Sprintf("cod08-fresh-%d", time.Now().UnixNano()),
		"X-Hub-Signature-256": sig,
		"X-SPM-Timestamp":     time.Now().UTC().Format(time.RFC3339),
	})
	defer ignoredBody(fresh)
	assert.Equal(t, http.StatusOK, fresh.StatusCode)
}

// ---------------------------------------------------------------------------
// COD-08: repository token rotation overlap
// ---------------------------------------------------------------------------

func TestWebhookHardening_RepositoryTokenRotationOverlap(t *testing.T) {
	skipIfNoStack(t)

	adminUser, adminPass := adminCreds()
	admin := authToken(t, adminUser, adminPass)
	projectID := createProject(t, admin, fmt.Sprintf("cod08-rotate-%d", time.Now().UnixNano()))
	repoName := fmt.Sprintf("cod08-rotate-repo-%d", time.Now().UnixNano())
	repoID, oldToken := hardeningRepository(t, admin, projectID, repoName)

	rotated := hardeningJSON(t, do(t, http.MethodPost,
		"/api/v1/projects/"+projectID+"/repositories/"+repoID+"/webhook-token/rotate",
		admin, map[string]any{"overlap_seconds": 3600}), http.StatusOK)
	newToken, _ := rotated["webhook_token"].(string)
	require.NotEmpty(t, newToken)
	assert.NotEqual(t, oldToken, newToken)
	assert.NotEmpty(t, rotated["previous_token_expires_at"])

	// The previous token is still accepted inside the overlap window.
	first := hardeningCIPayload(repoName, "cod08-overlap-build-1", "sha-cod08-overlap-1")
	resp := postRaw(t, "/api/v1/webhooks/ci/generic", first, map[string]string{
		"X-SPM-Webhook-Token": oldToken,
		"X-SPM-Delivery":      fmt.Sprintf("cod08-overlap-1-%d", time.Now().UnixNano()),
	})
	defer ignoredBody(resp)
	assert.Equal(t, http.StatusOK, resp.StatusCode, "the previous token must remain valid during the overlap window")

	// Closing the overlap window rejects the previous token immediately.
	pool := hardeningPool(t)
	_, err := pool.Exec(context.Background(),
		`UPDATE git_repositories SET webhook_token_previous_expires_at = NOW() - INTERVAL '1 second' WHERE id = $1`,
		repoID)
	require.NoError(t, err)

	second := hardeningCIPayload(repoName, "cod08-overlap-build-2", "sha-cod08-overlap-2")
	expired := postRaw(t, "/api/v1/webhooks/ci/generic", second, map[string]string{
		"X-SPM-Webhook-Token": oldToken,
		"X-SPM-Delivery":      fmt.Sprintf("cod08-overlap-2-%d", time.Now().UnixNano()),
	})
	defer ignoredBody(expired)
	assert.Equal(t, http.StatusUnauthorized, expired.StatusCode, "an expired previous token must be rejected")

	third := hardeningCIPayload(repoName, "cod08-overlap-build-3", "sha-cod08-overlap-3")
	accepted := postRaw(t, "/api/v1/webhooks/ci/generic", third, map[string]string{
		"X-SPM-Webhook-Token": newToken,
		"X-SPM-Delivery":      fmt.Sprintf("cod08-overlap-3-%d", time.Now().UnixNano()),
	})
	defer ignoredBody(accepted)
	assert.Equal(t, http.StatusOK, accepted.StatusCode)

	// The overlap budget is bounded.
	invalid := do(t, http.MethodPost,
		"/api/v1/projects/"+projectID+"/repositories/"+repoID+"/webhook-token/rotate",
		admin, map[string]any{"overlap_seconds": 604801})
	defer ignoredBody(invalid)
	assert.Equal(t, http.StatusBadRequest, invalid.StatusCode)
}

// ---------------------------------------------------------------------------
// COD-08: duplicate delivery and event ids do not duplicate builds/deployments
// ---------------------------------------------------------------------------

func TestWebhookHardening_DuplicateDeliveriesDoNotDuplicateBuilds(t *testing.T) {
	skipIfNoStack(t)

	adminUser, adminPass := adminCreds()
	admin := authToken(t, adminUser, adminPass)
	projectID := createProject(t, admin, fmt.Sprintf("cod08-builds-%d", time.Now().UnixNano()))
	repoName := fmt.Sprintf("cod08-build-repo-%d", time.Now().UnixNano())
	_, token := hardeningRepository(t, admin, projectID, repoName)

	externalID := fmt.Sprintf("build-%d", time.Now().UnixNano())
	commitSHA := fmt.Sprintf("sha-%d", time.Now().UnixNano())
	payload := hardeningCIPayload(repoName, externalID, commitSHA)
	deliveryID := fmt.Sprintf("cod08-build-%d", time.Now().UnixNano())

	for i := 0; i < 2; i++ {
		resp := postRaw(t, "/api/v1/webhooks/ci/generic", payload, map[string]string{
			"X-SPM-Webhook-Token": token,
			"X-SPM-Delivery":      deliveryID,
		})
		ignoredBody(resp)
		require.Equal(t, http.StatusOK, resp.StatusCode)
	}

	// A different delivery carrying the same build identity is an update, not
	// a second build.
	resp := postRaw(t, "/api/v1/webhooks/ci/generic", payload, map[string]string{
		"X-SPM-Webhook-Token": token,
		"X-SPM-Delivery":      deliveryID + "-retry",
	})
	ignoredBody(resp)
	require.Equal(t, http.StatusOK, resp.StatusCode)

	pool := hardeningPool(t)
	var builds int
	require.NoError(t, pool.QueryRow(context.Background(),
		`SELECT COUNT(*) FROM builds WHERE project_id = $1 AND external_id = $2`,
		projectID, externalID).Scan(&builds))
	assert.Equal(t, 1, builds, "duplicate deliveries must not create duplicate builds")
}

func TestWebhookHardening_DuplicateDeliveriesDoNotDuplicateDeployments(t *testing.T) {
	skipIfNoStack(t)

	adminUser, adminPass := adminCreds()
	admin := authToken(t, adminUser, adminPass)
	projectID := createProject(t, admin, fmt.Sprintf("cod08-deploy-%d", time.Now().UnixNano()))
	repoName := fmt.Sprintf("cod08-deploy-repo-%d", time.Now().UnixNano())
	_, token := hardeningRepository(t, admin, projectID, repoName)

	environment := fmt.Sprintf("cod08-env-%d", time.Now().UnixNano())
	envResp := do(t, http.MethodPost, "/api/v1/projects/"+projectID+"/environments", admin, map[string]any{
		"name": environment, "type": "custom", "url": "https://staging.example.com",
	})
	defer ignoredBody(envResp)
	require.Equal(t, http.StatusCreated, envResp.StatusCode)

	revision := fmt.Sprintf("rev-%d", time.Now().UnixNano())
	payload := map[string]any{
		"repository":    map[string]string{"name": repoName},
		"environment":   environment,
		"sync_status":   "Synced",
		"health_status": "Healthy",
		"revision":      revision,
		"commit_sha":    revision,
	}
	deliveryID := fmt.Sprintf("cod08-deploy-%d", time.Now().UnixNano())
	for _, id := range []string{deliveryID, deliveryID + "-retry"} {
		resp := postRaw(t, "/api/v1/webhooks/cd/generic", mustJSON(t, payload), map[string]string{
			"X-SPM-Webhook-Token": token,
			"X-SPM-Delivery":      id,
		})
		ignoredBody(resp)
		require.Equal(t, http.StatusOK, resp.StatusCode)
	}

	pool := hardeningPool(t)
	var deployments int
	require.NoError(t, pool.QueryRow(context.Background(),
		`SELECT COUNT(*) FROM deployments WHERE project_id = $1 AND argo_revision = $2`,
		projectID, revision).Scan(&deployments))
	assert.Equal(t, 1, deployments, "duplicate deliveries must not create duplicate deployments")
}

// ---------------------------------------------------------------------------
// COD-08: failed delivery visibility, requeue and audit
// ---------------------------------------------------------------------------

func TestWebhookHardening_FailedDeliveryIsVisibleAndRequeueable(t *testing.T) {
	skipIfNoStack(t)

	adminUser, adminPass := adminCreds()
	admin := authToken(t, adminUser, adminPass)
	pool := hardeningPool(t)
	deliveryID := fmt.Sprintf("cod08-dlq-%d", time.Now().UnixNano())
	completedID := deliveryID + "-completed"
	ctx := context.Background()

	_, err := pool.Exec(ctx, `
		INSERT INTO webhook_deliveries (source, delivery_id, status, attempts, event_id, error, last_attempt_at)
		VALUES ('generic', $1, 'failed', 8, 'event-cod08', 'synthetic failure', NOW()),
		       ('generic', $2, 'completed', 1, 'event-cod08-completed', NULL, NOW())`,
		deliveryID, completedID)
	require.NoError(t, err)

	list := do(t, http.MethodGet, "/api/v1/admin/webhook-deliveries?source=generic&status=failed&limit=200", admin, nil)
	body, err := io.ReadAll(list.Body)
	require.NoError(t, err)
	require.NoError(t, list.Body.Close())
	require.Equal(t, http.StatusOK, list.StatusCode, string(body))

	var page struct {
		Deliveries []struct {
			Source      string `json:"source"`
			DeliveryID  string `json:"delivery_id"`
			Status      string `json:"status"`
			Attempts    int    `json:"attempts"`
			Retryable   bool   `json:"retryable"`
			LastAttempt string `json:"last_attempt_at"`
		} `json:"deliveries"`
	}
	require.NoError(t, json.Unmarshal(body, &page))
	found := false
	for _, delivery := range page.Deliveries {
		if delivery.DeliveryID == deliveryID {
			found = true
			assert.Equal(t, "failed", delivery.Status)
			assert.Equal(t, 8, delivery.Attempts)
			assert.True(t, delivery.Retryable)
		}
	}
	require.True(t, found, "the failed delivery must be visible to administrators")

	requeue := do(t, http.MethodPost,
		"/api/v1/admin/webhook-deliveries/generic/"+deliveryID+"/requeue", admin, nil)
	requeueBody, err := io.ReadAll(requeue.Body)
	require.NoError(t, err)
	require.NoError(t, requeue.Body.Close())
	require.Equal(t, http.StatusOK, requeue.StatusCode, string(requeueBody))

	var status string
	var attempts int
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT status, attempts FROM webhook_deliveries WHERE source='generic' AND delivery_id=$1`,
		deliveryID).Scan(&status, &attempts))
	assert.Equal(t, "failed", status)
	assert.Equal(t, 0, attempts)

	// Completed deliveries are terminal and cannot be requeued.
	notRetryable := do(t, http.MethodPost,
		"/api/v1/admin/webhook-deliveries/generic/"+completedID+"/requeue", admin, nil)
	defer ignoredBody(notRetryable)
	assert.Equal(t, http.StatusConflict, notRetryable.StatusCode)

	var audited int
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT COUNT(*) FROM audit_events WHERE action='webhook.delivery.requeue' AND target_id=$1`,
		"generic:"+deliveryID).Scan(&audited))
	assert.Equal(t, 1, audited, "requeue must be audited")
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

func hardeningPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pool, err := pgxpool.New(context.Background(), strings.TrimSpace(os.Getenv("DATABASE_URL")))
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	return pool
}

func hardeningRepository(t *testing.T, token, projectID, name string) (string, string) {
	t.Helper()
	payload := hardeningJSON(t, do(t, http.MethodPost, "/api/v1/projects/"+projectID+"/repositories",
		token, map[string]any{
			"provider": "generic",
			"name":     name,
			"url":      "https://git.example.com/cod08/" + name,
		}), http.StatusCreated)
	repoID, _ := payload["id"].(string)
	webhookToken, _ := payload["webhook_token"].(string)
	require.NotEmpty(t, repoID)
	require.NotEmpty(t, webhookToken)
	return repoID, webhookToken
}

func hardeningCIPayload(repoName, externalID, commitSHA string) []byte {
	payload := map[string]any{
		"repository": map[string]string{"name": repoName},
		"workflow_run": map[string]any{
			"id":          externalID,
			"head_sha":    commitSHA,
			"head_branch": "main",
			"status":      "success",
			"conclusion":  "success",
			"html_url":    "https://ci.example.com/" + externalID,
		},
	}
	body, _ := json.Marshal(payload)
	return body
}

func hardeningJSON(t *testing.T, resp *http.Response, want int) map[string]any {
	t.Helper()
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, want, resp.StatusCode, string(raw))
	result := map[string]any{}
	require.NoError(t, json.Unmarshal(raw, &result), string(raw))
	return result
}

func mustJSON(t *testing.T, value any) []byte {
	t.Helper()
	body, err := json.Marshal(value)
	require.NoError(t, err)
	return body
}
