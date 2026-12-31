package events

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestOutboxBackoffIsExponentialAndCapped(t *testing.T) {
	cases := []struct {
		attempts int
		want     time.Duration
	}{
		{0, time.Second},
		{1, time.Second},
		{2, 2 * time.Second},
		{3, 4 * time.Second},
		{4, 8 * time.Second},
		{5, 16 * time.Second},
		{6, 32 * time.Second},
		{7, 64 * time.Second},
		{8, 128 * time.Second},
		{9, 256 * time.Second},
		{10, outboxRetryCap},
		{50, outboxRetryCap},
	}
	for _, tc := range cases {
		assert.Equal(t, tc.want, outboxBackoff(tc.attempts), "attempts=%d", tc.attempts)
	}
}

func TestEnqueueRejectsInvalidKindBeforeTouchingStore(t *testing.T) {
	_, err := enqueueOutboxRow(context.Background(), nil, OutboxInsert{Kind: "bogus"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid outbox kind")

	var store *OutboxStore
	_, err = store.Enqueue(context.Background(), nil, OutboxInsert{Kind: OutboxKindEvent})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not configured")
}

func TestSSEUpdateValidation(t *testing.T) {
	outbox := NewOutbox(nil, nil)
	_, err := outbox.EnqueueSSEUpdateTx(context.Background(), nil, Update{ID: 1})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not configured")
}

func TestOutboxAdminValidatesListFiltersWithoutStore(t *testing.T) {
	gin.SetMode(gin.TestMode)
	admin := NewOutboxAdmin(nil, nil, nil)
	router := gin.New()
	router.GET("/api/v1/admin/event-outbox", admin.List)
	router.POST("/api/v1/admin/event-outbox/:outboxId/retry", admin.Retry)

	cases := []struct {
		name   string
		path   string
		status int
		code   string
	}{
		{"bad status", "/api/v1/admin/event-outbox?status=queued", http.StatusBadRequest, "VALIDATION_ERROR"},
		{"bad kind", "/api/v1/admin/event-outbox?kind=other", http.StatusBadRequest, "VALIDATION_ERROR"},
		{"bad project", "/api/v1/admin/event-outbox?project_id=nope", http.StatusBadRequest, "VALIDATION_ERROR"},
		{"bad limit", "/api/v1/admin/event-outbox?limit=0", http.StatusBadRequest, "VALIDATION_ERROR"},
		{"bad cursor", "/api/v1/admin/event-outbox?cursor=abc", http.StatusBadRequest, "VALIDATION_ERROR"},
		{"valid filters but no store", "/api/v1/admin/event-outbox?status=dead&kind=event&limit=10", http.StatusServiceUnavailable, "SERVICE_UNAVAILABLE"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			request := httptest.NewRequest(http.MethodGet, tc.path, nil)
			router.ServeHTTP(recorder, request)
			assert.Equal(t, tc.status, recorder.Code)
			assert.Contains(t, recorder.Body.String(), tc.code)
		})
	}

	for _, tc := range []struct {
		name   string
		path   string
		status int
		code   string
	}{
		{"bad id", "/api/v1/admin/event-outbox/abc/retry", http.StatusBadRequest, "VALIDATION_ERROR"},
		{"zero id", "/api/v1/admin/event-outbox/0/retry", http.StatusBadRequest, "VALIDATION_ERROR"},
		{"no store", "/api/v1/admin/event-outbox/42/retry", http.StatusServiceUnavailable, "SERVICE_UNAVAILABLE"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			request := httptest.NewRequest(http.MethodPost, tc.path, nil)
			router.ServeHTTP(recorder, request)
			assert.Equal(t, tc.status, recorder.Code)
			assert.Contains(t, recorder.Body.String(), tc.code)
		})
	}
}
