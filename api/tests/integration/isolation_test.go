//go:build integration

package integration

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// This suite proves the OPS-13 isolation guarantees against the real database
// and API stack. Every test creates its own projects and asserts through the
// public HTTP surface, so a regression that trusts an ID from the payload or
// path without checking its project fails here.
//
// Requirement: OPS-13 (project/tenant isolation).

// isoCall performs an authenticated request and requires an exact status. It
// returns the response body. A status mismatch prints the body, which makes a
// CI failure diagnosable without rerunning locally.
func isoCall(t *testing.T, method, path, token string, body any, want int) []byte {
	t.Helper()
	resp := do(t, method, path, token, body)
	payload, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.Equalf(t, want, resp.StatusCode, "%s %s returned %d: %s", method, path, resp.StatusCode, payload)
	return payload
}

// isoReadRaw requires an exact status on a raw response and returns its body.
func isoReadRaw(t *testing.T, resp *http.Response, want int) []byte {
	t.Helper()
	payload, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.Equalf(t, want, resp.StatusCode, "unexpected status %d: %s", resp.StatusCode, payload)
	return payload
}

// isoCreatedID executes a create request and returns the new resource ID.
func isoCreatedID(t *testing.T, method, path, token string, body any) string {
	t.Helper()
	payload := isoCall(t, method, path, token, body, http.StatusCreated)
	var created struct {
		ID string `json:"id"`
	}
	require.NoError(t, json.Unmarshal(payload, &created))
	require.NotEmpty(t, created.ID)
	return created.ID
}

func isoCreateEpic(t *testing.T, token, projectID, title string) string {
	t.Helper()
	return isoCreatedID(t, http.MethodPost, "/api/v1/projects/"+projectID+"/epics", token, map[string]string{
		"title": title,
	})
}

func isoCreateFeature(t *testing.T, token, projectID, epicID, title string) string {
	t.Helper()
	return isoCreatedID(t, http.MethodPost, "/api/v1/projects/"+projectID+"/features", token, map[string]any{
		"epic_id": epicID,
		"title":   title,
	})
}

func isoCreateWorkItem(t *testing.T, token, projectID string, body map[string]any) string {
	t.Helper()
	return isoCreatedID(t, http.MethodPost, "/api/v1/projects/"+projectID+"/work-items", token, body)
}

func isoCreateTestCase(t *testing.T, token, projectID, featureID, title string) string {
	t.Helper()
	return isoCreatedID(t, http.MethodPost, "/api/v1/projects/"+projectID+"/test-cases", token, map[string]any{
		"feature_id": featureID,
		"title":      title,
		"steps": []map[string]string{
			{"action": "Open the page", "expected_result": "The page renders"},
		},
	})
}

// isoProjectAppName reads the Argo CD application name the project was created
// with. The app name is a slug of the project name and is not guaranteed unique.
func isoProjectAppName(t *testing.T, token, projectID string) string {
	t.Helper()
	payload := isoCall(t, http.MethodGet, "/api/v1/projects/"+projectID, token, nil, http.StatusOK)
	var state struct {
		AppName string `json:"app_name"`
	}
	require.NoError(t, json.Unmarshal(payload, &state))
	require.NotEmpty(t, state.AppName)
	return state.AppName
}

// isoLoginIsolationMember creates a developer account that belongs to exactly
// the given projects and returns its first session token.
func isoLoginIsolationMember(t *testing.T, adminToken, prefix string, projectIDs ...string) string {
	t.Helper()
	username := uniqueUsername(prefix)
	password := testUserPassword
	userID := createTestUser(t, adminToken, username, password)
	for _, projectID := range projectIDs {
		addProjectMember(t, adminToken, projectID, userID, "developer")
	}
	// Adding a member invalidates the user's tokens up to the next whole
	// second, so sign in only after that boundary or the fresh token is
	// rejected with TOKEN_INVALIDATED.
	waitPastInvalidation()
	return loginSession(t, username, password).Token
}

