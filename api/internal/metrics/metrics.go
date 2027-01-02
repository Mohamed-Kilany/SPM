// Package metrics owns the Prometheus collectors and the process-wide
// recorder for the SPM API. The endpoint is deliberately served by a separate
// internal listener; the public API router never exposes /metrics.
package metrics

import (
	"crypto/subtle"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nats-io/nats.go"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// BuildInfo is the release metadata exported as spm_build_info.
type BuildInfo struct {
	Version string
	Commit  string
	BuiltAt string
}

// Registry holds every SPM collector and the isolated Prometheus registry they
// are registered on. Methods are safe to call on a nil receiver so packages
// that record metrics can stay usable in tests and command-line tools.
type Registry struct {
	gatherer *prometheus.Registry

	httpRequests *prometheus.CounterVec
	httpDuration *prometheus.HistogramVec
	httpInFlight prometheus.Gauge

	dependencyRequests *prometheus.CounterVec
	dependencyDuration *prometheus.HistogramVec

	aiRequests *prometheus.CounterVec
	aiDuration *prometheus.HistogramVec

	reconcileRuns        *prometheus.CounterVec
	reconcileDuration    *prometheus.HistogramVec
	reconcileLastSuccess *prometheus.GaugeVec

	argocdApplications         prometheus.Gauge
	argocdApplicationsDrifted  prometheus.Gauge
	argocdApplicationsDegraded prometheus.Gauge

	authzInvalidations *prometheus.CounterVec
	planningConflicts  *prometheus.CounterVec
	boardMoveFailures  *prometheus.CounterVec

	authSessionEvents *prometheus.CounterVec

	testRunCompletions *prometheus.CounterVec

	prReviews       *prometheus.CounterVec
	prReviewLatency *prometheus.HistogramVec
	prMerges        *prometheus.CounterVec
	prMergeDuration *prometheus.HistogramVec

	codeSearchQueries       *prometheus.CounterVec
	codeSearchQueryDuration *prometheus.HistogramVec
	codeSearchIndexRuns     *prometheus.CounterVec
	codeSearchIndexDuration *prometheus.HistogramVec

	webhookDeliveries      *prometheus.CounterVec
	webhookDeliveryLatency *prometheus.HistogramVec

	deliveryPromotions *prometheus.CounterVec
	deliveryRollbacks  *prometheus.CounterVec
	outboxEvents       *prometheus.CounterVec

	auditWrites            *prometheus.CounterVec
	auditWriteDuration     prometheus.Histogram
	auditChainValid        prometheus.Gauge
	auditChainChecked      prometheus.Gauge
	auditChainLastVerified prometheus.Gauge
	auditPartitions        prometheus.Counter

	migrationDuration    *prometheus.HistogramVec
	migrationLastSuccess prometheus.Gauge
}

var defaultRegistry atomic.Pointer[Registry]

// SetDefault installs the process-wide registry used by client libraries that
// do not receive the registry through their constructors.
func SetDefault(registry *Registry) {
	defaultRegistry.Store(registry)
}

// Default returns the process-wide registry, or nil when metrics are not
// initialized. Every method on Registry tolerates nil.
func Default() *Registry {
	return defaultRegistry.Load()
}

// New creates a registry with the SPM RED metrics, build metadata and the Go
// runtime collectors.
func New(info BuildInfo) *Registry {
	registry := prometheus.NewRegistry()
	metrics := &Registry{
		gatherer: registry,
		httpRequests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "spm_http_requests_total",
			Help: "Total HTTP requests by method, route template and status code.",
		}, []string{"method", "route", "status"}),
		httpDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "spm_http_request_duration_seconds",
			Help:    "HTTP request latency by method and route template.",
			Buckets: prometheus.DefBuckets,
		}, []string{"method", "route"}),
		httpInFlight: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "spm_http_requests_in_flight",
			Help: "HTTP requests currently being served.",
		}),
		dependencyRequests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "spm_dependency_requests_total",
			Help: "Outbound dependency requests by dependency, method and status code.",
		}, []string{"dependency", "method", "status"}),
		dependencyDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "spm_dependency_request_duration_seconds",
			Help:    "Outbound dependency latency by dependency and method.",
			Buckets: []float64{0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30},
		}, []string{"dependency", "method"}),
		aiRequests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "spm_ai_requests_total",
			Help: "AI service requests by bounded operation and outcome.",
		}, []string{"operation", "outcome"}),
		aiDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "spm_ai_request_duration_seconds",
			Help:    "AI service latency by bounded operation.",
			Buckets: []float64{0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30},
		}, []string{"operation"}),
		reconcileRuns: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "spm_delivery_reconcile_runs_total",
			Help: "Delivery reconciliation runs by source and result.",
		}, []string{"source", "result"}),
		reconcileDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "spm_delivery_reconcile_duration_seconds",
			Help:    "Delivery reconciliation latency by source.",
			Buckets: []float64{0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60},
		}, []string{"source"}),
		reconcileLastSuccess: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "spm_delivery_reconcile_last_success_timestamp_seconds",
			Help: "Unix timestamp of the last successful delivery reconciliation by source.",
		}, []string{"source"}),
		argocdApplications: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "spm_delivery_argocd_applications",
			Help: "Argo CD Applications observed in the last successful reconciliation.",
		}),
		argocdApplicationsDrifted: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "spm_delivery_argocd_applications_drifted",
			Help: "Observed Argo CD Applications whose sync status is OutOfSync.",
		}),
		argocdApplicationsDegraded: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "spm_delivery_argocd_applications_degraded",
			Help: "Observed Argo CD Applications whose health is Degraded or Missing.",
		}),
		authzInvalidations: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "spm_authz_invalidations_total",
			Help: "Authorization invalidations published by scope and reason.",
		}, []string{"scope", "reason"}),
		authSessionEvents: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "spm_auth_session_events_total",
			Help: "Session lifecycle events by bounded event name.",
		}, []string{"event"}),
		planningConflicts: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "spm_planning_conflicts_total",
			Help: "Rejected optimistic-concurrency writes by planning resource.",
		}, []string{"resource"}),
		boardMoveFailures: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "spm_board_move_failures_total",
			Help: "Rejected or failed board moves by bounded reason.",
		}, []string{"reason"}),
		testRunCompletions: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "spm_test_runs_completed_total",
			Help: "Completed test runs by outcome: passed, failed or incomplete.",
		}, []string{"outcome"}),
		prReviews: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "spm_pr_reviews_total",
			Help: "Pull request review actions by bounded state and result.",
		}, []string{"state", "result"}),
		prReviewLatency: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "spm_pr_review_latency_seconds",
			Help:    "Time from pull request creation to a submitted review by bounded state.",
			Buckets: []float64{60, 300, 900, 3600, 14400, 43200, 86400, 259200, 604800},
		}, []string{"state"}),
		prMerges: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "spm_pr_merges_total",
			Help: "Pull request merge attempts by bounded method and result.",
		}, []string{"method", "result"}),
		prMergeDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "spm_pr_merge_duration_seconds",
			Help:    "Pull request merge request latency by bounded method.",
			Buckets: []float64{0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30},
		}, []string{"method"}),
		codeSearchQueries: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "spm_code_search_queries_total",
			Help: "Code search queries by bounded outcome.",
		}, []string{"result"}),
		codeSearchQueryDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "spm_code_search_query_duration_seconds",
			Help:    "Code search query latency including snippet extraction.",
			Buckets: []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2},
		}, []string{"result"}),
		codeSearchIndexRuns: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "spm_code_search_index_runs_total",
			Help: "Code search index runs by trigger and bounded result.",
		}, []string{"trigger", "result"}),
		codeSearchIndexDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "spm_code_search_index_duration_seconds",
			Help:    "Code search index run latency by trigger.",
			Buckets: []float64{0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 120},
		}, []string{"trigger"}),
		webhookDeliveries: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "spm_webhook_deliveries_total",
			Help: "Inbound webhook deliveries by source and bounded outcome.",
		}, []string{"source", "result"}),
		webhookDeliveryLatency: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "spm_webhook_delivery_duration_seconds",
			Help:    "Inbound webhook processing latency by source.",
			Buckets: []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30},
		}, []string{"source"}),
		deliveryPromotions: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "spm_delivery_promotions_total",
			Help: "Delivery promotion events by bounded event name.",
		}, []string{"event"}),
		deliveryRollbacks: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "spm_delivery_rollbacks_total",
			Help: "Delivery rollback events by bounded event name.",
		}, []string{"event"}),
		outboxEvents: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "spm_event_outbox_events_total",
			Help: "Transactional outbox lifecycle events by bounded kind and result.",
		}, []string{"kind", "result"}),
		auditWrites: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "spm_audit_writes_total",
			Help: "Audit log writes by outcome.",
		}, []string{"outcome"}),
		auditWriteDuration: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name:    "spm_audit_write_duration_seconds",
			Help:    "Audit log write latency.",
			Buckets: []float64{0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1},
		}),
		auditChainValid: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "spm_audit_chain_valid",
			Help: "1 when the last audit chain verification passed, 0 otherwise.",
		}),
		auditChainChecked: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "spm_audit_chain_rows_checked",
			Help: "Rows examined by the last audit chain verification.",
		}),
		auditChainLastVerified: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "spm_audit_chain_last_verified_timestamp_seconds",
			Help: "Unix timestamp of the last audit chain verification.",
		}),
		auditPartitions: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "spm_audit_partitions_pruned_total",
			Help: "Expired audit partitions removed by the audited retention job.",
		}),
		migrationDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "spm_migration_duration_seconds",
			Help:    "Applied database migration duration by version and status.",
			Buckets: []float64{0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 120, 300},
		}, []string{"version", "status"}),
		migrationLastSuccess: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "spm_migration_last_success_timestamp_seconds",
			Help: "Unix timestamp of the last successful migration.",
		}),
	}

	buildInfo := prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "spm_build_info",
		Help: "Build metadata for the running API process; the value is always 1.",
	}, []string{"component", "version", "commit", "built_at"})
	buildInfo.WithLabelValues(
		"api",
		valueOr(info.Version, "dev"),
		valueOr(info.Commit, "none"),
		valueOr(info.BuiltAt, "unknown"),
	).Set(1)

	registry.MustRegister(
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
		buildInfo,
		metrics.httpRequests,
		metrics.httpDuration,
		metrics.httpInFlight,
		metrics.dependencyRequests,
		metrics.dependencyDuration,
		metrics.aiRequests,
		metrics.aiDuration,
		metrics.reconcileRuns,
		metrics.reconcileDuration,
		metrics.reconcileLastSuccess,
		metrics.argocdApplications,
		metrics.argocdApplicationsDrifted,
		metrics.argocdApplicationsDegraded,
		metrics.authzInvalidations,
		metrics.authSessionEvents,
		metrics.planningConflicts,
		metrics.boardMoveFailures,
		metrics.testRunCompletions,
		metrics.prReviews,
		metrics.prReviewLatency,
		metrics.prMerges,
		metrics.prMergeDuration,
		metrics.codeSearchQueries,
		metrics.codeSearchQueryDuration,
		metrics.codeSearchIndexRuns,
		metrics.codeSearchIndexDuration,
		metrics.webhookDeliveries,
		metrics.webhookDeliveryLatency,
		metrics.deliveryPromotions,
		metrics.deliveryRollbacks,
		metrics.outboxEvents,
		metrics.auditWrites,
		metrics.auditWriteDuration,
		metrics.auditChainValid,
		metrics.auditChainChecked,
		metrics.auditChainLastVerified,
		metrics.auditPartitions,
		metrics.migrationDuration,
		metrics.migrationLastSuccess,
	)
	return metrics
}

