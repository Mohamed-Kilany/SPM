package metrics

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	dto "github.com/prometheus/client_model/go"
)

func newTestRegistry() *Registry {
	return New(BuildInfo{Version: "1.2.3", Commit: "abc123", BuiltAt: "2026-11-20T00:00:00Z"})
}

func family(t *testing.T, registry *Registry, name string) *dto.MetricFamily {
	t.Helper()
	families, err := registry.Gatherer().Gather()
	if err != nil {
		t.Fatalf("gather metrics: %v", err)
	}
	for _, candidate := range families {
		if candidate.GetName() == name {
			return candidate
		}
	}
	t.Fatalf("metric family %q not found", name)
	return nil
}

func labelValue(metric *dto.Metric, name string) string {
	for _, label := range metric.GetLabel() {
		if label.GetName() == name {
			return label.GetValue()
		}
	}
	return ""
}

func TestHTTPMiddlewareUsesRouteTemplate(t *testing.T) {
	gin.SetMode(gin.TestMode)
	registry := newTestRegistry()
	router := gin.New()
	router.Use(registry.HTTPMiddleware())
	router.GET("/api/v1/projects/:id/items/:itemId", func(c *gin.Context) {
		c.Status(http.StatusNoContent)
	})

	request := httptest.NewRequest(http.MethodGet, "/api/v1/projects/6c1f9b2e-4a55-4d7a-9f11-2b5f7d3c8a10/items/raw-secret-id", nil)
	router.ServeHTTP(httptest.NewRecorder(), request)

	found := false
	for _, metric := range family(t, registry, "spm_http_requests_total").GetMetric() {
		route := labelValue(metric, "route")
		if strings.Contains(route, "6c1f9b2e") || strings.Contains(route, "raw-secret-id") {
			t.Fatalf("route label leaked a raw identifier: %q", route)
		}
		if route == "/api/v1/projects/:id/items/:itemId" {
			found = true
			if got := labelValue(metric, "method"); got != http.MethodGet {
				t.Errorf("method label = %q, want GET", got)
			}
			if got := labelValue(metric, "status"); got != "204" {
				t.Errorf("status label = %q, want 204", got)
			}
		}
	}
	if !found {
		t.Fatal("route template was not recorded")
	}
}

func TestHTTPMiddlewareMarksUnmatchedRoutes(t *testing.T) {
	gin.SetMode(gin.TestMode)
	registry := newTestRegistry()
	router := gin.New()
	router.Use(registry.HTTPMiddleware())

	router.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/does-not-exist/42", nil))

	found := false
	for _, metric := range family(t, registry, "spm_http_requests_total").GetMetric() {
		if labelValue(metric, "route") == "unmatched" && labelValue(metric, "status") == "404" {
			found = true
		}
	}
	if !found {
		t.Fatal("unmatched route was not recorded with a bounded label")
	}
}

func TestScrapeReturnsPrometheusTextAndBuildInfo(t *testing.T) {
	registry := newTestRegistry()
	response := httptest.NewRecorder()
	registry.Handler("").ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/metrics", nil))

	if response.Code != http.StatusOK {
		t.Fatalf("GET /metrics = %d, want 200", response.Code)
	}
	if contentType := response.Header().Get("Content-Type"); !strings.HasPrefix(contentType, "text/plain") {
		t.Fatalf("Content-Type = %q, want text/plain", contentType)
	}
	body := response.Body.String()
	for _, expected := range []string{
		"spm_build_info",
		`version="1.2.3"`,
		`commit="abc123"`,
		`component="api"`,
		"go_goroutines",
		"process_start_time_seconds",
	} {
		if !strings.Contains(body, expected) {
			t.Errorf("scrape output is missing %q", expected)
		}
	}
}

func TestScrapeTokenIsRequiredWhenConfigured(t *testing.T) {
	registry := newTestRegistry()
	handler := registry.Handler("s3cret")

	unauthorized := httptest.NewRecorder()
	handler.ServeHTTP(unauthorized, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if unauthorized.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated GET /metrics = %d, want 401", unauthorized.Code)
	}
	if unauthorized.Header().Get("WWW-Authenticate") == "" {
		t.Error("401 response is missing WWW-Authenticate")
	}

	authorized := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	request.Header.Set("Authorization", "Bearer s3cret")
	handler.ServeHTTP(authorized, request)
	if authorized.Code != http.StatusOK {
		t.Fatalf("authenticated GET /metrics = %d, want 200", authorized.Code)
	}
}