func isoWorkspaceRevision(t *testing.T, token, projectID, revision string) bool {
	t.Helper()
	payload := isoCall(t, http.MethodGet, "/api/v1/projects/"+projectID+"/workspace", token, nil, http.StatusOK)
	var workspace struct {
		Deployments []struct {
			ArgoApp      string `json:"argo_app"`
			ArgoRevision string `json:"argo_revision"`
		} `json:"deployments"`
	}
	require.NoError(t, json.Unmarshal(payload, &workspace))
	for _, deployment := range workspace.Deployments {
		if deployment.ArgoRevision == revision {
			return true
		}
	}
	return false
}

func isoSearchProjectFound(t *testing.T, token, query, projectID string) bool {
	t.Helper()
	payload := isoCall(t, http.MethodGet, "/api/v1/search?q="+query, token, nil, http.StatusOK)
	var response struct {
		WorkItems []struct {
			ProjectID string `json:"project_id"`
		} `json:"work_items"`
		Features []struct {
			ProjectID string `json:"project_id"`
		} `json:"features"`
		TestCases []struct {
			ProjectID string `json:"project_id"`
		} `json:"test_cases"`
	}
	require.NoError(t, json.Unmarshal(payload, &response))
	for _, item := range response.WorkItems {
		if item.ProjectID == projectID {
			return true
		}
	}
	for _, feature := range response.Features {
		if feature.ProjectID == projectID {
			return true
		}
	}
	for _, testCase := range response.TestCases {
		if testCase.ProjectID == projectID {
			return true
		}
	}
	return false
}

// TestProjectIsolation_CrossProjectAccess proves that owning or joining one
// project does not grant read, write or export access to another project's
// artifacts by ID, and that archiving removes a project from member search.
func isoAdminToken(t *testing.T) string {
	t.Helper()
	return sharedAdminToken(t)
}

func TestProjectIsolation_CrossProjectAccess(t *testing.T) {
	skipIfNoStack(t)
	admin := isoAdminToken(t)

	marker := fmt.Sprintf("ZuluIsolation%d", time.Now().UnixNano())
	projectA := createProject(t, admin, "OPS Isolation Alpha "+marker)
	projectB := createProject(t, admin, "OPS Isolation Beta "+marker)

	epicA := isoCreateEpic(t, admin, projectA, "Epic "+marker)
	featureA := isoCreateFeature(t, admin, projectA, epicA, "Feature "+marker)
	itemA := isoCreateWorkItem(t, admin, projectA, map[string]any{
		"type":       "story",
		"title":      "Story " + marker,
		"feature_id": featureA,
	})
	isoCreateTestCase(t, admin, projectA, featureA, "Case "+marker)

	epicB := isoCreateEpic(t, admin, projectB, "Epic Beta "+marker)
	isoCreateFeature(t, admin, projectB, epicB, "Feature Beta "+marker)

	member := isoLoginIsolationMember(t, admin, "iso-access", projectA, projectB)

	// Reads and writes of a project-A work item through project B must behave
	// as if the item does not exist, never as an authorization leak.
	itemPathB := "/api/v1/projects/" + projectB + "/work-items/" + itemA
	isoCall(t, http.MethodGet, itemPathB, member, nil, http.StatusNotFound)
	isoCall(t, http.MethodPut, itemPathB, member, map[string]any{
		"type": "spike", "title": "hijack", "status": "backlog",
	}, http.StatusNotFound)
	isoCall(t, http.MethodPatch, itemPathB+"/status", member, map[string]string{"status": "in_progress"}, http.StatusNotFound)
	isoCall(t, http.MethodDelete, itemPathB+"?expected_version=1", member, nil, http.StatusNotFound)

	// Parent references from another project are rejected at validation time.
	isoCall(t, http.MethodPost, "/api/v1/projects/"+projectB+"/work-items", member, map[string]any{
		"type": "task", "title": "Cross-project feature", "feature_id": featureA,
	}, http.StatusUnprocessableEntity)
	isoCall(t, http.MethodPost, "/api/v1/projects/"+projectB+"/features", member, map[string]any{
		"title": "Cross-project epic", "epic_id": epicA,
	}, http.StatusBadRequest)
	isoCall(t, http.MethodPost, "/api/v1/projects/"+projectB+"/test-cases", member, map[string]any{
		"title": "Cross-project case", "feature_id": featureA,
		"steps": []map[string]string{{"action": "Open", "expected_result": "Rendered"}},
	}, http.StatusBadRequest)

	// Exports are built from the route project only.
	reportB := string(isoCall(t, http.MethodGet,
		"/api/v1/projects/"+projectB+"/reports/export?type=features&format=csv", member, nil, http.StatusOK))
	assert.NotContains(t, reportB, "Feature "+marker, "project B report must not include project A features")
	assert.Contains(t, reportB, "Feature Beta "+marker, "project B report must still include its own feature")
	exportB := string(isoCall(t, http.MethodGet,
		"/api/v1/projects/"+projectB+"/test-cases/export", member, nil, http.StatusOK))
	assert.NotContains(t, exportB, "Case "+marker, "project B export must not include project A cases")

	// Admin-only surfaces stay admin-only for project members.
	isoCall(t, http.MethodGet, "/api/v1/admin/audit/events", member, nil, http.StatusForbidden)

	// Member search finds project A while it is active.
	require.True(t, isoSearchProjectFound(t, member, marker, projectA),
		"member search should find project A before archiving")

	// Archiving removes the project from member search and denies further
	// access through the membership resolver without revoking the session.
	isoCall(t, http.MethodPatch, "/api/v1/projects/"+projectA, admin, map[string]string{"status": "archived"}, http.StatusOK)

	assert.False(t, isoSearchProjectFound(t, member, marker, projectA),
		"archived project must not appear in member search")
	isoCall(t, http.MethodGet, "/api/v1/projects/"+projectA, member, nil, http.StatusForbidden)
}