func valueOr(value, fallback string) string {
	if strings.TrimSpace(value) == "" {
		return fallback
	}
	return value
}

// HTTPMiddleware records the RED metrics. The route label is Gin's registered
// template, never the raw request path, so resource IDs cannot explode metric
// cardinality or leak into the monitoring system.
func (r *Registry) HTTPMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		if r == nil {
			c.Next()
			return
		}
		started := time.Now()
		r.httpInFlight.Inc()
		c.Next()
		r.httpInFlight.Dec()

		route := c.FullPath()
		if route == "" {
			route = "unmatched"
		}
		method := c.Request.Method
		r.httpRequests.WithLabelValues(method, route, strconv.Itoa(c.Writer.Status())).Inc()
		r.httpDuration.WithLabelValues(method, route).Observe(time.Since(started).Seconds())
	}
}

// ObserveDependency records one outbound request to an external system.
func (r *Registry) ObserveDependency(dependency, method, status string, elapsed time.Duration) {
	if r == nil {
		return
	}
	r.dependencyRequests.WithLabelValues(dependency, method, status).Inc()
	r.dependencyDuration.WithLabelValues(dependency, method).Observe(elapsed.Seconds())
}

// ObserveAI records one AI service call. The operation is the fixed endpoint
// path (/semantic-search, /ask or /insights), not a user-supplied value.
func (r *Registry) ObserveAI(operation string, elapsed time.Duration, err error) {
	if r == nil {
		return
	}
	outcome := "success"
	if err != nil {
		outcome = "error"
	}
	r.aiRequests.WithLabelValues(operation, outcome).Inc()
	r.aiDuration.WithLabelValues(operation).Observe(elapsed.Seconds())
}

