package sse

import (
	"bufio"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"spm-platform/api/internal/auth"
	"spm-platform/api/internal/models"
)

func TestReplayCursorValid(t *testing.T) {
	cases := []struct {
		name      string
		fromID    int64
		latestSeq int64
		minSeq    int64
		want      bool
	}{
		{"equal cursor needs no replay", 5, 5, 1, true},
		{"equal empty project", 0, 0, 0, true},
		{"ahead of latest", 6, 5, 1, false},
		{"empty durable log with events", 1, 5, 0, false},
		{"cursor equal to oldest-1", 4, 6, 5, true},
		{"cursor older than durable coverage", 3, 6, 5, false},
		{"first update after zero cursor", 0, 1, 1, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, replayCursorValid(tc.fromID, tc.latestSeq, tc.minSeq))
		})
	}
}

func TestDeliverUpdateDeduplicatesStaleSequence(t *testing.T) {
	assert.True(t, deliverUpdate(0, SSEEvent{ID: 1}))
	assert.False(t, deliverUpdate(1, SSEEvent{ID: 1}))
	assert.False(t, deliverUpdate(2, SSEEvent{ID: 1}))
	assert.True(t, deliverUpdate(2, SSEEvent{ID: 3}))
	assert.True(t, deliverUpdate(2, SSEEvent{ID: 0}), "events without a sequence are never dropped")
}

func TestHandleUpdateDeduplicatesAndOrdersLiveEvents(t *testing.T) {
	const projectID = "0192f3a4-2222-7000-8000-000000000001"
	manager := NewManager(nil, nil)
	ch, unsubscribe := manager.addSubscriber(projectID, "user-1", "")
	defer unsubscribe()

	manager.handleUpdate([]byte(`{"id":3,"project_id":"` + projectID + `","event_type":"ticket.updated","patch":[]}`))
	// A duplicate and a stale out-of-order envelope are dropped before fan-out.
	manager.handleUpdate([]byte(`{"id":3,"project_id":"` + projectID + `","event_type":"ticket.updated","patch":[]}`))
	manager.handleUpdate([]byte(`{"id":2,"project_id":"` + projectID + `","event_type":"ticket.created","patch":[]}`))
	manager.handleUpdate([]byte(`{"id":4,"project_id":"` + projectID + `","event_type":"ticket.deleted","patch":[]}`))

	var got []int64
	for len(got) < 2 {
		ev := <-ch
		got = append(got, ev.ID)
	}
	assert.Equal(t, []int64{3, 4}, got)
	replay, ok := manager.bufs[projectID].Replay(2)
	assert.True(t, ok)
	assert.Len(t, replay, 2)
}

func TestHandleUpdateToleratesZeroValueManagerMaps(t *testing.T) {
	manager := &Manager{}
	id := uuid.MustParse("0192f3a4-2222-7000-8000-000000000002")
	raw := []byte(`{"id":1,"project_id":"` + id.String() + `","event_type":"ticket.created","patch":[]}`)
	manager.handleUpdate(raw)
	assert.Equal(t, int64(1), manager.latest[id.String()])
}

func TestStreamLegacyCursorWithoutPoolRequestsResync(t *testing.T) {
	gin.SetMode(gin.TestMode)
	manager := NewManager(nil, nil)
	router := gin.New()
	router.GET("/api/v1/projects/:id/stream", func(c *gin.Context) {
		c.Set(auth.ClaimsKey, &models.AuthClaims{UserID: "user-1", Role: auth.RoleAdmin})
		c.Next()
	}, manager.Stream)
	server := httptest.NewServer(router)
	t.Cleanup(server.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet,
		server.URL+"/api/v1/projects/0192f3a4-2222-7000-8000-000000000001/stream", nil)
	require.NoError(t, err)
	request.Header.Set("Last-Event-ID", "5")
	response, err := server.Client().Do(request)
	require.NoError(t, err)
	defer response.Body.Close()
	require.Equal(t, http.StatusOK, response.StatusCode)

	line, err := bufio.NewReader(response.Body).ReadString('\n')
	require.NoError(t, err)
	assert.Equal(t, "event: resync\n", line)
}

func TestAddSubscriberUnsubscribeIsIdempotentAndCloses(t *testing.T) {
	manager := NewManager(nil, nil)
	ch, unsubscribe := manager.addSubscriber("project-a", "user-1", "session-1")
	assert.Equal(t, 1, manager.ActiveConnections())
	unsubscribe()
	assert.Equal(t, 0, manager.ActiveConnections())
	unsubscribe()
	_, open := <-ch
	assert.False(t, open)
}