func TestNilRegistryIsSafe(t *testing.T) {
	var registry *Registry
	registry.ObserveDependency("gitea", http.MethodGet, "200", time.Millisecond)
	registry.ObserveAI("/ask", time.Millisecond, nil)
	registry.ObserveReconcile("argocd", time.Millisecond, errors.New("boom"))
	registry.ObserveArgoApplications(3, 1, 1)
	registry.ObservePullRequestMerge("merge", "merged", time.Millisecond)
	registry.ObserveAuditWrite(time.Millisecond, nil)
	registry.ObserveAuditVerification(true)
	registry.ObserveAuditChecked(10)
	registry.ObserveAuditPruned(1)
	registry.RegisterPool(nil)
	registry.RegisterNATS(nil)
	registry.RegisterSSE(nil)

	response := httptest.NewRecorder()
	registry.Handler("").ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("nil registry handler = %d, want 503", response.Code)
	}
}

func TestSSEGaugeReadsCurrentCount(t *testing.T) {
	registry := newTestRegistry()
	active := 3
	registry.RegisterSSE(func() int { return active })

	found := family(t, registry, "spm_sse_connections_active").GetMetric()
	if len(found) != 1 || found[0].GetGauge().GetValue() != 3 {
		t.Fatalf("sse gauge = %+v, want 3", found)
	}
}

func TestReconcileAndAIOutcomes(t *testing.T) {
	registry := newTestRegistry()
	registry.ObserveReconcile("gitea-actions", 250*time.Millisecond, nil)
	registry.ObserveReconcile("argocd", 100*time.Millisecond, errors.New("unavailable"))
	registry.ObserveAI("/ask", 300*time.Millisecond, nil)
	registry.ObserveAI("/ask", 50*time.Millisecond, errors.New("timeout"))

	reconcile := family(t, registry, "spm_delivery_reconcile_runs_total")
	if len(reconcile.GetMetric()) != 2 {
		t.Fatalf("reconcile runs = %d, want 2", len(reconcile.GetMetric()))
	}
	ai := family(t, registry, "spm_ai_requests_total")
	if len(ai.GetMetric()) != 2 {
		t.Fatalf("AI requests = %d, want 2", len(ai.GetMetric()))
	}
	lastSuccess := family(t, registry, "spm_delivery_reconcile_last_success_timestamp_seconds")
	if len(lastSuccess.GetMetric()) != 1 {
		t.Fatalf("last success = %d series, want only the successful source", len(lastSuccess.GetMetric()))
	}
	if labelValue(lastSuccess.GetMetric()[0], "source") != "gitea-actions" {
		t.Errorf("last success source = %q, want gitea-actions", labelValue(lastSuccess.GetMetric()[0], "source"))
	}
}

func TestArgoApplicationGauges(t *testing.T) {
	registry := newTestRegistry()
	registry.ObserveArgoApplications(5, 2, 1)

	for name, want := range map[string]float64{
		"spm_delivery_argocd_applications":          5,
		"spm_delivery_argocd_applications_drifted":  2,
		"spm_delivery_argocd_applications_degraded": 1,
	} {
		metrics := family(t, registry, name).GetMetric()
		if len(metrics) != 1 || metrics[0].GetGauge().GetValue() != want {
			t.Errorf("%s = %+v, want %v", name, metrics, want)
		}
	}
}

func TestAuthzInvalidationCounter(t *testing.T) {
	registry := newTestRegistry()
	registry.ObserveAuthzInvalidation("user", "member_removed")
	registry.ObserveAuthzInvalidation("user", "member_removed")
	registry.ObserveAuthzInvalidation("project", "project_archived")

	invalidations := family(t, registry, "spm_authz_invalidations_total")
	if len(invalidations.GetMetric()) != 2 {
		t.Fatalf("invalidation series = %d, want 2", len(invalidations.GetMetric()))
	}
	var userTotal float64
	for _, metric := range invalidations.GetMetric() {
		if labelValue(metric, "scope") == "user" && labelValue(metric, "reason") == "member_removed" {
			userTotal = metric.GetCounter().GetValue()
		}
	}
	if userTotal != 2 {
		t.Fatalf("user/member_removed total = %v, want 2", userTotal)
	}
}

