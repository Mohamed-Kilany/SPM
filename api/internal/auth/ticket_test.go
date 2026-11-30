package auth

import (
	"context"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"spm-platform/api/internal/models"
)

const (
	testProjectA = "0192f3a4-1111-7000-8000-00000000000a"
	testProjectB = "0192f3a4-1111-7000-8000-00000000000b"
)

func testTicketStore(t *testing.T) *TicketStore {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	return NewTicketStore(ctx, time.Hour)
}

func TestStreamTicketIsSingleUse(t *testing.T) {
	store := testTicketStore(t)
	claims := models.AuthClaims{
		Role: "member",
		RegisteredClaims: jwt.RegisteredClaims{
			Subject: "user-1",
		},
	}
	ticket, err := store.IssueStreamTicket(claims, testProjectA)
	require.NoError(t, err)
	require.NotEmpty(t, ticket)

	first, projectID, err := store.RedeemStreamTicket(ticket)
	require.NoError(t, err)
	require.NotNil(t, first)
	assert.Equal(t, testProjectA, projectID, "the ticket remembers its project")
	assert.Equal(t, "user-1", first.CanonicalUserID())
	assert.Equal(t, "user-1", first.UserID, "IssueStreamTicket normalizes legacy claims")

	second, projectID, err := store.RedeemStreamTicket(ticket)
	assert.Nil(t, second)
	assert.Empty(t, projectID)
	assert.ErrorIs(t, err, ErrTicketNotFound)
}

func TestStreamTicketRequiresProject(t *testing.T) {
	store := testTicketStore(t)

	for _, projectID := range []string{"", "   ", "not-a-uuid"} {
		ticket, err := store.IssueStreamTicket(models.AuthClaims{Role: "member"}, projectID)
		assert.Error(t, err, "project %q must not produce a ticket", projectID)
		assert.Empty(t, ticket)
	}
}

func TestStreamTicketPreservesProjectBinding(t *testing.T) {
	store := testTicketStore(t)
	ticket, err := store.IssueStreamTicket(models.AuthClaims{Role: "member"}, testProjectB)
	require.NoError(t, err)

	_, projectID, err := store.RedeemStreamTicket(ticket)
	require.NoError(t, err)
	assert.Equal(t, testProjectB, projectID)
}

func TestStreamTicketExpiry(t *testing.T) {
	store := testTicketStore(t)
	ticket, err := store.IssueStreamTicket(models.AuthClaims{Role: "viewer"}, testProjectA)
	require.NoError(t, err)

	raw, ok := store.store.Load(ticket)
	require.True(t, ok)
	entry := raw.(ticketEntry)
	entry.expiresAt = time.Now().Add(-time.Second)
	store.store.Store(ticket, entry)

	claims, projectID, err := store.RedeemStreamTicket(ticket)
	assert.Nil(t, claims)
	assert.Empty(t, projectID)
	assert.ErrorIs(t, err, ErrTicketExpired)

	// Expired tickets are consumed atomically and cannot be retried.
	_, _, err = store.RedeemStreamTicket(ticket)
	assert.ErrorIs(t, err, ErrTicketNotFound)
}

func TestStreamTicketUnknownID(t *testing.T) {
	store := testTicketStore(t)
	claims, projectID, err := store.RedeemStreamTicket("0192f3a4-1111-7000-8000-000000000001")
	assert.Nil(t, claims)
	assert.Empty(t, projectID)
	assert.ErrorIs(t, err, ErrTicketNotFound)
}
