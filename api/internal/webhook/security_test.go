package webhook

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

func TestValidateWebhookTimestamp(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	tolerance := 5 * time.Minute

	tests := []struct {
		name     string
		raw      string
		required bool
		wantErr  error
	}{
		{name: "absent allowed", raw: ""},
		{name: "absent required", raw: "", required: true, wantErr: ErrInvalidWebhookTimestamp},
		{name: "unix seconds", raw: strconv.FormatInt(now.Add(-time.Minute).Unix(), 10)},
		{name: "rfc3339", raw: "2026-12-07T11:58:00Z"},
		{name: "exactly at tolerance", raw: "2026-12-07T11:55:00Z"},
		{name: "stale", raw: "2026-12-07T11:54:59Z", wantErr: ErrStaleWebhookTimestamp},
		{name: "future beyond tolerance", raw: "2026-12-07T12:06:00Z", wantErr: ErrStaleWebhookTimestamp},
		{name: "malformed", raw: "yesterday", wantErr: ErrInvalidWebhookTimestamp},
		{name: "oversized", raw: strings.Repeat("1", 65), wantErr: ErrInvalidWebhookTimestamp},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateWebhookTimestampWith(tt.raw, now, tolerance, tt.required)
			if tt.wantErr == nil && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tt.wantErr != nil && err != tt.wantErr {
				t.Fatalf("error = %v, want %v", err, tt.wantErr)
			}
		})
	}
}

func TestTokenMatchesRejectsEmptySecrets(t *testing.T) {
	if tokenMatches("", "") {
		t.Fatal("empty token must not authenticate")
	}
	if tokenMatches("presented", "") {
		t.Fatal("empty expected token must not authenticate")
	}
	if tokenMatches("", "expected") {
		t.Fatal("empty presented token must not authenticate")
	}
	if !tokenMatches("same", "same") {
		t.Fatal("identical non-empty tokens must match")
	}
	if tokenMatches("same", "different") {
		t.Fatal("different tokens must not match")
	}
}

func TestPreviousTokenOverlap(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	future := now.Add(time.Hour)
	past := now.Add(-time.Hour)

	if !previousTokenMatches("old", future, "old", now) {
		t.Fatal("previous token must match inside its overlap window")
	}
	if previousTokenMatches("old", past, "old", now) {
		t.Fatal("previous token must not match after the overlap window")
	}
	if previousTokenMatches("old", time.Time{}, "old", now) {
		t.Fatal("previous token without an expiry must not match")
	}
	if previousTokenMatches("old", future, "new", now) {
		t.Fatal("a different token must not match")
	}
	if previousTokenMatches("", future, "", now) {
		t.Fatal("an empty previous token must not match")
	}
}

func TestNormalizeDeliveryID(t *testing.T) {
	if got := normalizeDeliveryID("  abc  "); got != "abc" {
		t.Fatalf("normalizeDeliveryID = %q, want abc", got)
	}
	if got := normalizeDeliveryID(""); got != "" {
		t.Fatalf("normalizeDeliveryID(empty) = %q", got)
	}
	long := strings.Repeat("x", maxWebhookDeliveryIDLength+10)
	got := normalizeDeliveryID(long)
	if !strings.HasPrefix(got, "sha256:") {
		t.Fatalf("long delivery id = %q, want sha256 prefix", got)
	}
	if len(got) != len("sha256:")+64 {
		t.Fatalf("hashed delivery id length = %d", len(got))
	}
	if got != normalizeDeliveryID(long) {
		t.Fatal("hashed delivery id must be deterministic")
	}
	if got == normalizeDeliveryID(long+"y") {
		t.Fatal("distinct long ids must not collide")
	}
}

func TestNormalizeWebhookProvider(t *testing.T) {
	valid := []string{"generic", "gitea", "github-actions", "jenkins_ci", "a", "0day"}
	for _, value := range valid {
		if _, ok := normalizeWebhookProvider(value); !ok {
			t.Errorf("normalizeWebhookProvider(%q) rejected a valid provider", value)
		}
	}
	invalid := []string{"", "-leading", "_leading", "UPPER!", "with space", "slash/name", strings.Repeat("a", 33)}
	for _, value := range invalid {
		if _, ok := normalizeWebhookProvider(value); ok {
			t.Errorf("normalizeWebhookProvider(%q) accepted an invalid provider", value)
		}
	}
}