// TestProjectIsolation_SecondaryArtifactAccess proves that collaboration and
// planning artifacts are scoped to the project in the route, not to an ID from
// the payload or path. A member of both projects must not read or mutate
// project-A comments, labels, custom fields, saved filters or links through
// project B, and cross-project link targets must be rejected.
func TestProjectIsolation_SecondaryArtifactAccess(t *testing.T) {
	skipIfNoStack(t)
	admin := isoAdminToken(t)

	marker := fmt.Sprintf("ZuluArtifact%d", time.Now().UnixNano())
	projectA := createProject(t, admin, "OPS Artifact Alpha "+marker)
	projectB := createProject(t, admin, "OPS Artifact Beta "+marker)

	epicA := isoCreateEpic(t, admin, projectA, "Epic "+marker)
	featureA := isoCreateFeature(t, admin, projectA, epicA, "Feature "+marker)
	itemA := isoCreateWorkItem(t, admin, projectA, map[string]any{
		"type": "story", "title": "Story " + marker, "feature_id": featureA,
	})
	epicB := isoCreateEpic(t, admin, projectB, "Epic Beta "+marker)
	featureB := isoCreateFeature(t, admin, projectB, epicB, "Feature Beta "+marker)
	itemB := isoCreateWorkItem(t, admin, projectB, map[string]any{
		"type": "story", "title": "Story Beta " + marker, "feature_id": featureB,
	})

	commentBody := "Original comment " + marker
	commentA := isoCreatedID(t, http.MethodPost,
		"/api/v1/projects/"+projectA+"/work-items/"+itemA+"/comments", admin,
		map[string]string{"body": commentBody})
	labelA := isoCreatedID(t, http.MethodPost, "/api/v1/projects/"+projectA+"/labels", admin,
		map[string]string{"name": fmt.Sprintf("iso-%d", time.Now().UnixNano()), "color": "red"})
	fieldA := isoCreatedID(t, http.MethodPost, "/api/v1/projects/"+projectA+"/custom-fields", admin,
		map[string]string{"name": "Iso field " + marker, "type": "text"})
	filterA := isoCreatedID(t, http.MethodPost, "/api/v1/projects/"+projectA+"/saved-filters", admin,
		map[string]string{"name": "Iso view " + marker, "scope": "planning", "visibility": "shared"})

	linkPayload := isoCall(t, http.MethodPost,
		"/api/v1/projects/"+projectA+"/work-items/"+itemA+"/links", admin, map[string]string{
			"target_type": "feature", "target_id": featureA,
		}, http.StatusCreated)
	var link struct {
		LinkID string `json:"link_id"`
	}
	require.NoError(t, json.Unmarshal(linkPayload, &link))
	require.NotEmpty(t, link.LinkID)

	member := isoLoginIsolationMember(t, admin, "iso-artifact", projectA, projectB)

	// Mutations through project B must not find project-A artifacts even
	// though the caller is a developer in both projects.
	isoCall(t, http.MethodPatch, "/api/v1/projects/"+projectB+"/comments/"+commentA, member,
		map[string]string{"body": "hijacked"}, http.StatusNotFound)
	isoCall(t, http.MethodDelete, "/api/v1/projects/"+projectB+"/comments/"+commentA, member,
		nil, http.StatusNotFound)
	isoCall(t, http.MethodPut, "/api/v1/projects/"+projectB+"/labels/"+labelA, member,
		map[string]string{"name": "hijacked", "color": "blue"}, http.StatusNotFound)
	isoCall(t, http.MethodDelete, "/api/v1/projects/"+projectB+"/labels/"+labelA, member,
		nil, http.StatusNotFound)
	isoCall(t, http.MethodPut, "/api/v1/projects/"+projectB+"/custom-fields/"+fieldA, member,
		map[string]string{"name": "Hijacked", "type": "text"}, http.StatusNotFound)
	isoCall(t, http.MethodDelete, "/api/v1/projects/"+projectB+"/custom-fields/"+fieldA, member,
		nil, http.StatusNotFound)
	isoCall(t, http.MethodPut, "/api/v1/projects/"+projectB+"/saved-filters/"+filterA, member,
		map[string]string{"name": "Hijacked", "scope": "planning"}, http.StatusNotFound)
	isoCall(t, http.MethodDelete, "/api/v1/projects/"+projectB+"/saved-filters/"+filterA, member,
		nil, http.StatusNotFound)
	isoCall(t, http.MethodDelete,
		"/api/v1/projects/"+projectB+"/work-items/"+itemB+"/links/"+link.LinkID, member,
		nil, http.StatusNotFound)

	// Cross-project references are rejected before a row is written.
	isoCall(t, http.MethodPost,
		"/api/v1/projects/"+projectB+"/work-items/"+itemA+"/comments", member,
		map[string]string{"body": "cross-project"}, http.StatusNotFound)
	isoCall(t, http.MethodGet,
		"/api/v1/projects/"+projectB+"/work-items/"+itemA+"/custom-fields", member,
		nil, http.StatusNotFound)
	isoCall(t, http.MethodPut,
		"/api/v1/projects/"+projectB+"/work-items/"+itemA+"/custom-fields", member,
		map[string]any{"values": map[string]any{}}, http.StatusNotFound)
	isoCall(t, http.MethodPost,
		"/api/v1/projects/"+projectB+"/work-items/"+itemB+"/links", member,
		map[string]string{"target_type": "feature", "target_id": featureA},
		http.StatusUnprocessableEntity)

	// Every project-A artifact still exists and is unchanged.
	detail := string(isoCall(t, http.MethodGet,
		"/api/v1/projects/"+projectA+"/work-items/"+itemA, member, nil, http.StatusOK))
	assert.Contains(t, detail, commentA)
	assert.Contains(t, detail, link.LinkID)
	assert.Contains(t, detail, commentBody)
	assert.NotContains(t, detail, "hijacked")

	labels := string(isoCall(t, http.MethodGet, "/api/v1/projects/"+projectA+"/labels", member, nil, http.StatusOK))
	assert.Contains(t, labels, labelA)
	fields := string(isoCall(t, http.MethodGet, "/api/v1/projects/"+projectA+"/custom-fields", member, nil, http.StatusOK))
	assert.Contains(t, fields, fieldA)
	filters := string(isoCall(t, http.MethodGet, "/api/v1/projects/"+projectA+"/saved-filters", member, nil, http.StatusOK))
	assert.Contains(t, filters, filterA)
}