// ObserveReconcile records one delivery reconciliation run. Failures still
// count as runs; only a success advances the last-success timestamp.
func (r *Registry) ObserveReconcile(source string, elapsed time.Duration, err error) {
	if r == nil {
		return
	}
	result := "success"
	if err != nil {
		result = "error"
	}
	r.reconcileRuns.WithLabelValues(source, result).Inc()
	r.reconcileDuration.WithLabelValues(source).Observe(elapsed.Seconds())
	if err == nil {
		r.reconcileLastSuccess.WithLabelValues(source).SetToCurrentTime()
	}
}

// ObserveArgoApplications records the application counts from one successful
// Argo CD reconciliation. Values stay at the last successful observation when
// the provider is unavailable; the reconcile last-success timestamp exposes
// staleness separately.
func (r *Registry) ObserveArgoApplications(total, drifted, degraded int) {
	if r == nil {
		return
	}
	r.argocdApplications.Set(float64(total))
	r.argocdApplicationsDrifted.Set(float64(drifted))
	r.argocdApplicationsDegraded.Set(float64(degraded))
}

// ObserveAuthzInvalidation records one published authorization invalidation.
// Both labels are bounded enumerations chosen by the caller, never user input.
func (r *Registry) ObserveAuthzInvalidation(scope, reason string) {
	if r == nil {
		return
	}
	r.authzInvalidations.WithLabelValues(scope, reason).Inc()
}

