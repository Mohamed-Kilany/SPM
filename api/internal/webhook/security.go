package webhook

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"spm-platform/api/internal/metrics"
)

const (
	defaultWebhookTimestampTolerance = 5 * time.Minute
	maxWebhookDeliveryIDLength       = 255
)

var (
	// ErrStaleWebhookTimestamp means the delivery is outside the replay window.
	ErrStaleWebhookTimestamp = errors.New("webhook: timestamp outside the accepted window")
	// ErrInvalidWebhookTimestamp means the timestamp header could not be parsed.
	ErrInvalidWebhookTimestamp = errors.New("webhook: timestamp is not a valid RFC3339 value or Unix seconds")

	webhookTimestampTolerance = envSeconds("SPM_WEBHOOK_TIMESTAMP_TOLERANCE_SECONDS", defaultWebhookTimestampTolerance)
	requireWebhookTimestamp   = envBool("SPM_WEBHOOK_REQUIRE_TIMESTAMP")
	maxWebhookAttempts        = envPositiveInt("SPM_WEBHOOK_MAX_ATTEMPTS", 8)
)

var webhookProviderPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)

func envSeconds(name string, fallback time.Duration) time.Duration {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return fallback
	}
	seconds, err := strconv.Atoi(raw)
	if err != nil || seconds <= 0 {
		return fallback
	}
	return time.Duration(seconds) * time.Second
}

func envPositiveInt(name string, fallback int) int {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return fallback
	}
	value, err := strconv.Atoi(raw)
	if err != nil || value <= 0 {
		return fallback
	}
	return value
}

func envBool(name string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(name))) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

// normalizeWebhookProvider bounds the provider path parameter before it is
// used in a ledger key, a metric label or a log line.
func normalizeWebhookProvider(raw string) (string, bool) {
	provider := strings.ToLower(strings.TrimSpace(raw))
	if !webhookProviderPattern.MatchString(provider) {
		return "", false
	}
	return provider, true
}

// validateWebhookTimestamp enforces the optional X-SPM-Timestamp replay
// window. An absent header is accepted unless SPM_WEBHOOK_REQUIRE_TIMESTAMP is
// enabled, which lets operators tighten generic provider integrations without
// breaking providers that cannot send the header.
func validateWebhookTimestamp(raw string, now time.Time) error {
	return validateWebhookTimestampWith(raw, now, webhookTimestampTolerance, requireWebhookTimestamp)
}

func validateWebhookTimestampWith(raw string, now time.Time, tolerance time.Duration, required bool) error {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		if required {
			return ErrInvalidWebhookTimestamp
		}
		return nil
	}
	if len(raw) > 64 {
		return ErrInvalidWebhookTimestamp
	}
	var sent time.Time
	if seconds, err := strconv.ParseInt(raw, 10, 64); err == nil {
		sent = time.Unix(seconds, 0).UTC()
	} else {
		parsed, parseErr := time.Parse(time.RFC3339, raw)
		if parseErr != nil {
			return ErrInvalidWebhookTimestamp
		}
		sent = parsed.UTC()
	}
	skew := now.Sub(sent)
	if skew < 0 {
		skew = -skew
	}
	if skew > tolerance {
		return ErrStaleWebhookTimestamp
	}
	return nil
}

// tokenMatches compares two secrets in constant time. An empty expected value
// never authenticates a caller.
func tokenMatches(presented, expected string) bool {
	if presented == "" || expected == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(presented), []byte(expected)) == 1
}

// previousTokenMatches accepts the rotated-out token only while its overlap
// window is still open. An unset or already-expired previous token never
// authenticates a caller.
func previousTokenMatches(previous string, expiresAt time.Time, presented string, now time.Time) bool {
	return previousTokenActive(previous, expiresAt, now) && tokenMatches(presented, previous)
}

func previousTokenActive(previous string, expiresAt, now time.Time) bool {
	return previous != "" && !expiresAt.IsZero() && expiresAt.After(now)
}

// normalizeDeliveryID bounds a caller-supplied idempotency key. Long keys are
// hashed instead of truncated so two distinct deliveries cannot collide.
func normalizeDeliveryID(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if len(raw) > maxWebhookDeliveryIDLength {
		sum := sha256.Sum256([]byte(raw))
		return "sha256:" + hex.EncodeToString(sum[:])
	}
	return raw
}