// TestProjectIsolation_StreamTicketBinding proves that a stream ticket is
// single-use and valid only for the project it was issued for, and that a
// member cannot mint a ticket for a project they have not joined.
func TestProjectIsolation_StreamTicketBinding(t *testing.T) {
	skipIfNoStack(t)
	admin := isoAdminToken(t)

	marker := fmt.Sprintf("ZuluStream%d", time.Now().UnixNano())
	projectA := createProject(t, admin, "OPS Stream Alpha "+marker)
	projectB := createProject(t, admin, "OPS Stream Beta "+marker)

	member := isoLoginIsolationMember(t, admin, "iso-stream", projectA)

	isoCall(t, http.MethodPost, "/api/v1/auth/stream-ticket", member, map[string]string{}, http.StatusBadRequest)
	isoCall(t, http.MethodPost, "/api/v1/auth/stream-ticket", member,
		map[string]string{"project_id": projectB}, http.StatusForbidden)

	issueTicket := func() (ticket, projectID string) {
		payload := isoCall(t, http.MethodPost, "/api/v1/auth/stream-ticket", member,
			map[string]string{"project_id": projectA}, http.StatusOK)
		var issued struct {
			Ticket    string `json:"ticket"`
			ProjectID string `json:"project_id"`
		}
		require.NoError(t, json.Unmarshal(payload, &issued))
		require.NotEmpty(t, issued.Ticket)
		return issued.Ticket, issued.ProjectID
	}

	ticket, boundProject := issueTicket()
	require.Equal(t, projectA, boundProject)

	client := &http.Client{Timeout: 5 * time.Second}
	streamURL := func(projectID, value string) string {
		return baseURL() + "/api/v1/projects/" + projectID + "/stream?ticket=" + value
	}

	// A ticket for A presented to B is rejected before the membership check
	// and is consumed, so it cannot be retried against A.
	resp, err := client.Get(streamURL(projectB, ticket))
	require.NoError(t, err)
	body := isoReadRaw(t, resp, http.StatusForbidden)
	assert.Contains(t, string(body), "TICKET_PROJECT_MISMATCH")

	resp, err = client.Get(streamURL(projectA, ticket))
	require.NoError(t, err)
	body = isoReadRaw(t, resp, http.StatusUnauthorized)
	assert.Contains(t, string(body), "TICKET_INVALID")

	// A fresh ticket opens the project-A stream.
	ticket, _ = issueTicket()
	resp, err = client.Get(streamURL(projectA, ticket))
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Contains(t, resp.Header.Get("Content-Type"), "text/event-stream")
	require.NoError(t, resp.Body.Close())

	// That successful ticket is also single-use.
	resp, err = client.Get(streamURL(projectA, ticket))
	require.NoError(t, err)
	body = isoReadRaw(t, resp, http.StatusUnauthorized)
	assert.Contains(t, string(body), "TICKET_INVALID")
}