func TestGenericDeliveryIDPrefersHeader(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest("POST", "/api/v1/webhooks/ci/generic", nil)
	c.Request.Header.Set("X-GitHub-Delivery", "delivery-123")
	body := []byte(`{"event":"push"}`)

	if got := genericDeliveryID(c, "generic", body); got != "generic:delivery-123" {
		t.Fatalf("genericDeliveryID = %q", got)
	}

	c.Request.Header.Del("X-GitHub-Delivery")
	first := genericDeliveryID(c, "generic", body)
	second := genericDeliveryID(c, "generic", body)
	if first == "" || first != second {
		t.Fatalf("body-hash fallback must be stable: %q vs %q", first, second)
	}
	if first == genericDeliveryID(c, "generic", []byte(`{"event":"pull_request"}`)) {
		t.Fatal("different bodies must not share a fallback delivery id")
	}
}

func TestEventIdentityHelpers(t *testing.T) {
	push := []byte(`{"ref":"refs/heads/main","after":"abc123"}`)
	if got := giteaEventID("push", push); got != "push:refs/heads/main:abc123" {
		t.Fatalf("giteaEventID(push) = %q", got)
	}
	pr := []byte(`{"action":"closed","number":7,"pull_request":{"number":7,"merged":true,"updated_at":"2026-12-07T12:00:00Z"}}`)
	if got := giteaEventID("pull_request", pr); !strings.HasPrefix(got, "pull_request:7:closed:true:") {
		t.Fatalf("giteaEventID(pull_request) = %q", got)
	}
	if got := giteaEventID("unknown", push); got != "" {
		t.Fatalf("giteaEventID(unknown) = %q", got)
	}

	argo := []byte(`{"app":{"metadata":{"name":"spm-api"},"status":{"sync":{"status":"Synced"},"health":{"status":"Healthy"}}},"revision":"abc","commit_sha":"abc"}`)
	if got := argoEventID(argo); got != "argocd:spm-api:abc:Synced:Healthy:abc" {
		t.Fatalf("argoEventID = %q", got)
	}
	if got := argoEventID([]byte(`{}`)); got != "" {
		t.Fatalf("argoEventID(empty) = %q", got)
	}

	payload := map[string]interface{}{"workflow_run": map[string]interface{}{"id": float64(42)}}
	if got := genericEventID("ci", "github", payload); got != "ci:github:42" {
		t.Fatalf("genericEventID = %q", got)
	}
	if got := genericEventID("ci", "github", map[string]interface{}{}); got != "" {
		t.Fatalf("genericEventID(empty) = %q", got)
	}
}

func TestWebhookMetricLabelsAreBounded(t *testing.T) {
	if got := webhookMetricSource("gitea"); got != "gitea" {
		t.Fatalf("source = %q", got)
	}
	if got := webhookMetricSource("attacker-controlled"); got != "other" {
		t.Fatalf("unknown source = %q, want other", got)
	}
	for _, result := range []string{"accepted", "duplicate", "rejected", "stale", "ignored", "failed", "requeued"} {
		if got := webhookMetricResult(result); got != result {
			t.Fatalf("result %q normalized to %q", result, got)
		}
	}
	if got := webhookMetricResult("invented"); got != "other" {
		t.Fatalf("unknown result = %q, want other", got)
	}
	observeWebhook(nil, "gitea", "accepted", time.Now())
}

func TestDeliveryCursorRoundTrip(t *testing.T) {
	receivedAt := time.Date(2026, 12, 7, 12, 0, 0, 123456789, time.UTC)
	cursor := encodeDeliveryCursor(receivedAt, "gitea:abc")
	gotTime, gotID, err := decodeDeliveryCursor(cursor)
	if err != nil {
		t.Fatalf("decodeDeliveryCursor: %v", err)
	}
	if !gotTime.Equal(receivedAt) || gotID != "gitea:abc" {
		t.Fatalf("round trip = %v, %q", gotTime, gotID)
	}
	if _, _, err := decodeDeliveryCursor("not-base64"); err == nil {
		t.Fatal("malformed cursor must fail")
	}
	if _, _, err := decodeDeliveryCursor(encodeDeliveryCursor(receivedAt, "")); err == nil {
		t.Fatal("cursor without a delivery id must fail")
	}
}

func TestSignatureMatchesRequiresBothValues(t *testing.T) {
	body := []byte(`{"ok":true}`)
	if signatureMatches(body, "", "sha256=deadbeef") {
		t.Fatal("empty secret must not verify")
	}
	if signatureMatches(body, "secret", "") {
		t.Fatal("empty signature header must not verify")
	}
	mac := hmac.New(sha256.New, []byte("secret"))
	_, _ = mac.Write(body)
	valid := "sha256=" + hex.EncodeToString(mac.Sum(nil))
	if !signatureMatches(body, "secret", valid) {
		t.Fatal("valid HMAC must verify")
	}
	if signatureMatches(body, "other", valid) {
		t.Fatal("HMAC with a different secret must not verify")
	}
}
