package workspace

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func doraTime(t *testing.T, value string) time.Time {
	t.Helper()
	parsed, err := time.Parse(time.RFC3339, value)
	require.NoError(t, err)
	return parsed
}

func TestComputeDoraMetricsEmptyWindow(t *testing.T) {
	to := doraTime(t, "2026-12-31T00:00:00Z")
	from := to.Add(-30 * 24 * time.Hour)

	metrics := computeDoraMetrics(nil, from, to, 30, to.Add(time.Hour))
	assert.Equal(t, "UTC", metrics.Window.Timezone)
	assert.Equal(t, 30, metrics.Window.Days)
	assert.Equal(t, from, metrics.Window.From)
	assert.Equal(t, to, metrics.Window.To)
	assert.Equal(t, to.Add(time.Hour), metrics.GeneratedAt)
	assert.Empty(t, metrics.Deployments)
	assert.Zero(t, metrics.DeploymentFrequency.SuccessfulDeployments)
	assert.Zero(t, metrics.DeploymentFrequency.PerDay)
	assert.Zero(t, metrics.DeploymentFrequency.PerWeek)
	assert.Zero(t, metrics.LeadTime.Samples)
	assert.Nil(t, metrics.LeadTime.MedianSeconds)
	assert.Nil(t, metrics.LeadTime.MedianHours)
	assert.Zero(t, metrics.ChangeFailureRate.TotalDeployments)
	assert.Nil(t, metrics.ChangeFailureRate.Rate)
	assert.Zero(t, metrics.MTTR.Incidents)
	assert.Nil(t, metrics.MTTR.MedianSeconds)
}