func TestPlanningConflictCounter(t *testing.T) {
	registry := newTestRegistry()
	registry.ObservePlanningConflict("prd")
	registry.ObservePlanningConflict("prd")
	registry.ObservePlanningConflict("work item")

	conflicts := family(t, registry, "spm_planning_conflicts_total")
	if len(conflicts.GetMetric()) != 2 {
		t.Fatalf("conflict series = %d, want 2", len(conflicts.GetMetric()))
	}
	var prdTotal float64
	for _, metric := range conflicts.GetMetric() {
		if labelValue(metric, "resource") == "prd" {
			prdTotal = metric.GetCounter().GetValue()
		}
	}
	if prdTotal != 2 {
		t.Fatalf("prd conflicts = %v, want 2", prdTotal)
	}
}

func TestBoardMoveFailureCounter(t *testing.T) {
	registry := newTestRegistry()
	registry.ObserveBoardMoveFailure("conflict")
	registry.ObserveBoardMoveFailure("conflict")
	registry.ObserveBoardMoveFailure("wip")
	registry.ObserveBoardMoveFailure("user-supplied-value")

	failures := family(t, registry, "spm_board_move_failures_total")
	if len(failures.GetMetric()) != 3 {
		t.Fatalf("move failure series = %d, want conflict, wip and error", len(failures.GetMetric()))
	}
	values := map[string]float64{}
	for _, metric := range failures.GetMetric() {
		values[labelValue(metric, "reason")] = metric.GetCounter().GetValue()
	}
	if values["conflict"] != 2 || values["wip"] != 1 || values["error"] != 1 {
		t.Fatalf("move failure values = %v, want conflict=2 wip=1 error=1", values)
	}
}

func TestTestRunCompletionCounter(t *testing.T) {
	registry := newTestRegistry()
	registry.ObserveTestRunCompleted("passed")
	registry.ObserveTestRunCompleted("passed")
	registry.ObserveTestRunCompleted("failed")
	registry.ObserveTestRunCompleted("unknown")

	completions := family(t, registry, "spm_test_runs_completed_total")
	if len(completions.GetMetric()) != 3 {
		t.Fatalf("completion series = %d, want passed, failed and incomplete", len(completions.GetMetric()))
	}
	values := map[string]float64{}
	for _, metric := range completions.GetMetric() {
		values[labelValue(metric, "outcome")] = metric.GetCounter().GetValue()
	}
	if values["passed"] != 2 || values["failed"] != 1 || values["incomplete"] != 1 {
		t.Fatalf("completion values = %v, want passed=2 failed=1 incomplete=1", values)
	}
}

func TestDeliveryGovernanceMetrics(t *testing.T) {
	registry := newTestRegistry()
	registry.ObserveDeliveryPromotion("requested")
	registry.ObserveDeliveryPromotion("approved")
	registry.ObserveDeliveryPromotion("completed")
	registry.ObserveDeliveryPromotion("failed")
	registry.ObserveDeliveryPromotion("unbounded-user-value")
	registry.ObserveDeliveryRollback("requested")
	registry.ObserveDeliveryRollback("failed")
	registry.ObserveDeliveryRollback("made-up")

	promotions := family(t, registry, "spm_delivery_promotions_total")
	if len(promotions.GetMetric()) != 5 {
		t.Fatalf("promotion series = %d, want 5 bounded events", len(promotions.GetMetric()))
	}
	promotionValues := map[string]float64{}
	for _, metric := range promotions.GetMetric() {
		promotionValues[labelValue(metric, "event")] = metric.GetCounter().GetValue()
	}
	if promotionValues["requested"] != 1 || promotionValues["approved"] != 1 ||
		promotionValues["completed"] != 1 || promotionValues["failed"] != 1 ||
		promotionValues["other"] != 1 {
		t.Fatalf("promotion values = %v", promotionValues)
	}
	rollbacks := family(t, registry, "spm_delivery_rollbacks_total")
	if len(rollbacks.GetMetric()) != 3 {
		t.Fatalf("rollback series = %d, want 3 bounded events", len(rollbacks.GetMetric()))
	}
	rollbackValues := map[string]float64{}
	for _, metric := range rollbacks.GetMetric() {
		rollbackValues[labelValue(metric, "event")] = metric.GetCounter().GetValue()
	}
	if rollbackValues["requested"] != 1 || rollbackValues["failed"] != 1 ||
		rollbackValues["other"] != 1 {
		t.Fatalf("rollback values = %v", rollbackValues)
	}
}