func isoArgoPayload(t *testing.T, appName, projectID string) []byte {
	t.Helper()
	payload, err := json.Marshal(map[string]any{
		"app": map[string]any{
			"metadata": map[string]string{"name": appName},
			"status": map[string]any{
				"sync":   map[string]string{"status": "Synced"},
				"health": map[string]string{"status": "Healthy"},
			},
		},
		"project_id": projectID,
	})
	require.NoError(t, err)
	return payload
}

func isoArgoPost(t *testing.T, body []byte, token string) *http.Response {
	t.Helper()
	headers := map[string]string{}
	if token != "" {
		headers["Authorization"] = "Bearer " + token
	}
	return postRaw(t, "/api/v1/webhooks/argocd", body, headers)
}

// TestProjectIsolation_WebhookBinding proves that repository tokens are
// mandatory, that a delivery cannot redirect an observation to another project,
// and that Argo CD resolves applications by name instead of trusting a payload
// project ID.
func TestProjectIsolation_WebhookBinding(t *testing.T) {
	skipIfNoStack(t)
	admin := isoAdminToken(t)

	marker := fmt.Sprintf("ZuluWebhook%d", time.Now().UnixNano())
	projectA := createProject(t, admin, "OPS Webhook Alpha "+marker)
	projectB := createProject(t, admin, "OPS Webhook Beta "+marker)
	appA := isoProjectAppName(t, admin, projectA)
	appB := isoProjectAppName(t, admin, projectB)

	var repo struct {
		ID           string `json:"id"`
		WebhookToken string `json:"webhook_token"`
	}
	repoPayload := isoCall(t, http.MethodPost, "/api/v1/projects/"+projectA+"/repositories", admin,
		map[string]string{"name": "isolation-repo"}, http.StatusCreated)
	require.NoError(t, json.Unmarshal(repoPayload, &repo))
	require.NotEmpty(t, repo.WebhookToken)

	gitPayload, err := json.Marshal(map[string]any{
		"ref":        "refs/heads/main",
		"after":      "abc1234567890",
		"repository": map[string]string{"full_name": "acme/demo"},
		"head_commit": map[string]any{
			"id": "abc1234567890", "message": "isolation probe",
		},
	})
	require.NoError(t, err)

	// Generic git webhooks refuse anonymous and unknown-token deliveries.
	isoReadRaw(t, postRaw(t, "/api/v1/webhooks/git/github", gitPayload, nil), http.StatusUnauthorized)
	isoReadRaw(t, postRaw(t, "/api/v1/webhooks/git/github", gitPayload,
		map[string]string{"X-SPM-Webhook-Token": "not-a-real-token"}), http.StatusUnauthorized)

	gitBody := isoReadRaw(t, postRaw(t, "/api/v1/webhooks/git/github", gitPayload,
		map[string]string{"X-SPM-Webhook-Token": repo.WebhookToken}), http.StatusOK)
	var gitResult struct {
		ProjectID string `json:"project_id"`
	}
	require.NoError(t, json.Unmarshal(gitBody, &gitResult))
	assert.Equal(t, projectA, gitResult.ProjectID, "the repository token, not the payload, selects the project")

	revision := "iso-rev-" + marker
	cdPayload, err := json.Marshal(map[string]any{
		"app":           appA,
		"project_id":    projectA,
		"environment":   "Production",
		"sync_status":   "Synced",
		"health_status": "Healthy",
		"revision":      revision,
	})
	require.NoError(t, err)
	wrongProject, err := json.Marshal(map[string]any{
		"app":         appA,
		"project_id":  projectB,
		"environment": "Production",
		"revision":    revision,
	})
	require.NoError(t, err)
	wrongApp, err := json.Marshal(map[string]any{
		"app":         appB,
		"project_id":  projectA,
		"environment": "Production",
		"revision":    revision,
	})
	require.NoError(t, err)

	// CD webhooks also refuse anonymous and unknown-token deliveries.
	isoReadRaw(t, postRaw(t, "/api/v1/webhooks/cd/argocd", cdPayload, nil), http.StatusUnauthorized)
	isoReadRaw(t, postRaw(t, "/api/v1/webhooks/cd/argocd", cdPayload,
		map[string]string{"X-SPM-Webhook-Token": "not-a-real-token"}), http.StatusUnauthorized)

	// A valid token cannot be used to write into a different project or to
	// relabel the delivery with another application.
	body := isoReadRaw(t, postRaw(t, "/api/v1/webhooks/cd/argocd", wrongProject,
		map[string]string{"X-SPM-Webhook-Token": repo.WebhookToken}), http.StatusForbidden)
	assert.Contains(t, string(body), "PROJECT_MISMATCH")
	body = isoReadRaw(t, postRaw(t, "/api/v1/webhooks/cd/argocd", wrongApp,
		map[string]string{"X-SPM-Webhook-Token": repo.WebhookToken}), http.StatusForbidden)
	assert.Contains(t, string(body), "PROJECT_MISMATCH")

	body = isoReadRaw(t, postRaw(t, "/api/v1/webhooks/cd/argocd", cdPayload,
		map[string]string{"X-SPM-Webhook-Token": repo.WebhookToken}), http.StatusOK)
	var cdResult struct {
		DeploymentID string `json:"deployment_id"`
	}
	require.NoError(t, json.Unmarshal(body, &cdResult))
	require.NotEmpty(t, cdResult.DeploymentID)

	assert.True(t, isoWorkspaceRevision(t, admin, projectA, revision),
		"the bound project must observe the deployment")
	assert.False(t, isoWorkspaceRevision(t, admin, projectB, revision),
		"an unbound project must not observe the deployment")

	// Argo CD resolves by application name. A conflicting project ID is
	// rejected; a valid pair is accepted.
	body = isoReadRaw(t, isoArgoPost(t, isoArgoPayload(t, appA, projectB), argoCDWebhookToken()), http.StatusForbidden)
	assert.Contains(t, string(body), "PROJECT_MISMATCH")
	body = isoReadRaw(t, isoArgoPost(t, isoArgoPayload(t, appA, projectA), argoCDWebhookToken()), http.StatusOK)
	assert.Contains(t, string(body), `"status":"ok"`)

	// Unknown applications are ignored, never guessed.
	unknown := isoArgoPayload(t, "no-such-app-"+marker, "00000000-0000-0000-0000-000000000001")
	body = isoReadRaw(t, isoArgoPost(t, unknown, argoCDWebhookToken()), http.StatusOK)
	assert.Contains(t, string(body), "ignored")

	// Two projects that slug to the same application name are ambiguous and
	// must be ignored rather than resolved to whichever row is returned first.
	duplicateBase := fmt.Sprintf("OPS Duplicate %d", time.Now().UnixNano())
	firstDuplicate := createProject(t, admin, duplicateBase)
	secondDuplicate := createProject(t, admin, strings.Replace(duplicateBase, " ", "  ", 1))
	ambiguousApp := isoProjectAppName(t, admin, firstDuplicate)
	require.Equal(t, ambiguousApp, isoProjectAppName(t, admin, secondDuplicate),
		"the fixture requires two projects with the same application name")
	body = isoReadRaw(t, isoArgoPost(t, isoArgoPayload(t, ambiguousApp, ""), argoCDWebhookToken()), http.StatusOK)
	assert.Contains(t, string(body), "ignored")
}