func TestComputeDoraMetricsFormulasAndReconciliation(t *testing.T) {
	to := doraTime(t, "2026-12-31T00:00:00Z")
	from := to.Add(-10 * 24 * time.Hour)
	envA := uuid.MustParse("0192f3a4-2222-7000-8000-0000000000a1")
	envB := uuid.MustParse("0192f3a4-2222-7000-8000-0000000000b2")

	at := func(hoursBeforeTo int) time.Time {
		return to.Add(-time.Duration(hoursBeforeTo) * time.Hour)
	}
	ptr := func(value time.Time) *time.Time { return &value }
	rollbackOf := uuid.MustParse("0192f3a4-2222-7000-8000-0000000000f1")

	rows := []doraDeployment{
		// Outside the half-open window [from, to): before from and exactly at to.
		{ID: uuid.New(), EnvironmentID: envA, EnvironmentName: "Prod A", Status: "healthy", CompletedAt: from.Add(-time.Second)},
		{ID: uuid.New(), EnvironmentID: envA, EnvironmentName: "Prod A", Status: "healthy", CompletedAt: to},
		// Day 1 failure; it opens a 30h incident resolved by the day 2 healthy row.
		{ID: uuid.MustParse("0192f3a4-2222-7000-8000-000000000001"), EnvironmentID: envA, EnvironmentName: "Prod A",
			Status: "failed", CompletedAt: at(228), ChangeStart: ptr(at(230))},
		// Consecutive failure keeps the same incident open.
		{ID: uuid.MustParse("0192f3a4-2222-7000-8000-000000000002"), EnvironmentID: envA, EnvironmentName: "Prod A",
			Status: "failed", CompletedAt: at(204), ChangeStart: ptr(at(206))},
		// Healthy row resolves the first incident after 30h and contributes 2h lead time.
		{ID: uuid.MustParse("0192f3a4-2222-7000-8000-000000000003"), EnvironmentID: envA, EnvironmentName: "Prod A",
			Status: "healthy", CompletedAt: at(198), ChangeStart: ptr(at(200))},
		// Degraded counts as failure and opens a second incident resolved 24h later.
		{ID: uuid.MustParse("0192f3a4-2222-7000-8000-000000000004"), EnvironmentID: envA, EnvironmentName: "Prod A",
			Status: "degraded", CompletedAt: at(180)},
		{ID: uuid.MustParse("0192f3a4-2222-7000-8000-000000000005"), EnvironmentID: envA, EnvironmentName: "Prod A",
			Status: "healthy", CompletedAt: at(156), ChangeStart: ptr(at(157))},
		// Rollback is a failure and leaves a trailing unresolved incident.
		{ID: uuid.MustParse("0192f3a4-2222-7000-8000-000000000006"), EnvironmentID: envA, EnvironmentName: "Prod A",
			Status: "rolled_back", CompletedAt: at(108), ChangeStart: ptr(at(110)), RollbackOfID: &rollbackOf},
		// Non-terminal states are ignored.
		{ID: uuid.New(), EnvironmentID: envA, EnvironmentName: "Prod A", Status: "cancelled", CompletedAt: at(96)},
		{ID: uuid.New(), EnvironmentID: envA, EnvironmentName: "Prod A", Status: "in_progress", CompletedAt: at(90)},
		// Healthy row without a usable change start is counted but excluded from lead time.
		{ID: uuid.MustParse("0192f3a4-2222-7000-8000-000000000007"), EnvironmentID: envA, EnvironmentName: "Prod A",
			Status: "healthy", CompletedAt: at(132), ChangeStart: ptr(at(130))},
		// Healthy row in another environment with a 4h lead time.
		{ID: uuid.MustParse("0192f3a4-2222-7000-8000-000000000008"), EnvironmentID: envB, EnvironmentName: "Prod B",
			Status: "healthy", CompletedAt: at(48), ChangeStart: ptr(at(52))},
		// Healthy row with no matched commit falls back to build time or nil.
		{ID: uuid.MustParse("0192f3a4-2222-7000-8000-000000000009"), EnvironmentID: envB, EnvironmentName: "Prod B",
			Status: "healthy", CompletedAt: at(24)},
	}

	metrics := computeDoraMetrics(rows, from, to, 10, to)

	assert.Equal(t, from, metrics.Window.From)
	assert.Equal(t, to, metrics.Window.To)
	assert.Equal(t, "UTC", metrics.Window.Timezone)
	assert.Equal(t, 10, metrics.Window.Days)

	assert.Equal(t, 5, metrics.DeploymentFrequency.SuccessfulDeployments)
	assert.InDelta(t, 0.5, metrics.DeploymentFrequency.PerDay, 1e-9)
	assert.InDelta(t, 3.5, metrics.DeploymentFrequency.PerWeek, 1e-9)

	assert.Equal(t, 3, metrics.LeadTime.Samples)
	assert.Equal(t, 2, metrics.LeadTime.Excluded)
	require.NotNil(t, metrics.LeadTime.MedianSeconds)
	assert.InDelta(t, 7200, *metrics.LeadTime.MedianSeconds, 1e-9)
	require.NotNil(t, metrics.LeadTime.MedianHours)
	assert.InDelta(t, 2, *metrics.LeadTime.MedianHours, 1e-9)

	assert.Equal(t, 9, metrics.ChangeFailureRate.TotalDeployments)
	assert.Equal(t, 4, metrics.ChangeFailureRate.FailedDeployments)
	require.NotNil(t, metrics.ChangeFailureRate.Rate)
	assert.InDelta(t, 4.0/9.0, *metrics.ChangeFailureRate.Rate, 1e-9)
	assert.Equal(t, 1, metrics.ChangeFailureRate.UnresolvedFailures)

	assert.Equal(t, 3, metrics.MTTR.Incidents)
	assert.Equal(t, 2, metrics.MTTR.ResolvedIncidents)
	assert.Equal(t, 1, metrics.MTTR.UnresolvedIncidents)
	require.NotNil(t, metrics.MTTR.MedianSeconds)
	assert.InDelta(t, 27*3600, *metrics.MTTR.MedianSeconds, 1e-9)
	require.NotNil(t, metrics.MTTR.MedianHours)
	assert.InDelta(t, 27, *metrics.MTTR.MedianHours, 1e-9)

	require.Len(t, metrics.Deployments, 9)
	assert.Equal(t, uuid.MustParse("0192f3a4-2222-7000-8000-000000000001"), metrics.Deployments[0].ID)
	for i := 1; i < len(metrics.Deployments); i++ {
		assert.False(t, metrics.Deployments[i].CompletedAt.Before(metrics.Deployments[i-1].CompletedAt),
			"evidence must be ordered oldest to newest")
	}
	failedEvidence := 0
	succeededEvidence := 0
	for _, evidence := range metrics.Deployments {
		if evidence.Failed {
			failedEvidence++
			assert.Nil(t, evidence.LeadTimeSeconds, "failed deployments never contribute lead time")
		} else {
			succeededEvidence++
		}
	}
	assert.Equal(t, metrics.ChangeFailureRate.FailedDeployments, failedEvidence)
	assert.Equal(t, metrics.DeploymentFrequency.SuccessfulDeployments, succeededEvidence)
	var rollbackEvidence *DoraDeploymentEvidence
	for i := range metrics.Deployments {
		if metrics.Deployments[i].ID == uuid.MustParse("0192f3a4-2222-7000-8000-000000000006") {
			rollbackEvidence = &metrics.Deployments[i]
		}
	}
	require.NotNil(t, rollbackEvidence)
	assert.True(t, rollbackEvidence.Rollback)
	assert.True(t, rollbackEvidence.Failed)
}