func TestEventOutboxMetrics(t *testing.T) {
	registry := newTestRegistry()
	registry.ObserveOutboxEvent("event", "enqueued")
	registry.ObserveOutboxEvent("sse_update", "published")
	registry.ObserveOutboxEvent("unbounded-kind", "unbounded-result")
	registry.RegisterEventOutbox(
		func() int64 { return 3 },
		func() int64 { return 2 },
	)

	counters := family(t, registry, "spm_event_outbox_events_total")
	if len(counters.GetMetric()) != 3 {
		t.Fatalf("outbox series = %d, want 3 bounded label pairs", len(counters.GetMetric()))
	}
	values := map[string]float64{}
	for _, metric := range counters.GetMetric() {
		key := labelValue(metric, "kind") + "/" + labelValue(metric, "result")
		values[key] = metric.GetCounter().GetValue()
	}
	if values["event/enqueued"] != 1 || values["sse_update/published"] != 1 || values["other/other"] != 1 {
		t.Fatalf("outbox values = %v", values)
	}

	pending := family(t, registry, "spm_event_outbox_pending")
	if got := pending.GetMetric()[0].GetGauge().GetValue(); got != 3 {
		t.Fatalf("pending gauge = %v, want 3", got)
	}
	dead := family(t, registry, "spm_event_outbox_dead")
	if got := dead.GetMetric()[0].GetGauge().GetValue(); got != 2 {
		t.Fatalf("dead gauge = %v, want 2", got)
	}

	// Nil receivers stay safe for package-level callers and tests.
	var nilRegistry *Registry
	nilRegistry.ObserveOutboxEvent("event", "published")
	nilRegistry.RegisterEventOutbox(nil, nil)
}

func TestPullRequestMergeMetrics(t *testing.T) {
	registry := newTestRegistry()
	registry.ObservePullRequestMerge("merge", "merged", 2*time.Second)
	registry.ObservePullRequestMerge("squash", "blocked", 10*time.Millisecond)
	registry.ObservePullRequestMerge("rebase", "conflict", 25*time.Millisecond)
	registry.ObservePullRequestMerge("merge", "failed", 10*time.Millisecond)
	registry.ObservePullRequestMerge("squash", "already_merged", 0)
	registry.ObservePullRequestMerge("octopus", "unknown", -time.Second)

	merges := family(t, registry, "spm_pr_merges_total")
	values := map[string]float64{}
	for _, metric := range merges.GetMetric() {
		values[labelValue(metric, "method")+":"+labelValue(metric, "result")] = metric.GetCounter().GetValue()
	}
	if values["merge:merged"] != 1 || values["squash:blocked"] != 1 || values["rebase:conflict"] != 1 ||
		values["merge:failed"] != 1 || values["squash:already_merged"] != 1 || values["other:other"] != 1 {
		t.Fatalf("merge counter values = %v", values)
	}
	histogram := family(t, registry, "spm_pr_merge_duration_seconds")
	if len(histogram.GetMetric()) != 4 {
		t.Fatalf("merge duration series = %d, want merge, squash, rebase and other", len(histogram.GetMetric()))
	}
}

func TestPullRequestReviewMetrics(t *testing.T) {
	registry := newTestRegistry()
	registry.ObservePullRequestReview("approved", "submitted", 90*time.Second)
	registry.ObservePullRequestReview("changes_requested", "submitted", 45*time.Second)
	registry.ObservePullRequestReview("approved", "rejected", 0)
	registry.ObservePullRequestReview("changes_requested", "dismissed", 0)
	registry.ObservePullRequestReview("unbounded", "unknown", time.Second)

	reviews := family(t, registry, "spm_pr_reviews_total")
	if len(reviews.GetMetric()) != 5 {
		t.Fatalf("review series = %d, want 5 bounded combinations", len(reviews.GetMetric()))
	}
	values := map[string]float64{}
	for _, metric := range reviews.GetMetric() {
		values[labelValue(metric, "state")+":"+labelValue(metric, "result")] = metric.GetCounter().GetValue()
	}
	if values["approved:submitted"] != 1 || values["changes_requested:submitted"] != 1 ||
		values["approved:rejected"] != 1 || values["changes_requested:dismissed"] != 1 ||
		values["other:other"] != 1 {
		t.Fatalf("review values = %v", values)
	}
	latency := family(t, registry, "spm_pr_review_latency_seconds")
	if len(latency.GetMetric()) != 2 {
		t.Fatalf("latency series = %d, want approved and changes_requested submissions only", len(latency.GetMetric()))
	}
}