// TestProjectIsolation_AIContext proves that semantic search and RAG answers
// aggregate only the route project's documents, even when a query term exists
// solely in another project.
func TestProjectIsolation_AIContext(t *testing.T) {
	skipIfNoStack(t)
	admin := isoAdminToken(t)

	markerA := fmt.Sprintf("ZuluAiAlpha%d", time.Now().UnixNano())
	markerB := fmt.Sprintf("ZuluAiBeta%d", time.Now().UnixNano())
	projectA := createProject(t, admin, "OPS AI Alpha "+markerA)
	projectB := createProject(t, admin, "OPS AI Beta "+markerB)

	epicA := isoCreateEpic(t, admin, projectA, "AI Epic "+markerA)
	featureA := isoCreateFeature(t, admin, projectA, epicA, "AI Feature "+markerA)
	epicB := isoCreateEpic(t, admin, projectB, "AI Epic "+markerB)
	isoCreateFeature(t, admin, projectB, epicB, "AI Feature "+markerB)

	type searchHit struct {
		ID        string `json:"id"`
		ProjectID string `json:"project_id"`
		Title     string `json:"title"`
	}
	type searchResponse struct {
		Hits []searchHit `json:"hits"`
	}

	search := func(projectID, query string) (int, searchResponse, []byte) {
		resp := do(t, http.MethodGet,
			"/api/v1/projects/"+projectID+"/ai/search?q="+query, admin, nil)
		payload, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		var parsed searchResponse
		if resp.StatusCode == http.StatusOK {
			require.NoError(t, json.Unmarshal(payload, &parsed))
		}
		return resp.StatusCode, parsed, payload
	}

	status, hitsA, payload := search(projectA, markerA)
	if status == http.StatusServiceUnavailable {
		t.Skipf("AI service is not configured: %s", payload)
	}
	require.Equal(t, http.StatusOK, status, "AI search failed: %s", payload)
	require.NotEmpty(t, hitsA.Hits, "the marker should match project A's feature")
	foundMarker := false
	for _, hit := range hitsA.Hits {
		assert.Equal(t, projectA, hit.ProjectID, "AI search leaked a document from another project")
		if strings.Contains(hit.Title, markerA) {
			foundMarker = true
		}
	}
	assert.True(t, foundMarker, "project A's own feature should be searchable")

	status, hitsB, payload := search(projectB, markerA)
	require.Equal(t, http.StatusOK, status, "AI search failed: %s", payload)
	for _, hit := range hitsB.Hits {
		assert.Equal(t, projectB, hit.ProjectID, "AI search leaked a document from another project")
		assert.NotContains(t, hit.ID, featureA)
	}

	askPayload := isoCall(t, http.MethodPost, "/api/v1/projects/"+projectB+"/ai/ask", admin,
		map[string]string{"question": markerA}, http.StatusOK)
	var answer struct {
		Citations []struct {
			ID string `json:"id"`
		} `json:"citations"`
	}
	require.NoError(t, json.Unmarshal(askPayload, &answer))
	for _, citation := range answer.Citations {
		assert.NotEqual(t, featureA, citation.ID,
			"project B's answer must not cite project A's feature")
	}
}