// ObserveSessionEvent records one session lifecycle event. The label is a
// bounded enumeration; unknown values collapse to "other" so user input can
// never create an unbounded series.
func (r *Registry) ObserveSessionEvent(event string) {
	if r == nil {
		return
	}
	switch event {
	case "created", "refreshed", "revoked", "revoke_all", "expired", "reuse_detected", "session_limit":
	default:
		event = "other"
	}
	r.authSessionEvents.WithLabelValues(event).Inc()
}

// RegisterAuthSessions exposes the number of sessions that can currently
// authenticate. The callback is evaluated on every scrape; a failing query is
// reported as zero rather than breaking the metrics endpoint.
func (r *Registry) RegisterAuthSessions(active func() int64) {
	if r == nil || active == nil {
		return
	}
	r.gatherer.MustRegister(prometheus.NewGaugeFunc(prometheus.GaugeOpts{
		Name: "spm_auth_sessions_active",
		Help: "Sessions that can currently authenticate.",
	}, func() float64 { return float64(active()) }))
}

// ObservePlanningConflict records a rejected stale write. The resource label
// is a bounded enumeration supplied by the handler, never user input.
func (r *Registry) ObservePlanningConflict(resource string) {
	if r == nil {
		return
	}
	r.planningConflicts.WithLabelValues(resource).Inc()
}