func TestComputeDoraMetricsMTTRMediansAndUnresolvedOnly(t *testing.T) {
	to := doraTime(t, "2026-12-31T00:00:00Z")
	from := to.Add(-14 * 24 * time.Hour)
	env := uuid.MustParse("0192f3a4-2222-7000-8000-0000000000c3")

	rows := []doraDeployment{
		{ID: uuid.New(), EnvironmentID: env, Status: "failed", CompletedAt: from.Add(1 * time.Hour)},
		{ID: uuid.New(), EnvironmentID: env, Status: "healthy", CompletedAt: from.Add(3 * time.Hour)}, // 2h
		{ID: uuid.New(), EnvironmentID: env, Status: "failed", CompletedAt: from.Add(10 * time.Hour)},
		{ID: uuid.New(), EnvironmentID: env, Status: "healthy", CompletedAt: from.Add(16 * time.Hour)}, // 6h
		{ID: uuid.New(), EnvironmentID: env, Status: "failed", CompletedAt: from.Add(20 * time.Hour)},
		{ID: uuid.New(), EnvironmentID: env, Status: "healthy", CompletedAt: from.Add(24 * time.Hour)}, // 4h
	}
	metrics := computeDoraMetrics(rows, from, to, 14, to)
	require.NotNil(t, metrics.MTTR.MedianSeconds)
	assert.InDelta(t, 4*3600, *metrics.MTTR.MedianSeconds, 1e-9)
	assert.Equal(t, 3, metrics.MTTR.ResolvedIncidents)
	assert.Zero(t, metrics.MTTR.UnresolvedIncidents)

	unresolved := computeDoraMetrics([]doraDeployment{
		{ID: uuid.New(), EnvironmentID: env, Status: "failed", CompletedAt: from.Add(time.Hour)},
	}, from, to, 14, to)
	assert.Equal(t, 1, unresolved.MTTR.Incidents)
	assert.Equal(t, 1, unresolved.MTTR.UnresolvedIncidents)
	assert.Nil(t, unresolved.MTTR.MedianSeconds)
	assert.Equal(t, 1, unresolved.ChangeFailureRate.UnresolvedFailures)
	require.NotNil(t, unresolved.ChangeFailureRate.Rate)
	assert.InDelta(t, 1.0, *unresolved.ChangeFailureRate.Rate, 1e-9)
	assert.Nil(t, unresolved.LeadTime.MedianSeconds)
}

func TestComputeDoraMetricsConvertsTimezoneToUTCAndHandlesNegativeLeadTime(t *testing.T) {
	to := doraTime(t, "2026-12-31T00:00:00Z")
	from := to.Add(-24 * time.Hour)
	env := uuid.New()
	zone := time.FixedZone("CET", 3600)
	completed := doraTime(t, "2026-12-30T12:00:00Z").In(zone)
	start := doraTime(t, "2026-12-30T10:00:00Z").In(zone)

	metrics := computeDoraMetrics([]doraDeployment{
		{ID: uuid.New(), EnvironmentID: env, Status: "healthy", CompletedAt: completed, ChangeStart: &start},
	}, from, to, 1, to)
	assert.Equal(t, time.UTC, metrics.Window.From.Location())
	assert.Equal(t, time.UTC, metrics.Window.To.Location())
	require.Len(t, metrics.Deployments, 1)
	assert.Equal(t, time.UTC, metrics.Deployments[0].CompletedAt.Location())
	require.NotNil(t, metrics.LeadTime.MedianSeconds)
	assert.InDelta(t, 2*3600, *metrics.LeadTime.MedianSeconds, 1e-9)

	// A change start after completion (clock skew) is excluded, not negative.
	future := completed.Add(time.Minute)
	skewed := computeDoraMetrics([]doraDeployment{
		{ID: uuid.New(), EnvironmentID: env, Status: "healthy", CompletedAt: completed, ChangeStart: &future},
	}, from, to, 1, to)
	assert.Equal(t, 1, skewed.LeadTime.Excluded)
	assert.Zero(t, skewed.LeadTime.Samples)
}
