//go:build integration

package integration

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// securityReadJSON consumes a response and decodes its JSON object.
func securityReadJSON(t *testing.T, resp *http.Response, want int) map[string]any {
	t.Helper()
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, want, resp.StatusCode, string(raw))

	payload := map[string]any{}
	require.NoError(t, json.Unmarshal(raw, &payload), string(raw))
	return payload
}

// TestSecurity_AuthResponsesSetNoCookies proves the API never establishes an
// ambient browser credential. Authentication is header-only, so a cross-site
// form post cannot ride a session cookie into the API (CSRF).
func TestSecurity_AuthResponsesSetNoCookies(t *testing.T) {
	skipIfNoStack(t)

	user, pass := adminCreds()
	body, _ := json.Marshal(map[string]string{"username": user, "password": pass})
	login := postRaw(t, "/api/v1/auth/login", body, nil)
	defer login.Body.Close()
	require.Equal(t, http.StatusOK, login.StatusCode)
	assert.Empty(t, login.Header.Values("Set-Cookie"), "login must not set cookies")

	var tokens struct {
		RefreshToken string `json:"refresh_token"`
	}
	require.NoError(t, json.NewDecoder(login.Body).Decode(&tokens))
	require.NotEmpty(t, tokens.RefreshToken)

	refreshBody, _ := json.Marshal(map[string]string{"refresh_token": tokens.RefreshToken})
	refresh := postRaw(t, "/api/v1/auth/refresh", refreshBody, nil)
	defer refresh.Body.Close()
	require.Equal(t, http.StatusOK, refresh.StatusCode)
	assert.Empty(t, refresh.Header.Values("Set-Cookie"), "refresh must not set cookies")
}

// TestSecurity_WebhookReplayIsIdempotent proves the delivery ledger turns a
// replayed signed webhook into a no-op instead of processing it twice.
func TestSecurity_WebhookReplayIsIdempotent(t *testing.T) {
	skipIfNoStack(t)

	secret := giteaWebhookSecret()
	body := minimalPushPayload("feature/00000000-0000-0000-0000-000000000099")
	headers := map[string]string{
		"X-Gitea-Event":       "push",
		"X-Gitea-Delivery":    fmt.Sprintf("security-replay-%d", time.Now().UnixNano()),
		"X-Hub-Signature-256": computeHMACSHA256(body, secret),
	}

	first := securityReadJSON(t, postRaw(t, "/api/v1/webhooks/gitea", body, headers), http.StatusOK)
	assert.NotEqual(t, "duplicate", first["status"], "the first delivery must be processed")

	second := securityReadJSON(t, postRaw(t, "/api/v1/webhooks/gitea", body, headers), http.StatusOK)
	assert.Equal(t, "duplicate", second["status"], "the replayed delivery must be a no-op")
}

// TestSecurity_WebhookErrorsDoNotLeakSecrets proves authentication failures
// return a generic envelope and never echo the configured HMAC secret or the
// presented repository token.
func TestSecurity_WebhookErrorsDoNotLeakSecrets(t *testing.T) {
	skipIfNoStack(t)

	secret := giteaWebhookSecret()
	giteaResp := postRaw(t, "/api/v1/webhooks/gitea", minimalPushPayload("main"), map[string]string{
		"X-Gitea-Event":       "push",
		"X-Hub-Signature-256": "sha256=deadbeef",
	})
	giteaRaw, err := io.ReadAll(giteaResp.Body)
	require.NoError(t, err)
	giteaResp.Body.Close()
	require.Equal(t, http.StatusUnauthorized, giteaResp.StatusCode)
	assert.NotContains(t, string(giteaRaw), secret)
	assert.NotContains(t, string(giteaRaw), "deadbeef")

	const presented = "super-secret-presented-token"
	genericResp := postRaw(t, "/api/v1/webhooks/git/github", []byte(`{}`), map[string]string{
		"X-SPM-Webhook-Token": presented,
	})
	genericRaw, err := io.ReadAll(genericResp.Body)
	require.NoError(t, err)
	genericResp.Body.Close()
	require.Equal(t, http.StatusUnauthorized, genericResp.StatusCode)
	assert.NotContains(t, string(genericRaw), presented)
}