// ObserveBoardMoveFailure records a rejected or failed work item move. The
// reason label is a bounded enumeration; unknown values collapse to "error" so
// user input can never create an unbounded series.
func (r *Registry) ObserveBoardMoveFailure(reason string) {
	if r == nil {
		return
	}
	switch reason {
	case "conflict", "wip", "invalid_transition", "invalid_request", "not_found":
	default:
		reason = "error"
	}
	r.boardMoveFailures.WithLabelValues(reason).Inc()
}

// ObserveTestRunCompleted records one run that transitioned to completed. The
// outcome label is a bounded enumeration (passed, failed or incomplete).
func (r *Registry) ObserveTestRunCompleted(outcome string) {
	if r == nil {
		return
	}
	switch outcome {
	case "passed", "failed":
	default:
		outcome = "incomplete"
	}
	r.testRunCompletions.WithLabelValues(outcome).Inc()
}

// ObservePullRequestReview records a review action and, for submitted reviews,
// the latency from pull request creation. Labels are bounded enumerations.
func (r *Registry) ObservePullRequestReview(state, result string, elapsed time.Duration) {
	if r == nil {
		return
	}
	switch state {
	case "approved", "changes_requested", "commented":
	default:
		state = "other"
	}
	switch result {
	case "submitted", "dismissed", "rejected":
	default:
		result = "other"
	}
	r.prReviews.WithLabelValues(state, result).Inc()
	if result == "submitted" && elapsed >= 0 {
		r.prReviewLatency.WithLabelValues(state).Observe(elapsed.Seconds())
	}
}

// ObservePullRequestMerge records one pull request merge attempt. Method and
// result are bounded enumerations; unknown values collapse to "other" so user
// input can never create an unbounded series.
func (r *Registry) ObservePullRequestMerge(method, result string, elapsed time.Duration) {
	if r == nil {
		return
	}
	switch method {
	case "merge", "squash", "rebase":
	default:
		method = "other"
	}
	switch result {
	case "merged", "blocked", "conflict", "failed", "already_merged":
	default:
		result = "other"
	}
	if elapsed < 0 {
		elapsed = 0
	}
	r.prMerges.WithLabelValues(method, result).Inc()
	r.prMergeDuration.WithLabelValues(method).Observe(elapsed.Seconds())
}

// ObserveCodeSearchQuery records one code search request outcome and latency.
// Labels are bounded enumerations; unknown values collapse to "error".
func (r *Registry) ObserveCodeSearchQuery(result string, elapsed time.Duration) {
	if r == nil {
		return
	}
	switch result {
	case "ok", "empty", "validation", "timeout", "forbidden", "not_found":
	default:
		result = "error"
	}
	r.codeSearchQueries.WithLabelValues(result).Inc()
	if elapsed < 0 {
		elapsed = 0
	}
	r.codeSearchQueryDuration.WithLabelValues(result).Observe(elapsed.Seconds())
}