// genericDeliveryID prefers an explicit idempotency key. Providers that do not
// send one fall back to a body hash, which still makes an exact replay
// idempotent.
func genericDeliveryID(c *gin.Context, provider string, body []byte) string {
	raw := firstHeader(c,
		"X-SPM-Delivery", "Idempotency-Key", "X-GitHub-Delivery", "X-Gitea-Delivery",
		"X-Gitlab-Event-UUID", "X-Request-Id",
	)
	if raw == "" {
		return bodyHash("generic:"+provider+":"+c.FullPath(), body)
	}
	return normalizeDeliveryID(provider + ":" + raw)
}

// giteaEventID extracts a provider event identity for the delivery ledger's
// audit columns. It is never used instead of the provider delivery header,
// because a replayed header must stay authoritative even if the body changes.
func giteaEventID(eventType string, body []byte) string {
	switch eventType {
	case "workflow_run":
		var payload struct {
			Action      string `json:"action"`
			WorkflowRun struct {
				ID         int64     `json:"id"`
				RunAttempt int       `json:"run_attempt"`
				Status     string    `json:"status"`
				Conclusion string    `json:"conclusion"`
				UpdatedAt  time.Time `json:"updated_at"`
			} `json:"workflow_run"`
		}
		if json.Unmarshal(body, &payload) == nil && payload.WorkflowRun.ID != 0 {
			return fmt.Sprintf("workflow_run:%d:%d:%s:%s:%s:%d",
				payload.WorkflowRun.ID, payload.WorkflowRun.RunAttempt, payload.Action,
				payload.WorkflowRun.Status, payload.WorkflowRun.Conclusion,
				payload.WorkflowRun.UpdatedAt.Unix())
		}
	case "push":
		var payload struct {
			Ref        string `json:"ref"`
			After      string `json:"after"`
			HeadCommit struct {
				ID string `json:"id"`
			} `json:"head_commit"`
		}
		if json.Unmarshal(body, &payload) == nil {
			sha := firstNonEmpty(payload.After, payload.HeadCommit.ID)
			if sha != "" {
				return "push:" + payload.Ref + ":" + sha
			}
		}
	case "pull_request":
		var payload struct {
			Action      string `json:"action"`
			Number      int    `json:"number"`
			PullRequest struct {
				Number    int       `json:"number"`
				UpdatedAt time.Time `json:"updated_at"`
				Merged    bool      `json:"merged"`
			} `json:"pull_request"`
		}
		if json.Unmarshal(body, &payload) == nil {
			number := payload.PullRequest.Number
			if number == 0 {
				number = payload.Number
			}
			if number != 0 {
				return fmt.Sprintf("pull_request:%d:%s:%t:%d",
					number, payload.Action, payload.PullRequest.Merged,
					payload.PullRequest.UpdatedAt.Unix())
			}
		}
	}
	return ""
}

// argoEventID records the observed application identity alongside the delivery
// id. The ledger key remains the provider delivery id.
func argoEventID(body []byte) string {
	var notification ArgoCDNotification
	if json.Unmarshal(body, &notification) != nil {
		return ""
	}
	app := notification.App.Metadata.Name
	if app == "" {
		return ""
	}
	return fmt.Sprintf("argocd:%s:%s:%s:%s:%s", app, notification.Revision,
		notification.App.Status.Sync.Status, notification.App.Status.Health.Status,
		notification.CommitSHA)
}

// genericEventID records the provider's own event identity when the payload
// exposes one. Builds and deployments are additionally deduplicated by their
// normalized database identity.
func genericEventID(endpoint, provider string, payload map[string]interface{}) string {
	id := firstNonEmpty(
		getString(payload, "event_id"), getString(payload, "delivery_id"),
		getString(payload, "run_id"), getString(payload, "build_id"),
		getString(payload, "workflow_run", "id"), getString(payload, "build", "id"),
		getString(payload, "run", "id"), getString(payload, "pipeline", "id"),
		getString(payload, "pull_request", "id"), getString(payload, "merge_request", "id"),
		getString(payload, "object_attributes", "id"), getString(payload, "id"),
	)
	if id == "" {
		return ""
	}
	return endpoint + ":" + provider + ":" + id
}

func webhookMetricSource(value string) string {
	switch value {
	case "gitea", "argocd", "generic":
		return value
	default:
		return "other"
	}
}

func webhookMetricResult(value string) string {
	switch value {
	case "accepted", "duplicate", "rejected", "stale", "ignored", "failed", "requeued":
		return value
	default:
		return "other"
	}
}

// observeWebhook records one delivery outcome. The registry is nil-safe and the
// labels are bounded enumerations.
func observeWebhook(registry *metrics.Registry, source, result string, started time.Time) {
	if registry == nil {
		return
	}
	registry.ObserveWebhookDelivery(webhookMetricSource(source), webhookMetricResult(result), time.Since(started))
}