func TestCodeSearchMetrics(t *testing.T) {
	registry := newTestRegistry()
	registry.ObserveCodeSearchQuery("ok", 120*time.Millisecond)
	registry.ObserveCodeSearchQuery("empty", 8*time.Millisecond)
	registry.ObserveCodeSearchQuery("unbounded-user-value", 3*time.Millisecond)
	registry.ObserveCodeSearchIndex("manual", "success", time.Second)
	registry.ObserveCodeSearchIndex("scheduled", "skipped", 2*time.Millisecond)
	registry.ObserveCodeSearchIndex("scheduled", "unknown", 3*time.Millisecond)

	queries := family(t, registry, "spm_code_search_queries_total")
	if len(queries.GetMetric()) != 3 {
		t.Fatalf("query series = %d, want ok, empty and error", len(queries.GetMetric()))
	}
	values := map[string]float64{}
	for _, metric := range queries.GetMetric() {
		values[labelValue(metric, "result")] = metric.GetCounter().GetValue()
	}
	if values["ok"] != 1 || values["empty"] != 1 || values["error"] != 1 {
		t.Fatalf("query results = %v", values)
	}
	queryLatency := family(t, registry, "spm_code_search_query_duration_seconds")
	if len(queryLatency.GetMetric()) != 3 {
		t.Fatalf("query latency series = %d, want 3", len(queryLatency.GetMetric()))
	}
	runs := family(t, registry, "spm_code_search_index_runs_total")
	if len(runs.GetMetric()) != 3 {
		t.Fatalf("index run series = %d, want manual/success, scheduled/skipped and scheduled/error", len(runs.GetMetric()))
	}
	indexLatency := family(t, registry, "spm_code_search_index_duration_seconds")
	if len(indexLatency.GetMetric()) != 2 {
		t.Fatalf("index latency series = %d, want manual and scheduled", len(indexLatency.GetMetric()))
	}
}

func TestAuditMetrics(t *testing.T) {
	registry := newTestRegistry()
	registry.ObserveAuditWrite(10*time.Millisecond, nil)
	registry.ObserveAuditWrite(20*time.Millisecond, errors.New("write failed"))
	registry.ObserveAuditVerification(false)
	registry.ObserveAuditChecked(42)
	registry.ObserveAuditPruned(2)

	writes := family(t, registry, "spm_audit_writes_total")
	if len(writes.GetMetric()) != 2 {
		t.Fatalf("audit write series = %d, want success and failure", len(writes.GetMetric()))
	}
	var success float64
	for _, metric := range writes.GetMetric() {
		if labelValue(metric, "outcome") == "success" {
			success = metric.GetCounter().GetValue()
		}
	}
	if success != 1 {
		t.Fatalf("successful audit writes = %v, want 1", success)
	}
	if got := family(t, registry, "spm_audit_chain_valid").GetMetric()[0].GetGauge().GetValue(); got != 0 {
		t.Errorf("chain valid gauge = %v, want 0", got)
	}
	if got := family(t, registry, "spm_audit_chain_rows_checked").GetMetric()[0].GetGauge().GetValue(); got != 42 {
		t.Errorf("rows checked = %v, want 42", got)
	}
	if got := family(t, registry, "spm_audit_partitions_pruned_total").GetMetric()[0].GetCounter().GetValue(); got != 2 {
		t.Errorf("partitions pruned = %v, want 2", got)
	}
}

func TestInstrumentTransportRecordsDependency(t *testing.T) {
	registry := newTestRegistry()
	previous := Default()
	SetDefault(registry)
	defer SetDefault(previous)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusAccepted)
	}))
	defer server.Close()

	client := &http.Client{Transport: InstrumentTransport("gitea", nil)}
	response, err := client.Get(server.URL + "/api/v1/repos/spm/demo")
	if err != nil {
		t.Fatalf("GET fake dependency: %v", err)
	}
	response.Body.Close()

	found := false
	for _, metric := range family(t, registry, "spm_dependency_requests_total").GetMetric() {
		if labelValue(metric, "dependency") == "gitea" &&
			labelValue(metric, "method") == http.MethodGet &&
			labelValue(metric, "status") == "202" {
			found = true
		}
	}
	if !found {
		t.Fatal("dependency request was not recorded")
	}
}