// ObserveCodeSearchIndex records one local code search index run. Trigger is
// scheduled or manual; result is success, skipped or error.
func (r *Registry) ObserveCodeSearchIndex(trigger, result string, elapsed time.Duration) {
	if r == nil {
		return
	}
	switch trigger {
	case "scheduled":
	default:
		trigger = "manual"
	}
	switch result {
	case "success", "skipped", "error":
	default:
		result = "error"
	}
	r.codeSearchIndexRuns.WithLabelValues(trigger, result).Inc()
	if elapsed < 0 {
		elapsed = 0
	}
	r.codeSearchIndexDuration.WithLabelValues(trigger).Observe(elapsed.Seconds())
}

// ObserveWebhookDelivery records one inbound webhook outcome. The source and
// result labels are bounded enumerations supplied by the webhook package.
func (r *Registry) ObserveWebhookDelivery(source, result string, elapsed time.Duration) {
	if r == nil {
		return
	}
	r.webhookDeliveries.WithLabelValues(source, result).Inc()
	r.webhookDeliveryLatency.WithLabelValues(source).Observe(elapsed.Seconds())
}

// ObserveDeliveryPromotion records one promotion lifecycle event. The event
// label is a bounded enumeration; unknown values collapse to "other".
func (r *Registry) ObserveDeliveryPromotion(event string) {
	if r == nil {
		return
	}
	switch event {
	case "requested", "approved", "rejected", "freeze_exception", "executed", "completed", "failed", "denied":
	default:
		event = "other"
	}
	r.deliveryPromotions.WithLabelValues(event).Inc()
}

// ObserveDeliveryRollback records one rollback lifecycle event. The event
// label is a bounded enumeration; unknown values collapse to "other".
func (r *Registry) ObserveDeliveryRollback(event string) {
	if r == nil {
		return
	}
	switch event {
	case "requested", "completed", "failed", "denied":
	default:
		event = "other"
	}
	r.deliveryRollbacks.WithLabelValues(event).Inc()
}

// ObserveOutboxEvent records one outbox lifecycle outcome. Both labels are
// bounded enumerations; unknown values collapse to "other".
func (r *Registry) ObserveOutboxEvent(kind, result string) {
	if r == nil {
		return
	}
	switch kind {
	case "event", "sse_update":
	default:
		kind = "other"
	}
	switch result {
	case "enqueued", "published", "retry", "dead", "unavailable", "retried":
	default:
		result = "other"
	}
	r.outboxEvents.WithLabelValues(kind, result).Inc()
}

// RegisterEventOutbox exposes current outbox queue depth. Callbacks run on
// every scrape; errors are reported as zero by the caller.
func (r *Registry) RegisterEventOutbox(pending, dead func() int64) {
	if r == nil || pending == nil || dead == nil {
		return
	}
	r.gatherer.MustRegister(
		prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Name: "spm_event_outbox_pending",
			Help: "Outbox rows waiting to be published or retried.",
		}, func() float64 { return float64(pending()) }),
		prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Name: "spm_event_outbox_dead",
			Help: "Outbox dead-letter rows requiring an operator retry.",
		}, func() float64 { return float64(dead()) }),
	)
}

// ObserveAuditWrite records one audit persistence attempt.
func (r *Registry) ObserveAuditWrite(elapsed time.Duration, err error) {
	if r == nil {
		return
	}
	outcome := "success"
	if err != nil {
		outcome = "failure"
	}
	r.auditWrites.WithLabelValues(outcome).Inc()
	r.auditWriteDuration.Observe(elapsed.Seconds())
}

// ObserveAuditVerification records the outcome of a chain verification.
func (r *Registry) ObserveAuditVerification(ok bool) {
	if r == nil {
		return
	}
	value := 0.0
	if ok {
		value = 1
	}
	r.auditChainValid.Set(value)
	r.auditChainLastVerified.SetToCurrentTime()
}

// ObserveAuditChecked records how many rows a verification examined.
func (r *Registry) ObserveAuditChecked(rows int64) {
	if r == nil {
		return
	}
	r.auditChainChecked.Set(float64(rows))
}

// ObserveAuditPruned records the number of expired partitions dropped.
func (r *Registry) ObserveAuditPruned(partitions int) {
	if r == nil || partitions <= 0 {
		return
	}
	r.auditPartitions.Add(float64(partitions))
}

// ObserveMigrationDuration records how long one applied migration took.
func (r *Registry) ObserveMigrationDuration(version, status string, seconds float64) {
	if r == nil {
		return
	}
	if status == "" {
		status = "unknown"
	}
	r.migrationDuration.WithLabelValues(version, status).Observe(seconds)
}

// ObserveMigrationSuccess marks now as the time of the last successful
// migration. Migrations run once at startup, so a gauge is more useful than a
// counter: an alert fires when the timestamp is stale after a deploy.
func (r *Registry) ObserveMigrationSuccess() {
	if r == nil {
		return
	}
	r.migrationLastSuccess.Set(float64(time.Now().Unix()))
}

// RegisterPool exports pgx pool saturation and acquire statistics.
func (r *Registry) RegisterPool(pool *pgxpool.Pool) {
	if r == nil || pool == nil {
		return
	}
	states := map[string]func(*pgxpool.Stat) float64{
		"acquired": func(stat *pgxpool.Stat) float64 { return float64(stat.AcquiredConns()) },
		"idle":     func(stat *pgxpool.Stat) float64 { return float64(stat.IdleConns()) },
		"total":    func(stat *pgxpool.Stat) float64 { return float64(stat.TotalConns()) },
		"max":      func(stat *pgxpool.Stat) float64 { return float64(stat.MaxConns()) },
	}
	for state, read := range states {
		read := read
		state := state
		r.gatherer.MustRegister(prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Name:        "spm_db_pool_connections",
			Help:        "PostgreSQL pool connections by state.",
			ConstLabels: prometheus.Labels{"state": state},
		}, func() float64 { return read(pool.Stat()) }))
	}

	r.gatherer.MustRegister(
		prometheus.NewCounterFunc(prometheus.CounterOpts{
			Name: "spm_db_pool_acquires_total",
			Help: "Total PostgreSQL pool acquisitions.",
		}, func() float64 { return float64(pool.Stat().AcquireCount()) }),
		prometheus.NewCounterFunc(prometheus.CounterOpts{
			Name: "spm_db_pool_empty_acquires_total",
			Help: "PostgreSQL pool acquisitions that had to wait for a connection.",
		}, func() float64 { return float64(pool.Stat().EmptyAcquireCount()) }),
		prometheus.NewCounterFunc(prometheus.CounterOpts{
			Name: "spm_db_pool_canceled_acquires_total",
			Help: "PostgreSQL pool acquisitions canceled by the caller.",
		}, func() float64 { return float64(pool.Stat().CanceledAcquireCount()) }),
		prometheus.NewCounterFunc(prometheus.CounterOpts{
			Name: "spm_db_pool_new_connections_total",
			Help: "PostgreSQL pool connections opened since process start.",
		}, func() float64 { return float64(pool.Stat().NewConnsCount()) }),
		prometheus.NewCounterFunc(prometheus.CounterOpts{
			Name: "spm_db_pool_acquire_duration_seconds_total",
			Help: "Cumulative PostgreSQL pool acquisition time in seconds.",
		}, func() float64 { return pool.Stat().AcquireDuration().Seconds() }),
	)
}

// RegisterNATS exports connection and message counters.
func (r *Registry) RegisterNATS(conn *nats.Conn) {
	if r == nil || conn == nil {
		return
	}
	r.gatherer.MustRegister(
		prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Name: "spm_nats_connected",
			Help: "Whether the API has an active NATS connection (1) or not (0).",
		}, func() float64 {
			if conn.IsConnected() {
				return 1
			}
			return 0
		}),
		prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Name: "spm_nats_reconnecting",
			Help: "Whether the NATS client is reconnecting (1) or not (0).",
		}, func() float64 {
			if conn.IsReconnecting() {
				return 1
			}
			return 0
		}),
		prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Name: "spm_nats_subscriptions",
			Help: "Active NATS subscriptions held by the API process.",
		}, func() float64 { return float64(conn.NumSubscriptions()) }),
		prometheus.NewCounterFunc(prometheus.CounterOpts{
			Name: "spm_nats_reconnects_total",
			Help: "NATS reconnect attempts since process start.",
		}, func() float64 { return float64(conn.Stats().Reconnects) }),
		prometheus.NewCounterFunc(prometheus.CounterOpts{
			Name: "spm_nats_messages_in_total",
			Help: "NATS messages received since process start.",
		}, func() float64 { return float64(conn.Stats().InMsgs) }),
		prometheus.NewCounterFunc(prometheus.CounterOpts{
			Name: "spm_nats_messages_out_total",
			Help: "NATS messages published since process start.",
		}, func() float64 { return float64(conn.Stats().OutMsgs) }),
		prometheus.NewCounterFunc(prometheus.CounterOpts{
			Name: "spm_nats_bytes_in_total",
			Help: "NATS bytes received since process start.",
		}, func() float64 { return float64(conn.Stats().InBytes) }),
		prometheus.NewCounterFunc(prometheus.CounterOpts{
			Name: "spm_nats_bytes_out_total",
			Help: "NATS bytes published since process start.",
		}, func() float64 { return float64(conn.Stats().OutBytes) }),
	)
}

// RegisterSSE exposes the number of live SSE connections.
func (r *Registry) RegisterSSE(active func() int) {
	if r == nil || active == nil {
		return
	}
	r.gatherer.MustRegister(prometheus.NewGaugeFunc(prometheus.GaugeOpts{
		Name: "spm_sse_connections_active",
		Help: "SSE connections currently subscribed to project updates.",
	}, func() float64 { return float64(active()) }))
}

// Handler returns the scrape handler. A non-empty token requires
// "Authorization: Bearer <token>" before any metrics are exposed.
func (r *Registry) Handler(token string) http.Handler {
	if r == nil {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "metrics are not initialized", http.StatusServiceUnavailable)
		})
	}
	handler := promhttp.HandlerFor(r.gatherer, promhttp.HandlerOpts{
		EnableOpenMetrics: true,
		ErrorHandling:     promhttp.HTTPErrorOnError,
	})
	if token == "" {
		return handler
	}
	expected := []byte("Bearer " + token)
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		presented := []byte(strings.TrimSpace(req.Header.Get("Authorization")))
		if subtle.ConstantTimeCompare(presented, expected) != 1 {
			w.Header().Set("WWW-Authenticate", `Bearer realm="metrics"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		handler.ServeHTTP(w, req)
	})
}

// Gatherer exposes the underlying registry for scrape tests and future
// exporters. It is nil-safe.
func (r *Registry) Gatherer() prometheus.Gatherer {
	if r == nil {
		return prometheus.NewRegistry()
	}
	return r.gatherer
}

type instrumentedTransport struct {
	dependency string
	base       http.RoundTripper
}

func (t *instrumentedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	started := time.Now()
	resp, err := t.base.RoundTrip(req)
	status := "error"
	if resp != nil {
		status = strconv.Itoa(resp.StatusCode)
	}
	Default().ObserveDependency(t.dependency, req.Method, status, time.Since(started))
	return resp, err
}

// InstrumentTransport wraps an HTTP transport with dependency metrics. The
// dependency name is fixed by the caller; no URL path is used as a label.
func InstrumentTransport(dependency string, base http.RoundTripper) http.RoundTripper {
	if base == nil {
		base = http.DefaultTransport
	}
	return &instrumentedTransport{dependency: dependency, base: base}
}
